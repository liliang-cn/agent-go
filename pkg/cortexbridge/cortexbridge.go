// Package cortexbridge exposes a CortexDB knowledge-graph / RAG / memory
// database as AgentGo tools, so an agent's LLM can persist and query it via
// function-calling.
//
// CortexDB (github.com/liliang-cn/cortexdb) is a pure-Go, single-file AI memory
// and knowledge-graph library. It ships an in-process toolbox (db.GraphRAGTools)
// whose definitions and dispatch this package adapts onto an *agent.Service.
//
// AgentGo and CortexDB both use the pure-Go modernc.org/sqlite driver, each
// with its own database file. They are independent and do not conflict — open
// the CortexDB handle yourself and pass it in.
//
// Basic use:
//
//	cortex, _ := cortexdb.Open(cortexdb.DefaultConfig("cortex.db"))
//	defer cortex.Close()
//
//	svc, _ := agent.New("kg-assistant").Build()
//	defer svc.Close()
//
//	cortexbridge.Register(svc, cortex) // expose the whole toolbox
//
// To expose only some tools, pass options:
//
//	cortexbridge.Register(svc, cortex, cortexbridge.WithAllow(
//	    "knowledge_graph_upsert", "knowledge_graph_query", "knowledge_graph_find",
//	))
package cortexbridge

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/liliang-cn/agent-go/v3/pkg/agent"
	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

// ReadOnlyTools lists the CortexDB GraphRAG tools that never mutate state.
// Tools in this set are registered ReadOnly + ConcurrencySafe so the AgentGo
// runtime may batch them and skip permission prompts.
var ReadOnlyTools = map[string]bool{
	"search_text": true, "search_chunks_by_entities": true, "search_graphrag_lexical": true,
	"expand_graph": true, "get_nodes": true, "get_chunks": true, "build_context": true,
	"knowledge_get": true, "knowledge_search": true,
	"memory_get": true, "memory_search": true,
	"knowledge_graph_find": true, "knowledge_graph_query": true, "knowledge_graph_export": true,
	"knowledge_graph_namespace_list":      true,
	"knowledge_graph_infer_summary":       true,
	"knowledge_graph_infer_explain":       true,
	"knowledge_graph_infer_explain_match": true,
	"knowledge_graph_shacl_validate":      true,
	"knowledge_memory_recall":             true,
	"knowledge_memory_build_context_pack": true,
	// importflow / connector read-only tools (introspect / plan / unmask).
	"importflow_plan":      true,
	"connector_introspect": true,
	"connector_plan":       true,
	"connector_unmask":     true,
	// ontology read side: inspect schema, compare versions, resolve object
	// sets, list available actions.
	"ontology_get": true, "ontology_list": true, "ontology_diff": true,
	"ontology_action_list": true, "object_set_resolve": true,
	// dual-graph read side: verification, bounded graph discovery, capability
	// projection, starter templates, and workflow inspection.
	"verify_claims": true, "check_against_sources": true,
	"find_nodes": true, "search_paths": true, "graph_history": true,
	"graph_schema": true, "graph_statistics": true, "graph_health": true,
	"capability_discover": true, "capability_plan_chain": true, "capability_suggest_composites": true,
	"skill_discover": true, "dual_graph_template_list": true,
	"workflow_list": true, "workflow_get": true, "workflow_definition_get": true,
	"workflow_observations": true, "workflow_tools_list": true, "workflow_policies_list": true,
	"execution_cost_stats": true,
	"eval_list": true, "experience_recall": true, "evolution_metrics": true,
	"execution_audit": true,
}

// DestructiveTools lists the delete-style / data-writing CortexDB tools. They
// are registered Destructive so the runtime can treat them carefully
// (permission prompts).
var DestructiveTools = map[string]bool{
	"knowledge_delete": true, "memory_delete": true, "knowledge_graph_delete": true,
	// importflow / connector tools that write data into RAG+KG.
	"importflow_run": true, "connector_run": true,
	// ontology write side: ontology_save overwrites the active schema that
	// validates every graph write (ontology_diff exists because saves can be
	// breaking), ontology_action_apply mutates data through action rules.
	"ontology_save": true, "ontology_delete": true, "ontology_action_apply": true,
}

