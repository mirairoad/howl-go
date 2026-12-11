package jobs

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mirairoad/howl-go/core/observe"
)

// tracedHound is a Hound whose job spans, and whose callers' spans, land on
// one Recorder — which is what an application has once otel.Setup has run.
func tracedHound(t *testing.T, mod ...func(*Options)) (*Hound, *Memory, *observe.Recorder, context.Context) {
	t.Helper()
	rec := &observe.Recorder{}
	ctx := observe.With(context.Background(), rec)
	h, db := newTestHound(t, append([]func(*Options){func(o *Options) { o.Context = ctx }}, mod...)...)
	return h, db, rec, ctx
}

// jobSpans stops the workers and returns the spans of one job. Stopped first
// because a Recorder is read without a lock: a span another goroutine is
// still ending is a race, in the test and nowhere else.
func jobSpans(h *Hound, rec *observe.Recorder, name string) []*observe.Recorded {
	h.Stop()
	return rec.Named("job " + name)
}

// finishedCount counts the jobs of one event as they finish, which is after
// their span has ended.
func finishedCount(h *Hound, prefix string) *atomic.Int32 {
	var n atomic.Int32
	h.OnJobFinished(func(f Finished) {
		if strings.HasPrefix(f.JobID, prefix+"-") {
			n.Add(1)
		}
	})
	return &n
}

// A request emits a job; the job's span is the request's child, though it was
// opened later, from a record, by a worker that never saw the request.
func TestTraceIsCarriedFromTheEmitToTheJob(t *testing.T) {
	t.Parallel()
	h, _, rec, ctx := tracedHound(t)
	h.On("mail.send", engineNoop)
	engineStart(t, h)

	reqCtx, request := observe.Start(ctx, "POST /signup")
	if _, err := h.EmitAndWait(reqCtx, "mail.send", map[string]any{"to": "a@b.c", "user": 42}); err != nil {
		t.Fatal(err)
	}
	request.End(nil)

	spans := jobSpans(h, rec, "mail.send")
	if len(spans) != 1 {
		t.Fatalf("job spans = %d, want 1", len(spans))
	}
	job := spans[0]
	if job.Parent == nil || job.Parent.Name != "POST /signup" {
		t.Fatalf("the job's span is not under the request that emitted it: parent %+v", job.Parent)
	}
	want := map[string]any{
		observe.Kind: "job", "howl.job": "mail.send", "howl.job.queue": "default",
		"howl.job.attempt": 1, "howl.job.outcome": "completed",
		// Safe, by default: the number is kept, the address is not.
		"howl.job.data": `{"to":"?","user":42}`,
	}
	for k, v := range want {
		if job.Attrs[k] != v {
			t.Errorf("%s = %#v, want %#v", k, job.Attrs[k], v)
		}
	}
}

// A job that emits is the parent of what it emits — by any of the four ways,
// and whether or not the context it passes is the handler's.
func TestTraceNestsJobsEmittedFromAHandler(t *testing.T) {
	t.Parallel()
	h, _, rec, _ := tracedHound(t)
	var children atomic.Int32
	h.On("child", func(*Ctx) error { children.Add(1); return nil })
	h.On("parent", func(c *Ctx) error {
		c.Emit("child", map[string]int{"n": 1})
		if _, err := c.EmitAsync(bg(), "child", map[string]int{"n": 2}); err != nil {
			return err
		}
		_, err := c.EmitBatch(c.Context(), []BatchEntry{{Event: "child", Data: map[string]int{"n": 3}}})
		return err
	})
	done := finishedCount(h, "child")
	engineStart(t, h)
	engineMustWait(t, h, "parent", engineObj{})
	eventually(t, 3*time.Second, "three children", func() bool { return children.Load() == 3 && done.Load() == 3 })

	for _, child := range jobSpans(h, rec, "child") {
		if child.Parent == nil || child.Parent.Name != "job parent" {
			t.Errorf("child %v is under %+v, want the parent job", child.Attrs["howl.job.data"], child.Parent)
		}
	}
}

// Each attempt is a span, the next under the last, and each says how it
// ended: the trace of a job that failed twice reads top to bottom.
func TestTraceChainsRetries(t *testing.T) {
	t.Parallel()
	h, _, rec, _ := tracedHound(t, func(o *Options) { o.PollInterval = 10 * time.Millisecond })
	h.On("flaky", func(c *Ctx) error {
		if c.RetriedAttempts < 2 {
			return errors.New("not yet")
		}
		return nil
	})
	engineStart(t, h)
	engineMustWait(t, h, "flaky", engineObj{}, EmitOptions{Attempts: 2, RetryDelay: 10 * time.Millisecond, Timeout: 5 * time.Second})

	spans := jobSpans(h, rec, "flaky")
	if len(spans) != 3 {
		t.Fatalf("job spans = %d, want 3", len(spans))
	}
	for i, want := range []string{"retry", "retry", "completed"} {
		if got := spans[i].Attrs["howl.job.outcome"]; got != want {
			t.Errorf("attempt %d outcome = %v, want %s", i+1, got, want)
		}
		if got := spans[i].Attrs["howl.job.attempt"]; got != i+1 {
			t.Errorf("attempt %d is labelled %v", i+1, got)
		}
		if i > 0 && spans[i].Parent != spans[i-1] {
			t.Errorf("attempt %d is not under attempt %d", i+1, i)
		}
	}
	if spans[0].Err == nil || spans[2].Err != nil {
		t.Errorf("errors: first %v, last %v", spans[0].Err, spans[2].Err)
	}
}

