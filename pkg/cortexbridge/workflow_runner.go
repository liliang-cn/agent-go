package cortexbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/liliang-cn/agent-go/v3/pkg/domain"
	"github.com/liliang-cn/agent-go/v3/pkg/pool"
	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	cortexobs "github.com/liliang-cn/cortexdb/v2/pkg/observability"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// WorkflowRunner is the runtime half of an agent's harness, against
// CortexDB's workflow graph store, which holds the other half: the graph as
// state, the named policy, the tool registry, the memory interface, the
// schema validator and the record. The runner claims ready nodes, makes the
// calls each needs — the model for reasoning, decision and validation nodes,
// registered tools for execution nodes — and reports the result. It decides
// nothing the store decides: which node runs next, whether an output is
// acceptable, what a failure does.
//
// A reasoning node asks the model for its output schema. A decision node asks
// for one of its declared branches, as an enum, so the model cannot answer
// with a branch the graph does not have. A validation node asks for a
// verdict. Under the replanning policy a reasoning node may also return a
// patch to the part of the graph that has not started. An execution node
// calls its one tool with its input. WithWorkflowNode replaces any of these
// for one node.
//
//	runner := cortexbridge.NewWorkflowRunner(db,
//	    cortexbridge.WithWorkflowModel(llm),
//	    cortexbridge.WithWorkflowTool("http.fetch", fetch),
//	    cortexbridge.WithWorkflowWorkers(4))
//	inst, err := runner.Start(ctx, cortexdb.WorkflowStartRequest{Workflow: "research", Input: in})
type WorkflowRunner struct {
	db              *cortexdb.DB
	model           StructuredGenerator
	nodeModels      map[string]StructuredGenerator
	kindModels      map[string]StructuredGenerator
	namedModels     map[string]StructuredGenerator
	pricing         *pool.PricingTable
	tools           map[string]ToolFunc
	nodes           map[string]NodeFunc
	approve         ApprovalFunc
	systemPrompt    string
	tracer          trace.Tracer
	workers         int
	worker          string
	idle            time.Duration
	logger          *slog.Logger
	modelOpt        *domain.GenerationOptions
	clusterFailover bool
	clusterMinTrust float64
	reflectRetry    bool
	taintPolicy     TaintPolicy
	untrustedInputs map[string]bool
	accessRole      string
	retentionPolicy string
	sharedBus       *SharedFindingBus

	taintMu      sync.RWMutex
	taintedNodes map[string]map[string]string // instanceID -> nodeID -> reason
}

// TaintPolicy controls Information Flow Control (IFC) enforcement when a
// workflow node processes tainted data from untrusted workflow inputs or
// untrusted tool outputs (WorkflowDataUntrusted).
type TaintPolicy string

const (
	// TaintPolicyOff disables IFC taint enforcement (default).
	TaintPolicyOff TaintPolicy = ""
	// TaintPolicyRequireApproval escalates external/write tool invocations on
	// tainted nodes through the approval gate even if RequiresApproval is false.
	TaintPolicyRequireApproval TaintPolicy = "require_approval"
	// TaintPolicyBlockExternal deterministically blocks external-effect tool
	// invocations on tainted nodes with ErrTaintViolation and records an audit decision.
	TaintPolicyBlockExternal TaintPolicy = "block_external"
)

// ApprovalFunc authorizes invoking a registered workflow tool whose capability
// declares RequiresApproval: true. Returning a non-nil error blocks execution
// before the tool is called.
type ApprovalFunc func(ctx context.Context, claim cortexdb.WorkflowClaim, tool cortexdb.WorkflowTool, args map[string]any) error

// ErrApprovalRequired is returned when a workflow node attempts to invoke a
// tool with RequiresApproval: true and no ApprovalFunc was configured.
var ErrApprovalRequired = errors.New("cortexbridge: workflow tool requires approval")

// ErrTaintViolation is returned when Information Flow Control (IFC) blocks a
// tainted node from invoking an external-effect tool under TaintPolicyBlockExternal.
var ErrTaintViolation = errors.New("cortexbridge: tainted data flow blocked by IFC policy")

// StructuredGenerator is the model a runner asks: any agent-go generator
// (an LLM service, a pool) has this method.
type StructuredGenerator interface {
	GenerateStructured(ctx context.Context, prompt string, schema interface{}, opts *domain.GenerationOptions) (*domain.StructuredResult, error)
}

// ToolFunc carries out a registered api or model tool.
type ToolFunc func(ctx context.Context, args map[string]any) (any, error)

// NodeFunc runs one node in place of the default for its kind.
type NodeFunc func(ctx context.Context, run *NodeRun) (NodeResult, error)

// NodeResult is what a node reports.
type NodeResult struct {
	Output map[string]any
	// Branch is a decision's choice; Passed and Reason a validation's
	// verdict.
	Branch string
	Passed *bool
	Reason string
	// Patch rewrites the part of the graph that has not started; only a
	// reasoning node under the replanning policy may return one.
	Patch      *cortexdb.WorkflowPatch
	Tokens     int64
	CostUSD    float64
	Confidence *float64
}

// WorkflowOption configures NewWorkflowRunner.
type WorkflowOption func(*WorkflowRunner)

// WithWorkflowModel sets the model reasoning, decision and validation nodes
// ask.
func WithWorkflowModel(m StructuredGenerator) WorkflowOption {
	return func(r *WorkflowRunner) { r.model = m }
}

// WithWorkflowNodeModel pins a specific workflow node ID to a dedicated model
// generator, overriding the default model and kind-level routing.
func WithWorkflowNodeModel(nodeID string, m StructuredGenerator) WorkflowOption {
	return func(r *WorkflowRunner) {
		if nodeID = strings.TrimSpace(nodeID); nodeID != "" && m != nil {
			r.nodeModels[nodeID] = m
		}
	}
}

// WithWorkflowKindModel assigns a model generator to all nodes of a given kind
// (reasoning, decision, validation).
func WithWorkflowKindModel(kind string, m StructuredGenerator) WorkflowOption {
	return func(r *WorkflowRunner) {
		if kind = strings.TrimSpace(kind); kind != "" && m != nil {
			r.kindModels[kind] = m
		}
	}
}

// WithWorkflowNamedModel registers a model generator under a model name or
// logical tier (e.g. "fast", "mid", "strong", "deepseek-flash") used when
// resolving WorkflowNode.Model, WorkflowNode.ModelTier, and WorkflowNode.Cascade.
func WithWorkflowNamedModel(nameOrTier string, m StructuredGenerator) WorkflowOption {
	return func(r *WorkflowRunner) {
		if nameOrTier = strings.TrimSpace(nameOrTier); nameOrTier != "" && m != nil {
			r.namedModels[nameOrTier] = m
		}
	}
}

// WithWorkflowPricing configures the USD pricing table used to automatically
// calculate CostUSD from token usage on every model call (defaults to
// pool.DefaultPricingTable()).
func WithWorkflowPricing(pricing *pool.PricingTable) WorkflowOption {
	return func(r *WorkflowRunner) { r.pricing = pricing }
}

// WithWorkflowModelOptions sets the generation options of every model call.
func WithWorkflowModelOptions(opts domain.GenerationOptions) WorkflowOption {
	return func(r *WorkflowRunner) { r.modelOpt = &opts }
}

// WithWorkflowTool carries out a registered tool by name. CortexDB's own
// graph_write tools (memory_save, knowledge_save, upsert_entities,
// upsert_relations, decision_record) need none: the store runs them.
func WithWorkflowTool(name string, fn ToolFunc) WorkflowOption {
	return func(r *WorkflowRunner) { r.tools[name] = fn }
}

// WithWorkflowNode runs one node with fn instead of the default for its kind.
func WithWorkflowNode(nodeID string, fn NodeFunc) WorkflowOption {
	return func(r *WorkflowRunner) { r.nodes[nodeID] = fn }
}

// WithWorkflowWorkers sets how many nodes the runner works on at once
// (default 4). The policy may allow fewer; it is the store that says.
func WithWorkflowWorkers(n int) WorkflowOption {
	return func(r *WorkflowRunner) {
		if n > 0 {
			r.workers = n
		}
	}
}

