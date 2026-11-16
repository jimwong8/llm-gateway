package providers

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// seqProvider returns queued responses in order and records each request.
type seqProvider struct {
	responses []ChatCompletionResponse
	requests  []ChatCompletionRequest
}

func (s *seqProvider) Name() string { return "seq" }

func (s *seqProvider) ChatCompletion(_ context.Context, req ChatCompletionRequest) (ChatCompletionResponse, error) {
	s.requests = append(s.requests, req)
	idx := len(s.requests) - 1
	if idx >= len(s.responses) {
		idx = len(s.responses) - 1
	}
	return s.responses[idx], nil
}

// mustResponse builds a response through JSON so the test exercises the same
// wire shape the upstream actually sends.
func mustResponse(t *testing.T, raw string) ChatCompletionResponse {
	t.Helper()
	var resp ChatCompletionResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("bad fixture: %v", err)
	}
	return resp
}

const reasoningOnlyJSON = `{"model":"nex-n2.6-2026-11-05","choices":[{"index":0,` +
	`"message":{"role":"assistant","content":null,"reasoning_content":"用户问我是谁，需要简洁回答"},` +
	`"finish_reason":"length"}],"usage":{"prompt_tokens":18,"completion_tokens":16,"total_tokens":34}}`

const contentJSON = `{"model":"nex-n2.6-2026-11-05","choices":[{"index":0,` +
	`"message":{"role":"assistant","content":"我是 Nex，由 Nex-AGI 开发"},` +
	`"finish_reason":"stop"}],"usage":{"prompt_tokens":18,"completion_tokens":59,"total_tokens":77}}`

func TestReasoningBudgetExhaustedClassification(t *testing.T) {
	if !reasoningBudgetExhausted(mustResponse(t, reasoningOnlyJSON)) {
		t.Fatal("reasoning-only answer with finish=length must be detected")
	}
	if reasoningBudgetExhausted(mustResponse(t, contentJSON)) {
		t.Fatal("a response with content must not be treated as budget exhausted")
	}
	withTools := `{"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":null,` +
		`"reasoning_content":"thinking","tool_calls":[{"id":"call_1","type":"function",` +
		`"function":{"name":"terminal","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`
	if reasoningBudgetExhausted(mustResponse(t, withTools)) {
		t.Fatal("tool-call replies carry empty content by design")
	}
	truncated := `{"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":null},` +
		`"finish_reason":"length"}]}`
	if reasoningBudgetExhausted(mustResponse(t, truncated)) {
		t.Fatal("empty content without reasoning is truncation, not budget exhaustion")
	}
}

func newSeqRegistry(t *testing.T, p *seqProvider) *Registry {
	t.Helper()
	r := newTestRegistry(t, "ch-a")
	r.modelCoolStreak = map[string]int{}
	r.modelCoolDowns = map[string]time.Time{}
	r.channelProviders = map[string]Provider{}
	r.channelModelsList = map[string][]string{}
	r.providers["seq"] = p
	r.channelProviders["ch-a"] = p
	r.channelModels["nex-n2.6"] = []Provider{p}
	return r
}

func TestChatCompletionRetriesOnceWithLargerBudget(t *testing.T) {
	p := &seqProvider{responses: []ChatCompletionResponse{
		mustResponse(t, reasoningOnlyJSON),
		mustResponse(t, contentJSON),
	}}
	r := newSeqRegistry(t, p)

	resp, err := r.chatCompletionProvider(context.Background(), p, ChatCompletionRequest{
		Model: "nex-n2.6", MaxTokens: 16, Messages: []ChatMessage{{Role: "user", Content: "你是谁"}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(p.requests) != 2 {
		t.Fatalf("provider called %d times, want 2 (one retry after the budget bump)", len(p.requests))
	}
	// The pre-flight floor already raised 16 to the minimum budget, so the retry
	// doubles that floor instead of the caller-supplied 16.
	if p.requests[0].MaxTokens != defaultReasoningBudgetFloor {
		t.Fatalf("first call max_tokens = %d, want pre-flight floor %d",
			p.requests[0].MaxTokens, defaultReasoningBudgetFloor)
	}
	if p.requests[1].MaxTokens != defaultReasoningBudgetFloor*2 {
		t.Fatalf("retry max_tokens = %d, want %d", p.requests[1].MaxTokens, defaultReasoningBudgetFloor*2)
	}
	if got := resp.Choices[0].Message.Content; got != "我是 Nex，由 Nex-AGI 开发" {
		t.Fatalf("content = %q, want the retried answer", got)
	}
}

func TestChatCompletionBumpsBudgetOnlyOnce(t *testing.T) {
	only := mustResponse(t, reasoningOnlyJSON)
	p := &seqProvider{responses: []ChatCompletionResponse{only, only, only}}
	r := newSeqRegistry(t, p)

	resp, err := r.chatCompletionProvider(context.Background(), p, ChatCompletionRequest{
		Model: "nex-n2.6", MaxTokens: 400, Messages: []ChatMessage{{Role: "user", Content: "你是谁"}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(p.requests) != 2 {
		t.Fatalf("provider called %d times, want exactly 2", len(p.requests))
	}
	if p.requests[1].MaxTokens != 800 {
		t.Fatalf("retry max_tokens = %d, want 800 (doubled)", p.requests[1].MaxTokens)
	}
	if len(resp.Choices) != 1 {
		t.Fatal("reasoning-only body should still be returned after the single bump")
	}
}

func TestChatCompletionKeepsOriginalBudgetWithoutReasoning(t *testing.T) {
	p := &seqProvider{responses: []ChatCompletionResponse{mustResponse(t, contentJSON)}}
	r := newSeqRegistry(t, p)

	if _, err := r.chatCompletionProvider(context.Background(), p, ChatCompletionRequest{
		Model: "nex-n2.6", MaxTokens: 16, Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(p.requests) != 1 {
		t.Fatalf("provider called %d times, want 1", len(p.requests))
	}
}

func TestBumpReasoningBudgetRespectsCeilingAndUnset(t *testing.T) {
	req := ChatCompletionRequest{MaxTokens: 0}
	if bumpReasoningBudget(&req) {
		t.Fatal("an unset budget must not be bumped")
	}
	req = ChatCompletionRequest{MaxTokens: reasoningRetryMaxBudget}
	if bumpReasoningBudget(&req) {
		t.Fatal("a budget already at the ceiling must not be bumped")
	}
	req = ChatCompletionRequest{MaxTokens: 40}
	if !bumpReasoningBudget(&req) || req.MaxTokens != reasoningRetryMinBudget {
		t.Fatalf("bump from 40 = %d, want floor %d", req.MaxTokens, reasoningRetryMinBudget)
	}
}