// Toolbox is the in-process tool surface CortexDB packages expose
// (db.GraphRAGTools(), importflow.NewToolbox(...), connector.NewToolbox(...)).
// Declaring it as an interface keeps registration testable with a fake.
type Toolbox interface {
	Definitions() []cortexdb.ToolDefinition
	Call(ctx context.Context, name string, input json.RawMessage) (any, error)
}

// toolSink is the slice of *agent.Service this package writes to. *agent.Service
// satisfies it; tests pass a fake to verify filtering/naming without an LLM.
type toolSink interface {
	AddToolWithMetadata(name, description string, parameters map[string]interface{},
		handler func(context.Context, map[string]interface{}) (interface{}, error), metadata agent.ToolMetadata)
}

// Option configures Register.
type Option func(*config)

type config struct {
	allow       map[string]bool // nil => expose all
	deny        map[string]bool
	prefix      string
	argDefaults map[string]interface{}
	memoryTools bool // register MemoryTools even beside agent-go memory
}

// memoryHost is what a sink may report about its own memory. *agent.Service
// implements it; a sink that does not is treated as having no memory.
type memoryHost interface {
	HasMemory() bool
	MemoryUserID(ctx context.Context) string
}

// toolHost reports tools already registered, so a CortexDB tool never
// silently replaces one of the host's.
type toolHost interface {
	HasTool(name string) bool
}

// serviceSink adapts *agent.Service to the sink interfaces.
type serviceSink struct{ *agent.Service }

func (s serviceSink) HasTool(name string) bool {
	reg := s.GetToolRegistry()
	return reg != nil && reg.Has(name)
}

// MemoryTools are CortexDB's own memory tools. A service whose memory is
// agent-go's (WithMemory, the file / cortex / cortex-remote backends) already
// has memory_save / memory_recall / memory_update / memory_delete, which
// reconcile, scope themselves and write to the configured backend. Registering
// these too gives the model a second, same-named path that does none of that —
// measured in superai: an explicit save skipped reconciliation, failed with
// "user_id is required for user scope" when the model picked a user scope,
// and wrote to the local file even with a shared brain configured.
//
// So Register leaves them out whenever the service has memory of its own.
// WithCortexMemoryTools puts them back; a service without memory gets them,
// since then they are the only memory the agent has.
var MemoryTools = []string{
	"memory_save", "memory_search", "memory_get", "memory_update", "memory_delete", "memory_list_all",
}

// WithArgDefaults fills arguments a call leaves out, for tools whose input
// schema declares them. Only absent or empty-string values are filled; a value
// the model supplied is never overwritten, and a tool that does not declare the
// argument never receives it.
//
// user_id needs no option in the usual case: Register fills it from the run's
// memory user scope (Service.MemoryUserID — the session's, else
// SetMemoryScope's), per call, so two users on one service stay apart. A
// default given here wins over that.
func WithArgDefaults(defaults map[string]interface{}) Option {
	return func(c *config) {
		if c.argDefaults == nil {
			c.argDefaults = make(map[string]interface{}, len(defaults))
		}
		for k, v := range defaults {
			c.argDefaults[k] = v
		}
	}
}

// WithCortexMemoryTools registers MemoryTools even on a service that has
// agent-go memory. Names agent-go already uses are still skipped (see
// Register); give a prefix with WithNamePrefix to keep both.
func WithCortexMemoryTools() Option {
	return func(c *config) { c.memoryTools = true }
}

func declares(schema map[string]interface{}, arg string) bool {
	props, _ := schema["properties"].(map[string]interface{})
	_, ok := props[arg]
	return ok
}

