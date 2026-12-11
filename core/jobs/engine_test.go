package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// engineObj is a JSON object payload — the `{ x: 1 }` of hound's tests.
type engineObj = map[string]any

func engineStart(t *testing.T, h *Hound) {
	t.Helper()
	if err := h.Start(bg()); err != nil {
		t.Fatalf("Start: %v", err)
	}
}

func engineNoop(*Ctx) error { return nil }

// engineWait is emitAndWait with the 3s budget most of hound's tests use.
func engineWait(h *Hound, event string, data any) (string, error) {
	return h.EmitAndWait(bg(), event, data, EmitOptions{Timeout: 3 * time.Second})
}

func engineMustWait(t *testing.T, h *Hound, event string, data any, opts ...EmitOptions) string {
	t.Helper()
	o := EmitOptions{Timeout: 3 * time.Second}
	if len(opts) > 0 {
		o = opts[0]
	}
	id, err := h.EmitAndWait(bg(), event, data, o)
	if err != nil {
		t.Fatalf("EmitAndWait(%s): %v", event, err)
	}
	return id
}

// engineRejects is assertRejects with a message: the wait must end in an
// error that mentions want. An empty want accepts any error.
func engineRejects(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected an error containing %q, got nil", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %q, want it to contain %q", err, want)
	}
}

// enginePanic runs fn and returns what it panicked with, or "".
func enginePanic(fn func()) (msg string) {
	defer func() {
		if r := recover(); r != nil {
			msg = fmt.Sprint(r)
		}
	}()
	fn()
	return ""
}

