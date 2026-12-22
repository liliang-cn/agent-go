package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/liliang-cn/agent-go/v3/pkg/mcp"
	"github.com/liliang-cn/agent-go/v3/pkg/pool"
	"github.com/liliang-cn/agent-go/v3/pkg/resource"
	"github.com/liliang-cn/agent-go/v3/pkg/store"
)

var configLoadMu sync.Mutex

// Config is AgentGo's global configuration.
type Config struct {
	Home    string        `mapstructure:"home"`
	Debug   bool          `mapstructure:"debug"`
	Server  ServerConfig  `mapstructure:"server"`
	LLM     LLMConfig     `mapstructure:"llm"`
	RAG     RAGConfig     `mapstructure:"rag"`
	MCP     mcp.Config    `mapstructure:"mcp"`
	Skills  SkillsConfig  `mapstructure:"skills"`
	Memory  MemoryConfig  `mapstructure:"memory"`
	Cache   CacheConfig   `mapstructure:"cache"`
	Tooling ToolingConfig `mapstructure:"tooling"`
	Agent   AgentConfig   `mapstructure:"agent"`
	Team    TeamConfig    `mapstructure:"team"`

	// Internal storage configs (not exposed to user directly)
	Internal struct {
		Storage CortexdbConfig `mapstructure:"-"`
	} `mapstructure:"-"`
}

// AgentConfig holds global agent settings.
type AgentConfig struct {
	Name                  string `mapstructure:"name"`
	LLMTurnTimeoutSeconds int    `mapstructure:"llm_turn_timeout_seconds"`
}

// TeamConfig holds global team settings.
type TeamConfig struct {
	Name string `mapstructure:"name"`
}

type ServerConfig struct {
	Port        int      `mapstructure:"port"`
	Host        string   `mapstructure:"host"`
	EnableUI    bool     `mapstructure:"enable_ui"`
	CORSOrigins []string `mapstructure:"cors_origins"`
}

type LLMConfig struct {
	Strategy  pool.SelectionStrategy `mapstructure:"strategy"`
	Providers []pool.Provider        `mapstructure:"providers"`
}

// EmbeddingConfig holds dedicated embedding provider settings.
type EmbeddingConfig struct {
	Strategy  pool.SelectionStrategy `mapstructure:"strategy"`
	Providers []pool.Provider        `mapstructure:"providers"`
}

// RAGConfig holds RAG settings including optional dedicated embedding providers.
type RAGConfig struct {
	Enabled        bool            `mapstructure:"enabled"`
	EmbeddingModel string          `mapstructure:"embedding_model"`
	Embedding      EmbeddingConfig `mapstructure:"embedding"`
}

// CortexdbConfig configures the internal store.
type CortexdbConfig struct {
	DBPath    string
	MaxConns  int
	BatchSize int
	TopK      int
	Threshold float64
	IndexType string
}

type SkillsConfig struct {
	Paths                 []string `mapstructure:"paths"`
	AutoLoad              bool     `mapstructure:"auto_load"`
	AllowCommandInjection bool     `mapstructure:"allow_command_injection"`
	RequireConfirmation   bool     `mapstructure:"require_confirmation"`
	// MinRelevance is the score a skill must reach before the runtime surfaces
	// it to the model. Zero uses skills.DefaultSkillMinScore; set it negative
	// to surface every match, however weak.
	MinRelevance float64 `mapstructure:"min_relevance"`
}

type MemoryConfig struct {
	StoreType   MemoryStoreType `mapstructure:"store_type"`
	MemoryPath  string          `mapstructure:"memory_path"`
	MaxMemories int             `mapstructure:"max_memories"`

	// RecallTimeoutMs bounds the memory lookup a turn makes before it starts:
	// past it the turn goes ahead without recalled memory. 0 means the
	// default (2s); negative waits as long as the lookup takes.
	RecallTimeoutMs int `mapstructure:"recall_timeout_ms"`

	// DSN is the connection string for networked memory backends registered
	// through agent.RegisterMemoryStore. Ignored by the built-in store types.
	DSN string `mapstructure:"dsn"`

	// Options is free-form configuration handed to a registered memory store
	// factory (set on the config.Config passed to WithConfig). Never put secrets here that
	// you would not want on disk — prefer the backend's environment fallback.
	Options map[string]string `mapstructure:"options"`
}

