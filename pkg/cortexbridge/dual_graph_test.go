package cortexbridge

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liliang-cn/agent-go/v3/pkg/domain"
	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestRegisterDualGraphToolsMetadata(t *testing.T) {
	db := openWorkflowDB(t)
	sink := newSink()
	if _, err := register(sink, db.GraphRAGTools(), WithAllow(
		"capability_discover",
		"dual_graph_template_list",
		"dual_graph_template_install",
		"verify_claims",
		"check_against_sources",
		"workflow_get",
	)); err != nil {
		t.Fatalf("register: %v", err)
	}
	for _, ro := range []string{
		"capability_discover",
		"dual_graph_template_list",
		"verify_claims",
		"check_against_sources",
		"workflow_get",
	} {
		if !sink.meta[ro].ReadOnly || !sink.meta[ro].ConcurrencySafe {
			t.Errorf("%s should be ReadOnly and ConcurrencySafe, got %+v", ro, sink.meta[ro])
		}
	}
	if sink.meta["dual_graph_template_install"].ReadOnly {
		t.Errorf("dual_graph_template_install should not be ReadOnly")
	}
}

func TestWorkflowRunnerApprovalGate(t *testing.T) {
	ctx := context.Background()
	db := openWorkflowDB(t)

	if _, err := db.RegisterWorkflowTool(ctx, cortexdb.WorkflowTool{
		Name:             "execute_runbook",
		Kind:             cortexdb.WorkflowToolAPI,
		Effect:           cortexdb.WorkflowEffectExternal,
		OperatesOn:       []string{"Service"},
		RequiresApproval: true,
		InputSchema:      objSchema(map[string]any{"service": strType()}, "service"),
	}); err != nil {
		t.Fatalf("register tool: %v", err)
	}
	if _, err := db.SaveWorkflowDefinition(ctx, cortexdb.WorkflowDefinition{
		ID:          "approval-gate-wf",
		InputSchema: objSchema(map[string]any{"service": strType()}, "service"),
		Nodes: []cortexdb.WorkflowNode{
			{
				ID:    "run",
				Kind:  cortexdb.WorkflowExecution,
				Tools: []string{"execute_runbook"},
				Bind:  map[string]string{"service": "input.service"},
			},
		},
	}); err != nil {
		t.Fatalf("save workflow: %v", err)
	}

	// 1. Without WithWorkflowApproval, tool fails closed and handler never runs.
	var calls atomic.Int32
	unapproved := NewWorkflowRunner(db,
		WithWorkflowIdle(10*time.Millisecond),
		WithWorkflowTool("execute_runbook", func(_ context.Context, args map[string]any) (any, error) {
			calls.Add(1)
			return map[string]any{"ok": true}, nil
		}),
	)
	inst, err := unapproved.Start(ctx, cortexdb.WorkflowStartRequest{
		Workflow: "approval-gate-wf",
		Input:    map[string]any{"service": "checkout"},
	})
	if err != nil {
		t.Fatalf("unapproved run: %v", err)
	}
	if inst.Status != cortexdb.WorkflowInstanceFailed {
		t.Fatalf("expected failed status without approval handler, got %s", inst.Status)
	}
	if calls.Load() != 0 {
		t.Fatalf("expected tool handler not to execute without approval, ran %d times", calls.Load())
	}
	if !strings.Contains(inst.Nodes[0].Error, ErrApprovalRequired.Error()) {
		t.Fatalf("expected ErrApprovalRequired in node error, got %q", inst.Nodes[0].Error)
	}

	// 2. With WithWorkflowApproval returning an error, tool is blocked.
	denyErr := errors.New("operator rejected")
	denied := NewWorkflowRunner(db,
		WithWorkflowIdle(10*time.Millisecond),
		WithWorkflowApproval(func(_ context.Context, _ cortexdb.WorkflowClaim, _ cortexdb.WorkflowTool, _ map[string]any) error {
			return denyErr
		}),
		WithWorkflowTool("execute_runbook", func(_ context.Context, args map[string]any) (any, error) {
			calls.Add(1)
			return map[string]any{"ok": true}, nil
		}),
	)
	inst2, err := denied.Start(ctx, cortexdb.WorkflowStartRequest{
		Workflow: "approval-gate-wf",
		Input:    map[string]any{"service": "checkout"},
	})
	if err != nil {
		t.Fatalf("denied run: %v", err)
	}
	if inst2.Status != cortexdb.WorkflowInstanceFailed || calls.Load() != 0 {
		t.Fatalf("expected denied run to fail with 0 calls, status=%s calls=%d", inst2.Status, calls.Load())
	}

	// 3. With WithWorkflowApproval returning nil, tool executes and completes.
	var approvedTool string
	approved := NewWorkflowRunner(db,
		WithWorkflowIdle(10*time.Millisecond),
		WithWorkflowApproval(func(_ context.Context, _ cortexdb.WorkflowClaim, tool cortexdb.WorkflowTool, _ map[string]any) error {
			approvedTool = tool.Name
			return nil
		}),
		WithWorkflowTool("execute_runbook", func(_ context.Context, args map[string]any) (any, error) {
			calls.Add(1)
			return map[string]any{"restarted": args["service"]}, nil
		}),
	)
	inst3, err := approved.Start(ctx, cortexdb.WorkflowStartRequest{
		Workflow: "approval-gate-wf",
		Input:    map[string]any{"service": "checkout"},
	})
	if err != nil {
		t.Fatalf("approved run: %v", err)
	}
	if inst3.Status != cortexdb.WorkflowInstanceCompleted || calls.Load() != 1 || approvedTool != "execute_runbook" {
		t.Fatalf("expected completed run with 1 call, status=%s calls=%d approvedTool=%q", inst3.Status, calls.Load(), approvedTool)
	}
}

