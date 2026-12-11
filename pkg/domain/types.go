package domain

import (
	"context"
	"encoding/json"
	"time"
)

type Document struct {
	ID       string                 `json:"id"`
	Path     string                 `json:"path,omitempty"`
	URL      string                 `json:"url,omitempty"`
	Content  string                 `json:"content"`
	Metadata map[string]interface{} `json:"metadata,omitempty"`
	Created  time.Time              `json:"created"`
}

type Chunk struct {
	ID         string                 `json:"id"`
	DocumentID string                 `json:"document_id"`
	Content    string                 `json:"content"`
	Vector     []float64              `json:"vector,omitempty"`
	Metadata   map[string]interface{} `json:"metadata,omitempty"`
	Score      float64                `json:"score,omitempty"`
}

type QueryRequest struct {
	Query          string                 `json:"query"`
	TopK           int                    `json:"top_k"`
	Temperature    float64                `json:"temperature"`
	MaxTokens      int                    `json:"max_tokens"`
	Stream         bool                   `json:"stream"`
	ShowThinking   bool                   `json:"show_thinking"`
	ShowSources    bool                   `json:"show_sources"`
	Filters        map[string]interface{} `json:"filters,omitempty"`
	ToolsEnabled   bool                   `json:"tools_enabled"`
	AllowedTools   []string               `json:"allowed_tools,omitempty"`
	MaxToolCalls   int                    `json:"max_tool_calls"`
	ConversationID string                 `json:"conversation_id,omitempty"`
	// Advanced Search Options
	RerankStrategy  string   `json:"rerank_strategy,omitempty"`  // "keyword", "rrf", "diversity"
	RerankBoost     float64  `json:"rerank_boost,omitempty"`     // For keyword reranker
	DiversityLambda float32  `json:"diversity_lambda,omitempty"` // For MMR (0-1)
	EnableACL       bool     `json:"enable_acl,omitempty"`
	ACLIDs          []string `json:"acl_ids,omitempty"`
}

type QueryResponse struct {
	Answer    string             `json:"answer"`
	Sources   []Chunk            `json:"sources"`
	Elapsed   string             `json:"elapsed"`
	ToolCalls []ExecutedToolCall `json:"tool_calls,omitempty"`
	ToolsUsed []string           `json:"tools_used,omitempty"`
}

type IngestRequest struct {
	Content   string                 `json:"content,omitempty"`
	FilePath  string                 `json:"file_path,omitempty"`
	URL       string                 `json:"url,omitempty"`
	ChunkSize int                    `json:"chunk_size"`
	Overlap   int                    `json:"overlap"`
	Metadata  map[string]interface{} `json:"metadata,omitempty"`
}

type IngestResponse struct {
	Success    bool   `json:"success"`
	DocumentID string `json:"document_id"`
	ChunkCount int    `json:"chunk_count"`
	Message    string `json:"message"`
}

// ExtractedMetadata holds the data extracted from a document by an LLM.

type ExtractedMetadata struct {
	Summary      string   `json:"summary"`
	Keywords     []string `json:"keywords"`
	DocumentType string   `json:"document_type"`
	CreationDate string   `json:"creation_date"`
	Collection   string   `json:"collection"` // LLM-determined collection name
	// Enhanced metadata fields
	TemporalRefs map[string]string      `json:"temporal_refs,omitempty"` // e.g., "today": "2025-09-12", "tomorrow": "2025-09-13"
	Entities     map[string][]string    `json:"entities,omitempty"`      // e.g., "person": ["张三"], "location": ["华西医院"]
	Events       []string               `json:"events,omitempty"`        // e.g., ["手术前检查", "玻璃体切割术"]
	CustomMeta   map[string]interface{} `json:"custom_meta,omitempty"`   // For any additional metadata
}

type Stats struct {
	TotalDocuments int `json:"total_documents"`
	TotalChunks    int `json:"total_chunks"`
}

type Embedder interface {
	Embed(ctx context.Context, text string) ([]float64, error)
	// EmbedBatch generates embeddings for multiple texts in a single API call.
	// Implementations should use the provider's native batch endpoint when available.
	EmbedBatch(ctx context.Context, texts []string) ([][]float64, error)
}