// WithWorkflowWorkerName names the runner in leases and the record (default
// "agent-go").
func WithWorkflowWorkerName(name string) WorkflowOption {
	return func(r *WorkflowRunner) {
		if name = strings.TrimSpace(name); name != "" {
			r.worker = name
		}
	}
}

// WithWorkflowIdle sets how long a worker with nothing to claim waits before
// asking again, when no other worker's report wakes it first (default 200ms):
// the wait that matters is a retry's backoff or another runner's lease.
func WithWorkflowIdle(d time.Duration) WorkflowOption {
	return func(r *WorkflowRunner) {
		if d > 0 {
			r.idle = d
		}
	}
}

// WithWorkflowLogger logs refused reports and failed calls.
func WithWorkflowLogger(l *slog.Logger) WorkflowOption {
	return func(r *WorkflowRunner) {
		if l != nil {
			r.logger = l
		}
	}
}

// WithWorkflowApproval sets the approval gate invoked before calling any
// registered workflow tool with RequiresApproval: true. Without it, tools that
// require approval fail closed with ErrApprovalRequired.
func WithWorkflowApproval(fn ApprovalFunc) WorkflowOption {
	return func(r *WorkflowRunner) { r.approve = fn }
}

// WithWorkflowSystemPrompt sets a shared, byte-stable system prompt prepended
// to every structured LLM call across nodes of the workflow so providers
// (DeepSeek, OpenAI, Anthropic) can reuse KV/prompt cache across nodes.
func WithWorkflowSystemPrompt(prompt string) WorkflowOption {
	return func(r *WorkflowRunner) { r.systemPrompt = prompt }
}

// WithWorkflowTracer configures the OpenTelemetry TracerProvider used to emit
// workflow.run, workflow.node, workflow.llm, and workflow.tool spans and to
// propagate W3C traceparent into CortexDB calls (including recall_log).
func WithWorkflowTracer(tp trace.TracerProvider) WorkflowOption {
	return func(r *WorkflowRunner) {
		if tp != nil {
			r.tracer = tp.Tracer("agent-go/cortexbridge/workflow")
		}
	}
}

// WithWorkflowClusterFailover enables automatic failover to trust-ranked peers
// in the same functional cluster (WorkflowTool.Cluster / IN_CLUSTER) when a
// tool invocation fails at runtime.
func WithWorkflowClusterFailover(enabled bool) WorkflowOption {
	return func(r *WorkflowRunner) { r.clusterFailover = enabled }
}

// WithWorkflowClusterMinTrust sets the minimum verification-based trust_score
// floor (0..1) required for functional cluster failover candidates.
func WithWorkflowClusterMinTrust(minTrust float64) WorkflowOption {
	return func(r *WorkflowRunner) {
		if minTrust >= 0 && minTrust <= 1 {
			r.clusterMinTrust = minTrust
		}
	}
}

// WithWorkflowReflectRetry enables reflect-retry-reward recovery when a node
// is reworked after validation failure: the runner generates a structured
// reflection grounded in the rework diagnostics, appends it after Input (keeping
// the prompt prefix cacheable), and records an AgentExperience when the retry
// succeeds.
func WithWorkflowReflectRetry(enabled bool) WorkflowOption {
	return func(r *WorkflowRunner) { r.reflectRetry = enabled }
}

// WithWorkflowTaintPolicy configures Information Flow Control (IFC) taint
// tracking across workflow DAG nodes.
func WithWorkflowTaintPolicy(policy TaintPolicy) WorkflowOption {
	return func(r *WorkflowRunner) { r.taintPolicy = policy }
}

// WithWorkflowUntrustedInputs marks the named top-level workflow input keys as
// untrusted IFC taint sources. Any node that binds or consumes them becomes
// tainted and propagates taint to downstream nodes in the DAG.
func WithWorkflowUntrustedInputs(keys ...string) WorkflowOption {
	return func(r *WorkflowRunner) {
		if r.untrustedInputs == nil {
			r.untrustedInputs = map[string]bool{}
		}
		for _, k := range keys {
			if k = strings.TrimSpace(k); k != "" {
				r.untrustedInputs[k] = true
			}
		}
	}
}

// WithWorkflowAccessRole stamps the caller's governance access role onto every
// execution graph step recorded by this runner for compliance auditing.
func WithWorkflowAccessRole(role string) WorkflowOption {
	return func(r *WorkflowRunner) {
		r.accessRole = strings.TrimSpace(role)
	}
}

// WithWorkflowRetentionPolicy stamps the compliance retention policy name onto
// every execution graph step recorded by this runner.
func WithWorkflowRetentionPolicy(policy string) WorkflowOption {
	return func(r *WorkflowRunner) {
		r.retentionPolicy = strings.TrimSpace(policy)
	}
}

// WithWorkflowSharedBus attaches a SharedFindingBus for multi-agent broadcast,
// pub/sub, and request-grant handoffs with causal cursor ordering across nodes.
func WithWorkflowSharedBus(bus *SharedFindingBus) WorkflowOption {
	return func(r *WorkflowRunner) {
		r.sharedBus = bus
	}
}

// NewWorkflowRunner makes a runner over a CortexDB handle.
func NewWorkflowRunner(db *cortexdb.DB, opts ...WorkflowOption) *WorkflowRunner {
	r := &WorkflowRunner{
		db:              db,
		nodeModels:      map[string]StructuredGenerator{},
		kindModels:      map[string]StructuredGenerator{},
		namedModels:     map[string]StructuredGenerator{},
		pricing:         pool.DefaultPricingTable(),
		tools:           map[string]ToolFunc{},
		nodes:           map[string]NodeFunc{},
		workers:         4,
		worker:          "agent-go",
		idle:            200 * time.Millisecond,
		logger:          slog.Default(),
		untrustedInputs: map[string]bool{},
		taintedNodes:    map[string]map[string]string{},
	}
	for _, opt := range opts {
		opt(r)
	}
	if r.tracer == nil {
		r.tracer = otel.GetTracerProvider().Tracer("agent-go/cortexbridge/workflow")
	}
	return r
}

// ForkFromNode forks a new executable workflow instance from a checkpointed
// node boundary of an existing instance and runs it to completion.
func (r *WorkflowRunner) ForkFromNode(ctx context.Context, req cortexdb.WorkflowForkRequest) (cortexdb.WorkflowInstance, error) {
	forked, err := r.db.ForkWorkflowFromNode(ctx, req)
	if err != nil {
		return cortexdb.WorkflowInstance{}, err
	}
	return r.Run(ctx, forked.ID)
}

// CostStats delegates to CortexDB's execution graph cost-per-success analytics.
func (r *WorkflowRunner) CostStats(ctx context.Context, req cortexdb.ExecutionCostStatsRequest) (*cortexdb.ExecutionCostStatsResponse, error) {
	return r.db.ExecutionCostStats(ctx, req)
}

// RunIdleMaintenance delegates to CortexDB's idle memory tiering, learning GC,
// experience consolidation, and optional PageRank refresh cycle.
func (r *WorkflowRunner) RunIdleMaintenance(ctx context.Context, req cortexdb.IdleMaintenanceRequest) (*cortexdb.IdleMaintenanceResponse, error) {
	return r.db.RunIdleMaintenance(ctx, req)
}

// AuditGovernance delegates to CortexDB's compliance audit query over the
// execution graph.
func (r *WorkflowRunner) AuditGovernance(ctx context.Context, req cortexdb.ExecutionAuditRequest) (*cortexdb.ExecutionAuditResponse, error) {
	return r.db.AuditExecutionGovernance(ctx, req)
}

// SharedBus returns the SharedFindingBus configured on this runner, or nil.
func (r *WorkflowRunner) SharedBus() *SharedFindingBus {
	return r.sharedBus
}

// PlanChain delegates to CortexDB's vertical capability I/O dependency planner
// to compute an ordered multi-step tool chain from available DataTypes.
func (r *WorkflowRunner) PlanChain(ctx context.Context, req cortexdb.CapabilityPlanChainRequest) (*cortexdb.CapabilityPlanChainResponse, error) {
	return r.db.PlanCapabilityChain(ctx, req)
}

