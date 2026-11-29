// Package main runs an agent workflow graph held in CortexDB.
//
// The graph — reasoning, execution, decision and validation nodes — lives in
// CortexDB's workflow store, which also holds the named policy it advances
// under, the registry of typed tools its nodes may call, what each node reads
// from and writes to memory, the schemas every output is checked against,
// and an append-only record of every call. cortexbridge.WorkflowRunner is the
// runtime: it claims ready nodes, makes their calls and reports the results.
//
//	triage (reasoning)  reads memory for past incidents, names the service
//	  └ owner (execution)  looks the owner up through a registered tool
//	      └ check (validation)  sends the work back to triage when it is vague
//	          └ route (decision)  page or wait
//	              ├ page (execution)  memory_save, run by the store
//	              └ wait (reasoning)  skipped when route pages
//
// The model here is scripted so the example runs offline and the same every
// time; any agent-go generator (an LLM service, a pool) takes its place
// through WithWorkflowModel. The scripted validation fails once, to show the
// rework the policy allows.
//
// Usage:
//
//	go run ./examples/workflow-graph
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

	"github.com/liliang-cn/agent-go/v3/pkg/cortexbridge"
	"github.com/liliang-cn/agent-go/v3/pkg/domain"
	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

func obj(props map[string]any, required ...string) map[string]any {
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

var str = map[string]any{"type": "string"}

// scripted answers by the shape it is asked for.
type scripted struct{ checks atomic.Int32 }

func (s *scripted) GenerateStructured(_ context.Context, prompt string, schema interface{}, _ *domain.GenerationOptions) (*domain.StructuredResult, error) {
	props, _ := schema.(map[string]any)["properties"].(map[string]any)
	var out map[string]any
	switch {
	case props["branch"] != nil:
		out = map[string]any{"branch": "page", "reason": "checkout is customer-facing"}
	case props["passed"] != nil:
		if s.checks.Add(1) == 1 {
			out = map[string]any{"passed": false, "reason": "name the service, not the symptom"}
		} else {
			out = map[string]any{"passed": true, "reason": "a service with an owner"}
		}
	default:
		service := "slow pages"
		if strings.Contains(prompt, "did not pass validation") {
			service = "checkout"
		}
		out = map[string]any{"service": service}
	}
	raw, _ := json.Marshal(out)
	return &domain.StructuredResult{Data: out, Raw: string(raw), Valid: true}, nil
}

func main() {
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "workflow-graph-")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	db, err := cortexdb.Open(cortexdb.DefaultConfig(filepath.Join(dir, "brain.db")))
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	// Something to remember: triage reads it.
	if _, err := db.GraphRAGTools().SaveMemory(ctx, cortexdb.MemorySaveRequest{MemoryID: "inc-41", Scope: "global",
		Content: "Incident 41: checkout p99 alerts were the payment gateway timing out."}); err != nil {
		log.Fatal(err)
	}

	// The registry: what nodes may call, with the contract of each call.
	for _, tool := range []cortexdb.WorkflowTool{
		{Name: "owners.lookup", Kind: cortexdb.WorkflowToolAPI, Description: "the team that owns a service",
			InputSchema: obj(map[string]any{"service": str}, "service"), OutputSchema: obj(map[string]any{"owner": str}, "owner")},
		{Name: "memory_save", Kind: cortexdb.WorkflowToolGraphWrite, InputSchema: obj(map[string]any{"content": str}, "content")},
	} {
		if _, err := db.RegisterWorkflowTool(ctx, tool); err != nil {
			log.Fatal(err)
		}
	}
	// The policy: parallel, and a failed validation reworks up to twice.
	if _, err := db.SaveWorkflowPolicy(ctx, cortexdb.WorkflowPolicy{Name: "oncall", Mode: cortexdb.WorkflowParallel,
		MaxAttempts: 2, OnValidationFail: cortexdb.WorkflowRework, MaxRework: 2}); err != nil {
		log.Fatal(err)
	}
	// The graph. Saving it checks it: a DAG, the tools registered, each
	// binding typed against the output schema it reads.
	if _, err := db.SaveWorkflowDefinition(ctx, cortexdb.WorkflowDefinition{ID: "incident", Policy: "oncall",
		InputSchema: obj(map[string]any{"alert": str}, "alert"),
		Nodes: []cortexdb.WorkflowNode{
			{ID: "triage", Kind: cortexdb.WorkflowReasoning, Name: "name the failing service",
				Bind:         map[string]string{"alert": "input.alert"},
				Memory:       cortexdb.WorkflowMemory{Reads: []cortexdb.WorkflowMemoryOp{{Op: "recall", As: "history", Args: map[string]any{"query": "{{input.alert}}"}}}},
				OutputSchema: obj(map[string]any{"service": str}, "service")},
			{ID: "owner", Kind: cortexdb.WorkflowExecution, After: []string{"triage"}, Tools: []string{"owners.lookup"},
				InputSchema: obj(map[string]any{"service": str}, "service"), Bind: map[string]string{"service": "triage.output.service"},
				OutputSchema: obj(map[string]any{"owner": str}, "owner")},
			{ID: "check", Kind: cortexdb.WorkflowValidation, After: []string{"owner"}, Validates: []string{"triage", "owner"}, RedoFrom: "triage"},
			{ID: "route", Kind: cortexdb.WorkflowDecision, After: []string{"check"}, Branches: map[string][]string{"page": {"page"}, "wait": {"wait"}}},
			{ID: "page", Kind: cortexdb.WorkflowExecution, After: []string{"route"}, Tools: []string{"memory_save"},
				Bind: map[string]string{"owner": "owner.output.owner"},
				Memory: cortexdb.WorkflowMemory{Writes: []cortexdb.WorkflowMemoryOp{{Op: "memory",
					Args: map[string]any{"content": "Paged {{input.owner}} for: {{input.content}}", "scope": "global"}}}},
				Const: map[string]any{"content": "checkout p99 alert", "scope": "global"}},
			{ID: "wait", Kind: cortexdb.WorkflowReasoning, After: []string{"route"}},
		}}); err != nil {
		log.Fatal(err)
	}

	runner := cortexbridge.NewWorkflowRunner(db,
		cortexbridge.WithWorkflowModel(&scripted{}),
		cortexbridge.WithWorkflowWorkers(2),
		cortexbridge.WithWorkflowTool("owners.lookup", func(_ context.Context, args map[string]any) (any, error) {
			if args["service"] != "checkout" {
				return map[string]any{"owner": "nobody"}, nil
			}
			return map[string]any{"owner": "payments"}, nil
		}))
	inst, err := runner.Start(ctx, cortexdb.WorkflowStartRequest{Workflow: "incident", Input: map[string]any{"alert": "checkout p99 > 2s"}})
	if err != nil {
		log.Fatal(err)
	}

	fmt.Printf("instance %s: %s (policy %s)\n\n", inst.ID, inst.Status, inst.Policy.Name)
	for _, n := range inst.Nodes {
		detail := n.Waiting
		if n.Branch != "" {
			detail = "took " + n.Branch
		}
		if n.Reworks > 0 {
			detail = fmt.Sprintf("sent the work back %d time(s)", n.Reworks)
		}
		out, _ := json.Marshal(n.Output)
		fmt.Printf("  %-7s %-11s %-8s attempts %d  %s %s\n", n.ID, n.Kind, n.State, n.Attempts, string(out), detail)
	}

	obs, err := db.ListWorkflowObservations(ctx, cortexdb.WorkflowObservationsRequest{InstanceID: inst.ID, Limit: 1000})
	if err != nil {
		log.Fatal(err)
	}
	kinds := map[string]int{}
	for _, o := range obs.Observations {
		kinds[o.Kind]++
	}
	fmt.Printf("\nthe record: %d entries %v\n", len(obs.Observations), kinds)

	sum, err := db.SummarizeRun(ctx, inst.RunID)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("the execution graph: run %s, %d steps %v, critical path %v\n", sum.Run.Status, sum.Steps, sum.ByKind, sum.CriticalPath)
}
