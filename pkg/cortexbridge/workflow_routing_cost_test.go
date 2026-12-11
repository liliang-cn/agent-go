package cortexbridge

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/liliang-cn/agent-go/v3/pkg/domain"
	"github.com/liliang-cn/agent-go/v3/pkg/pool"
	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type stubGenFunc func(ctx context.Context, prompt string, schema interface{}, opts *domain.GenerationOptions) (*domain.StructuredResult, error)

func (f stubGenFunc) GenerateStructured(ctx context.Context, prompt string, schema interface{}, opts *domain.GenerationOptions) (*domain.StructuredResult, error) {
	return f(ctx, prompt, schema, opts)
}

func TestWorkflowCascadeRoutingCostAndToolLoop(t *testing.T) {
	ctx := context.Background()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "routing_cost.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.RegisterWorkflowTool(ctx, cortexdb.WorkflowTool{
		Name:        "lookup_latency",
		Kind:        cortexdb.WorkflowToolAPI,
		Effect:      cortexdb.WorkflowEffectRead,
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"svc": map[string]any{"type": "string"}}},
	}); err != nil {
		t.Fatalf("register tool: %v", err)
	}

	thinkOn := true
	if _, err := db.SaveWorkflowDefinition(ctx, cortexdb.WorkflowDefinition{
		ID: "routed_investigation",
		Nodes: []cortexdb.WorkflowNode{
			{
				ID:           "investigate",
				Kind:         cortexdb.WorkflowReasoning,
				Tools:        []string{"lookup_latency"},
				MaxToolTurns: 2,
				Thinking:     &thinkOn,
				Model:        "fast-model",
				OutputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"p99_ms": map[string]any{"type": "number"},
						"note":   map[string]any{"type": "string"},
					},
					"required": []string{"p99_ms", "note"},
				},
			},
			{
				ID:    "classify",
				Kind:  cortexdb.WorkflowReasoning,
				After: []string{"investigate"},
				Bind:  map[string]string{"finding": "investigate.output"},
				Cascade: []cortexdb.WorkflowCascadeTier{
					{Model: "fast-model", Tier: "fast", MinConfidence: 0.85},
					{Model: "strong-model", Tier: "strong"},
				},
				OutputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"severity":   map[string]any{"type": "string"},
						"confidence": map[string]any{"type": "number"},
					},
					"required": []string{"severity", "confidence"},
				},
			},
		},
	}); err != nil {
		t.Fatalf("save workflow: %v", err)
	}

	pricing := pool.NewPricingTable()
	pricing.Set("fast-model", pool.ModelPricing{InputPer1M: 0.20, OutputPer1M: 0.40})
	pricing.Set("strong-model", pool.ModelPricing{InputPer1M: 2.00, OutputPer1M: 8.00})

	var invTurns atomic.Int32
	var sawThinking atomic.Bool
	var toolInvoked atomic.Int32

	fastGen := stubGenFunc(func(ctx context.Context, prompt string, schema interface{}, opts *domain.GenerationOptions) (*domain.StructuredResult, error) {
		if opts != nil && opts.Think != nil && *opts.Think {
			sawThinking.Store(true)
		}
		// Classify node: return low confidence (0.45) to trigger cascade escalation!
		if opts != nil && opts.Model == "fast-model" && invTurns.Load() >= 2 {
			data := map[string]any{"severity": "P2", "confidence": 0.45}
			raw, _ := json.Marshal(data)
			return &domain.StructuredResult{
				Valid: true, Data: data, Raw: string(raw), Model: "fast-model",
				Usage: &domain.TokenUsage{PromptTokens: 1000, CompletionTokens: 200},
			}, nil
		}
		// Investigate node: turn 1 calls lookup_latency, turn 2 returns final structured output.
		turn := invTurns.Add(1)
		var data map[string]any
		if turn == 1 {
			data = map[string]any{
				"action":    "tool_call",
				"tool_name": "lookup_latency",
				"tool_args": map[string]any{"svc": "checkout"},
			}
		} else {
			data = map[string]any{
				"action": "final",
				"final":  map[string]any{"p99_ms": 910, "note": "observed via tool loop"},
			}
		}
		raw, _ := json.Marshal(data)
		return &domain.StructuredResult{
			Valid: true, Data: data, Raw: string(raw), Model: "fast-model",
			Usage: &domain.TokenUsage{PromptTokens: 1000, CompletionTokens: 250},
		}, nil
	})

	strongGen := stubGenFunc(func(ctx context.Context, prompt string, schema interface{}, opts *domain.GenerationOptions) (*domain.StructuredResult, error) {
		data := map[string]any{"severity": "P1", "confidence": 0.96}
		raw, _ := json.Marshal(data)
		return &domain.StructuredResult{
			Valid: true, Data: data, Raw: string(raw), Model: "strong-model",
			Usage: &domain.TokenUsage{PromptTokens: 1500, CompletionTokens: 300},
		}, nil
	})

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	defer func() { _ = tp.Shutdown(ctx) }()

	runner := NewWorkflowRunner(db,
		WithWorkflowTracer(tp),
		WithWorkflowPricing(pricing),
		WithWorkflowNamedModel("fast-model", fastGen),
		WithWorkflowNamedModel("strong-model", strongGen),
		WithWorkflowTool("lookup_latency", func(ctx context.Context, args map[string]any) (any, error) {
			toolInvoked.Add(1)
			return map[string]any{"p99_ms": 910}, nil
		}),
	)

	inst, err := runner.Start(ctx, cortexdb.WorkflowStartRequest{Workflow: "routed_investigation"})
	if err != nil {
		t.Fatalf("start workflow: %v", err)
	}
	if inst.Status != cortexdb.WorkflowInstanceCompleted {
		t.Fatalf("expected completed, got %s (err=%s)", inst.Status, inst.Error)
	}
	if !sawThinking.Load() {
		t.Fatalf("expected per-node Thinking=true propagated into GenerationOptions")
	}
	if toolInvoked.Load() != 1 {
		t.Fatalf("expected reasoning tool loop to invoke lookup_latency once, got %d", toolInvoked.Load())
	}

	nodeOut := map[string]map[string]any{}
	for _, n := range inst.Nodes {
		nodeOut[n.ID] = n.Output
	}
	if nodeOut["classify"]["severity"] != "P1" {
		t.Fatalf("expected escalated strong-model severity P1, got %+v", nodeOut["classify"])
	}

	// Verify OTel escalation event fired.
	foundEscalate := false
	for _, s := range exp.GetSpans() {
		for _, ev := range s.Events {
			if ev.Name == "workflow.llm.escalate" {
				foundEscalate = true
			}
		}
	}
	if !foundEscalate {
		t.Fatalf("expected workflow.llm.escalate OTel event")
	}

	// Verify automatic CostUSD + ModelID + Escalations landed in CortexDB CostStats!
	stats, err := runner.CostStats(ctx, cortexdb.ExecutionCostStatsRequest{Kind: cortexdb.StepKindLLMCall})
	if err != nil {
		t.Fatalf("CostStats: %v", err)
	}
	if stats.TotalCostUSD <= 0 || stats.CostPerSuccessUSD <= 0 || stats.TotalEscalations != 1 {
		t.Fatalf("unexpected CostStats: %+v", stats)
	}

	// Verify ForkFromNode replays only "classify" without re-running "investigate"!
	forked, err := runner.ForkFromNode(ctx, cortexdb.WorkflowForkRequest{
		SourceInstanceID: inst.ID,
		FromNodeID:       "classify",
		Reason:           "re-evaluate classification only",
	})
	if err != nil {
		t.Fatalf("ForkFromNode: %v", err)
	}
	if forked.Status != cortexdb.WorkflowInstanceCompleted {
		t.Fatalf("expected forked completed, got %s", forked.Status)
	}
	if toolInvoked.Load() != 1 {
		t.Fatalf("expected investigate skipped in fork (toolInvoked still 1), got %d", toolInvoked.Load())
	}
}
