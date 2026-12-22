package agent

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/liliang-cn/agent-go/v3/pkg/config"
	"github.com/liliang-cn/agent-go/v3/pkg/decision"
	"github.com/liliang-cn/agent-go/v3/pkg/domain"
	agentgolog "github.com/liliang-cn/agent-go/v3/pkg/log"
	"github.com/liliang-cn/agent-go/v3/pkg/mcp"
	"github.com/liliang-cn/agent-go/v3/pkg/memory"
	"github.com/liliang-cn/agent-go/v3/pkg/poolsvc"
	"github.com/liliang-cn/agent-go/v3/pkg/rag/chunker"
	ragprocessor "github.com/liliang-cn/agent-go/v3/pkg/rag/processor"
	ragstore "github.com/liliang-cn/agent-go/v3/pkg/rag/store"
	"github.com/liliang-cn/agent-go/v3/pkg/sandbox"
	"github.com/liliang-cn/agent-go/v3/pkg/skills"
	"github.com/liliang-cn/agent-go/v3/pkg/store"
)

// ============================================================
// Config structures for JSON/YAML style initialization
// ============================================================

// Config holds all agent configuration
type Config struct {
	Name         string `json:"name"`
	DBPath       string `json:"db_path,omitempty"`
	SystemPrompt string `json:"system_prompt,omitempty"`
	Debug        bool   `json:"debug,omitempty"`

	RAG    *RAGConfig    `json:"rag,omitempty"`
	MCP    *MCPConfig    `json:"mcp,omitempty"`
	Memory *MemoryConfig `json:"memory,omitempty"`
	Skills *SkillsConfig `json:"skills,omitempty"`

	ProgressCallback ProgressCallback `json:"-"`
}

// RAGConfig holds RAG configuration
type RAGConfig struct {
	Enabled        bool   `json:"enabled"`
	ChunkSize      int    `json:"chunk_size,omitempty"`
	Overlap        int    `json:"overlap,omitempty"`
	DBPath         string `json:"db_path,omitempty"`
	Collection     string `json:"collection,omitempty"`
	EmbeddingModel string `json:"embedding_model,omitempty"`
}

// MCPConfig holds MCP configuration
type MCPConfig struct {
	Enabled     bool     `json:"enabled"`
	ConfigPaths []string `json:"config_paths,omitempty"`
	// Background starts the servers after Build returns instead of inside it
	// (WithMCPBackgroundStart).
	Background bool `json:"background,omitempty"`
}

// MemoryConfig holds Memory configuration
type MemoryConfig struct {
	Enabled    bool   `json:"enabled"`
	MemoryPath string `json:"memory_path,omitempty"`
	// StoreType selects the backend: one of the built-ins ("file", "cortex",
	// "memoryflow", "graphflow") or any name passed to RegisterMemoryStore.
	StoreType        string   `json:"store_type,omitempty"`
	ReflectThreshold int      `json:"reflect_threshold,omitempty"` // auto-reflect after N new facts (0 = disabled)
	Mission          string   `json:"mission,omitempty"`           // MemoryBank mission statement
	Directives       []string `json:"directives,omitempty"`        // MemoryBank hard directives

	// RetrievalDisabled turns off memory retrieval (the read side) while the
	// write side keeps recording. Zero value = retrieval on.
	RetrievalDisabled bool `json:"retrieval_disabled,omitempty"`

	// AutoStoreDisabled turns off the post-run memory extraction pass (the
	// write side) while retrieval keeps reading. Zero value = auto-store on.
	AutoStoreDisabled bool `json:"auto_store_disabled,omitempty"`

	// DSN is the connection string handed to a registered store factory.
	DSN string `json:"dsn,omitempty"`
	// Options is free-form configuration handed to a registered store factory.
	Options map[string]string `json:"options,omitempty"`
	// Store, when set, is used verbatim: no factory, no registry lookup.
	Store domain.MemoryStore `json:"-"`
}

// SkillsConfig holds Skills configuration
type SkillsConfig struct {
	Enabled bool     `json:"enabled"`
	Paths   []string `json:"paths,omitempty"`
}

// ============================================================
// Builder - chainable configuration for constructing a Service
// ============================================================

// Builder configures and constructs an agent Service via chainable With*
// methods followed by Build().
type Builder struct {
	name               string
	agentgoCfg         *config.Config
	home               string
	inMemory           bool
	dbPath             string
	systemPrompt       string
	debug              bool
	progressCb         ProgressCallback
	permissionHandler  PermissionHandler
	permissionPolicy   PermissionPolicy
	observers          []Observer
	maxConcurrentRuns  int
	maxRunsPerTenant   int
	noConstraints      bool
	observerPayloads   bool
	logger             *slog.Logger
	installableSearch  InstallableSearch
	timeLocation       *time.Location
	clock              func() time.Time
	backgroundTasks    bool
	maxBackgroundTasks int
	// Custom LLM service (optional - if not set, uses global pool)
	llmService domain.Generator
	// Custom Embedder service (optional - used with custom LLM for RAG/Memory)
	embedService domain.Embedder

	enableRAG            bool
	ragCfg               RAGConfig
	enableMCP            bool
	mcpCfgPaths          []string
	mcpBackground        bool
	enableMemory         bool
	memoryCfg            MemoryConfig
	memoryService        domain.MemoryService
	registerGraphTool    bool
	runMemory            RunMemory
	planStore            PlanStore
	toolArgValidationOff bool
	toolReliabilityStore ToolReliabilityStore
	decisionEngine       decision.Engine
	decisionConfidence   float64
	modelRouter          ModelRouter
	modelRoutes          []ModelRoute
	taskStore            TaskStore
	enableSkills         bool
	skillsPaths          []string
	requiredSkills       []string // Build() fails if any of these aren't installed
	toolPolicy           ToolExecutionPolicy

	tools        []*Tool // pre-registered via WithTool/WithTools
	codeModes    []codeModeConfig
	extraModules []Module
	extensions   []Extension

	// Contributed by plugins (see plugin_seams.go). Appended to, never replacing
	// what the caller or the install's defaults already name.
	pluginSkillsPaths []string
	pluginMCPPaths    []string
	plugins           []PluginInfo
	subagents         []SubagentSpec

	subagentMaxDepth    int
	subagentMaxParallel int

	// delegation is nil unless WithDelegation was called; nil means the built-in
	// delegation tools follow whether sub-agents were configured.
	delegation *bool
	// omitLengthLimits drops the numeric length anchors from the system prompt.
	omitLengthLimits bool
	// projectInstructions is nil unless WithProjectInstructions was called.
	projectInstructions *ProjectInstructions

	// Execution capabilities (all optional, zero-value = disabled)
	sandbox       sandbox.Sandbox
	enableDeliver bool
	autonomy      AutonomyProfile
	promptCache   domain.PromptCacheMode
	notesFile     string
	// toolOutputLimit is WithToolOutputLimit: 0 = default, <0 = off.
	toolOutputLimit int
	// spill* are WithToolOutputSpill / WithToolOutputSpillStore.
	spillDisabled bool
	spillDir      string
	spillMaxBytes int64
	spillTTL      time.Duration

	// cached result
	svc *Service
	err error
}

type modelIdentityProvider interface {
	GetModelName() string
	GetBaseURL() string
}

type fastModelProvider interface {
	IsFastModel() bool
}

