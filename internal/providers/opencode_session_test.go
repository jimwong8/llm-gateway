package providers

import (
	"net/http"
	"os"
	"testing"
)

func TestOpencodeSessionSeedStablePerConversation(t *testing.T) {
	a := ChatCompletionRequest{Messages: []ChatMessage{
		{Role: "system", Content: "you are helpful"},
		{Role: "user", Content: "run hostname"},
	}}
	b := a
	c := ChatCompletionRequest{Messages: []ChatMessage{
		{Role: "system", Content: "you are helpful"},
		{Role: "user", Content: "run date"},
	}}
	if opencodeSessionSeed(a) == "" {
		t.Fatal("seed should not be empty")
	}
	if opencodeSessionSeed(a) != opencodeSessionSeed(b) {
		t.Fatal("same conversation must produce the same seed")
	}
	if opencodeSessionSeed(a) == opencodeSessionSeed(c) {
		t.Fatal("different conversations must produce different seeds")
	}
}

func TestAddOpencodeHeadersSetsSession(t *testing.T) {
	os.Unsetenv("OPENCODE_SESSION_ID")
	p := NewOpenAIProvider("https://opencode.ai/zen/go/v1", "k", 5)
	h := http.Header{}
	p.addOpencodeHeaders(h, "deadbeef")
	if got := h.Get("x-opencode-session"); got != "ses_deadbeef" {
		t.Fatalf("want ses_deadbeef, got %q", got)
	}
	if h.Get("x-opencode-client") != "cli" || h.Get("x-opencode-project") != "global" {
		t.Fatal("client/project headers missing")
	}

	// 显式配置优先
	os.Setenv("OPENCODE_SESSION_ID", "ses_fixed")
	defer os.Unsetenv("OPENCODE_SESSION_ID")
	h2 := http.Header{}
	p.addOpencodeHeaders(h2, "deadbeef")
	if got := h2.Get("x-opencode-session"); got != "ses_fixed" {
		t.Fatalf("env override not applied, got %q", got)
	}

	// 非 opencode 上游不该被加头
	other := NewOpenAIProvider("https://api.example.com/v1", "k", 5)
	h3 := http.Header{}
	other.addOpencodeHeaders(h3, "deadbeef")
	if h3.Get("x-opencode-session") != "" {
		t.Fatal("non-opencode upstream must not get opencode headers")
	}
}
