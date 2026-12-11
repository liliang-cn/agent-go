package cortexbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/liliang-cn/agent-go/v3/pkg/domain"
	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

// EvalInstanceRequest configures a multi-layered diagnostic evaluation of a
// completed or failed workflow instance.
type EvalInstanceRequest struct {
	InstanceID       string                     `json:"instance_id"`
	TaskCategory     string                     `json:"task_category,omitempty"`
	ExpectedOutcome  string                     `json:"expected_outcome,omitempty"`
	ActualOutcome    string                     `json:"actual_outcome,omitempty"`
	Claims           []cortexdb.Claim `json:"claims,omitempty"`
	VerifyCypher     string                     `json:"verify_cypher,omitempty"`
	ExpectedCypher   string                     `json:"expected_cypher_contains,omitempty"`
	Layer0Threshold  float64                    `json:"layer0_threshold,omitempty"`
	SkipLLMOnLayer0  bool                       `json:"skip_llm_on_layer0,omitempty"`
}

// SemanticFeedback holds neighbor-aware corrective feedback attributed to a
// specific workflow node during backward error propagation.
type SemanticFeedback struct {
	TargetNode      string         `json:"target_node"`
	NeighborContext map[string]any `json:"neighbor_context,omitempty"`
	Feedback        string         `json:"feedback"`
	NoChangeNeeded  bool           `json:"no_change_needed"`
}

// WorkflowEvaluator runs multi-layered execution diagnostics (Layer 0 grounding
// gate, Layer 1 context sufficiency, Layer 2 cognitive fault isolation, Layer 3
// read-only Cypher verification), neighbor-aware semantic backpropagation, and
// evidence-grounded skill amendment.
type WorkflowEvaluator struct {
	db    *cortexdb.DB
	judge StructuredGenerator
	opts  *domain.GenerationOptions
}

// NewWorkflowEvaluator creates an evaluator over a CortexDB handle and judge model.
func NewWorkflowEvaluator(db *cortexdb.DB, judge StructuredGenerator, opts ...*domain.GenerationOptions) *WorkflowEvaluator {
	var o *domain.GenerationOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	return &WorkflowEvaluator{db: db, judge: judge, opts: o}
}

