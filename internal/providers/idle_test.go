package providers

import (
	"errors"
	"io"
	"testing"
	"time"
)

func TestIdleTimeoutReaderFiresWhenUpstreamGoesQuiet(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()

	ir := NewIdleTimeoutReader(pr, 60*time.Millisecond)
	defer ir.Close()

	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 64)
		_, err := ir.Read(buf)
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, ErrIdleTimeout) {
			t.Fatalf("want ErrIdleTimeout, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Read did not return: the idle guard never fired")
	}
}

func TestIdleTimeoutReaderResetsOnChunks(t *testing.T) {
	pr, pw := io.Pipe()
	ir := NewIdleTimeoutReader(pr, 120*time.Millisecond)

	go func() {
		for i := 0; i < 5; i++ {
			_, _ = pw.Write([]byte("data"))
			time.Sleep(40 * time.Millisecond)
		}
		_ = pw.Close()
	}()

	buf := make([]byte, 64)
	total := 0
	for {
		n, err := ir.Read(buf)
		total += n
		if err != nil {
			if errors.Is(err, ErrIdleTimeout) {
				t.Fatalf("idle fired despite steady chunks (read %d bytes)", total)
			}
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("unexpected read error: %v", err)
		}
	}
	_ = ir.Close()
	if total != 20 {
		t.Fatalf("want 20 bytes, got %d", total)
	}
}

func TestIdleTimeoutReaderCloseStopsGuard(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()

	ir := NewIdleTimeoutReader(pr, 40*time.Millisecond)
	if err := ir.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Give the (now stopped) timer more than its window: a late fire would
	// have closed the pipe and flipped fired, and the next Read would report
	// ErrIdleTimeout instead of the pipe's own closed error.
	time.Sleep(120 * time.Millisecond)

	buf := make([]byte, 8)
	_, err := ir.Read(buf)
	if errors.Is(err, ErrIdleTimeout) {
		t.Fatal("guard fired after Close: timer was not stopped")
	}
}

func TestIdleTimeoutReaderDisabledWithoutWindow(t *testing.T) {
	pr, pw := io.Pipe()
	ir := NewIdleTimeoutReader(pr, 0)
	go func() { _, _ = pw.Write([]byte("hi")); _ = pw.Close() }()

	buf := make([]byte, 8)
	n, err := ir.Read(buf)
	if err != nil || n != 2 {
		t.Fatalf("want 2 bytes and no error, got n=%d err=%v", n, err)
	}
	_ = ir.Close()
}