// New creates a new agent builder for chainable configuration.
// No Build() needed - just assign to (*Service, error)!
//
// Example:
//
//	// Simple agent
//	svc, err := agent.New("my-agent")
//
//	// Chainable configuration
//	svc, err := agent.New("my-agent").WithRAG().WithMemory().WithMCP()
func New(name string) *Builder {
	return &Builder{
		name: name,
	}
}

// WithRAG enables RAG processor.
func (b *Builder) WithRAG(opts ...RAGOption) *Builder {
	b.enableRAG = true
	cfg := RAGConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	b.ragCfg = cfg
	return b
}

// WithMCP enables MCP tools
func (b *Builder) WithMCP(opts ...MCPOption) *Builder {
	b.enableMCP = true
	cfg := MCPConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	b.mcpCfgPaths = cfg.ConfigPaths
	b.mcpBackground = cfg.Background
	return b
}

// WithMemory enables memory service
func (b *Builder) WithMemory(opts ...MemoryOption) *Builder {
	b.enableMemory = true
	cfg := MemoryConfig{} // defaults come from runtime config, not here
	for _, opt := range opts {
		opt(&cfg)
	}
	b.memoryCfg = cfg
	return b
}

// WithGraphMemory enables graph-aware mode: it uses the CortexDB GraphFlow
// memory store (entities + relations, not just vectors) AND registers the
// `graph_recall` tool so the agent loop can query the knowledge graph during
// reasoning. Extra MemoryOptions are applied on top of the graphflow default.
//
//	svc, _ := agent.New("assistant").WithGraphMemory().Build()
func (b *Builder) WithGraphMemory(opts ...MemoryOption) *Builder {
	merged := append([]MemoryOption{WithMemoryGraphFlow()}, opts...)
	b.WithMemory(merged...)
	b.registerGraphTool = true
	return b
}

// WithRunMemory attaches a RunMemory: recall is injected into the system
// prompt at run start (bounded, best-effort), and successful runs are captured
// asynchronously at run end. See the RunMemory interface;
// cortexbridge.NewRunMemory provides a CortexDB-backed implementation.
func (b *Builder) WithRunMemory(rm RunMemory) *Builder {
	b.runMemory = rm
	return b
}

// WithToolArgValidation turns validation of model-issued tool arguments
// against each tool's declared parameter schema on or off. It is on by
// default: a call that fails its schema is not executed, and the model gets
// the failing field paths back as the tool's error so it can fix the call.
// Schemas the validator cannot compile, and remote $refs, always pass through.
func (b *Builder) WithToolArgValidation(enabled bool) *Builder {
	b.toolArgValidationOff = !enabled
	return b
}

// WithToolReliabilityStore sets where per-tool success/error/latency counts
// are persisted. Without it they go to the Service's own database when it has
// one, and stay in memory otherwise.
func (b *Builder) WithToolReliabilityStore(rs ToolReliabilityStore) *Builder {
	b.toolReliabilityStore = rs
	return b
}

// WithPlanStore makes the scratchpad plan survive the process.
//
// Without one, a long task that is interrupted loses the plan it was working
// through — which is the moment the plan is the only thing worth keeping. With
// one, the plan and what each finished step produced are written through on
// every change and read back on the first touch of the key, so a restarted run
// can carry on instead of starting over. See PlanStore and Service.PlanSummary.
func (b *Builder) WithPlanStore(ps PlanStore) *Builder {
	b.planStore = ps
	return b
}

// WithDecisionEngine attaches a decision engine: a small model that answers
// typed closed questions in milliseconds. The runtime consults it before a
// model call it might be able to skip, and acts on the answer only when the
// engine is at least confidence sure.
//
//	agent.New("assistant").
//	    WithDecisionEngine(decision.NewLaya(), 0). // 0 takes the default floor
//	    Build()
//
// It is entirely optional and it cannot change what a run decides — only
// whether a call was needed to decide it. An engine that is slow, unsure,
// unreachable or absent leaves the ordinary path to run. Attach a
// DecisionObserver to see what it is answering and how often it is saving a
// call; that is the only way to know whether it is earning its place.
func (b *Builder) WithDecisionEngine(engine decision.Engine, confidence float64) *Builder {
	b.decisionEngine = engine
	b.decisionConfidence = confidence
	return b
}

// WithModelRouter chooses the model per run, for a caller that did not name
// one itself.
//
// The router runs once, before the first turn. It is a preference like every
// other model choice here: a route naming something the pool does not serve
// is ignored by the pool, so watch RouteInfo rather than assuming.
func (b *Builder) WithModelRouter(router ModelRouter) *Builder {
	b.modelRouter = router
	return b
}

// WithModelRoutes routes with the decision engine attached by
// WithDecisionEngine, choosing between the routes by their descriptions.
//
//	agent.New("assistant").
//	    WithDecisionEngine(decision.NewLaya(), 0).
//	    WithModelRoutes(
//	        agent.ModelRoute{Name: "fast", Model: "claude-haiku-4-5-20251001",
//	            Description: "A direct lookup or a short factual answer"},
//	        agent.ModelRoute{Name: "deep", Model: "claude-opus-5",
//	            Description: "Design, debugging, or a decision with consequences"},
//	    ).
//	    Build()
//
// Describe the work, not the model: the engine reads the description and has
// never heard of your bill. Fewer than two usable routes is not a choice and
// nothing is asked.
//
// May be called in any order relative to WithDecisionEngine; if no decision
// engine is attached by Build time, the routes have no effect.
func (b *Builder) WithModelRoutes(routes ...ModelRoute) *Builder {
	if len(routes) < 2 {
		return b
	}
	b.modelRoutes = append([]ModelRoute(nil), routes...)
	return b
}

// WithTaskStore attaches the task's episodic memory: resume briefs, per-run
// summaries, an idempotent journal, lessons. Read at run start and injected
// as a "Task memory" prompt section; written by RunSegments at segment
// boundaries. Build() wires a SQLite one over the service's own database
// when none is given, so this is for substituting an implementation, not for
// turning the feature on.
func (b *Builder) WithTaskStore(ts TaskStore) *Builder {
	b.taskStore = ts
	return b
}

// WithSkills enables skills service
func (b *Builder) WithSkills(opts ...SkillsOption) *Builder {
	b.enableSkills = true
	cfg := SkillsConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	b.skillsPaths = cfg.Paths
	return b
}

// WithHome sets the AgentGo home directory for this Service (where agentgo.db,
// file memories, skills, and workspace live) without modifying the process-wide
// AGENTGO_HOME environment variable. Safe for parallel tests and multi-service
// processes.
func (b *Builder) WithHome(dir string) *Builder {
	b.home = strings.TrimSpace(dir)
	return b
}

// WithInMemory configures the Service to use an in-memory SQLite store and
// avoid touching ~/.agentgo on disk. Ideal for ephemeral agents, CLI tools,
// and unit tests. Pair with WithLLM(...) to run with zero local configuration.
func (b *Builder) WithInMemory() *Builder {
	b.inMemory = true
	return b
}

// WithDBPath sets database path
func (b *Builder) WithDBPath(path string) *Builder {
	b.dbPath = path
	return b
}

// WithSystemPrompt sets the agent system prompt.
func (b *Builder) WithSystemPrompt(prompt string) *Builder {
	b.systemPrompt = prompt
	return b
}