// EvaluateInstance runs the four-layer diagnostic pipeline on a workflow
// instance, persists the resulting DiagnosticReport in CortexDB, and returns it
// with its deterministic RecommendedIntervention.
func (e *WorkflowEvaluator) EvaluateInstance(ctx context.Context, req EvalInstanceRequest) (*cortexdb.DiagnosticReport, error) {
	inst, err := e.db.GetWorkflowInstance(ctx, req.InstanceID)
	if err != nil {
		return nil, fmt.Errorf("cortexbridge: evaluate instance: %w", err)
	}
	threshold := req.Layer0Threshold
	if threshold <= 0 {
		threshold = 0.85
	}

	report := cortexdb.DiagnosticReport{
		ExecutionID:    inst.RunID,
		InstanceID:     inst.ID,
		TaskCategory:   firstNonEmptyModel(req.TaskCategory, inst.DefinitionID),
		OverallVerdict: cortexdb.EvalVerdictPass,
		FailureType:    cortexdb.EvalFailureNone,
	}

	// Layer 0: fast deterministic grounding gate via VerifyClaims (zero LLM).
	if len(req.Claims) > 0 {
		vr, verr := e.db.VerifyClaims(ctx, req.Claims, cortexdb.VerifyClaimsOptions{})
		if verr == nil && vr != nil {
			supported := vr.Counts["supported"]
			contradicted := vr.Counts["contradicted"]
			absent := vr.Counts["absent"]
			total := supported + contradicted + absent
			conf := 1.0
			if total > 0 {
				conf = float64(supported) / float64(total)
			}
			passed := contradicted == 0 && conf >= threshold
			report.Layer0Passed = &passed
			report.Layer0Confidence = conf
			if !passed {
				report.OverallVerdict = cortexdb.EvalVerdictFailure
				report.FailureType = cortexdb.EvalFailureKnowledge
				report.KnowledgeIndex = conf
				report.Diagnosis = fmt.Sprintf("Layer 0 grounding gate blocked: supported=%d contradicted=%d absent=%d (confidence=%.2f < %.2f)",
					supported, contradicted, absent, conf, threshold)
				if req.SkipLLMOnLayer0 || e.judge == nil {
					return e.db.RecordEvaluation(ctx, report)
				}
			}
		}
	}

	// Layer 3 deterministic Cypher verification (runs cheaply against vertical KG).
	if q := strings.TrimSpace(req.VerifyCypher); q != "" {
		cypherResp, cerr := e.db.GraphRAGTools().GraphCypherQuery(ctx, cortexdb.CypherQueryRequest{Query: q})
		formatOK := 1.0
		toolOK := 1.0
		correct := 0.0
		if cerr == nil && cypherResp != nil {
			rawRows, _ := json.Marshal(cypherResp.Rows)
			if req.ExpectedCypher == "" {
				if len(cypherResp.Rows) > 0 {
					correct = 1.0
				}
			} else if strings.Contains(strings.ToLower(string(rawRows)), strings.ToLower(req.ExpectedCypher)) {
				correct = 1.0
			}
		}
		report.TIRCorrectness = correct
		report.TIRFormatCompliance = formatOK
		report.TIRToolAccuracy = toolOK
		report.TIRComposite = correct * formatOK * toolOK
		if correct < 1.0 {
			report.OverallVerdict = cortexdb.EvalVerdictFailure
		}
	}

	// If no judge model was supplied, infer verdict from workflow status & Layer 0/3.
	if e.judge == nil {
		if inst.Status == cortexdb.WorkflowInstanceFailed {
			report.OverallVerdict = cortexdb.EvalVerdictFailure
			if report.Diagnosis == "" {
				report.Diagnosis = inst.Error
			}
			if report.FailureType == cortexdb.EvalFailureNone {
				report.FailureType = cortexdb.EvalFailureReasoning
			}
		}
		return e.db.RecordEvaluation(ctx, report)
	}

	traceSummary := summarizeWorkflowForEval(inst, req.ExpectedOutcome, req.ActualOutcome)

	// Layer 1: Context Sufficiency Judge (binary verdict + missing info).
	l1Schema := map[string]any{
		"type":     "object",
		"required": []any{"sufficient", "confidence", "missing_information"},
		"properties": map[string]any{
			"sufficient":             map[string]any{"type": "boolean"},
			"confidence":             map[string]any{"type": "number"},
			"missing_information":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"conflicting_statements": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		},
	}
	l1Prompt := "Evaluate whether the retrieved context in this workflow execution was sufficient (complete, non-contradictory, unambiguous) to produce the expected outcome.\n\n" + traceSummary
	l1Res, err := e.judge.GenerateStructured(ctx, l1Prompt, l1Schema, e.opts)
	if err != nil {
		return nil, fmt.Errorf("cortexbridge: eval layer 1: %w", err)
	}
	l1Obj, err := structuredObject(l1Res)
	if err != nil {
		return nil, fmt.Errorf("cortexbridge: eval layer 1 decode: %w", err)
	}
	sufficient, _ := l1Obj["sufficient"].(bool)
	l1Conf, _ := extractConfidence(l1Obj)
	report.ContextSufficient = &sufficient
	report.ContextConfidence = l1Conf
	report.MissingInformation = toStringSlice(l1Obj["missing_information"])
	report.ConflictingStatements = toStringSlice(l1Obj["conflicting_statements"])

	if !sufficient {
		report.OverallVerdict = cortexdb.EvalVerdictFailure
		report.FailureType = cortexdb.EvalFailureContextual
		report.Diagnosis = "Insufficient context: " + strings.Join(report.MissingInformation, "; ")
		return e.db.RecordEvaluation(ctx, report)
	}

	// Layer 2: Cognitive Fault Isolator (KNOWLEDGE vs REASONING vs FORMAT_VIOLATION + fault_node_id + KI + InfoGain).
	l2Schema := map[string]any{
		"type":     "object",
		"required": []any{"overall_verdict", "failure_type", "fault_node_id", "knowledge_index", "diagnosis"},
		"properties": map[string]any{
			"overall_verdict":    map[string]any{"type": "string", "enum": []any{cortexdb.EvalVerdictPass, cortexdb.EvalVerdictFailure}},
			"failure_type":       map[string]any{"type": "string", "enum": []any{cortexdb.EvalFailureNone, cortexdb.EvalFailureKnowledge, cortexdb.EvalFailureReasoning, cortexdb.EvalFailureFormatViolation}},
			"fault_node_id":      map[string]any{"type": "string"},
			"knowledge_index":    map[string]any{"type": "number"},
			"low_infogain_steps": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
			"diagnosis":          map[string]any{"type": "string"},
		},
	}
	l2Prompt := "Context was sufficient. Inspect each workflow node's input and output to determine whether the execution passed or failed. If it failed, classify failure_type (KNOWLEDGE, REASONING, or FORMAT_VIOLATION), pinpoint the exact fault_node_id, score knowledge_index in [0,1], list any low_infogain_steps (1-based), and write a concise diagnosis.\n\n" + traceSummary
	l2Res, err := e.judge.GenerateStructured(ctx, l2Prompt, l2Schema, e.opts)
	if err != nil {
		return nil, fmt.Errorf("cortexbridge: eval layer 2: %w", err)
	}
	l2Obj, err := structuredObject(l2Res)
	if err != nil {
		return nil, fmt.Errorf("cortexbridge: eval layer 2 decode: %w", err)
	}
	if v, _ := l2Obj["overall_verdict"].(string); v != "" && report.OverallVerdict != cortexdb.EvalVerdictFailure {
		report.OverallVerdict = v
	}
	if ft, _ := l2Obj["failure_type"].(string); ft != "" {
		report.FailureType = ft
	}
	if fn, _ := l2Obj["fault_node_id"].(string); fn != "" {
		report.FaultNodeID = fn
		report.TargetNodes = []string{fn}
	}
	if ki, ok := l2Obj["knowledge_index"].(float64); ok {
		report.KnowledgeIndex = ki
	}
	report.LowInfoGainSteps = toIntSlice(l2Obj["low_infogain_steps"])
	if diag, _ := l2Obj["diagnosis"].(string); diag != "" {
		report.Diagnosis = diag
	}
	return e.db.RecordEvaluation(ctx, report)
}