// DiscoverSkills delegates to CortexDB's SkillNet five-dimensional
// quality-gated skill retrieval with L1/L2 progressive disclosure.
func (r *WorkflowRunner) DiscoverSkills(ctx context.Context, req cortexdb.SkillDiscoverRequest) (*cortexdb.SkillDiscoverResponse, error) {
	return r.db.DiscoverSkills(ctx, req)
}

// SuggestComposites delegates to CortexDB's COLT co-use analyzer to surface
// frequently co-invoked tool pairs.
func (r *WorkflowRunner) SuggestComposites(ctx context.Context, req cortexdb.CapabilitySuggestCompositesRequest) (*cortexdb.CapabilitySuggestCompositesResponse, error) {
	return r.db.SuggestCompositeCapabilities(ctx, req)
}

// Start starts an instance and runs it to the end.
func (r *WorkflowRunner) Start(ctx context.Context, req cortexdb.WorkflowStartRequest) (cortexdb.WorkflowInstance, error) {
	inst, err := r.db.StartWorkflow(ctx, req)
	if err != nil {
		return cortexdb.WorkflowInstance{}, err
	}
	return r.Run(ctx, inst.ID)
}

// InstallTemplate installs one of CortexDB's built-in Dual-Graph starter
// templates (incident_triage, verified_research, change_impact) into the
// backing database.
func (r *WorkflowRunner) InstallTemplate(ctx context.Context, req cortexdb.DualGraphTemplateInstallRequest) (*cortexdb.DualGraphTemplateInstallResponse, error) {
	return r.db.InstallDualGraphTemplate(ctx, req)
}

// Run works on an instance until it is no longer running — completed,
// failed or cancelled — and returns it as it ended. Other runners may work on
// the same instance at once; the store hands each node to one of them.
// Cancelling ctx stops the runner and leaves the instance as it is: the
// leases it held lapse, and another runner picks their nodes up.
func (r *WorkflowRunner) Run(ctx context.Context, instanceID string) (cortexdb.WorkflowInstance, error) {
	if instInfo, err := r.db.GetWorkflowInstance(ctx, instanceID); err == nil && instInfo.Policy.DeadlineMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(instInfo.Policy.DeadlineMS)*time.Millisecond)
		defer cancel()
	}
	ctx, runSpan := r.tracer.Start(ctx, "workflow.run", trace.WithAttributes(
		attribute.String("workflow.instance_id", instanceID),
		attribute.String("workflow.worker", r.worker),
	))
	defer runSpan.End()
	ctx = propagateCortexTrace(ctx)

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		fatal   error
		wake    = make(chan struct{}, r.workers)
		stopped = make(chan struct{})
		once    sync.Once
	)
	stop := func(err error) {
		once.Do(func() {
			mu.Lock()
			fatal = err
			mu.Unlock()
			close(stopped)
		})
	}
	nudge := func() {
		for range r.workers {
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	}
	for w := range r.workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("%s/%d", r.worker, w)
			for {
				select {
				case <-stopped:
					return
				case <-ctx.Done():
					stop(ctx.Err())
					return
				default:
				}
				resp, err := r.db.ClaimWorkflowNodes(ctx, cortexdb.WorkflowClaimRequest{InstanceID: instanceID, Worker: name})
				if err != nil {
					stop(fmt.Errorf("claim: %w", err))
					return
				}
				if resp.Status != cortexdb.WorkflowInstanceRunning {
					stop(nil)
					nudge()
					return
				}
				if len(resp.Claims) == 0 {
					select {
					case <-wake:
					case <-time.After(r.idle):
					case <-stopped:
						return
					case <-ctx.Done():
						stop(ctx.Err())
						return
					}
					continue
				}
				for _, c := range resp.Claims {
					if err := r.runNode(ctx, c); err != nil {
						stop(err)
						return
					}
				}
				nudge()
			}
		}()
	}
	wg.Wait()
	mu.Lock()
	err := fatal
	mu.Unlock()
	inst, getErr := r.db.GetWorkflowInstance(context.WithoutCancel(ctx), instanceID)
	runSpan.SetAttributes(attribute.String("workflow.status", inst.Status))
	if err != nil {
		runSpan.RecordError(err)
		runSpan.SetStatus(codes.Error, err.Error())
		return inst, err
	}
	if getErr != nil {
		runSpan.RecordError(getErr)
		runSpan.SetStatus(codes.Error, getErr.Error())
		return inst, getErr
	}
	if inst.Status == cortexdb.WorkflowInstanceFailed && inst.Error != "" {
		runSpan.SetStatus(codes.Error, inst.Error)
	}
	_ = r.db.MirrorWorkflow(context.WithoutCancel(ctx), instanceID)
	return inst, nil
}

// runNode runs one claimed node and reports it. Only a failure to reach the
// store is returned: a node that fails is reported as failed, and the policy
// decides what that means.
func (r *WorkflowRunner) runNode(ctx context.Context, c cortexdb.WorkflowClaim) error {
	ctx, span := r.tracer.Start(ctx, "workflow.node", trace.WithAttributes(
		attribute.String("workflow.instance_id", c.InstanceID),
		attribute.String("workflow.node_id", c.NodeID),
		attribute.String("workflow.node_kind", c.Kind),
		attribute.Int("workflow.attempt", c.Attempt),
	))
	defer span.End()
	ctx = propagateCortexTrace(ctx)

	parentCtx := ctx
	nodeCtx := ctx
	var nodeCancel context.CancelFunc
	if c.BudgetMS > 0 {
		nodeCtx, nodeCancel = context.WithTimeout(ctx, time.Duration(c.BudgetMS)*time.Millisecond)
		defer nodeCancel()
	}

	run := &NodeRun{Claim: c, runner: r}
	if taintReason := r.resolveInitialNodeTaint(nodeCtx, c); taintReason != "" {
		run.markTainted(taintReason)
		span.SetAttributes(
			attribute.Bool("workflow.ifc.tainted", true),
			attribute.String("workflow.ifc.taint_reason", taintReason),
		)
	}
	fn := r.nodes[c.NodeID]
	if fn == nil {
		fn = r.defaultNode(c.Kind)
	}
	res, err := fn(nodeCtx, run)
	if parentCtx.Err() != nil {
		// Parent stopped: leave the lease to lapse rather than report a failure
		// that was ours, not the node's.
		span.RecordError(parentCtx.Err())
		span.SetStatus(codes.Error, parentCtx.Err().Error())
		return parentCtx.Err()
	}
	if err == nil && nodeCtx.Err() != nil {
		err = fmt.Errorf("node %s exceeded latency budget (%dms): %w", c.NodeID, c.BudgetMS, nodeCtx.Err())
	}
	promptTok, compTok, cachedTok, estCost, modelName, escalations := run.usageSummary()
	tokens := res.Tokens
	if tokens == 0 {
		tokens = int64(promptTok + compTok)
	}
	costUSD := res.CostUSD
	if costUSD == 0 {
		costUSD = estCost
	}
	if promptTok > 0 || compTok > 0 {
		span.SetAttributes(
			attribute.Int("gen_ai.usage.input_tokens", promptTok),
			attribute.Int("gen_ai.usage.output_tokens", compTok),
			attribute.Int("gen_ai.usage.cached_input_tokens", cachedTok),
		)
	}
	if costUSD > 0 {
		span.SetAttributes(attribute.Float64("gen_ai.usage.cost_usd", costUSD))
	}
	if modelName != "" {
		span.SetAttributes(attribute.String("gen_ai.response.model", modelName))
	}
	if escalations > 0 {
		span.SetAttributes(attribute.Int("workflow.llm.escalations", escalations))
	}
	if res.Branch != "" {
		span.SetAttributes(attribute.String("workflow.branch", res.Branch))
	}
	if res.Passed != nil {
		span.SetAttributes(attribute.Bool("workflow.passed", *res.Passed))
	}

	var gov *cortexdb.StepGovernance
	humanReview := run.HumanReviewRequired()
	if r.accessRole != "" || r.retentionPolicy != "" || humanReview {
		gov = &cortexdb.StepGovernance{
			AccessRole:          r.accessRole,
			HumanReviewRequired: humanReview,
			RetentionPolicy:     r.retentionPolicy,
		}
	}

	report := cortexdb.WorkflowReportRequest{InstanceID: c.InstanceID, NodeID: c.NodeID, Lease: c.Lease,
		Output: res.Output, Branch: res.Branch, Passed: res.Passed, Reason: res.Reason, Patch: res.Patch,
		Tokens: tokens, CostUSD: costUSD, Confidence: res.Confidence, ModelID: modelName, Escalations: escalations,
		Governance: gov}
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		report = cortexdb.WorkflowReportRequest{InstanceID: c.InstanceID, NodeID: c.NodeID, Lease: c.Lease,
			Status: cortexdb.WorkflowFailed, Error: err.Error(), Tokens: report.Tokens, CostUSD: report.CostUSD,
			ModelID: modelName, Escalations: escalations, Governance: gov}
	}
	if _, err := r.db.ReportWorkflowNode(parentCtx, report); err != nil {
		if errors.Is(err, cortexdb.ErrWorkflowRefused) {
			r.logger.Warn("workflow report refused", "instance", c.InstanceID, "node", c.NodeID, "attempt", c.Attempt, "err", err)
			return nil
		}
		return fmt.Errorf("report %s: %w", c.NodeID, err)
	}
	return nil
}