type CacheConfig struct {
	StoreType string `mapstructure:"store_type"`
	Path      string `mapstructure:"path"`
	MaxSize   int    `mapstructure:"max_size"`
}

type ToolingConfig struct {
	SavingMode        bool `mapstructure:"saving_mode"`
	EnableSearchTools bool `mapstructure:"enable_search_tools"`

	// DiscoveryThreshold is the number of tools above which the runtime hides
	// the bulk behind search_available_tools instead of putting everything in
	// the schema. Zero means the built-in default (agent.ToolDiscoveryThreshold).
	DiscoveryThreshold int `mapstructure:"discovery_threshold"`

	// CompactSchemas sends each tool as its signature: the first sentence of
	// its description, short parameter descriptions, no examples. The
	// parameters' structure is untouched. See agent/tool_compact.go.
	CompactSchemas bool `mapstructure:"compact_schemas"`

	// DisableToolSearch switches the discovery mechanism off entirely, so a
	// catalogue of any size goes into the schema flat.
	DisableToolSearch bool `mapstructure:"disable_tool_search"`

	// DeferTools names registry tools that go behind the index rather than
	// into the schema, as exact names or "prefix*" patterns.
	//
	// Discovery already defers MCP tools and skills wholesale, but never the
	// tools registered directly — and on a host with a big built-in surface
	// those are the expensive ones. Measured on one such install: 66 knowledge
	// and graph tools were 93KB of the 124KB schema, roughly 23k tokens on
	// every turn, for tools a given conversation almost never calls.
	//
	// A deferred tool is not hidden. Its name and first line still reach the
	// model through the tool index (see IndexDeferredTools), which is what
	// makes this a lookup rather than an amputation.
	DeferTools []string `mapstructure:"defer_tools"`

	// EagerTools names MCP tools that stay in the schema when discovery hides
	// the rest, as exact names or "prefix*" patterns. The opposite of
	// DeferTools, for the dynamic side.
	//
	// Past DiscoveryThreshold every MCP tool goes behind search, the ones a
	// conversation uses all day included. Measured on a hive worker asked
	// "what's on tomorrow": four model calls, two of them only to find the
	// calendar tool — ten of its twenty-five seconds. Naming the handful an
	// install lives on keeps those one call away; the rest stay indexed.
	EagerTools []string `mapstructure:"eager_tools"`

	// IndexDeferredTools controls whether the turn carries a one-line index of
	// everything discovery is holding back. Default on; set false only to
	// reproduce the old behaviour, where deferred tools existed but nothing
	// told the model so.
	IndexDeferredTools *bool `mapstructure:"index_deferred_tools"`

	WebSearch WebSearchConfig `mapstructure:"web_search"`
}

type WebSearchConfig struct {
	Mode              string `mapstructure:"mode"`
	SearchContextSize string `mapstructure:"search_context_size"`
}

// --- Path derivation (single source of truth) ---

func (c *Config) DataDir() string        { return filepath.Join(c.Home, "data") }
func (c *Config) ConfigDir() string      { return filepath.Join(c.Home, "config") }
func (c *Config) SkillsDir() string      { return filepath.Join(c.Home, "skills") }
func (c *Config) IntentsDir() string     { return filepath.Join(c.Home, "intents") }
func (c *Config) WorkspaceDir() string   { return filepath.Join(c.Home, "workspace") }
func (c *Config) AgentDBPath() string    { return filepath.Join(c.DataDir(), "agentgo.db") }
func (c *Config) CortexDBPath() string   { return filepath.Join(c.DataDir(), "cortex.db") }
func (c *Config) BleveIndexPath() string { return filepath.Join(c.DataDir(), "bleve.idx") }

const defaultAgentLLMTurnTimeoutSeconds = 180

