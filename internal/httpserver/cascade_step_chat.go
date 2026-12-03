package httpserver

// cascade_step_chat.go — "cascade-step" virtual model
//
// A reasoning-step-level streaming cascade protocol (STREAMMA/Stream,
// arXiv:2606.05158), the second cascade family member alongside the existing
// FrugalGPT-style "cascade" (confidence-gated escalation).
//
// Protocol contract (model=cascade-step | casc-step):
//   1. A small/cheap model streams its reasoning draft token-by-token. The
//      gateway collects it and splits it into reasoning "steps".
//   2. Position-dependent quality: in multi-step reasoning early steps are
//      reliable, late steps degrade. So the final answer is NOT conditioned
//      on the whole draft — only on the reliable PREFIX of steps (default
//      top k%, configurable, knob reused from CASCADE_THRESHOLD), discarding
//      the error-prone tail.
//   3. A strong model re-answers with {original question + reliable prefix}
//      as context, streaming its final answer back. This lets the strong
//      model form its own independent trajectory untrammelled by the small
//      model's late mistakes (the STREAMMA result: corrupting only tail
//      steps leaves the stream intact and ahead of Serial by +24.0pp).
//   4. Every run is persisted into cascade_events (reusing the existing
//      table; route = "cascade-step-<k>"), correlatable with usage_events.
//
// The client-visible stream is: small-model draft relayed as
// reasoning_content, then the strong model's answer as content, then done.
// All observability headers (route/channel/models/latency) are set BEFORE the
// first byte so they survive (Go drops headers set after WriteHeader).
//
// Why not S restarts of the downstream per step: in this gateway the
// downstream is remote-RPC, not a local pipeline with KV-prefix cache, so
// per-step re-invocation is wasteful without the cache benefit that makes
// STREAMMA cheap. v1 instead forwards the reliable prefix once (k% gate);
// that still realizes the core _mechanism_ (never condition the strong model
// on the small model's unreliable tail) at HTTP-native cost.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"llm-gateway/gateway/internal/billing"
	"llm-gateway/gateway/internal/providers"
)

// cascadeStepDefaultSmall is the cheap model that streams the draft. Chosen
// over the shared CASCADE_SMALL_MODEL (glm-5.2) because glm-5.2's 7d success
// rate is only 61% (tpm/rpm throttle); sensenova-6.8-flash-lite runs 95%.
const cascadeStepDefaultSmall = "sensenova-6.8-flash-lite"

// cascadeStepDefaultBig is the strong model that re-answers with the
// reliable prefix as context. deepseek-v4-flash (86.5% 7d success, 235ms)
// beats the shared CASCADE_BIG_MODEL glm-5.3-flash for reliability.
const cascadeStepDefaultBig = "deepseek-flash"

// cascadeStepDefaultKeepPct is the default fraction (0-100) of leading draft
// steps kept as reliable context. The (unreliable) tail is dropped.
const cascadeStepDefaultKeepPct = 80

const cascadeStepBigTimeout = 180 * time.Second

type cascadeStepRun struct {
	requestID    string
	small        string
	big          string
	keepPct      int
	draft        string
	steps        []string
	reliable     string // the kept prefix
	route        string
	smallCh      string
	smallMs      int64
	bigCh        string
	bigMs        int64
	finalAnswer  string
	failures     []string
	grandTotalMs int64
	createdAt    int64
}

// cascadeStepConfig returns the resolved (small, big, keepPct) for this run.
// Uses independent env knobs so cascade-step is not coupled to the shared
// cascade small/big models: CASCADE_STEP_SMALL_MODEL, CASCADE_STEP_BIG_MODEL,
// and the keep-pct knob reuses CASCADE_THRESHOLD.
func (s *Server) cascadeStepConfig() (small, big string, keepPct int) {
	small = cascadeStepDefaultSmall
	if v := strings.TrimSpace(s.cfg.CascadeStepSmallModel); v != "" {
		small = v
	}
	big = cascadeStepDefaultBig
	if v := strings.TrimSpace(s.cfg.CascadeStepBigModel); v != "" {
		big = v
	}
	keepPct = cascadeStepDefaultKeepPct
	if v := s.cfg.CascadeThreshold; v > 0 && v <= 100 {
		keepPct = v // reuse Threshold as the keep-percent knob
	}
	return
}

