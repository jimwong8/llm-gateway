package providers

import (
	"errors"
	"testing"
	"time"
)

// withEnv sets an env var for the duration of a test.
func withEnv(t *testing.T, key, val string) {
	t.Helper()
	t.Setenv(key, val)
	// invalidate the parsed-prefix cache so the new value is honoured
	cooldownPrefixMu.Lock()
	cooldownPrefixRaw = ""
	cooldownPrefixCache = nil
	cooldownPrefixMu.Unlock()
}

func TestChannelCooldownDurationForLongestPrefixWins(t *testing.T) {
	withEnv(t, "CHANNEL_COOLDOWN_PREFIXES", "sensenova-:1200,opencode-free-:300,sensenova-key-10:900")
	withEnv(t, "CHANNEL_COOLDOWN_SECONDS", "45")

	cases := []struct {
		id   string
		want time.Duration
	}{
		{"sensenova-key-10", 900 * time.Second}, // longest match beats sensenova-
		{"sensenova-key-11", 1200 * time.Second},
		{"SENSENOVA-KEY-12", 1200 * time.Second}, // case-insensitive
		{"opencode-free-k3", 300 * time.Second},
		{"other-channel", 45 * time.Second}, // falls back to the scalar value
		{"", 45 * time.Second},
	}
	for _, c := range cases {
		if got := channelCooldownDurationFor(c.id); got != c.want {
			t.Errorf("channelCooldownDurationFor(%q) = %v, want %v", c.id, got, c.want)
		}
	}
}

func TestChannelCooldownDurationForDefault(t *testing.T) {
	withEnv(t, "CHANNEL_COOLDOWN_PREFIXES", "")
	withEnv(t, "CHANNEL_COOLDOWN_SECONDS", "")
	if got := channelCooldownDurationFor("anything"); got != 30*time.Second {
		t.Fatalf("default cooldown = %v, want 30s", got)
	}
}

func TestChannelCooldownDurationForIgnoresBadRules(t *testing.T) {
	withEnv(t, "CHANNEL_COOLDOWN_PREFIXES", "garbage,:100,neg:-5,zero:0,sensenova-:600")
	withEnv(t, "CHANNEL_COOLDOWN_SECONDS", "45")
	if got := channelCooldownDurationFor("sensenova-key-01"); got != 600*time.Second {
		t.Fatalf("valid rule ignored, got %v", got)
	}
	if got := channelCooldownDurationFor("garbage-x"); got != 45*time.Second {
		t.Fatalf("malformed rule should fall through, got %v", got)
	}
}

func newTestRegistry(t *testing.T, channelIDs ...string) *Registry {
	t.Helper()
	r := &Registry{
		providers:     map[string]Provider{},
		channelModels: map[string][]Provider{},
		channelNext:   map[string]uint64{},
		channelModelIDs: map[string][]string{
			"model-a": channelIDs,
		},
		states:           map[string]*providerState{},
		coolDowns:        map[string]time.Time{},
		modelCoolDowns:   map[string]time.Time{},
		failureThreshold: 2,
		openInterval:     time.Minute,
	}
	return r
}

func TestChannelForModelAtSkipsCoolingChannels(t *testing.T) {
	r := newTestRegistry(t, "ch-a", "ch-b", "ch-c")
	r.mu.Lock()
	r.markModelCooldownLocked("ch-a", "model-a", time.Minute)
	r.markChannelCooldownLocked("ch-b", time.Minute)
	r.mu.Unlock()

	got, ok := r.ChannelForModelAt("model-a", 0)
	if !ok || got != "ch-c" {
		t.Fatalf("ChannelForModelAt = (%q,%v), want ch-c", got, ok)
	}

	// every channel cooled -> no candidate
	r.mu.Lock()
	r.markModelCooldownLocked("ch-c", "model-a", time.Minute)
	r.mu.Unlock()
	if got, ok := r.ChannelForModelAt("model-a", 0); ok {
		t.Fatalf("expected no channel, got %q", got)
	}
}

func TestModelCooldownIsPerModelNotPerChannel(t *testing.T) {
	r := newTestRegistry(t, "ch-a")
	r.mu.Lock()
	r.markModelCooldownLocked("ch-a", "glm-5.2", time.Minute)
	r.mu.Unlock()

	if !r.isModelCoolingDown("ch-a", "glm-5.2") {
		t.Fatal("glm-5.2 should be cooling down on ch-a")
	}
	if r.isModelCoolingDown("ch-a", "sensenova-6.8-flash-lite") {
		t.Fatal("sibling model on the same channel must stay available")
	}
	if r.isChannelCoolingDown("ch-a") {
		t.Fatal("channel-level cooldown must not be set by a model-level throttle")
	}
}

func TestRecordModelFailureScopesThrottleToModel(t *testing.T) {
	r := newTestRegistry(t, "sensenova-key-10")
	withEnv(t, "CHANNEL_COOLDOWN_PREFIXES", "sensenova-:600")
	withEnv(t, "CHANNEL_COOLDOWN_SECONDS", "45")

	r.recordModelFailure("sensenova-key-10", "glm-5.2", 10*time.Millisecond,
		errors.New(`upstream http 429: {"error":{"message":"rps exhausted","code":8}}`))

	if !r.isModelCoolingDown("sensenova-key-10", "glm-5.2") {
		t.Fatal("429 should cool the (channel, model) pair")
	}
	if r.isChannelCoolingDown("sensenova-key-10") {
		t.Fatal("429 must not cool the whole channel")
	}
	until := r.modelCoolDowns[modelCooldownLocalKey("sensenova-key-10", "glm-5.2")]
	if d := time.Until(until); d < 9*time.Minute || d > 11*time.Minute {
		t.Fatalf("cooldown duration = %v, want ~10m from the prefix rule", d)
	}
}

func TestRecordModelFailureNonThrottleOpensCircuit(t *testing.T) {
	r := newTestRegistry(t, "ch-a")
	r.recordModelFailure("ch-a", "model-a", time.Millisecond, errors.New("boom"))
	r.recordModelFailure("ch-a", "model-a", time.Millisecond, errors.New("boom"))
	if !r.IsProviderOpen("ch-a") {
		t.Fatal("non-throttle failures should still count toward the circuit breaker")
	}
	if r.isModelCoolingDown("ch-a", "model-a") {
		t.Fatal("non-throttle failure must not set a model cooldown")
	}
}
