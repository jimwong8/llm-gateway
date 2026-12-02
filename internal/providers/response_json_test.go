package providers

import (
	"encoding/json"
	"testing"
)

// TestChatCompletionResponseWireShape locks the JSON contract of the response
// envelope.
//
// Choices used to be an anonymous struct, so renaming a field silently changed
// the wire format and clients only noticed when tool calls stopped arriving.
// These key names are the public contract; keep them stable.
func TestChatCompletionResponseWireShape(t *testing.T) {
	resp := ChatCompletionResponse{
		ID:      "id-1",
		Object:  "chat.completion",
		Created: 1700000000,
		Model:   "m-1",
		Choices: []ChatChoice{{
			Index: 0,
			Message: ChatChoiceMessage{
				Role:             "assistant",
				Content:          "hello",
				ReasoningContent: "think",
				ToolCallID:       "call_1",
			},
			FinishReason: "stop",
		}},
		Usage: CompletionUsage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5},
	}

	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, k := range []string{"id", "object", "created", "model", "choices", "usage"} {
		if _, ok := got[k]; !ok {
			t.Fatalf("missing top-level key %q in %s", k, raw)
		}
	}
	choices, ok := got["choices"].([]any)
	if !ok || len(choices) != 1 {
		t.Fatalf("choices is not a one-element array: %s", raw)
	}
	choice := choices[0].(map[string]any)
	for _, k := range []string{"index", "message", "finish_reason"} {
		if _, ok := choice[k]; !ok {
			t.Fatalf("missing choice key %q in %s", k, raw)
		}
	}
	msg := choice["message"].(map[string]any)
	for _, k := range []string{"role", "content", "tool_call_id"} {
		if _, ok := msg[k]; !ok {
			t.Fatalf("missing message key %q in %s", k, raw)
		}
	}
	if _, ok := msg["reasoning"]; ok {
		t.Fatalf("reasoning must stay omitempty, got %s", raw)
	}
	if _, ok := msg["tool_calls"]; ok {
		t.Fatalf("tool_calls must stay omitempty when empty, got %s", raw)
	}
	if _, ok := msg["reasoning_content"]; !ok {
		t.Fatalf("reasoning_content must be emitted when set, got %s", raw)
	}
}
