package jobs

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"
)

// newTestHound is hound's withHound: a fresh Memory, ten workers, a 50ms poll
// and a 60s state TTL, stopped when the test ends. Nothing is shared between
// tests, so they run in any order and in parallel.
func newTestHound(t *testing.T, mod ...func(*Options)) (*Hound, *Memory) {
	t.Helper()
	db := NewMemory()
	o := Options{
		DB:             db,
		Concurrency:    10,
		PollInterval:   50 * time.Millisecond,
		JobStateTTL:    60 * time.Second,
		NoShutdownHook: true,
		Log:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	for _, m := range mod {
		m(&o)
	}
	h := New(o)
	t.Cleanup(h.Stop)
	return h, db
}

// eventually polls cond until it holds or the deadline passes.
func eventually(t *testing.T, within time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", within, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func bg() context.Context { return context.Background() }

// mustJSON is a job record written straight to storage, the way hound's tests
// seed state the engine did not write.
func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
