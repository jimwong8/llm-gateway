package providers

import (
	"errors"
	"testing"
	"time"
)

func TestSuccessOnChannelClearsModelCooldown(t *testing.T) {
	withEnv(t, "CHANNEL_COOLDOWN_PREFIXES", "sensenova-:1200")
	withEnv(t, "CHANNEL_COOLDOWN_SECONDS", "45")
	r := newTestRegistry(t, "sensenova-key-10", "sensenova-key-11")

	r.recordModelFailure("sensenova-key-10", "deepseek-flash", time.Millisecond, errors.New("upstream http 429: rate_limit"))
	if !r.isModelCoolingDown("sensenova-key-10", "deepseek-flash") {
		t.Fatal("precondition: pair should be cooling")
	}

	// The key answers again -> the pair must stop being skipped immediately.
	r.recordSuccess("sensenova-key-10", 5*time.Millisecond)
	if r.isModelCoolingDown("sensenova-key-10", "deepseek-flash") {
		t.Fatal("success must clear the local cooldown for that channel")
	}
	if _, ok := r.modelCoolDowns[modelCooldownLocalKey("sensenova-key-10", "deepseek-flash")]; ok {
		t.Fatal("local cooldown entry should be deleted")
	}

	// Another channel's cooldown must survive.
	r.recordModelFailure("sensenova-key-11", "deepseek-flash", time.Millisecond, errors.New("upstream http 429: rate_limit"))
	r.recordSuccess("sensenova-key-10", 5*time.Millisecond)
	if !r.isModelCoolingDown("sensenova-key-11", "deepseek-flash") {
		t.Fatal("success on one channel must not clear another channel's cooldown")
	}
}

func TestSuccessResetsEscalationForChannel(t *testing.T) {
	withEnv(t, "CHANNEL_COOLDOWN_PREFIXES", "sensenova-:1200")
	withEnv(t, "CHANNEL_COOLDOWN_SECONDS", "45")
	r := newTestRegistry(t, "sensenova-key-10")
	throttle := errors.New("upstream http 429: rate_limit")

	for i := 0; i < 3; i++ {
		r.recordModelFailure("sensenova-key-10", "deepseek-flash", time.Millisecond, throttle)
	}
	if got := r.modelCoolStreak[modelCooldownLocalKey("sensenova-key-10", "deepseek-flash")]; got != 3 {
		t.Fatalf("streak = %d, want 3", got)
	}
	r.recordSuccess("sensenova-key-10", time.Millisecond)
	if n := len(r.modelCoolStreak); n != 0 {
		t.Fatalf("streak not cleared: %v", r.modelCoolStreak)
	}
	r.recordModelFailure("sensenova-key-10", "deepseek-flash", time.Millisecond, throttle)
	d := time.Until(r.modelCoolDowns[modelCooldownLocalKey("sensenova-key-10", "deepseek-flash")])
	if d > 21*time.Minute {
		t.Fatalf("escalation should restart at base 20m, got %v", d)
	}
}