func (c *Config) AgentLLMTurnTimeout() time.Duration {
	seconds := defaultAgentLLMTurnTimeoutSeconds
	if c != nil && c.Agent.LLMTurnTimeoutSeconds > 0 {
		seconds = c.Agent.LLMTurnTimeoutSeconds
	}
	return time.Duration(seconds) * time.Second
}

// ApplyHomeLayout is the single place where every path is computed.
func (c *Config) ApplyHomeLayout() {
	c.Home = expandHomePath(c.Home)

	// 1. Initialize the internal store settings.
	c.Internal.Storage.DBPath = c.CortexDBPath()
	c.Internal.Storage.MaxConns = 10
	c.Internal.Storage.BatchSize = 100
	c.Internal.Storage.TopK = 5
	c.Internal.Storage.IndexType = "hnsw"

	// 2. Align the memory path.
	c.applyMemoryLayout()

	// 3. Align the cache path.
	if c.Cache.Path == "" || !filepath.IsAbs(c.Cache.Path) {
		c.Cache.Path = filepath.Join(c.DataDir(), "cache")
	}

	// 4. MCP
	defaultMCP := mcp.DefaultConfig()
	c.MCP.Enabled = true
	c.MCP.LogLevel = defaultMCP.LogLevel
	c.MCP.DefaultTimeout = defaultMCP.DefaultTimeout
	c.MCP.MaxConcurrentRequests = defaultMCP.MaxConcurrentRequests
	c.MCP.HealthCheckInterval = defaultMCP.HealthCheckInterval
	c.MCP.Servers = nil
	c.MCP.ServersConfigPath = ""
	c.resolveMCPServerPaths()

	// 5. Skills
	c.Skills.Paths = nil
	c.Skills.AutoLoad = true
	c.Skills.AllowCommandInjection = false
	c.Skills.RequireConfirmation = true

	// 6. Ensure the directory layout exists.
	c.ensureLayout()
}

func (c *Config) ensureLayout() {
	dirs := []string{c.DataDir(), c.ConfigDir(), c.SkillsDir(), c.IntentsDir(), c.WorkspaceDir()}
	for _, d := range dirs {
		_ = os.MkdirAll(d, 0755)
	}
	ensureParentDir(c.AgentDBPath())
	ensureParentDir(c.CortexDBPath())
}

// --- Loading ---

// Load loads runtime configuration from AGENTGO_HOME (default ~/.agentgo).
func Load() (*Config, error) {
	home := os.Getenv("AGENTGO_HOME")
	if home == "" {
		home = "~/.agentgo"
	}
	return LoadFromHome(home)
}

// LoadFromHome loads runtime configuration from a specific home directory
// without mutating the process-global AGENTGO_HOME environment variable.
func LoadFromHome(home string) (*Config, error) {
	configLoadMu.Lock()
	defer configLoadMu.Unlock()

	if home == "" {
		home = "~/.agentgo"
	}
	home = expandHomePath(home)

	cfg := defaultConfig(home)
	cfg.ApplyHomeLayout()
	if err := cfg.LoadDBBackedRuntime(); err != nil {
		return nil, err
	}

	return cfg, nil
}

// NewInMemory returns a default Config that does not create directories or
// touch ~/.agentgo on disk. Useful for stateless services and unit tests.
func NewInMemory() *Config {
	return defaultConfig("")
}

func defaultConfig(home string) *Config {
	cfg := &Config{
		Home:  home,
		Debug: GetEnvOrDefaultBool("DEBUG", false),
		Server: ServerConfig{
			Port: 7127,
			Host: "0.0.0.0",
		},
		RAG: RAGConfig{
			Enabled: false,
		},
		Memory: MemoryConfig{
			StoreType: MemoryStoreTypeFile,
		},
		Cache: CacheConfig{
			StoreType: "memory",
		},
		Tooling: ToolingConfig{
			EnableSearchTools: true,
			WebSearch: WebSearchConfig{
				// auto: send the native web-search parameters, learn from the
				// provider's behaviour, and prefer whichever route is proven
				// to work (domain.NativeWebSearchReporter).
				Mode: "auto",
			},
		},
		Agent: AgentConfig{
			Name:                  "AgentGo",
			LLMTurnTimeoutSeconds: GetEnvOrDefaultInt("AGENTGO_LLM_TURN_TIMEOUT_SECONDS", defaultAgentLLMTurnTimeoutSeconds),
		},
	}
	return cfg
}

