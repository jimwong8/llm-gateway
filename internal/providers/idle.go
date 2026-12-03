package providers

import (
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// ErrIdleTimeout marks a read that failed because the upstream stopped sending
// data for longer than the configured idle window. Callers treat it as a
// protective abort, distinct from a normal upstream EOF.
var ErrIdleTimeout = errors.New("upstream idle timeout")

// IdleTimeoutReader turns a stalled upstream body into a prompt error instead
// of a hung request.
//
// Why this exists: an HTTP client timeout is a blunt ceiling for the whole
// exchange, and a transport-level read deadline is not exposed by
// http.Response.Body at all. A model that accepts the request and then goes
// quiet -- the common failure of queue-based relays -- therefore blocked the
// relay loop forever. This reader arms an idle timer when the stream starts
// (so "no first byte" is covered too), resets it on every chunk, and closes the
// body when the timer fires so the pending Read returns immediately.
//
// It replaces the previous per-read `go func(){ body.Read }()` + select
// pattern: one timer per stream instead of one goroutine and one channel per
// chunk, and the body is always closed on the way out.
type IdleTimeoutReader struct {
	r     io.ReadCloser
	idle  time.Duration
	timer *time.Timer

	fired  atomic.Bool
	closed atomic.Bool
	mu     sync.Mutex
}

// NewIdleTimeoutReader wraps r. A non-positive idle disables the guard.
func NewIdleTimeoutReader(r io.ReadCloser, idle time.Duration) *IdleTimeoutReader {
	ir := &IdleTimeoutReader{r: r, idle: idle}
	if idle > 0 {
		ir.timer = time.AfterFunc(idle, ir.onIdle)
	}
	return ir
}

func (ir *IdleTimeoutReader) onIdle() {
	if ir.closed.Load() {
		return
	}
	ir.fired.Store(true)
	// Closing the body is what unblocks the Read that is currently parked.
	_ = ir.r.Close()
}

func (ir *IdleTimeoutReader) Read(p []byte) (int, error) {
	n, err := ir.r.Read(p)
	if n > 0 && ir.timer != nil && !ir.fired.Load() {
		ir.timer.Reset(ir.idle)
	}
	if err != nil && ir.fired.Load() {
		// Report the protective abort, not the "use of closed network
		// connection" that closing the body produced.
		return n, ErrIdleTimeout
	}
	return n, err
}

func (ir *IdleTimeoutReader) Close() error {
	ir.closed.Store(true)
	if ir.timer != nil {
		ir.timer.Stop()
	}
	return ir.r.Close()
}