func engineAwait(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// engineFlakyStorage is a Memory whose transactions can be made to fail.
// Hound's test patches db.set to throw on its third call and relies on its
// in-memory transaction restoring a snapshot; Memory.Multi has no way to fail
// part-way, so the failure is modelled as what Redis does with a transaction
// that cannot be completed — EXEC errors and none of it is applied. What is
// under test is the engine's half: every write of a chunk rides that one
// transaction, and its error reaches the caller.
type engineFlakyStorage struct {
	*Memory
	failAt int64
	sets   atomic.Int64
}

func (s *engineFlakyStorage) Multi() Pipeline {
	return &engineFlakyTx{Pipeline: s.Memory.Multi(), s: s}
}

type engineFlakyTx struct {
	Pipeline
	s   *engineFlakyStorage
	err error
}

func (tx *engineFlakyTx) Set(key, value string, args ...any) {
	if tx.s.sets.Add(1) == tx.s.failAt {
		tx.err = errors.New("forced set failure")
	}
	tx.Pipeline.Set(key, value, args...)
}

func (tx *engineFlakyTx) Exec(ctx context.Context) ([]Result, error) {
	if tx.err != nil {
		return nil, tx.err
	}
	return tx.Pipeline.Exec(ctx)
}

// ─── Emit ───────────────────────────────────────────────────────────────────

func TestEngineEmitReturnsJobIDSynchronously(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	h.On("test.emit", engineNoop)
	if id := h.Emit("test.emit", engineObj{"x": 1}); id == "" {
		t.Fatal("Emit returned an empty job id")
	}
}

func TestEngineEmitAsyncReturnsJobID(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	h.On("test.emitAsync", engineNoop)
	id, err := h.EmitAsync(bg(), "test.emitAsync", engineObj{"x": 1})
	if err != nil {
		t.Fatal(err)
	}
	if id == "" {
		t.Fatal("EmitAsync returned an empty job id")
	}
}

func TestEngineSameEventAndDataSameJobID(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	h.On("test.dedup", engineNoop)
	id1, err1 := h.EmitAsync(bg(), "test.dedup", engineObj{"payload": 42})
	id2, err2 := h.EmitAsync(bg(), "test.dedup", engineObj{"payload": 42})
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	if id1 != id2 {
		t.Fatalf("ids differ: %q != %q", id1, id2)
	}
}

func TestEngineDifferentDataDifferentJobIDs(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	h.On("test.dedup2", engineNoop)
	id1, err1 := h.EmitAsync(bg(), "test.dedup2", engineObj{"n": 1})
	id2, err2 := h.EmitAsync(bg(), "test.dedup2", engineObj{"n": 2})
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	if id1 == id2 {
		t.Fatalf("both payloads got id %q", id1)
	}
}

// ─── Handler registration ───────────────────────────────────────────────────

func TestEngineDuplicateEventOnAnotherQueuePanics(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	h.On("evt.dup", engineNoop, HandlerOptions{Queue: "q1"})
	msg := enginePanic(func() { h.On("evt.dup", engineNoop, HandlerOptions{Queue: "q2"}) })
	if msg == "" {
		t.Fatal("registering evt.dup on a second queue did not panic")
	}
	if !strings.Contains(msg, "already registered") {
		t.Fatalf("panic = %q, want it to contain %q", msg, "already registered")
	}
}

func TestEngineSameEventSameQueueIsIdempotent(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	h.On("evt.same", engineNoop, HandlerOptions{Queue: "q1"})
	if msg := enginePanic(func() { h.On("evt.same", engineNoop, HandlerOptions{Queue: "q1"}) }); msg != "" {
		t.Fatalf("re-registering on the same queue panicked: %s", msg)
	}
}

// ─── End-to-end processing ──────────────────────────────────────────────────

func TestEngineJobRunsAndCompletes(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	var called atomic.Bool
	h.On("e2e.complete", func(*Ctx) error { called.Store(true); return nil })
	engineStart(t, h)
	engineMustWait(t, h, "e2e.complete", engineObj{})
	if !called.Load() {
		t.Fatal("handler was not called")
	}
}

func TestEngineHandlerReceivesCtx(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	type seen struct {
		name, queue string
		status      Status
		data        engineObj
		bindErr     error
	}
	got := make(chan seen, 1)
	h.On("e2e.ctx", func(c *Ctx) error {
		s := seen{name: c.Name, queue: c.Queue, status: c.Status}
		s.bindErr = c.Bind(&s.data)
		got <- s
		return nil
	}, HandlerOptions{Queue: "myq"})
	engineStart(t, h)
	engineMustWait(t, h, "e2e.ctx", engineObj{"answer": 42})

	s := <-got
	if s.name != "e2e.ctx" {
		t.Errorf("Name = %q, want e2e.ctx", s.name)
	}
	if s.queue != "myq" {
		t.Errorf("Queue = %q, want myq", s.queue)
	}
	if s.bindErr != nil || !reflect.DeepEqual(s.data, engineObj{"answer": float64(42)}) {
		t.Errorf("data = %v (bind error %v), want {answer: 42}", s.data, s.bindErr)
	}
	if s.status != Processing {
		t.Errorf("Status = %q, want processing", s.status)
	}
}

func TestEngineEmitAndWaitFailsWhenHandlerFails(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	h.On("e2e.fail", func(*Ctx) error { return errors.New("intentional failure") })
	engineStart(t, h)
	_, err := engineWait(h, "e2e.fail", engineObj{})
	engineRejects(t, err, "intentional failure")
}

func TestEngineEmitAndWaitTimesOutWhenNotStarted(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	h.On("e2e.stuck", engineNoop)
	// No Start: the job sits in the queue for as long as anyone waits.
	_, err := h.EmitAndWait(bg(), "e2e.stuck", engineObj{}, EmitOptions{Timeout: 100 * time.Millisecond})
	engineRejects(t, err, "timed out")
}

// ─── Queue auto-resolution ──────────────────────────────────────────────────

func TestEngineEmitResolvesQueueFromRegistration(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	got := make(chan string, 1)
	h.On("auto.q", func(c *Ctx) error { got <- c.Queue; return nil }, HandlerOptions{Queue: "fastlane"})
	engineStart(t, h)
	// No Queue in the emit options: it comes from the registration.
	engineMustWait(t, h, "auto.q", engineObj{})
	if q := <-got; q != "fastlane" {
		t.Fatalf("handler ran on queue %q, want fastlane", q)
	}
}

// ─── Retry ──────────────────────────────────────────────────────────────────

func TestEngineRetriedThenPermanentlyFails(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	var attempts atomic.Int32
	h.On("retry.exhaust", func(*Ctx) error {
		attempts.Add(1)
		return errors.New("still failing")
	})
	engineStart(t, h)
	_, err := h.EmitAndWait(bg(), "retry.exhaust", engineObj{}, EmitOptions{
		Attempts: 2, RetryDelay: 10 * time.Millisecond, Timeout: 5 * time.Second,
	})
	engineRejects(t, err, "")
	if n := attempts.Load(); n != 3 {
		t.Fatalf("attempts = %d, want 3 (1 initial + 2 retries)", n)
	}
}

func TestEngineSucceedsAfterRetries(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	var attempts atomic.Int32
	h.On("retry.success", func(*Ctx) error {
		if attempts.Add(1) < 3 {
			return errors.New("not yet")
		}
		return nil
	})
	engineStart(t, h)
	engineMustWait(t, h, "retry.success", engineObj{}, EmitOptions{
		Attempts: 3, RetryDelay: 10 * time.Millisecond, Timeout: 5 * time.Second,
	})
	if n := attempts.Load(); n != 3 {
		t.Fatalf("attempts = %d, want 3", n)
	}
}

func TestEngineExponentialBackoffGrows(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	var mu sync.Mutex
	var stamps []time.Time
	h.On("retry.backoff", func(*Ctx) error {
		mu.Lock()
		defer mu.Unlock()
		stamps = append(stamps, time.Now())
		if len(stamps) < 3 {
			return errors.New("retry")
		}
		return nil
	})
	engineStart(t, h)
	engineMustWait(t, h, "retry.backoff", engineObj{}, EmitOptions{
		Attempts: 2, RetryDelay: 30 * time.Millisecond, RetryBackoff: Exponential, Timeout: 5 * time.Second,
	})

	mu.Lock()
	defer mu.Unlock()
	if len(stamps) != 3 {
		t.Fatalf("handler ran %d times, want 3", len(stamps))
	}
	gap1, gap2 := stamps[1].Sub(stamps[0]), stamps[2].Sub(stamps[1])
	if gap2 <= gap1 {
		t.Fatalf("expected exponential growth: gap1=%s gap2=%s", gap1, gap2)
	}
}

// ─── Per-handler concurrency ────────────────────────────────────────────────

func TestEnginePerHandlerConcurrencyCap(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	var active, maxActive atomic.Int32
	h.On("concur.cap", func(*Ctx) error {
		n := active.Add(1)
		for {
			m := maxActive.Load()
			if n <= m || maxActive.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(80 * time.Millisecond)
		active.Add(-1)
		return nil
	}, HandlerOptions{Concurrency: 2})
	engineStart(t, h)

	// Six ids, so six jobs rather than one deduplicated six times.
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := h.EmitAndWait(bg(), "concur.cap", engineObj{}, EmitOptions{
				ID: fmt.Sprintf("concur-%d", i), Timeout: 5 * time.Second,
			})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("EmitAndWait: %v", err)
		}
	}
	if m := maxActive.Load(); m > 2 {
		t.Fatalf("expected max 2 concurrent, got %d", m)
	}
}

