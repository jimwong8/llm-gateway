package providers

import (
	"errors"
	"testing"
	"time"
)

func TestIsQuotaExhaustedError(t *testing.T) {
	quota := []string{
		`upstream http 429: {"error":{"message":"rps exhausted","type":"quota_exceeded_error","code":8}}`,
		`upstream http 429: {"error":{"message":"Quota exceeded","code":"quota_exceeded"}}`,
		`upstream http 429: {"message":"Free usage limit reached. Free models work in OpenCode"}`,
		`upstream http 429: FreeUsageLimitError`,
	}
	for _, body := range quota {
		if !isQuotaExhaustedError(errors.New(body)) {
			t.Errorf("expected quota classification for %q", body)
		}
	}
	transient := []string{
		`upstream http 429: {"error":{"message":"inference exceeds tpm/rpm limit","type":"rate_limit_error"}}`,
		`upstream http 429: rate limit exceeded, retry after 5s`,
	}
	for _, body := range transient {
		if isQuotaExhaustedError(errors.New(body)) {
			t.Errorf("expected transient classification for %q", body)
		}
	}
	if isQuotaExhaustedError(nil) {
		t.Error("nil error must not be a quota error")
	}
}

func TestTransientRateLimitUsesShortCooldown(t *testing.T) {
	withEnv(t, "CHANNEL_COOLDOWN_PREFIXES", "sensenova-:1200")
	withEnv(t, "CHANNEL_COOLDOWN_SECONDS", "45")
	withEnv(t, "CHANNEL_RATE_COOLDOWN_SECONDS", "90")
	r := newTestRegistry(t, "sensenova-key-02")

	r.recordModelFailure("sensenova-key-02", "deepseek-flash", time.Millisecond,
		errors.New(`upstream http 429: {"error":{"message":"inference exceeds tpm/rpm limit"}}`))

	d := time.Until(r.modelCoolDowns[modelCooldownLocalKey("sensenova-key-02", "deepseek-flash")])
	if d > 95*time.Second || d < 80*time.Second {
		t.Fatalf("transient 429 cooldown = %v, want ~90s", d)
	}
}

func TestQuotaExhaustedUsesPrefixCooldownAndEscalates(t *testing.T) {
	withEnv(t, "CHANNEL_COOLDOWN_PREFIXES", "sensenova-:1200")
	withEnv(t, "CHANNEL_COOLDOWN_SECONDS", "45")
	withEnv(t, "CHANNEL_RATE_COOLDOWN_SECONDS", "90")
	r := newTestRegistry(t, "sensenova-key-02")
	quotaErr := errors.New(`upstream http 429: {"error":{"message":"rps exhausted","code":8}}`)

	r.recordModelFailure("sensenova-key-02", "deepseek-flash", time.Millisecond, quotaErr)
	first := time.Until(r.modelCoolDowns[modelCooldownLocalKey("sensenova-key-02", "deepseek-flash")])
	if first < 19*time.Minute || first > 21*time.Minute {
		t.Fatalf("first quota cooldown = %v, want ~20m", first)
	}
	r.recordModelFailure("sensenova-key-02", "deepseek-flash", time.Millisecond, quotaErr)
	second := time.Until(r.modelCoolDowns[modelCooldownLocalKey("sensenova-key-02", "deepseek-flash")])
	if second <= first {
		t.Fatalf("quota cooldown should escalate: %v -> %v", first, second)
	}
}
