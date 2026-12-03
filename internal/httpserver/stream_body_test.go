package httpserver

import (
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type trackingBody struct {
	data   string
	pos    int
	closed atomic.Bool
	block  bool
	done   chan struct{}
}

func (b *trackingBody) Read(p []byte) (int, error) {
	if b.block {
		<-b.done
		return 0, io.EOF
	}
	if b.pos >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.pos:])
	b.pos += n
	return n, nil
}

func (b *trackingBody) Close() error {
	b.closed.Store(true)
	if b.block && b.done != nil {
		select {
		case <-b.done:
		default:
			close(b.done)
		}
	}
	return nil
}

func drainAll(t *testing.T, r io.Reader) string {
	t.Helper()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(out)
}

func TestPrefixedReadCloserReplaysFirstChunkThenBody(t *testing.T) {
	body := &trackingBody{data: "def"}
	pr := &prefixedReadCloser{prefix: strings.NewReader("abc"), body: body, drain: true}

	if got := drainAll(t, pr); got != "abcdef" {
		t.Fatalf("want abcdef, got %q", got)
	}
	if err := pr.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if !body.closed.Load() {
		t.Fatal("Close did not reach the upstream body: the socket would leak")
	}
}

func TestPrefixedReadCloserStopsAtPrefixWhenBodyAlreadyEnded(t *testing.T) {
	body := &trackingBody{data: "SHOULD-NOT-BE-READ"}
	pr := &prefixedReadCloser{prefix: strings.NewReader("abc"), body: body, drain: false}

	if got := drainAll(t, pr); got != "abc" {
		t.Fatalf("want abc, got %q", got)
	}
	if body.pos != 0 {
		t.Fatalf("body was read after it had already returned its final error")
	}
}

func TestVerifyStreamHasDataClosesBodyOnEmptyStream(t *testing.T) {
	body := &trackingBody{data: ""}
	if _, ok := verifyStreamHasData(body, time.Second); ok {
		t.Fatal("empty stream must not verify")
	}
	if !body.closed.Load() {
		t.Fatal("empty stream left the upstream body open")
	}
}

func TestVerifyStreamHasDataClosesBodyOnFirstChunkTimeout(t *testing.T) {
	body := &trackingBody{block: true, done: make(chan struct{})}
	if _, ok := verifyStreamHasData(body, 50*time.Millisecond); ok {
		t.Fatal("a stream with no first byte must not verify")
	}
	if !body.closed.Load() {
		t.Fatal("timed-out stream left the upstream body open")
	}
}

func TestVerifyStreamHasDataKeepsClosableBody(t *testing.T) {
	body := &trackingBody{data: "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"}
	rc, ok := verifyStreamHasData(body, time.Second)
	if !ok {
		t.Fatal("stream with data must verify")
	}
	if got := drainAll(t, rc); !strings.Contains(got, "hi") {
		t.Fatalf("replayed chunk lost its payload: %q", got)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if !body.closed.Load() {
		t.Fatal("verified body is not closable: upstream connection would leak")
	}
}