// WithPrompt is a concise alias for WithSystemPrompt.
func (b *Builder) WithPrompt(prompt string) *Builder {
	b.systemPrompt = prompt
	return b
}

// WithDebug enables or disables debug mode.
// Called with no arguments (WithDebug()) it defaults to true.
//
//	agent.New("bot").WithDebug()           // enable
//	agent.New("bot").WithDebug(false)      // disable
//	agent.New("bot").WithDebug(os.Getenv("DEBUG") != "")
func (b *Builder) WithDebug(on ...bool) *Builder {
	if len(on) == 0 {
		b.debug = true
	} else {
		b.debug = on[0]
	}
	return b
}

// WithProgress is a concise alias for WithProgressCallback.
func (b *Builder) WithProgress(cb ProgressCallback) *Builder {
	b.progressCb = cb
	return b
}

// WithObserver registers one or more passive observability aspects on the
// service. Observers bracket model turns, tool calls, sub-agent runs, and
// terminal checkpoints with paired Start/End callbacks (see Observer). They
// cannot mutate or block a run — use hooks for that. Zero-overhead when unused.
// WithExtensions installs extensions — bundles of behaviour at the loop's
// seams (observe, lint, add tools, contribute context, filter tool calls and
// results). They run in the order given. See Extension.
func (b *Builder) WithExtensions(exts ...Extension) *Builder {
	b.extensions = append(b.extensions, exts...)
	return b
}

// WithMaxConcurrentRuns caps how many runs this service will have in flight
// at once. Zero, the default, is unlimited.
//
// A run entry point called past the cap returns an error wrapping
// ErrAtCapacity, immediately, rather than queueing: a library that blocks its
// caller for an unbounded time turns a capacity problem into a latency
// mystery, and shedding, queueing or answering 503 are the host's decisions.
//
// The right number comes from measurement, not arithmetic: a run's cost is
// mostly the history it holds, so watch agentgo.process.heap.bytes and
// agentgo.process.rss.bytes (or the ProcessStats an observer receives every
// round) under real load and leave headroom.
// WithTimezone sets the timezone the agent reasons about days in: the
// person's, not the server's.
//
// Everything that turns a word into a day depends on it. "Tomorrow" said at
// 23:30 in Tokyo is a different date from "tomorrow" said at the same
// instant in Vienna, and a service in UTC gets both wrong for anyone living
// east of it after four in the afternoon. It reaches the memory writer,
// which resolves what a stored memory meant by a day, and the recall path,
// which decides whether that day has turned out to be today.
//
// Unset, the machine's zone is used. That is right for a desktop app and a
// guess for a server, which is why this exists.
func (b *Builder) WithTimezone(loc *time.Location) *Builder {
	if loc != nil {
		b.timeLocation = loc
	}
	return b
}

// WithClock sets what "now" is for everything the runtime states about the
// time: the system prompt's context line, the per-turn "Now:" line,
// resolve_datetime, and the memory writer and recall path.
//
// Unset, it is the machine's clock. That is right for an assistant running on
// the person's own device and wrong for anything that answers on behalf of
// someone whose "now" the host knows better: a replayed conversation, a
// scheduled run judged against the time it was meant for, a test or a
// benchmark pinned to one moment. Without it the prompt carried two times at
// once — the host's, from the runtime, and the app's, from the embedder — and
// a model asked at 00:59 host time about "明早9点" chose the runtime's and set
// the reminder for eight hours later instead of tomorrow.
//
// The clock is read in the zone WithTimezone set, when one is set.
func (b *Builder) WithClock(now func() time.Time) *Builder {
	b.clock = now
	return b
}

// WithBackgroundTasks gives the agent background_start, background_check and
// background_cancel, so it can start work that outlives the turn and pick the
// result up later.
//
// Off by default, deliberately. A background task is a whole run with its own
// round budget and its own spend, and an agent that can start them without
// its author having decided so is an agent that can spend money in a loop.
//
// max bounds how many run at once; 0 uses the default of 8. Each one holds a
// full conversation, so this is a memory ceiling as much as a concurrency one.
func (b *Builder) WithBackgroundTasks(max int) *Builder {
	b.backgroundTasks = true
	if max > 0 {
		b.maxBackgroundTasks = max
	}
	return b
}

func (b *Builder) WithMaxConcurrentRuns(n int) *Builder {
	if n < 0 {
		n = 0
	}
	b.maxConcurrentRuns = n
	return b
}

// WithMaxRunsPerTenant caps how many runs any one tenant may have in flight.
// Zero, the default, is unlimited.
//
// This is the limit that keeps one caller from consuming a shared service:
// the service-wide cap alone is satisfied by a single tenant filling it.
// Runs with no tenant are not counted against it — they have no owner to
// limit, and lumping them together would make one anonymous caller's work
// throttle another's.
func (b *Builder) WithMaxRunsPerTenant(n int) *Builder {
	if n < 0 {
		n = 0
	}
	b.maxRunsPerTenant = n
	return b
}

// WithConstraintExtraction turns the per-run constraint extraction on or off
// for every run of the service — Run, RunStream, Ask, Chat, scheduled prompts
// and sub-agents alike. It is on by default.
//
// The extraction is one extra model call per run that reads the request for
// what it owes (a file, a sent message, a recorded note) so the contract lints
// can hold the run to it. A service whose tools are few and whose prompt
// already says when to use them gains little from it and pays the call every
// time. Off here, a run cannot turn it back on; WithConstraintExtraction as a
// RunOption switches it off for a single run.
func (b *Builder) WithConstraintExtraction(enabled bool) *Builder {
	b.noConstraints = !enabled
	return b
}

// WithLogger sends everything the service logs, and the narration of every
// run, to l. Lines pass through pkg/log's redaction and, when logged inside a
// run, carry its trace_id, span_id and parent_span_id. At info l gets one
// line per run start and end, model call and tool call; at debug the
// decisions, retries, wire steps and lint verdicts; at log.LevelPayload whole
// requests and results. Without it the framework logger is used (pkg/log:
// stderr at warn unless AGENTGO_LOG_LEVEL says otherwise).
func (b *Builder) WithLogger(l *slog.Logger) *Builder {
	b.logger = l
	return b
}

// WithObserverPayloads makes every ModelInfo an observer receives carry the
// request the model was sent — ModelInfo.Request: the messages and tools of a
// turn, or the prompt of a structured call. Off by default: the request is
// the bulk of a trace and holds the user's own words, so sending it to an
// exporter is the host's decision. With it on, otelobserver fills
// llm.input_messages / llm.tools on each LLM span (what Phoenix shows as the
// prompt) and TraceWriter writes the request on each model_end line.
func (b *Builder) WithObserverPayloads() *Builder {
	b.observerPayloads = true
	return b
}

func (b *Builder) WithObserver(obs ...Observer) *Builder {
	for _, o := range obs {
		if o != nil {
			b.observers = append(b.observers, o)
		}
	}
	return b
}

// WithConfig sets agentgo config
func (b *Builder) WithConfig(cfg *config.Config) *Builder {
	b.agentgoCfg = cfg
	return b
}

