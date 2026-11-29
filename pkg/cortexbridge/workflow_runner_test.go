package cortexbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liliang-cn/agent-go/v3/pkg/agent"
	agentconfig "github.com/liliang-cn/agent-go/v3/pkg/config"
	"github.com/liliang-cn/agent-go/v3/pkg/domain"
	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

func openWorkflowDB(t *testing.T) *cortexdb.DB {
	t.Helper()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "wf.db")))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// schemaModel answers from the schema it is asked for: a decision takes
// the branch named in decide, a validation passes unless failFirst, and a
// reasoning node gets answer(prompt).
type schemaModel struct {
	mu        sync.Mutex
	prompts   []string
	decide    string
	failFirst atomic.Bool
	answer    func(prompt string, schema map[string]any) map[string]any
}

func (m *schemaModel) GenerateStructured(_ context.Context, prompt string, schema interface{}, _ *domain.GenerationOptions) (*domain.StructuredResult, error) {
	m.mu.Lock()
	m.prompts = append(m.prompts, prompt)
	m.mu.Unlock()
	s, _ := schema.(map[string]any)
	props, _ := s["properties"].(map[string]any)
	var out map[string]any
	switch {
	case props["branch"] != nil:
		enum := props["branch"].(map[string]any)["enum"].([]any)
		choice := m.decide
		if choice == "" {
			choice = enum[0].(string)
		}
		out = map[string]any{"branch": choice, "reason": "it fits"}
	case props["passed"] != nil:
		pass := !m.failFirst.Swap(false)
		out = map[string]any{"passed": pass, "reason": map[bool]string{true: "fine", false: "too vague"}[pass]}
	default:
		out = m.answer(prompt, s)
	}
	raw, _ := json.Marshal(out)
	return &domain.StructuredResult{Data: out, Raw: string(raw), Valid: true}, nil
}

func objSchema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		r := make([]any, len(required))
		for i, v := range required {
			r[i] = v
		}
		s["required"] = r
	}
	return s
}

func strType() map[string]any { return map[string]any{"type": "string"} }