// A job out of retries is "failed", not "retry": the outcome is what an alert
// is written against.
func TestTraceMarksTheLastFailure(t *testing.T) {
	t.Parallel()
	h, _, rec, _ := tracedHound(t)
	h.On("doomed", func(*Ctx) error { return errors.New("boom") })
	engineStart(t, h)
	if _, err := h.EmitAndWait(bg(), "doomed", engineObj{}); err == nil {
		t.Fatal("want the job's error")
	}
	spans := jobSpans(h, rec, "doomed")
	if len(spans) != 1 || spans[0].Attrs["howl.job.outcome"] != "failed" || spans[0].Parent != nil {
		t.Fatalf("spans = %+v", spans)
	}
}

// Every tick of a cron is its own trace. The record is reused from tick to
// tick, and the trace on it must not be.
func TestTraceStartsAfreshOnEveryCronTick(t *testing.T) {
	t.Parallel()
	h, _, rec, _ := tracedHound(t)
	h.On("tick", engineNoop, HandlerOptions{Repeat: Cron("* * * * * *")})
	done := finishedCount(h, "tick")
	engineStart(t, h)
	eventually(t, 5*time.Second, "two ticks", func() bool { return done.Load() >= 2 })
	ticks := jobSpans(h, rec, "tick")
	if len(ticks) < 2 {
		t.Fatalf("tick spans = %d", len(ticks))
	}
	for i, s := range ticks {
		if s.Parent != nil {
			t.Errorf("tick %d is under %q", i+1, s.Parent.Name)
		}
	}
}

// Options.Trace is the payload's, as db.Options.Trace is a filter's.
func TestTracePayloadFollowsTheMode(t *testing.T) {
	t.Parallel()
	for mode, want := range map[observe.Mode]any{
		observe.Safe: `{"note":"?","order":"0193a5c2-5f4e-7b3a-9c1d-2e6f8a0b4c7d"}`,
		observe.Full: `{"note":"call back","order":"0193a5c2-5f4e-7b3a-9c1d-2e6f8a0b4c7d"}`,
		observe.Off:  nil,
	} {
		h, _, rec, _ := tracedHound(t, func(o *Options) { o.Trace = mode })
		h.On("order.note", engineNoop)
		engineStart(t, h)
		engineMustWait(t, h, "order.note", map[string]string{"order": "0193a5c2-5f4e-7b3a-9c1d-2e6f8a0b4c7d", "note": "call back"})
		if got := jobSpans(h, rec, "order.note")[0].Attrs["howl.job.data"]; got != want {
			t.Errorf("mode %v: howl.job.data = %#v, want %#v", mode, got, want)
		}
	}
}

// With no tracer the record is hound's, byte for byte: nothing is carried, so
// nothing is written.
func TestTraceWritesNothingWhenNobodyIsTracing(t *testing.T) {
	t.Parallel()
	h, db := newTestHound(t)
	h.On("plain", engineNoop)
	id, err := h.EmitAsync(bg(), "plain", engineObj{})
	if err != nil {
		t.Fatal(err)
	}
	raw, _, _ := db.Get(bg(), stateKey("default", id, Waiting))
	if raw == "" || strings.Contains(raw, "traceparent") {
		t.Fatalf("record: %s", raw)
	}
}

// The management record names the trace, for a dashboard to show and a
// tracing backend to be searched for.
func TestTraceIDIsOnTheManagementRecord(t *testing.T) {
	t.Parallel()
	h, db := newTestHound(t)
	m := NewManagement(db, h)
	now := nowMs()
	record := Data{ID: "traced", Status: Waiting, DelayUntil: now + 60_000, Timestamp: now,
		Traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}
	record.State.Name, record.State.Queue = "x", "default"
	if err := h.setJobState(bg(), stateKey("default", "traced", Waiting), mustJSON(t, &record)); err != nil {
		t.Fatal(err)
	}
	job, err := m.Jobs.Get(bg(), "default:traced")
	if err != nil || job == nil {
		t.Fatalf("Get: %v, %v", job, err)
	}
	if job.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("TraceID = %q", job.TraceID)
	}
}
