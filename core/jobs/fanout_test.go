package jobs

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A handler with a Concurrency limit has fewer slots than the worker has
// goroutines. Which jobs of one claim get them must be the order they were
// claimed in — highest priority first — and not the order the goroutines
// happened to arrive in. Without message.awaitTurn this fails 97
// runs in 100; hound cannot fail it, being one thread.
func TestHandlerSlotsGoToTheHeadOfTheClaim(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t, func(o *Options) { o.Concurrency = 8 })

	var mu sync.Mutex
	var started []string
	h.On("slots.step", func(c *Ctx) error {
		mu.Lock()
		started = append(started, c.ID)
		mu.Unlock()
		time.Sleep(60 * time.Millisecond)
		return nil
	}, HandlerOptions{Concurrency: 2})

	// Emitted before Start, so one claim finds all eight. The two that should
	// jump the line are emitted last. Both carry a priority, because that is
	// the only order a queue promises: between jobs of equal priority emitted
	// in one millisecond it is a tie more often than not (see buildPayload).
	entries := make([]BatchEntry, 0, 8)
	for i := range 6 {
		entries = append(entries, BatchEntry{Event: "slots.step", Options: EmitOptions{ID: fmt.Sprintf("s%d", i)}})
	}
	entries = append(entries,
		BatchEntry{Event: "slots.step", Options: EmitOptions{ID: "soon", Priority: 5}},
		BatchEntry{Event: "slots.step", Options: EmitOptions{ID: "urgent", Priority: 10}},
	)
	if _, err := h.EmitBatch(bg(), entries); err != nil {
		t.Fatal(err)
	}
	engineStart(t, h)

	eventually(t, 5*time.Second, "all eight to run", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(started) == 8
	})
	mu.Lock()
	first := slices.Sorted(slices.Values(started[:2]))
	mu.Unlock()
	if !slices.Equal(first, []string{"soon", "urgent"}) {
		t.Fatalf("the two slots went to %v, want the two jobs with a priority", first)
	}
}

// fanOutStep is the payload of the jobs a fan-out spawns.
type fanOutStep struct {
	N         int `json:"n"`
	FailTimes int `json:"failTimes,omitempty"`
}

// exerciseFanOut is the shape the toy app's scheduled.FanOut has: a cron whose
// handler loops ten times and emits a job each time, not all alike — one with
// a priority, one delayed, two that fail first — onto a handler that runs two
// at a time. It checks what each of those asks for is what happens, on
// whatever storage h was built on.
func exerciseFanOut(t *testing.T, h *Hound, prefix string) {
	t.Helper()
	const (
		work  = 40 * time.Millisecond
		delay = 700 * time.Millisecond
	)
	type run struct {
		n, attempt int
		at         time.Duration
		ok         bool
	}
	var (
		mu      sync.Mutex
		runs    []run
		tick    time.Time
		fanned  atomic.Bool
		running atomic.Int32
		peak    atomic.Int32
	)

	h.On(prefix+".step", func(c *Ctx) error {
		var d fanOutStep
		if err := c.Bind(&d); err != nil {
			return err
		}
		mu.Lock()
		at := time.Since(tick)
		mu.Unlock()
		n := running.Add(1)
		defer running.Add(-1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(work)
		ok := c.RetriedAttempts >= d.FailTimes
		mu.Lock()
		runs = append(runs, run{d.N, c.RetriedAttempts + 1, at, ok})
		mu.Unlock()
		if !ok {
			return fmt.Errorf("step %d fails on purpose", d.N)
		}
		return nil
	}, HandlerOptions{Queue: prefix + "-tasks", Concurrency: 2})

	// Every second, so the test waits at most one. Only the first tick fans
	// out: the ids below come from the payload, and the payload is the same
	// on every tick.
	h.On(prefix+".tick", func(c *Ctx) error {
		if !fanned.CompareAndSwap(false, true) {
			return nil
		}
		mu.Lock()
		tick = time.Now()
		mu.Unlock()
		for n := 1; n <= 10; n++ {
			d := fanOutStep{N: n}
			var o EmitOptions
			switch n {
			case 8:
				o.Priority = 10
			case 9:
				o.Delay = time.Now().Add(delay)
			case 5:
				d.FailTimes, o.Attempts, o.RetryDelay = 1, 1, 60*time.Millisecond
			case 6:
				d.FailTimes, o.Attempts, o.RetryDelay, o.RetryBackoff = 2, 2, 60*time.Millisecond, Exponential
			}
			c.Emit(prefix+".step", d, o)
		}
		return nil
	}, HandlerOptions{Queue: prefix + "-cron", Repeat: Cron("* * * * * *")})

	if err := h.Start(bg()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	succeeded := func() map[int]run {
		mu.Lock()
		defer mu.Unlock()
		done := map[int]run{}
		for _, r := range runs {
			if r.ok {
				done[r.n] = r
			}
		}
		return done
	}
	eventually(t, 10*time.Second, "all ten steps to succeed", func() bool { return len(succeeded()) == 10 })
	// Long enough for a step that was going to run twice to have done so.
	time.Sleep(4 * work)

	mu.Lock()
	all := slices.Clone(runs)
	mu.Unlock()
	done := succeeded()

	if p := peak.Load(); p > 2 {
		t.Errorf("%d steps ran at once, the handler's Concurrency is 2", p)
	}
	wantRuns := map[int]int{5: 2, 6: 3}
	for n := 1; n <= 10; n++ {
		want := 1
		if w, ok := wantRuns[n]; ok {
			want = w
		}
		got := 0
		for _, r := range all {
			if r.n == n {
				got++
			}
		}
		if got != want || done[n].attempt != want {
			t.Errorf("step %d ran %d times and succeeded on attempt %d, want %d", n, got, done[n].attempt, want)
		}
	}
	// One of the first claim's two slots is the priority step's, though
	// seven were emitted ahead of it. Who has the other is not promised.
	slices.SortStableFunc(all, func(a, b run) int { return int(a.at - b.at) })
	if first := []int{all[0].n, all[1].n}; !slices.Contains(first, 8) {
		t.Errorf("the first two to start were %v, want the priority step 8 among them", first)
	}
	if at := done[9].at; at < delay-20*time.Millisecond {
		t.Errorf("the delayed step started %s after the tick, want at least %s", at, delay)
	}
	// Step 6 backs off 60ms, then 120ms; with two 40ms runs before the third
	// starts, it cannot start sooner than that after the tick.
	if at := done[6].at; at < 60*time.Millisecond+120*time.Millisecond+2*work {
		t.Errorf("step 6 succeeded %s after the tick, sooner than its exponential backoff allows", at)
	}
}

func TestCronFansOut(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t, func(o *Options) { o.Concurrency = 4 })
	exerciseFanOut(t, h, "fan")
}
