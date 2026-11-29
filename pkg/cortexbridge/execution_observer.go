package cortexbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/liliang-cn/agent-go/v3/pkg/agent"
	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

// ExecutionObserver writes an agent's runs into CortexDB's execution graph as
// they happen: the run is an AgentRun, each model turn an LLMCall step, each
// tool call a ToolCall step, each sub-agent a SubAgent step, joined by
// TRIGGERED edges in the order outputs were consumed — a model turn triggers
// the tools it called, and those tools trigger the next turn. Steps are
// written before the work (begin) and rewritten after it (end), so a crash
// still leaves what was attempted.
//
//	obs := cortexbridge.NewExecutionObserver(db)
//	svc, _ := agent.New("ops").WithObserver(obs).Build()
//
// Afterwards execution_run_get, execution_step_lineage and Cypher read the
// run like any other.
type ExecutionObserver struct {
	agent.BaseObserver
	db     *cortexdb.DB
	logger *slog.Logger
	prefix string

	mu   sync.Mutex
	runs map[string]*observedRun
}

type observedRun struct {
	id string
	// lastModel is the latest model turn; tools since it are the turn's.
	lastModel string
	// fed are the steps whose output the next model turn reads.
	fed   []string
	calls map[string]string // tool call id -> step id
	subs  map[string]string // sub-agent id -> step id
	seq   int
}

// ExecutionObserverOption configures NewExecutionObserver.
type ExecutionObserverOption func(*ExecutionObserver)

// WithExecutionLogger logs writes the execution graph refused (default
// slog.Default). An observer cannot fail a run, so this is where they go.
func WithExecutionLogger(l *slog.Logger) ExecutionObserverOption {
	return func(o *ExecutionObserver) {
		if l != nil {
			o.logger = l
		}
	}
}

// WithExecutionRunPrefix sets the prefix of run ids (default "agent-go:"):
// the run of agent-go run R is <prefix>R.
func WithExecutionRunPrefix(prefix string) ExecutionObserverOption {
	return func(o *ExecutionObserver) { o.prefix = prefix }
}

// NewExecutionObserver makes an observer that records into db.
func NewExecutionObserver(db *cortexdb.DB, opts ...ExecutionObserverOption) *ExecutionObserver {
	o := &ExecutionObserver{db: db, logger: slog.Default(), prefix: "agent-go:", runs: map[string]*observedRun{}}
	for _, opt := range opts {
		opt(o)
	}
	return o
}

var (
	_ agent.Observer    = (*ExecutionObserver)(nil)
	_ agent.RunObserver = (*ExecutionObserver)(nil)
)

func runKey(runID, taskID string) string {
	if runID != "" {
		return runID
	}
	return taskID
}

// OnRunBegin opens the run.
func (o *ExecutionObserver) OnRunBegin(ctx context.Context, info agent.RunStartInfo) {
	key := runKey(info.RunID, info.TaskID)
	if key == "" {
		return
	}
	attrs := map[string]any{}
	for k, v := range map[string]string{"agent_go_run": info.RunID, "agent_go_task": info.TaskID, "session_id": info.SessionID,
		"trace_id": info.TraceID, "model": info.Model} {
		if v != "" {
			attrs[k] = v
		}
	}
	run, err := o.db.StartRun(context.WithoutCancel(ctx), cortexdb.RunStart{ID: o.prefix + key,
		Task: firstNonEmpty(strings.TrimSpace(info.Goal), info.AgentName, "agent run"), Agent: info.AgentName, Attributes: attrs})
	if err != nil {
		o.logger.Warn("execution graph: start run", "run", key, "err", err)
		return
	}
	o.mu.Lock()
	o.runs[key] = &observedRun{id: run.ID, calls: map[string]string{}, subs: map[string]string{}}
	o.mu.Unlock()
}

// OnRunFinish closes it.
func (o *ExecutionObserver) OnRunFinish(ctx context.Context, info agent.RunEndInfo) {
	key := runKey(info.RunID, info.TaskID)
	o.mu.Lock()
	r := o.runs[key]
	delete(o.runs, key)
	o.mu.Unlock()
	if r == nil {
		return
	}
	status := cortexdb.ExecutionDone
	if info.Err != "" {
		status = cortexdb.ExecutionFailed
	}
	_, err := o.db.FinishRun(context.WithoutCancel(ctx), r.id, cortexdb.RunEnd{Status: status,
		Outcome:    truncate(firstNonEmpty(info.Err, info.Outcome), 2000),
		Attributes: map[string]any{"stop_reason": string(info.StopReason), "rounds": info.Rounds, "duration_ms": info.Duration.Milliseconds()}})
	if err != nil {
		o.logger.Warn("execution graph: finish run", "run", r.id, "err", err)
	}
}

// begin writes a step of run key, under the lock's bookkeeping.
func (o *ExecutionObserver) begin(ctx context.Context, key, kind, name, input string, parents func(*observedRun) []string, attrs map[string]any) (string, *observedRun) {
	o.mu.Lock()
	r := o.runs[key]
	if r == nil {
		o.mu.Unlock()
		return "", nil
	}
	r.seq++
	id := fmt.Sprintf("%s/%s-%04d", r.id, strings.ToLower(kind), r.seq)
	ps := parents(r)
	o.mu.Unlock()
	if _, err := o.db.BeginStep(context.WithoutCancel(ctx), cortexdb.StepStart{RunID: r.id, ID: id, Kind: kind, Name: name,
		Parents: ps, Input: input, Attributes: attrs}); err != nil {
		o.logger.Warn("execution graph: begin step", "run", r.id, "kind", kind, "err", err)
		return "", nil
	}
	return id, r
}

