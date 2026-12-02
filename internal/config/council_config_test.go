package config

import "testing"

func TestCouncilCandidatesEmptyEnvFollowsAutoPool(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{name: "empty means no override", value: "", want: ""},
		{name: "explicit whitelist is preserved", value: "a,b", want: "a,b"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("COUNCIL_CANDIDATES", tc.value)
			if got := Load().CouncilCandidates; got != tc.want {
				t.Fatalf("CouncilCandidates=%q want %q", got, tc.want)
			}
		})
	}
}