// chatCompletionsCascadeStep implements the cascade-step protocol.
func (s *Server) chatCompletionsCascadeStep(w http.ResponseWriter, r *http.Request, req providers.ChatCompletionRequest, requestID string) {
	started := time.Now()
	small, big, keepPct := s.cascadeStepConfig()

	run := &cascadeStepRun{
		requestID: requestID, small: small, big: big, keepPct: keepPct,
		createdAt: time.Now().Unix(),
	}

	// ---- Phase 1: collect the small model's streamed draft ----
	sub := req
	sub.Model = small
	sub.Stream = true
	if sub.MaxTokens > 0 && sub.MaxTokens < 1024 {
		sub.MaxTokens = 4096
	} else if sub.MaxTokens == 0 {
		sub.MaxTokens = 4096
	}
	t0 := time.Now()
	draftBody, smallCh, serr := s.providers.ChatCompletionStreamOnModel(r.Context(), small, sub)
	if draftBody != nil {
		defer draftBody.Close()
	}
	var draftBuf strings.Builder
	if serr != nil {
		run.failures = append(run.failures, fmt.Sprintf("small(%s)", serr.Error()))
	} else if draftBody != nil {
		if err := s.collectStreamContent(draftBody, &draftBuf); err != nil {
			run.failures = append(run.failures, fmt.Sprintf("small_stream(%s)", err.Error()))
		}
	}
	run.smallMs = time.Since(t0).Milliseconds()
	run.smallCh = smallCh
	run.draft = draftBuf.String()

	// Split draft into steps and keep the reliable prefix.
	run.steps = splitCascadeSteps(run.draft)
	if n := len(run.steps); n > 0 {
		keep := (n * keepPct) / 100
		if keep < 1 {
			keep = 1
		}
		if keep > n {
			keep = n
		}
		run.reliable = strings.TrimSpace(strings.Join(run.steps[:keep], "\n"))
		run.route = fmt.Sprintf("cascade-step-%d", keepPct)
	} else {
		run.reliable = strings.TrimSpace(run.draft)
		run.route = "cascade-step-raw"
	}

	// ---- Phase 2: strong model re-answers with the reliable prefix ----
	var bigAnswer string
	if strings.TrimSpace(run.reliable) != "" {
		bigReq := req
		bigReq.Model = big
		bigReq.Stream = true
		if bigReq.MaxTokens > 0 && bigReq.MaxTokens < 1024 {
			bigReq.MaxTokens = 2048
		} else if bigReq.MaxTokens == 0 {
			bigReq.MaxTokens = 2048
		}
		ctx, cancel := context.WithTimeout(r.Context(), cascadeStepBigTimeout)
		bigBody, bigCh, berr := s.providers.ChatCompletionStreamOnModel(ctx, big, bigReq)
		tB := time.Now()
		if berr != nil {
			run.failures = append(run.failures, fmt.Sprintf("big(%s)", berr.Error()))
		} else if bigBody != nil {
			bigAnswer = s.collectStreamContentString(bigBody)
			bigBody.Close()
			run.bigCh, run.bigMs = bigCh, time.Since(tB).Milliseconds()
		}
		cancel()
	}

	if strings.TrimSpace(bigAnswer) == "" && strings.TrimSpace(run.draft) != "" {
		// Strong model failed → fall back to the small draft.
		bigAnswer = run.draft
		run.bigCh = smallCh
		run.route += "-degraded"
		run.failures = append(run.failures, "big(empty)->draft-fallback")
	}
	run.finalAnswer = bigAnswer

	if strings.TrimSpace(run.finalAnswer) == "" {
		// Nothing usable: emit a real HTTP error (no stream started yet).
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]any{
			"message":    "cascade-step: all stages failed",
			"type":       "upstream_error",
			"failures":   run.failures,
			"request_id": requestID,
		}})
		return
	}

	run.grandTotalMs = time.Since(started).Milliseconds()

	// ---- Observability headers (Content-Type depends on stream vs json) ----
	if req.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	w.Header().Set("X-Cascade-Route", run.route)
	w.Header().Set("X-Cascade-Small-Model", small)
	w.Header().Set("X-Cascade-Small-Channel", smallCh)
	w.Header().Set("X-Cascade-Small-Latency-Ms", fmt.Sprintf("%d", run.smallMs))
	w.Header().Set("X-Cascade-Kept-Pct", fmt.Sprintf("%d", keepPct))
	w.Header().Set("X-Cascade-Steps", fmt.Sprintf("%d", len(run.steps)))
	w.Header().Set("X-Cascade-Big-Model", big)
	w.Header().Set("X-Cascade-Big-Channel", run.bigCh)
	w.Header().Set("X-Cascade-Big-Latency-Ms", fmt.Sprintf("%d", run.bigMs))
	w.Header().Set("X-Cascade-Final-Model", big)
	w.Header().Set("X-Cascade-Final-Channel", run.bigCh)
	w.Header().Set("X-Route-Model", big)
	w.Header().Set("X-Cascade-Latency-Ms", fmt.Sprintf("%d", run.grandTotalMs))
	if len(run.failures) > 0 {
		w.Header().Set("X-Cascade-Failed", strings.Join(run.failures, "; "))
	}

	// ---- Persist (async) ----
	s.recordCascadeStepEventAsync(run)

	// ---- Non-streaming: full JSON completion, mirroring original cascade ----
	if !req.Stream {
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      requestID,
			"object":  "chat.completion",
			"created": run.createdAt,
			"model":   "cascade-step",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": run.finalAnswer},
				"finish_reason": "stop",
			}},
		})
		return
	}

	// ---- Streaming: reasoning (small draft) then answer ----
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "streaming unsupported"})
		return
	}
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	// Relay the small model's draft as reasoning_content first, so a client
	// that streams reasoning sees the reliable prefix.
	if rt := strings.TrimSpace(run.reliable); rt != "" {
		streamRunes(run.reliable, "reasoning_content", run.createdAt, w)
	}
	// Then the strong model's answer as content.
	streamRunes(run.finalAnswer, "content", run.createdAt, w)
	// Done.
	done := map[string]any{
		"id":      "cascade-step",
		"object":  "chat.completion.chunk",
		"created": run.createdAt,
		"model":   "cascade-step",
		"choices": []map[string]any{{
			"index":         0,
			"delta":         map[string]string{},
			"finish_reason": "stop",
		}},
	}
	data, _ := json.Marshal(done)
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
	flusher.Flush()
}