// EmbedderConfigured is an Embedder that can say it has no model behind it —
// a pool with no embedding provider yet. Callers skip it instead of calling
// it to find out, and do not report the absence as a failure. Providers can
// be added later, so it is asked each time, not once.
type EmbedderConfigured interface {
	EmbeddingConfigured() bool
}

// IntentType represents different types of user intents
type IntentType string

const (
	IntentQuestion    IntentType = "question"    // Asking for information
	IntentAction      IntentType = "action"      // Performing an action
	IntentAnalysis    IntentType = "analysis"    // Analyzing data
	IntentSearch      IntentType = "search"      // Finding information
	IntentCalculation IntentType = "calculation" // Mathematical computation
	IntentStatus      IntentType = "status"      // Checking status
	IntentUnknown     IntentType = "unknown"     // Unable to determine
)

// IntentResult represents the result of intent recognition
type IntentResult struct {
	Intent     IntentType `json:"intent"`
	Confidence float64    `json:"confidence"`
	KeyVerbs   []string   `json:"key_verbs,omitempty"`
	Entities   []string   `json:"entities,omitempty"`
	NeedsTools bool       `json:"needs_tools"`
	Reasoning  string     `json:"reasoning,omitempty"`
}

// Message represents a conversation message, used for tool calling
type Message struct {
	Role             string        `json:"role"` // user, assistant, tool
	Content          string        `json:"content"`
	Parts            []MessagePart `json:"parts,omitempty"`
	ReasoningContent string        `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall    `json:"tool_calls,omitempty"`
	ToolCallID       string        `json:"tool_call_id,omitempty"`
	TaskID           string        `json:"task_id,omitempty"`
	ResponseID       string        `json:"response_id,omitempty"` // For stateful Response API
}

type Generator interface {
	Generate(ctx context.Context, prompt string, opts *GenerationOptions) (string, error)
	Stream(ctx context.Context, prompt string, opts *GenerationOptions, callback func(string)) error
	GenerateWithTools(ctx context.Context, messages []Message, tools []ToolDefinition, opts *GenerationOptions) (*GenerationResult, error)
	StreamWithTools(ctx context.Context, messages []Message, tools []ToolDefinition, opts *GenerationOptions, callback ToolCallCallback) error
	GenerateStructured(ctx context.Context, prompt string, schema interface{}, opts *GenerationOptions) (*StructuredResult, error)
	RecognizeIntent(ctx context.Context, request string) (*IntentResult, error)
}

// RealtimeSession represents a live bidirectional session with the LLM (e.g., via WebSocket)
type RealtimeSession interface {
	// Send sends a message or event to the session
	Send(ctx context.Context, message Message) error
	// Receive listens for the next result from the session
	Receive(ctx context.Context) (*GenerationResult, error)
	// Close terminates the session
	Close() error
}

// RealtimeGenerator provides access to low-latency, bidirectional LLM interactions
type RealtimeGenerator interface {
	// NewSession creates a new persistent WebSocket session
	NewSession(ctx context.Context, tools []ToolDefinition, opts *GenerationOptions) (RealtimeSession, error)
}

type GenerationOptions struct {
	// Model and Provider name which of a pool's configured clients should
	// answer this call. Both empty — the usual case — leaves the choice to
	// the pool's own strategy.
	//
	// They are a preference, not a guarantee: a pool with nothing matching
	// falls back to its strategy rather than failing the call, which is why
	// GenerationResult reports what actually answered. A caller that routed
	// and did not check has not routed.
	Model    string
	Provider string

	Temperature          float64
	MaxTokens            int
	Think                *bool
	ToolChoice           string // "auto", "required", "none", or specific function name
	WebSearchMode        WebSearchMode
	WebSearchContextSize string
	// Thinking controls reasoning-mode behaviour on providers that expose a
	// structured `thinking` field (notably DeepSeek v4: `{"type": "disabled"}`
	// turns off chain-of-thought tokens, which is a major latency / cost win
	// on prompts where the model just needs to emit JSON). Nil = leave it to
	// the provider default. Sent verbatim as-is to the upstream API.
	Thinking *ThinkingOptions
	// Reasoning lets a structured call reason before it answers. Structured
	// calls are sent with reasoning off unless this or Thinking says
	// otherwise: their shape is fixed by a schema, and on a model that thinks
	// first the budget goes to thinking — qwen3.5 on Ollama spent 1.5k
	// reasoning tokens on a three-field constraint extraction, returned
	// finish_reason "length" with no content, and the re-ask ran past the
	// 20s cap; with reasoning off it answered correctly in 2s. Set it for a
	// call whose answer measurably needs the thought and that nobody waits
	// on — memory extraction, which without reasoning filed the assistant's
	// offer as the person's wish and got a date wrong.
	Reasoning bool
	// NoReasoning is the structured-call default now and changes nothing
	// there; it is kept so callers that set it still compile. It wins over
	// Reasoning when both are set.
	NoReasoning bool

	// PromptCache asks the provider to cache the prompt prefix explicitly,
	// for providers that require a marker rather than caching a stable
	// prefix on their own. Empty = off, which is the right default: on a
	// provider that caches automatically the markers buy nothing and change
	// the bytes being cached. See PromptCacheMode.
	PromptCache PromptCacheMode

	// ResponseFormat constrains the model's text output to a JSON shape
	// (OpenAI structured outputs / DeepSeek json_object). Only affects
	// turns where the model returns plain content; tool calls bypass this
	// constraint by definition. Providers that don't recognize the field
	// fall back to plain text via applyRetryFallbacks. Nil = leave it to
	// the provider default.
	ResponseFormat *ResponseFormat

	// SystemPrompt, when set on a single-prompt call such as
	// GenerateStructured, is sent as a leading system message before the user
	// prompt so multiple calls (e.g. nodes in a workflow graph) share a
	// byte-stable KV/prompt-cache prefix.
	SystemPrompt string
}

// PromptCacheMode selects whether the client marks cache breakpoints in the
// request.
//
// There are two families of prompt cache. OpenAI and DeepSeek cache
// automatically: the only lever is keeping the prefix byte-stable across
// turns, and a marker would be noise. Anthropic — and the gateways that front
// it behind an OpenAI-shaped API — cache only what is explicitly marked, so
// without a marker a long run re-pays for its entire history every round.
//
// The mode is named, never guessed. There is no model-name table here and
// there must not be one: a gateway's model string says nothing about whether
// the server behind it honours a marker. What the marker did is answered
// afterwards by TokenUsage.CacheWriteTokens / CachedPromptTokens, which are
// reported by the provider rather than assumed by us.
type PromptCacheMode string

const (
	// PromptCacheOff sends no markers. Automatic caches are unaffected.
	PromptCacheOff PromptCacheMode = ""

	// PromptCacheExplicit marks up to two breakpoints per request: one at
	// the end of the system prefix (the part that is identical every round)
	// and one at the end of the history (so the next round only pays to
	// prefill what it appended). A provider that rejects the marker gets a
	// second request without it — see applyPoolRetryFallbacks.
	PromptCacheExplicit PromptCacheMode = "explicit"
)

// ResponseFormat mirrors the OpenAI-shape response_format parameter. Set
// Type to "json_schema" with a Schema for strict validation, or to
// "json_object" for a loose "must be valid JSON" constraint.
type ResponseFormat struct {
	// Type is "json_schema" or "json_object". Required.
	Type string `json:"type"`
	// Name is the schema name (required by OpenAI when Type == "json_schema").
	Name string `json:"name,omitempty"`
	// Schema is the JSON Schema specification. Ignored when Type == "json_object".
	Schema json.RawMessage `json:"schema,omitempty"`
	// Strict enables OpenAI's strict mode — providers that support it will
	// refuse to emit JSON that doesn't validate. Defaults off; let the
	// post-validation lint handle it on providers that ignore the flag.
	Strict bool `json:"strict,omitempty"`
}

// ThinkingOptions mirrors the provider-side `thinking` parameter shape used
// by DeepSeek v4 (and providers that copied the field). Only Type is sent
// today; new fields can be added without breaking callers.
//
// Common values:
//   - "disabled" — skip reasoning entirely (fastest)
//   - "enabled"  — explicit on (default for reasoning models)
type ThinkingOptions struct {
	Type string `json:"type"`
}

// Tool calling related types

// ToolDefinition represents a tool that can be called by the LLM
type ToolDefinition struct {
	Type         string       `json:"type"` // Always "function"
	Function     ToolFunction `json:"function"`
	DeferLoading bool         `json:"defer_loading,omitempty"`
}

// ToolSearchType defines the type of tool search (regex or BM25)
type ToolSearchType string

const (
	// ToolSearchRegex uses regex patterns to search tools
	ToolSearchRegex ToolSearchType = "tool_search_tool_regex_20251119"
	// ToolSearchBM25 uses natural language to search tools
	ToolSearchBM25 ToolSearchType = "tool_search_tool_bm25_20251119"
)

// ToolSearchResult represents the result of a tool search
type ToolSearchResult struct {
	ToolReferences []ToolReference `json:"tool_references"`
}

// ToolReference represents a reference to a deferred tool
type ToolReference struct {
	ToolName string `json:"tool_name"`
}

// IsToolSearchTool checks if the tool name is a tool search tool
func IsToolSearchTool(name string) bool {
	return name == "tool_search_tool_regex" || name == "tool_search_tool_bm25"
}

// ToolFunction defines a function that can be called
type ToolFunction struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	Parameters  map[string]interface{} `json:"parameters"`
}

// ToolCall represents a call to a tool made by the LLM
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"` // "function"
	Function FunctionCall `json:"function"`
}