func (r *WorkflowRunner) defaultNode(kind string) NodeFunc {
	switch kind {
	case cortexdb.WorkflowReasoning:
		return r.reason
	case cortexdb.WorkflowDecision:
		return r.decide
	case cortexdb.WorkflowValidation:
		return r.validate
	default:
		return r.execute
	}
}

// --- The node in hand ---------------------------------------------------------

// NodeRun is a claimed node while it runs: its claim, and the calls it makes
// through the registry.
type NodeRun struct {
	Claim  cortexdb.WorkflowClaim
	runner *WorkflowRunner

	mu               sync.Mutex
	promptTokens     int
	completionTokens int
	cachedTokens     int
	lastCallTokens   int64
	costUSD          float64
	escalations         int
	model               string
	taintReason         string
	humanReviewRequired bool
}

// SharedBus returns the runner's SharedFindingBus, or nil if none was attached.
func (n *NodeRun) SharedBus() *SharedFindingBus {
	if n == nil || n.runner == nil {
		return nil
	}
	return n.runner.sharedBus
}

// HumanReviewRequired reports whether this node crossed an approval gate or
// taint-escalated human review check during execution.
func (n *NodeRun) HumanReviewRequired() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.humanReviewRequired
}

func (n *NodeRun) markHumanReview() {
	n.mu.Lock()
	n.humanReviewRequired = true
	n.mu.Unlock()
}

// IsTainted reports whether this node has processed untrusted data under IFC
// taint tracking (either inherited from upstream nodes/inputs or returned by
// an untrusted tool).
func (n *NodeRun) IsTainted() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.taintReason != ""
}

// TaintReason returns why this node is marked tainted, or "" when clean.
func (n *NodeRun) TaintReason() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.taintReason
}

func (n *NodeRun) markTainted(reason string) {
	if reason == "" {
		return
	}
	n.mu.Lock()
	if n.taintReason == "" {
		n.taintReason = reason
	}
	n.mu.Unlock()
	n.runner.setNodeTaint(n.Claim.InstanceID, n.Claim.NodeID, reason)
}

func (r *WorkflowRunner) setNodeTaint(instanceID, nodeID, reason string) {
	if instanceID == "" || nodeID == "" || reason == "" {
		return
	}
	r.taintMu.Lock()
	defer r.taintMu.Unlock()
	if r.taintedNodes[instanceID] == nil {
		r.taintedNodes[instanceID] = map[string]string{}
	}
	if _, exists := r.taintedNodes[instanceID][nodeID]; !exists {
		r.taintedNodes[instanceID][nodeID] = reason
	}
}

func (r *WorkflowRunner) getNodeTaint(instanceID, nodeID string) string {
	r.taintMu.RLock()
	defer r.taintMu.RUnlock()
	if m := r.taintedNodes[instanceID]; m != nil {
		return m[nodeID]
	}
	return ""
}

// resolveInitialNodeTaint determines whether a newly claimed node starts out
// tainted from untrusted workflow inputs or tainted upstream DAG parents.
func (r *WorkflowRunner) resolveInitialNodeTaint(ctx context.Context, c cortexdb.WorkflowClaim) string {
	if existing := r.getNodeTaint(c.InstanceID, c.NodeID); existing != "" {
		return existing
	}
	for k := range r.untrustedInputs {
		if _, present := c.Input[k]; present {
			return "untrusted input " + k
		}
	}
	// Check upstream DAG dependencies and explicit input bindings from the instance definition.
	inst, err := r.db.GetWorkflowInstance(ctx, c.InstanceID)
	if err != nil {
		return ""
	}
	for _, node := range inst.Nodes {
		if node.ID != c.NodeID {
			continue
		}
		for _, src := range node.Bind {
			if rest, ok := strings.CutPrefix(src, "input."); ok {
				topKey, _, _ := strings.Cut(rest, ".")
				if r.untrustedInputs[topKey] {
					return "untrusted input " + topKey
				}
			}
			if parentID, _, ok := strings.Cut(src, "."); ok && parentID != "input" {
				if reason := r.getNodeTaint(c.InstanceID, parentID); reason != "" {
					return fmt.Sprintf("propagated from %s (%s)", parentID, reason)
				}
			}
		}
		for _, parentID := range node.After {
			if reason := r.getNodeTaint(c.InstanceID, parentID); reason != "" {
				return fmt.Sprintf("propagated from %s (%s)", parentID, reason)
			}
		}
		break
	}
	return ""
}

func (n *NodeRun) recordUsage(u *domain.TokenUsage, model string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if model != "" {
		n.model = model
	}
	if u != nil {
		n.promptTokens += u.PromptTokens
		n.completionTokens += u.CompletionTokens
		n.cachedTokens += u.CachedPromptTokens
		n.lastCallTokens = int64(u.PromptTokens + u.CompletionTokens)
		if n.runner != nil && n.runner.pricing != nil {
			n.costUSD += n.runner.pricing.EstimateCostUSD(firstNonEmptyModel(model, n.model, n.Claim.Model), u)
		}
	} else {
		n.lastCallTokens = 0
	}
}

func (n *NodeRun) recordEscalation() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.escalations++
}

func (n *NodeRun) consumeLastCallTokens() int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	t := n.lastCallTokens
	n.lastCallTokens = 0
	return t
}

func (n *NodeRun) usageSummary() (prompt, completion, cached int, costUSD float64, model string, escalations int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.promptTokens, n.completionTokens, n.cachedTokens, n.costUSD, n.model, n.escalations
}

func firstNonEmptyModel(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// Call calls a registered tool the node names. The store checks the
// arguments before the call and the result after it, and records both; a
// graph_write tool CortexDB holds is run by the store itself. Tools declaring
// RequiresApproval must pass the runner's ApprovalFunc first; every approval
// decision (approved or denied) is recorded in CortexDB's decision ledger.
func (n *NodeRun) Call(ctx context.Context, tool string, args map[string]any) (any, error) {
	r := n.runner
	name, _, _ := strings.Cut(tool, "@")
	spec, hasSpec := n.toolSpec(name)
	ctx, span := r.tracer.Start(ctx, "workflow.tool", trace.WithAttributes(
		attribute.String("workflow.instance_id", n.Claim.InstanceID),
		attribute.String("workflow.node_id", n.Claim.NodeID),
		attribute.String("workflow.tool.name", name),
		attribute.Bool("workflow.tool.requires_approval", hasSpec && spec.RequiresApproval),
	))
	defer span.End()
	ctx = propagateCortexTrace(ctx)

	start := cortexdb.WorkflowToolCallStart{InstanceID: n.Claim.InstanceID, NodeID: n.Claim.NodeID, Lease: n.Claim.Lease, Tool: tool, Args: args}
	if hasSpec {
		if err := n.enforceToolGates(ctx, span, spec, args); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return nil, err
		}
	}
	if _, ok := r.tools[name]; !ok && n.toolKind(name) == cortexdb.WorkflowToolGraphWrite {
		res, err := r.db.InvokeWorkflowTool(ctx, start)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return nil, err
		}
		if hasSpec && spec.DataTrust == cortexdb.WorkflowDataUntrusted {
			n.markTainted("untrusted tool " + spec.Name)
		}
		return res, nil
	}
	fn, ok := r.tools[name]
	if !ok {
		err := fmt.Errorf("no implementation of tool %s: pass WithWorkflowTool(%q, …)", name, name)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	res, err := n.callWith(ctx, tool, args, fn)
	if err == nil {
		if hasSpec && spec.DataTrust == cortexdb.WorkflowDataUntrusted {
			n.markTainted("untrusted tool " + spec.Name)
		}
		return res, nil
	}

	// Attempt functional cluster failover to trust-ranked peers when enabled.
	if r.clusterFailover && hasSpec && spec.Cluster != "" {
		if altRes, handled, altErr := n.tryClusterFailover(ctx, span, spec, args, err); handled {
			if altErr != nil {
				span.RecordError(altErr)
				span.SetStatus(codes.Error, altErr.Error())
				return nil, altErr
			}
			return altRes, nil
		}
	}

	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
	return nil, err
}

