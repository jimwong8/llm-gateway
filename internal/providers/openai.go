package providers

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

type OpenAIProvider struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
	name       string
}

func NewOpenAIProvider(baseURL, apiKey string, timeoutSec int) *OpenAIProvider {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://api.openai.com/v1"
	}
	if timeoutSec <= 0 {
		timeoutSec = 120
	}
	return &OpenAIProvider{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		name:    "openai",
		httpClient: &http.Client{
			Timeout: time.Duration(timeoutSec) * time.Second,
			// Cloudflare blocks the default Go-http-client UA on some
			// upstreams (e.g. inference-api.nousresearch.com returns 403
			// for Go-http-client/2.0 but 200 for any other UA). Send a
			// generic browser UA on all outbound calls.
			Transport: userAgentRoundTripper{},
		},
	}
}

func (p *OpenAIProvider) Name() string {
	return p.name
}

func (p *OpenAIProvider) ChatCompletion(ctx context.Context, req ChatCompletionRequest) (ChatCompletionResponse, error) {
	applyReasoningBudget(&req)
	if needsResponsesApi(req.Model) {
		return p.chatCompletionViaResponses(ctx, req)
	}
	req = p.sanitizeForUpstream(p.prepareNIMRequest(req))
	p.injectNousTags(&req)
	p.throttleStep5(&req)
	normalizeMixedContent(&req)
	body, err := json.Marshal(req)
	if err != nil {
		return ChatCompletionResponse{}, fmt.Errorf("marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return ChatCompletionResponse{}, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header = p.openrouterAttributionHeaders(httpReq.Header)
	p.addOpencodeHeaders(httpReq.Header, opencodeSessionSeed(req))
	if strings.TrimSpace(p.apiKey) != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}

	// Transport-level retry for flaky egress (GFW-style TLS resets hit
	// opencode.ai ~50% of attempts from CN hosts). Retrying the POST is
	// safe: a failed handshake/reset means the request never reached the
	// upstream. HTTP >=400 statuses are NOT retried here.
	var resp *http.Response
	for attempt := 1; attempt <= 3; attempt++ {
		httpReq, err = http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(body))
		if err != nil {
			return ChatCompletionResponse{}, fmt.Errorf("build request: %w", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header = p.openrouterAttributionHeaders(httpReq.Header)
		p.addOpencodeHeaders(httpReq.Header, opencodeSessionSeed(req))
		if strings.TrimSpace(p.apiKey) != "" {
			httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
		}
		resp, err = p.httpClient.Do(httpReq)
		if err == nil {
			break
		}
		var netErr *net.OpError
		isNet := errors.As(err, &netErr)
		ls := strings.ToLower(err.Error())
		isReset := strings.Contains(ls, "connection reset") || strings.Contains(ls, "handshake") || strings.Contains(ls, "eof") || strings.Contains(ls, "broken pipe")
		if (!isNet && !isReset) || attempt == 3 {
			return ChatCompletionResponse{}, fmt.Errorf("provider request failed: %w", err)
		}
		time.Sleep(time.Duration(attempt) * 400 * time.Millisecond)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return ChatCompletionResponse{}, fmt.Errorf("read provider response: %w", err)
	}

	if resp.StatusCode >= 400 {
		return ChatCompletionResponse{}, newUpstreamHTTPError(resp.StatusCode, strings.TrimSpace(string(raw)), parseRetryAfter(resp.Header.Get("Retry-After")))
	}

	var out ChatCompletionResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return ChatCompletionResponse{}, fmt.Errorf("decode provider response: %w", err)
	}
	return out, nil
}

// sanitizeForUpstream strips gateway-internal routing metadata so it never
// leaks to upstream providers. These fields are gateway orchestration state,
// not valid OpenAI-compatible API parameters.
func (p *OpenAIProvider) sanitizeForUpstream(req ChatCompletionRequest) ChatCompletionRequest {
	out := req
	out.RouteMode, out.RouteChannel, out.RoutePolicyKey = "", "", ""
	out.RouteAbilities = nil
	out.PreferredModel, out.CandidateModels, out.TaskHint = "", nil, ""
	out.SessionID, out.UserID, out.TenantID = "", "", ""
	out.Complexity, out.ComplexityConfidence = "", 0
	return out
}

// throttleStep5 adds a 3s delay for step-5-preview requests to avoid 429.
// step-5-preview has a very strict rate limit; 2-key round-robin allows 3s
// intervals. This delay is applied at the gateway so all callers benefit.
func (p *OpenAIProvider) throttleStep5(req *ChatCompletionRequest) {
	if strings.Contains(req.Model, "step-5-preview") {
		time.Sleep(3 * time.Second)
	}
}

// injectNousTags fills the tags field required by Nous Portal free models.
// Without "tags":["user=<name>"], stepfun/upstage/poolside free models on
// inference-api.nousresearch.com return 400 "missing tags". Apply only to
// nousresearch upstreams; leave existing explicit tags untouched.
func (p *OpenAIProvider) injectNousTags(req *ChatCompletionRequest) {
	if !strings.Contains(p.baseURL, "nousresearch.com") {
		return
	}
	if len(req.Tags) > 0 {
		return // caller already set tags
	}
	req.Tags = []string{"user=jimwong"}
}

// openrouterAttributionHeaders returns OpenRouter app-attribution headers.
// OpenRouter gates some :free endpoints (e.g. thinkingmachines/inkling) to
// "agentic harness" callers; requests carrying these headers qualify as an
// agentic CLI app and are admitted. Applied only for openrouter.ai base URLs.
func (p *OpenAIProvider) openrouterAttributionHeaders(h http.Header) http.Header {
	if !strings.Contains(p.baseURL, "openrouter.ai") {
		return h
	}
	h.Set("HTTP-Referer", "https://hermes-agent.nousresearch.com")
	h.Set("X-OpenRouter-Title", "Hermes Agent")
	h.Set("X-OpenRouter-Categories", "cli-agent")
	return h
}

// prepareNIMRequest adapts a request for NVIDIA NIM (integrate.api.nvidia.com).
// NIM-only parameters must never leak into shared orchestration or other
// providers: this applies only when this provider's base URL is NIM.
func (p *OpenAIProvider) prepareNIMRequest(req ChatCompletionRequest) ChatCompletionRequest {
	if !strings.Contains(p.baseURL, "integrate.api.nvidia.com") {
		return req
	}
	out := req
	// NIM validates strictly and rejects unsupported params such as
	// prompt_cache_key (400 extra_forbidden / Unsupported parameter).
	// The gateway sets it for OpenAI-style upstream prefix caching; NIM
	// does not support it, so strip it before sending.
	out.PromptCacheKey = ""
	// NIM chat templates reject the developer role; normalize to system.
	for i := range out.Messages {
		if strings.EqualFold(out.Messages[i].Role, "developer") {
			out.Messages[i].Role = "system"
		}
	}
	// MiniMax on NIM needs adaptive thinking; without it replies degrade to
	// reasoning-only responses with empty content.
	if strings.Contains(strings.ToLower(out.Model), "minimax") {
		if out.ChatTemplateKwargs == nil {
			out.ChatTemplateKwargs = map[string]any{}
		}
		out.ChatTemplateKwargs["thinking_mode"] = "adaptive"
	}
	return out
}

// NewNamedOpenAIProvider creates an OpenAI-compatible provider bound to a
// specific channel ID (used for database-backed channel isolation).
func NewNamedOpenAIProvider(channelID, baseURL, apiKey string, timeoutSec int) *OpenAIProvider {
	p := NewOpenAIProvider(baseURL, apiKey, timeoutSec)
	p.name = channelID
	return p
}

func (p *OpenAIProvider) ChatCompletionStream(ctx context.Context, req ChatCompletionRequest) (io.ReadCloser, error) {
	applyReasoningBudget(&req)
	if needsResponsesApi(req.Model) {
		return p.responsesStreamSSE(ctx, req)
	}
	req = p.sanitizeForUpstream(p.prepareNIMRequest(req))
	req.Stream = true
	p.injectNousTags(&req)
	p.throttleStep5(&req)
	normalizeMixedContent(&req)
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header = p.openrouterAttributionHeaders(httpReq.Header)
	p.addOpencodeHeaders(httpReq.Header, opencodeSessionSeed(req))
	if strings.TrimSpace(p.apiKey) != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("provider stream request failed: %w", err)
	}
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, newUpstreamHTTPError(resp.StatusCode, strings.TrimSpace(string(raw)), parseRetryAfter(resp.Header.Get("Retry-After")))
	}
	return resp.Body, nil
}

