package providers

import (
	"context"
	"encoding/json"
	"strings"
)

// ChatToolCall mirrors OpenAI's assistant tool_call object so the gateway can
// relay agent tool-calling sequences (Hermes and other agents depend on this)
// to upstream without stripping the tool_call_id / tool_calls that the
// upstream requires.
type ChatToolCall struct {
	ID       string               `json:"id"`
	Type     string               `json:"type,omitempty"`
	Function ChatToolCallFunction `json:"function,omitempty"`
}

type ChatToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	// RawContent 保存客户端发的 OpenAI 多模态 content 数组（含 image_url）。
	// Content 仍持有提取出的文本，供 memory/preprocess/cache 继续使用；
	// MarshalJSON 优先输出 RawContent，使图片原样到达上游视觉模型。
	RawContent json.RawMessage `json:"-"`
	Reasoning  string          `json:"reasoning,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  []ChatToolCall  `json:"tool_calls,omitempty"`
}

// UnmarshalJSON accepts both OpenAI chat content encodings: a plain string, and
// the multimodal array used by vision requests
// ([{"type":"text","text":...},{"type":"image_url","image_url":{...}}]).
//
// Without this the entire /v1/chat/completions body failed to decode with 400
// "invalid JSON body" the moment a client attached an image, because Content is
// a Go string. Content keeps the lifted text so memory/preprocess/cache still
// work; RawContent keeps the original array so MarshalJSON ships the image to the
// upstream vision model instead of collapsing it to text.
func (m *ChatMessage) UnmarshalJSON(data []byte) error {
	var aux struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		Reasoning  string          `json:"reasoning"`
		ToolCallID string          `json:"tool_call_id"`
		ToolCalls  []ChatToolCall  `json:"tool_calls"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	m.Role, m.Reasoning, m.ToolCallID, m.ToolCalls = aux.Role, aux.Reasoning, aux.ToolCallID, aux.ToolCalls
	m.RawContent = nil
	trimmed := strings.TrimSpace(string(aux.Content))
	if trimmed == "" {
		m.Content = ""
		return nil
	}
	if trimmed[0] == '"' {
		m.Content = ""
		_ = json.Unmarshal(aux.Content, &m.Content)
		return nil
	}
	m.RawContent = aux.Content
	m.Content = chatMessageTextParts(aux.Content)
	return nil
}

// MarshalJSON emits content verbatim when the client sent the multimodal array
// (image_url reaches upstream); otherwise it falls back to the plain string.
func (m ChatMessage) MarshalJSON() ([]byte, error) {
	var content any = m.Content
	if len(m.RawContent) > 0 {
		content = m.RawContent
	}
	return json.Marshal(struct {
		Role       string         `json:"role"`
		Content    any            `json:"content"`
		Reasoning  string         `json:"reasoning,omitempty"`
		ToolCallID string         `json:"tool_call_id,omitempty"`
		ToolCalls  []ChatToolCall `json:"tool_calls,omitempty"`
	}{m.Role, content, m.Reasoning, m.ToolCallID, m.ToolCalls})
}

// chatMessageTextParts lifts the readable text out of a multimodal content array
// so downstream text consumers (classifier, summarizer, memory) keep working.
func chatMessageTextParts(raw []byte) string {
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return ""
	}
	var sb strings.Builder
	for _, part := range parts {
		if part.Text != "" {
			sb.WriteString(part.Text)
		}
	}
	return sb.String()
}

// normalizeMixedContent makes a multimodal request internally consistent before
// it is relayed upstream. Some vision upstreams (e.g. moss-vl) reject any
// message whose "content" is a plain string once the same request carries image
// parts. So when at least one message already uses the array form, every
// string-content system/user message (memory-injected facts, summaries, plain
// user turns) is lifted into the array form too.
//
// Pure text requests (no array message) are returned untouched — zero
// regression for the vast majority of traffic that never sends images.
func normalizeMixedContent(req *ChatCompletionRequest) {
	if req == nil {
		return
	}
	hasArray := false
	for i := range req.Messages {
		if len(req.Messages[i].RawContent) > 0 {
			hasArray = true
			break
		}
	}
	if !hasArray {
		return
	}
	// Vision-only upstreams (e.g. moss-vl) reject unknown top-level fields
	// such as prompt_cache_key with invalid_field_value. Prefix caching is a
	// text-model optimization, so drop it once the request is multimodal.
	req.PromptCacheKey = ""
	for i := range req.Messages {
		m := &req.Messages[i]
		if len(m.RawContent) > 0 {
			continue
		}
		if m.Role != "system" && m.Role != "user" {
			continue
		}
		if strings.TrimSpace(m.Content) == "" {
			continue
		}
		part, err := json.Marshal([]struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{{Type: "text", Text: m.Content}})
		if err != nil {
			continue
		}
		m.RawContent = part
	}
}

