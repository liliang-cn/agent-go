// Package agent is the core AgentGo library for running an LLM agent loop with
// typed tools, durable sessions, memory, MCP servers, skills, checkpoints,
// structured output, output lints, and long-running segmented tasks.
//
// # Quick Start
//
// Build a Service with a model from [github.com/liliang-cn/agent-go/v3/pkg/pool]
// (or load providers from AGENTGO_HOME/data/agentgo.db):
//
//	llm, err := pool.FromEnv()
//	if err != nil {
//		log.Fatal(err)
//	}
//	svc, err := agent.New("assistant").
//		WithLLM(llm).
//		WithInMemory().
//		WithPrompt("You are a concise Go assistant.").
//		Build()
//	if err != nil {
//		log.Fatal(err)
//	}
//	defer svc.Close()
//
//	reply, err := svc.Ask(ctx, "What is AgentGo?")
//
// # Typed Tools
//
// Use [NewTool] to derive a JSON Schema from a Go struct and receive decoded
// parameters directly:
//
//	type WeatherArgs struct {
//		City string `json:"city" desc:"City name" required:"true"`
//	}
//	weatherTool := agent.NewTool("get_weather", "Look up current weather",
//		func(ctx context.Context, a *WeatherArgs) (any, error) {
//			return map[string]any{"city": a.City, "temp_c": 22}, nil
//		},
//	).WithReadOnly(true)
//
// # Execution Surfaces
//
//   - [Service.Ask]: single-turn string reply.
//   - [Service.Chat]: multi-turn conversation keeping session state.
//   - [Service.Run]: full run with [RunOption] controls and [ExecutionResult].
//   - [RunTyped]: typed structured JSON output decoded directly into a Go struct.
//   - [Service.StreamIter] / [Service.RunStreamIter]: Go range-over-func streaming with error propagation.
//   - [Service.RunSegments] / [Service.RunSegmentsStream]: multi-segment long runs with durable plans and checkpoints.
//
// # Testing
//
// Use [github.com/liliang-cn/agent-go/v3/pkg/agenttest] to run agents and tools
// against a deterministic scripted LLM without network calls.
package agent
