package cortexbridge

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

func TestSharedFindingBusPatternsAndCausalOrder(t *testing.T) {
	bus := NewSharedFindingBus()
	bus.Subscribe("all-watcher")
	bus.Subscribe("sec-agent", "security")

	f1 := bus.Publish("planner", "metrics", map[string]any{"cpu": 92})
	f2 := bus.Publish("scanner", "security", map[string]any{"cve": "CVE-2026-0001"})
	if f1.Seq != 1 || f2.Seq != 2 {
		t.Fatalf("unexpected causal seqs: %d, %d", f1.Seq, f2.Seq)
	}

	secMsgs := bus.Poll("sec-agent")
	if len(secMsgs) != 1 || secMsgs[0].Topic != "security" {
		t.Fatalf("expected 1 security finding, got %+v", secMsgs)
	}
	if again := bus.Poll("sec-agent"); len(again) != 0 {
		t.Fatalf("expected cursor advance to yield 0 messages, got %d", len(again))
	}

	allMsgs := bus.Poll("all-watcher")
	if len(allMsgs) != 2 {
		t.Fatalf("expected 2 broadcast findings, got %d", len(allMsgs))
	}

	// Causal WaitCursor across goroutines.
	waitDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		waitDone <- bus.WaitCursor(ctx, 4)
	}()

	req := bus.RequestHandoff("triage", "db-expert", "slow-query", map[string]any{"sql": "SELECT *"})
	if pending := bus.PendingHandoffs("db-expert"); len(pending) != 1 || pending[0].ID != req.ID {
		t.Fatalf("expected 1 pending handoff for db-expert, got %+v", pending)
	}
	if err := bus.GrantHandoff(req.ID, map[string]any{"index": "idx_orders_created_at"}); err != nil {
		t.Fatalf("GrantHandoff: %v", err)
	}
	if err := <-waitDone; err != nil {
		t.Fatalf("WaitCursor failed: %v", err)
	}
	got, ok := bus.GetHandoff(req.ID)
	if !ok || !got.Granted || got.Answer["index"] != "idx_orders_created_at" {
		t.Fatalf("unexpected granted handoff: %+v", got)
	}
	if pending := bus.PendingHandoffs("db-expert"); len(pending) != 0 {
		t.Fatalf("expected 0 pending handoffs after grant, got %d", len(pending))
	}
}

func TestWorkflowRunnerGovernanceAuditAndIdleMaintenance(t *testing.T) {
	ctx := context.Background()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(t.TempDir(), "gov.db")))
	if err != nil {
		t.Fatalf("open cortexdb: %v", err)
	}
	defer db.Close()

	if _, err := db.RegisterWorkflowTool(ctx, cortexdb.WorkflowTool{
		Name:             "deploy.hotfix",
		Kind:             cortexdb.WorkflowToolAPI,
		Effect:           cortexdb.WorkflowEffectExternal,
		RequiresApproval: true,
		Description:      "Deploy production hotfix",
		InputSchema:      map[string]any{"type": "object", "properties": map[string]any{"release": map[string]any{"type": "string"}}},
	}); err != nil {
		t.Fatalf("RegisterWorkflowTool: %v", err)
	}

	if _, err := db.SaveWorkflowDefinition(ctx, cortexdb.WorkflowDefinition{
		ID:      "governed-deploy",
		Version: 1,
		Nodes: []cortexdb.WorkflowNode{
			{ID: "plan", Kind: cortexdb.WorkflowReasoning},
			{ID: "ship", Kind: cortexdb.WorkflowExecution, After: []string{"plan"}, Tools: []string{"deploy.hotfix"}},
		},
	}); err != nil {
		t.Fatalf("SaveWorkflowDefinition: %v", err)
	}

	bus := NewSharedFindingBus()
	approved := false
	runner := NewWorkflowRunner(db,
		WithWorkflowAccessRole("sre-oncall"),
		WithWorkflowRetentionPolicy("sox-7y"),
		WithWorkflowSharedBus(bus),
		WithWorkflowApproval(func(ctx context.Context, claim cortexdb.WorkflowClaim, tool cortexdb.WorkflowTool, args map[string]any) error {
			approved = true
			return nil
		}),
		WithWorkflowTool("deploy.hotfix", func(ctx context.Context, args map[string]any) (any, error) {
			return map[string]any{"deployed": true}, nil
		}),
		WithWorkflowNode("plan", func(ctx context.Context, run *NodeRun) (NodeResult, error) {
			run.SharedBus().Publish("plan", "deploy.ready", map[string]any{"release": "v1.2.3"})
			return NodeResult{Output: map[string]any{"release": "v1.2.3"}}, nil
		}),
	)

	inst, err := runner.Start(ctx, cortexdb.WorkflowStartRequest{
		Workflow: "governed-deploy",
		Input:    map[string]any{"ticket": "INC-42"},
	})
	if err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	if inst.Status != cortexdb.WorkflowInstanceCompleted {
		t.Fatalf("expected completed workflow, got %s (%s)", inst.Status, inst.Error)
	}
	if !approved {
		t.Fatalf("expected approval gate to be invoked")
	}

	latest := bus.Latest("deploy.ready", 1)
	if len(latest) != 1 || latest[0].Payload["release"] != "v1.2.3" {
		t.Fatalf("expected finding published on shared bus, got %+v", latest)
	}

	// Query compliance audit filtered by AccessRole + HumanReviewRequired.
	needReview := true
	audit, err := runner.AuditGovernance(ctx, cortexdb.ExecutionAuditRequest{
		AccessRole:          "sre-oncall",
		RetentionPolicy:     "sox-7y",
		HumanReviewRequired: &needReview,
	})
	if err != nil {
		t.Fatalf("AuditGovernance: %v", err)
	}
	if audit.Count != 1 || audit.Records[0].Name != "ship" {
		t.Fatalf("expected 1 human-reviewed step 'ship', got %+v", audit)
	}

	// Verify RunIdleMaintenance wrapper works end-to-end.
	_, err = db.SaveMemory(ctx, cortexdb.MemorySaveRequest{
		MemoryID:   "mem-maint-1",
		Content:    "Production deploy requires sre-oncall approval",
		Importance: 0.9,
	})
	if err != nil {
		t.Fatalf("SaveMemory: %v", err)
	}
	maint, err := runner.RunIdleMaintenance(ctx, cortexdb.IdleMaintenanceRequest{
		CoreLimit: 5,
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("RunIdleMaintenance: %v", err)
	}
	if maint.Tiering == nil || maint.Tiering.TotalMemories < 1 {
		t.Fatalf("expected idle maintenance tiering report, got %+v", maint)
	}
}