func TestWorkflowRunnerRunsAGraphToTheEnd(t *testing.T) {
	ctx := context.Background()
	db := openWorkflowDB(t)
	for _, tool := range []cortexdb.WorkflowTool{
		{Name: "llm", Kind: cortexdb.WorkflowToolModel, InputSchema: objSchema(map[string]any{"prompt": strType(), "schema": map[string]any{"type": "object"}}, "prompt")},
		{Name: "lookup", Kind: cortexdb.WorkflowToolAPI, InputSchema: objSchema(map[string]any{"service": strType()}, "service"),
			OutputSchema: objSchema(map[string]any{"owner": strType()}, "owner")},
		{Name: "memory_save", Kind: cortexdb.WorkflowToolGraphWrite, InputSchema: objSchema(map[string]any{"content": strType()}, "content")},
	} {
		if _, err := db.RegisterWorkflowTool(ctx, tool); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.SaveWorkflowPolicy(ctx, cortexdb.WorkflowPolicy{Name: "careful", Mode: cortexdb.WorkflowParallel,
		OnValidationFail: cortexdb.WorkflowRework, MaxRework: 2}); err != nil {
		t.Fatal(err)
	}
	_, err := db.SaveWorkflowDefinition(ctx, cortexdb.WorkflowDefinition{ID: "incident", Policy: "careful",
		InputSchema: objSchema(map[string]any{"alert": strType()}, "alert"),
		Nodes: []cortexdb.WorkflowNode{
			{ID: "triage", Kind: cortexdb.WorkflowReasoning, Name: "work out which service is failing", Tools: []string{"llm"},
				Bind:         map[string]string{"alert": "input.alert"},
				OutputSchema: objSchema(map[string]any{"service": strType()}, "service")},
			{ID: "owner", Kind: cortexdb.WorkflowExecution, After: []string{"triage"}, Tools: []string{"lookup"},
				InputSchema: objSchema(map[string]any{"service": strType()}, "service"), Bind: map[string]string{"service": "triage.output.service"},
				OutputSchema: objSchema(map[string]any{"owner": strType()}, "owner")},
			{ID: "check", Kind: cortexdb.WorkflowValidation, After: []string{"owner"}, Validates: []string{"triage"}, RedoFrom: "triage"},
			{ID: "route", Kind: cortexdb.WorkflowDecision, After: []string{"check"}, Branches: map[string][]string{"page": {"page"}, "wait": {"wait"}}},
			{ID: "page", Kind: cortexdb.WorkflowExecution, After: []string{"route"}, Tools: []string{"memory_save"},
				Bind: map[string]string{"content": "owner.output.owner"}},
			{ID: "wait", Kind: cortexdb.WorkflowReasoning, After: []string{"route"}},
		}})
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	model := &schemaModel{decide: "page", answer: func(string, map[string]any) map[string]any {
		return map[string]any{"service": "checkout"}
	}}
	model.failFirst.Store(true)
	var lookups atomic.Int32
	runner := NewWorkflowRunner(db, WithWorkflowModel(model), WithWorkflowWorkers(3), WithWorkflowIdle(10*time.Millisecond),
		WithWorkflowTool("lookup", func(_ context.Context, args map[string]any) (any, error) {
			lookups.Add(1)
			return map[string]any{"owner": "payments team, for " + args["service"].(string)}, nil
		}))
	inst, err := runner.Start(ctx, cortexdb.WorkflowStartRequest{Workflow: "incident", ID: "i1", Input: map[string]any{"alert": "checkout p99 > 2s"}})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if inst.Status != cortexdb.WorkflowInstanceCompleted {
		t.Fatalf("status %s: %s", inst.Status, inst.Error)
	}
	states := map[string]cortexdb.WorkflowNodeState{}
	for _, n := range inst.Nodes {
		states[n.ID] = n
	}
	if states["route"].Branch != "page" || states["wait"].State != cortexdb.WorkflowSkipped {
		t.Fatalf("route %q, wait %s", states["route"].Branch, states["wait"].State)
	}
	if states["check"].Reworks != 1 || lookups.Load() != 2 {
		t.Fatalf("the failed validation should send the work back once: reworks %d, lookups %d", states["check"].Reworks, lookups.Load())
	}
	// The rework reached the model, and the decision was offered only the
	// declared branches.
	joined := strings.Join(model.prompts, "\n----\n")
	if !strings.Contains(joined, "did not pass validation") || !strings.Contains(joined, "too vague") {
		t.Fatal("the reworked node was not told why")
	}
	if !strings.Contains(joined, "Choose exactly one branch: page, wait") {
		t.Fatal("the decision prompt does not name its branches")
	}
	// The page node's memory_save ran in the store, and the model calls are
	// on the record as calls of the llm tool.
	obs, err := db.ListWorkflowObservations(ctx, cortexdb.WorkflowObservationsRequest{InstanceID: "i1", Kind: cortexdb.WorkflowObsToolEnded, Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	tools := map[string]int{}
	for _, o := range obs.Observations {
		tools[fmt.Sprint(o.Data["tool"])]++
	}
	if tools["llm@1"] != 2 || tools["lookup@1"] != 2 || tools["memory_save@1"] != 1 {
		t.Fatalf("tool calls on the record: %v", tools)
	}
	run, err := db.SummarizeRun(ctx, inst.RunID)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if run.Run.Status != cortexdb.ExecutionDone || run.ByKind[cortexdb.StepKindDecisionPoint] != 1 {
		t.Fatalf("execution graph: %+v", run)
	}
}

func TestWorkflowRunnerReplans(t *testing.T) {
	ctx := context.Background()
	db := openWorkflowDB(t)
	_, err := db.SaveWorkflowDefinition(ctx, cortexdb.WorkflowDefinition{ID: "adapt", Policy: cortexdb.WorkflowReplanning,
		Nodes: []cortexdb.WorkflowNode{
			{ID: "plan", Kind: cortexdb.WorkflowReasoning, OutputSchema: objSchema(map[string]any{"steps": map[string]any{"type": "integer"}}, "steps")},
			{ID: "draft", Kind: cortexdb.WorkflowReasoning, After: []string{"plan"}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	model := &schemaModel{answer: func(prompt string, schema map[string]any) map[string]any {
		if strings.Contains(prompt, `node "plan"`) {
			if _, ok := schema["properties"].(map[string]any)["patch"]; !ok {
				t.Error("a reasoning node under replanning should be offered a patch")
			}
			return map[string]any{"output": map[string]any{"steps": 2},
				"patch": map[string]any{"add": []any{map[string]any{"id": "review", "kind": "reasoning", "after": []any{"draft"}}}, "reason": "needs review"}}
		}
		return map[string]any{"output": map[string]any{}}
	}}
	inst, err := NewWorkflowRunner(db, WithWorkflowModel(model), WithWorkflowIdle(10*time.Millisecond)).
		Start(ctx, cortexdb.WorkflowStartRequest{Workflow: "adapt", ID: "a1"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if inst.Status != cortexdb.WorkflowInstanceCompleted || inst.Revision != 1 {
		t.Fatalf("status %s revision %d: %s", inst.Status, inst.Revision, inst.Error)
	}
	var review *cortexdb.WorkflowNodeState
	for i := range inst.Nodes {
		if inst.Nodes[i].ID == "review" {
			review = &inst.Nodes[i]
		}
	}
	if review == nil || review.State != cortexdb.WorkflowDone || review.AddedIn != 1 {
		t.Fatalf("the added node: %+v", review)
	}
}

func TestWorkflowRunnerFanOut(t *testing.T) {
	ctx := context.Background()
	db := openWorkflowDB(t)
	if _, err := db.RegisterWorkflowTool(ctx, cortexdb.WorkflowTool{Name: "work", Kind: cortexdb.WorkflowToolAPI, InputSchema: map[string]any{"type": "object"}}); err != nil {
		t.Fatal(err)
	}
	nodes := []cortexdb.WorkflowNode{}
	var after []string
	for i := range 10 {
		id := fmt.Sprintf("w%d", i)
		nodes = append(nodes, cortexdb.WorkflowNode{ID: id, Kind: cortexdb.WorkflowExecution, Tools: []string{"work"}})
		after = append(after, id)
	}
	nodes = append(nodes, cortexdb.WorkflowNode{ID: "sum", Kind: cortexdb.WorkflowExecution, After: after, Tools: []string{"work"}})
	if _, err := db.SaveWorkflowPolicy(ctx, cortexdb.WorkflowPolicy{Name: "three", Mode: cortexdb.WorkflowParallel, MaxConcurrency: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveWorkflowDefinition(ctx, cortexdb.WorkflowDefinition{ID: "fan", Policy: "three", Nodes: nodes}); err != nil {
		t.Fatal(err)
	}
	var running, peak atomic.Int32
	work := func(context.Context, map[string]any) (any, error) {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		running.Add(-1)
		return map[string]any{"ok": true}, nil
	}
	inst, err := NewWorkflowRunner(db, WithWorkflowWorkers(8), WithWorkflowIdle(5*time.Millisecond), WithWorkflowTool("work", work)).
		Start(ctx, cortexdb.WorkflowStartRequest{Workflow: "fan", ID: "f1"})
	if err != nil || inst.Status != cortexdb.WorkflowInstanceCompleted {
		t.Fatalf("run: %v %s %s", err, inst.Status, inst.Error)
	}
	if p := peak.Load(); p > 3 || p < 2 {
		t.Fatalf("peak concurrency %d: the policy caps it at 3, eight workers should reach it", p)
	}
}

func TestWorkflowRunnerReportsAFailingTool(t *testing.T) {
	ctx := context.Background()
	db := openWorkflowDB(t)
	if _, err := db.RegisterWorkflowTool(ctx, cortexdb.WorkflowTool{Name: "flaky", Kind: cortexdb.WorkflowToolAPI, InputSchema: map[string]any{"type": "object"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveWorkflowPolicy(ctx, cortexdb.WorkflowPolicy{Name: "retry", Mode: cortexdb.WorkflowSequential, MaxAttempts: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveWorkflowDefinition(ctx, cortexdb.WorkflowDefinition{ID: "flaky", Policy: "retry",
		Nodes: []cortexdb.WorkflowNode{{ID: "call", Kind: cortexdb.WorkflowExecution, Tools: []string{"flaky"}}}}); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	inst, err := NewWorkflowRunner(db, WithWorkflowIdle(5*time.Millisecond), WithWorkflowTool("flaky", func(context.Context, map[string]any) (any, error) {
		if calls.Add(1) < 3 {
			return nil, fmt.Errorf("503")
		}
		return "ok", nil
	})).Start(ctx, cortexdb.WorkflowStartRequest{Workflow: "flaky", ID: "x1"})
	if err != nil || inst.Status != cortexdb.WorkflowInstanceCompleted || inst.Nodes[0].Attempts != 3 {
		t.Fatalf("run: %v %s attempts %d", err, inst.Status, inst.Nodes[0].Attempts)
	}
	if out := inst.Nodes[0].Output; out["result"] != "ok" {
		t.Fatalf("a scalar result is wrapped: %v", out)
	}
}

// --- The execution observer ---------------------------------------------------

// toolLoopLLM calls the lookup tool once, then answers.
type toolLoopLLM struct{ calls atomic.Int32 }

func (l *toolLoopLLM) Generate(context.Context, string, *domain.GenerationOptions) (string, error) {
	return "done", nil
}
func (l *toolLoopLLM) Stream(_ context.Context, _ string, _ *domain.GenerationOptions, cb func(string)) error {
	cb("done")
	return nil
}
func (l *toolLoopLLM) GenerateWithTools(_ context.Context, msgs []domain.Message, tools []domain.ToolDefinition, _ *domain.GenerationOptions) (*domain.GenerationResult, error) {
	l.calls.Add(1)
	for _, m := range msgs {
		if m.Role == "tool" {
			return &domain.GenerationResult{Content: "the owner is payments", FinishReason: "stop"}, nil
		}
	}
	if len(tools) == 0 {
		return &domain.GenerationResult{Content: "done", FinishReason: "stop"}, nil
	}
	return &domain.GenerationResult{ToolCalls: []domain.ToolCall{{ID: "c1", Type: "function",
		Function: domain.FunctionCall{Name: "lookup", Arguments: map[string]interface{}{"service": "checkout"}}}}, FinishReason: "tool_calls"}, nil
}
func (l *toolLoopLLM) StreamWithTools(ctx context.Context, msgs []domain.Message, tools []domain.ToolDefinition, opts *domain.GenerationOptions, cb domain.ToolCallCallback) error {
	res, err := l.GenerateWithTools(ctx, msgs, tools, opts)
	if err != nil {
		return err
	}
	res.Finished = true
	return cb(res)
}
func (l *toolLoopLLM) GenerateStructured(context.Context, string, interface{}, *domain.GenerationOptions) (*domain.StructuredResult, error) {
	return &domain.StructuredResult{Raw: "{}", Valid: true}, nil
}
func (l *toolLoopLLM) RecognizeIntent(context.Context, string) (*domain.IntentResult, error) {
	return &domain.IntentResult{}, nil
}

func TestExecutionObserverRecordsAnAgentRun(t *testing.T) {
	ctx := context.Background()
	db := openWorkflowDB(t)
	home := t.TempDir()
	cfg := &agentconfig.Config{Home: home, RAG: agentconfig.RAGConfig{Enabled: false},
		Memory: agentconfig.MemoryConfig{StoreType: "file", MemoryPath: filepath.Join(home, "data", "memories")}}
	cfg.ApplyHomeLayout()
	obs := NewExecutionObserver(db)
	svc, err := agent.New("ops").WithConfig(cfg).WithLLM(&toolLoopLLM{}).WithObserver(obs).Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	defer svc.Close()
	svc.AddTool("lookup", "Find a service's owner.", objSchema(map[string]any{"service": strType()}, "service"),
		func(context.Context, map[string]interface{}) (interface{}, error) {
			return map[string]any{"owner": "payments"}, nil
		})
	if _, err := svc.Run(ctx, "who owns checkout?"); err != nil {
		t.Fatalf("run: %v", err)
	}
	runs, err := db.ListRuns(ctx, cortexdb.RunQuery{Agent: "ops"})
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs: %v %v", runs, err)
	}
	sum, err := db.SummarizeRun(ctx, runs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Run.Status != cortexdb.ExecutionDone || sum.ByKind[cortexdb.StepKindToolCall] != 1 || sum.ByKind[cortexdb.StepKindLLMCall] < 2 || sum.Open != 0 {
		t.Fatalf("summary: %+v", sum)
	}
	steps, err := db.RunSteps(ctx, runs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var tool cortexdb.Step
	for _, s := range steps {
		if s.Kind == cortexdb.StepKindToolCall {
			tool = s
		}
	}
	if tool.Name != "lookup" || len(tool.Parents) != 1 || !strings.Contains(tool.Input, "checkout") {
		t.Fatalf("tool step: %+v", tool)
	}
	// The turn after the tool consumed its output.
	down, err := db.StepLineage(ctx, tool.ID, cortexdb.LineageDownstream, 0)
	if err != nil || len(down) == 0 || down[0].Step.Kind != cortexdb.StepKindLLMCall {
		t.Fatalf("downstream of the tool: %+v %v", down, err)
	}
}