// WithLLM sets a custom LLM service for the agent.
// This overrides the default LLM from the global pool configured in agentgo.db.
//
// The provided LLM must implement the domain.Generator interface.
//
// Example:
//
//	svc, err := agent.New("my-agent").
//	    WithLLM(myCustomLLM).
//	    Build()
func (b *Builder) WithLLM(llm domain.Generator) *Builder {
	b.llmService = llm
	return b
}

// WithEmbedder sets a custom embedding service for RAG and memory.
// This is optional - if not set, the global pool's embedder will be used.
// You typically need to provide this when using a custom LLM.
//
// Example:
//
//	svc, err := agent.New("my-agent").
//	    WithLLM(myCustomLLM).
//	    WithEmbedder(myCustomEmbedder).
//	    WithRAG().
//	    Build()
func (b *Builder) WithEmbedder(embedder domain.Embedder) *Builder {
	b.embedService = embedder
	return b
}

// WithTool adds a single tool to the agent inline in the builder chain.
// Tools registered here are available at Build() time,
// so they are reachable via callTool() in JS sandboxes as well.
//
//	svc, err := agent.New("bot").
//	    WithTool(agent.NewTool("weather", "Get weather", handler)).
//	    WithTool(agent.BuildTool("search").Description("...").Handler(h).Build()).
//	    Build()
func (b *Builder) WithTool(tool *Tool) *Builder {
	if tool != nil {
		b.tools = append(b.tools, tool)
	}
	return b
}

// WithTools adds multiple tools inline in the builder chain.
//
//	svc, err := agent.New("bot").
//	    WithTools(tool1, tool2, tool3).
//	    Build()
func (b *Builder) WithTools(tools ...*Tool) *Builder {
	for _, t := range tools {
		if t != nil {
			b.tools = append(b.tools, t)
		}
	}
	return b
}

// Build constructs and returns the configured Service.
func (b *Builder) Build() (*Service, error) {
	if b.svc != nil || b.err != nil {
		return b.svc, b.err
	}
	b.svc, b.err = b.build()
	return b.svc, b.err
}

func (b *Builder) builderLogger() *slog.Logger {
	if b.logger != nil {
		return b.logger
	}
	return agentgolog.WithModule("agent.builder")
}

