package httpserver

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"llm-gateway/gateway/internal/billing"
	"llm-gateway/gateway/internal/providers"
)

// Cascade Mode: small-model-first with confidence-gated escalation
// (FrugalGPT-style LLM cascade, arXiv 2305.05176). Model "cascade" sends the
// request to a cheap small model first; a judge model scores the draft's
// confidence on a 0-10 scale; below-threshold drafts escalate to a strong
// model for a full re-answer. Well-scored drafts are returned as-is.
//
// Every judgment is persisted into the new `cascade_events` table as
// distillation supervisor signal: judge verdict + final answer per request,
// keyed by request_id (correlatable with usage_events).
//
// Design decisions:
//   - Opt-in: only model=cascade/casc triggers it. AUTO routing untouched.
//   - Judge only sees prompt+draft (cheap), never re-generates the answer.
//   - Structured verdict: judge must emit "VERDICT: N" on a line; unparseable
//     output counts as score 0 (escalate, never silently trust).
//   - Escalation never fails the request: if the strong model also fails,
//     the best available draft is returned with X-Cascade-Degraded.
//   - Non-streaming internally; final answer streams back if the client asked
//     for SSE (same pattern as writeSSECouncil).

const cascadeDefaultSmallModel = "sensenova-6.8-flash-lite"
const cascadeDefaultJudgeModel = "glm-5.3-flash"
const cascadeDefaultBigModel = "glm-5.3-flash"
const cascadeDefaultThreshold = 7

const cascadeJudgePrompt = `You are a strict quality judge. Score the DRAFT answer to the USER's question on a 0-10 confidence scale.

Scoring guide:
- 9-10: complete, correct, well-structured; no revision needed
- 7-8: correct core with minor gaps or formatting issues
- 4-6: partially correct; misses part of the question or has questionable claims
- 0-3: wrong, off-topic, refuses, or substantially incomplete

Judge correctness and completeness only, not length or style. If the question is trivial (greetings, simple factual one-liners, format conversion done right), the draft deserves 8+.

You MUST end your response with exactly one line in this format:
VERDICT: <number 0-10>

`

const cascadeJudgeTimeout = 60 * time.Second
const cascadeBigTimeout = 120 * time.Second

// The "small" stage must actually be small: a stalled egress (e.g. a hung
// TLS handshake through the egress proxy to the small-model upstream) must
// not swallow the whole request budget. Bound the small stage so a slow or
// dead small-model path fails fast and escalates to the big model.
const cascadeSmallTimeout = 30 * time.Second

type cascadeVerdict struct {
	Score   int
	Reason  string
	Raw     string
	Channel string
	Latency int64
}

// parseCascadeVerdict extracts a "VERDICT: N" line, searching from the end.
// Returns (0, reason) on any parse failure so callers escalate rather than
// trust an unparseable judgment.
func parseCascadeVerdict(raw string) (int, string) {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(l), "VERDICT:") {
			numStr := strings.TrimRight(strings.TrimSpace(l[len("VERDICT:"):]), ".")
			var n int
			if _, err := fmt.Sscanf(numStr, "%d", &n); err == nil && n >= 0 && n <= 10 {
				reason := strings.TrimSpace(strings.Join(lines[:i], "\n"))
				return n, reason
			}
			return 0, "verdict line present but unparseable: " + l
		}
		if i < len(lines)-4 {
			// Scanned well past the end without finding a verdict.
			break
		}
	}
	return 0, "no VERDICT line found"
}

func (s *Server) cascadeConfig() (small, judge, big string, threshold int) {
	small = cascadeDefaultSmallModel
	if v := strings.TrimSpace(s.cfg.CascadeSmallModel); v != "" {
		small = v
	}
	judge = cascadeDefaultJudgeModel
	if v := strings.TrimSpace(s.cfg.CascadeJudgeModel); v != "" {
		judge = v
	}
	big = cascadeDefaultBigModel
	if v := strings.TrimSpace(s.cfg.CascadeBigModel); v != "" {
		big = v
	}
	threshold = cascadeDefaultThreshold
	if s.cfg.CascadeThreshold > 0 && s.cfg.CascadeThreshold <= 10 {
		threshold = s.cfg.CascadeThreshold
	}
	return
}

