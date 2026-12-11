package providers

import (
	"encoding/json"
	"testing"

	"github.com/liliang-cn/agent-go/v3/pkg/domain"
)

func TestToOpenAIMessagesPreservesAssistantReasoningContent(t *testing.T) {
	msgs := []domain.Message{
		{Role: "user", Content: "check service health"},
		{
			Role:             "assistant",
			Content:          "",
			ReasoningContent: "I should query metrics first before making a decision.",
			ToolCalls: []domain.ToolCall{
				{
					ID:   "call_1",
					Type: "function",
					Function: domain.FunctionCall{
						Name:      "query_metrics",
						Arguments: map[string]any{"service": "checkout"},
					},
				},
			},
		},
		{Role: "tool", ToolCallID: "call_1", Content: `{"p99_ms":820}`},
	}

	converted, err := toOpenAIMessages(msgs)
	if err != nil {
		t.Fatalf("toOpenAIMessages: %v", err)
	}
	raw, err := json.Marshal(converted[1])
	if err != nil {
		t.Fatalf("marshal assistant message: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal assistant message: %v", err)
	}
	if decoded["reasoning_content"] != "I should query metrics first before making a decision." {
		t.Fatalf("expected reasoning_content preserved on wire, got %s", string(raw))
	}
	if decoded["role"] != "assistant" {
		t.Fatalf("expected role=assistant, got %v", decoded["role"])
	}
	if _, hasTools := decoded["tool_calls"]; !hasTools {
		t.Fatalf("expected tool_calls preserved alongside reasoning_content, got %s", string(raw))
	}
}
