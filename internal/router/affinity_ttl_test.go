package router

import (
	"testing"
	"time"
)

func affinityRouter(ttl time.Duration) *Router {
	r := New("p", "m")
	r.SetPrefixFamilyAffinity(true)
	r.affinityTTL = ttl
	return r
}

func TestAffinityPinSetAndReadBack(t *testing.T) {
	r := affinityRouter(time.Hour)
	r.prefixAffinityPin("pf1_a", "model-a")
	if got := r.prefixAffinity["pf1_a"]; got != "model-a" {
		t.Fatalf("want pin model-a, got %q", got)
	}
	// A second selection must keep the original pin.
	r.prefixAffinityPin("pf1_a", "model-b")
	if got := r.prefixAffinity["pf1_a"]; got != "model-a" {
		t.Fatalf("pin was replaced: %q", got)
	}
}

func TestAffinityPinExpiresLocally(t *testing.T) {
	r := affinityRouter(20 * time.Millisecond)
	r.prefixAffinityPin("pf1_a", "model-a")

	// Age the entry instead of sleeping through the TTL.
	r.affinityAt["pf1_a"] = time.Now().Add(-time.Hour)

	r.affinityMu.RLock()
	at := r.affinityAt["pf1_a"]
	ttl := r.affinityTTL
	r.affinityMu.RUnlock()

	if time.Since(at) <= ttl {
		t.Fatal("test setup did not age the pin")
	}
	// Re-pinning an expired entry must move to the new model.
	r.prefixAffinityPin("pf1_a", "model-b")
	if got := r.prefixAffinity["pf1_a"]; got != "model-b" {
		t.Fatalf("expired pin was not replaced, got %q", got)
	}
}

func TestAffinityReadDoesNotRenew(t *testing.T) {
	r := affinityRouter(time.Hour)
	r.prefixAffinityPin("pf1_a", "model-a")
	old := time.Now().Add(-30 * time.Minute)
	r.affinityAt["pf1_a"] = old

	for i := 0; i < 3; i++ {
		if got := r.prefixAffinityPin("pf1_a", "model-a"); got != "model-a" {
			t.Fatalf("unexpected pin %q", got)
		}
	}
	if !r.affinityAt["pf1_a"].Equal(old) {
		t.Fatal("repeated reads renewed the pin: a management read must not extend its life")
	}
}

func TestClearAffinityDropsLocalAndShared(t *testing.T) {
	r := affinityRouter(time.Hour)
	deleted := ""
	r.SetAffinityDelete(func(family string) { deleted = family })
	r.prefixAffinityPin("pf1_a", "model-a")

	r.ClearAffinity("pf1_a")

	if _, ok := r.prefixAffinity["pf1_a"]; ok {
		t.Fatal("local pin survived ClearAffinity")
	}
	if _, ok := r.affinityAt["pf1_a"]; ok {
		t.Fatal("local pin timestamp survived ClearAffinity")
	}
	if deleted != "pf1_a" {
		t.Fatalf("shared delete hook not called, got %q", deleted)
	}
	// After clearing, the next selection is free to pin a different model.
	r.prefixAffinityPin("pf1_a", "model-b")
	if got := r.prefixAffinity["pf1_a"]; got != "model-b" {
		t.Fatalf("re-pin after clear failed, got %q", got)
	}
}

func TestClearAffinityIgnoresBlankFamily(t *testing.T) {
	r := affinityRouter(time.Hour)
	called := false
	r.SetAffinityDelete(func(string) { called = true })
	r.ClearAffinity("   ")
	if called {
		t.Fatal("blank family must not reach the shared delete hook")
	}
}