// --- Helpers ---

func (c *Config) resolveMCPServerPaths() {
	unifiedPath := filepath.Join(c.Home, "mcpServers.json")
	for _, s := range c.MCP.Servers {
		if s == unifiedPath {
			return
		}
	}
	c.MCP.Servers = append([]string{unifiedPath}, c.MCP.Servers...)
}

func expandHomePath(path string) string {
	if strings.HasPrefix(path, "~/") {
		h, _ := os.UserHomeDir()
		return filepath.Join(h, path[2:])
	}
	return path
}

func ensureParentDir(path string) {
	_ = os.MkdirAll(filepath.Dir(path), 0755)
}

func (c *Config) resetDBBackedRuntime() {
	c.LLM = LLMConfig{}
	c.Debug = GetEnvOrDefaultBool("DEBUG", false)
	c.Server.Host = "0.0.0.0"
	c.Server.Port = 7127
	c.RAG.Enabled = false
	c.RAG.EmbeddingModel = ""
	c.RAG.Embedding = EmbeddingConfig{}
	c.Memory.StoreType = MemoryStoreTypeFile
	c.MCP.Servers = nil
	c.MCP.InlineServers = nil
	c.Skills.Paths = nil
}

// LoadDBBackedRuntime refreshes runtime settings from agentgo.db.
func (c *Config) LoadDBBackedRuntime() error {
	db, err := store.NewAgentGoDB(c.AgentDBPath())
	if err != nil {
		return fmt.Errorf("open agentgo db: %w", err)
	}
	defer db.Close()

	return c.LoadDBBackedRuntimeFrom(db)
}

// LoadDBBackedRuntimeFrom refreshes LLM and embedding runtime settings using an existing AgentGoDB handle.
func (c *Config) LoadDBBackedRuntimeFrom(db *store.AgentGoDB) error {
	if db == nil {
		return fmt.Errorf("agentgo db is required")
	}

	initialMemoryStoreType := c.Memory.StoreType
	c.resetDBBackedRuntime()

	debugValue, err := ensureDBConfigValue(db, "debug", boolString(c.Debug))
	if err != nil {
		return err
	}
	serverHost, err := ensureDBConfigValue(db, "server.host", c.Server.Host)
	if err != nil {
		return err
	}
	serverPort, err := ensureDBConfigValue(db, "server.port", strconv.Itoa(c.Server.Port))
	if err != nil {
		return err
	}
	memoryStoreType, err := ensureDBConfigValue(db, "memory.store_type", string(initialMemoryStoreType))
	if err != nil {
		return err
	}
	c.Debug = debugValue == "true"
	c.Server.Host = strings.TrimSpace(serverHost)
	if c.Server.Host == "" {
		c.Server.Host = "0.0.0.0"
	}
	if parsedPort, parseErr := strconv.Atoi(serverPort); parseErr == nil && parsedPort > 0 {
		c.Server.Port = parsedPort
	}
	if setErr := c.SetMemoryStoreTypeString(memoryStoreType); setErr == nil {
		c.applyMemoryLayout()
	}

	llmStrategy, err := ensureDBConfigValue(db, "llm.strategy", string(pool.StrategyRoundRobin))
	if err != nil {
		return err
	}
	llmProviders, err := db.ListProviders()
	if err != nil {
		return fmt.Errorf("list llm providers: %w", err)
	}
	c.LLM.Strategy = pool.SelectionStrategy(llmStrategy)
	c.LLM.Providers = enabledLLMProviders(llmProviders)

	embeddingStrategy, err := ensureDBConfigValue(db, "embedding.strategy", string(pool.StrategyRoundRobin))
	if err != nil {
		return err
	}
	embeddingProviders, err := db.ListEmbeddingProviders()
	if err != nil {
		return fmt.Errorf("list embedding providers: %w", err)
	}
	embeddingModel, err := db.GetConfig("rag.embedding_model")
	if err != nil {
		embeddingModel = ""
		for _, provider := range embeddingProviders {
			if provider != nil && provider.Enabled {
				embeddingModel = strings.TrimSpace(provider.ModelName)
				if embeddingModel != "" {
					if saveErr := db.SaveConfig("rag.embedding_model", embeddingModel); saveErr != nil {
						return fmt.Errorf("backfill rag.embedding_model: %w", saveErr)
					}
				}
				break
			}
		}
	}
	c.RAG.EmbeddingModel = embeddingModel
	c.RAG.Enabled = strings.TrimSpace(embeddingModel) != ""
	c.RAG.Embedding.Strategy = pool.SelectionStrategy(embeddingStrategy)
	c.RAG.Embedding.Providers = enabledEmbeddingProviders(embeddingProviders)

	if resources, resErr := db.ListResources(); resErr == nil {
		c.applyRuntimeResources(resources)
	}

	if paths, err := dbConfigStringSlice(db, "skills.paths"); err == nil {
		for _, path := range paths {
			c.Skills.Paths = appendIfMissing(c.Skills.Paths, path)
		}
	}
	if paths, err := dbConfigStringSlice(db, "mcp.paths"); err == nil {
		for _, path := range paths {
			c.MCP.Servers = appendIfMissing(c.MCP.Servers, path)
		}
	}
	c.resolveMCPServerPaths()

	return nil
}