// ─── Define ─────────────────────────────────────────────────────────────────

type engineTypedData struct {
	X int `json:"x"`
}

func TestEngineDefinedJobReceivesTypedData(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	var receivedX atomic.Int64
	job := Define(Spec[engineTypedData]{
		Name: "dj.typed",
		Handler: func(c *Context[engineTypedData]) error {
			receivedX.Store(int64(c.Data.X))
			return nil
		},
	})
	h.Register(job.Definition())
	engineStart(t, h)
	engineMustWait(t, h, "dj.typed", engineObj{"x": 99})
	if x := receivedX.Load(); x != 99 {
		t.Fatalf("handler saw x = %d, want 99", x)
	}
}

// ─── Priority ───────────────────────────────────────────────────────────────

func TestEngineHigherPriorityProcessedFirst(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t, func(o *Options) { o.Concurrency = 1 })
	var mu sync.Mutex
	var order []int
	allDone := make(chan struct{})
	h.On("prio.test", func(c *Ctx) error {
		var d struct {
			P int `json:"p"`
		}
		if err := c.Bind(&d); err != nil {
			return err
		}
		mu.Lock()
		order = append(order, d.P)
		if len(order) == 3 {
			close(allDone)
		}
		mu.Unlock()
		return nil
	})

	// All three are queued before the workers start, so one claim sees them
	// together. EmitAndWait is avoided: it would re-add the same ids with new
	// scores and disturb the ordering under test.
	for _, p := range []int{1, 10, 5} {
		if _, err := h.EmitAsync(bg(), "prio.test", engineObj{"p": p}, EmitOptions{ID: fmt.Sprintf("p%d", p), Priority: p}); err != nil {
			t.Fatal(err)
		}
	}
	engineStart(t, h)
	engineAwait(t, allDone, "all three priority jobs")

	mu.Lock()
	defer mu.Unlock()
	if want := []int{10, 5, 1}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

// ─── Delayed jobs ───────────────────────────────────────────────────────────

