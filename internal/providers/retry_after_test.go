package providers

import (
	"errors"
	"testing"
	"time"
)

func TestParseRetryAfter(t *testing.T) {
	if got := parseRetryAfter("77892"); got != 77892*time.Second {
		t.Fatalf("seconds form: got %v", got)
	}
	if got := parseRetryAfter(""); got != 0 {
		t.Fatalf("empty: got %v", got)
	}
	if got := parseRetryAfter("0"); got != 0 {
		t.Fatalf("zero: got %v", got)
	}
	if got := parseRetryAfter("not-a-date"); got != 0 {
		t.Fatalf("garbage: got %v", got)
	}
	future := time.Now().Add(90 * time.Second).UTC().Format(time.RFC1123)
	if got := parseRetryAfter(future); got <= 60*time.Second || got > 120*time.Second {
		t.Fatalf("http-date form: got %v", got)
	}
}

func TestRetryAfterRefined(t *testing.T) {
	base := 20 * time.Minute

	// 无 Retry-After → 保留原估算
	if got := retryAfterRefined(errors.New("boom"), base); got != base {
		t.Fatalf("plain error: got %v", got)
	}
	// 上游说 21.6h → 用它(不被 2h 上限压回)
	e := newUpstreamHTTPError(429, "FreeUsageLimitError", 21*time.Hour+36*time.Minute)
	if got := retryAfterRefined(e, base); got < 21*time.Hour {
		t.Fatalf("long retry-after should win: got %v", got)
	}
	// 超过 24h → 夹到 24h
	e2 := newUpstreamHTTPError(429, "x", 72*time.Hour)
	if got := retryAfterRefined(e2, base); got != retryAfterMaxCool {
		t.Fatalf("cap: got %v", got)
	}
	// 比估算更短 → 不采用
	e3 := newUpstreamHTTPError(429, "x", 5*time.Second)
	if got := retryAfterRefined(e3, base); got != base {
		t.Fatalf("short retry-after must not shorten cooldown: got %v", got)
	}
}
