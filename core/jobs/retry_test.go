package jobs

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// retryLog is the lines a job's retries leave on its record, across every
// attempt recorded for it: "retrying — attempt N, delay Xms". They are the
// backoff as the engine computed it, not as a clock happened to measure it.
func retryLog(t *testing.T, m *Management, queue, jobID string) []string {
	t.Helper()
	records, err := m.Jobs.Find(bg(), FindJobsOptions{Queue: queue})
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, r := range records {
		if r.ID != jobID {
			continue
		}
		for _, l := range r.Logs {
			if strings.HasPrefix(l.Message, "retrying") && !slices.Contains(lines, l.Message) {
				lines = append(lines, l.Message)
			}
		}
	}
	slices.Sort(lines)
	return lines
}

// Every way a failed job is or is not run again. For none, fixed,
// exponential, recovers and vetoed — and the cap below — the expected lines
// are what hound d2ee707 writes for the same emits on the same Redis, scaled
// down: the two were compared record for record, and differ only in
// errors[].stack.
func TestRetryStrategies(t *testing.T) {
	t.Parallel()
	boom := func(*Ctx) error { return errors.New("boom") }
	cases := []struct {
		name    string
		opts    EmitOptions
		handler Handler
		status  Status
		runs    int
		want    []string
	}{
		{
			name: "none", handler: boom, status: Failed, runs: 1,
		},
		{
			name: "fixed", handler: boom, status: Failed, runs: 3,
			opts: EmitOptions{Attempts: 2, RetryDelay: 20 * time.Millisecond},
			want: []string{"retrying — attempt 1, delay 20ms", "retrying — attempt 2, delay 20ms"},
		},
		{
			name: "exponential", handler: boom, status: Failed, runs: 4,
			opts: EmitOptions{Attempts: 3, RetryDelay: 10 * time.Millisecond, RetryBackoff: Exponential},
			want: []string{"retrying — attempt 1, delay 10ms", "retrying — attempt 2, delay 20ms", "retrying — attempt 3, delay 40ms"},
		},
		{
			// RetryCount is hound's other name for the same budget.
			name: "retry count", handler: boom, status: Failed, runs: 2,
			opts: EmitOptions{RetryCount: 1, RetryDelay: 10 * time.Millisecond},
			want: []string{"retrying — attempt 1, delay 10ms"},
		},
		{
			name: "recovers", status: Completed, runs: 2,
			handler: func(c *Ctx) error {
				if c.RetriedAttempts < 1 {
					return errors.New("first time")
				}
				return nil
			},
			opts: EmitOptions{Attempts: 3, RetryDelay: 10 * time.Millisecond},
			want: []string{"retrying — attempt 1, delay 10ms"},
		},
		{
			// Options.Retry.ShouldRetry refuses what the budget would allow.
			name: "vetoed", status: Failed, runs: 1,
			handler: func(*Ctx) error { return errors.New("fatal: do not retry") },
			opts:    EmitOptions{Attempts: 5, RetryDelay: 10 * time.Millisecond},
		},
		{
			// A handler that can say an error is permanent: a ConfigError is
			// never retried, whatever the budget.
			name: "config error", status: Failed, runs: 1,
			handler: func(*Ctx) error { return &ConfigError{Message: "no such account"} },
			opts:    EmitOptions{Attempts: 5, RetryDelay: 10 * time.Millisecond},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, db := newTestHound(t, func(o *Options) {
				o.PollInterval = 10 * time.Millisecond
				o.Retry.ShouldRetry = func(err error, _ int) bool { return !strings.Contains(err.Error(), "fatal") }
			})
			m := NewManagement(db, h)
			runs := 0
			h.On("retry.case", func(c *Ctx) error { runs++; return tc.handler(c) }, HandlerOptions{Queue: "retry"})
			finished := make(chan Finished, 1)
			h.OnJobFinished(func(f Finished) { finished <- f })
			engineStart(t, h)

			id, err := h.EmitAsync(bg(), "retry.case", engineObj{}, tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			var f Finished
			select {
			case f = <-finished:
			case <-time.After(5 * time.Second):
				t.Fatal("the job never finished")
			}
			if f.Status != tc.status {
				t.Errorf("finished %s, want %s", f.Status, tc.status)
			}
			if runs != tc.runs {
				t.Errorf("handler ran %d times, want %d", runs, tc.runs)
			}
			if got := retryLog(t, m, "retry", id); !slices.Equal(got, tc.want) {
				t.Errorf("retry log\n got %q\nwant %q", got, tc.want)
			}
		})
	}
}

// Exponential backoff stops doubling at an hour. No emit can say "three
// retries in", so the job is written as hound would have left it: 1,000s
// doubled three times is 8,000s, and what is scheduled is 3,600.
func TestRetryExponentialIsCappedAtAnHour(t *testing.T) {
	t.Parallel()
	h, db := newTestHound(t)
	m := NewManagement(db, h)
	h.On("retry.cap", func(*Ctx) error { return errors.New("boom") }, HandlerOptions{Queue: "retry"})

	now := nowMs()
	record := Data{
		ID: "cap-seed", Status: Waiting, DelayUntil: now, LockUntil: now, Timestamp: now,
		RetryCount: 2, RetriedAttempts: 3, RetryDelayMs: 1_000_000, RetryBackoff: Exponential,
	}
	record.State.Name, record.State.Queue = "retry.cap", "retry"
	if _, err := db.Set(bg(), stateKey("retry", "cap-seed", Waiting), mustJSON(t, &record)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ZAdd(bg(), qKey("retry"), float64(now), "cap-seed"); err != nil {
		t.Fatal(err)
	}
	engineStart(t, h)

	var delayed []JobRecord
	eventually(t, 3*time.Second, "the retry to be scheduled", func() bool {
		delayed, _ = m.Jobs.Find(bg(), FindJobsOptions{Queue: "retry", Status: Delayed})
		return len(delayed) == 1
	})
	got := delayed[0]
	if last := got.Logs[len(got.Logs)-1].Message; last != "retrying — attempt 4, delay 3600000ms" {
		t.Errorf("last log %q", last)
	}
	if wait := time.Duration(got.DelayUntil-now) * time.Millisecond; wait < time.Hour || wait > time.Hour+5*time.Second {
		t.Errorf("due in %s, want an hour", wait)
	}
	if got.RetryCount != 1 || got.RetriedAttempts != 4 {
		t.Errorf("retryCount %d retriedAttempts %d, want 1 and 4", got.RetryCount, got.RetriedAttempts)
	}
}
