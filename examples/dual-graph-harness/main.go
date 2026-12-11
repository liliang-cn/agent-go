// Package main demonstrates the full Dual-Graph Agent Harness combining
// CortexDB (vertical knowledge graph, memory lifecycle, evaluation/skill graph,
// and governance) with agent-go (WorkflowRunner, model routing, USD cost
// accounting, 4-layer evaluation, semantic backprop, and SharedFindingBus).
//
// Usage:
//
//	# Live mode (uses DEEPSEEK_API_KEY with deepseek-flash by default, or OPENAI_API_KEY):
//	go run ./examples/dual-graph-harness
//
//	# Force offline deterministic mode (no API key required):
//	HARNESS_OFFLINE=1 go run ./examples/dual-graph-harness
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/liliang-cn/agent-go/v3/pkg/cortexbridge"
	"github.com/liliang-cn/agent-go/v3/pkg/domain"
	"github.com/liliang-cn/agent-go/v3/pkg/pool"
	"github.com/liliang-cn/agent-go/v3/pkg/providers"
	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	llm, modelName, mode := buildModel()
	fmt.Printf("=== Dual-Graph Agent Harness Demo (%s · model=%s) ===\n\n", mode, modelName)

	tmpDir, err := os.MkdirTemp("", "dual-graph-harness-*")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	dbPath := filepath.Join(tmpDir, "harness.db")
	db, err := cortexdb.Open(cortexdb.DefaultConfig(dbPath))
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	// -------------------------------------------------------------------------
	// 1. Seed Vertical Knowledge Graph (Domain + Subject + noisy hub + PII node)
	// -------------------------------------------------------------------------
	seedGraph(ctx, db)
	fmt.Println("[1/6] Vertical KG seeded (Domain + Subject layers, dependency path + noisy hub, PII subject)")

	// -------------------------------------------------------------------------
	// 2. Register Skills, Tools, and Horizontal Workflow DAG
	// -------------------------------------------------------------------------
	if _, err := db.SaveSkill(ctx, cortexdb.SkillSaveRequest{
		Name:         "diagnose-db-latency",
		Description:  "Diagnose checkout to payments-db latency spikes",
		Instructions: "1. Inspect flow-scored dependency paths. 2. Check live connection pool metrics.",
		Quality: cortexdb.SkillQuality{
			Safety: 0.95, Completeness: 0.9, Executability: 0.95, Maintainability: 0.9, CostAwareness: 0.9,
		},
	}); err != nil {
		log.Fatal(err)
	}

	if _, err := db.RegisterWorkflowTool(ctx, cortexdb.WorkflowTool{
		Name:        "check_pool_metrics",
		Kind:        cortexdb.WorkflowToolAPI,
		Effect:      cortexdb.WorkflowEffectRead,
		Description: "Return live connection pool saturation metrics for a service",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"service": map[string]any{"type": "string"}}},
	}); err != nil {
		log.Fatal(err)
	}
	if _, err := db.RegisterWorkflowTool(ctx, cortexdb.WorkflowTool{
		Name:             "scale_pool",
		Kind:             cortexdb.WorkflowToolAPI,
		Effect:           cortexdb.WorkflowEffectExternal,
		RequiresApproval: true,
		Description:      "Scale database connection pool size",
		InputSchema:      map[string]any{"type": "object", "properties": map[string]any{"target_size": map[string]any{"type": "integer"}}},
	}); err != nil {
		log.Fatal(err)
	}

	if _, err := db.SaveWorkflowDefinition(ctx, cortexdb.WorkflowDefinition{
		ID: "sre_latency_harness",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"from": map[string]any{"type": "string"}, "to": map[string]any{"type": "string"}},
			"required":   []string{"from", "to"},
		},
		Nodes: []cortexdb.WorkflowNode{
			{
				ID:           "diagnose",
				Kind:         cortexdb.WorkflowReasoning,
				Model:        modelName,
				Tools:        []string{"check_pool_metrics"},
				MaxToolTurns: 2,
				Bind:         map[string]string{"from": "input.from", "to": "input.to"},
				Memory: cortexdb.WorkflowMemory{
					Reads: []cortexdb.WorkflowMemoryOp{
						{
							Op: "paths",
							As: "dep_paths",
							Args: map[string]any{
								"node_ids":     []any{"{{input.from}}", "{{input.to}}"},
								"scoring_mode": "flow",
								"order":        "reliability_asc",
							},
						},
					},
				},
				OutputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"root_cause": map[string]any{"type": "string"},
						"confidence": map[string]any{"type": "number"},
					},
					"required": []string{"root_cause", "confidence"},
				},
			},
			{
				ID:    "remediate",
				Kind:  cortexdb.WorkflowExecution,
				After: []string{"diagnose"},
				Tools: []string{"scale_pool"},
			},
		},
	}); err != nil {
		log.Fatal(err)
	}

	// -------------------------------------------------------------------------
	// 3. Run Workflow: Flow Paths + Tool Loop + Approval + SharedFindingBus + Cost
	// -------------------------------------------------------------------------
	bus := cortexbridge.NewSharedFindingBus()
	bus.Subscribe("audit-observer", "remediation")
	var poolMetricCalls atomic.Int32

	runner := cortexbridge.NewWorkflowRunner(db,
		cortexbridge.WithWorkflowModel(llm),
		cortexbridge.WithWorkflowPricing(pool.DefaultPricingTable()),
		cortexbridge.WithWorkflowReflectRetry(true),
		cortexbridge.WithWorkflowAccessRole("sre-oncall"),
		cortexbridge.WithWorkflowRetentionPolicy("soc2-365d"),
		cortexbridge.WithWorkflowSharedBus(bus),
		cortexbridge.WithWorkflowSystemPrompt("You are a concise SRE diagnostic assistant. Always call check_pool_metrics first before returning action=\"final\"."),
		cortexbridge.WithWorkflowApproval(func(ctx context.Context, claim cortexdb.WorkflowClaim, tool cortexdb.WorkflowTool, args map[string]any) error {
			fmt.Printf("      [Approval Gate] approved %s args=%v\n", tool.Name, args)
			return nil
		}),
		cortexbridge.WithWorkflowTool("check_pool_metrics", func(ctx context.Context, args map[string]any) (any, error) {
			poolMetricCalls.Add(1)
			return map[string]any{"service": "checkout-service", "pool_saturation_pct": 99.1, "active_conns": 100}, nil
		}),
		cortexbridge.WithWorkflowTool("scale_pool", func(ctx context.Context, args map[string]any) (any, error) {
			return map[string]any{"scaled_to": 200, "status": "ok"}, nil
		}),
		cortexbridge.WithWorkflowNode("remediate", func(ctx context.Context, run *cortexbridge.NodeRun) (cortexbridge.NodeResult, error) {
			out, err := run.Call(ctx, "scale_pool", map[string]any{"target_size": 200})
			if err != nil {
				return cortexbridge.NodeResult{}, err
			}
			run.SharedBus().Publish("remediate", "remediation", map[string]any{"scaled_to": 200})
			return cortexbridge.NodeResult{Output: out.(map[string]any)}, nil
		}),
	)

	t0 := time.Now()
	inst, err := runner.Start(ctx, cortexdb.WorkflowStartRequest{
		Workflow: "sre_latency_harness",
		Input:    map[string]any{"from": "domain:checkout", "to": "domain:payments_db"},
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("[2/6] Workflow completed in %v (status=%s, pool_metric_calls=%d)\n",
		time.Since(t0).Round(time.Millisecond), inst.Status, poolMetricCalls.Load())
	for _, n := range inst.Nodes {
		fmt.Printf("      node=%-10s state=%-9s output=%v\n", n.ID, n.State, n.Output)
	}

	costStats, err := runner.CostStats(ctx, cortexdb.ExecutionCostStatsRequest{Kind: cortexdb.StepKindLLMCall})
	if err != nil {
		log.Fatal(err)
	}
	callsBeforeFork := poolMetricCalls.Load()
	forked, err := runner.ForkFromNode(ctx, cortexdb.WorkflowForkRequest{
		SourceInstanceID: inst.ID,
		FromNodeID:       "remediate",
		Reason:           "replay remediation from checkpoint without re-running diagnose",
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("[3/6] Cost & Checkpoint Replay: calls=%d tokens=%d total=$%.6f cost/success=$%.6f | fork=%s reused_diagnose=%v\n",
		costStats.TotalCalls, costStats.TotalTokens, costStats.TotalCostUSD, costStats.CostPerSuccessUSD,
		forked.ID, poolMetricCalls.Load() == callsBeforeFork)

	// -------------------------------------------------------------------------
	// 4. Self-Evaluation (4-Layer Autopsy) + Skill Self-Amendment
	// -------------------------------------------------------------------------
	eval := cortexbridge.NewWorkflowEvaluator(db, llm)
	rep, err := eval.EvaluateInstance(ctx, cortexbridge.EvalInstanceRequest{
		InstanceID:      inst.ID,
		TaskCategory:    "sre_latency_diagnosis",
		ExpectedOutcome: "Identify checkout-service connection pool saturation and scale pool to 200",
		VerifyCypher:    `MATCH (s:Service {name: "checkout-service"}) RETURN s.timeout_s`,
		ExpectedCypher:  "10",
	})
	if err != nil {
		log.Fatal(err)
	}
	_, _ = db.ObserveSkill(ctx, cortexdb.SkillObserveRequest{
		SkillName: "diagnose-db-latency",
		Outcome:   "failure",
		Error:     "forgot to inspect pool saturation threshold above 95%",
	})
	amended, err := eval.AmendSkillFromFailures(ctx, "diagnose-db-latency")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("[4/6] Evaluation & Skill Evolution: verdict=%s intervention=%s tir=%.2f | skill=%s rev=%d\n",
		rep.OverallVerdict, rep.RecommendedIntervention, rep.TIRComposite, amended.Name, amended.Revision)

	// -------------------------------------------------------------------------
	// 5. Memory Lifecycle, Subject->Domain Linking, and Graph Health
	// -------------------------------------------------------------------------
	linkResp, err := db.LinkSubjectToDomain(ctx, cortexdb.SubjectLinkRequest{MinConfidence: 0.7})
	if err != nil {
		log.Fatal(err)
	}
	_, _ = db.SaveMemory(ctx, cortexdb.MemorySaveRequest{
		MemoryID:   "mem-sre-pool",
		Content:    "Scale payments_db pool when saturation exceeds 95%",
		Importance: 0.92,
	})
	maint, err := runner.RunIdleMaintenance(ctx, cortexdb.IdleMaintenanceRequest{CoreLimit: 10, RefreshPageRank: true})
	if err != nil {
		log.Fatal(err)
	}
	health, err := db.GraphHealth(ctx, cortexdb.GraphHealthOptions{})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("[5/6] Memory & Graph Lifecycle: subject_links=%d core_memories=%d pagerank_refreshed=%v live_nodes=%d\n",
		linkResp.LinkedCount, maint.Tiering.CoreCount, maint.PageRankRefreshed, health.Freshness.LiveNodes)

	// -------------------------------------------------------------------------
	// 6. Governance Audit, SharedFindingBus, Subgraph RBAC & PII Erasure
	// -------------------------------------------------------------------------
	needReview := true
	audit, err := runner.AuditGovernance(ctx, cortexdb.ExecutionAuditRequest{
		AccessRole:          "sre-oncall",
		RetentionPolicy:     "soc2-365d",
		HumanReviewRequired: &needReview,
	})
	if err != nil {
		log.Fatal(err)
	}
	busMsgs := bus.Poll("audit-observer")

	rbacCtx := cortexdb.WithSubgraphPolicy(ctx, &cortexdb.SubgraphPolicy{
		DenyReadProperties: map[string][]string{"Person": {"salary", "email"}},
	})
	rawAlice, err := db.Graph().GetNode(ctx, "user:alice")
	if err != nil {
		log.Fatal(err)
	}
	sanitized := cortexdb.SanitizeGraphNodes(rbacCtx, []*graph.GraphNode{rawAlice})
	_, salaryVisible := sanitized[0].Properties["salary"]

	pseudo, err := db.PseudonymizeSubject(ctx, cortexdb.PseudonymizeRequest{
		SubjectKey: "alice@example.com",
		PII:        map[string]any{"name": "Alice Smith", "email": "alice@example.com"},
	})
	if err != nil {
		log.Fatal(err)
	}
	_ = db.Graph().UpsertNode(ctx, &graph.GraphNode{ID: pseudo.UUID, NodeType: "Customer", Content: pseudo.UUID})
	erased, err := db.EraseSubject(ctx, cortexdb.EraseSubjectRequest{UUID: pseudo.UUID, Mode: "hard"})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("[6/6] Governance & Multi-Agent Bus: human_reviewed_steps=%d bus_events=%d rbac_salary_visible=%v pii_erased_nodes=%d\n",
		audit.Count, len(busMsgs), salaryVisible, erased.NodesDeleted)
	fmt.Println("\nDone! Inspect all primitives in pkg/cortexbridge and github.com/liliang-cn/cortexdb/v2.")
}

func seedGraph(ctx context.Context, db *cortexdb.DB) {
	for _, n := range []*graph.GraphNode{
		{ID: "domain:checkout", NodeType: "Service", Content: "checkout-service", Properties: map[string]any{"name": "checkout-service", "timeout_s": 10, "_layer": "domain"}},
		{ID: "subj:checkout", NodeType: "Service", Content: "checkout-service", Properties: map[string]any{"name": "checkout-service", "_layer": "subject"}},
		{ID: "domain:stripe", NodeType: "Library", Content: "stripe-python", Properties: map[string]any{"name": "stripe-python", "_layer": "domain"}},
		{ID: "domain:payments_db", NodeType: "Database", Content: "payments-db", Properties: map[string]any{"name": "payments-db", "_layer": "domain"}},
		{ID: "entity:hub_logger", NodeType: "Library", Content: "shared-logger", Properties: map[string]any{"name": "shared-logger"}},
		{ID: "user:alice", NodeType: "Person", Content: "Alice Smith", Properties: map[string]any{"name": "Alice Smith", "email": "alice@example.com", "salary": 210000}},
	} {
		if err := db.Graph().UpsertNode(ctx, n); err != nil {
			log.Fatal(err)
		}
	}
	for _, e := range []*graph.GraphEdge{
		{ID: "e1", FromNodeID: "domain:checkout", ToNodeID: "domain:stripe", EdgeType: "DEPENDS_ON", Weight: 1},
		{ID: "e2", FromNodeID: "domain:stripe", ToNodeID: "domain:payments_db", EdgeType: "WRITES_TO", Weight: 1},
		{ID: "e3", FromNodeID: "domain:checkout", ToNodeID: "entity:hub_logger", EdgeType: "USES", Weight: 1},
		{ID: "e4", FromNodeID: "entity:hub_logger", ToNodeID: "domain:payments_db", EdgeType: "LOGS_TO", Weight: 1},
	} {
		if err := db.Graph().UpsertEdge(ctx, e); err != nil {
			log.Fatal(err)
		}
	}
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("entity:noise_%d", i)
		_ = db.Graph().UpsertNode(ctx, &graph.GraphNode{ID: id, NodeType: "Service", Content: id, Properties: map[string]any{"name": id}})
		_ = db.Graph().UpsertEdge(ctx, &graph.GraphEdge{ID: fmt.Sprintf("eh_%d", i), FromNodeID: "entity:hub_logger", ToNodeID: id, EdgeType: "USED_BY", Weight: 1})
	}
}

func buildModel() (cortexbridge.StructuredGenerator, string, string) {
	if os.Getenv("HARNESS_OFFLINE") != "1" {
		if key := os.Getenv("DEEPSEEK_API_KEY"); key != "" {
			baseURL := os.Getenv("DEEPSEEK_BASE_URL")
			if baseURL == "" {
				baseURL = "https://api.deepseek.com/v1"
			}
			model := os.Getenv("DEEPSEEK_MODEL")
			if model == "" {
				model = "deepseek-flash"
			}
			llm, err := providers.NewOpenAILLMProvider(&domain.OpenAIProviderConfig{
				APIKey:   key,
				BaseURL:  baseURL,
				LLMModel: model,
			})
			if err != nil {
				log.Fatal(err)
			}
			return llm, model, "LIVE DeepSeek"
		}
		if key := os.Getenv("OPENAI_API_KEY"); key != "" {
			model := os.Getenv("OPENAI_MODEL")
			if model == "" {
				model = "gpt-4o-mini"
			}
			llm, err := providers.NewOpenAILLMProvider(&domain.OpenAIProviderConfig{
				APIKey:   key,
				BaseURL:  os.Getenv("OPENAI_BASE_URL"),
				LLMModel: model,
			})
			if err != nil {
				log.Fatal(err)
			}
			return llm, model, "LIVE OpenAI"
		}
	}
	return &offlineModel{}, "deepseek-flash", "OFFLINE Demo"
}

// offlineModel lets anyone run the example without an API key while exercising
// the exact same WorkflowRunner, pricing, evaluation, and skill-amendment paths.
type offlineModel struct {
	diagTurns atomic.Int32
}

func (m *offlineModel) GenerateStructured(_ context.Context, prompt string, _ interface{}, _ *domain.GenerationOptions) (*domain.StructuredResult, error) {
	var data map[string]any
	switch {
	case strings.Contains(prompt, "retrieved context"):
		data = map[string]any{"sufficient": true, "confidence": 0.96, "missing_information": []any{}}
	case strings.Contains(prompt, "pinpoint the exact fault_node_id"):
		data = map[string]any{
			"overall_verdict":    cortexdb.EvalVerdictPass,
			"failure_type":       "",
			"fault_node_id":      "",
			"knowledge_index":    0.98,
			"low_infogain_steps": []any{},
			"diagnosis":          "Pool saturation accurately identified and remediated.",
		}
	case strings.Contains(prompt, "evidence-grounded amendment"):
		data = map[string]any{
			"instructions": "1. Inspect flow-scored dependency paths. 2. Check pool saturation and trigger scaling above 95%.",
			"reason":       "add explicit >95% saturation threshold check",
		}
	default:
		if m.diagTurns.Add(1) == 1 {
			data = map[string]any{
				"action":    "tool_call",
				"tool_name": "check_pool_metrics",
				"tool_args": map[string]any{"service": "checkout-service"},
			}
		} else {
			data = map[string]any{
				"action": "final",
				"final": map[string]any{
					"root_cause": "checkout-service connection pool to payments-db is 99.1% saturated",
					"confidence": 0.95,
				},
			}
		}
	}
	raw, _ := json.Marshal(data)
	return &domain.StructuredResult{
		Valid: true,
		Data:  data,
		Raw:   string(raw),
		Model: "deepseek-flash",
		Usage: &domain.TokenUsage{PromptTokens: 420, CompletionTokens: 85},
	}, nil
}
