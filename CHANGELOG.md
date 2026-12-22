# Changelog

## [3.90.0] - 2026-12-22

### Added

- **Isolated & In-Memory Agent Construction**: Added `Builder.WithHome(dir)` (`config.LoadFromHome`) for process-safe home directory isolation without mutating `AGENTGO_HOME`, and `Builder.WithInMemory()` (`config.NewInMemory` + SQLite `:memory:`) for zero-disk ephemeral agents and parallel tests.
- **Provider Shorthands & Env Auto-Detection**: Added `pool.FromEnv()` and shorthand constructors (`pool.NewOpenAI`, `pool.NewDeepSeek`, `pool.NewAnthropic`, `pool.NewDashScope`, `pool.NewOllama`), plus package docs clarifying `pkg/pool`, `pkg/providers`, and `pkg/llm`.
- **Error-Safe Streaming Iterators**: Added Go range-over-func `Service.StreamIter` (`iter.Seq2[string, error]`) and `Service.RunStreamIter` (`iter.Seq2[*Event, error]`) with clean cancellation on early loop exit and full error propagation.
- **First-Class Testing Package (`pkg/agenttest`)**: Added deterministic `ScriptedLLM` (`Script`, `Answer`, `CallTool`, `CallTools`, `Fail`, `Rounds`, `LastMessages`, `ToolNames`), `NewService`, `MustRun`, and `EchoTool` for zero-network unit testing of agents and tools.
- **Package Documentation & `RAGOption` Alias**: Added `pkg/agent/doc.go` (detaching internal file headers from package godoc), added `RAGOption` as an alias for deprecated `AgentGoption`, and refreshed `README.md`, `README_zh-CN.md`, `docs/getting-started.md`, `AGENTS.md`, `examples/quickstart`, and `examples/integration`.

### Fixed

- `Builder.WithModelRoutes` now resolves during `Build()`, eliminating silent no-op behavior when called before `WithDecisionEngine`.
- `Builder.build()` now routes internal build diagnostics through `slog` (`WithLogger`) instead of stdlib `log.Printf`, and skips global pool initialization when `WithLLM` is supplied and no embedder is needed.
- Removed unused `tool github.com/air-verse/air` from `go.mod` and tidied transitive dependencies.

## [3.87.0] - 2026-12-11

### Added

- **Workflow Prompt Caching**: `cortexbridge.WithWorkflowSystemPrompt` prepends a shared, byte-stable system message (`domain.GenerationOptions.SystemPrompt`, wired in both `pkg/providers/openai.go` and `pkg/pool/client.go`) across workflow nodes, and `nodePrompt` now appends rework feedback *after* `Input:` so rework attempts preserve the entire KV/prompt-cache prefix.
- **Structured Token & Cache Usage**: `domain.StructuredResult` now carries `Usage *domain.TokenUsage` (including DeepSeek `prompt_cache_hit_tokens` / `cached_tokens`) and `Model string`, flowing automatically into `WorkflowReportRequest.Tokens` and `WorkflowToolCallEnd.Tokens`.
- **OpenTelemetry Tracing & Traceparent Propagation**: `cortexbridge.WithWorkflowTracer` emits hierarchical `workflow.run`, `workflow.node`, `workflow.llm`, and `workflow.tool` spans with `gen_ai.*` usage/cache attributes and propagates W3C `traceparent` into CortexDB via `observability.WithTraceparent`.
- **Approval Gate Audit Ledger**: `WorkflowRunner` records every `RequiresApproval` decision (`approved` or `denied`) into CortexDB's immutable decision ledger (`db.RecordDecision`, `kind="approval"`, `subject="capability:<tool>"`) alongside an OTel `workflow.approval` span event.

## [3.86.1] - 2026-12-11

### Fixed

- `cortexbridge.WorkflowRunner` now strips `null` values for optional non-nullable properties returned under `StrictJSONSchema` (e.g. DeepSeek/OpenAI strict structured output returning `"runbook_id": null` for omitted optional fields) before submitting outputs to CortexDB's JSON Schema validator.

## [3.86.0] - 2026-12-11

### Added

- `cortexbridge.WorkflowRunner` runs a workflow graph held in CortexDB's
  workflow store: N workers claim ready nodes, make their calls and report.
  A reasoning node asks the model for its output schema, and under the
  replanning policy may return a patch to the nodes not yet started; a
  decision node is offered only its declared branches, as an enum; a
  validation node returns a verdict (or runs zero-LLM deterministic
  vertical-graph checks when `AutoValidate` is enabled); an execution node
  calls its one tool between `StartWorkflowToolCall` and
  `EndWorkflowToolCall`, or through the store for CortexDB's own graph_write
  tools. `WithWorkflowNode` replaces the default for one node. Example:
  `examples/workflow-graph`.
