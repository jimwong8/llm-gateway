package providers

import (
	"encoding/json"
	"testing"
)

func TestHasImages(t *testing.T) {
	withImg := ChatCompletionRequest{Messages: []ChatMessage{{
		Role:       "user",
		RawContent: json.RawMessage(`[{"type":"text","text":"x"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA"}}]`),
	}}}
	if !withImg.HasImages() {
		t.Fatal("expected HasImages=true for image content")
	}
	textOnly := ChatCompletionRequest{Messages: []ChatMessage{{Role: "user", Content: "hello"}}}
	if textOnly.HasImages() {
		t.Fatal("expected HasImages=false for text-only request")
	}
}

// Once a request carries an image (array content), a memory-injected system
// message that is still a plain string must be lifted to the array form, or the
// upstream vision model rejects the whole request (moss-vl: invalid_field_value).
func TestNormalizeMixedContentLiftsStringMessages(t *testing.T) {
	req := &ChatCompletionRequest{Messages: []ChatMessage{
		{Role: "system", Content: "你是研究助手"},
		{Role: "user", Content: "看图", RawContent: json.RawMessage(`[{"type":"text","text":"看图"},{"type":"image_url","image_url":{"url":"data:x"}}]`)},
	}}
	normalizeMixedContent(req)
	if len(req.Messages[0].RawContent) == 0 {
		t.Fatal("string system message must be lifted to array when request is multimodal")
	}
	var parts []map[string]any
	if err := json.Unmarshal(req.Messages[0].RawContent, &parts); err != nil {
		t.Fatalf("lifted content is not valid JSON array: %v", err)
	}
	if len(parts) != 1 || parts[0]["type"] != "text" || parts[0]["text"] != "你是研究助手" {
		t.Fatalf("bad lift: %s", req.Messages[0].RawContent)
	}
	// the array message must be untouched
	if string(req.Messages[1].RawContent) == "" {
		t.Fatal("existing array message must be preserved")
	}
}

// A pure-text request must never be rewritten (zero regression).
func TestNormalizeMixedContentNoopForTextOnly(t *testing.T) {
	req := &ChatCompletionRequest{Messages: []ChatMessage{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "hi"},
	}}
	normalizeMixedContent(req)
	for i, m := range req.Messages {
		if len(m.RawContent) != 0 {
			t.Fatalf("text-only request message %d must not be changed", i)
		}
	}
}

// Assistant tool-call messages keep their (possibly empty) string content.
func TestNormalizeMixedContentSkipsAssistant(t *testing.T) {
	req := &ChatCompletionRequest{Messages: []ChatMessage{
		{Role: "user", Content: "看图", RawContent: json.RawMessage(`[{"type":"image_url","image_url":{"url":"data:x"}}]`)},
		{Role: "assistant", Content: "好的"},
	}}
	normalizeMixedContent(req)
	if len(req.Messages[1].RawContent) != 0 {
		t.Fatal("assistant message content must not be lifted")
	}
}

// prompt_cache_key is a gateway-side prefix-caching hint. Vision-only
// upstreams such as moss-vl reject it with invalid_field_value, so it must be
// dropped for multimodal requests while text-only requests keep it untouched.
func TestNormalizeMixedContentDropsPromptCacheKey(t *testing.T) {
	req := &ChatCompletionRequest{
		PromptCacheKey: "abc123",
		Messages: []ChatMessage{
			{Role: "user", Content: "看图", RawContent: json.RawMessage(`[{"type":"image_url","image_url":{"url":"data:x"}}]`)},
		},
	}
	normalizeMixedContent(req)
	if req.PromptCacheKey != "" {
		t.Fatal("prompt_cache_key must be dropped for multimodal requests")
	}

	textOnly := &ChatCompletionRequest{
		PromptCacheKey: "abc123",
		Messages:       []ChatMessage{{Role: "user", Content: "hi"}},
	}
	normalizeMixedContent(textOnly)
	if textOnly.PromptCacheKey != "abc123" {
		t.Fatal("text-only request must keep prompt_cache_key")
	}
}