func (c *Config) applyRuntimeResources(resources []resource.Resource) {
	for _, res := range resources {
		switch res.Kind {
		case resource.KindLLM:
			if provider, ok := llmProviderFromResource(res); ok {
				c.LLM.Providers = appendOrReplaceProvider(c.LLM.Providers, provider)
			}
		case resource.KindMemory:
			if err := c.SetMemoryStoreTypeString(res.Name); err == nil {
				c.applyMemoryLayout()
			}
		case resource.KindRAG:
			if embeddingModel := resourceString(res.Metadata, "embedding_model"); embeddingModel != "" {
				c.RAG.EmbeddingModel = embeddingModel
				c.RAG.Enabled = true
			}
		case resource.KindMCP:
			if path := firstNonEmptyConfig(resourceString(res.Metadata, "config_path"), res.Provider); path != "" {
				c.MCP.Servers = appendIfMissing(c.MCP.Servers, path)
			}
			if server, ok := mcpServerFromResource(res); ok {
				c.MCP.InlineServers = append(c.MCP.InlineServers, server)
			}
		case resource.KindSkill:
			if path := firstNonEmptyConfig(resourceString(res.Metadata, "path"), res.Provider); path != "" {
				c.Skills.Paths = appendIfMissing(c.Skills.Paths, path)
			}
		}
	}
}

func llmProviderFromResource(res resource.Resource) (pool.Provider, bool) {
	model := firstNonEmptyConfig(resourceString(res.Metadata, "model_name"), res.Name)
	baseURL := strings.TrimSpace(res.Provider)
	key := resourceString(res.Metadata, "key")
	if strings.TrimSpace(model) == "" || baseURL == "" {
		return pool.Provider{}, false
	}
	enabled := resourceBool(res.Metadata, "enabled", true)
	if !enabled {
		return pool.Provider{}, false
	}
	maxConcurrency := resourceInt(res.Metadata, "max_concurrency", 5)
	capability := resourceInt(res.Metadata, "capability", 3)
	name := firstNonEmptyConfig(resourceString(res.Metadata, "provider_name"), res.Name, strings.TrimPrefix(res.ID, "llm:"))
	return pool.Provider{
		Name:                   name,
		BaseURL:                baseURL,
		Key:                    key,
		ModelName:              model,
		Models:                 resourceStringSlice(res.Metadata, "models"),
		MaxConcurrency:         maxConcurrency,
		Capability:             capability,
		NativeWebSearch:        resourceString(res.Metadata, "native_web_search"),
		NativeWebSearchOptions: resourceMap(res.Metadata, "native_web_search_options"),
	}, true
}