// declaredDefaults is the subset of defaults this tool's schema declares.
func declaredDefaults(schema map[string]interface{}, defaults map[string]interface{}) map[string]interface{} {
	if len(defaults) == 0 {
		return nil
	}
	out := map[string]interface{}{}
	for k, v := range defaults {
		if declares(schema, k) {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// WithAllow restricts registration to the named tools (whitelist). Calling it
// more than once unions the names.
func WithAllow(names ...string) Option {
	return func(c *config) {
		if c.allow == nil {
			c.allow = make(map[string]bool, len(names))
		}
		for _, n := range names {
			c.allow[n] = true
		}
	}
}

// WithDeny excludes the named tools (blacklist), applied after any allow-list.
func WithDeny(names ...string) Option {
	return func(c *config) {
		if c.deny == nil {
			c.deny = make(map[string]bool, len(names))
		}
		for _, n := range names {
			c.deny[n] = true
		}
	}
}

// WithNamePrefix prepends a prefix to every registered tool name (e.g. "kg_"),
// useful to avoid collisions with the agent's other tools. The original name is
// still used when dispatching to CortexDB.
func WithNamePrefix(prefix string) Option {
	return func(c *config) { c.prefix = prefix }
}

// Register adapts a CortexDB database's GraphRAG/KG/memory toolbox onto the
// AgentGo service and returns the tool names it registered (with prefix
// applied). Passing a nil svc or db returns an error.
//
// Three defaults keep one agent from having two answers to one question:
//   - MemoryTools are left out when the service has memory of its own
//     (WithCortexMemoryTools overrides);
//   - a tool whose final name the service already has is skipped, never
//     replaced — the host's tool wins;
//   - user_id is filled from the run's memory user scope when a call omits it.
func Register(svc *agent.Service, db *cortexdb.DB, opts ...Option) ([]string, error) {
	if svc == nil {
		return nil, fmt.Errorf("cortexbridge: nil agent service")
	}
	if db == nil {
		return nil, fmt.Errorf("cortexbridge: nil cortexdb handle")
	}
	return register(serviceSink{svc}, db.GraphRAGTools(), opts...)
}

// RegisterToolbox adapts any CortexDB in-process Toolbox (GraphRAG, importflow,
// connector, ...) onto the AgentGo service. It's the generic registrar used by
// the importflow/connector bridges; metadata (read-only vs destructive) is
// resolved from ReadOnlyTools/DestructiveTools by tool name.
func RegisterToolbox(svc *agent.Service, tb Toolbox, opts ...Option) ([]string, error) {
	if svc == nil {
		return nil, fmt.Errorf("cortexbridge: nil agent service")
	}
	if tb == nil {
		return nil, fmt.Errorf("cortexbridge: nil toolbox")
	}
	return register(serviceSink{svc}, tb, opts...)
}

// register is the testable core that works against the toolbox + sink interfaces.
func register(svc toolSink, tb Toolbox, opts ...Option) ([]string, error) {
	cfg := &config{}
	for _, opt := range opts {
		opt(cfg)
	}

	mem, _ := svc.(memoryHost)
	hostTools, _ := svc.(toolHost)
	dropMemory := !cfg.memoryTools && mem != nil && mem.HasMemory()
	isMemoryTool := make(map[string]bool, len(MemoryTools))
	for _, n := range MemoryTools {
		isMemoryTool[n] = true
	}

	var registered []string
	for _, def := range tb.Definitions() {
		name := def.Name // capture for the closure
		if cfg.allow != nil && !cfg.allow[name] {
			continue
		}
		if cfg.deny[name] {
			continue
		}
		if dropMemory && isMemoryTool[name] {
			continue
		}
		toolName := cfg.prefix + name
		if hostTools != nil && hostTools.HasTool(toolName) {
			continue
		}

		ro := ReadOnlyTools[name]
		meta := agent.ToolMetadata{
			ReadOnly:          ro,
			ConcurrencySafe:   ro,
			Destructive:       DestructiveTools[name] || def.Destructive,
			InterruptBehavior: agent.InterruptBehaviorCancel,
		}
		fill := declaredDefaults(def.InputSchema, cfg.argDefaults)
		scopedUser := mem != nil && declares(def.InputSchema, "user_id")
		handler := func(ctx context.Context, args map[string]interface{}) (interface{}, error) {
			if len(fill) > 0 || scopedUser {
				merged := make(map[string]interface{}, len(args)+len(fill)+1)
				for k, v := range args {
					merged[k] = v
				}
				for k, v := range fill {
					if absent(merged, k) {
						merged[k] = v
					}
				}
				if scopedUser && absent(merged, "user_id") {
					if id := mem.MemoryUserID(ctx); id != "" {
						merged["user_id"] = id
					}
				}
				args = merged
			}
			raw, err := json.Marshal(args)
			if err != nil {
				return nil, fmt.Errorf("cortexbridge: marshal args for %s: %w", name, err)
			}
			return tb.Call(ctx, name, json.RawMessage(raw))
		}

		svc.AddToolWithMetadata(toolName, def.Description, def.InputSchema, handler, meta)
		registered = append(registered, toolName)
	}
	return registered, nil
}

func absent(args map[string]interface{}, key string) bool {
	cur, ok := args[key]
	return !ok || cur == nil || cur == ""
}
