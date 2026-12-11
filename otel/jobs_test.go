package otel

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mirairoad/howl-go/core/jobs"
	"github.com/mirairoad/howl-go/core/observe"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func testHound(t *testing.T) *jobs.Hound {
	t.Helper()
	h := jobs.New(jobs.Options{DB: jobs.NewMemory(), Concurrency: 4, PollInterval: 10 * time.Millisecond, NoShutdownHook: true})
	t.Cleanup(h.Stop)
	return h
}

func spansNamed(exp *tracetest.InMemoryExporter, name string) []tracetest.SpanStub {
	_ = forceFlush() // spans are batched; the exporter has none until asked
	var out []tracetest.SpanStub
	for _, s := range exp.GetSpans() {
		if s.Name == name {
			out = append(out, s)
		}
	}
	return out
}

// The trace crosses the queue: a request span, a job emitted under it, and
// the job's span — opened later, from the record, by a worker — is its child
// in the same trace. This is the real SDK and the real W3C traceparent, where
// core/jobs' own tests use a recorder.
func TestAJobContinuesTheTraceThatEmittedIt(t *testing.T) {
	exp, _, stop := setup(t)
	defer stop()
	h := testHound(t)
	h.On("mail.send", func(c *jobs.Ctx) error {
		// And what the job emits continues it again.
		c.Emit("mail.receipt", map[string]int{"n": 1})
		return nil
	})
	receipt := make(chan struct{})
	h.On("mail.receipt", func(*jobs.Ctx) error { close(receipt); return nil })
	if err := h.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	ctx, request := observe.Start(context.Background(), "POST /signup")
	if _, err := h.EmitAndWait(ctx, "mail.send", map[string]int{"user": 42}); err != nil {
		t.Fatal(err)
	}
	request.End(nil)
	select {
	case <-receipt:
	case <-time.After(3 * time.Second):
		t.Fatal("the job the job emitted never ran")
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(spansNamed(exp, "job mail.receipt")) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	req, send, rcpt := spansNamed(exp, "POST /signup"), spansNamed(exp, "job mail.send"), spansNamed(exp, "job mail.receipt")
	if len(req) != 1 || len(send) != 1 || len(rcpt) != 1 {
		t.Fatalf("spans: %v", names(exp))
	}
	trace := req[0].SpanContext.TraceID()
	if send[0].SpanContext.TraceID() != trace || rcpt[0].SpanContext.TraceID() != trace {
		t.Fatalf("three traces where there should be one: %s, %s, %s",
			trace, send[0].SpanContext.TraceID(), rcpt[0].SpanContext.TraceID())
	}
	if send[0].Parent.SpanID() != req[0].SpanContext.SpanID() {
		t.Error("the job is not the request's child")
	}
	if !send[0].Parent.IsRemote() {
		t.Error("the job's parent came off a record, and should say so")
	}
	if rcpt[0].Parent.SpanID() != send[0].SpanContext.SpanID() {
		t.Error("the job a job emitted is not its child")
	}
	if !hasAttr(send[0], "howl.job.queue", "default") || !hasAttr(send[0], "howl.job.outcome", "completed") {
		t.Errorf("attributes: %v", send[0].Attributes)
	}
}

// What a job span becomes when it ends: a duration by job, queue and outcome,
// and a count of the attempts that failed — "retry" for the ones coming back,
// "failed" for the one that is not.
func TestJobSpansBecomeMetrics(t *testing.T) {
	_, reader, stop := setup(t)
	defer stop()
	h := testHound(t)
	h.On("flaky", func(c *jobs.Ctx) error { return errors.New("boom") }, jobs.HandlerOptions{Queue: "work"})
	if err := h.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := h.EmitAndWait(context.Background(), "flaky", map[string]int{"n": 1},
		jobs.EmitOptions{Attempts: 2, RetryDelay: 30 * time.Millisecond}); err == nil {
		t.Fatal("want the job's error")
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	outcomes := map[string]int64{}
	var runs, waited uint64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "howl.job.errors":
				for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
					outcome, _ := dp.Attributes.Value("howl.job.outcome")
					if job, _ := dp.Attributes.Value("howl.job"); job.AsString() != "flaky" {
						t.Errorf("howl.job = %q", job.AsString())
					}
					outcomes[outcome.AsString()] += dp.Value
				}
			case "howl.job.duration":
				for _, dp := range m.Data.(metricdata.Histogram[float64]).DataPoints {
					runs += dp.Count
				}
			case "howl.job.wait":
				for _, dp := range m.Data.(metricdata.Histogram[float64]).DataPoints {
					if q, _ := dp.Attributes.Value("howl.job.queue"); q.AsString() != "work" {
						t.Errorf("howl.job.wait by %q", q.AsString())
					}
					waited += dp.Count
				}
			}
		}
	}
	if outcomes["retry"] != 2 || outcomes["failed"] != 1 {
		t.Errorf("howl.job.errors = %v, want 2 retry and 1 failed", outcomes)
	}
	if runs != 3 {
		t.Errorf("howl.job.duration counted %d runs, want 3", runs)
	}
	// Every run has a wait, the ones taken the millisecond they were due
	// included.
	if waited != 3 {
		t.Errorf("howl.job.wait counted %d, want 3", waited)
	}
}

// A job that has not run has no span. Its queue's depth is read instead.
func TestWatchJobsReportsQueueDepth(t *testing.T) {
	_, reader, stop := setup(t)
	defer stop()
	h := testHound(t) // never started: what is emitted stays queued
	h.On("report.build", func(*jobs.Ctx) error { return nil }, jobs.HandlerOptions{Queue: "reports"})
	for n := range 3 {
		if _, err := h.EmitAsync(context.Background(), "report.build", map[string]int{"n": n}); err != nil {
			t.Fatal(err)
		}
	}
	if err := WatchJobs(h); err != nil {
		t.Fatal(err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if g, ok := m.Data.(metricdata.Gauge[int64]); ok {
				for _, dp := range g.DataPoints {
					if q, _ := dp.Attributes.Value("howl.job.queue"); q.AsString() == "reports" {
						got[m.Name] = dp.Value
					}
				}
			}
		}
	}
	if got["howl.job.queue.length"] != 3 || got["howl.job.queue.processing"] != 0 {
		t.Errorf("gauges = %v, want length 3 and processing 0", got)
	}
}
