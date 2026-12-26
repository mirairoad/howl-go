package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// claimCounter is a Memory that counts the claims made of it — the round trip
// a worker with nothing to run should not be making.
type claimCounter struct {
	*Memory
	claims atomic.Int64
}

func (c *claimCounter) Eval(ctx context.Context, script string, keys []string, args ...any) (any, error) {
	c.claims.Add(1)
	return c.Memory.Eval(ctx, script, keys, args...)
}

// A job that finds its handler full goes back on the queue due at once, and
// the loop used to claim it and put it back until a slot came free: ten jobs
// behind a limit of 2 were 30,751 commands on a Redis server, 197 of them the
// jobs' own. Nothing is asked now until a slot is free, and then for one job.
//
// The poll interval here is a second and the jobs take a fifth of that
// between them, so they can only have finished if each freed slot was taken
// when it came free rather than at the next poll.
func TestFullHandlerIsAskedAgainOnlyWhenASlotIsFree(t *testing.T) {
	t.Parallel()
	const (
		jobs = 12
		work = 30 * time.Millisecond
		poll = time.Second
	)
	db := &claimCounter{Memory: NewMemory()}
	h := New(Options{DB: db, Concurrency: 4, PollInterval: poll, JobStateTTL: time.Minute, NoShutdownHook: true})
	t.Cleanup(h.Stop)

	var (
		mu            sync.Mutex
		ran           = map[string]int{}
		running, peak atomic.Int32
	)
	h.On("limit.step", func(c *Ctx) error {
		n := running.Add(1)
		defer running.Add(-1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(work)
		mu.Lock()
		ran[c.ID]++
		mu.Unlock()
		return nil
	}, HandlerOptions{Concurrency: 2})

	entries := make([]BatchEntry, jobs)
	for i := range entries {
		entries[i] = BatchEntry{Event: "limit.step", Options: EmitOptions{ID: fmt.Sprintf("j%d", i)}}
	}
	if _, err := h.EmitBatch(bg(), entries); err != nil {
		t.Fatal(err)
	}
	// An emit's score carries a fraction of a millisecond for ordering, so a
	// job is not due in the very millisecond it was emitted — and a first
	// claim that came back short would be the poll this test must not wait.
	time.Sleep(5 * time.Millisecond)

	start := time.Now()
	engineStart(t, h)
	done := func() int { mu.Lock(); defer mu.Unlock(); return len(ran) }
	eventually(t, 5*time.Second, "all twelve to run", func() bool { return done() == jobs })
	took := time.Since(start)
	claims := db.claims.Load()

	if took > poll*7/10 {
		t.Errorf("twelve 30ms jobs two at a time took %s: freed slots waited for the poll", took)
	}
	// One claim finds the twelve; after that, one for each slot that comes
	// free, and a few that find the queue empty at the end. The loop this
	// replaces made 2,900 here, and took 1.16s over them: a job that found
	// the limit full was not due again until a poll interval after its emit.
	if claims > 3*jobs {
		t.Errorf("%d claims for %d jobs: a full handler is being asked again and again", claims, jobs)
	}
	if p := peak.Load(); p > 2 {
		t.Errorf("%d ran at once, the handler's Concurrency is 2", p)
	}
	mu.Lock()
	defer mu.Unlock()
	for id, n := range ran {
		if n != 1 {
			t.Errorf("%s ran %d times", id, n)
		}
	}
}

// What a waiting job costs on the wire, command for command: its usual read,
// and one write that takes it out of the processing set and puts it on the
// queue together. Then nothing while the handler is full, one job when a slot
// comes free, and everything again once the poll interval has passed.
func TestRoundTripsFullHandler(t *testing.T) {
	t.Parallel()
	h, tr, r := roundTripWorker(t, func(o *Options) { o.PollInterval = 150 * time.Millisecond })
	gate, entered := make(chan struct{}), make(chan struct{}, 1)
	var first atomic.Bool
	h.On("f.job", func(c *Ctx) error {
		if first.CompareAndSwap(false, true) {
			entered <- struct{}{}
			<-gate
		}
		return nil
	}, HandlerOptions{Queue: "fq", Concurrency: 1})

	ids := make([]string, 4)
	for i := range ids {
		ids[i], _ = h.EmitAsync(bg(), "f.job", map[string]int{"i": i})
	}
	// An emit's score carries a fraction of a millisecond for ordering, so a
	// job is not due in the very millisecond it was emitted.
	time.Sleep(2 * time.Millisecond)

	proc := newProcessor(h.base, h.o, []string{"fq"}, h.handle, h.log)
	cycle := func() [][]string {
		for _, m := range proc.consumer.claimFrom("fq") {
			_ = proc.consumer.process(m)
		}
		return tr.take()
	}

	claimed := proc.consumer.claimFrom("fq")
	if len(claimed) != 4 {
		t.Fatalf("claimed %d, want all 4", len(claimed))
	}
	ran := make(chan struct{})
	go func() { _ = proc.consumer.process(claimed[0]); close(ran) }()
	<-entered
	tr.take()

	// The handler has its one job. The other three were claimed with it.
	for _, m := range claimed[1:] {
		_ = proc.consumer.process(m)
	}
	var want [][]string
	for _, m := range claimed[1:] {
		base := "queues:fq:" + m.id
		want = append(want,
			[]string{"GET queues:fq:paused", "GET " + base + ":waiting"},
			[]string{"ZREM queues:fq:processing " + m.id, "ZADD queues:fq:q " + m.id},
		)
	}
	assertTrips(t, "three jobs finding the handler full", tr.take(), want)
	if q, _ := r.ZCard(bg(), qKey("fq")); q != 3 {
		t.Fatalf("%d on the queue, want the 3 that are waiting", q)
	}
	if p, _ := r.ZCard(bg(), pKey("fq")); p != 1 {
		t.Fatalf("%d claimed, want the 1 that is running", p)
	}
	tr.take()

	// Full: nothing is sent, though three jobs are due.
	for range 5 {
		if again := cycle(); len(again) != 0 {
			t.Fatalf("a full handler's queue was polled: %v", again)
		}
	}

	// A slot: one job is claimed for it, and runs.
	close(gate)
	<-ran
	tr.take()
	if one := cycle(); len(one) != 6 {
		t.Fatalf("the freed slot took %d round trips, want one job's 6:\n%v", len(one), one)
	}
	if q, _ := r.ZCard(bg(), qKey("fq")); q != 2 {
		t.Fatalf("%d on the queue after one slot came free, want 2", q)
	}
	tr.take()

	// The interval: a full claim again, which here finds the handler free.
	time.Sleep(170 * time.Millisecond)
	if rest := cycle(); len(rest) != 2+4*2 {
		t.Fatalf("the claim after the interval took %d round trips, want 10 for the two jobs left:\n%v", len(rest), rest)
	}
	if q, _ := r.ZCard(bg(), qKey("fq")); q != 0 {
		t.Fatalf("%d left on the queue", q)
	}
}

// The queue is not the handler's. While one handler is full, a job on the
// same queue that another handler could run is found within a poll interval —
// what it waits on an idle queue — and the full handler's own job is not run
// in passing.
func TestFullHandlerLeavesItsQueueToTheOthers(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t, func(o *Options) { o.PollInterval = 60 * time.Millisecond })
	gate := make(chan struct{})
	var slow, quick atomic.Int32
	h.On("shared.slow", func(c *Ctx) error { slow.Add(1); <-gate; return nil }, HandlerOptions{Queue: "shared", Concurrency: 1})
	h.On("shared.quick", func(c *Ctx) error { quick.Add(1); return nil }, HandlerOptions{Queue: "shared"})
	engineStart(t, h)

	h.Emit("shared.slow", map[string]int{"n": 1})
	h.Emit("shared.slow", map[string]int{"n": 2})
	eventually(t, 2*time.Second, "the first slow job to start", func() bool { return slow.Load() == 1 })
	// Long enough for the second to have been claimed and put back.
	time.Sleep(150 * time.Millisecond)

	for i := range 3 {
		h.Emit("shared.quick", map[string]int{"n": i})
		eventually(t, time.Second, "a quick job to run beside a full handler", func() bool { return quick.Load() == int32(i+1) })
	}
	if n := slow.Load(); n != 1 {
		t.Fatalf("%d slow jobs started with a limit of 1 and the first still running", n)
	}

	close(gate)
	eventually(t, 2*time.Second, "the waiting slow job to run", func() bool { return slow.Load() == 2 })
	time.Sleep(150 * time.Millisecond)
	if s, q := slow.Load(), quick.Load(); s != 2 || q != 3 {
		t.Fatalf("slow ran %d times and quick %d, want 2 and 3", s, q)
	}
}