- `cortexbridge.WithWorkflowApproval` and `cortexbridge.ErrApprovalRequired`
  gate execution of registered workflow tools declaring `RequiresApproval`
  (fail-closed when unset), and `WorkflowRunner.InstallTemplate` installs
  CortexDB's built-in Dual-Graph starter templates (`incident_triage`,
  `verified_research`, `change_impact`) (#6).
- `cortexbridge.ExecutionObserver` writes an agent's runs into CortexDB's
  execution graph as they happen: model turns as LLMCall steps, tool calls as
  ToolCall steps, sub-agents as SubAgent steps, joined in the order outputs
  were consumed.
- Upgraded `github.com/liliang-cn/cortexdb/v2` to `v2.181.1` and classified
  the Dual-Graph read-only tools (`capability_discover`,
  `dual_graph_template_list`, `verify_claims`, `check_against_sources`,
  `find_nodes`, `search_paths`, `graph_history`, and read-only `workflow_*`
  tools) as `ReadOnly` and `ConcurrencySafe`.

### Fixed

- `OpenAILLMProvider.GenerateStructured` now decodes replies into a fresh Go
  value when callers pass a JSON Schema `map[string]any` instead of a Go
  struct pointer, preventing false `Valid=false` results on OpenAI-compatible
  endpoints including Ollama (#6).

## [3.85.0] - 2026-11-27

### Added

- `CortexRemoteMemoryStore` implements `domain.KnowledgeGraphRecaller`
  through the brain's `knowledge_memory_recall`: its memories, its knowledge
  and, with the brain's embedder, a walk of the entity graph from what the
  vector search found (#2). Memory injection on a store that embeds on its
  own side uses that recall, so knowledge hits reach the prompt; memories
  and knowledge are interleaved by the brain's ranks.

## [3.84.2] - 2026-11-23

### Fixed

- `TestSlotIsClaimedBeforeTheRun` failed every evening between 19:00 and
  20:00 local time: it required the claimed slot to be more than an hour past
  the old one, and the test schedule is 20:00 daily. It now checks that the
  next run is in the future. Test-only; no library change.

## [3.84.1] - 2026-11-23

### Fixed

- `make test` failed in `examples/extensions-thirdparty`, whose `go.mod` still
  pinned dependencies older than the root module's, so CI and the release
  workflow had been red since before 3.84.0 and 3.84.0 has no release. The
  module is tidied.

## [3.84.0] - 2026-11-23

### Added

- The trace says why a run did what it did, not only what it did. Three new
  records, each written on every path including the empty one:
  - `decision_engine` lines: every decision-engine consultation (gate, engine,
    label, confidence, floor, whether it was acted on and saved a call, error),
    including the answers that were ignored. A gate that never clears its
    floor is latency and nothing else, and only those lines show it.
  - `run_constraints` decision: the constraints a run ended up with and where
    they came from (`model_extracted`, `caller_declared`, `extraction_disabled`,
    `decision_gate_skipped`, `extraction_failed` with the cause). When a
    delivery lint blocks a run, the trace now names the deliverable it read
    into the goal. The goal itself is not recorded.
  - `inject_memories` decision: which memory ids reached the prompt, with
    score and scope, the scope chain the query could read, and how many
    candidates the scope filter and the cap dropped. Ids only, never content.
- `GenerationOptions.Reasoning` lets a structured call keep reasoning on.

### Fixed

- Constraint extraction never worked on a model that thinks before it
  answers. qwen3.5 on Ollama spent the whole token budget reasoning, returned
  `finish_reason: length` with no content, and the larger re-ask ran past the
  20s cap — 12 runs of 12 — so every run went on with no constraints and the
  delivery lints never fired. The `run_constraints` line above is what showed
  it. Structured calls now turn reasoning off from the first request, in both
  `pkg/pool` and `pkg/providers`, sending `reasoning_effort: "none"` beside
  `thinking: {"type": "disabled"}` (Ollama ignores the second and honours only
  the first). An upstream that refuses either field is asked again without
  it, once, and not sent it again (`retry_without_reasoning_off` on the
  trace). Measured: 1–3.5s per extraction instead of a timeout. Memory
  extraction and the timeaware resolver keep reasoning on: both run in the
  background, and extraction without it has misfiled what was said.
- `docs/trace-schema.md` lists every runtime decision the code writes;
  `untried_block`, `offer_installables`, `lint_rejected` and
  `deliverable_check` were missing.

## [3.80.3] - 2026-11-07

### Fixed

- A model told it could not read a calendar whose tools it was holding. When some
  tools of a family were in the schema and the rest deferred, the tool index listed
  the family as "mcp_noted_* (65 tools)" under tools that cannot be called yet, so
  the model searched for tools it already had; with a second search in the same
  batch refused, it gave up. The family line now says how many of its tools are
  already in the schema and to call those directly, and the refused-search message
  points at the schema before offering `task_blocked`.

## [3.80.2] - 2026-11-07

### Fixed

- A model without server-side tool search (OpenAI models, for example through a
  gateway serving a Codex account) could never load a deferred tool. Its calls to
  `tool_search_tool_regex` and `tool_search_tool_bm25` were "repaired" to the
  closest registered name, `tool_output_read`, and failed on that tool's
  arguments. The search names now reach dispatch unchanged.

## [3.80.1] - 2026-11-07

### Fixed

- Structured output against OpenAI models (for example through a gateway serving a
  Codex account) failed with `invalid_json_schema`: strict mode needs every object
  closed with `additionalProperties: false` and every property listed in `required`.
  The schema is now normalized just before it is sent, on a copy: optional
  properties become nullable, and a null answer decodes to the Go zero value.
  Gemini models accept the same schema.

## [3.80.0] - 2026-11-03

### Added

- Code mode. An agent can now build things by writing a program instead of writing
  the result out: `agent.New(...).WithCodeMode(scene.Scene3D())` gives the model a
  tool that runs its JavaScript in a sandbox, checks what it built and returns a
  short report (errors with line numbers, sizes, counts, overlaps). The model
  fixes the program and runs it again, up to a set number of attempts, and
  `svc.RunCode(ctx, goal)` returns the best result as JSON rather than code in the
  answer. The sandbox has no file system, network or timers, and stops endless
  loops. `pkg/codemode/scene` is the first builder (boxes, cylinders, spheres,
  groups, materials, rendered with three.js in the browser); applications can
  plug in their own. `codemode.Run` runs a program without a model. See
  `docs/code-mode.md` and `examples/code-mode-scene`.