func mcpServerFromResource(res resource.Resource) (mcp.ServerConfig, bool) {
	raw, ok := res.Metadata["server_config"]
	if !ok {
		return mcp.ServerConfig{}, false
	}
	payload, err := json.Marshal(raw)
	if err != nil {
		return mcp.ServerConfig{}, false
	}
	var server mcp.ServerConfig
	if err := json.Unmarshal(payload, &server); err != nil {
		return mcp.ServerConfig{}, false
	}
	server.Name = firstNonEmptyConfig(server.Name, res.Name, strings.TrimPrefix(res.ID, "mcp:"))
	if server.Name == "" {
		return mcp.ServerConfig{}, false
	}
	if server.Type == "" {
		server.Type = mcp.ServerTypeStdio
	}
	if !server.AutoStart {
		server.AutoStart = resourceBool(res.Metadata, "auto_start", true)
	}
	return server, true
}

func appendOrReplaceProvider(providers []pool.Provider, provider pool.Provider) []pool.Provider {
	for i := range providers {
		if strings.EqualFold(providers[i].Name, provider.Name) {
			providers[i] = provider
			return providers
		}
	}
	return append(providers, provider)
}

func appendIfMissing(values []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return values
	}
	for _, existing := range values {
		if strings.TrimSpace(existing) == value {
			return values
		}
	}
	return append(values, value)
}

func resourceString(metadata map[string]any, key string) string {
	if metadata == nil {
		return ""
	}
	value, _ := metadata[key].(string)
	return strings.TrimSpace(value)
}

func resourceBool(metadata map[string]any, key string, fallback bool) bool {
	if metadata == nil {
		return fallback
	}
	switch value := metadata[key].(type) {
	case bool:
		return value
	case string:
		parsed, err := strconv.ParseBool(value)
		if err == nil {
			return parsed
		}
	}
	return fallback
}

func resourceInt(metadata map[string]any, key string, fallback int) int {
	if metadata == nil {
		return fallback
	}
	switch value := metadata[key].(type) {
	case int:
		return value
	case float64:
		return int(value)
	case string:
		parsed, err := strconv.Atoi(value)
		if err == nil {
			return parsed
		}
	}
	return fallback
}

func resourceStringSlice(metadata map[string]any, key string) []string {
	if metadata == nil {
		return nil
	}
	switch value := metadata[key].(type) {
	case []string:
		return append([]string(nil), value...)
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			if str, ok := item.(string); ok && strings.TrimSpace(str) != "" {
				out = append(out, strings.TrimSpace(str))
			}
		}
		return out
	case string:
		if strings.TrimSpace(value) == "" {
			return nil
		}
		return []string{strings.TrimSpace(value)}
	default:
		return nil
	}
}