// HasImages reports whether any message carries an image content part.
// AUTO routing uses this to send multimodal requests to a vision model instead
// of a text-pool member (which would reject image content or answer nonsense).
func (r ChatCompletionRequest) HasImages() bool {
	for i := range r.Messages {
		raw := r.Messages[i].RawContent
		if len(raw) == 0 {
			continue
		}
		var parts []map[string]any
		if json.Unmarshal(raw, &parts) != nil {
			continue
		}
		for _, p := range parts {
			if t, _ := p["type"].(string); t == "image_url" {
				return true
			}
			if _, ok := p["image_url"]; ok {
				return true
			}
		}
	}
	return false
}

type ChatTool struct {
	Type     string           `json:"type,omitempty"`
	Function ChatToolFunction `json:"function,omitempty"`
}

type ChatToolFunction struct {
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

type ChatCompletionRequest struct {
	// PrefixFamily is the stable prompt-prefix fingerprint computed by the gateway
	// before routing. The router may use it for sticky routing (affinity) so that
	// requests sharing a prefix land on the same provider and reuse the provider
	// prompt cache. It is empty unless explicitly set by the gateway.
	PrefixFamily   string        `json:"-"`
	PromptCacheKey string        `json:"prompt_cache_key,omitempty"`
	Model          string        `json:"model"`
	Messages       []ChatMessage `json:"messages"`
	Stream         bool          `json:"stream,omitempty"`
	Tools          []ChatTool    `json:"tools,omitempty"`
	// ToolChoice / ParallelToolCalls must reach the upstream verbatim: agents
	// use tool_choice=required and per-call parallelism to force execution.
	ToolChoice           any            `json:"tool_choice,omitempty"`
	ParallelToolCalls    *bool          `json:"parallel_tool_calls,omitempty"`
	ChatTemplateKwargs   map[string]any `json:"chat_template_kwargs,omitempty"`
	RouteMode            string         `json:"route_mode,omitempty"`
	RouteChannel         string         `json:"route_channel,omitempty"`
	RouteAbilities       []string       `json:"route_abilities,omitempty"`
	RoutePolicyKey       string         `json:"route_policy_key,omitempty"`
	PreferredModel       string         `json:"preferred_model,omitempty"`
	CandidateModels      []string       `json:"candidate_models,omitempty"`
	TaskHint             string         `json:"task_hint,omitempty"`
	SessionID            string         `json:"session_id,omitempty"`
	UserID               string         `json:"user_id,omitempty"`
	TenantID             string         `json:"tenant_id,omitempty"`
	MaxTokens            int            `json:"max_tokens,omitempty"`
	ReasoningEffort      string         `json:"reasoning_effort,omitempty"`
	ResponseFormat       map[string]any `json:"response_format,omitempty"`
	Complexity           string         `json:"complexity,omitempty"`
	Tags                 []string       `json:"tags,omitempty"`
	ComplexityConfidence float64        `json:"complexity_confidence,omitempty"`
}

type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens,omitempty"`
}

type CompletionUsage struct {
	PromptTokens        int                 `json:"prompt_tokens"`
	CompletionTokens    int                 `json:"completion_tokens"`
	TotalTokens         int                 `json:"total_tokens"`
	PromptTokensDetails PromptTokensDetails `json:"prompt_tokens_details,omitempty"`
	CachedTokens        int                 `json:"cached_tokens,omitempty"`
	CacheWriteTokens    int                 `json:"cache_write_tokens,omitempty"`
}

// ChatChoiceMessage is the assistant turn carried inside a choice.
//
// It used to exist only as an anonymous struct field of ChatCompletionResponse.
// Adding tool_call_id/tool_calls then silently broke every literal that
// repeated the shape -- including two test files that stayed uncompilable for
// months. One named type means one definition to keep in sync.
type ChatChoiceMessage struct {
	Role             string         `json:"role"`
	Content          string         `json:"content"`
	Reasoning        string         `json:"reasoning,omitempty"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
	ToolCalls        []ChatToolCall `json:"tool_calls,omitempty"`
}

// ChatChoice is one completion candidate. Field tags are unchanged, so the
// wire format is byte-identical to the previous anonymous struct.
type ChatChoice struct {
	Index        int               `json:"index"`
	Message      ChatChoiceMessage `json:"message"`
	FinishReason string            `json:"finish_reason"`
}

type ChatCompletionResponse struct {
	ID      string          `json:"id"`
	Object  string          `json:"object"`
	Created int64           `json:"created"`
	Model   string          `json:"model"`
	Choices []ChatChoice    `json:"choices"`
	Usage   CompletionUsage `json:"usage"`
}

type Provider interface {
	ChatCompletion(ctx context.Context, req ChatCompletionRequest) (ChatCompletionResponse, error)
	Name() string
}
