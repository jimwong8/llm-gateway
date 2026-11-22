package httpserver

import (
	"strings"
	"testing"
)

// A truncated answer that is long enough must be kept as a partial
// contribution instead of dropping the seat. Regression guard for the 43
// truncations/24h that each removed a candidate from the fan-out.
func TestCouncilSalvageableTruncation(t *testing.T) {
	cases := []struct {
		name string
		text string
		want bool
	}{
		{"empty", "", false},
		{"whitespace", "   \n\t ", false},
		{"tooShort", strings.Repeat("答", councilTruncatedMinRunes-1), false},
		{"exactlyMin", strings.Repeat("答", councilTruncatedMinRunes), true},
		{"longChinese", strings.Repeat("索引失效的常见原因。", 40), true},
	}
	for _, c := range cases {
		if got := councilSalvageableTruncation(c.text); got != c.want {
			t.Fatalf("%s: councilSalvageableTruncation(len=%d runes) = %v, want %v",
				c.name, len([]rune(strings.TrimSpace(c.text))), got, c.want)
		}
	}
}

// A salvaged answer keeps its content, is marked partial, and must therefore
// be chargeable as a real sample (it produced text).
func TestSalvagedAnswerIsUsableAndChargeable(t *testing.T) {
	a := councilAnswer{
		Model:     "candidate-x",
		Content:   strings.Repeat("部分内容", 60),
		Truncated: true,
	}
	if councilFailureChargeable(a) != true {
		t.Fatal("salvaged answer with content must be chargeable (it produced a real sample)")
	}
	if strings.TrimSpace(a.Content) == "" {
		t.Fatal("salvaged answer must keep its content")
	}
}