func TestWorkflowRunnerAutoValidateAndDualGraphTemplate(t *testing.T) {
	ctx := context.Background()
	db := openWorkflowDB(t)

	// Seed a Service and Environment in the vertical knowledge graph.
	if err := db.Graph().UpsertNode(ctx, &graph.GraphNode{
		ID:         "svc:checkout",
		NodeType:   "Service",
		Content:    "checkout-service",
		Properties: map[string]any{"name": "checkout-service", "env": "prod"},
	}); err != nil {
		t.Fatalf("upsert service: %v", err)
	}
	if err := db.Graph().UpsertNode(ctx, &graph.GraphNode{
		ID:         "env:prod",
		NodeType:   "Environment",
		Content:    "prod",
		Properties: map[string]any{"name": "prod", "env": "prod"},
	}); err != nil {
		t.Fatalf("upsert env: %v", err)
	}
	if err := db.Graph().UpsertEdge(ctx, &graph.GraphEdge{
		ID:         "e:checkout-prod",
		FromNodeID: "svc:checkout",
		ToNodeID:   "env:prod",
		EdgeType:   "DEPLOYED_TO",
	}); err != nil {
		t.Fatalf("upsert edge: %v", err)
	}

	var runbookExecuted atomic.Bool
	var approvalSeen atomic.Bool
	model := &schemaModel{
		decide: "remediate",
		answer: func(prompt string, _ map[string]any) map[string]any {
			if strings.Contains(prompt, `node "gather_context"`) {
				return map[string]any{"context_summary": "checkout-service runs in prod"}
			}
			return map[string]any{
				"root_cause": "bad deployment",
				"claims":     []any{map[string]any{"subject": "checkout-service", "relation": "DEPLOYED_TO", "object": "prod"}},
				"runbook_id": "rb-rollback",
			}
		},
	}

	runner := NewWorkflowRunner(db,
		WithWorkflowModel(model),
		WithWorkflowWorkers(2),
		WithWorkflowIdle(10*time.Millisecond),
		WithWorkflowApproval(func(_ context.Context, _ cortexdb.WorkflowClaim, tool cortexdb.WorkflowTool, _ map[string]any) error {
			approvalSeen.Store(true)
			return nil
		}),
		WithWorkflowNode("collect_signals", func(ctx context.Context, run *NodeRun) (NodeResult, error) {
			metrics, err := run.Call(ctx, "query_metrics", map[string]any{"service_id": run.Claim.Input["service_id"]})
			if err != nil {
				return NodeResult{}, err
			}
			return NodeResult{Output: map[string]any{"signals": metrics}}, nil
		}),
		WithWorkflowNode("apply_runbook", func(ctx context.Context, run *NodeRun) (NodeResult, error) {
			res, err := run.Call(ctx, "execute_runbook", map[string]any{
				"runbook_id": "rb-rollback",
				"service_id": run.Claim.Input["service_id"],
			})
			if err != nil {
				return NodeResult{}, err
			}
			return NodeResult{Output: map[string]any{"result": res}}, nil
		}),
		WithWorkflowTool("query_metrics", func(_ context.Context, args map[string]any) (any, error) {
			return map[string]any{"p99_ms": 2400}, nil
		}),
		WithWorkflowTool("execute_runbook", func(_ context.Context, args map[string]any) (any, error) {
			runbookExecuted.Store(true)
			return map[string]any{"status": "rolled_back"}, nil
		}),
	)

	installed, err := runner.InstallTemplate(ctx, cortexdb.DualGraphTemplateInstallRequest{
		Template: "incident_triage",
	})
	if err != nil {
		t.Fatalf("InstallTemplate: %v", err)
	}

	inst, err := runner.Start(ctx, cortexdb.WorkflowStartRequest{
		Workflow: installed.WorkflowID,
		Input: map[string]any{
			"incident_id": "inc-101",
			"service_id":  "svc:checkout",
			"env":         "prod",
		},
	})
	if err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	if inst.Status != cortexdb.WorkflowInstanceCompleted {
		t.Fatalf("expected completed incident_triage, got %s (err=%s)", inst.Status, inst.Error)
	}
	if !approvalSeen.Load() || !runbookExecuted.Load() {
		t.Fatalf("expected approval gate and runbook execution: approval=%v executed=%v", approvalSeen.Load(), runbookExecuted.Load())
	}

	// verify_diagnosis used AutoValidate=true, so the LLM was NEVER prompted for validation!
	for _, p := range model.prompts {
		if strings.Contains(p, `node "verify_diagnosis"`) {
			t.Fatalf("expected verify_diagnosis to run deterministically with 0 LLM calls, but model received prompt: %s", p)
		}
	}
}