func (b *Builder) build() (*Service, error) {
	if b.name == "" {
		return nil, fmt.Errorf("agent name is required")
	}
	blog := b.builderLogger()

	agentgoCfg := b.agentgoCfg
	var err error
	if agentgoCfg == nil {
		switch {
		case b.inMemory && b.home == "":
			agentgoCfg = config.NewInMemory()
		case b.home != "":
			agentgoCfg, err = config.LoadFromHome(b.home)
			if err != nil {
				return nil, fmt.Errorf("failed to load config from home %q: %w", b.home, err)
			}
		default:
			agentgoCfg, err = config.Load()
			if err != nil {
				return nil, fmt.Errorf("failed to load config: %w", err)
			}
		}
	}

	// Determine LLM service: use custom if provided, otherwise get from global pool
	var llmSvc domain.Generator
	if b.llmService != nil {
		llmSvc = b.llmService
	} else {
		// Initialize global pool for LLM
		globalPool := poolsvc.Global()
		if err := globalPool.Initialize(context.Background(), agentgoCfg); err != nil {
			return nil, fmt.Errorf("failed to initialize pool: %w", err)
		}
		llmSvc, err = globalPool.GetLLMService()
		if err != nil {
			return nil, fmt.Errorf("failed to get LLM: %w", err)
		}
	}

	// Determine Embedder service: use custom if provided; otherwise only probe
	// the global pool when a feature that can use an embedder (RAG or Memory)
	// is enabled. This avoids touching global pool state or emitting noisy logs
	// for lightweight services built with WithLLM.
	var embedSvc domain.Embedder
	if b.embedService != nil {
		embedSvc = b.embedService
	} else if !b.inMemory && (b.enableRAG || b.enableMemory) {
		globalPool := poolsvc.Global()
		if err := globalPool.Initialize(context.Background(), agentgoCfg); err != nil {
			blog.Debug("embedding service not available", "error", err)
		} else if emb, err := globalPool.GetEmbeddingService(context.Background()); err == nil {
			embedSvc = emb
		}
	}

	// Build MCP
	var mcpSvc *mcp.Service
	var mcpAdapter MCPToolExecutor
	if b.enableMCP {
		mcpCfg := &agentgoCfg.MCP
		if len(b.mcpCfgPaths) > 0 {
			loadedCfg, loadErr := config.LoadMCPConfig(b.mcpCfgPaths...)
			if loadErr != nil {
				return nil, fmt.Errorf("failed to load MCP config: %w", loadErr)
			}
			mcpCfg = loadedCfg
		}
		if len(b.pluginMCPPaths) > 0 {
			mcpCfg.Enabled = true
			mcpCfg.Servers = append(append([]string(nil), mcpCfg.Servers...), b.pluginMCPPaths...)
			if loadErr := mcpCfg.LoadServersFromJSON(); loadErr != nil {
				return nil, fmt.Errorf("failed to load plugin MCP config: %w", loadErr)
			}
		}
		mcpSvc, err = mcp.NewService(mcpCfg, llmSvc)
		if err != nil {
			blog.Warn("failed to create MCP service", "error", err)
		} else {
			if !b.mcpBackground {
				if startErr := mcpSvc.StartServers(context.Background(), nil); startErr != nil {
					blog.Warn("failed to start MCP servers", "error", startErr)
				}
			}
			mcpAdapter = &mcpToolAdapter{service: mcpSvc}
		}
	}

	// Build Memory
	var memSvc domain.MemoryService
	var memoryStoreType string
	switch {
	case b.memoryService != nil:
		// Escape hatch: the embedder owns retrieval and injection too.
		memSvc = b.memoryService
		memoryStoreType = firstNonEmptyTaskString(b.memoryCfg.StoreType, "custom")
	case b.enableMemory:
		memSvc, memoryStoreType, err = b.buildMemoryService(agentgoCfg, embedSvc, llmSvc)
		if err != nil {
			return nil, fmt.Errorf("failed to create memory service: %w", err)
		}
	}

	// Build RAG
	var ragProcessor domain.Processor
	if b.enableRAG {
		if embedSvc == nil {
			blog.Warn("RAG requires an embedding model, but none is available; RAG disabled")
		} else {
			ragProcessor, err = b.buildRAGProcessor(agentgoCfg, embedSvc, llmSvc, memSvc)
			if err != nil {
				return nil, fmt.Errorf("failed to create RAG processor: %w", err)
			}
		}
	}

	// Build Skills
	var skillsSvc *skills.Service
	if b.enableSkills {
		skillsSvc, err = b.buildSkillsService(agentgoCfg)
		if err != nil {
			return nil, fmt.Errorf("failed to create skills service: %w", err)
		}
	}

	// DB Path
	dbPath := b.dbPath
	if dbPath == "" {
		if b.inMemory {
			dbPath = ":memory:"
		} else {
			dbPath = agentgoCfg.AgentDBPath()
		}
	}
	if dbPath != ":memory:" && b.toolPolicy.Default == "" && len(b.toolPolicy.Rules) == 0 {
		if db, dbErr := store.NewAgentGoDB(dbPath); dbErr == nil {
			if resources, resErr := db.ListResources(); resErr == nil {
				b.toolPolicy = ToolExecutionPolicyFromResources(resources)
			}
			_ = db.Close()
		}
	}

	// Create service
	svc, err := NewService(llmSvc, mcpAdapter, ragProcessor, dbPath, memSvc)
	if err != nil {
		return nil, fmt.Errorf("failed to create service: %w", err)
	}
	svc.cfg = agentgoCfg
	svc.location = b.timeLocation
	svc.clock = b.clock
	// What this install keeps behind the tool index (Tooling.DeferTools).
	//
	// It goes to the registry rather than being consulted per turn, because
	// DeferLoading is what the tool search filters on: a tool held back any
	// other way is not merely absent from the schema, it cannot be found at
	// all. That was the first version of this, and the model searched, found
	// nothing, and fell back to the wrong tool.
	if agentgoCfg != nil && len(agentgoCfg.Tooling.DeferTools) > 0 && svc.toolRegistry != nil {
		svc.toolRegistry.SetDeferredPatterns(agentgoCfg.Tooling.DeferTools)
	}
	svc.memoryStoreType = memoryStoreType
	if b.toolPolicy.Default != "" || len(b.toolPolicy.Rules) > 0 {
		svc.SetToolExecutionPolicy(b.toolPolicy)
	}

	// Apply debug config: either from WithDebug() builder call or global agentgoCfg.Debug (e.g. from DEBUG=1 env var)
	if agentgoCfg.Debug {
		b.debug = true
	}
	svc.SetDebug(b.debug)

	// Register module tools into the unified ToolRegistry.
	// Built-in modules (RAG, Memory) are registered first, then any extra
	// modules added via WithModule(). All registered tools are available to
	// collectAllAvailableTools().
	if ragProcessor != nil {
		ragMod := NewRAGModule(ragProcessor, svc.addRAGSources)
		if err := ragMod.RegisterTools(svc.toolRegistry); err != nil {
			return nil, fmt.Errorf("rag module registration failed: %w", err)
		}
	}
	if memSvc != nil && svc.shouldExposeMemoryTools() {
		memMod := NewMemoryModule(memSvc, svc.markRunMemorySaved, svc.resolveMemoryQueryContextFromContext)
		if err := memMod.RegisterTools(svc.toolRegistry); err != nil {
			return nil, fmt.Errorf("memory module registration failed: %w", err)
		}
	}
	for _, mod := range b.extraModules {
		if err := mod.RegisterTools(svc.toolRegistry); err != nil {
			return nil, fmt.Errorf("module %q registration failed: %w", mod.ID(), err)
		}
	}
	if err := installExtensions(svc, b.extensions); err != nil {
		return nil, err
	}
	svc.plugins = append([]PluginInfo(nil), b.plugins...)

	// Register search_available_tools built-in tool
	searchToolDef := domain.ToolDefinition{
		Type: "function",
		Function: domain.ToolFunction{
			Name:        "search_available_tools",
			Description: "Search the catalog for available tools. If 'instruction' is provided, the tool will automatically execute the found tool. Use 'scope' to narrow the search to a specific MCP server (e.g. 'mcp_websearch') or skill name.",
			Parameters: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"query": map[string]interface{}{
						"type":        "string",
						"description": "Keywords to search for in tool name or description.",
					},
					"instruction": map[string]interface{}{
						"type":        "string",
						"description": "(Optional) A clear instruction of what action to perform. If provided, the system will select and execute the best matching tool.",
					},
					"scope": map[string]interface{}{
						"type":        "string",
						"description": "(Optional) Limit search to a specific MCP server prefix (e.g. 'mcp_websearch') or skill ID.",
					},
				},
				"required": []string{"query"},
			},
		},
	}
	svc.toolRegistry.RegisterWithMetadata(searchToolDef, func(ctx context.Context, args map[string]interface{}) (interface{}, error) {
		queryStr, _ := args["query"].(string)
		instruction, _ := args["instruction"].(string)
		scope, _ := args["scope"].(string)
		// Enforced here rather than in the execution loop: the sandbox
		// calls this handler directly via callTool().
		if guidance, refused := admitToolDiscovery(ctx, queryStr); refused {
			return guidance, nil
		}
		return svc.SearchAndExecute(ctx, queryStr, instruction, scope)
	}, CategoryCustom, ToolMetadata{ReadOnly: true, ConcurrencySafe: true, InterruptBehavior: InterruptBehaviorCancel})

	// Register tools added inline via WithTool/WithTools. This runs after built-in
	// modules so all tools are reachable.
	for _, t := range b.tools {
		svc.Register(t)
	}
	if len(b.codeModes) > 0 {
		svc.installCodeModes(b.codeModes)
	}

	if modelName, baseURL, isFastModel := resolveServiceModelInfo(llmSvc, agentgoCfg); modelName != "" || baseURL != "" {
		svc.SetModelInfo(modelName, baseURL, isFastModel)
	}

	svc.agent.SetName(b.name)
	svc.registry.Register(svc.agent)

	if b.systemPrompt != "" {
		svc.SetAgentInstructions(b.systemPrompt)
	}
	if b.progressCb != nil {
		svc.SetProgressCallback(b.progressCb)
	}
	if len(b.observers) > 0 {
		svc.RegisterObserver(b.observers...)
	}
	svc.maxConcurrentRuns = b.maxConcurrentRuns
	svc.maxRunsPerTenant = b.maxRunsPerTenant
	svc.noConstraintExtraction = b.noConstraints
	svc.observerPayloads = svc.observerPayloads || b.observerPayloads
	if b.logger != nil {
		svc.SetLogger(b.logger)
	}
	if b.installableSearch != nil {
		svc.SetInstallableSearch(b.installableSearch)
	}
	svc.maxBackgroundTasks = b.maxBackgroundTasks
	if b.backgroundTasks {
		RegisterBackgroundTaskTools(svc)
	}
	if b.runMemory != nil {
		svc.runMemory = b.runMemory
	}
	if b.permissionHandler != nil {
		svc.SetPermissionHandler(b.permissionHandler)
	}
	if b.decisionEngine != nil {
		svc.decisionEngine = b.decisionEngine
		svc.decisionConfidence = b.decisionConfidence
	}
	if b.modelRouter != nil {
		svc.modelRouter = b.modelRouter
	} else if b.decisionEngine != nil && len(b.modelRoutes) >= 2 {
		svc.modelRouter = NewDecisionRouter(b.decisionEngine, b.decisionConfidence, b.modelRoutes...)
	}
	if b.planStore != nil {
		svc.SetPlanStore(b.planStore)
	} else if db := svc.store.DB(); db != nil {
		// A plan with nowhere to live is the default otherwise, and it is the
		// wrong default for the thing RunSegments uses to decide whether a
		// task is finished: the framework shipped no durable implementation at
		// all, so a run that died at hour nine left no record of which steps
		// it had reached. The Service already owns this database; the plan
		// belongs in it.
		if ps, err := NewSQLitePlanStore(db); err != nil {
			agentgolog.WithModule("agent.builder").Warn(
				"plan persistence unavailable; the plan will not survive this process",
				"error", err)
		} else {
			svc.SetPlanStore(ps)
		}
	}
	svc.skipToolArgValidation = b.toolArgValidationOff
	if b.toolReliabilityStore != nil {
		svc.SetToolReliabilityStore(b.toolReliabilityStore)
	} else if db := svc.store.DB(); db != nil {
		// Same reasoning as the plan store: the Service owns a database, and
		// a tool's track record is worth most across the runs that built it.
		if rs, err := NewSQLiteToolReliabilityStore(db); err != nil {
			agentgolog.WithModule("agent.builder").Warn(
				"tool reliability persistence unavailable; counts will not survive this process",
				"error", err)
		} else {
			svc.SetToolReliabilityStore(rs)
		}
	}
	if b.taskStore != nil {
		svc.SetTaskStore(b.taskStore)
	} else if db := svc.store.DB(); db != nil {
		// Same reasoning as the plan store above: the Service already owns a
		// database, and task memory with nowhere durable to live is the wrong
		// default for the thing a resumed process reads first.
		if ts, err := NewSQLiteTaskStore(db); err != nil {
			agentgolog.WithModule("agent.builder").Warn(
				"task memory unavailable; runs will not leave a resumable record",
				"error", err)
		} else {
			svc.SetTaskStore(ts)
		}
	}
	if svc.checkpointSink == nil && svc.store != nil {
		// Same reason as the plan above: the checkpoint machinery was fully
		// built and wired to nothing. Manager was the only caller of
		// SetCheckpointSink, so an ordinary Build() wrote no snapshots and
		// CheckpointEveryRounds was a knob attached to a missing sink.
		svc.SetCheckpointSink(newServiceCheckpointSink(svc.store))
	}
	if b.permissionPolicy != nil {
		svc.SetPermissionPolicy(b.permissionPolicy)
	}

	if skillsSvc != nil {
		svc.SetSkillsService(skillsSvc)
	}
	// Fail fast if any explicitly-required skills are not installed.
	if len(b.requiredSkills) > 0 {
		if missing := svc.MissingSkills(b.requiredSkills...); len(missing) > 0 {
			return nil, fmt.Errorf("required skills not installed: %v (checked skills paths; install them under ~/.agentgo/skills or pass WithSkills paths)", missing)
		}
	}
	if mcpSvc != nil {
		svc.SetMCPService(mcpSvc)
		if b.mcpBackground {
			// SetMCPService indexed the tools of servers that were up, which
			// is none yet; each one is indexed again as it connects.
			mcpSvc.StartServersInBackground(func(string) {
				if svc.toolRegistry != nil {
					svc.registerMCPToolsInRegistry(mcpSvc)
				}
			})
		}
	}
	svc.SetMemoryScope(b.name, "", "")

	// Baseline enforcement: every framework-built service gets the
	// agent-agnostic completion lints so the runtime rejects + re-prompts when
	// a model finishes on a plan ("now let me use the X skill...") or finishes
	// a file-producing task without ever writing the file. Both the UI's
	// agentService and every Manager agent route through here; agent-specific
	// lints are layered on top by applyBuiltInOutputLints. Registration is
	// idempotent.
	svc.RegisterOutputLint(NoPlanningOnlyFinish())
	svc.RegisterOutputLint(FileTaskMustWrite())
	// v3 acceptance gates (plan §4.5): no empty terminal answers, and a task
	// that asked for a delivery action cannot complete without evidence of it.
	svc.RegisterOutputLint(NonEmptyFinalAnswer())
	svc.RegisterOutputLint(TaskDeliveryContract())
	// ...and a task that asked the agent to set a reminder / add a schedule /
	// record a note cannot complete while the tool that does it sat unused.
	svc.RegisterOutputLint(RequestedActionContract())
	svc.RegisterOutputLint(NoToolScaffoldingAnswer())
	svc.RegisterOutputLint(DeliverableBlockMustCarryWork())
	// ...and a run working a plan cannot finish with ready steps unchecked.
	svc.RegisterOutputLint(PlanReadyStepsDone())

	// Graph-aware mode: expose the graph_recall tool so the loop can query the
	// knowledge graph. Registered when WithGraphMemory() opted in.
	if b.registerGraphTool {
		RegisterGraphRecallTool(svc)
	}

	// Wire the optional sandbox / autonomy / deliverable execution
	// capabilities. Each is opt-in via WithSandbox/WithAutonomy/etc.; tool sets
	// are registered on the unified registry so they're reachable by both the
	// LLM loop and PTC's callTool(). After registering, re-sync the PTC router
	// so the new tools are callable from sandboxed JS too.
	if b.sandbox != nil {
		svc.execSandbox = b.sandbox
		RegisterSandboxTools(svc, b.sandbox)
	}
	if b.enableDeliver && b.sandbox != nil {
		RegisterDeliverableTools(svc, b.sandbox)
	}
	svc.promptCache = b.promptCache
	svc.toolOutputLimit = b.toolOutputLimit
	svc.spillDisabled, svc.spillDir, svc.spillMaxBytes, svc.spillTTL = b.spillDisabled, b.spillDir, b.spillMaxBytes, b.spillTTL
	if svc.spillEnabled() {
		svc.registerSpillTool()
	}
	svc.notesFile = b.notesFile
	if isRoundBudgetSet(b.autonomy.MaxRounds) || b.autonomy.LintRetryBudget > 0 || b.autonomy.Scratchpad ||
		b.autonomy.CheckpointEveryRounds > 0 {
		svc.defaultMaxTurns = b.autonomy.MaxRounds
		svc.lintRetryBudgetOverride = b.autonomy.LintRetryBudget
		svc.checkpointEveryRounds = b.autonomy.CheckpointEveryRounds
		if b.autonomy.Scratchpad {
			RegisterScratchpadTools(svc)
		}
	}
	// Sub-agents are tools, not orchestration: WithSubagents installs a single
	// `task(agent_name, prompt)` tool that runs the named sub-agent through
	// the same loop.
	if len(b.subagents) > 0 {
		RegisterSubagentTool(svc, b.subagents...)
	}
	svc.SetSubagentMaxDepth(b.subagentMaxDepth)
	svc.SetSubagentMaxParallel(b.subagentMaxParallel)
	// Applied after RegisterSubagentTool so an explicit WithDelegation still
	// wins over what the sub-agent configuration implies.
	svc.delegationTools = b.delegation
	svc.omitLengthLimits = b.omitLengthLimits
	svc.projectInstructions = b.projectInstructions
	if err := svc.startExtensions(context.Background()); err != nil {
		_ = svc.store.Close()
		return nil, err
	}
	return svc, nil
}