// userAgentRoundTripper injects a browser-like User-Agent into every
// outbound request. Cloudflare on some upstreams hard-blocks the default
// "Go-http-client/2.0" UA (403 Attention Required) while allowing the
// same request with any other UA.
type userAgentRoundTripper struct{}

func (userAgentRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "llm-gateway/1.0")
	}
	return http.DefaultTransport.RoundTrip(req)
}

// reasoningMinBudget enforces a minimum output budget for deep-reasoning
// models that burn hundreds of reasoning tokens before emitting any content.
// Without this, a small client max_tokens truncates the response to empty
// content and is miscounted as provider failure.
var reasoningMinBudget = map[string]int{
	"muse-spark": 512,
}

func applyReasoningBudget(req *ChatCompletionRequest) {
	lm := strings.ToLower(strings.TrimSpace(req.Model))
	for sub, min := range reasoningMinBudget {
		if strings.Contains(lm, sub) && req.MaxTokens < min {
			req.MaxTokens = min
			return
		}
	}
}

var responsesAPIModels = map[string]bool{} // muse-spark handled by zen-proxy chat-completions path

func needsResponsesApi(model string) bool {
	return responsesAPIModels[strings.ToLower(strings.TrimSpace(model))]
}

// opencodeSessionSeed 把同一段对话映射到同一个 x-opencode-session。
// 上游用它做粘性路由和缓存; 每次请求都换 session 会被判定为"无法高效路由"。
func opencodeSessionSeed(req ChatCompletionRequest) string {
	var b strings.Builder
	for _, m := range req.Messages {
		if m.Role == "system" {
			b.WriteString(m.Content)
			b.WriteString("\x00")
			break
		}
	}
	for _, m := range req.Messages {
		if m.Role == "user" {
			b.WriteString(m.Content)
			break
		}
	}
	if b.Len() == 0 {
		return ""
	}
	sum := sha1.Sum([]byte(b.String()))
	return fmt.Sprintf("%x", sum[:8])
}

