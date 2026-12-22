// Package providers implements low-level LLM/embedder provider wrappers,
// error classification, circuit breakers, and pool primitives.
//
// For constructing an LLM client to pass into [github.com/liliang-cn/agent-go/v3/pkg/agent.Builder.WithLLM],
// prefer [github.com/liliang-cn/agent-go/v3/pkg/pool] ([pool.FromEnv],
// [pool.NewClient], [pool.NewPool]), which adds native web-search handling,
// cache metering, stall recovery, and wire tracing.
package providers
