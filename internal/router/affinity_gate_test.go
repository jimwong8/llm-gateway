package router

import (
	"testing"

	"llm-gateway/gateway/internal/providers"
)

// 粘性 pin 指向一个当前没有可用渠道的模型时必须让位, 否则 longcat 这类
// 按小时记额度的成员在被 pin 住后, 桶一空就每个请求都 429。
func TestPrefixAffinitySkipsUnavailableModel(t *testing.T) {
	r := newAffinityRouter(t)
	r.SetPrefixFamilyAffinity(true)

	req := providers.ChatCompletionRequest{Model: "AUTO", RouteMode: "auto", PrefixFamily: "pf_gate_x"}

	// 第一次决定会建立 pin
	d1 := r.Decide(req)
	if d1.Model == "" {
		t.Fatal("empty model decision")
	}
	pinned := d1.Model

	// 所有渠道可用 → 同一个 prefix 继续命中同一个模型
	r.SetModelAvailabilityCheck(func(model string) bool { return true })
	d2 := r.Decide(req)
	if d2.Model != pinned {
		t.Fatalf("pin should be honored: want %q got %q", pinned, d2.Model)
	}

	// 被 pin 的模型没有可用渠道 → pin 必须让位
	r.SetModelAvailabilityCheck(func(model string) bool { return model != pinned })
	d3 := r.Decide(req)
	if d3.Model == pinned {
		t.Fatalf("pin to unavailable model must be skipped, still got %q", d3.Model)
	}
}