func firstNonEmptyConfig(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func ensureDBConfigValue(db *store.AgentGoDB, key, fallback string) (string, error) {
	value, err := db.GetConfig(key)
	if err == nil {
		return value, nil
	}
	if err := db.SaveConfig(key, fallback); err != nil {
		return "", fmt.Errorf("save default config %s: %w", key, err)
	}
	return fallback, nil
}

func enabledLLMProviders(providers []*store.LLMProvider) []pool.Provider {
	result := make([]pool.Provider, 0, len(providers))
	for _, provider := range providers {
		if provider != nil && provider.Enabled {
			result = append(result, store.ToPoolProvider(provider))
		}
	}
	return result
}

func enabledEmbeddingProviders(providers []*store.EmbeddingProvider) []pool.Provider {
	result := make([]pool.Provider, 0, len(providers))
	for _, provider := range providers {
		if provider != nil && provider.Enabled {
			result = append(result, store.ToPoolEmbeddingProvider(provider))
		}
	}
	return result
}

func dbConfigStringSlice(db *store.AgentGoDB, key string) ([]string, error) {
	value, err := db.GetConfig(key)
	if err != nil {
		return nil, err
	}
	var items []string
	if err := json.Unmarshal([]byte(value), &items); err != nil {
		return nil, fmt.Errorf("decode %s: %w", key, err)
	}
	return items, nil
}

func boolString(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

func (c *Config) Validate() error {
	if c.Server.Port <= 0 {
		return fmt.Errorf("invalid server port: %d", c.Server.Port)
	}
	if c.Server.Host == "" {
		return fmt.Errorf("server host cannot be empty")
	}
	if c.RAG.Enabled && c.RAG.EmbeddingModel == "" && len(c.RAG.Embedding.Providers) == 0 {
		return fmt.Errorf("embedding_model or rag.embedding.providers is required when RAG is enabled")
	}
	return nil
}

func (c *Config) SkillsPaths() []string {
	paths := []string{
		".skills",
		filepath.Join(c.Home, "skills"),
	}

	// Add ~/.agents/skills if exists
	if home, err := os.UserHomeDir(); err == nil {
		agentsSkills := filepath.Join(home, ".agents", "skills")
		if _, err := os.Stat(agentsSkills); err == nil {
			paths = append(paths, agentsSkills)

			// Also add subdirectories of ~/.agents/skills as they might contain individual skills
			if entries, err := os.ReadDir(agentsSkills); err == nil {
				for _, entry := range entries {
					if entry.IsDir() {
						paths = append(paths, filepath.Join(agentsSkills, entry.Name()))
					}
				}
			}
		}
	}

	// Add user-defined paths from config
	for _, p := range c.Skills.Paths {
		expanded := expandHomePath(p)
		paths = append(paths, expanded)
	}

	return paths
}

// MCPServersPaths returns all paths to look for mcpServers.json files
func (c *Config) MCPServersPaths() []string {
	seen := map[string]struct{}{}
	paths := make([]string, 0, 3)
	addPath := func(path string) {
		if path == "" {
			return
		}
		if _, ok := seen[path]; ok {
			return
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}

	addPath(filepath.Join(c.Home, "mcpServers.json"))

	if home, err := os.UserHomeDir(); err == nil {
		// ~/.agents/mcpServers.json
		agentsMcp := filepath.Join(home, ".agents", "mcpServers.json")
		if _, err := os.Stat(agentsMcp); err == nil {
			addPath(agentsMcp)
		}

		// ~/.agentgo/mcpServers.json (legacy)
		oldHomeMcp := filepath.Join(home, ".agentgo", "mcpServers.json")
		if _, err := os.Stat(oldHomeMcp); err == nil {
			addPath(oldHomeMcp)
		}
	}

	return paths
}

// MCPServersPath returns the path to the MCP servers configuration file
func (c *Config) MCPServersPath() string {
	return filepath.Join(c.Home, "mcpServers.json")
}

// LoadMCPConfig loads MCP configuration from specific paths (supports multiple)
func LoadMCPConfig(paths ...string) (*mcp.Config, error) {
	cfg := mcp.DefaultConfig()
	cfg.Enabled = true
	cfg.Servers = paths
	if err := cfg.LoadServersFromJSON(); err != nil {
		return nil, fmt.Errorf("failed to load MCP servers: %w", err)
	}
	return &cfg, nil
}

func GetEnvOrDefault(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func GetEnvOrDefaultInt(key string, defaultValue int) int {
	if value := os.Getenv(key); value != "" {
		if intValue, err := strconv.Atoi(value); err == nil {
			return intValue
		}
	}
	return defaultValue
}

func GetEnvOrDefaultBool(key string, defaultValue bool) bool {
	if value := os.Getenv(key); value != "" {
		if boolValue, err := strconv.ParseBool(value); err == nil {
			return boolValue
		}
	}
	return defaultValue
}

func resourceMap(metadata map[string]interface{}, key string) map[string]interface{} {
	if metadata == nil {
		return nil
	}
	if m, ok := metadata[key].(map[string]interface{}); ok && len(m) > 0 {
		return m
	}
	return nil
}