// enforceToolGates enforces Information Flow Control (IFC) taint policies and
// capability approval gates before a tool is invoked.
func (n *NodeRun) enforceToolGates(ctx context.Context, span trace.Span, spec cortexdb.WorkflowTool, args map[string]any) error {
	r := n.runner
	requireApproval := spec.RequiresApproval
	taintReason := n.TaintReason()

	if taintReason != "" && r.taintPolicy != TaintPolicyOff {
		effect := spec.Effect
		if effect == "" && spec.Kind == cortexdb.WorkflowToolAPI {
			effect = cortexdb.WorkflowEffectExternal
		}
		switch r.taintPolicy {
		case TaintPolicyBlockExternal:
			if effect == cortexdb.WorkflowEffectExternal {
				err := fmt.Errorf("%w: tool %s (effect=%s) blocked on tainted node %s (%s)",
					ErrTaintViolation, spec.Name, effect, n.Claim.NodeID, taintReason)
				span.AddEvent("workflow.taint_blocked", trace.WithAttributes(
					attribute.String("workflow.tool.name", spec.Name),
					attribute.String("workflow.ifc.taint_reason", taintReason),
				))
				n.recordDecisionAudit(ctx, span, "ifc_taint", spec, args, "denied", err.Error())
				return err
			}
		case TaintPolicyRequireApproval:
			if effect == cortexdb.WorkflowEffectExternal || effect == cortexdb.WorkflowEffectWrite {
				requireApproval = true
				span.AddEvent("workflow.taint_escalated", trace.WithAttributes(
					attribute.String("workflow.tool.name", spec.Name),
					attribute.String("workflow.ifc.taint_reason", taintReason),
				))
			}
		}
	}

	if !requireApproval {
		return nil
	}
	n.markHumanReview()
	auditReason := ""
	if taintReason != "" && r.taintPolicy == TaintPolicyRequireApproval {
		auditReason = "tainted data escalation: " + taintReason
	}
	if r.approve == nil {
		err := fmt.Errorf("%w: %s (pass WithWorkflowApproval)", ErrApprovalRequired, spec.Name)
		if auditReason != "" {
			err = fmt.Errorf("%w (%s)", err, auditReason)
		}
		n.recordApprovalAudit(ctx, span, spec, args, "denied", err.Error())
		return err
	}
	if err := r.approve(ctx, n.Claim, spec, args); err != nil {
		deniedErr := fmt.Errorf("approval denied for %s: %w", spec.Name, err)
		reason := err.Error()
		if auditReason != "" {
			reason = auditReason + "; " + reason
		}
		n.recordApprovalAudit(ctx, span, spec, args, "denied", reason)
		return deniedErr
	}
	n.recordApprovalAudit(ctx, span, spec, args, "approved", auditReason)
	return nil
}

// tryClusterFailover queries CortexDB's vertical capability graph for
// trust-ranked peers in the same functional cluster and invokes the best
// available backup tool.
func (n *NodeRun) tryClusterFailover(ctx context.Context, span trace.Span, failedSpec cortexdb.WorkflowTool, args map[string]any, primaryErr error) (any, bool, error) {
	r := n.runner
	disc, err := r.db.DiscoverCapabilities(ctx, cortexdb.CapabilityDiscoverRequest{
		Cluster:  failedSpec.Cluster,
		MinTrust: r.clusterMinTrust,
	})
	if err != nil || disc == nil {
		return nil, false, nil
	}
	var lastErr error
	attempted := false
	for _, cand := range disc.Capabilities {
		if cand.Name == failedSpec.Name {
			continue
		}
		altFn, ok := r.tools[cand.Name]
		if !ok {
			continue
		}
		altSpec, listed := n.toolSpec(cand.Name)
		if !listed {
			altSpec = cortexdb.WorkflowTool{
				Name:             cand.Name,
				Version:          cand.Version,
				Kind:             cand.Kind,
				Effect:           cand.Effect,
				Cluster:          cand.Cluster,
				DataTrust:        cand.DataTrust,
				RequiresApproval: cand.RequiresApproval,
			}
		}
		if err := n.enforceToolGates(ctx, span, altSpec, args); err != nil {
			lastErr = err
			continue
		}
		attempted = true
		span.AddEvent("workflow.tool.failover", trace.WithAttributes(
			attribute.String("workflow.failover.from", failedSpec.Name),
			attribute.String("workflow.failover.to", cand.Name),
			attribute.String("workflow.failover.cluster", failedSpec.Cluster),
			attribute.Float64("workflow.failover.trust_score", cand.TrustScore),
			attribute.String("workflow.failover.reason", primaryErr.Error()),
		))
		var (
			altRes any
			altErr error
		)
		if listed {
			altRes, altErr = n.callWith(ctx, cand.Name, args, altFn)
		} else {
			_, failSpan := r.tracer.Start(ctx, "workflow.tool.failover", trace.WithAttributes(
				attribute.String("workflow.tool.name", cand.Name),
				attribute.String("workflow.failover.cluster", failedSpec.Cluster),
			))
			altRes, altErr = altFn(ctx, args)
			if altErr != nil {
				failSpan.RecordError(altErr)
				failSpan.SetStatus(codes.Error, altErr.Error())
			}
			failSpan.End()
		}
		if altErr == nil {
			if altSpec.DataTrust == cortexdb.WorkflowDataUntrusted {
				n.markTainted("untrusted tool " + altSpec.Name)
			}
			return altRes, true, nil
		}
		lastErr = altErr
	}
	if !attempted && lastErr == nil {
		return nil, false, nil
	}
	return nil, true, fmt.Errorf("cluster %q failover exhausted (primary %s: %v; last backup: %w)", failedSpec.Cluster, failedSpec.Name, primaryErr, lastErr)
}

func (n *NodeRun) recordApprovalAudit(ctx context.Context, span trace.Span, spec cortexdb.WorkflowTool, args map[string]any, verdict, reason string) {
	span.AddEvent("workflow.approval", trace.WithAttributes(
		attribute.String("workflow.tool.name", spec.Name),
		attribute.String("workflow.approval.verdict", verdict),
		attribute.String("workflow.approval.reason", reason),
	))
	n.recordDecisionAudit(ctx, span, "approval", spec, args, verdict, reason)
}

func (n *NodeRun) recordDecisionAudit(ctx context.Context, span trace.Span, kind string, spec cortexdb.WorkflowTool, args map[string]any, verdict, reason string) {
	argsJSON, _ := json.Marshal(args)
	note := fmt.Sprintf("workflow %s node %s (attempt %d) tool %s: %s (args=%s)",
		n.Claim.InstanceID, n.Claim.NodeID, n.Claim.Attempt, spec.Name, verdict, truncate(string(argsJSON), 300))
	if reason != "" {
		note += " — " + reason
	}
	req := cortexdb.DecisionRecordRequest{
		Kind:    kind,
		Actor:   n.runner.worker,
		Verdict: verdict,
		Note:    note,
		Subject: cortexdb.CapabilityIDPrefix + spec.Name,
		Source:  "workflow:" + n.Claim.InstanceID,
	}
	if _, err := n.runner.db.RecordDecision(ctx, req); err != nil {
		// Retry without Subject if the Capability node was not projected yet.
		req.Subject = ""
		if _, err2 := n.runner.db.RecordDecision(ctx, req); err2 != nil {
			n.runner.logger.Warn("workflow decision audit record failed", "kind", kind, "instance", n.Claim.InstanceID, "node", n.Claim.NodeID, "tool", spec.Name, "err", err2)
		}
	}
}