func (s *Server) chatCompletionsCascade(w http.ResponseWriter, r *http.Request, req providers.ChatCompletionRequest, requestID string) {
	started := time.Now()
	small, judge, big, threshold := s.cascadeConfig()

	route := "accept"
	finalContent := ""
	var finalToolCalls []providers.ChatToolCall
	finalFinishReason := "stop"
	var finalUsage providers.CompletionUsage
	finalModel := small
	finalChannel := ""
	degraded := false
	var failures []string

	// Keep the client's stream alive while the cascade computes: small + judge
	// + big can be silent for tens of seconds on a large context. Without an
	// early heartbeat an agent client sees a dead connection and aborts with
	// "streaming failed before delivery", then switches models via fallback.
	var hbStop chan struct{}
	var hbWG sync.WaitGroup
	if req.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fmt.Fprint(w, ": cascade-start\n\n")
			fl.Flush()
			hbStop = make(chan struct{})
			hbWG.Add(1)
			go func() {
				defer hbWG.Done()
				t := time.NewTicker(4 * time.Second)
				defer t.Stop()
				for {
					select {
					case <-hbStop:
						return
					case <-t.C:
						fmt.Fprint(w, ": ping\n\n")
						fl.Flush()
					}
				}
			}()
		}
	}
	stopHeartbeat := func() {
		if hbStop != nil {
			close(hbStop)
			hbWG.Wait()
			hbStop = nil
		}
	}

	// ---- Phase 1: small model drafts ----
	t0 := time.Now()
	sub := req
	sub.Model = small
	sub.Stream = false
	// Floor the draft budget: a client max_tokens tuned for direct answers
	// can be swallowed whole by a thinking small model's reasoning phase,
	// producing an empty draft that needlessly escalates every request.
	if sub.MaxTokens > 0 && sub.MaxTokens < 1024 {
		sub.MaxTokens = 1024
	} else if sub.MaxTokens == 0 {
		sub.MaxTokens = 2048
	}
	// Bound the small stage: fail fast instead of letting a stalled egress
	// swallow the whole request budget.
	smallCtx, smallCancel := context.WithTimeout(r.Context(), cascadeSmallTimeout)
	defer smallCancel()
	draftResp, draftChannel, err := s.providers.ChatCompletionOnModel(smallCtx, small, sub)
	draftLatency := time.Since(t0).Milliseconds()
	draft := ""
	var draftToolCalls []providers.ChatToolCall
	if err != nil {
		failures = append(failures, fmt.Sprintf("small(%s)", err.Error()))
	} else if len(draftResp.Choices) > 0 {
		draft = draftResp.Choices[0].Message.Content
		draftToolCalls = draftResp.Choices[0].Message.ToolCalls
	}
	// A tool-call-only answer is valid output, not an empty draft: an agent
	// asked for tool calls and the model produced exactly that. Judging it as
	// "empty" 502s every tool-using turn.
	if strings.TrimSpace(draft) == "" && len(draftToolCalls) == 0 {
		if err == nil {
			failures = append(failures, "small(empty draft)")
		}
		draft = ""
	}

	// ---- Tool calls bypass judging: picking a tool is a routing decision,
	// not an answer-quality question. Pass them straight through so agent
	// clients (Hermes etc.) keep their tool loop intact.
	var verdict cascadeVerdict
	if len(draftToolCalls) > 0 {
		finalContent = draft
		finalToolCalls = draftToolCalls
		finalModel = small
		finalChannel = draftChannel
		finalFinishReason = "tool_calls"
		route = "tool_call"
		finalUsage = draftResp.Usage
	} else {

		// ---- Phase 2: judge scores the draft ----
		haveVerdict := false
		if draft != "" {
			judgeReq := providers.ChatCompletionRequest{
				Model: judge,
				Messages: []providers.ChatMessage{{
					Role: "user",
					Content: cascadeJudgePrompt +
						"USER's question:\n" + lastUserText(req) +
						"\n\nDRAFT answer:\n" + draft +
						"\n\nScore the draft now. End with the VERDICT line.",
				}},
				// Reasoning models (glm-5.3-flash etc.) burn reasoning tokens
				// before any content; a small budget yields empty content. 2048
				// covers reasoning + verdict; low effort trims the burn.
				MaxTokens:       2048,
				ReasoningEffort: "low",
			}
			tj := time.Now()
			ctx, cancel := context.WithTimeout(r.Context(), cascadeJudgeTimeout)
			jresp, jchannel, jerr := s.providers.ChatCompletionOnModel(ctx, judge, judgeReq)
			cancel()
			verdict.Latency = time.Since(tj).Milliseconds()
			verdict.Channel = jchannel
			if jerr != nil {
				failures = append(failures, fmt.Sprintf("judge(%s)", jerr.Error()))
			} else if len(jresp.Choices) > 0 {
				verdict.Raw = jresp.Choices[0].Message.Content
				verdict.Score, verdict.Reason = parseCascadeVerdict(verdict.Raw)
				haveVerdict = true
			} else {
				failures = append(failures, "judge(empty)")
			}
		}

		// Escalate when: no draft, judge failed to answer, or score < threshold.
		// A missing verdict is treated as score 0 — never silently trust an
		// unjudged draft.
		needEscalate := draft == "" || !haveVerdict || verdict.Score < threshold

		if !needEscalate {
			finalContent = draft
			finalModel = small
			finalChannel = draftChannel
			route = "accept"
			finalUsage = draftResp.Usage
		} else {
			// ---- Phase 3: escalate to the strong model ----
			bigReq := req
			bigReq.Model = big
			bigReq.Stream = false
			if bigReq.MaxTokens > 0 && bigReq.MaxTokens < 1024 {
				bigReq.MaxTokens = 1024
			}
			if bigReq.ReasoningEffort == "" {
				bigReq.ReasoningEffort = "low"
			}
			ctx, cancel := context.WithTimeout(r.Context(), cascadeBigTimeout)
			bresp, bchannel, berr := s.providers.ChatCompletionOnModel(ctx, big, bigReq)
			cancel()
			if berr != nil {
				failures = append(failures, fmt.Sprintf("big(%s)", berr.Error()))
			}
			if berr == nil && len(bresp.Choices) > 0 && (strings.TrimSpace(bresp.Choices[0].Message.Content) != "" || len(bresp.Choices[0].Message.ToolCalls) > 0) {
				finalContent = bresp.Choices[0].Message.Content
				finalToolCalls = bresp.Choices[0].Message.ToolCalls
				if len(finalToolCalls) > 0 {
					finalFinishReason = "tool_calls"
				}
				finalModel = big
				finalChannel = bchannel
				route = "escalated"
				finalUsage = bresp.Usage
			} else if berr == nil {
				failures = append(failures, "big(empty)")
			}
			// Strong model failed or empty: fall back to the draft if any.
			if finalContent == "" && draft != "" {
				finalContent = draft
				finalModel = small
				finalChannel = draftChannel
				route = "degraded_draft"
				degraded = true
				finalUsage = draftResp.Usage
			}
		}

	} // end non-tool-call path

	if finalContent == "" && len(finalToolCalls) == 0 {
		stopHeartbeat()
		if req.Stream {
			fmt.Fprintf(w, "data: %s\n\n", mustJSON(map[string]any{"error": map[string]any{
				"message":    "cascade: all stages failed",
				"type":       "upstream_error",
				"failures":   failures,
				"request_id": requestID,
			}}))
			fmt.Fprint(w, "data: [DONE]\n\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]any{
			"message":    "cascade: all stages failed",
			"type":       "upstream_error",
			"failures":   failures,
			"request_id": requestID,
		}})
		return
	}

	elapsed := time.Since(started).Milliseconds()

	// ---- Observability headers ----
	w.Header().Set("X-Cascade-Route", route)
	w.Header().Set("X-Cascade-Small-Model", small)
	w.Header().Set("X-Cascade-Small-Channel", draftChannel)
	w.Header().Set("X-Cascade-Small-Latency-Ms", fmt.Sprintf("%d", draftLatency))
	w.Header().Set("X-Cascade-Judge-Model", judge)
	w.Header().Set("X-Cascade-Judge-Score", fmt.Sprintf("%d", verdict.Score))
	w.Header().Set("X-Cascade-Judge-Latency-Ms", fmt.Sprintf("%d", verdict.Latency))
	w.Header().Set("X-Cascade-Escalated", boolStr(route == "escalated"))
	w.Header().Set("X-Cascade-Final-Model", finalModel)
	w.Header().Set("X-Cascade-Final-Channel", finalChannel)
	// A uniform name for the model that answered, so a caller can read the
	// same header whichever virtual model it asked (AUTO, council,
	// cascade). The cascade already reports the model in
	// X-Cascade-Final-Model; this is the same value under the common
	// name.
	if mm := strings.TrimSpace(finalModel); mm != "" {
		w.Header().Set("X-Route-Model", mm)
	}
	w.Header().Set("X-Cascade-Threshold", fmt.Sprintf("%d", threshold))
	w.Header().Set("X-Cascade-Latency-Ms", fmt.Sprintf("%d", elapsed))
	if degraded {
		w.Header().Set("X-Cascade-Degraded", "1")
	}
	if len(failures) > 0 {
		w.Header().Set("X-Cascade-Failed", strings.Join(failures, "; "))
	}

	// ---- Persist judgment as distillation supervisor signal ----
	s.recordCascadeEventAsync(requestID, cascadeEventRow{
		Route:          route,
		SmallModel:     small,
		SmallChannel:   draftChannel,
		SmallLatencyMs: draftLatency,
		JudgeModel:     judge,
		JudgeChannel:   verdict.Channel,
		JudgeScore:     verdict.Score,
		JudgeReason:    verdict.Reason,
		JudgeLatencyMs: verdict.Latency,
		BigModel:       big,
		FinalModel:     finalModel,
		FinalChannel:   finalChannel,
		Threshold:      threshold,
		TotalLatencyMs: elapsed,
		FailedStages:   strings.Join(failures, "; "),
		PromptText:     lastUserText(req),
		SmallDraft:     draft,
		FinalAnswer:    finalContent,
	})

	// ---- Build OpenAI-style response ----
	var resp providers.ChatCompletionResponse
	resp.ID = requestID
	resp.Object = "chat.completion"
	resp.Created = time.Now().Unix()
	resp.Model = "cascade"
	resp.Usage = finalUsage
	if resp.Usage.TotalTokens == 0 && (resp.Usage.PromptTokens > 0 || resp.Usage.CompletionTokens > 0) {
		resp.Usage.TotalTokens = resp.Usage.PromptTokens + resp.Usage.CompletionTokens
	}
	type cascadeChoice = struct {
		Index   int `json:"index"`
		Message struct {
			Role             string                   `json:"role"`
			Content          string                   `json:"content"`
			Reasoning        string                   `json:"reasoning,omitempty"`
			ReasoningContent string                   `json:"reasoning_content,omitempty"`
			ToolCallID       string                   `json:"tool_call_id,omitempty"`
			ToolCalls        []providers.ChatToolCall `json:"tool_calls,omitempty"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	}
	var choice cascadeChoice
	choice.Index = 0
	choice.Message.Role = "assistant"
	choice.Message.Content = finalContent
	choice.Message.ToolCalls = finalToolCalls
	choice.FinishReason = finalFinishReason
	resp.Choices = append(resp.Choices, choice)

	stopHeartbeat()
	if req.Stream {
		writeSSECascade(w, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func writeSSECascade(w http.ResponseWriter, resp providers.ChatCompletionResponse) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "streaming unsupported"})
		return
	}
	var toolCalls []providers.ChatToolCall
	content := ""
	if len(resp.Choices) > 0 {
		content = resp.Choices[0].Message.Content
		toolCalls = resp.Choices[0].Message.ToolCalls
	}
	// Tool-call answers stream as one delta carrying the calls, then a
	// finish_reason=tool_calls chunk; agent clients depend on this shape.
	if len(toolCalls) > 0 {
		tcs := make([]map[string]any, 0, len(toolCalls))
		for i, tc := range toolCalls {
			tcs = append(tcs, map[string]any{
				"index": i,
				"id":    tc.ID,
				"type":  "function",
				"function": map[string]string{
					"name":      tc.Function.Name,
					"arguments": tc.Function.Arguments,
				},
			})
		}
		ev := map[string]any{
			"id":      resp.ID,
			"object":  "chat.completion.chunk",
			"created": resp.Created,
			"model":   "cascade",
			"choices": []map[string]any{{
				"index": 0,
				"delta": map[string]any{"tool_calls": tcs},
			}},
		}
		fmt.Fprintf(w, "data: %s\n\n", mustJSON(ev))
		doneTC := map[string]any{
			"id":      resp.ID,
			"object":  "chat.completion.chunk",
			"created": resp.Created,
			"model":   "cascade",
			"choices": []map[string]any{{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": "tool_calls",
			}},
			"usage": resp.Usage,
		}
		fmt.Fprintf(w, "data: %s\n\n", mustJSON(doneTC))
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
		return
	}
	const chunkSize = 256
	runes := []rune(content)
	for i := 0; i < len(runes); i += chunkSize {
		end := i + chunkSize
		if end > len(runes) {
			end = len(runes)
		}
		ev := map[string]any{
			"id":      resp.ID,
			"object":  "chat.completion.chunk",
			"created": resp.Created,
			"model":   "cascade",
			"choices": []map[string]any{{
				"index": 0,
				"delta": map[string]string{"content": string(runes[i:end])},
			}},
		}
		fmt.Fprintf(w, "data: %s\n\n", mustJSON(ev))
		flusher.Flush()
	}
	done := map[string]any{
		"id":      resp.ID,
		"object":  "chat.completion.chunk",
		"created": resp.Created,
		"model":   "cascade",
		"choices": []map[string]any{{
			"index":         0,
			"delta":         map[string]string{},
			"finish_reason": "stop",
		}},
		"usage": resp.Usage,
	}
	fmt.Fprintf(w, "data: %s\n\n", mustJSON(done))
	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}

func boolStr(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// ---- cascade_events persistence (supervisor signal for distillation) ----

type cascadeEventRow struct {
	Route          string
	SmallModel     string
	SmallChannel   string
	SmallLatencyMs int64
	JudgeModel     string
	JudgeChannel   string
	JudgeScore     int
	JudgeReason    string
	JudgeLatencyMs int64
	BigModel       string
	FinalModel     string
	FinalChannel   string
	Threshold      int
	TotalLatencyMs int64
	FailedStages   string
	PromptText     string
	SmallDraft     string
	FinalAnswer    string
}

// ensureCascadeTable runs once at server start (best-effort, non-fatal).
func (s *Server) ensureCascadeTable() {
	if s.billing == nil {
		slog.Warn("cascade_events: billing store not configured, judgments not persisted")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.billing.EnsureCascadeTable(ctx); err != nil {
		slog.Error("cascade_events: ensure table failed", "err", err)
	}
}

func (s *Server) recordCascadeEventAsync(requestID string, row cascadeEventRow) {
	if s.billing == nil {
		return
	}
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("cascade_events insert panic", "err", rec)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ev := billing.CascadeEvent{
			RequestID:      requestID,
			Route:          row.Route,
			SmallModel:     row.SmallModel,
			SmallChannel:   row.SmallChannel,
			SmallLatencyMs: row.SmallLatencyMs,
			JudgeModel:     row.JudgeModel,
			JudgeChannel:   row.JudgeChannel,
			JudgeScore:     row.JudgeScore,
			JudgeReason:    row.JudgeReason,
			JudgeLatencyMs: row.JudgeLatencyMs,
			BigModel:       row.BigModel,
			FinalModel:     row.FinalModel,
			FinalChannel:   row.FinalChannel,
			Threshold:      row.Threshold,
			TotalLatencyMs: row.TotalLatencyMs,
			FailedStages:   row.FailedStages,
			PromptText:     row.PromptText,
			SmallDraft:     row.SmallDraft,
			FinalAnswer:    row.FinalAnswer,
		}
		if err := s.billing.InsertCascadeEvent(ctx, ev); err != nil {
			slog.Warn("cascade_events insert failed", "err", err, "request_id", requestID)
		}
	}()
}