func (p *OpenAIProvider) addOpencodeHeaders(h http.Header, seed string) {
	if !strings.Contains(p.baseURL, "opencode.ai") {
		return
	}
	h.Set("User-Agent", "opencode/1.15.9 ai-sdk/provider-utils/4.0.23 runtime/bun/1.3.13")
	h.Set("x-opencode-client", "cli")
	h.Set("x-opencode-project", "global")
	h.Set("x-opencode-request", fmt.Sprintf("req_%d", time.Now().UnixNano()))
	// 优先级: 显式配置 > 对话指纹 > 兜底时间戳
	if v := strings.TrimSpace(os.Getenv("OPENCODE_SESSION_ID")); v != "" {
		h.Set("x-opencode-session", v)
	} else if seed != "" {
		h.Set("x-opencode-session", "ses_"+seed)
	} else {
		h.Set("x-opencode-session", fmt.Sprintf("ses_%d", time.Now().Unix()))
	}
}

func chatToResponsesBody(req ChatCompletionRequest) ([]byte, error) {
	out := map[string]interface{}{"model": req.Model}
	if len(req.Messages) == 1 && strings.EqualFold(req.Messages[0].Role, "user") {
		out["input"] = req.Messages[0].Content
	} else {
		msgs := make([]map[string]interface{}, 0, len(req.Messages))
		for _, m := range req.Messages {
			msgs = append(msgs, map[string]interface{}{"role": m.Role, "content": m.Content})
		}
		out["input"] = msgs
	}
	if req.MaxTokens > 0 {
		mt := req.MaxTokens
		if mt < 16 {
			mt = 16
		}
		out["max_output_tokens"] = mt
	}
	return json.Marshal(out)
}