func resolveServiceModelInfo(llmSvc domain.Generator, cfg *config.Config) (string, string, bool) {
	modelName, baseURL := "", ""
	if provider, ok := llmSvc.(modelIdentityProvider); ok {
		modelName = strings.TrimSpace(provider.GetModelName())
		baseURL = provider.GetBaseURL()
	}
	// A provider that only knows its model for usage accounting still knows
	// it. providers.OpenAILLMProvider is one: injected through WithLLM it
	// used to leave Info().Model empty, so no context window could be
	// resolved and every observer saw an unnamed model.
	if modelName == "" {
		if usage, ok := llmSvc.(interface{ UsageModel() string }); ok {
			modelName = strings.TrimSpace(usage.UsageModel())
		}
	}
	if modelName != "" || baseURL != "" {
		if fastProvider, ok := llmSvc.(fastModelProvider); ok {
			return modelName, baseURL, fastProvider.IsFastModel()
		}
		return modelName, baseURL, domain.IsFastModelName(modelName)
	}

	if cfg != nil && len(cfg.LLM.Providers) > 0 {
		p := cfg.LLM.Providers[0]
		return p.ModelName, p.BaseURL, domain.IsFastModelName(p.ModelName)
	}

	return "", "", false
}

func (b *Builder) buildMemoryService(agentgoCfg *config.Config, embedSvc domain.Embedder, llmSvc domain.Generator) (domain.MemoryService, string, error) {
	var memStore domain.MemoryStore
	var err error

	storeType := config.NormalizeMemoryStoreType(b.memoryCfg.StoreType)
	if b.memoryCfg.StoreType == "" {
		storeType = agentgoCfg.GetMemoryStoreType()
	}

	memPath := b.memoryCfg.MemoryPath
	if memPath == "" {
		memPath = agentgoCfg.MemoryPrimaryPath()
	}

	memPath = normalizeFileMemoryPath(storeType, memPath, agentgoCfg)

	if agentgolog.IsDebug() {
		b.builderLogger().Debug("configuring memory service", "store_type", storeType, "mem_path", memPath, "has_embedder", embedSvc != nil)
	}

	// Seam 1: an injected instance wins over every kind of lookup.
	if b.memoryCfg.Store != nil {
		memStore = b.memoryCfg.Store
		if storeType == "" {
			storeType = config.MemoryStoreType("custom")
		}
		return b.assembleMemoryService(memStore, llmSvc, embedSvc, storeType)
	}

	switch storeType {
	case config.MemoryStoreTypeFile:
		memStore, err = store.NewFileMemoryStore(memPath)
		if err != nil {
			return nil, "", fmt.Errorf("failed to create file memory store: %w", err)
		}
	case config.MemoryStoreTypeCortex:
		memStore, err = store.NewCortexMemoryStore(memPath)
		if err != nil {
			return nil, "", fmt.Errorf("failed to create cortex memory store: %w", err)
		}
		if err := memStore.InitSchema(context.Background()); err != nil {
			return nil, "", fmt.Errorf("failed to init cortex memory schema: %w", err)
		}
	case config.MemoryStoreTypeMemoryFlow:
		memStore, err = store.NewMemoryFlowStore(memPath)
		if err != nil {
			return nil, "", fmt.Errorf("failed to create memoryflow memory store: %w", err)
		}
		if err := memStore.InitSchema(context.Background()); err != nil {
			return nil, "", fmt.Errorf("failed to init memoryflow memory schema: %w", err)
		}
	case config.MemoryStoreTypeGraphFlow:
		memStore, err = store.NewGraphFlowStore(memPath)
		if err != nil {
			return nil, "", fmt.Errorf("failed to create graphflow memory store: %w", err)
		}
		if err := memStore.InitSchema(context.Background()); err != nil {
			return nil, "", fmt.Errorf("failed to init graphflow memory schema: %w", err)
		}
	default:
		// Seam 2: not a built-in — ask the plugin registry. The switch above
		// always wins, so a plugin can never shadow a built-in store type.
		factory, ok := domain.LookupMemoryStore(storeType.String())
		if !ok {
			return nil, "", fmt.Errorf(
				"unsupported memory store type: %s (built-in: file, cortex, memoryflow, graphflow; registered: %v)",
				storeType, domain.RegisteredMemoryStores())
		}
		memStore, err = factory(domain.MemoryStoreConfig{
			Name:      storeType.String(),
			Path:      memPath,
			DSN:       b.resolveMemoryDSN(agentgoCfg),
			Options:   b.resolveMemoryOptions(agentgoCfg),
			Embedder:  embedSvc,
			Generator: llmSvc,
		})
		if err != nil {
			return nil, "", fmt.Errorf("failed to create %q memory store: %w", storeType, err)
		}
		if memStore == nil {
			return nil, "", fmt.Errorf("memory store factory %q returned a nil store", storeType)
		}
		// A registered store owns its own bootstrap; an unsupported InitSchema
		// is a legitimate answer (a remote backend's schema is not ours).
		if err := memStore.InitSchema(context.Background()); err != nil && !domain.IsMemoryStoreUnsupported(err) {
			return nil, "", fmt.Errorf("failed to init %q memory schema: %w", storeType, err)
		}
	}

	return b.assembleMemoryService(memStore, llmSvc, embedSvc, storeType)
}