// SemanticBackprop walks backward from the diagnosed fault node through the
// workflow DAG, collecting sibling predecessor outputs (neighbor context) so
// corrective feedback accurately assigns credit without misattributing errors
// to innocent upstream nodes.
func (e *WorkflowEvaluator) SemanticBackprop(ctx context.Context, instanceID string, report *cortexdb.DiagnosticReport) ([]SemanticFeedback, error) {
	if e.judge == nil {
		return nil, fmt.Errorf("cortexbridge: semantic backprop requires a judge model")
	}
	if report == nil {
		return nil, fmt.Errorf("cortexbridge: semantic backprop: nil diagnostic report")
	}
	inst, err := e.db.GetWorkflowInstance(ctx, instanceID)
	if err != nil {
		return nil, fmt.Errorf("cortexbridge: semantic backprop: %w", err)
	}

	byID := make(map[string]cortexdb.WorkflowNodeState, len(inst.Nodes))
	for _, n := range inst.Nodes {
		byID[n.ID] = n
	}

	faultID := strings.TrimSpace(report.FaultNodeID)
	if faultID == "" && len(inst.Nodes) > 0 {
		faultID = inst.Nodes[len(inst.Nodes)-1].ID
	}
	faultNode, ok := byID[faultID]
	if !ok {
		return nil, fmt.Errorf("cortexbridge: semantic backprop: fault node %q not found in instance %s", faultID, instanceID)
	}

	// Collect target node plus its direct predecessors for neighbor-aware credit assignment.
	targets := []cortexdb.WorkflowNodeState{faultNode}
	for _, pid := range faultNode.After {
		if pn, exists := byID[pid]; exists {
			targets = append(targets, pn)
		}
	}

	schema := map[string]any{
		"type":     "object",
		"required": []any{"feedback", "no_change_needed"},
		"properties": map[string]any{
			"feedback":         map[string]any{"type": "string"},
			"no_change_needed": map[string]any{"type": "boolean"},
		},
	}

	out := make([]SemanticFeedback, 0, len(targets))
	for _, target := range targets {
		neighborCtx := map[string]any{}
		for _, pid := range faultNode.After {
			if pn, exists := byID[pid]; exists {
				neighborCtx[pid+"_output"] = pn.Output
			}
		}
		payload, _ := json.MarshalIndent(map[string]any{
			"target_node":      target.ID,
			"target_output":    target.Output,
			"fault_node":       faultNode.ID,
			"fault_output":     faultNode.Output,
			"neighbor_context": neighborCtx,
			"diagnosis":        report.Diagnosis,
			"failure_type":     report.FailureType,
		}, "", "  ")
		prompt := "Perform neighbor-aware semantic backpropagation for target_node. Using neighbor_context, determine whether target_node itself needs a change or whether the error originated in another node (set no_change_needed=true if target_node's output was valid).\n\n" + string(payload)
		res, err := e.judge.GenerateStructured(ctx, prompt, schema, e.opts)
		if err != nil {
			return nil, fmt.Errorf("cortexbridge: semantic backprop %s: %w", target.ID, err)
		}
		obj, err := structuredObject(res)
		if err != nil {
			return nil, err
		}
		fb, _ := obj["feedback"].(string)
		noChange, _ := obj["no_change_needed"].(bool)
		out = append(out, SemanticFeedback{
			TargetNode:      target.ID,
			NeighborContext: neighborCtx,
			Feedback:        fb,
			NoChangeNeeded:  noChange,
		})
	}
	return out, nil
}

