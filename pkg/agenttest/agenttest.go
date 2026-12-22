// Package agenttest provides deterministic, zero-network testing helpers for
// agents, tools, hooks, and extensions built with AgentGo.
//
// Example:
//
//	llm := agenttest.Script(
//		agenttest.CallTool("echo", map[string]any{"text": "hi"}),
//		agenttest.Answer("all done"),
//	)
//	svc := agenttest.NewService(t, llm, func(b *agent.Builder) {
//		b.WithTool(agenttest.EchoTool())
//	})
//	res := agenttest.MustRun(t, svc, "say hi")
//	if res.Text() != "all done" {
//		t.Fatalf("got %q", res.Text())
//	}
package agenttest

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/liliang-cn/agent-go/v3/pkg/agent"
	"github.com/liliang-cn/agent-go/v3/pkg/domain"
)

// Step is one scripted response turn for [ScriptedLLM].
type Step struct {
	Result *domain.GenerationResult
	Err    error
}

// Answer returns a Step that responds with final text and no tool calls.
func Answer(text string) Step {
	return Step{Result: &domain.GenerationResult{Content: text}}
}

// CallTool returns a Step that requests a single tool invocation.
func CallTool(name string, args map[string]any) Step {
	return Step{Result: &domain.GenerationResult{
		ToolCalls: []domain.ToolCall{{
			ID:   "call-" + name,
			Type: "function",
			Function: domain.FunctionCall{
				Name:      name,
				Arguments: args,
			},
		}},
	}}
}

// CallTools returns a Step that requests multiple tool invocations in one turn.
func CallTools(calls ...domain.ToolCall) Step {
	copied := make([]domain.ToolCall, len(calls))
	for i, c := range calls {
		if c.ID == "" {
			c.ID = fmt.Sprintf("call-%d-%s", i+1, c.Function.Name)
		}
		if c.Type == "" {
			c.Type = "function"
		}
		copied[i] = c
	}
	return Step{Result: &domain.GenerationResult{ToolCalls: copied}}
}

// Fail returns a Step that makes the model call return err.
func Fail(err error) Step {
	return Step{Err: err}
}

// ScriptedLLM implements [domain.Generator] by playing back a deterministic
// sequence of [Step] values while recording every round's messages and tools.
// Past the end of the script it repeats the last step so runs terminate cleanly.
type ScriptedLLM struct {
	mu      sync.Mutex
	steps   []Step
	calls   int32
	rounds  [][]domain.Message
	offered [][]domain.ToolDefinition
}

// Script creates a [ScriptedLLM] that plays steps in order.
func Script(steps ...Step) *ScriptedLLM {
	return &ScriptedLLM{steps: append([]Step(nil), steps...)}
}

// Calls returns how many model turns have executed.
func (l *ScriptedLLM) Calls() int {
	return int(atomic.LoadInt32(&l.calls))
}

// Rounds returns a copy of every message list sent to the model, in order.
func (l *ScriptedLLM) Rounds() [][]domain.Message {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([][]domain.Message, len(l.rounds))
	for i, r := range l.rounds {
		out[i] = append([]domain.Message(nil), r...)
	}
	return out
}

// LastMessages returns the message list from the most recent model turn, or nil.
func (l *ScriptedLLM) LastMessages() []domain.Message {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.rounds) == 0 {
		return nil
	}
	last := l.rounds[len(l.rounds)-1]
	return append([]domain.Message(nil), last...)
}

// ToolNames returns the names of the tools offered to the model on its first
// turn (useful for asserting tool registration, allowlists, or denylists).
func (l *ScriptedLLM) ToolNames() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.offered) == 0 {
		return nil
	}
	names := make([]string, 0, len(l.offered[0]))
	for _, td := range l.offered[0] {
		names = append(names, td.Function.Name)
	}
	return names
}

func (l *ScriptedLLM) next() Step {
	idx := int(atomic.AddInt32(&l.calls, 1)) - 1
	if len(l.steps) == 0 {
		return Step{Result: &domain.GenerationResult{}}
	}
	if idx >= len(l.steps) {
		idx = len(l.steps) - 1
	}
	s := l.steps[idx]
	if s.Result != nil {
		cp := *s.Result
		cp.ToolCalls = append([]domain.ToolCall(nil), s.Result.ToolCalls...)
		s.Result = &cp
	}
	return s
}