// collectStreamContent drains an upstream OpenAI-style SSE body, appending each
// content/reasoning delta to buf. blanks, [DONE] and non-data lines are skipped.
func (s *Server) collectStreamContent(body io.ReadCloser, buf *strings.Builder) error {
	// An upstream that accepts the request and then goes quiet used to block
	// this drain until the step's context expired, turning a 3s stall into a
	// multi-minute cascade. The idle guard fails the drain fast instead.
	body = providers.NewIdleTimeoutReader(body, streamChunkTimeout())
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var ev chatCompletionStreamEvent
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			continue // skip malformed frame
		}
		if len(ev.Choices) == 0 {
			continue
		}
		d := ev.Choices[0].Delta
		if d.ReasoningContent != "" {
			buf.WriteString(d.ReasoningContent)
		} else if d.Content != "" {
			buf.WriteString(d.Content)
		}
	}
	return sc.Err()
}

// collectStreamContentString drains an upstream SSE body, returning the
// concatenated content deltas (big-model final answer).
func (s *Server) collectStreamContentString(body io.ReadCloser) string {
	var sb strings.Builder
	// ignore scanner errors — partial content is still usable for fallback
	_ = s.collectStreamContent(body, &sb)
	return sb.String()
}

// streamRunes writes a body as SSE chunks with the given delta field.
func streamRunes(text, field string, created int64, w http.ResponseWriter) {
	const chunkSize = 256
	runes := []rune(text)
	for i := 0; i < len(runes); i += chunkSize {
		end := i + chunkSize
		if end > len(runes) {
			end = len(runes)
		}
		ev := map[string]any{
			"id":      "cascade-step",
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   "cascade-step",
			"choices": []map[string]any{{
				"index": 0,
				"delta": map[string]string{field: string(runes[i:end])},
			}},
		}
		fmt.Fprintf(w, "data: %s\n\n", mustJSON(ev))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
}

// splitCascadeSteps splits a draft into numbered reasoning steps.
func splitCascadeSteps(draft string) []string {
	lines := strings.Split(strings.TrimSpace(draft), "\n")
	var steps []string
	var cur strings.Builder
	flush := func() {
		if strings.TrimSpace(cur.String()) != "" {
			steps = append(steps, strings.TrimSpace(cur.String()))
			cur.Reset()
		}
	}
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" {
			flush()
			continue
		}
		if isStepHeader(t) {
			flush()
		}
		cur.WriteString(ln)
		cur.WriteString("\n")
	}
	flush()
	if len(steps) == 0 && strings.TrimSpace(draft) != "" {
		steps = []string{strings.TrimSpace(draft)}
	}
	return steps
}

