# AGENTS.md

Repository guidance for AI coding agents working in this tree.

## Project Identity

AgentGo (`github.com/liliang-cn/agent-go/v3`) is a **Go library** for running an LLM agent loop with local-first durability: tools, memory, MCP, skills, sessions, checkpoints, output lints, structured output, code mode, and long-running segmented tasks.

The architectural center is `pkg/agent`.

Do not frame this repository as a CLI application, a UI application, a RAG-only library, or a provider wrapper. Embed `pkg/agent` in host programs.

## Architecture Priority

When reasoning about a change, follow this order:

1. `pkg/agent` defines the core agent runtime, builder, execution loop, tool registry, context assembly, hooks/output lints, sessions, checkpoints, plans, task memory, standing agents, and segmented long runs.
2. `pkg/pool` is the primary LLM client and provider-pool layer (`pool.FromEnv`, `pool.NewOpenAI`/`NewDeepSeek`/`NewAnthropic`/`NewDashScope`/`NewOllama`, `pool.NewClient`, `pool.NewPool`, model context windows, native web search, prompt caching, wire tracing).
3. `pkg/*` capability modules extend that core (`memory`, `mcp`, `skills`, `rag`, `sandbox`, `scheduler`, `cortexbridge`, `codemode`, `extensions`, `otelobserver`, `decision`, `plugin`, `timeaware`, `trace`, `worktree`).
4. `pkg/store`, `pkg/config`, `pkg/domain`, `pkg/log`, `pkg/cache`, `pkg/prompt`, `pkg/resource`, `pkg/task` provide infrastructure.
5. `examples/`, `eval/`, and `cmd/agentgo-trace` validate and adapt the framework.

## Core Concepts

- `Service` & `Builder` (`pkg/agent`): chainable configuration (`agent.New(name)...Build()`) supporting `WithLLM`, `WithHome(dir)`, `WithInMemory()`, typed tools (`agent.NewTool[T]`), `Ask`/`Chat`/`Run`/`RunTyped[T]`/`StreamIter`/`RunStreamIter`/`RunSegments`.
- `Session`: UUID-based conversation boundary. Keep user identity (`WithMemoryUser`) separate from session identity.
- `PlanStore`, `TaskStore`, `CheckpointSink`: durable coordination and episodic recovery layers backed by SQLite in `agentgo.db` (or `:memory:` when `WithInMemory()` is set).
- `Extension` & `Observer`: composable seams around model turns, tool execution, and lifecycle events (`pkg/extensions`, `pkg/otelobserver`).
- `CortexBridge` (`pkg/cortexbridge`): CortexDB knowledge-graph tools, `RunMemory`, `WorkflowRunner`, and `ExecutionObserver`.

## Testing & Verification

Use the Makefile for validation:

```bash
make check          # runs go test ./... + examples/extensions-thirdparty + go fmt + go vet
make test           # runs root + third-party example tests
go test -race ./pkg/agent/...
make eval           # deterministic behavioral eval harness (CI-safe)
```

For unit tests of agents and tools, prefer `pkg/agenttest` (`agenttest.Script`, `agenttest.NewService`, `agenttest.MustRun`) or `Builder.WithInMemory()` / `Builder.WithHome(t.TempDir())` so tests never touch `~/.agentgo` or mutate `AGENTGO_HOME`.

## Change Guidance

- Read nearby code and `CLAUDE.md` before introducing new patterns.
- Keep public v3 APIs backward compatible.
- Keep framework packages free of terminal/UI assumptions and prefer `slog` (`pkg/log` or `Builder.WithLogger`) over stdlib `log.Printf`.
- Add focused tests alongside every behavioral change, and run `make check` before finishing.
- Never add `Co-authored-by` trailers to commits.
