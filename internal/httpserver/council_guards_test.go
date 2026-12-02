package httpserver

import "testing"

// Regression cover for the two content guards added after the 2026-11-22
// production council defects:
//  1. a relay answered HTTP 200 with an upstream billing body ("Your quota is
//     exhausted ... USDT balance") and the whole council replied with it;
//  2. the no-synthesis path returned a candidate's leaked internal reasoning
//     ("We need ... I'll start ...") as the final answer.
func TestCouncilLooksLikeBillingError(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"invoice body", "Your quota is exhausted.\n\nAPI key status: exceeded\nUSDT balance: -0.000959", true},
		{"short quota+usdt", "quota exceeded, usdt", true},
		{"rate limit header style", "Rate limit exceeded: free-models-per-day-high-balance.", true},
		{"real answer mentioning quota", "配额(quota)与账户余额(balance)是两回事：扩容只需在容器内执行 resize2fs，不需要额外额度。这里 quota 指限额而非账单。", false},
		{"empty", "", false},
	}
	for _, c := range cases {
		if got := councilLooksLikeBillingError(c.in); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestCouncilLooksLikeReasoningLeak(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"plan dump", "We need answer Chinese. Need design scheme. First we should consider CPU limits.", true},
		{"action preamble", "I'll start by exploring the repository structure to locate the relevant code.", true},
		{"real answer", "给 LXC 容器扩容后需在容器内执行 resize2fs（ext4）或 xfs_growfs（XFS）。", false},
		{"long answer starting with we need is not flagged", "we need to be careful here. " + repeatRunes("扩", 7000), false},
	}
	for _, c := range cases {
		if got := councilLooksLikeReasoningLeak(c.in); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestCouncilAnswerDefectOrdering(t *testing.T) {
	clean := councilAnswer{Content: "扩容后执行 resize2fs 即可。"}
	billing := councilAnswer{Content: "Your quota is exhausted. USDT balance: -1"}
	reasoning := councilAnswer{Content: "We need answer user. Let me start by checking."}
	if councilAnswerDefect(clean) != 0 || councilAnswerDefect(billing) != 1 || councilAnswerDefect(reasoning) != 2 {
		t.Fatalf("defect ranking broken: clean=%d billing=%d reasoning=%d",
			councilAnswerDefect(clean), councilAnswerDefect(billing), councilAnswerDefect(reasoning))
	}
}

func repeatRunes(s string, n int) string {
	out := make([]byte, 0, n*len(s))
	for i := 0; i < n; i++ {
		out = append(out, s...)
	}
	return string(out)
}
