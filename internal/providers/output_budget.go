package providers

import (
	"strings"
	"sync"
)

const (
	defaultReasoningBudgetFloor  = 256
	defaultReasoningBudgetModels = "nex-n2.6"
)

var (
	reasoningBudgetOnce   sync.Once
	reasoningBudgetFloor  int
	reasoningBudgetModels []string
)

func loadReasoningBudgetConfig() {
	reasoningBudgetOnce.Do(func() {
		floor := envIntDefault("REASONING_MIN_OUTPUT_BUDGET", defaultReasoningBudgetFloor)
		if floor < 0 {
			floor = 0
		}
		reasoningBudgetFloor = floor
		raw := envListDefault("REASONING_MIN_OUTPUT_MODELS", defaultReasoningBudgetModels)
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			item = strings.ToLower(strings.TrimSpace(item))
			if item != "" {
				out = append(out, item)
			}
		}
		reasoningBudgetModels = out
	})
}

func modelNeedsReasoningBudgets(model string) bool {
	loadReasoningBudgetConfig()
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return false
	}
	for _, entry := range reasoningBudgetModels {
		if entry == "*" || entry == model {
			return true
		}
		// "nex-*" style prefix match keeps the env list short as new reasoning
		// snapshots appear under the same family name.
		if strings.HasSuffix(entry, "*") && strings.HasPrefix(model, strings.TrimSuffix(entry, "*")) {
			return true
		}
	}
	return false
}

// applyMinOutputBudget raises a too-small max_tokens for models that spend their
// whole output budget on reasoning tokens before emitting any content.
//
// Non-streaming callers get a retry after the fact (see reasoningBudgetExhausted),
// but a stream cannot be retried once deltas went out: the client already saw a
// reasoning-only answer. The floor therefore has to be applied before the
// upstream call. Callers that leave max_tokens unset are untouched — the
// upstream default is already large enough.
func applyMinOutputBudget(req *ChatCompletionRequest) {
	if req == nil || req.MaxTokens <= 0 {
		return
	}
	if !modelNeedsReasoningBudgets(req.Model) {
		return
	}
	loadReasoningBudgetConfig()
	if reasoningBudgetFloor > 0 && req.MaxTokens < reasoningBudgetFloor {
		req.MaxTokens = reasoningBudgetFloor
	}
}