// exerciseFullHandler is a queue's worth of jobs behind a handler that takes
// one at a time, on whatever storage h was built on. Each runs once, and each
// is in the processing set for as long as it runs: that entry is all the
// Reaper has to find it by if the worker dies.
//
// Hound puts a waiting job back and then its processor acks it once more,
// and that ack could land after the job had been claimed again and was about
// to run. Over Redis, with 200 jobs here, a running job was missing from the
// processing set at 4 and at 8 of 800 looks.
func exerciseFullHandler(t *testing.T, h *Hound, db Storage, prefix string, jobs int) {
	t.Helper()
	var (
		mu        sync.Mutex
		ran       = map[string]int{}
		unclaimed atomic.Int32
		running   atomic.Int32
		together  atomic.Int32
	)
	h.On(prefix+".step", func(c *Ctx) error {
		if running.Add(1) > 1 {
			together.Add(1)
		}
		defer running.Add(-1)
		for range 3 {
			if _, ok, _ := db.ZScore(bg(), pKey(c.Queue), c.ID); !ok {
				unclaimed.Add(1)
			}
			time.Sleep(2 * time.Millisecond)
		}
		mu.Lock()
		ran[c.ID]++
		mu.Unlock()
		return nil
	}, HandlerOptions{Queue: prefix + "-one", Concurrency: 1})
	if err := h.Start(bg()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	for i := range jobs {
		h.Emit(prefix+".step", map[string]int{"n": i})
	}
	done := func() int { mu.Lock(); defer mu.Unlock(); return len(ran) }
	eventually(t, 20*time.Second, "every job to run", func() bool { return done() == jobs })
	// Long enough for one that was going to run twice to have done so.
	time.Sleep(100 * time.Millisecond)

	if n := unclaimed.Load(); n != 0 {
		t.Errorf("a running job was missing from the processing set %d times", n)
	}
	if n := together.Load(); n != 0 {
		t.Errorf("two ran at once %d times, the handler's Concurrency is 1", n)
	}
	mu.Lock()
	defer mu.Unlock()
	for id, n := range ran {
		if n != 1 {
			t.Errorf("%s ran %d times", id, n)
		}
	}
}

func TestRunningJobIsAlwaysClaimed(t *testing.T) {
	t.Parallel()
	h, db := newTestHound(t, func(o *Options) { o.PollInterval = 5 * time.Millisecond; o.Concurrency = 6 })
	exerciseFullHandler(t, h, db, "claimed", 40)
}

// stranding is a Storage that looks, each time a job leaves the processing
// set, for where it went: back on the queue, or finished. One that is in
// neither sorted set with a record still saying it has work to do is a job
// nothing will ever claim, if the worker dies at that moment.
type stranding struct {
	Storage
	queue    string
	stranded atomic.Int32
}

func (s *stranding) ZRem(ctx context.Context, key string, members ...string) (int64, error) {
	n, err := s.Storage.ZRem(ctx, key, members...)
	if key != pKey(s.queue) {
		return n, err
	}
	for _, id := range members {
		if _, queued, _ := s.Storage.ZScore(ctx, qKey(s.queue), id); queued {
			continue
		}
		for _, st := range activeStatuses {
			if _, ok, _ := s.Storage.Get(ctx, stateKey(s.queue, id, st)); ok {
				s.stranded.Add(1)
				break
			}
		}
	}
	return n, err
}

// Hound puts a waiting job back in two round trips: out of the processing
// set, then onto the queue. A worker killed between them has lost the job —
// its record says "waiting" and it is in neither sorted set. It is one write
// now, and there is no between.
func TestJobPutBackIsNeverInNeitherSet(t *testing.T) {
	t.Parallel()
	db := &stranding{Storage: NewMemory(), queue: "strand-one"}
	h := New(Options{DB: db, Concurrency: 6, PollInterval: 5 * time.Millisecond, JobStateTTL: time.Minute, NoShutdownHook: true})
	t.Cleanup(h.Stop)
	exerciseFullHandler(t, h, db, "strand", 30)
	if n := db.stranded.Load(); n != 0 {
		t.Fatalf("%d times a job left the processing set for nowhere", n)
	}
}

// dying is a Storage whose process can be killed: after kill every call
// fails, as it does for a worker that is no longer there.
type dying struct {
	Storage
	dead atomic.Bool
}

var errDead = errors.New("dead")

func (d *dying) Get(ctx context.Context, key string) (string, bool, error) {
	if d.dead.Load() {
		return "", false, errDead
	}
	return d.Storage.Get(ctx, key)
}

func (d *dying) Set(ctx context.Context, key, value string, args ...any) (bool, error) {
	if d.dead.Load() {
		return false, errDead
	}
	return d.Storage.Set(ctx, key, value, args...)
}

func (d *dying) ZAdd(ctx context.Context, key string, score float64, member string) (int64, error) {
	if d.dead.Load() {
		return 0, errDead
	}
	return d.Storage.ZAdd(ctx, key, score, member)
}

func (d *dying) ZRem(ctx context.Context, key string, members ...string) (int64, error) {
	if d.dead.Load() {
		return 0, errDead
	}
	return d.Storage.ZRem(ctx, key, members...)
}

func (d *dying) Eval(ctx context.Context, script string, keys []string, args ...any) (any, error) {
	if d.dead.Load() {
		return nil, errDead
	}
	return d.Storage.Eval(ctx, script, keys, args...)
}

func (d *dying) Pipeline() Pipeline { return &dyingPipeline{Pipeline: d.Storage.Pipeline(), d: d} }
func (d *dying) Multi() Pipeline    { return &dyingPipeline{Pipeline: d.Storage.Multi(), d: d} }

type dyingPipeline struct {
	Pipeline
	d *dying
}

func (p *dyingPipeline) Exec(ctx context.Context) ([]Result, error) {
	if p.d.dead.Load() {
		return nil, errDead
	}
	return p.Pipeline.Exec(ctx)
}

// A worker killed while jobs wait on its full handler leaves every one of
// them where the next worker finds it: the waiting ones on the queue, the
// running one in the processing set for the Reaper. Nothing about a waiting
// job lives in the worker's memory, so there is nothing for a restart to
// lose — and the worker that takes over runs each of them once.
func TestJobsWaitingOnAFullHandlerSurviveTheWorker(t *testing.T) {
	t.Parallel()
	const jobs = 8
	db := NewMemory()
	quiet := func(o Options) Options {
		o.JobStateTTL, o.NoShutdownHook = time.Minute, true
		o.PollInterval = 30 * time.Millisecond
		return o
	}
	ids := make([]string, jobs)
	for i := range ids {
		ids[i] = fmt.Sprintf("r%d", i)
	}

	// The first worker: one slot, and the job that has it never finishes.
	line := &dying{Storage: db}
	first := New(quiet(Options{DB: line, Concurrency: 4}))
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang); first.Stop() })
	var started atomic.Int32
	var running atomic.Value
	first.On("restart.step", func(c *Ctx) error { running.Store(c.ID); started.Add(1); <-hang; return nil }, HandlerOptions{Queue: "restart", Concurrency: 1})
	for _, id := range ids {
		if _, err := first.EmitAsync(bg(), "restart.step", nil, EmitOptions{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	engineStart(t, first)
	eventually(t, 2*time.Second, "one job to be running and seven to be waiting", func() bool {
		q, _ := db.ZCard(bg(), qKey("restart"))
		p, _ := db.ZCard(bg(), pKey("restart"))
		return started.Load() == 1 && q == jobs-1 && p == 1
	})

	// Several poll intervals of waiting, then the worker is gone — whenever
	// that happens to be. Each job must be in one sorted set or the other.
	time.Sleep(100 * time.Millisecond)
	line.dead.Store(true)
	held := running.Load().(string)
	for _, id := range ids {
		_, queued, _ := db.ZScore(bg(), qKey("restart"), id)
		_, claimed, _ := db.ZScore(bg(), pKey("restart"), id)
		if queued == claimed || claimed != (id == held) {
			t.Fatalf("%s: on the queue %v, claimed %v — want the running job claimed and the rest queued", id, queued, claimed)
		}
	}

	// The second worker, on the same storage.
	second := New(quiet(Options{DB: db, Concurrency: 4}))
	t.Cleanup(second.Stop)
	var mu sync.Mutex
	ran := map[string]int{}
	second.On("restart.step", func(c *Ctx) error {
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		ran[c.ID]++
		mu.Unlock()
		return nil
	}, HandlerOptions{Queue: "restart", Concurrency: 1})
	engineStart(t, second)

	eventually(t, 5*time.Second, "the second worker to run the seven that were waiting", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(ran) == jobs-1
	})
	// Long enough for one that was going to run twice to have done so.
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	for _, id := range ids {
		want := 1
		if id == held {
			// Mid-run when its worker died: the Reaper's, after the
			// visibility timeout, and store_test.go's to prove.
			want = 0
		}
		if ran[id] != want {
			t.Errorf("%s ran %d times on the worker that took over, want %d", id, ran[id], want)
		}
	}
	if _, claimed, _ := db.ZScore(bg(), pKey("restart"), held); !claimed {
		t.Errorf("%s was running when its worker died and is no longer in the processing set: the Reaper cannot find it", held)
	}
	if q, _ := db.ZCard(bg(), qKey("restart")); q != 0 {
		t.Errorf("%d left on the queue", q)
	}
}

// A cron on the same queue as a full handler keeps its schedule. Its tick is
// found by the full claim the queue still gets once a poll interval, so it is
// no later than a tick on an idle queue — and each tick runs once.
func TestCronKeepsTimeBesideAFullHandler(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t, func(o *Options) { o.PollInterval = 50 * time.Millisecond })
	gate := make(chan struct{})
	t.Cleanup(func() { close(gate) })
	var slow atomic.Int32
	h.On("beside.slow", func(c *Ctx) error { slow.Add(1); <-gate; return nil }, HandlerOptions{Queue: "beside", Concurrency: 1})

	var mu sync.Mutex
	var ticks []time.Time
	h.On("beside.tick", func(c *Ctx) error {
		mu.Lock()
		ticks = append(ticks, time.Now())
		mu.Unlock()
		return nil
	}, HandlerOptions{Queue: "beside", Repeat: Cron("* * * * * *")})
	engineStart(t, h)

	// Full for the whole test, with two more waiting behind it.
	for i := range 3 {
		h.Emit("beside.slow", map[string]int{"n": i})
	}
	eventually(t, 2*time.Second, "the slow handler to fill", func() bool { return slow.Load() == 1 })

	seen := func() int { mu.Lock(); defer mu.Unlock(); return len(ticks) }
	from := seen()
	eventually(t, 6*time.Second, "three ticks beside a full handler", func() bool { return seen() >= from+3 })

	mu.Lock()
	defer mu.Unlock()
	for i := from + 1; i < len(ticks); i++ {
		// A second apart. Sooner is a tick that ran twice; later is not
		// asserted, because a tick found more than half its interval late is
		// skipped by design and a loaded machine can make one late.
		if gap := ticks[i].Sub(ticks[i-1]); gap < 700*time.Millisecond {
			t.Errorf("ticks %d and %d are %s apart, want a second", i-1, i, gap.Round(time.Millisecond))
		}
	}
	if n := slow.Load(); n != 1 {
		t.Errorf("%d slow jobs started, the handler's Concurrency is 1", n)
	}
}

