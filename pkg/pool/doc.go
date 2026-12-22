// Package pool is the primary LLM client and provider-pool package for AgentGo.
//
// Most callers should construct a client here and pass it to
// [github.com/liliang-cn/agent-go/v3/pkg/agent.Builder.WithLLM]:
//
//   - [FromEnv]: auto-detect credentials from environment variables.
//   - [NewOpenAI], [NewDeepSeek], [NewAnthropic], [NewDashScope], [NewOllama]:
//     shorthand constructors for common providers.
//   - [NewClient]: any OpenAI-compatible (or native Anthropic) endpoint.
//   - [NewPool]: multi-provider load balancing, failover, and routing.
//
// Clients created by this package carry native web-search reporting, prompt
// cache metering, stall detection, reasoning-budget adaptation, and wire
// observability.
package pool
