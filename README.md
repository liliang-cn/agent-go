# AgentGo

[![CI](https://github.com/liliang-cn/agent-go/actions/workflows/ci.yml/badge.svg)](https://github.com/liliang-cn/agent-go/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/liliang-cn/agent-go/v3.svg)](https://pkg.go.dev/github.com/liliang-cn/agent-go/v3)
[![Go Report Card](https://goreportcard.com/badge/github.com/liliang-cn/agent-go/v3)](https://goreportcard.com/report/github.com/liliang-cn/agent-go/v3)
[![Release](https://img.shields.io/github/v/release/liliang-cn/agent-go)](https://github.com/liliang-cn/agent-go/releases)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

A Go library for running an agent loop: tools, memory, MCP, skills, sessions, checkpoints, lints, long runs. No CLI, no UI, no server — embed `pkg/agent` in your own program.

![Architecture](docs/architecture.png)

[中文文档](README_zh-CN.md)

## Install

```bash
go get github.com/liliang-cn/agent-go/v3
```

Go 1.25+.

## Use

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/liliang-cn/agent-go/v3/pkg/agent"
	"github.com/liliang-cn/agent-go/v3/pkg/pool"
)

type WeatherArgs struct {
	City string `json:"city" desc:"City name" required:"true"`
}

func main() {
	// Reads DEEPSEEK_API_KEY / OPENAI_API_KEY / ANTHROPIC_API_KEY / DASHSCOPE_API_KEY /
	// OLLAMA_MODEL / LLM_BASE_URL+LLM_MODEL. Or use pool.NewDeepSeek / NewOpenAI / NewOllama / NewClient.
	llm, err := pool.FromEnv()
	if err != nil {
		log.Fatal(err)
	}

	weather := agent.NewTool("get_weather", "Look up current weather",
		func(ctx context.Context, a *WeatherArgs) (any, error) {
			return map[string]any{"city": a.City, "temp_c": 22}, nil
		},
	).WithReadOnly(true)

	svc, err := agent.New("assistant").
		WithLLM(llm).
		WithInMemory(). // or WithHome(dir) for isolated on-disk state
		WithPrompt("You are a concise Go assistant.").
		WithTool(weather).
		Build()
	if err != nil {
		log.Fatal(err)
	}
	defer svc.Close()

	reply, err := svc.Ask(context.Background(), "What is the weather in Chengdu?")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(reply)
}
```

Without `WithLLM`, providers come from `AGENTGO_HOME/data/agentgo.db`.

| call | returns | use when |
| --- | --- | --- |
| `svc.Ask(ctx, q)` | `(string, error)` | one question, one answer |
| `svc.Chat(ctx, q)` | `*ExecutionResult` | multi-turn, session kept |
| `svc.StreamIter(ctx, q, opts...)` | `iter.Seq2[string, error]` | streamed text chunks with error propagation |
| `svc.Run(ctx, goal, opts...)` | `*ExecutionResult` | a goal, with tools and run options |
| `agent.RunTyped[T](ctx, svc, goal, opts...)` | `(T, error)` | typed structured JSON output decoded into `T` |
| `svc.RunStreamIter(ctx, goal, opts...)` / `RunStreamWithOptions` | `iter.Seq2[*Event, error]` / `<-chan *Event` | every runtime event |
| `svc.RunSegments(ctx, goal, LongRunConfig{...})` | `*LongRunResult` | one task across many runs |
| `svc.Steer(sessionID, msg)` / `SteerRun(runID, msg)` | `bool` | put a message into a run in flight; false when none is |
| `agent.NewStanding(svc, ...)` → `Add` / `Deliver` / `WakeNow` / `Status` | `*Standing` | an agent that is never finished: wakes on its own, on a schedule, on an event, or for a read-only scan |

Wiring memory, a knowledge graph, web search and plans into a host: [docs/getting-started.md](docs/getting-started.md). Runnable examples, one per feature: [`examples/`](examples/).

### Deterministic testing without an LLM

```go
llm := agenttest.Script(
	agenttest.CallTool("echo", map[string]any{"text": "hi"}),
	agenttest.Answer("done"),
)
svc := agenttest.NewService(t, llm, func(b *agent.Builder) {
	b.WithTool(agenttest.EchoTool())
})
res := agenttest.MustRun(t, svc, "say hi")
```

## Builder options

| option | what it adds |
| --- | --- |
| `WithLLM(gen)` / `WithConfig(cfg)` | the model, or a config that names providers |
| `WithHome(dir)` / `WithInMemory()` | isolated home directory (no `AGENTGO_HOME` env mutation), or zero-disk in-memory store |
| `WithPrompt(s)` / `WithSystemPrompt(s)` | the system prompt |
| `WithMemory(opts...)` / `WithGraphMemory()` / `WithMemoryService(svc)` | durable memory; `store_type` file, cortex, memoryflow, graphflow, cortex-remote, mcp-memory, mem0, qdrant, meilisearch, weaviate, surrealdb, or `RegisterMemoryStore` |
| `WithEmbedder(e)` / `WithRAG(opts...)` | document retrieval |
| `WithMCP(opts...)` / `WithSkills()` | tools from MCP servers; SKILL.md workflows |
| `WithTool(s)(agent.NewTool[T](...))` / `AddToolWithMetadata` | typed struct-based tools or raw schema tools; `ToolMetadata{ReadOnly, Destructive, OutputLimit, ...}` |
| `WithSubagents(specs...)` | a `task(agent_name, prompt)` tool |
| `WithCodeMode(mode, opts...)` | code mode: the model writes a program that builds something (a 3D scene, a layout), it runs in a sandbox, gets checked, and the model revises it; `svc.RunCode` returns the built JSON. See [docs/code-mode.md](docs/code-mode.md) |
| `WithSandbox(sb)` / `WithAutonomy(profile)` | where tools run; round budget |
| `WithPlanStore(ps)` / `WithTaskStore(ts)` / `WithRunMemory(rm)` | persistence for plans, tasks, run memory |
| `WithExtensions(...)` / `WithObserver(...)` / `WithObserverPayloads()` | seams: logging, pii, usage, bashguard, exec; ActivityLog, TraceWriter, OTel (OpenInference + GenAI semconv); the request each model call was sent and what it answered, opt-in |
| `WithPromptCache(...)` / `WithToolOutputLimit(n)` | prompt cache breakpoints; cap on one tool result |
| `WithMaxConcurrentRuns(n)` / `WithMaxRunsPerTenant(n)` / `WithBackgroundTasks(max)` | capacity |
| `WithDecisionEngine(e, conf)` / `WithTimezone(loc)` / `WithOptions(agent.Options{...})` | the rest |

## Run options

| option | effect |
| --- | --- |
| `WithMaxTurns(n)` / `WithMaxTokens(n)` / `WithTemperature(t)` / `WithThinking(bool)` | budget and sampling |
| `WithMaxBudgetTokens(n)` | optional token budget for the run (prompt + completion); `LongRunConfig.MaxTotalTokens` does the same for a whole task. 0 = no cap |
| `WithLLMRetries(n)` | retries on transient provider errors |
| `WithToolsDisabled()` / `WithToolAllowlist(names)` / `WithToolDenylist(names)` | the tool surface |
| `WithStructuredOutput(spec)` / `WithStructuredOutputType[T]()` | enforce a JSON shape |
| `WithRequiredDeliverables(...)` / `WithRequestedActions(...)` / `WithConstraintExtraction(bool)` | the delivery contract |
| `WithSessionID` / `WithTaskID` / `WithRunID` / `WithParentTaskID` / `WithPlanKey` / `WithTenant` | identity, lineage, owner |
| `WithModel(model, provider...)` | which model answers this run |
| `WithMemoryUser(id)` / `WithoutMemoryAutoStore()` | whose memory; skip the automatic write |
| `WithResumeMessages(msgs)` / `WithPriorToolCalls(names)` | continue from history |
| `WithInputImages(paths...)` / `WithInputAudio` / `WithInputFiles` / `WithInputParts(...)` | multimodal input |
| `WithAutoCompaction(threshold, keep)` / `WithCompactionClipping(n)` / `WithoutAutoCompaction()` | compaction |
| `WithDebug(bool)` | verbose logging for one run |

## Providers

Any OpenAI-compatible endpoint: OpenAI, DeepSeek, Ollama, vLLM, DashScope/Qwen, gateways.

```go
llm, err := pool.NewPool(pool.PoolConfig{
	Enabled:  true,
	Strategy: pool.StrategyRoundRobin,
	Providers: []pool.Provider{{
		Name:            "deepseek",
		BaseURL:         "https://api.deepseek.com/v1",
		Key:             os.Getenv("DEEPSEEK_API_KEY"),
		ModelName:       "deepseek-v4-flash",
		NativeWebSearch: "none", // none | openai | dashscope | google_search | anthropic
	}},
})
```

`pool.NewPool` load-balances across providers. The framework reports tokens, not money: `ExecutionResult.Usage` carries prompt, completion and cached tokens, and a host that wants a cost figure multiplies them by its own rates.

## Storage

```text
~/.agentgo/                  # AGENTGO_HOME
├── data/agentgo.db          # config, providers, sessions, tasks, checkpoints, plans
├── data/cortex.db           # optional memory / vector / graph
├── data/memories/           # file memory
├── skills/                  # SKILL.md
└── workspace/               # agent working directory
```

## Packages

```text
pkg/agent         agent, loop, tools, context, hooks/lints, sessions, checkpoints, long runs
pkg/agenttest     deterministic ScriptedLLM and test helpers for agents & tools
pkg/domain        shared types and interfaces
pkg/providers     OpenAI-compatible providers, LLMPool
pkg/pool          provider pool, token counting, context windows, native web search
pkg/memory        memory service, BaseStore, memorystoretest
pkg/store         SQLite storage, memory store plugins
pkg/cortexbridge  CortexDB tools, RunMemory, WorkflowRunner, ExecutionObserver
pkg/mcp           MCP client and servers
pkg/skills        skill loading and ranking
pkg/rag           document retrieval
pkg/sandbox       local / Docker sandboxes
pkg/scheduler     scheduling with per-execution cancellation
pkg/extensions    logging, pii, usage, bashguard, exec
pkg/extensiontest test an extension through the real loop
pkg/otelobserver  Observer → OpenTelemetry
pkg/timeaware     relative time in stored text
pkg/decision      cheap closed-question engine
pkg/codemode      sandboxed build programs, validation reports, the revise loop; codemode/scene is a 3D scene builder
eval/             behavioural eval harness
examples/         runnable examples
```

## Development

```bash
make check          # fmt + vet + test
go test -race ./pkg/agent/...
make eval           # scripted model, CI-safe
make eval-live      # real provider
```

`CLAUDE.md` records the architecture decisions.

## License

MIT
