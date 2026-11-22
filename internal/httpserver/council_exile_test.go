package httpserver

import "testing"

// Small samples must not exile a model. This is the regression guard for the
// cold-start death spiral: 3-5 council runs at 40% pinned a model at the 0.05
// selection floor, and a floored model is never selected again, so its rate
// could never recover.
func TestWilsonLowerBenefitsSmallSamples(t *testing.T) {
	// 40 runs at 45% (the beam-free case) must stay above the exile line.
	if got := wilsonLower(0.45, 40); got <= councilExileRate {
		t.Fatalf("wilsonLower(0.45, 40) = %.4f, want > %.2f (small sample must not be exiled)", got, councilExileRate)
	}
	// The Wilson bound itself is deliberately harsh on tiny samples; what
	// protects them is the sample-size gate in councilScore, asserted below.
	if got := wilsonLower(0.40, 5); got >= 0.3 {
		t.Fatalf("wilsonLower(0.40, 5) = %.4f, expected the bound to stay conservative", got)
	}
	// A large sample that is genuinely bad must be exiled.
	if got := wilsonLower(0.20, 200); got >= councilExileRate {
		t.Fatalf("wilsonLower(0.20, 200) = %.4f, want < %.2f", got, councilExileRate)
	}
	// A large sample that is good must not be.
	if got := wilsonLower(0.90, 1000); got < 0.85 {
		t.Fatalf("wilsonLower(0.90, 1000) = %.4f, want >= 0.85", got)
	}
}

func TestCouncilScoreDoesNotFloorThinEvidence(t *testing.T) {
	p := &councilCandidateProfile{
		Observations:        40,
		SuccessRate:         0.45,
		AvgLatency:          3000,
		CouncilObservations: 40,
		CouncilSuccessRate:  0.45,
		CouncilAvgLatency:   3000,
		HasCouncilEvidence:  true,
		CouncilContested:    40,
	}
	if got := councilScore(p); got <= 0.05 {
		t.Fatalf("councilScore(45%%, n=40) = %.4f, want > 0.05 (must not be exiled on thin evidence)", got)
	}
}

func TestCouncilScoreDoesNotFloorTinySample(t *testing.T) {
	p := &councilCandidateProfile{Observations: 5, SuccessRate: 0.40, AvgLatency: 3000}
	if got := councilScore(p); got <= 0.05 {
		t.Fatalf("councilScore(40%%, n=5) = %.4f, want > 0.05 (n=5 is far too thin to exile)", got)
	}
}

func TestCouncilScoreExilesGenuinelyBadModel(t *testing.T) {
	p := &councilCandidateProfile{
		Observations:        300,
		SuccessRate:         0.20,
		AvgLatency:          3000,
		CouncilObservations: 300,
		CouncilSuccessRate:  0.20,
		CouncilAvgLatency:   3000,
		HasCouncilEvidence:  true,
		CouncilContested:    300,
	}
	if got := councilScore(p); got != 0.05 {
		t.Fatalf("councilScore(20%%, n=300) = %.4f, want 0.05", got)
	}
}
