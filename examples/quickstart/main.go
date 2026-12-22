// Package main demonstrates the simplest way to get started with AgentGo.
//
// One agent, one loop. Set any provider credential in your environment
// (DEEPSEEK_API_KEY, OPENAI_API_KEY, ANTHROPIC_API_KEY, DASHSCOPE_API_KEY,
// OLLAMA_MODEL, or LLM_BASE_URL+LLM_MODEL), or configure a provider in
// AGENTGO_HOME/data/agentgo.db.
//
// Usage:
//
//	OPENAI_API_KEY=... go run ./examples/quickstart
//	DEEPSEEK_API_KEY=... go run ./examples/quickstart
//	OLLAMA_MODEL=qwen3:8b go run ./examples/quickstart
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/liliang-cn/agent-go/v3/pkg/agent"
	"github.com/liliang-cn/agent-go/v3/pkg/pool"
)

type addArgs struct {
	A int `json:"a" desc:"First integer" required:"true"`
	B int `json:"b" desc:"Second integer" required:"true"`
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	fmt.Println("=== AgentGo Quickstart ===")
	fmt.Println()

	// Build an ephemeral, in-memory agent with one typed tool.
	b := agent.New("quickstart").
		WithInMemory().
		WithPrompt("You are a concise Go assistant.").
		WithTool(agent.NewTool("add", "Add two integers",
			func(_ context.Context, args *addArgs) (any, error) {
				return args.A + args.B, nil
			},
		).WithReadOnly(true))

	// Auto-detect an LLM from environment variables; fall back to agentgo.db
	// when none are set.
	if llm, err := pool.FromEnv(); err == nil {
		b.WithLLM(llm)
	}

	svc, err := b.Build()
	if err != nil {
		log.Fatalf("Failed to create agent (set DEEPSEEK_API_KEY / OPENAI_API_KEY / OLLAMA_MODEL, or configure agentgo.db): %v", err)
	}
	defer svc.Close()

	// 1. Ask() — single question, plain string reply.
	fmt.Println("Q: What is 19 + 23? Use the add tool.")
	reply, err := svc.Ask(ctx, "What is 19 + 23? Use the add tool.")
	if err != nil {
		log.Fatalf("Ask failed: %v", err)
	}
	fmt.Printf("A: %s\n\n", reply)

	// 2. Chat() — multi-turn conversation keeping session state.
	fmt.Println("Q: Remember that my favorite language is Go.")
	if _, err := svc.Chat(ctx, "Remember that my favorite language is Go."); err != nil {
		log.Fatalf("Chat failed: %v", err)
	}
	res, err := svc.Chat(ctx, "What is my favorite language? Answer in one word.")
	if err != nil {
		log.Fatalf("Chat failed: %v", err)
	}
	fmt.Printf("A: %s\n\n", res.Text())

	// 3. StreamIter() — token streaming with error propagation.
	fmt.Println("Q: Count from 1 to 5 (streamed):")
	fmt.Print("A: ")
	for chunk, err := range svc.StreamIter(ctx, "Count from 1 to 5, one number per line.") {
		if err != nil {
			log.Fatalf("\nStreamIter failed: %v", err)
		}
		fmt.Print(chunk)
	}
	fmt.Print("\n\n")

	// 4. RunStreamIter() — full runtime event visibility.
	fmt.Println("Q: Add 7 and 8 with the add tool:")
	for evt, err := range svc.RunStreamIter(ctx, "Add 7 and 8 using the add tool.") {
		if err != nil {
			log.Fatalf("RunStreamIter failed: %v", err)
		}
		switch evt.Type {
		case agent.EventTypeToolCall:
			fmt.Printf("  [tool_call] %s %v\n", evt.ToolName, evt.ToolArgs)
		case agent.EventTypeToolResult:
			fmt.Printf("  [tool_result] %s => %v\n", evt.ToolName, evt.ToolResult)
		case agent.EventTypePartial:
			fmt.Print(evt.Content)
		}
	}
	fmt.Println("\n\nDone! Explore more examples in the examples/ directory.")
}
