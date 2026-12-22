package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liliang-cn/agent-go/v3/pkg/decision"
	"github.com/liliang-cn/agent-go/v3/pkg/domain"
)

type dxMockLLM struct {
	chunks []string
	err    error
}

func (m *dxMockLLM) Generate(context.Context, string, *domain.GenerationOptions) (string, error) {
	if m.err != nil {
		return "", m.err
	}
	return strings.Join(m.chunks, ""), nil
}

func (m *dxMockLLM) Stream(_ context.Context, _ string, _ *domain.GenerationOptions, cb func(string)) error {
	if m.err != nil {
		return m.err
	}
	for _, c := range m.chunks {
		cb(c)
	}
	return nil
}

func (m *dxMockLLM) GenerateWithTools(_ context.Context, _ []domain.Message, _ []domain.ToolDefinition, _ *domain.GenerationOptions) (*domain.GenerationResult, error) {
	if m.err != nil {
		return nil, m.err
	}
	return &domain.GenerationResult{Content: strings.Join(m.chunks, "")}, nil
}

func (m *dxMockLLM) StreamWithTools(_ context.Context, _ []domain.Message, _ []domain.ToolDefinition, _ *domain.GenerationOptions, cb domain.ToolCallCallback) error {
	if m.err != nil {
		return m.err
	}
	for _, c := range m.chunks {
		if err := cb(&domain.GenerationResult{Content: c}); err != nil {
			return err
		}
	}
	return nil
}

func (m *dxMockLLM) GenerateStructured(_ context.Context, _ string, _ interface{}, _ *domain.GenerationOptions) (*domain.StructuredResult, error) {
	if m.err != nil {
		return nil, m.err
	}
	return &domain.StructuredResult{Raw: strings.Join(m.chunks, "")}, nil
}

func (m *dxMockLLM) RecognizeIntent(_ context.Context, _ string) (*domain.IntentResult, error) {
	return &domain.IntentResult{}, nil
}

type dxStubDecisionEngine struct{}

func (dxStubDecisionEngine) Name() string { return "stub" }

func (dxStubDecisionEngine) Decide(_ context.Context, _ string, questions map[string]decision.Question) (map[string]decision.Answer, error) {
	out := make(map[string]decision.Answer, len(questions))
	for k := range questions {
		out[k] = decision.Answer{Confidence: 1.0}
	}
	return out, nil
}

func TestBuilderWithHomeDoesNotMutateEnv(t *testing.T) {
	orig := os.Getenv("AGENTGO_HOME")
	home := filepath.Join(t.TempDir(), "isolated-home")

	svc, err := New("home-test").
		WithHome(home).
		WithLLM(&dxMockLLM{chunks: []string{"hello"}}).
		WithConstraintExtraction(false).
		Build()
	if err != nil {
		t.Fatalf("Build with WithHome: %v", err)
	}
	defer svc.Close()

	if got := os.Getenv("AGENTGO_HOME"); got != orig {
		t.Fatalf("AGENTGO_HOME mutated: got %q want %q", got, orig)
	}
	if _, err := os.Stat(filepath.Join(home, "data", "agentgo.db")); err != nil {
		t.Fatalf("expected agentgo.db inside custom home: %v", err)
	}

	reply, err := svc.Ask(context.Background(), "hi")
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if reply != "hello" {
		t.Fatalf("reply = %q, want %q", reply, "hello")
	}
}

func TestBuilderWithInMemoryCreatesNoFiles(t *testing.T) {
	// Point AGENTGO_HOME at a non-existent directory and verify WithInMemory never creates it.
	untouchedHome := filepath.Join(t.TempDir(), "must-not-exist")
	t.Setenv("AGENTGO_HOME", untouchedHome)

	svc, err := New("inmem-test").
		WithInMemory().
		WithLLM(&dxMockLLM{chunks: []string{"ephemeral"}}).
		WithConstraintExtraction(false).
		Build()
	if err != nil {
		t.Fatalf("Build with WithInMemory: %v", err)
	}
	defer svc.Close()

	if _, err := os.Stat(untouchedHome); !os.IsNotExist(err) {
		t.Fatalf("expected %s not to be created by WithInMemory, stat err=%v", untouchedHome, err)
	}

	reply, err := svc.Ask(context.Background(), "hi")
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if reply != "ephemeral" {
		t.Fatalf("reply = %q, want %q", reply, "ephemeral")
	}
}

func TestBuilderWithModelRoutesOrderIndependent(t *testing.T) {
	// Call WithModelRoutes BEFORE WithDecisionEngine — Build should still wire the router.
	svc, err := New("routes-order").
		WithInMemory().
		WithLLM(&dxMockLLM{chunks: []string{"ok"}}).
		WithModelRoutes(
			ModelRoute{Name: "fast", Model: "fast-model", Description: "quick lookup"},
			ModelRoute{Name: "deep", Model: "deep-model", Description: "deep analysis"},
		).
		WithDecisionEngine(dxStubDecisionEngine{}, 0.5).
		Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer svc.Close()

	if svc.modelRouter == nil {
		t.Fatal("expected modelRouter to be wired even when WithModelRoutes precedes WithDecisionEngine")
	}
}

func TestRAGOptionAlias(t *testing.T) {
	var opt RAGOption = func(c *RAGConfig) { c.ChunkSize = 512 }
	b := New("rag-alias").WithRAG(opt)
	if !b.enableRAG || b.ragCfg.ChunkSize != 512 {
		t.Fatalf("expected RAGOption to configure RAGConfig, got enabled=%v chunkSize=%d", b.enableRAG, b.ragCfg.ChunkSize)
	}
}

func TestStreamIterSuccessAndError(t *testing.T) {
	t.Run("streams chunks", func(t *testing.T) {
		svc, err := New("stream-ok").
			WithInMemory().
			WithLLM(&dxMockLLM{chunks: []string{"hello ", "world"}}).
			WithConstraintExtraction(false).
			Build()
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		defer svc.Close()

		var b strings.Builder
		for chunk, err := range svc.StreamIter(context.Background(), "greet") {
			if err != nil {
				t.Fatalf("StreamIter unexpected error: %v", err)
			}
			b.WriteString(chunk)
		}
		if b.String() != "hello world" {
			t.Fatalf("got %q, want %q", b.String(), "hello world")
		}
	})

	t.Run("propagates error", func(t *testing.T) {
		svc, err := New("stream-err").
			WithInMemory().
			WithLLM(&dxMockLLM{err: errors.New("provider boom")}).
			WithConstraintExtraction(false).
			Build()
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		defer svc.Close()

		var gotErr error
		for _, err := range svc.StreamIter(context.Background(), "greet") {
			if err != nil {
				gotErr = err
				break
			}
		}
		if gotErr == nil {
			t.Fatal("expected StreamIter to propagate error, got nil")
		}
	})

	t.Run("RunStreamIter yields events and error on failure", func(t *testing.T) {
		svc, err := New("run-stream-iter").
			WithInMemory().
			WithLLM(&dxMockLLM{chunks: []string{"hi"}}).
			WithConstraintExtraction(false).
			Build()
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		defer svc.Close()

		sawComplete := false
		for evt, err := range svc.RunStreamIter(context.Background(), "greet") {
			if err != nil {
				t.Fatalf("RunStreamIter error: %v", err)
			}
			if evt.Type == EventTypeComplete {
				sawComplete = true
			}
		}
		if !sawComplete {
			t.Fatal("expected EventTypeComplete from RunStreamIter")
		}
	})
}