func (l *ScriptedLLM) record(msgs []domain.Message, tools []domain.ToolDefinition) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rounds = append(l.rounds, append([]domain.Message(nil), msgs...))
	l.offered = append(l.offered, append([]domain.ToolDefinition(nil), tools...))
}

// Generate implements [domain.Generator].
func (l *ScriptedLLM) Generate(_ context.Context, prompt string, _ *domain.GenerationOptions) (string, error) {
	l.record([]domain.Message{{Role: "user", Content: prompt}}, nil)
	s := l.next()
	if s.Err != nil {
		return "", s.Err
	}
	if s.Result == nil {
		return "", nil
	}
	return s.Result.Content, nil
}

// Stream implements [domain.Generator].
func (l *ScriptedLLM) Stream(_ context.Context, prompt string, _ *domain.GenerationOptions, cb func(string)) error {
	l.record([]domain.Message{{Role: "user", Content: prompt}}, nil)
	s := l.next()
	if s.Err != nil {
		return s.Err
	}
	if s.Result != nil && s.Result.Content != "" && cb != nil {
		cb(s.Result.Content)
	}
	return nil
}

// GenerateWithTools implements [domain.Generator].
func (l *ScriptedLLM) GenerateWithTools(_ context.Context, messages []domain.Message, tools []domain.ToolDefinition, _ *domain.GenerationOptions) (*domain.GenerationResult, error) {
	l.record(messages, tools)
	s := l.next()
	if s.Err != nil {
		return nil, s.Err
	}
	if s.Result == nil {
		return &domain.GenerationResult{}, nil
	}
	return s.Result, nil
}

var _ domain.Generator = (*ScriptedLLM)(nil)

// StreamWithTools implements [domain.Generator].
func (l *ScriptedLLM) StreamWithTools(_ context.Context, messages []domain.Message, tools []domain.ToolDefinition, _ *domain.GenerationOptions, cb domain.ToolCallCallback) error {
	l.record(messages, tools)
	s := l.next()
	if s.Err != nil {
		return s.Err
	}
	if s.Result == nil {
		return cb(&domain.GenerationResult{})
	}
	return cb(s.Result)
}

// GenerateStructured implements [domain.Generator].
func (l *ScriptedLLM) GenerateStructured(_ context.Context, prompt string, _ interface{}, _ *domain.GenerationOptions) (*domain.StructuredResult, error) {
	l.record([]domain.Message{{Role: "user", Content: prompt}}, nil)
	s := l.next()
	if s.Err != nil {
		return nil, s.Err
	}
	if s.Result == nil {
		return &domain.StructuredResult{}, nil
	}
	return &domain.StructuredResult{Raw: s.Result.Content}, nil
}

// RecognizeIntent implements [domain.Generator].
func (l *ScriptedLLM) RecognizeIntent(_ context.Context, _ string) (*domain.IntentResult, error) {
	return &domain.IntentResult{}, nil
}

// NewService builds an isolated, in-memory [agent.Service] backed by llm,
// disables pre-run constraint extraction for determinism, applies any optional
// builder configurators, and registers svc.Close with t.Cleanup.
func NewService(t testing.TB, llm domain.Generator, configure ...func(*agent.Builder)) *agent.Service {
	t.Helper()
	b := agent.New("agenttest").
		WithInMemory().
		WithLLM(llm).
		WithConstraintExtraction(false)
	for _, fn := range configure {
		if fn != nil {
			fn(b)
		}
	}
	svc, err := b.Build()
	if err != nil {
		t.Fatalf("agenttest.NewService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	return svc
}

// MustRun executes goal against svc using t.Context() and fails the test if
// the run returns an error.
func MustRun(t testing.TB, svc *agent.Service, goal string, opts ...agent.RunOption) *agent.ExecutionResult {
	t.Helper()
	res, err := svc.Run(t.Context(), goal, opts...)
	if err != nil {
		t.Fatalf("agenttest.MustRun(%q): %v", goal, err)
	}
	if res.Err() != nil {
		t.Fatalf("agenttest.MustRun(%q) result error: %v", goal, res.Err())
	}
	return res
}

// EchoArgs are the typed parameters for [EchoTool].
type EchoArgs struct {
	Text string `json:"text" desc:"Text to echo back" required:"true"`
}

// EchoTool returns a simple read-only typed tool that returns its text argument.
func EchoTool() *agent.Tool {
	return agent.NewTool("echo", "Echo the given text back to the caller",
		func(_ context.Context, a *EchoArgs) (any, error) {
			return a.Text, nil
		},
	).WithReadOnly(true)
}
