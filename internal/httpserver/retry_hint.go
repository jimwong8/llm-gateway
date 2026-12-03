package httpserver

import (
	"errors"
	"math"
	"time"

	"llm-gateway/gateway/internal/providers"
)

// retryAfterSeconds resolves how long a caller should wait before retrying a
// throttled request. Structured hints (an error that carries RetryAfter()) win;
// otherwise the value is extracted from the flattened error body. The fallback
// is used when the upstream said nothing useful, so a 429 never becomes "wait
// zero seconds".
func retryAfterSeconds(err error, fallback int) int {
	if fallback <= 0 {
		fallback = 30
	}
	if err == nil {
		return fallback
	}
	var withHint interface{ RetryAfter() time.Duration }
	if errors.As(err, &withHint) {
		if d := withHint.RetryAfter(); d > 0 {
			if secs := int(math.Ceil(d.Seconds())); secs > 0 {
				return secs
			}
		}
	}
	if secs, ok := providers.RetryAfterFromMessage(err.Error()); ok {
		return secs
	}
	return fallback
}
