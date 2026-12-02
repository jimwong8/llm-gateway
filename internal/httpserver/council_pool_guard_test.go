package httpserver

import (
	"testing"
)

func TestCouncilModelUniversePrefersExplicitWhitelist(t *testing.T) {
	got := councilModelUniverse("custom-a, custom-b", "pool-a pool-b pool-c")
	want := []string{"custom-a", "custom-b"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("explicit whitelist should win, got %v want %v", got, want)
	}
}

func TestCouncilModelUniverseFallsBackToAutoPool(t *testing.T) {
	got := councilModelUniverse("   ", " pool-a , pool-b ,")
	want := []string{"pool-a", "pool-b"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("empty whitelist should use the AUTO pool, got %v want %v", got, want)
	}
}

func TestCouncilModelUniverseReadsProcessPoolWhenConfigEmpty(t *testing.T) {
	t.Setenv("DEFAULT_MODEL_POOL", "pool-a, pool-b")
	got := councilModelUniverse("", "")
	if len(got) != 2 || got[0] != "pool-a" || got[1] != "pool-b" {
		t.Fatalf("empty config pool should fall back to process DEFAULT_MODEL_POOL, got %v", got)
	}
}

func TestCouncilModelUniverseKeepsHistoricalDefaultOnlyWhenNoPool(t *testing.T) {
	t.Setenv("DEFAULT_MODEL_POOL", "")
	got := councilModelUniverse("", "")
	want := []string{"deepseek-flash", "glm-5.2", "qwen3.8-flash"}
	if len(got) != len(want) {
		t.Fatalf("expected historical default, got %v", got)
	}
	for i, m := range want {
		if got[i] != m {
			t.Fatalf("expected historical default %v, got %v", want, got)
		}
	}
}

func TestCouncilModelsFromUniverseRejectsOutsidePoolWithoutWhitelist(t *testing.T) {
	got := councilModelsFromUniverse(
		[]string{"outside-x", "pool-a", "pool-a", "pool-b"},
		"",
		"pool-a, pool-b",
	)
	if len(got) != 2 || got[0] != "pool-a" || got[1] != "pool-b" {
		t.Fatalf("outside-pool model should be rejected, got %v", got)
	}
}

func TestCouncilPickAllowedModelRejectsOutsidePool(t *testing.T) {
	got := councilPickAllowedModel("outside-x", "", "pool-a, pool-b", "pool-a, pool-b")
	if got != "pool-a" {
		t.Fatalf("outside-pool synthesizer should fall back to first allowed model, got %q", got)
	}
	if got = councilPickAllowedModel("outside-x", "outside-y", "explicit-z", "pool-a, pool-b"); got != "explicit-z" {
		t.Fatalf("explicit whitelist model should be allowed, got %q", got)
	}
}

func councilPoolTestProfile(model string) *councilCandidateProfile {
	return &councilCandidateProfile{
		Model:               model,
		Bucket:              bucketGeneral,
		SuccessRate:         0.95,
		AvgLatency:          1200,
		Observations:        1000,
		CouncilObservations: 100,
		CouncilSuccessRate:  0.95,
		CouncilContested:    100,
		CouncilAvgLatency:   1200,
		HasCouncilEvidence:  true,
	}
}

func TestCouncilLearnerCannotSelectOutsideAllowedUniverse(t *testing.T) {
	l := &councilLearner{
		enabled:          true,
		allowedModels:    councilModelSet([]string{"alpha-x", "bravo-y", "charlie-z"}),
		staticCandidates: []string{"alpha-x", "bravo-y", "charlie-z"},
		profiles: map[string]map[councilTaskBucket]*councilCandidateProfile{
			"zulu-omega": {bucketGeneral: councilPoolTestProfile("zulu-omega")},
			"alpha-x":    {bucketGeneral: councilPoolTestProfile("alpha-x")},
		},
		isAvailable: func(model string) bool { return true },
	}
	fallback := []string{"alpha-x", "bravo-y", "charlie-z", "zulu-omega"}
	got := l.selectCandidates(bucketGeneral, fallback, 3)
	seen := map[string]bool{}
	for _, m := range got {
		if m == "zulu-omega" {
			t.Fatalf("learned selection escaped the allowed universe: %v", got)
		}
		seen[m] = true
	}
	if !seen["alpha-x"] || !seen["bravo-y"] || !seen["charlie-z"] {
		t.Fatalf("expected the allowed fallback to fill missing seats, got %v", got)
	}
}

func TestCouncilLearnerSynthesizerCannotEscapeAllowedUniverse(t *testing.T) {
	l := &councilLearner{
		enabled:       true,
		allowedModels: councilModelSet([]string{"alpha-x", "bravo-y"}),
		profiles: map[string]map[councilTaskBucket]*councilCandidateProfile{
			"zulu-omega": {bucketGeneral: councilPoolTestProfile("zulu-omega")},
		},
		isAvailable: func(model string) bool { return true },
	}
	if got := l.synthModel(bucketGeneral, "alpha-x"); got != "alpha-x" {
		t.Fatalf("synthesizer selection escaped the allowed universe, got %q", got)
	}
	if got := l.synthModel(bucketGeneral, "zulu-omega"); got != "" {
		t.Fatalf("outside-pool synthesizer fallback should be rejected, got %q", got)
	}
}

func TestCouncilLearnerProbeTargetsCannotEscapeAllowedUniverse(t *testing.T) {
	l := &councilLearner{
		enabled:       true,
		allowedModels: councilModelSet([]string{"alpha-x"}),
		profiles: map[string]map[councilTaskBucket]*councilCandidateProfile{
			"zulu-omega": {bucketGeneral: &councilCandidateProfile{Model: "zulu-omega", Bucket: bucketGeneral, Observations: 0}},
		},
		isAvailable: func(model string) bool { return true },
	}
	for _, target := range l.selectProbeTargets(10) {
		if target.Model == "zulu-omega" {
			t.Fatalf("probe targeting escaped the allowed universe: %+v", target)
		}
	}
}

func TestCouncilProbeExclusionSkipsScarceQuotaModels(t *testing.T) {
	t.Setenv("COUNCIL_PROBE_EXCLUDE_MODELS", "alpha-x")
	l := &councilLearner{
		enabled: true,
		profiles: map[string]map[councilTaskBucket]*councilCandidateProfile{
			"alpha-x":   {bucketGeneral: {Model: "alpha-x", Bucket: bucketGeneral, Observations: 0}},
			"charlie-z": {bucketGeneral: {Model: "charlie-z", Bucket: bucketGeneral, Observations: 0}},
		},
		isAvailable: func(model string) bool { return true },
	}
	sawCharlie := false
	for _, target := range l.selectProbeTargets(50) {
		if target.Model == "alpha-x" {
			t.Fatalf("excluded model was still targeted for probing: %+v", target)
		}
		if target.Model == "charlie-z" {
			sawCharlie = true
		}
	}
	if !sawCharlie {
		t.Fatalf("non-excluded model should still be probeable")
	}
}