func (n *NodeRun) toolSpec(name string) (cortexdb.WorkflowTool, bool) {
	for _, t := range n.Claim.Tools {
		if t.Name == name {
			return t, true
		}
	}
	return cortexdb.WorkflowTool{}, false
}

func (n *NodeRun) toolKind(name string) string {
	if t, ok := n.toolSpec(name); ok {
		return t.Kind
	}
	return ""
}

func (r *WorkflowRunner) resolveGenerator(c cortexdb.WorkflowClaim, modelHint, tierHint string) (StructuredGenerator, string) {
	if m := r.nodeModels[c.NodeID]; m != nil && modelHint == "" && tierHint == "" {
		return m, c.Model
	}
	if modelHint != "" {
		if m := r.namedModels[modelHint]; m != nil {
			return m, modelHint
		}
	}
	if tierHint != "" {
		if m := r.namedModels[tierHint]; m != nil {
			return m, modelHint
		}
	}
	if c.Model != "" {
		if m := r.namedModels[c.Model]; m != nil {
			return m, c.Model
		}
	}
	if c.ModelTier != "" {
		if m := r.namedModels[c.ModelTier]; m != nil {
			return m, c.Model
		}
	}
	if m := r.kindModels[c.Kind]; m != nil {
		return m, firstNonEmptyModel(modelHint, c.Model)
	}
	return r.model, firstNonEmptyModel(modelHint, c.Model)
}

func (r *WorkflowRunner) effectiveModelOptionsForClaim(c cortexdb.WorkflowClaim, modelOverride string) *domain.GenerationOptions {
	base := r.effectiveModelOptions()
	var opts domain.GenerationOptions
	if base != nil {
		opts = *base
	}
	changed := base != nil
	if m := strings.TrimSpace(modelOverride); m != "" {
		opts.Model = m
		changed = true
	}
	if c.Thinking != nil {
		think := *c.Thinking
		opts.Think = &think
		opts.Reasoning = think
		changed = true
	}
	if !changed {
		return nil
	}
	return &opts
}

func (n *NodeRun) invokeGenerator(ctx context.Context, gen StructuredGenerator, prompt string, schema map[string]any, modelOverride string) (map[string]any, string, error) {
	r := n.runner
	ctx, span := r.tracer.Start(ctx, "workflow.llm", trace.WithAttributes(
		attribute.String("workflow.instance_id", n.Claim.InstanceID),
		attribute.String("workflow.node_id", n.Claim.NodeID),
		attribute.String("workflow.node_kind", n.Claim.Kind),
		attribute.Int("workflow.attempt", n.Claim.Attempt),
	))
	defer span.End()

	opts := r.effectiveModelOptionsForClaim(n.Claim, modelOverride)
	res, err := gen.GenerateStructured(ctx, prompt, schema, opts)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, modelOverride, err
	}
	resolvedModel := firstNonEmptyModel(res.Model, modelOverride)
	n.recordUsage(res.Usage, resolvedModel)
	if resolvedModel != "" {
		span.SetAttributes(attribute.String("gen_ai.response.model", resolvedModel))
	}
	if res.Usage != nil {
		span.SetAttributes(
			attribute.Int("gen_ai.usage.input_tokens", res.Usage.PromptTokens),
			attribute.Int("gen_ai.usage.output_tokens", res.Usage.CompletionTokens),
			attribute.Int("gen_ai.usage.cached_input_tokens", res.Usage.CachedPromptTokens),
		)
	}
	if !res.Valid {
		err := fmt.Errorf("the model's answer does not meet the schema: %s", truncate(res.Raw, 300))
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, resolvedModel, err
	}
	obj, err := structuredObject(res)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, resolvedModel, err
	}
	return obj, resolvedModel, nil
}

// Ask asks the model for a value meeting schema. Supports per-node/kind/tier
// routing and threshold-based cascade escalation (WorkflowClaim.Cascade). When
// the node names a registered model tool, the question goes through it and is
// on the record as that tool's call.
func (n *NodeRun) Ask(ctx context.Context, prompt string, schema map[string]any) (map[string]any, error) {
	r := n.runner
	ask := func(ctx context.Context, _ map[string]any) (any, error) {
		if len(n.Claim.Cascade) > 0 {
			var lastErr error
			for idx, rung := range n.Claim.Cascade {
				gen, modelOverride := r.resolveGenerator(n.Claim, rung.Model, rung.Tier)
				if gen == nil {
					lastErr = fmt.Errorf("node %s cascade rung %d (%s/%s) has no model generator", n.Claim.NodeID, idx, rung.Model, rung.Tier)
					continue
				}
				obj, resolvedModel, err := n.invokeGenerator(ctx, gen, prompt, schema, modelOverride)
				isLast := idx == len(n.Claim.Cascade)-1
				if err == nil {
					if isLast || rung.MinConfidence <= 0 {
						return obj, nil
					}
					if conf, ok := extractConfidence(obj); ok && conf >= rung.MinConfidence {
						return obj, nil
					}
					// Confidence below threshold: escalate unless latency deadline is nearly spent.
					if ctx.Err() != nil {
						return obj, nil
					}
					n.recordEscalation()
					trace.SpanFromContext(ctx).AddEvent("workflow.llm.escalate", trace.WithAttributes(
						attribute.String("workflow.node_id", n.Claim.NodeID),
						attribute.String("workflow.cascade.from_model", resolvedModel),
						attribute.Int("workflow.cascade.rung", idx),
						attribute.Float64("workflow.cascade.min_confidence", rung.MinConfidence),
					))
					continue
				}
				lastErr = err
				if !isLast && ctx.Err() == nil {
					n.recordEscalation()
					trace.SpanFromContext(ctx).AddEvent("workflow.llm.escalate", trace.WithAttributes(
						attribute.String("workflow.node_id", n.Claim.NodeID),
						attribute.String("workflow.cascade.from_model", resolvedModel),
						attribute.Int("workflow.cascade.rung", idx),
						attribute.String("workflow.cascade.reason", err.Error()),
					))
				}
			}
			return nil, lastErr
		}
		gen, modelOverride := r.resolveGenerator(n.Claim, "", "")
		if gen == nil {
			return nil, fmt.Errorf("node %s (%s) needs a model: pass WithWorkflowModel", n.Claim.NodeID, n.Claim.Kind)
		}
		obj, _, err := n.invokeGenerator(ctx, gen, prompt, schema, modelOverride)
		return obj, err
	}
	for _, t := range n.Claim.Tools {
		if t.Kind != cortexdb.WorkflowToolModel {
			continue
		}
		// A model tool with an implementation of its own routes the
		// question itself (another provider, a cache); one without is the
		// runner's model, on the record under the tool's name.
		args := map[string]any{"prompt": prompt, "schema": schema}
		fn := r.tools[t.Name]
		if fn == nil {
			fn = ask
		}
		out, err := n.callWith(ctx, t.Name, args, fn)
		if err != nil {
			return nil, err
		}
		m, ok := out.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("model tool %s answered %T, not an object", t.Name, out)
		}
		return m, nil
	}
	out, err := ask(ctx, nil)
	if err != nil {
		return nil, err
	}
	return out.(map[string]any), nil
}

func extractConfidence(obj map[string]any) (float64, bool) {
	if obj == nil {
		return 0, false
	}
	switch v := obj["confidence"].(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	}
	return 0, false
}

// callWith records a call to a registered tool around fn.
func (n *NodeRun) callWith(ctx context.Context, tool string, args map[string]any, fn ToolFunc) (any, error) {
	r := n.runner
	call, err := r.db.StartWorkflowToolCall(ctx, cortexdb.WorkflowToolCallStart{InstanceID: n.Claim.InstanceID, NodeID: n.Claim.NodeID,
		Lease: n.Claim.Lease, Tool: tool, Args: args})
	if err != nil {
		return nil, err
	}
	began := time.Now()
	result, callErr := fn(ctx, args)
	end := cortexdb.WorkflowToolCallEnd{InstanceID: n.Claim.InstanceID, NodeID: n.Claim.NodeID, Lease: n.Claim.Lease, CallID: call.CallID,
		Result: result, DurationMS: max(time.Since(began).Milliseconds(), 1), Tokens: n.consumeLastCallTokens()}
	if callErr != nil {
		end.Result, end.Error = nil, callErr.Error()
	}
	if err := r.db.EndWorkflowToolCall(ctx, end); err != nil {
		return nil, err
	}
	if callErr != nil {
		return nil, fmt.Errorf("%s: %w", tool, callErr)
	}
	return result, nil
}

