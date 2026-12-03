package httpserver

import (
	"os"
	"strconv"
	"time"
)

// streamChunkTimeout is the per-chunk idle window for upstream streams.
//
// One knob governs both the client-facing relay and the cascade drain, so an
// operator only has to reason about one number. Zero/negative or unparsable
// values fall back to the 30s default rather than disabling the guard.
func streamChunkTimeout() time.Duration {
	d := 30 * time.Second
	if v := os.Getenv("STREAM_CHUNK_TIMEOUT_SEC"); v != "" {
		if sec, err := strconv.Atoi(v); err == nil && sec > 0 {
			d = time.Duration(sec) * time.Second
		}
	}
	return d
}
