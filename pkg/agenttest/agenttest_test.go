package agenttest_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/liliang-cn/agent-go/v3/pkg/agent"
	"github.com/liliang-cn/agent-go/v3/pkg/agenttest"
)

func TestScriptedLLMToolRoundTrip(t *testing.T) {
	llm := agenttest.Script(
		agenttest.CallTool("echo", map[string]any{"text": "hello"}),
		agenttest.Answer("echoed: hello"),
	)
	svc := agenttest.NewService(t, llm, func(b *agent.Builder) {
		b.WithTool(agenttest.EchoTool())
	})

	res := agenttest.MustRun(t, svc, "please echo hello")
	if res.Text() != "echoed: hello" {
		t.Fatalf("Text() = %q, want %q", res.Text(), "echoed: hello")
	}
	if llm.Calls() != 2 {
		t.Fatalf("Calls() = %d, want 2", llm.Calls())
	}
	if !slices.Contains(llm.ToolNames(), "echo") {
		t.Fatalf("expected echo tool in offered tools: %v", llm.ToolNames())
	}
	if len(llm.LastMessages()) == 0 {
		t.Fatal("expected recorded messages in LastMessages()")
	}
}

func TestScriptedLLMFail(t *testing.T) {
	llm := agenttest.Script(agenttest.Fail(errors.New("invalid request")))
	svc := agenttest.NewService(t, llm)

	res, err := svc.Run(t.Context(), "hi", agent.WithLLMRetries(-1))
	if err == nil && (res == nil || res.Err() == nil) {
		t.Fatal("expected error from scripted failure")
	}
}