// AmendSkillFromFailures inspects a Skill's recorded recent failures, asks the
// judge model to synthesize an evidence-grounded amendment, and commits it via
// CortexDB's versioned AmendSkill API.
func (e *WorkflowEvaluator) AmendSkillFromFailures(ctx context.Context, skillName string) (*cortexdb.SkillRecord, error) {
	if e.judge == nil {
		return nil, fmt.Errorf("cortexbridge: amend skill requires a judge model")
	}
	zero := 0.0
	disc, err := e.db.DiscoverSkills(ctx, cortexdb.SkillDiscoverRequest{
		Query:               skillName,
		MinQuality:          &zero,
		TopK:                20,
		IncludeInstructions: true,
	})
	if err != nil {
		return nil, err
	}
	var target *cortexdb.SkillRecord
	for i := range disc.Skills {
		if disc.Skills[i].Name == skillName {
			target = &disc.Skills[i]
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("cortexbridge: skill %q not found", skillName)
	}
	schema := map[string]any{
		"type":     "object",
		"required": []any{"instructions", "reason"},
		"properties": map[string]any{
			"description":  map[string]any{"type": "string"},
			"instructions": map[string]any{"type": "string"},
			"reason":       map[string]any{"type": "string"},
		},
	}
	payload, _ := json.MarshalIndent(map[string]any{
		"skill_name":      target.Name,
		"description":     target.Description,
		"instructions":    target.Instructions,
		"success_rate":    target.SuccessRate,
		"recent_failures": target.RecentFailures,
	}, "", "  ")
	prompt := "Generate an evidence-grounded amendment to this skill's instructions to eliminate the observed failure patterns.\n\n" + string(payload)
	res, err := e.judge.GenerateStructured(ctx, prompt, schema, e.opts)
	if err != nil {
		return nil, err
	}
	obj, err := structuredObject(res)
	if err != nil {
		return nil, err
	}
	desc, _ := obj["description"].(string)
	instr, _ := obj["instructions"].(string)
	reason, _ := obj["reason"].(string)
	return e.db.AmendSkill(ctx, cortexdb.SkillAmendRequest{
		SkillName:    target.Name,
		Description:  desc,
		Instructions: instr,
		Reason:       reason,
		EvidenceIDs:  target.RecentFailures,
	})
}

func summarizeWorkflowForEval(inst cortexdb.WorkflowInstance, expected, actual string) string {
	nodes := make([]map[string]any, 0, len(inst.Nodes))
	for _, n := range inst.Nodes {
		nodes = append(nodes, map[string]any{
			"id":     n.ID,
			"kind":   n.Kind,
			"after":  n.After,
			"state":  n.State,
			"output": n.Output,
			"error":  n.Error,
		})
	}
	raw, _ := json.MarshalIndent(map[string]any{
		"instance_id":      inst.ID,
		"workflow":         inst.DefinitionID,
		"status":           inst.Status,
		"input":            inst.Input,
		"expected_outcome": expected,
		"actual_outcome":   actual,
		"nodes":            nodes,
	}, "", "  ")
	return string(raw)
}

func toStringSlice(v any) []string {
	switch raw := v.(type) {
	case []string:
		return append([]string(nil), raw...)
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func toIntSlice(v any) []int {
	switch raw := v.(type) {
	case []int:
		return append([]int(nil), raw...)
	case []any:
		out := make([]int, 0, len(raw))
		for _, item := range raw {
			switch n := item.(type) {
			case float64:
				out = append(out, int(n))
			case int:
				out = append(out, n)
			}
		}
		return out
	}
	return nil
}
