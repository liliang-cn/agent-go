package cortexbridge

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/liliang-cn/agent-go/v3/pkg/domain"
	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestWorkflowEvaluatorBackpropAndReflectRetry(t *testing.T) {
	ctx := context.Background()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "evolve.db")))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Seed a fact in vertical graph for Layer 3 Cypher verification.
	_ = db.Graph().UpsertNode(ctx, &graph.GraphNode{ID: "svc:checkout", NodeType: "Service", Content: "checkout-service", Properties: map[string]any{"name": "checkout-service", "timeout_s": 10}})

	if _, err := db.SaveWorkflowPolicy(ctx, cortexdb.WorkflowPolicy{
		Name:             "rework_rrr",
		Mode:             cortexdb.WorkflowSequential,
		OnValidationFail: cortexdb.WorkflowRework,
		MaxRework:        2,
	}); err != nil {
		t.Fatalf("save policy: %v", err)
	}

	if _, err := db.SaveWorkflowDefinition(ctx, cortexdb.WorkflowDefinition{
		ID:     "rrr_wf",
		Policy: "rework_rrr",
		Nodes: []cortexdb.WorkflowNode{
			{
				ID:   "extract",
				Kind: cortexdb.WorkflowReasoning,
				OutputSchema: map[string]any{
					"type":       "object",
					"properties": map[string]any{"amount": map[string]any{"type": "string"}},
					"required":   []string{"amount"},
				},
			},
			{
				ID:    "convert",
				Kind:  cortexdb.WorkflowReasoning,
				After: []string{"extract"},
				Bind:  map[string]string{"amount": "extract.output.amount"},
				OutputSchema: map[string]any{
					"type":       "object",
					"properties": map[string]any{"eur": map[string]any{"type": "string"}},
					"required":   []string{"eur"},
				},
			},
			{
				ID:        "validate_rate",
				Kind:      cortexdb.WorkflowValidation,
				After:     []string{"convert"},
				Validates: []string{"convert"},
				RedoFrom:  "convert",
			},
		},
	}); err != nil {
		t.Fatalf("save wf: %v", err)
	}

	var convertAttempts atomic.Int32
	var valAttempts atomic.Int32
	var sawReflection atomic.Bool

	model := stubGenFunc(func(ctx context.Context, prompt string, schema interface{}, opts *domain.GenerationOptions) (*domain.StructuredResult, error) {
		var data map[string]any
		switch {
		case strings.Contains(prompt, "Identify the exact failure_mode"):
			sawReflection.Store(true)
			data = map[string]any{
				"failure_mode": "REASONING",
				"failure_step": "exchange_rate_lookup",
				"correction":   "Use 0.88 rate instead of 0.95",
			}
		case strings.Contains(prompt, `node "extract"`):
			data = map[string]any{"amount": "$10M"}
		case strings.Contains(prompt, `node "convert"`):
			if convertAttempts.Add(1) == 1 {
				data = map[string]any{"eur": "9.5M"}
			} else {
				data = map[string]any{"eur": "8.8M"}
			}
		case strings.Contains(prompt, `node "validate_rate"`):
			if valAttempts.Add(1) == 1 {
				data = map[string]any{"passed": false, "reason": "wrong exchange rate 0.95; expected 0.88"}
			} else {
				data = map[string]any{"passed": true, "reason": "rate 0.88 verified"}
			}
		}
		raw, _ := json.Marshal(data)
		return &domain.StructuredResult{Valid: true, Data: data, Raw: string(raw), Model: "stub"}, nil
	})

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	defer func() { _ = tp.Shutdown(ctx) }()

	runner := NewWorkflowRunner(db,
		WithWorkflowModel(model),
		WithWorkflowTracer(tp),
		WithWorkflowReflectRetry(true),
	)

	inst, err := runner.Start(ctx, cortexdb.WorkflowStartRequest{Workflow: "rrr_wf"})
	if err != nil {
		t.Fatalf("start rrr_wf: %v", err)
	}
	if inst.Status != cortexdb.WorkflowInstanceCompleted {
		t.Fatalf("expected completed after RRR rework, got %s (err=%s)", inst.Status, inst.Error)
	}
	if !sawReflection.Load() {
		t.Fatalf("expected WithWorkflowReflectRetry to generate reflection on rework")
	}

	// Verify an AgentExperience was saved from the successful reflect-retry recovery.
	exps, err := db.RecallExperiences(ctx, cortexdb.ExperienceRecallRequest{TaskType: "convert"})
	if err != nil || len(exps.Experiences) == 0 {
		t.Fatalf("expected saved experience from reflect-retry, got err=%v exps=%+v", err, exps)
	}

	// Run 4-layer WorkflowEvaluator + Neighbor-Aware SemanticBackprop!
	judge := stubGenFunc(func(ctx context.Context, prompt string, schema interface{}, opts *domain.GenerationOptions) (*domain.StructuredResult, error) {
		var data map[string]any
		switch {
		case strings.Contains(prompt, "retrieved context"):
			data = map[string]any{"sufficient": true, "confidence": 0.96, "missing_information": []any{}}
		case strings.Contains(prompt, "pinpoint the exact fault_node_id"):
			data = map[string]any{
				"overall_verdict":    cortexdb.EvalVerdictFailure,
				"failure_type":       cortexdb.EvalFailureReasoning,
				"fault_node_id":      "convert",
				"knowledge_index":    0.92,
				"low_infogain_steps": []any{2},
				"diagnosis":          "used stale rate 0.95 instead of 0.88",
			}
		case strings.Contains(prompt, `"target_node": "extract"`):
			data = map[string]any{"feedback": "Extraction of $10M was accurate; error originated downstream in convert.", "no_change_needed": true}
		case strings.Contains(prompt, `"target_node": "convert"`):
			data = map[string]any{"feedback": "Lookup the year-specific FX rate before multiplying.", "no_change_needed": false}
		case strings.Contains(prompt, "evidence-grounded amendment"):
			data = map[string]any{"instructions": "Always fetch live FX rate before converting.", "reason": "prevent stale rate errors"}
		}
		raw, _ := json.Marshal(data)
		return &domain.StructuredResult{Valid: true, Data: data, Raw: string(raw), Model: "judge"}, nil
	})

	evaluator := NewWorkflowEvaluator(db, judge)
	rep, err := evaluator.EvaluateInstance(ctx, EvalInstanceRequest{
		InstanceID:      inst.ID,
		TaskCategory:    "fx_conversion",
		ExpectedOutcome: "8.8M EUR",
		VerifyCypher:    `MATCH (s:Service {name: "checkout-service"}) RETURN s.timeout_s`,
		ExpectedCypher:  "10",
	})
	if err != nil {
		t.Fatalf("EvaluateInstance: %v", err)
	}
	if rep.RecommendedIntervention != cortexdb.InterventionPromptRefinement || rep.TIRComposite != 1.0 {
		t.Fatalf("unexpected diagnostic report: %+v", rep)
	}

	fbs, err := evaluator.SemanticBackprop(ctx, inst.ID, rep)
	if err != nil || len(fbs) != 2 {
		t.Fatalf("SemanticBackprop: err=%v fbs=%+v", err, fbs)
	}
	if fbs[0].TargetNode != "convert" || fbs[0].NoChangeNeeded {
		t.Fatalf("expected convert to need change, got %+v", fbs[0])
	}
	if fbs[1].TargetNode != "extract" || !fbs[1].NoChangeNeeded {
		t.Fatalf("expected neighbor extract to have no_change_needed=true, got %+v", fbs[1])
	}

	// Test AmendSkillFromFailures end-to-end.
	_, _ = db.SaveSkill(ctx, cortexdb.SkillSaveRequest{
		Name:         "fx_convert_skill",
		Description:  "Convert USD revenue figures into EUR",
		Instructions: "Multiply by 0.95.",
		Quality:      cortexdb.SkillQuality{Safety: 0.9, Completeness: 0.9, Executability: 0.9, Maintainability: 0.9, CostAwareness: 0.9},
	})
	_, _ = db.ObserveSkill(ctx, cortexdb.SkillObserveRequest{SkillName: "fx_convert_skill", Outcome: "failure", Error: "stale rate 0.95"})
	amended, err := evaluator.AmendSkillFromFailures(ctx, "fx_convert_skill")
	if err != nil || amended.Revision != 2 || !strings.Contains(amended.Instructions, "live FX rate") {
		t.Fatalf("AmendSkillFromFailures: err=%v rec=%+v", err, amended)
	}
}