func TestEngineDelayedJobNotProcessedEarly(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	var ran atomic.Bool
	h.On("delay.test", func(*Ctx) error { ran.Store(true); return nil })
	engineStart(t, h)

	h.Emit("delay.test", engineObj{}, EmitOptions{Delay: time.Now().Add(5 * time.Second)})
	// A fixed sleep because the assertion is that nothing happens: four poll
	// cycles in which the job could have been claimed and was not.
	time.Sleep(200 * time.Millisecond)
	if ran.Load() {
		t.Fatal("delayed job ran before its delay")
	}
}

// ─── Chaining from inside a handler ─────────────────────────────────────────

func TestEngineHandlerChainsViaCtxEmitAsync(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	chainRan := make(chan struct{})
	h.On("chain.start", func(c *Ctx) error {
		_, err := c.EmitAsync(c.Context(), "chain.end", engineObj{})
		return err
	})
	h.On("chain.end", func(*Ctx) error { close(chainRan); return nil })
	engineStart(t, h)
	engineMustWait(t, h, "chain.start", engineObj{})
	engineAwait(t, chainRan, "chain.end to run")
}

// ─── EmitBatch ──────────────────────────────────────────────────────────────

func TestEngineEmitBatchReturnsOneIDPerEntry(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	h.On("batch.a", engineNoop)
	h.On("batch.b", engineNoop)
	ids, err := h.EmitBatch(bg(), []BatchEntry{
		{Event: "batch.a", Data: engineObj{"n": 1}},
		{Event: "batch.b", Data: engineObj{"n": 2}},
		{Event: "batch.a", Data: engineObj{"n": 3}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 3 {
		t.Fatalf("got %d ids, want 3", len(ids))
	}
	for i, id := range ids {
		if id == "" {
			t.Fatalf("ids[%d] is empty", i)
		}
	}
}

func TestEngineEmitBatchEmptyInput(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	ids, err := h.EmitBatch(bg(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 0 {
		t.Fatalf("ids = %v, want none", ids)
	}
}

func TestEngineEmitBatchJobsAllProcessed(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	const n = 10
	var count atomic.Int32
	done := make(chan struct{})
	h.On("batch.count", func(*Ctx) error {
		if count.Add(1) == n {
			close(done)
		}
		return nil
	})
	engineStart(t, h)

	entries := make([]BatchEntry, n)
	for i := range entries {
		entries[i] = BatchEntry{Event: "batch.count", Data: engineObj{"i": i}}
	}
	ids, err := h.EmitBatch(bg(), entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != n {
		t.Fatalf("got %d ids, want %d", len(ids), n)
	}
	engineAwait(t, done, "every batch job to run")
	if c := count.Load(); c != n {
		t.Fatalf("count = %d, want %d", c, n)
	}
}

func TestEngineEmitBatchSameIDAsEmitAsync(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	h.On("batch.dedup", engineNoop)
	ids, err := h.EmitBatch(bg(), []BatchEntry{{Event: "batch.dedup", Data: engineObj{"x": 42}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 {
		t.Fatalf("got %d ids, want 1", len(ids))
	}
	single, err := h.EmitAsync(bg(), "batch.dedup", engineObj{"x": 42})
	if err != nil {
		t.Fatal(err)
	}
	if ids[0] != single {
		t.Fatalf("batch id %q != single id %q", ids[0], single)
	}
}

func TestEngineEmitBatchFailureLeavesNoOrphanState(t *testing.T) {
	t.Parallel()
	// Each entry stages one state-key SET, so the third falls inside the
	// chunk's transaction.
	h, db := newTestHound(t, func(o *Options) {
		o.DB = &engineFlakyStorage{Memory: o.DB.(*Memory), failAt: 3}
	})
	h.On("batch.fail", engineNoop)

	_, err := h.EmitBatch(bg(), []BatchEntry{
		{Event: "batch.fail", Data: engineObj{"i": 1}},
		{Event: "batch.fail", Data: engineObj{"i": 2}},
		{Event: "batch.fail", Data: engineObj{"i": 3}},
	})
	engineRejects(t, err, "forced set failure")

	_, keys, err := db.Scan(bg(), "0", "queues:default:*:waiting", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("expected zero orphan state keys, got %d: %v", len(keys), keys)
	}
}

func TestEngineEmitBatchAppliesStateTTL(t *testing.T) {
	t.Parallel()
	h, db := newTestHound(t, func(o *Options) { o.JobStateTTL = time.Second })
	h.On("batch.ttl", engineNoop)
	before := nowMs()
	ids, err := h.EmitBatch(bg(), []BatchEntry{
		{Event: "batch.ttl", Data: engineObj{"i": 1}},
		{Event: "batch.ttl", Data: engineObj{"i": 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 {
		t.Fatalf("got %d ids, want 2", len(ids))
	}
	for _, id := range ids {
		key := "queues:default:" + id + ":waiting"
		if _, ok, err := db.Get(bg(), key); err != nil || !ok {
			t.Fatalf("state key for %s should exist (ok=%v err=%v)", id, ok, err)
		}
		// Hound's test stops at "the key exists", which a record written
		// with no TTL at all also passes. The expiry is what the test is
		// named for, and here it can be read.
		db.mu.Lock()
		expiresAt := db.kv[key].expiresAt
		db.mu.Unlock()
		if expiresAt < before+1000 || expiresAt > nowMs()+1000 {
			t.Fatalf("state key for %s expires at %d, want about one second after %d", id, expiresAt, before)
		}
	}
}

func TestEngineEmitBatchChunksAtClaimCount(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t, func(o *Options) { o.ClaimCount = 5 })
	h.On("batch.chunk", engineNoop)
	const n = 25
	entries := make([]BatchEntry, n)
	for i := range entries {
		entries[i] = BatchEntry{Event: "batch.chunk", Data: engineObj{"i": i}}
	}
	ids, err := h.EmitBatch(bg(), entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != n {
		t.Fatalf("got %d ids, want %d", len(ids), n)
	}
	unique := map[string]bool{}
	for i, id := range ids {
		unique[id] = true
		// Five chunks of five: the ids must come back in entry order, not
		// in whatever order the chunks happened to be assembled.
		if want := JobID("batch.chunk", engineObj{"i": i}); id != want {
			t.Fatalf("ids[%d] = %q, want %q", i, id, want)
		}
	}
	if len(unique) != n {
		t.Fatalf("%d unique ids, want %d", len(unique), n)
	}
}

func TestEngineCtxEmitBatchEnqueuesChildren(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	var childCount atomic.Int32
	done := make(chan struct{})
	h.On("child.task", func(*Ctx) error {
		if childCount.Add(1) == 4 {
			close(done)
		}
		return nil
	})
	h.On("parent.fanout", func(c *Ctx) error {
		_, err := c.EmitBatch(c.Context(), []BatchEntry{
			{Event: "child.task", Data: engineObj{"i": 1}},
			{Event: "child.task", Data: engineObj{"i": 2}},
			{Event: "child.task", Data: engineObj{"i": 3}},
			{Event: "child.task", Data: engineObj{"i": 4}},
		})
		return err
	})
	engineStart(t, h)
	h.Emit("parent.fanout", engineObj{})
	engineAwait(t, done, "the four children to run")
	if c := childCount.Load(); c != 4 {
		t.Fatalf("childCount = %d, want 4", c)
	}
}

// ─── Ctx.Log ────────────────────────────────────────────────────────────────

func TestEngineCtxLogAppendsWithoutFailing(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	h.On("log.test", func(c *Ctx) error {
		c.Log("step one")
		c.Log(engineObj{"detail": "step two", "value": 42})
		return nil
	})
	engineStart(t, h)
	engineMustWait(t, h, "log.test", engineObj{})
}

// ─── Throughput ─────────────────────────────────────────────────────────────

func TestEngineProcessesManyJobsUpToConcurrency(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t, func(o *Options) { o.Concurrency = 5 })
	var completed atomic.Int32
	h.On("throughput.test", func(*Ctx) error { completed.Add(1); return nil })
	engineStart(t, h)

	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := h.EmitAndWait(bg(), "throughput.test", engineObj{"i": i}, EmitOptions{
				ID: fmt.Sprintf("t%d", i), Timeout: 5 * time.Second,
			})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("EmitAndWait: %v", err)
		}
	}
	if c := completed.Load(); c != n {
		t.Fatalf("completed = %d, want %d", c, n)
	}
}

// ─── Retry decision consistency ─────────────────────────────────────────────

func TestEngineShouldRetryVetoFailsAtOnce(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t, func(o *Options) {
		o.Retry.ShouldRetry = func(error, int) bool { return false }
	})
	var attempts atomic.Int32
	h.On("retry.veto", func(*Ctx) error {
		attempts.Add(1)
		return errors.New("veto-fail")
	})
	engineStart(t, h)

	// Attempts says five, the predicate says none. The failure has to be
	// announced on the first one — if the Hound and the processor disagreed
	// about whether a retry is coming, this would sit until the 5s timeout.
	start := time.Now()
	_, err := h.EmitAndWait(bg(), "retry.veto", engineObj{}, EmitOptions{
		Attempts: 5, RetryDelay: 10 * time.Millisecond, Timeout: 5 * time.Second,
	})
	engineRejects(t, err, "veto-fail")
	if elapsed := time.Since(start); elapsed >= 3*time.Second {
		t.Fatalf("rejected after %s: by the timeout, not the failure notification", elapsed)
	}
	if n := attempts.Load(); n != 1 {
		t.Fatalf("attempts = %d, want 1", n)
	}
}

func TestEngineMissingHandlerIsTerminalConfigError(t *testing.T) {
	t.Parallel()
	h, db := newTestHound(t)
	h.On("cfg.known", engineNoop, HandlerOptions{Queue: "cfgq"})
	engineStart(t, h)

	_, err := h.EmitAndWait(bg(), "cfg.unknown", engineObj{}, EmitOptions{
		Queue: "cfgq", ID: "cfg-job-1", Attempts: 3, RetryDelay: 10 * time.Millisecond, Timeout: 5 * time.Second,
	})
	engineRejects(t, err, "No handler")

	// Long enough for a 10ms retry to have been claimed and failed again, if
	// one had been scheduled.
	time.Sleep(200 * time.Millisecond)
	_, failed, err := db.Scan(bg(), "0", "queues:cfgq:cfg-job-1:failed:*", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(failed) != 1 {
		t.Fatalf("%d failed executions, want exactly 1 (no retries): %v", len(failed), failed)
	}
	if v, ok, err := db.Get(bg(), "queues:cfgq:cfg-job-1:delayed"); err != nil || ok {
		t.Fatalf("a retry was scheduled: delayed record = %q (ok=%v err=%v)", v, ok, err)
	}
}

// ─── EmitAndWait waiters ────────────────────────────────────────────────────

func TestEngineConcurrentEmitAndWaitSamePayloadBothResolve(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	h.On("wait.dup", func(*Ctx) error { time.Sleep(30 * time.Millisecond); return nil })
	engineStart(t, h)

	// Same event and payload, so the same id, so two waiters on one job. One
	// waiter per id would let the second replace the first, which then hangs.
	var ids [2]string
	var errs [2]error
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids[i], errs[i] = h.EmitAndWait(bg(), "wait.dup", engineObj{"k": 1}, EmitOptions{Timeout: 5 * time.Second})
		}()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("EmitAndWait: %v, %v", errs[0], errs[1])
	}
	if ids[0] != ids[1] {
		t.Fatalf("ids differ: %q != %q", ids[0], ids[1])
	}
}

func TestEngineEmitAndWaitTimeoutIsTyped(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	h.On("e2e.typed.timeout", engineNoop)
	// Not started, so the job cannot finish and the wait has to run out.
	_, err := h.EmitAndWait(bg(), "e2e.typed.timeout", engineObj{}, EmitOptions{Timeout: 50 * time.Millisecond})
	var te *TimeoutError
	if !errors.As(err, &te) || !IsTimeoutError(err) {
		t.Fatalf("err = %v (%T), want a *TimeoutError", err, err)
	}
}

// ─── Metrics ────────────────────────────────────────────────────────────────

func TestEngineMetricsReportsCountersAndLengths(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	h.On("metrics.ok", engineNoop)
	h.On("metrics.bad", func(*Ctx) error { return errors.New("boom") })
	engineStart(t, h)

	engineMustWait(t, h, "metrics.ok", engineObj{})
	_, _ = engineWait(h, "metrics.bad", engineObj{})

	m, err := h.Metrics(bg())
	if err != nil {
		t.Fatal(err)
	}
	var q *QueueMetrics
	for i := range m.Queues {
		if m.Queues[i].Name == "default" {
			q = &m.Queues[i]
		}
	}
	if q == nil {
		t.Fatalf("default queue should be reported: %+v", m.Queues)
	}
	if q.Completed != 1 || q.Failed != 1 {
		t.Errorf("default queue completed=%d failed=%d, want 1 and 1", q.Completed, q.Failed)
	}
	if m.Totals.Completed != 1 || m.Totals.Failed != 1 {
		t.Errorf("totals completed=%d failed=%d, want 1 and 1", m.Totals.Completed, m.Totals.Failed)
	}
	if m.UptimeSeconds < 0 {
		t.Errorf("UptimeSeconds = %d", m.UptimeSeconds)
	}
}

// ─── Middleware ─────────────────────────────────────────────────────────────

// engineTrace is the `order: string[]` hound's middleware tests push to.
type engineTrace struct {
	mu    sync.Mutex
	steps []string
}

func (tr *engineTrace) add(step string) {
	tr.mu.Lock()
	tr.steps = append(tr.steps, step)
	tr.mu.Unlock()
}

func (tr *engineTrace) want(t *testing.T, want ...string) {
	t.Helper()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if !reflect.DeepEqual(tr.steps, want) {
		t.Fatalf("order = %v, want %v", tr.steps, want)
	}
}

func TestEngineMiddlewareRunsBeforeAndAfterHandler(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	var order engineTrace
	h.Use(func(_ *Ctx, next func() error) error {
		order.add("before")
		err := next()
		order.add("after")
		return err
	})
	h.On("mw.order", func(*Ctx) error { order.add("handler"); return nil })
	engineStart(t, h)
	engineMustWait(t, h, "mw.order", engineObj{})
	order.want(t, "before", "handler", "after")
}

func TestEngineMiddlewareRunsInRegistrationOrder(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	var order engineTrace
	h.Use(func(_ *Ctx, next func() error) error {
		order.add("mw1-before")
		err := next()
		order.add("mw1-after")
		return err
	})
	h.Use(func(_ *Ctx, next func() error) error {
		order.add("mw2-before")
		err := next()
		order.add("mw2-after")
		return err
	})
	h.On("mw.multi", func(*Ctx) error { order.add("handler"); return nil })
	engineStart(t, h)
	engineMustWait(t, h, "mw.multi", engineObj{})
	order.want(t, "mw1-before", "mw2-before", "handler", "mw2-after", "mw1-after")
}

func TestEngineMiddlewareReceivesCtxFields(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	seen := make(chan [2]string, 1)
	h.Use(func(c *Ctx, next func() error) error {
		seen <- [2]string{c.Name, c.Queue}
		return next()
	})
	h.On("mw.ctx", engineNoop, HandlerOptions{Queue: "myqueue"})
	engineStart(t, h)
	engineMustWait(t, h, "mw.ctx", engineObj{})
	if got := <-seen; got != [2]string{"mw.ctx", "myqueue"} {
		t.Fatalf("middleware saw name=%q queue=%q, want mw.ctx on myqueue", got[0], got[1])
	}
}

func TestEngineMiddlewareErrorFailsJob(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	h.Use(func(*Ctx, func() error) error { return errors.New("middleware boom") })
	h.On("mw.throw", engineNoop)
	engineStart(t, h)
	_, err := engineWait(h, "mw.throw", engineObj{})
	engineRejects(t, err, "")
	// The wait running out is also an error, and it would mean the job was
	// never failed at all.
	if IsTimeoutError(err) {
		t.Fatalf("the wait timed out instead of the job failing: %v", err)
	}
}

func TestEngineMiddlewareSkippingNextSkipsHandler(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	var handlerRan atomic.Bool
	h.Use(func(*Ctx, func() error) error { return nil })
	h.On("mw.skip", func(*Ctx) error { handlerRan.Store(true); return nil })
	engineStart(t, h)
	// The job completes — nothing failed — but the handler never ran.
	engineMustWait(t, h, "mw.skip", engineObj{})
	if handlerRan.Load() {
		t.Fatal("handler ran although the middleware never called next")
	}
}

func TestEngineUseIsChainable(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	var count atomic.Int32
	h.
		Use(func(_ *Ctx, next func() error) error { count.Add(1); return next() }).
		Use(func(_ *Ctx, next func() error) error { count.Add(1); return next() })
	h.On("mw.chain", engineNoop)
	engineStart(t, h)
	engineMustWait(t, h, "mw.chain", engineObj{})
	if c := count.Load(); c != 2 {
		t.Fatalf("count = %d, want 2", c)
	}
}

// ─── Per-handler timeout ────────────────────────────────────────────────────

func TestEngineTimeoutFastHandlerCompletes(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	var ran atomic.Bool
	h.On("timeout.fast", func(*Ctx) error { ran.Store(true); return nil },
		HandlerOptions{Timeout: 500 * time.Millisecond})
	engineStart(t, h)
	engineMustWait(t, h, "timeout.fast", engineObj{})
	if !ran.Load() {
		t.Fatal("handler did not run")
	}
}

func TestEngineTimeoutSlowHandlerFails(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	// Blocked on a channel rather than a sleep, and released when the test
	// ends: the timeout cannot stop the goroutine, only stop waiting for it.
	block := make(chan struct{})
	defer close(block)
	h.On("timeout.slow", func(*Ctx) error { <-block; return nil },
		HandlerOptions{Timeout: 50 * time.Millisecond})
	engineStart(t, h)
	_, err := engineWait(h, "timeout.slow", engineObj{})
	engineRejects(t, err, "")
	if IsTimeoutError(err) {
		t.Fatalf("the 3s wait ran out instead of the 50ms handler timeout failing the job: %v", err)
	}
}

func TestEngineTimeoutErrorNamesJobAndDuration(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	block := make(chan struct{})
	defer close(block)
	h.On("timeout.msg", func(*Ctx) error { <-block; return nil },
		HandlerOptions{Timeout: 50 * time.Millisecond})
	engineStart(t, h)
	_, err := engineWait(h, "timeout.msg", engineObj{})
	engineRejects(t, err, "timeout.msg")
	engineRejects(t, err, "50ms")
}

func TestEngineTimeoutCoversMiddlewareChain(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	block := make(chan struct{})
	defer close(block)
	h.Use(func(_ *Ctx, next func() error) error {
		<-block
		return next()
	})
	h.On("timeout.mw", engineNoop, HandlerOptions{Timeout: 50 * time.Millisecond})
	engineStart(t, h)
	_, err := engineWait(h, "timeout.mw", engineObj{})
	engineRejects(t, err, "")
	if IsTimeoutError(err) {
		t.Fatalf("the 3s wait ran out instead of the 50ms handler timeout failing the job: %v", err)
	}
}

func TestEngineNoTimeoutWhenUnset(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	var ran atomic.Bool
	h.On("timeout.none", func(*Ctx) error {
		time.Sleep(100 * time.Millisecond)
		ran.Store(true)
		return nil
	})
	engineStart(t, h)
	engineMustWait(t, h, "timeout.none", engineObj{})
	if !ran.Load() {
		t.Fatal("handler did not finish")
	}
}

// A typed emit carries the Spec's retry budget; an emit by name carries only
// its own options, as in hound.
func TestEngineTypedEmitUsesTheSpecsAttempts(t *testing.T) {
	t.Parallel()
	h, db := newTestHound(t)
	job := Define(Spec[None]{
		Name: "typed.attempts", Queue: "tasks", Attempts: 3,
		Handler: func(c *Context[None]) error { return nil },
	})
	h.Register(job.Definition())

	stored := func(id string) Data {
		t.Helper()
		raw, ok, err := db.Get(bg(), stateKey("tasks", id, Waiting))
		if err != nil || !ok {
			t.Fatalf("no waiting record for %s (err %v)", id, err)
		}
		var d Data
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			t.Fatal(err)
		}
		return d
	}

	id, err := job.EmitAsync(bg(), h, None{}, EmitOptions{ID: "from-spec"})
	if err != nil {
		t.Fatal(err)
	}
	if got := stored(id).RetryCount; got != 3 {
		t.Errorf("typed emit: retryCount = %d, want the Spec's 3", got)
	}
	id, _ = job.EmitAsync(bg(), h, None{}, EmitOptions{ID: "own", Attempts: 1})
	if got := stored(id).RetryCount; got != 1 {
		t.Errorf("typed emit with its own Attempts: retryCount = %d, want 1", got)
	}
	id, _ = h.EmitAsync(bg(), "typed.attempts", nil, EmitOptions{ID: "by-name"})
	if got := stored(id).RetryCount; got != 0 {
		t.Errorf("emit by name: retryCount = %d, want 0 — hound does not consult the handler", got)
	}
}

// A Hound built before the program installs its logger — a package-level var,
// which is where one usually lives — must log through the installed one.
func TestLogFollowsTheDefaultInstalledAfterNew(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := New(Options{DB: NewMemory(), NoShutdownHook: true})

	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	h.log.Error("jobs: claim failed", slog.String("queue", "tasks"))

	var line struct{ Level, Msg, Queue string }
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("not one JSON line: %q", buf.String())
	}
	if line.Level != "ERROR" || line.Msg != "jobs: claim failed" || line.Queue != "tasks" {
		t.Fatalf("logged %+v", line)
	}
}