// --- The default nodes --------------------------------------------------------

func (r *WorkflowRunner) reason(ctx context.Context, n *NodeRun) (NodeResult, error) {
	c := n.Claim
	output := c.OutputSchema
	if len(output) == 0 {
		output = map[string]any{"type": "object"}
	}

	// Bounded interleaved tool-calling loop when the reasoning node declares
	// MaxToolTurns > 0 and non-model tools.
	var actionTools []string
	for _, t := range c.Tools {
		if t.Kind != cortexdb.WorkflowToolModel {
			actionTools = append(actionTools, t.Name)
		}
	}
	if c.MaxToolTurns > 0 && len(actionTools) > 0 && !c.Replan {
		return r.reasonWithToolLoop(ctx, n, output, actionTools)
	}

	schema := output
	if c.Replan {
		schema = map[string]any{
			"type":     "object",
			"required": []any{"output"},
			"properties": map[string]any{
				"output": output,
				"patch":  workflowPatchSchema(),
			},
		}
	}
	var reflection string
	if r.reflectRetry && len(c.Rework) > 0 && c.Kind == cortexdb.WorkflowReasoning {
		if ref, rerr := n.generateReworkReflection(ctx); rerr == nil && ref != "" {
			reflection = ref
			trace.SpanFromContext(ctx).AddEvent("workflow.rrr.reflect", trace.WithAttributes(
				attribute.String("workflow.node_id", c.NodeID),
				attribute.String("workflow.rrr.reflection", truncate(ref, 400)),
			))
		}
	}

	prompt := nodePrompt(c, "")
	if reflection != "" {
		prompt += "\nSelf-reflection on prior failure:\n" + reflection + "\nApply this correction now.\n"
	}
	answer, err := n.Ask(ctx, prompt, schema)
	if err != nil {
		return NodeResult{}, err
	}
	if reflection != "" {
		_, _ = r.db.SaveExperience(ctx, cortexdb.AgentExperience{
			TaskType:       c.NodeID,
			ActionTaken:    "reflect_retry",
			ContextSummary: fmt.Sprintf("instance=%s attempt=%d", c.InstanceID, c.Attempt),
			Outcome:        "success",
			Lesson:         reflection,
			Confidence:     0.85,
		})
	}
	if !c.Replan {
		cleaned := stripOptionalNulls(c.OutputSchema, answer)
		res := NodeResult{Output: cleaned}
		if conf, ok := extractConfidence(cleaned); ok {
			res.Confidence = &conf
		}
		return res, nil
	}
	res := NodeResult{}
	out, _ := answer["output"].(map[string]any)
	res.Output = stripOptionalNulls(c.OutputSchema, out)
	if conf, ok := extractConfidence(res.Output); ok {
		res.Confidence = &conf
	}
	if raw, ok := answer["patch"]; ok && raw != nil {
		var patch cortexdb.WorkflowPatch
		if err := remarshal(raw, &patch); err != nil {
			return NodeResult{}, fmt.Errorf("the model's patch: %w", err)
		}
		if len(patch.Add)+len(patch.Replace)+len(patch.Cancel) > 0 {
			res.Patch = &patch
		}
	}
	return res, nil
}

func (n *NodeRun) generateReworkReflection(ctx context.Context) (string, error) {
	reworkJSON, _ := json.Marshal(n.Claim.Rework)
	schema := map[string]any{
		"type":     "object",
		"required": []any{"failure_mode", "correction"},
		"properties": map[string]any{
			"failure_mode": map[string]any{"type": "string"},
			"failure_step": map[string]any{"type": "string"},
			"correction":   map[string]any{"type": "string"},
		},
	}
	prompt := fmt.Sprintf("Your previous attempt at node %q failed validation with diagnostic feedback:\n%s\n\nIdentify the exact failure_mode, failure_step, and concrete correction grounded strictly in this feedback.", n.Claim.NodeID, string(reworkJSON))
	ans, err := n.Ask(ctx, prompt, schema)
	if err != nil {
		return "", err
	}
	mode, _ := ans["failure_mode"].(string)
	step, _ := ans["failure_step"].(string)
	corr, _ := ans["correction"].(string)
	return strings.TrimSpace(fmt.Sprintf("[%s @ %s] %s", mode, step, corr)), nil
}

// reasonWithToolLoop executes a bounded reasoning + tool-calling loop inside a
// WorkflowReasoning node, routing every tool call through NodeRun.Call (so
// schema checks, IFC taint tracking, approval gates, and cluster failover all
// remain enforced) while appending tool results after the Input prefix to
// preserve KV prompt-cache hits.
func (r *WorkflowRunner) reasonWithToolLoop(ctx context.Context, n *NodeRun, outputSchema map[string]any, toolNames []string) (NodeResult, error) {
	c := n.Claim
	toolEnum := make([]any, len(toolNames))
	for i, name := range toolNames {
		toolEnum[i] = name
	}
	loopSchema := map[string]any{
		"type":     "object",
		"required": []any{"action"},
		"properties": map[string]any{
			"action":    map[string]any{"type": "string", "enum": []any{"tool_call", "final"}},
			"tool_name": map[string]any{"type": "string", "enum": toolEnum},
			"tool_args": map[string]any{"type": "object", "additionalProperties": true},
			"final":     outputSchema,
		},
	}

	basePrompt := nodePrompt(c, "You may either call one of the available tools ("+strings.Join(toolNames, ", ")+") by returning action=\"tool_call\" with tool_name and tool_args, or finish by returning action=\"final\" with final.")
	var traceBuf strings.Builder

	for turn := 1; turn <= c.MaxToolTurns; turn++ {
		prompt := basePrompt
		if traceBuf.Len() > 0 {
			prompt += "\nTool observations so far:\n" + traceBuf.String()
		}
		ans, err := n.Ask(ctx, prompt, loopSchema)
		if err != nil {
			return NodeResult{}, err
		}
		action, _ := ans["action"].(string)
		if action == "final" {
			finalObj, _ := ans["final"].(map[string]any)
			cleaned := stripOptionalNulls(c.OutputSchema, finalObj)
			res := NodeResult{Output: cleaned}
			if conf, ok := extractConfidence(cleaned); ok {
				res.Confidence = &conf
			}
			return res, nil
		}
		toolName, _ := ans["tool_name"].(string)
		if toolName == "" {
			return NodeResult{}, fmt.Errorf("reasoning tool loop turn %d: missing tool_name", turn)
		}
		toolArgs, _ := ans["tool_args"].(map[string]any)
		if toolArgs == nil {
			toolArgs = map[string]any{}
		}
		toolRes, err := n.Call(ctx, toolName, toolArgs)
		if err != nil {
			// Preserve hard security/approval denials immediately rather than feeding back.
			if errors.Is(err, ErrTaintViolation) || errors.Is(err, ErrApprovalRequired) {
				return NodeResult{}, err
			}
			fmt.Fprintf(&traceBuf, "Turn %d: %s(%v) -> ERROR: %s\n", turn, toolName, toolArgs, err.Error())
			continue
		}
		resJSON, _ := json.Marshal(toolRes)
		fmt.Fprintf(&traceBuf, "Turn %d: %s(%v) -> %s\n", turn, toolName, toolArgs, truncate(string(resJSON), 1500))
	}

	// Final synthesis turn after tool budget is exhausted.
	finalPrompt := basePrompt + "\nTool observations so far:\n" + traceBuf.String() + "\nNow produce the final structured output."
	finalAns, err := n.Ask(ctx, finalPrompt, outputSchema)
	if err != nil {
		return NodeResult{}, err
	}
	cleaned := stripOptionalNulls(c.OutputSchema, finalAns)
	res := NodeResult{Output: cleaned}
	if conf, ok := extractConfidence(cleaned); ok {
		res.Confidence = &conf
	}
	return res, nil
}

