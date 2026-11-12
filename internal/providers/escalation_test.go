package providers

import (
	"errors"
	"testing"
	"time"
)

func TestEscalateModelCooldown(t *testing.T) {
	r := newTestRegistry(t, "ch-a")
	base := 20 * time.Minute

	cases := []struct {
		streak int
		want   time.Duration
	}{
		{0, base},
		{1, base},
		{2, 40 * time.Minute},
		{3, 80 * time.Minute},
		{4, 2 * time.Hour}, // capped
		{9, 2 * time.Hour}, // still capped
	}
	for _, c := range cases {
		if got := r.escalateModelCooldown(base, c.streak); got != c.want {
			t.Errorf("escalate(streak=%d) = %v, want %v", c.streak, got, c.want)
		}
	}
}

func TestRepeatedThrottleEscalatesAndSuccessResets(t *testing.T) {
	withEnv(t, "CHANNEL_COOLDOWN_PREFIXES", "sensenova-:1200")
	withEnv(t, "CHANNEL_COOLDOWN_SECONDS", "45")
	r := newTestRegistry(t, "sensenova-key-10")
	throttle := errors.New("upstream http 429: rate_limit")

	r.recordModelFailure("sensenova-key-10", "deepseek-flash", time.Millisecond, throttle)
	first := time.Until(r.modelCoolDowns[modelCooldownLocalKey("sensenova-key-10", "deepseek-flash")])

	r.recordModelFailure("sensenova-key-10", "deepseek-flash", time.Millisecond, throttle)
	second := time.Until(r.modelCoolDowns[modelCooldownLocalKey("sensenova-key-10", "deepseek-flash")])

	if second <= first {
		t.Fatalf("second throttle should escalate: first=%v second=%v", first, second)
	}

	// A success clears the streak for that channel.
	r.recordSuccess("sensenova-key-10", time.Millisecond)
	if n := len(r.modelCoolStreak); n != 0 {
		t.Fatalf("streak not cleared after success: %v", r.modelCoolStreak)
	}

	r.recordModelFailure("sensenova-key-10", "deepseek-flash", time.Millisecond, throttle)
	again := time.Until(r.modelCoolDowns[modelCooldownLocalKey("sensenova-key-10", "deepseek-flash")])
	if again > 21*time.Minute {
		t.Fatalf("cooldown should restart from base after a success, got %v", again)
	}
}