func TestStripOptionalNullsPreservesRequiredAndDropsStrictModeNulls(t *testing.T) {
	schema := map[string]any{
		"type":     "object",
		"required": []any{"root_cause"},
		"properties": map[string]any{
			"root_cause": map[string]any{"type": "string"},
			"runbook_id": map[string]any{"type": "string"},
			"note":       map[string]any{"type": []any{"string", "null"}},
		},
	}
	got := stripOptionalNulls(schema, map[string]any{
		"root_cause": nil, // required -> must remain so schema validation still catches it
		"runbook_id": nil, // optional non-nullable -> dropped
		"note":       nil, // explicitly nullable -> preserved
	})
	if _, ok := got["runbook_id"]; ok {
		t.Fatalf("expected optional non-nullable null runbook_id to be stripped, got %+v", got)
	}
	if _, ok := got["root_cause"]; !ok {
		t.Fatalf("expected required root_cause to be preserved, got %+v", got)
	}
	if _, ok := got["note"]; !ok {
		t.Fatalf("expected nullable note to be preserved, got %+v", got)
	}
}

func TestNodePromptKeepsInputPrefixStableAcrossRework(t *testing.T) {
	base := cortexdb.WorkflowClaim{
		NodeID: "diagnose",
		Name:   "diagnose failure",
		Input:  map[string]any{"context_doc": "stable large prefix", "service": "checkout"},
	}
	p1 := nodePrompt(base, "Analyze carefully.")
	reworked := base
	reworked.Rework = map[string]any{"reason": "claim contradicted"}
	p2 := nodePrompt(reworked, "Analyze carefully.")

	if !strings.HasPrefix(p2, p1) {
		t.Fatalf("expected rework prompt to keep attempt-1 prompt as an exact prefix for KV cache reuse\np1:\n%s\np2:\n%s", p1, p2)
	}
	if !strings.Contains(p2, "claim contradicted") {
		t.Fatalf("expected rework reason appended at end of prompt")
	}
}

type usageAwareModel struct {
	gotSystem []string
	inner     *schemaModel
}

func (m *usageAwareModel) GenerateStructured(ctx context.Context, prompt string, schema interface{}, opts *domain.GenerationOptions) (*domain.StructuredResult, error) {
	if opts != nil {
		m.gotSystem = append(m.gotSystem, opts.SystemPrompt)
	}
	res, err := m.inner.GenerateStructured(ctx, prompt, schema, opts)
	if err != nil {
		return nil, err
	}
	res.Model = "deepseek-flash"
	res.Usage = &domain.TokenUsage{
		PromptTokens:       1000,
		CompletionTokens:   120,
		CachedPromptTokens: 896,
	}
	return res, nil
}