// FunctionCall represents the function call details
type FunctionCall struct {
	Name      string                 `json:"name"`
	Arguments map[string]interface{} `json:"arguments"`
	// RawArguments is the arguments text as received so far, on the
	// snapshots a streaming provider hands out while a call is still
	// arriving. Arguments stays nil until that text parses; this is what
	// lets a consumer read the call before it is whole — the answer in a
	// task_complete, as the model writes it. Not serialized.
	RawArguments string `json:"-"`
}

// GenerationResult represents the result of LLM generation with potential tool calls
// TokenUsage is the provider-reported token accounting for one call.
// CachedPromptTokens is the cache-hit portion of PromptTokens — billed at a
// deep discount (OpenAI ~0.5x, DeepSeek ~0.26x). Sources: OpenAI
// `prompt_tokens_details.cached_tokens`, which DeepSeek mirrors alongside its
// own `prompt_cache_hit_tokens`. Both providers cache automatically; the only
// lever an agent has is keeping its context prefix byte-stable across turns.
// CacheWriteTokens is the part of PromptTokens billed at a premium for
// *establishing* a cache entry, which only providers with explicit
// breakpoints (Anthropic and gateways fronting it) charge and report. It is
// what makes a first pass look more expensive than an uncached one, and it is
// the number that says a breakpoint was actually honoured rather than
// silently ignored.
type TokenUsage struct {
	PromptTokens       int `json:"prompt_tokens"`
	CompletionTokens   int `json:"completion_tokens"`
	CachedPromptTokens int `json:"cached_prompt_tokens,omitempty"`
	CacheWriteTokens   int `json:"cache_write_tokens,omitempty"`
	// ReasoningTokens is the part of CompletionTokens the model spent
	// thinking, when the provider reports it.
	ReasoningTokens int `json:"reasoning_tokens,omitempty"`
}