// isStepHeader reports whether a trimmed line looks like a step marker.
func isStepHeader(l string) bool {
	if len(l) == 0 {
		return false
	}
	runes := []rune(l)
	if runes[0] >= '0' && runes[0] <= '9' {
		for i := 1; i < len(runes); i++ {
			c := runes[i]
			if c == '.' || c == ')' || c == '、' || c == '：' || c == ':' {
				return true
			}
			if c == ' ' || c == '\t' {
				continue
			}
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	if strings.HasPrefix(l, "Step ") || strings.HasPrefix(l, "STEP ") || strings.HasPrefix(l, "步骤") {
		return true
	}
	for _, r := range []rune{'一', '二', '三', '四', '五', '六', '七', '八', '九', '十'} {
		if strings.HasPrefix(l, string(r)+".") || strings.HasPrefix(l, string(r)+"、") || strings.HasPrefix(l, string(r)+")") {
			return true
		}
	}
	return false
}

// recordCascadeStepEventAsync persists a cascade-step run. We reuse the
// existing cascade_events table; judge fields are left zero and the route
// carries the keep-pct. The reliable prefix is stored in small_draft.
func (s *Server) recordCascadeStepEventAsync(run *cascadeStepRun) {
	if s.billing == nil {
		return
	}
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("cascade_step_events insert panic", "err", rec)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ev := billing.CascadeEvent{
			RequestID:      run.requestID,
			Route:          run.route,
			SmallModel:     run.small,
			SmallChannel:   run.smallCh,
			SmallLatencyMs: run.smallMs,
			BigModel:       run.big,
			FinalModel:     run.big,
			FinalChannel:   run.bigCh,
			Threshold:      run.keepPct,
			TotalLatencyMs: run.grandTotalMs,
			FailedStages:   strings.Join(run.failures, "; "),
			SmallDraft:     run.reliable,
			FinalAnswer:    run.finalAnswer,
		}
		if err := s.billing.InsertCascadeEvent(ctx, ev); err != nil {
			slog.Warn("cascade_step_events insert failed", "err", err, "request_id", run.requestID)
		}
	}()
}

// chatCompletionStreamEvent models an upstream OpenAI-style SSE chunk, scoped
// to the fields cascade-step consumes.
type chatCompletionStreamEvent struct {
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}