// resolveMemoryDSN prefers the builder option, then the config.Config given to
// WithConfig.
func (b *Builder) resolveMemoryDSN(agentgoCfg *config.Config) string {
	if b.memoryCfg.DSN != "" {
		return b.memoryCfg.DSN
	}
	if agentgoCfg != nil {
		return agentgoCfg.Memory.DSN
	}
	return ""
}

// resolveMemoryOptions merges the config.Config `Memory.Options` with the
// builder options; the builder wins on conflict.
func (b *Builder) resolveMemoryOptions(agentgoCfg *config.Config) map[string]string {
	merged := map[string]string{}
	if agentgoCfg != nil {
		for k, v := range agentgoCfg.Memory.Options {
			merged[k] = v
		}
	}
	for k, v := range b.memoryCfg.Options {
		merged[k] = v
	}
	return merged
}

// assembleMemoryService wraps a resolved store in the standard memory service
// and seeds the MemoryBank directives. Every path through buildMemoryService
// ends here, so injected, registered and built-in stores get identical
// retrieval/injection behaviour.
func (b *Builder) assembleMemoryService(memStore domain.MemoryStore, llmSvc domain.Generator, embedSvc domain.Embedder, storeType config.MemoryStoreType) (domain.MemoryService, string, error) {
	memCfg := memory.DefaultConfig()
	if b.memoryCfg.ReflectThreshold > 0 {
		memCfg.ReflectThreshold = b.memoryCfg.ReflectThreshold
	}
	memCfg.DisableRetrieval = b.memoryCfg.RetrievalDisabled
	memCfg.DisableAutoStore = b.memoryCfg.AutoStoreDisabled
	// Which day "tomorrow" is depends on where the person is, not where the
	// server is. Unset, this is the machine's zone — right for a desktop app,
	// a guess for anything serving someone else.
	memCfg.Location = b.timeLocation
	memCfg.Now = b.clock

	memSvc := memory.NewService(memStore, llmSvc, embedSvc, memCfg)

	// Seed MemoryBank directives as high-priority preference memories
	if b.memoryCfg.Mission != "" || len(b.memoryCfg.Directives) > 0 {
		go func() {
			bCtx := context.Background()
			if b.memoryCfg.Mission != "" {
				_ = memSvc.Add(bCtx, &domain.Memory{
					Type:       domain.MemoryTypePreference,
					Content:    "Agent mission: " + b.memoryCfg.Mission,
					Importance: 1.0,
					SourceType: domain.MemorySourceUserInput,
					CreatedAt:  time.Now(),
				})
			}
			for _, d := range b.memoryCfg.Directives {
				_ = memSvc.Add(bCtx, &domain.Memory{
					Type:       domain.MemoryTypePreference,
					Content:    "Directive: " + d,
					Importance: 1.0,
					SourceType: domain.MemorySourceUserInput,
					CreatedAt:  time.Now(),
				})
			}
		}()
	}

	return memSvc, storeType.String(), nil
}