func (o *ExecutionObserver) end(ctx context.Context, step string, end cortexdb.StepEnd) {
	if step == "" {
		return
	}
	if _, err := o.db.EndStep(context.WithoutCancel(ctx), step, end); err != nil {
		o.logger.Warn("execution graph: end step", "step", step, "err", err)
	}
}

// OnModelStart begins an LLMCall step, triggered by what the turn reads: the
// tools and sub-agents that answered since the last turn.
func (o *ExecutionObserver) OnModelStart(ctx context.Context, info agent.ModelInfo) {
	key := runKey(info.RunID, info.TaskID)
	attrs := map[string]any{"round": info.Round, "messages": info.Messages, "tools_offered": info.Tools}
	if info.Model != "" {
		attrs["model"] = info.Model
	}
	id, r := o.begin(ctx, key, cortexdb.StepKindLLMCall, firstNonEmpty(info.Purpose, "model turn"), "", func(r *observedRun) []string {
		ps := r.fed
		if len(ps) == 0 && r.lastModel != "" {
			ps = []string{r.lastModel}
		}
		r.fed = nil
		return ps
	}, attrs)
	if r == nil {
		return
	}
	o.mu.Lock()
	r.lastModel = id
	r.calls["model:"+firstNonEmpty(info.SpanID, fmt.Sprint(info.Round))] = id
	o.mu.Unlock()
}

// OnModelEnd ends it with what the turn cost.
func (o *ExecutionObserver) OnModelEnd(ctx context.Context, info agent.ModelInfo, res *agent.ModelResult, err error) {
	key := runKey(info.RunID, info.TaskID)
	o.mu.Lock()
	var step string
	if r := o.runs[key]; r != nil {
		k := "model:" + firstNonEmpty(info.SpanID, fmt.Sprint(info.Round))
		step = r.calls[k]
		delete(r.calls, k)
	}
	o.mu.Unlock()
	end := cortexdb.StepEnd{Status: cortexdb.ExecutionDone}
	if res != nil {
		end.Output = truncate(res.Content, 4000)
		end.LatencyMS = res.DurationMs
		end.Tokens = int64(res.TokensUsed)
		end.Attributes = map[string]any{"tool_calls": res.ToolCalls}
		if res.Model != "" {
			end.Attributes["model"] = res.Model
		}
	}
	if err != nil {
		end.Status, end.Error = cortexdb.ExecutionFailed, err.Error()
	}
	o.end(ctx, step, end)
}

// OnToolStart begins a ToolCall step, triggered by the model turn that
// called it.
func (o *ExecutionObserver) OnToolStart(ctx context.Context, info agent.ToolInfo) {
	key := runKey(info.RunID, info.TaskID)
	args := ""
	if len(info.Args) > 0 {
		b, _ := json.Marshal(info.Args)
		args = truncate(string(b), 4000)
	}
	id, r := o.begin(ctx, key, cortexdb.StepKindToolCall, info.Tool, args, func(r *observedRun) []string {
		if r.lastModel == "" {
			return nil
		}
		return []string{r.lastModel}
	}, map[string]any{"tool_call_id": info.CallID})
	if r == nil {
		return
	}
	o.mu.Lock()
	r.calls["tool:"+info.CallID] = id
	o.mu.Unlock()
}

// OnToolEnd ends it; the next model turn reads its result.
func (o *ExecutionObserver) OnToolEnd(ctx context.Context, info agent.ToolInfo, result any, err error) {
	key := runKey(info.RunID, info.TaskID)
	o.mu.Lock()
	var step string
	if r := o.runs[key]; r != nil {
		step = r.calls["tool:"+info.CallID]
		delete(r.calls, "tool:"+info.CallID)
		if step != "" {
			r.fed = append(r.fed, step)
		}
	}
	o.mu.Unlock()
	end := cortexdb.StepEnd{Status: cortexdb.ExecutionDone, Output: truncate(stringify(result), 4000)}
	if err != nil {
		end.Status, end.Error = cortexdb.ExecutionFailed, err.Error()
	}
	o.end(ctx, step, end)
}

// OnSubAgentStart begins a SubAgent step.
func (o *ExecutionObserver) OnSubAgentStart(ctx context.Context, info agent.SubAgentInfo) {
	key := runKey(info.RunID, info.ParentTaskID)
	id, r := o.begin(ctx, key, "SubAgent", firstNonEmpty(info.Name, info.SubAgentID), truncate(info.Goal, 4000), func(r *observedRun) []string {
		if r.lastModel == "" {
			return nil
		}
		return []string{r.lastModel}
	}, map[string]any{"sub_agent_id": info.SubAgentID, "sub_agent_kind": info.Kind})
	if r == nil {
		return
	}
	o.mu.Lock()
	r.subs[info.SubAgentID] = id
	o.mu.Unlock()
}

// OnSubAgentEnd ends it.
func (o *ExecutionObserver) OnSubAgentEnd(ctx context.Context, info agent.SubAgentInfo, result any, err error) {
	key := runKey(info.RunID, info.ParentTaskID)
	o.mu.Lock()
	var step string
	if r := o.runs[key]; r != nil {
		step = r.subs[info.SubAgentID]
		delete(r.subs, info.SubAgentID)
		if step != "" {
			r.fed = append(r.fed, step)
		}
	}
	o.mu.Unlock()
	end := cortexdb.StepEnd{Status: cortexdb.ExecutionDone, Output: truncate(stringify(result), 4000)}
	if err != nil {
		end.Status, end.Error = cortexdb.ExecutionFailed, err.Error()
	}
	o.end(ctx, step, end)
}

func stringify(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