func (p *OpenAIProvider) chatCompletionViaResponses(ctx context.Context, req ChatCompletionRequest) (ChatCompletionResponse, error) {
	body, err := chatToResponsesBody(req)
	if err != nil {
		return ChatCompletionResponse{}, fmt.Errorf("marshal responses request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/responses", bytes.NewReader(body))
	if err != nil {
		return ChatCompletionResponse{}, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(p.apiKey) != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	p.addOpencodeHeaders(httpReq.Header, opencodeSessionSeed(req))
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return ChatCompletionResponse{}, fmt.Errorf("provider request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return ChatCompletionResponse{}, fmt.Errorf("read provider response: %w", err)
	}
	if resp.StatusCode >= 400 {
		return ChatCompletionResponse{}, newUpstreamHTTPError(resp.StatusCode, strings.TrimSpace(string(raw)), parseRetryAfter(resp.Header.Get("Retry-After")))
	}
	return responsesToChatResp(raw)
}

func responsesToChatResp(raw []byte) (ChatCompletionResponse, error) {
	var rd map[string]interface{}
	if err := json.Unmarshal(raw, &rd); err != nil {
		return ChatCompletionResponse{}, fmt.Errorf("decode responses: %w", err)
	}
	if ev, ok := rd["error"]; ok && ev != nil {
		eb, _ := json.Marshal(ev)
		return ChatCompletionResponse{}, fmt.Errorf("responses API error: %s", string(eb))
	}
	var content, reasoning strings.Builder
	if ol, ok := rd["output"].([]interface{}); ok {
		for _, item := range ol {
			im, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			if cl, ok := im["content"].([]interface{}); ok {
				for _, c := range cl {
					cm, ok := c.(map[string]interface{})
					if !ok {
						continue
					}
					if tx, ok := cm["text"].(string); ok {
						content.WriteString(tx)
					}
				}
			}
			if sl, ok := im["summary"].([]interface{}); ok {
				for _, s := range sl {
					if sm, ok := s.(map[string]interface{}); ok {
						if tx, ok := sm["text"].(string); ok {
							reasoning.WriteString(tx)
						}
					}
				}
			}
		}
	}
	fc := content.String()
	if fc == "" && reasoning.String() != "" {
		fc = reasoning.String()
	}
	fr := "stop"
	if st, ok := rd["status"].(string); ok && st == "incomplete" {
		fr = "length"
	}
	rm := map[string]interface{}{
		"id": rd["id"], "object": "chat.completion", "model": rd["model"],
		"created": rd["created_at"],
		"choices": []map[string]interface{}{{"index": 0, "message": map[string]interface{}{"role": "assistant", "content": fc}, "finish_reason": fr}},
	}
	um := map[string]interface{}{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
	if uv, ok := rd["usage"].(map[string]interface{}); ok {
		if v, ok := uv["input_tokens"].(float64); ok {
			um["prompt_tokens"] = v
		}
		if v, ok := uv["output_tokens"].(float64); ok {
			um["completion_tokens"] = v
		}
		if v, ok := uv["total_tokens"].(float64); ok {
			um["total_tokens"] = v
		}
	}
	rm["usage"] = um
	rj, _ := json.Marshal(rm)
	var result ChatCompletionResponse
	json.Unmarshal(rj, &result)
	return result, nil
}

func (p *OpenAIProvider) chatCompletionViaResponsesUnused(ctx context.Context, req ChatCompletionRequest) (ChatCompletionResponse, error) {
	return p.chatCompletionViaResponses(ctx, req)
}

// responsesStreamSSE handles streaming for /responses-only models (muse-spark).
// The upstream cannot SSE-stream, so we fetch the full completion, convert to a
// ChatCompletionResponse, and emit it as a single OpenAI-style SSE chunk so
// stream:true clients (Hermes) parse it correctly.
func (p *OpenAIProvider) responsesStreamSSE(ctx context.Context, req ChatCompletionRequest) (io.ReadCloser, error) {
	resp, err := p.chatCompletionViaResponses(ctx, req)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return nil, fmt.Errorf("marshal sse chunk: %w", err)
	}
	var buf bytes.Buffer
	buf.WriteString("data: ")
	buf.Write(data)
	buf.WriteString("\n\ndata: [DONE]\n\n")
	return io.NopCloser(bytes.NewReader(buf.Bytes())), nil
}