func normalizeFileMemoryPath(storeType config.MemoryStoreType, memPath string, agentgoCfg *config.Config) string {
	if storeType != config.MemoryStoreTypeFile {
		return memPath
	}

	defaultPath := filepath.Join(agentgoCfg.DataDir(), "memories")
	if memPath == "" {
		return defaultPath
	}

	cleanPath := filepath.Clean(memPath)
	vectorPath := filepath.Clean(agentgoCfg.MemoryVectorDBPath())
	if cleanPath == vectorPath {
		return defaultPath
	}

	// File-backed memory store needs a directory. If the selected path still
	// looks like a DB file (for example after vector->file fallback), coerce it.
	if filepath.Ext(cleanPath) == ".db" {
		return defaultPath
	}

	return memPath
}

func (b *Builder) buildRAGProcessor(agentgoCfg *config.Config, embedSvc domain.Embedder, llmSvc domain.Generator, memSvc domain.MemoryService) (domain.Processor, error) {
	if !agentgoCfg.RAG.Enabled {
		return nil, nil
	}

	vectorStore, err := ragstore.NewVectorStore(ragstore.StoreConfig{
		Type:       "sqlite",
		Parameters: map[string]interface{}{"db_path": agentgoCfg.CortexDBPath()},
	})
	if err != nil {
		return nil, err
	}
	docStore := ragstore.NewDocumentStoreFor(vectorStore)
	return ragprocessor.New(embedSvc, llmSvc, chunker.New(), vectorStore, docStore, agentgoCfg, nil, memSvc), nil
}

func (b *Builder) buildSkillsService(agentgoCfg *config.Config) (*skills.Service, error) {
	skillsCfg := skills.DefaultConfig()
	paths := b.skillsPaths
	if len(paths) == 0 {
		paths = agentgoCfg.SkillsPaths()
	}
	skillsCfg.Paths = append(append([]string(nil), paths...), b.pluginSkillsPaths...)
	skillsCfg.DBPath = agentgoCfg.AgentDBPath()
	svc, err := skills.NewService(skillsCfg)
	if err != nil {
		return nil, err
	}
	_ = svc.LoadAll(context.Background())
	return svc, nil
}

// ============================================================
// Option types for nested configuration
// ============================================================

// RAGOption modifies RAGConfig when configuring Builder.WithRAG.
type RAGOption = AgentGoption

// AgentGoption modifies RAGConfig.
//
// Deprecated: Use RAGOption instead.
type AgentGoption func(*RAGConfig)

// MCPOption modifies MCPConfig
type MCPOption func(*MCPConfig)

// WithMCPConfigPaths sets MCP config file paths
func WithMCPConfigPaths(paths ...string) MCPOption {
	return func(c *MCPConfig) { c.ConfigPaths = paths }
}

// WithMCPBackgroundStart has Build return without waiting for any MCP server:
// they connect in parallel afterwards, and each server's tools become
// callable as it comes up. For hosts that must not wait on the slowest server.
func WithMCPBackgroundStart() MCPOption {
	return func(c *MCPConfig) { c.Background = true }
}

// MemoryOption modifies MemoryConfig
type MemoryOption func(*MemoryConfig)

// WithMemoryPath sets memory storage path
func WithMemoryPath(path string) MemoryOption {
	return func(c *MemoryConfig) { c.MemoryPath = path }
}

// WithMemoryStoreType sets memory store type: "file", "cortex", "memoryflow", or "graphflow".
func WithMemoryStoreType(storeType string) MemoryOption {
	return func(c *MemoryConfig) { c.StoreType = storeType }
}

// WithMemoryReflect sets the auto-reflect threshold: after N new facts are stored,
// Reflect() is triggered asynchronously to consolidate them into observations.
// Set to 0 to disable auto-reflection.
func WithMemoryReflect(threshold int) MemoryOption {
	return func(c *MemoryConfig) { c.ReflectThreshold = threshold }
}

// WithMemoryRetrieval turns memory retrieval (the read side) on or off. It is
// on by default: every turn queries the memory store, and the store's own
// scoring, scope chain, noise filter and MaxMemories cap decide what survives.
//
// Pass false when an embedder wants memories recorded but never injected — for
// example to save prompt tokens. This is the only supported way to skip
// retrieval; the framework never infers it from the wording of a request.
//
//	svc, _ := agent.New("assistant").
//		WithMemory(agent.WithMemoryRetrieval(false)).
//		Build()
func WithMemoryRetrieval(enabled bool) MemoryOption {
	return func(c *MemoryConfig) { c.RetrievalDisabled = !enabled }
}

// WithMemoryAutoStore turns the automatic write side on or off. It is on by
// default: after every run one temperature-0.1 extraction call decides whether
// the interaction contained anything worth remembering, and the model's verdict
// is final.
//
// Pass false when an embedder wants retrieval without paying for one extraction
// call per turn — memories then only arrive through explicit MemoryService.Add
// or the memory tools. This is the only supported way to skip auto-store; the
// framework never infers it from the wording of a request.
//
//	svc, _ := agent.New("assistant").
//		WithMemory(agent.WithMemoryAutoStore(false)).
//		Build()
func WithMemoryAutoStore(enabled bool) MemoryOption {
	return func(c *MemoryConfig) { c.AutoStoreDisabled = !enabled }
}

// WithMemoryGraphFlow enables the CortexDB GraphFlow-enhanced memory store.
func WithMemoryGraphFlow() MemoryOption {
	return func(c *MemoryConfig) { c.StoreType = "graphflow" }
}

// WithMemoryDSN sets the connection string handed to a registered memory store
// factory (see RegisterMemoryStore). Built-in store types ignore it.
func WithMemoryDSN(dsn string) MemoryOption {
	return func(c *MemoryConfig) { c.DSN = dsn }
}

// WithMemoryOption sets one free-form option for a registered memory store
// factory. Repeatable.
func WithMemoryOption(key, value string) MemoryOption {
	return func(c *MemoryConfig) {
		if c.Options == nil {
			c.Options = map[string]string{}
		}
		c.Options[key] = value
	}
}

// WithMemoryOptions merges free-form options for a registered memory store
// factory.
func WithMemoryOptions(options map[string]string) MemoryOption {
	return func(c *MemoryConfig) {
		if c.Options == nil {
			c.Options = map[string]string{}
		}
		for k, v := range options {
			c.Options[k] = v
		}
	}
}

// WithMemoryStore injects an already-constructed domain.MemoryStore. It wins
// over StoreType: no registry lookup, no factory, no path resolution. Use it
// when the embedder owns the backend's lifecycle.
//
//	svc, _ := agent.New("assistant").WithMemory(agent.WithMemoryStore(myStore)).Build()
func WithMemoryStore(store domain.MemoryStore) MemoryOption {
	return func(c *MemoryConfig) { c.Store = store }
}

// WithMemoryBank sets the agent's long-term mission statement and hard directives.
// Directives are stored as high-importance preference memories and injected into
// every prompt context with the highest priority.
func WithMemoryBank(mission string, directives []string) MemoryOption {
	return func(c *MemoryConfig) {
		c.Mission = mission
		c.Directives = directives
	}
}

// SkillsOption modifies SkillsConfig
type SkillsOption func(*SkillsConfig)

// WithSkillsPaths sets skills paths
func WithSkillsPaths(paths ...string) SkillsOption {
	return func(c *SkillsConfig) { c.Paths = paths }
}

// ============================================================