type GenerationResult struct {
	ID string `json:"id,omitempty"` // Response ID for stateful APIs
	// FirstOutputMs is how long the call waited for the first of its answer,
	// when the caller measured it; 0 when unknown.
	FirstOutputMs    int64      `json:"first_output_ms,omitempty"`
	Content          string     `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	// Usage is nil when the provider did not report token accounting
	// (some streaming paths and OpenAI-compatible servers omit it).
	Usage *TokenUsage `json:"usage,omitempty"`
	// Model and Provider are what actually answered, which is not
	// necessarily what GenerationOptions asked for: model selection is a
	// preference and a pool with no match silently uses its own strategy.
	// Without these a route that never happened looks exactly like one that
	// did.
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
	// Parts carries non-text output the model produced — an image it drew,
	// most often. Empty for the overwhelming majority of turns.
	//
	// It exists because a model that returns a picture had nowhere to put it:
	// the loop reads Content, and a response whose content is null and whose
	// image sits in a sibling field read as an empty answer. Populated from
	// what a provider actually returned, never assumed.
	Parts    []MessagePart `json:"parts,omitempty"`
	Finished bool          `json:"finished"`
	// FinishReason mirrors the provider's stop reason. Common values:
	// "stop" (model produced a natural end), "tool_calls" (model wants a
	// tool), "length" (hit max_tokens), "content_filter" (provider safety
	// stop), "refusal" (explicit model refusal). Empty when the provider
	// did not surface one. Used by the runtime to distinguish refusals
	// from generic completions.
	FinishReason string `json:"finish_reason,omitempty"`
	// Streamed is true when the answer arrived as a stream, so FirstOutputMs
	// is a time to first output and not the length of the whole wait.
	Streamed bool `json:"streamed,omitempty"`
	// ServerTools is the work the provider did on its own side of the call —
	// searches run by a server tool, resumes of a paused turn — when it
	// reported any. nil for the ordinary turn.
	ServerTools *ServerToolReport `json:"server_tools,omitempty"`
}

// ServerToolReport is what a provider did inside one model call that no
// client tool call shows: server tool uses (Anthropic's web_search), how
// many times a paused turn was resumed, how long each HTTP request of the
// call took, and how many citations the answer carried.
//
// A 34-second turn that ran four web searches and one resume looked, from
// the outside, exactly like a 34-second turn that thought hard. This is the
// difference.
type ServerToolReport struct {
	Uses []ServerToolUse `json:"uses,omitempty"`
	// Resumes is how many times the turn was sent back after pause_turn.
	Resumes int `json:"resumes,omitempty"`
	// RequestMs is each HTTP request's duration, the first and every
	// resume, in order.
	RequestMs []int64 `json:"request_ms,omitempty"`
	// Citations is how many citations the answer's text carried.
	Citations int `json:"citations,omitempty"`
}

// ServerToolUse is one server tool call and its outcome.
type ServerToolUse struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
	// Input is what the model asked the tool, e.g. {"query": "..."}.
	Input map[string]any `json:"input,omitempty"`
	// Results is how many results came back; ErrorCode is set instead when
	// the tool failed ("max_uses_exceeded", "unavailable", ...).
	Results   int    `json:"results"`
	ErrorCode string `json:"error_code,omitempty"`
	// URLs are the results' addresses, in order.
	URLs []string `json:"urls,omitempty"`
}

// StructuredResult represents the result of structured generation
type StructuredResult struct {
	Data  interface{} `json:"data"`            // Parsed structured data
	Raw   string      `json:"raw"`             // Raw JSON string
	Valid bool        `json:"valid"`           // Whether the response passed schema validation
	Usage *TokenUsage `json:"usage,omitempty"` // Token and prompt-cache usage reported by the provider
	Model string      `json:"model,omitempty"` // Model identifier that answered the call
}

// ToolCallCallback is called during streaming when tool calls are detected
type ToolCallCallback func(delta *GenerationResult) error

// ExecutedToolCall represents a tool call that has been executed
type ExecutedToolCall struct {
	ToolCall
	Result  interface{} `json:"result"`
	Elapsed string      `json:"elapsed"`
	Success bool        `json:"success"`
	Error   string      `json:"error,omitempty"`
}

// Graph types for domain layer

type GraphNode struct {
	ID         string                 `json:"id"`
	Content    string                 `json:"content,omitempty"`
	NodeType   string                 `json:"node_type,omitempty"`
	Properties map[string]interface{} `json:"properties,omitempty"`
	Vector     []float64              `json:"vector,omitempty"`
}

type GraphEdge struct {
	ID         string                 `json:"id"`
	FromNodeID string                 `json:"from_node_id"`
	ToNodeID   string                 `json:"to_node_id"`
	EdgeType   string                 `json:"edge_type,omitempty"`
	Weight     float64                `json:"weight"`
	Properties map[string]interface{} `json:"properties,omitempty"`
}

type HybridSearchResult struct {
	Chunk       *Chunk     `json:"chunk,omitempty"`
	Node        *GraphNode `json:"node,omitempty"`
	Score       float64    `json:"score"`
	VectorScore float64    `json:"vector_score"`
	GraphScore  float64    `json:"graph_score"`
}

type GraphStore interface {
	UpsertNode(ctx context.Context, node GraphNode) error
	UpsertEdge(ctx context.Context, edge GraphEdge) error
	HybridSearch(ctx context.Context, vector []float64, startNodeID string, topK int) ([]HybridSearchResult, error)
	InitGraphSchema(ctx context.Context) error
}

// Chat types for domain layer

type ChatSession struct {
	ID        string                 `json:"id"`
	Metadata  map[string]interface{} `json:"metadata,omitempty"`
	CreatedAt time.Time              `json:"created_at"`
	UpdatedAt time.Time              `json:"updated_at"`
}

type ChatMessage struct {
	ID        string                 `json:"id"`
	SessionID string                 `json:"session_id"`
	Role      string                 `json:"role"` // 'user', 'assistant', 'system'
	Content   string                 `json:"content"`
	Vector    []float64              `json:"vector,omitempty"`
	TaskID    string                 `json:"task_id,omitempty"`
	Metadata  map[string]interface{} `json:"metadata,omitempty"`
	CreatedAt time.Time              `json:"created_at"`
}

type ChatStore interface {
	CreateSession(ctx context.Context, session *ChatSession) error
	GetSession(ctx context.Context, id string) (*ChatSession, error)
	AddMessage(ctx context.Context, msg *ChatMessage) error
	GetSessionHistory(ctx context.Context, sessionID string, limit int) ([]*ChatMessage, error)
	SearchChatHistory(ctx context.Context, queryVec []float64, sessionID string, limit int) ([]*ChatMessage, error)
	InitChatSchema(ctx context.Context) error
}

type Chunker interface {
	Split(text string, options ChunkOptions) ([]string, error)
}

type ChunkOptions struct {
	Size    int
	Overlap int
	Method  string
}

type VectorStore interface {
	Store(ctx context.Context, chunks []Chunk) error
	Search(ctx context.Context, vector []float64, topK int) ([]Chunk, error)
	SearchWithFilters(ctx context.Context, vector []float64, topK int, filters map[string]interface{}) ([]Chunk, error)
	SearchWithReranker(ctx context.Context, vector []float64, queryText string, topK int, strategy string, boost float64) ([]Chunk, error)
	SearchWithDiversity(ctx context.Context, vector []float64, topK int, lambda float32) ([]Chunk, error)
	Delete(ctx context.Context, documentID string) error
	List(ctx context.Context) ([]Document, error)
	Reset(ctx context.Context) error
	GetGraphStore() GraphStore
	GetChatStore() ChatStore
}

type KeywordStore interface {
	Store(ctx context.Context, chunks []Chunk) error
	Search(ctx context.Context, query string, topK int) ([]Chunk, error)
	Delete(ctx context.Context, documentID string) error
	Reset(ctx context.Context) error
}

type DocumentStore interface {
	Store(ctx context.Context, doc Document) error
	Get(ctx context.Context, id string) (Document, error)
	List(ctx context.Context) ([]Document, error)
	Delete(ctx context.Context, id string) error
}

type Processor interface {
	Ingest(ctx context.Context, req IngestRequest) (IngestResponse, error)
	Query(ctx context.Context, req QueryRequest) (QueryResponse, error)
	ListDocuments(ctx context.Context) ([]Document, error)
	DeleteDocument(ctx context.Context, documentID string) error
}

// RAGProcessor is the interface for RAG processing services
type RAGProcessor interface {
	Processor
	QueryWithTools(ctx context.Context, req QueryRequest) (QueryResponse, error)
	StreamQuery(ctx context.Context, req QueryRequest, callback func(string)) error
	StreamQueryWithTools(ctx context.Context, req QueryRequest, callback func(string)) error
	ListDocuments(ctx context.Context) ([]Document, error)
	DeleteDocument(ctx context.Context, documentID string) error
	Reset(ctx context.Context) error
	GetToolRegistry() interface{}
	GetToolExecutor() interface{}
	RegisterMCPTools(mcpService interface{}) error
}
