package providers

import "testing"

func TestApplyMinOutputBudgetRaisesTinyReasoningBudget(t *testing.T) {
	req := ChatCompletionRequest{Model: "nex-n2.6", MaxTokens: 16}
	applyMinOutputBudget(&req)
	if req.MaxTokens != defaultReasoningBudgetFloor {
		t.Fatalf("max_tokens = %d, want floor %d", req.MaxTokens, defaultReasoningBudgetFloor)
	}
}

func TestApplyMinOutputBudgetLeavesUnsetBudgetAlone(t *testing.T) {
	req := ChatCompletionRequest{Model: "nex-n2.6"}
	applyMinOutputBudget(&req)
	if req.MaxTokens != 0 {
		t.Fatalf("max_tokens = %d, want 0 (upstream default)", req.MaxTokens)
	}
}

func TestApplyMinOutputBudgetKeepsLargeBudget(t *testing.T) {
	req := ChatCompletionRequest{Model: "nex-n2.6", MaxTokens: 4096}
	applyMinOutputBudget(&req)
	if req.MaxTokens != 4096 {
		t.Fatalf("max_tokens = %d, want 4096 untouched", req.MaxTokens)
	}
}

func TestApplyMinOutputBudgetIgnoresOtherModels(t *testing.T) {
	req := ChatCompletionRequest{Model: "glm-5.3-flash", MaxTokens: 16}
	applyMinOutputBudget(&req)
	if req.MaxTokens != 16 {
		t.Fatalf("max_tokens = %d, want 16 untouched for a non-listed model", req.MaxTokens)
	}
}

func TestModelNeedsReasoningBudgetsPrefixMatch(t *testing.T) {
	loadReasoningBudgetConfig()
	saved := reasoningBudgetModels
	reasoningBudgetModels = []string{"nex-*"}
	defer func() { reasoningBudgetModels = saved }()

	if !modelNeedsReasoningBudgets("nex-n2.7") {
		t.Fatal("prefix entry should match a newer snapshot of the same family")
	}
	if modelNeedsReasoningBudgets("deepseek-v4.1-flash") {
		t.Fatal("unrelated model must not match")
	}
}
