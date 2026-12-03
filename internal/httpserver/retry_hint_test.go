package httpserver

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

type hintErr struct{ d time.Duration }

func (e hintErr) Error() string          { return "upstream http 429: quota" }
func (e hintErr) RetryAfter() time.Duration { return e.d }

func TestRetryAfterSecondsPrefersStructuredHint(t *testing.T) {
	err := fmt.Errorf("wrap: %w", hintErr{d: 90 * time.Second})
	if got := retryAfterSeconds(err, 30); got != 90 {
		t.Fatalf("want 90, got %d", got)
	}
}

func TestRetryAfterSecondsFallsBackToMessage(t *testing.T) {
	err := errors.New(`upstream http 429: {"retry_after":45}`)
	if got := retryAfterSeconds(err, 30); got != 45 {
		t.Fatalf("want 45, got %d", got)
	}
}

func TestRetryAfterSecondsUsesFallbackWhenSilent(t *testing.T) {
	if got := retryAfterSeconds(errors.New("upstream http 429: too many"), 30); got != 30 {
		t.Fatalf("want 30, got %d", got)
	}
	if got := retryAfterSeconds(nil, 0); got != 30 {
		t.Fatalf("nil error with zero fallback must stay 30, got %d", got)
	}
}

func TestRetryAfterSecondsIgnoresZeroHint(t *testing.T) {
	err := hintErr{d: 0}
	if got := retryAfterSeconds(err, 15); got != 15 {
		t.Fatalf("zero hint must not become 'wait 0', got %d", got)
	}
}

func TestStreamChunkTimeoutDefault(t *testing.T) {
	t.Setenv("STREAM_CHUNK_TIMEOUT_SEC", "")
	if got := streamChunkTimeout(); got != 30*time.Second {
		t.Fatalf("want 30s default, got %v", got)
	}
	t.Setenv("STREAM_CHUNK_TIMEOUT_SEC", "45")
	if got := streamChunkTimeout(); got != 45*time.Second {
		t.Fatalf("want 45s, got %v", got)
	}
	t.Setenv("STREAM_CHUNK_TIMEOUT_SEC", "0")
	if got := streamChunkTimeout(); got != 30*time.Second {
		t.Fatalf("zero must fall back to 30s, got %v", got)
	}
	t.Setenv("STREAM_CHUNK_TIMEOUT_SEC", "nonsense")
	if got := streamChunkTimeout(); got != 30*time.Second {
		t.Fatalf("garbage must fall back to 30s, got %v", got)
	}
}