func TestWorkflowRunnerTraceUsageSystemPromptAndApprovalAudit(t *testing.T) {
	ctx := context.Background()
	db := openWorkflowDB(t)

	if _, err := db.RegisterWorkflowTool(ctx, cortexdb.WorkflowTool{
		Name:             "restart_service",
		Kind:             cortexdb.WorkflowToolAPI,
		Effect:           cortexdb.WorkflowEffectExternal,
		OperatesOn:       []string{"Service"},
		RequiresApproval: true,
		InputSchema:      objSchema(map[string]any{"service": strType()}, "service"),
	}); err != nil {
		t.Fatalf("register tool: %v", err)
	}
	if _, err := db.SaveWorkflowDefinition(ctx, cortexdb.WorkflowDefinition{
		ID:          "traced-audited-wf",
		InputSchema: objSchema(map[string]any{"service": strType()}, "service"),
		Nodes: []cortexdb.WorkflowNode{
			{
				ID:           "analyze",
				Kind:         cortexdb.WorkflowReasoning,
				Bind:         map[string]string{"service": "input.service"},
				OutputSchema: objSchema(map[string]any{"target": strType()}, "target"),
			},
			{
				ID:    "act",
				Kind:  cortexdb.WorkflowExecution,
				After: []string{"analyze"},
				Tools: []string{"restart_service"},
				Bind:  map[string]string{"service": "analyze.output.target"},
			},
		},
	}); err != nil {
		t.Fatalf("save workflow: %v", err)
	}

	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer func() { _ = tp.Shutdown(ctx) }()

	model := &usageAwareModel{
		inner: &schemaModel{
			answer: func(string, map[string]any) map[string]any {
				return map[string]any{"target": "checkout"}
			},
		},
	}

	runner := NewWorkflowRunner(db,
		WithWorkflowModel(model),
		WithWorkflowSystemPrompt("Shared workflow domain rules."),
		WithWorkflowTracer(tp),
		WithWorkflowIdle(10*time.Millisecond),
		WithWorkflowApproval(func(_ context.Context, _ cortexdb.WorkflowClaim, _ cortexdb.WorkflowTool, _ map[string]any) error {
			return nil
		}),
		WithWorkflowTool("restart_service", func(_ context.Context, args map[string]any) (any, error) {
			return map[string]any{"restarted": args["service"]}, nil
		}),
	)

	inst, err := runner.Start(ctx, cortexdb.WorkflowStartRequest{
		Workflow: "traced-audited-wf",
		Input:    map[string]any{"service": "checkout"},
	})
	if err != nil || inst.Status != cortexdb.WorkflowInstanceCompleted {
		t.Fatalf("run: status=%s err=%v instErr=%s", inst.Status, err, inst.Error)
	}

	// 1. System prompt forwarded to model.
	if len(model.gotSystem) != 1 || model.gotSystem[0] != "Shared workflow domain rules." {
		t.Fatalf("expected shared system prompt, got %+v", model.gotSystem)
	}

	// 2. OTel spans emitted with token/cache attributes under one shared TraceID.
	spans := recorder.Ended()
	seenSpans := map[string]bool{}
	var traceID string
	var sawCachedAttr bool
	for _, s := range spans {
		seenSpans[s.Name()] = true
		tid := s.SpanContext().TraceID().String()
		if traceID == "" {
			traceID = tid
		} else if tid != traceID {
			t.Errorf("span %s had trace_id %s, want shared %s", s.Name(), tid, traceID)
		}
		for _, a := range s.Attributes() {
			if string(a.Key) == "gen_ai.usage.cached_input_tokens" && a.Value.AsInt64() == 896 {
				sawCachedAttr = true
			}
		}
	}
	for _, want := range []string{"workflow.run", "workflow.node", "workflow.llm", "workflow.tool"} {
		if !seenSpans[want] {
			t.Errorf("missing expected OTel span %q (got %+v)", want, seenSpans)
		}
	}
	if !sawCachedAttr {
		t.Errorf("expected gen_ai.usage.cached_input_tokens=896 on workflow spans")
	}

	// 3. Real token count persisted into CortexDB workflow observations.
	obs, err := db.ListWorkflowObservations(ctx, cortexdb.WorkflowObservationsRequest{
		InstanceID: inst.ID,
		NodeID:     "analyze",
		Kind:       cortexdb.WorkflowObsNodeReported,
	})
	if err != nil || len(obs.Observations) != 1 {
		t.Fatalf("observations: %v (%+v)", err, obs)
	}
	if tok, _ := obs.Observations[0].Data["tokens"].(float64); tok != 1120 {
		t.Fatalf("expected tokens=1120 recorded on analyze report, got %+v", obs.Observations[0].Data)
	}

	// 4. Approval decision persisted into CortexDB's immutable decision ledger.
	decs, err := db.Precedents(ctx, cortexdb.PrecedentsQuery{
		Kind: "approval",
	})
	if err != nil {
		t.Fatalf("Precedents: %v", err)
	}
	if len(decs) == 0 || decs[0].Verdict != "approved" {
		t.Fatalf("expected persisted approval decision, got %+v", decs)
	}
}
