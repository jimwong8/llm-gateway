package providers

import (
	"encoding/json"
	"strings"
	"testing"
)

// Vision request: OpenAI multimodal content array must decode (no more
// 400 invalid JSON body) and the image_url must survive the upstream marshal.
func TestChatMessageMultimodalRoundTrip(t *testing.T) {
	raw := `{
		"role":"user",
		"content":[
			{"type":"text","text":"这张图里是什么？"},
			{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo=","detail":"low"}}
		]
	}`
	var m ChatMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if m.Role != "user" {
		t.Fatalf("role: %q", m.Role)
	}
	if m.Content != "这张图里是什么？" {
		t.Fatalf("text parts must be lifted into Content, got %q", m.Content)
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(out)
	for _, want := range []string{"image_url", "iVBORw0KGgo", "这张图里是什么？"} {
		if !strings.Contains(s, want) {
			t.Fatalf("lost %q on marshal: %s", want, s)
		}
	}
}

// Plain string content must round-trip exactly as before (zero regression).
func TestChatMessagePlainTextUnchanged(t *testing.T) {
	var m ChatMessage
	if err := json.Unmarshal([]byte(`{"role":"user","content":"你好"}`), &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if m.RawContent != nil {
		t.Fatalf("plain text must not keep RawContent: %v", m.RawContent)
	}
	if m.Content != "你好" {
		t.Fatalf("content: %q", m.Content)
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(out)
	if !strings.Contains(s, `"content":"你好"`) {
		t.Fatalf("plain content must marshal as a string: %s", s)
	}
	if strings.Contains(s, "RawContent") {
		t.Fatalf("RawContent leaked into JSON: %s", s)
	}
}

// Tool-call sequences (agents depend on them) must survive the new marshal.
func TestChatMessageToolFieldsSurvive(t *testing.T) {
	raw := `{"role":"assistant","content":"调用","tool_call_id":"c1","tool_calls":[{"id":"c1","type":"function","function":{"name":"run_shell","arguments":"{}"}}]}`
	var m ChatMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(m.ToolCalls) != 1 || m.ToolCalls[0].Function.Name != "run_shell" {
		t.Fatalf("tool_calls lost: %+v", m.ToolCalls)
	}
	if m.ToolCallID != "c1" {
		t.Fatalf("tool_call_id lost: %q", m.ToolCallID)
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(out)
	for _, want := range []string{`"tool_call_id":"c1"`, `"run_shell"`, `"arguments":"{}"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("lost %s in %s", want, s)
		}
	}
}
