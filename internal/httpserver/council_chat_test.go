package httpserver

import "testing"

// A candidate that failed because of the TRANSPORT must not be charged to the
// model's learned quality: councilScore() returns the 0.05 selection floor for
// any model whose council success rate is under 0.5, so one throttled run
// would permanently exile an innocent model.
//
// Measured 2026-11-22: an openai-provider circuit left three of four council
// candidates failing with "channel rate gate: no available channel"; all three
// were being recorded as quality failures.
//
// Classification is inverted on purpose: only the council's own three labels
// count as model behaviour, everything else is treated as transport. Substring
// matching on error text was rejected in review — upstream wording changes
// silently, and broad markers misfire.
func TestCouncilFailureChargeable(t *testing.T) {
	cases := []struct {
		name   string
		answer councilAnswer
		want   bool
		reason string
	}{
		{
			name:   "produced content is always a quality sample",
			answer: councilAnswer{Content: "found a bug in line 12"},
			want:   true,
			reason: "a real answer says something about the model",
		},
		{
			name:   "empty content is the model",
			answer: councilAnswer{Error: "empty content"},
			want:   true,
			reason: "the model answered nothing",
		},
		{
			name:   "truncated is the model",
			answer: councilAnswer{Error: "truncated (finish_reason=length)"},
			want:   true,
			reason: "the model spent its budget without emitting an answer",
		},
		{
			name:   "reasoning only is the model",
			answer: councilAnswer{Error: "answered from reasoning only"},
			want:   true,
			reason: "a reasoning-only answer is still the model's own behaviour",
		},
		{
			name:   "rate gate is transport",
			answer: councilAnswer{Error: "channel rate gate: no available channel"},
			want:   false,
			reason: "no channel was granted; the model was never asked",
		},
		{
			name:   "5h budget gate is transport",
			answer: councilAnswer{Error: "channel rate gate: 5h call budget exhausted for ch-3"},
			want:   false,
			reason: "budget exhaustion is an operator limit, not model quality",
		},
		{
			name:   "circuit breaker is transport",
			answer: councilAnswer{Error: "provider circuit open: openai until 2026-11-22T01:01:27Z"},
			want:   false,
			reason: "the provider was down for everyone",
		},
		{
			name:   "upstream deadline is transport",
			answer: councilAnswer{Error: "read provider response: context deadline exceeded"},
			want:   false,
			reason: "the upstream did not answer in time",
		},
		{
			name:   "upstream 429 is transport",
			answer: councilAnswer{Error: "upstream returned status 429"},
			want:   false,
			reason: "429 is throttling, not a quality verdict",
		},
		{
			name:   "unknown failure defaults to transport",
			answer: councilAnswer{Error: "some new upstream error we have not seen"},
			want:   false,
			reason: "unrecognised failures must not exile a model; global SuccessRate still records real failures",
		},
		{
			name:   "empty error and empty content is not charged",
			answer: councilAnswer{},
			want:   false,
			reason: "nothing to attribute",
		},
		{
			name:   "model label with surrounding whitespace still matches",
			answer: councilAnswer{Error: "  empty content  "},
			want:   true,
			reason: "the council trims before storing",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := councilFailureChargeable(c.answer); got != c.want {
				t.Fatalf("councilFailureChargeable(content=%q, err=%q) = %v, want %v — %s",
					c.answer.Content, c.answer.Error, got, c.want, c.reason)
			}
		})
	}
}