// A cron more often than every ten seconds used to stop. The lock that lets
// one worker schedule the next tick was held for nine tenths of the interval
// rounded up to a whole second — the whole interval, under ten — so a tick
// that finished a little sooner past its second than the one before found the
// lock still held and scheduled nothing. Nothing was left on the queue to
// run, and nothing but a restart put it back: of forty crons of
// "* * * * * *", eleven had stopped after their second tick and thirty-eight
// after their fifth.
//
// This is those two ticks: one that finishes 400ms past its second, and the
// next, 50ms past its own.
func TestCronLockIsGoneByTheNextTick(t *testing.T) {
	t.Parallel()
	h, db := newTestHound(t)
	h.On("lock.tick", func(*Ctx) error { return nil }, HandlerOptions{Queue: "lockq", Repeat: Cron("* * * * * *")})
	h.mu.RLock()
	cron := h.cron[0]
	h.mu.RUnlock()
	if err := h.scheduleCron(bg(), cron); err != nil {
		t.Fatal(err)
	}
	id := JobID("lock.tick", nil)
	raw, _, _ := db.Get(bg(), stateKey("lockq", id, Delayed))
	var tick Data
	if err := json.Unmarshal([]byte(raw), &tick); err != nil {
		t.Fatalf("the cron's record: %v (%q)", err, raw)
	}
	due := func() int64 {
		score, _, _ := db.ZScore(bg(), qKey("lockq"), id)
		return int64(parseScore(score))
	}
	pastTheSecond := func(ms int64) {
		time.Sleep(time.Duration((ms-nowMs()%1000+1000)%1000) * time.Millisecond)
	}

	pastTheSecond(400)
	if err := h.scheduleCronNextTick(&tick, "lockq"); err != nil {
		t.Fatal(err)
	}
	first := due()
	if first%1000 != 0 || first <= nowMs() {
		t.Fatalf("the next tick is due at %d, want the next whole second after %d", first, nowMs())
	}

	pastTheSecond(50)
	if err := h.scheduleCronNextTick(&tick, "lockq"); err != nil {
		t.Fatal(err)
	}
	if second := due(); second != first+1000 {
		t.Fatalf("the tick after is due at %d, want %d: the lock from the tick before was still held, and the cron has stopped", second, first+1000)
	}
}