func (r *WorkflowRunner) decide(ctx context.Context, n *NodeRun) (NodeResult, error) {
	c := n.Claim
	branches := make([]any, len(c.Branches))
	for i, b := range c.Branches {
		branches[i] = b
	}
	schema := map[string]any{
		"type":     "object",
		"required": []any{"branch", "reason"},
		"properties": map[string]any{
			"branch": map[string]any{"type": "string", "enum": branches, "description": "the branch to take"},
			"reason": map[string]any{"type": "string", "description": "why, in a sentence"},
		},
	}
	answer, err := n.Ask(ctx, nodePrompt(c, "Choose exactly one branch: "+strings.Join(c.Branches, ", ")+"."), schema)
	if err != nil {
		return NodeResult{}, err
	}
	branch, _ := answer["branch"].(string)
	reason, _ := answer["reason"].(string)
	if !slices.Contains(c.Branches, branch) {
		return NodeResult{}, fmt.Errorf("the model chose %q, not one of %s", branch, strings.Join(c.Branches, ", "))
	}
	return NodeResult{Output: map[string]any{"branch": branch, "reason": reason}, Branch: branch}, nil
}

func (r *WorkflowRunner) validate(ctx context.Context, n *NodeRun) (NodeResult, error) {
	c := n.Claim
	schema := map[string]any{
		"type":     "object",
		"required": []any{"passed", "reason"},
		"properties": map[string]any{
			"passed": map[string]any{"type": "boolean"},
			"reason": map[string]any{"type": "string", "description": "what is wrong, or why it holds"},
		},
	}
	task := "Check the output of " + strings.Join(c.Validates, ", ") + " (under \"validated\" in the input). Pass it only if it does what the node set out to do."
	if _, hasChecks := c.Input["_checks"]; hasChecks {
		task += " Deterministic vertical-graph checks already ran and are attached under \"_checks\" and \"_checks_passed\" in the input; do not pass if \"_checks_passed\" is false unless you explicitly justify why."
	}
	answer, err := n.Ask(ctx, nodePrompt(c, task), schema)
	if err != nil {
		return NodeResult{}, err
	}
	passed, ok := answer["passed"].(bool)
	if !ok {
		return NodeResult{}, fmt.Errorf("the model gave no verdict")
	}
	reason, _ := answer["reason"].(string)
	return NodeResult{Output: map[string]any{"passed": passed, "reason": reason}, Passed: &passed, Reason: reason}, nil
}

func (r *WorkflowRunner) execute(ctx context.Context, n *NodeRun) (NodeResult, error) {
	c := n.Claim
	var tools []string
	for _, t := range c.Tools {
		if t.Kind != cortexdb.WorkflowToolModel {
			tools = append(tools, t.Name)
		}
	}
	if len(tools) != 1 {
		return NodeResult{}, fmt.Errorf("execution node %s names %d tools; the default runs one with the node's input, so pass WithWorkflowNode(%q, …)",
			c.NodeID, len(tools), c.NodeID)
	}
	args := c.Input
	if args == nil {
		args = map[string]any{}
	}
	result, err := n.Call(ctx, tools[0], args)
	if err != nil {
		return NodeResult{}, err
	}
	if m, ok := asObject(result); ok {
		return NodeResult{Output: m}, nil
	}
	return NodeResult{Output: map[string]any{"result": result}}, nil
}

// --- Helpers ------------------------------------------------------------------

func (r *WorkflowRunner) effectiveModelOptions() *domain.GenerationOptions {
	if r.systemPrompt == "" {
		return r.modelOpt
	}
	var opts domain.GenerationOptions
	if r.modelOpt != nil {
		opts = *r.modelOpt
	}
	if opts.SystemPrompt == "" {
		opts.SystemPrompt = r.systemPrompt
	}
	return &opts
}

func propagateCortexTrace(ctx context.Context) context.Context {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return ctx
	}
	flags := "00"
	if sc.IsSampled() {
		flags = "01"
	}
	tp := fmt.Sprintf("00-%s-%s-%s", sc.TraceID().String(), sc.SpanID().String(), flags)
	return cortexobs.WithTraceparent(ctx, tp, sc.TraceState().String())
}

// nodePrompt is what a node is asked: what it is, what it has, what it must
// give back, and, after a failed validation, why the work came back.
//
// Rework feedback is appended AFTER Input so that on a rework attempt the
// entire header + task + Input JSON prefix stays byte-for-byte identical to
// attempt 1, preserving KV/prompt cache hits across rework loops.
func nodePrompt(c cortexdb.WorkflowClaim, task string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are node %q of a workflow", c.NodeID)
	if c.Name != "" {
		fmt.Fprintf(&b, ": %s", c.Name)
	}
	b.WriteString(".\n")
	if task != "" {
		b.WriteString(task + "\n")
	}
	if c.Replan {
		b.WriteString("You may also return a patch to the nodes that have not started: add new ones, replace or cancel pending ones. Return no patch if the plan holds.\n")
	}
	in, _ := json.MarshalIndent(c.Input, "", "  ")
	fmt.Fprintf(&b, "\nInput:\n%s\n", in)
	if len(c.Rework) > 0 {
		fb, _ := json.Marshal(c.Rework)
		fmt.Fprintf(&b, "\nYour earlier output did not pass validation: %s\nFix what it says.\n", fb)
	}
	return b.String()
}

func workflowPatchSchema() map[string]any {
	node := map[string]any{
		"type":     "object",
		"required": []any{"id", "kind"},
		"properties": map[string]any{
			"id":        map[string]any{"type": "string"},
			"kind":      map[string]any{"type": "string", "enum": []any{cortexdb.WorkflowReasoning, cortexdb.WorkflowExecution, cortexdb.WorkflowDecision, cortexdb.WorkflowValidation}},
			"name":      map[string]any{"type": "string"},
			"after":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"tools":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"validates": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"bind":      map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
		},
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"add":     map[string]any{"type": "array", "items": node},
			"replace": map[string]any{"type": "array", "items": node},
			"cancel":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"reason":  map[string]any{"type": "string"},
		},
	}
}

func structuredObject(res *domain.StructuredResult) (map[string]any, error) {
	if m, ok := asObject(res.Data); ok {
		return m, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(res.Raw), &m); err != nil {
		return nil, fmt.Errorf("the model's answer is not a JSON object: %s", truncate(res.Raw, 300))
	}
	return m, nil
}

// asObject reads a value as a JSON object, whatever Go type holds it.
func asObject(v any) (map[string]any, bool) {
	if m, ok := v.(map[string]any); ok {
		return m, true
	}
	if v == nil {
		return nil, false
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

func remarshal(from, to any) error {
	b, err := json.Marshal(from)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, to)
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// stripOptionalNulls removes nil entries for optional fields whose schema does
// not allow null. StrictJSONSchema rewrites optional properties to nullable +
// required for OpenAI/DeepSeek structured outputs, so models return null for
// omitted optional fields; dropping those nulls keeps outputs compliant with
// the original JSON Schema stored in CortexDB.
func stripOptionalNulls(schema, obj map[string]any) map[string]any {
	if len(schema) == 0 || len(obj) == 0 {
		return obj
	}
	props, _ := schema["properties"].(map[string]any)
	if len(props) == 0 {
		return obj
	}
	req := map[string]bool{}
	switch list := schema["required"].(type) {
	case []any:
		for _, item := range list {
			if s, ok := item.(string); ok {
				req[s] = true
			}
		}
	case []string:
		for _, s := range list {
			req[s] = true
		}
	}
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		propSchema, _ := props[k].(map[string]any)
		if v == nil && !req[k] && !schemaAllowsNull(propSchema) {
			continue
		}
		if childObj, ok := v.(map[string]any); ok && len(propSchema) > 0 {
			v = stripOptionalNulls(propSchema, childObj)
		}
		out[k] = v
	}
	return out
}

func schemaAllowsNull(prop map[string]any) bool {
	if len(prop) == 0 {
		return false
	}
	switch t := prop["type"].(type) {
	case string:
		return t == "null"
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok && s == "null" {
				return true
			}
		}
	case []string:
		return slices.Contains(t, "null")
	}
	return false
}
