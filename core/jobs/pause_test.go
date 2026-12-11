package jobs

import (
	"math"
	"sync/atomic"
	"testing"
	"time"
)

// Pausing a queue must hold its jobs, not lose them. Hound's processor acks a
// job claimed while its queue is paused, after which it is in neither sorted
// set; this is the test that would have caught that.
func TestPausedQueueKeepsItsJobsAndRunsThemOnResume(t *testing.T) {
	t.Parallel()
	h, db := newTestHound(t, func(o *Options) { o.PollInterval = 20 * time.Millisecond })
	var ran atomic.Int32
	h.On("held.job", func(c *Ctx) error { ran.Add(1); return nil }, HandlerOptions{Queue: "held"})
	m := NewManagement(db, h)
	if err := m.Queues.Pause(bg(), "held"); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 5)
	for i := range ids {
		ids[i], _ = h.EmitAsync(bg(), "held.job", map[string]int{"i": i})
	}
	scores := map[string]string{}
	for _, id := range ids {
		scores[id], _, _ = db.ZScore(bg(), qKey("held"), id)
	}
	if err := h.Start(bg()); err != nil {
		t.Fatal(err)
	}

	// Long enough for a dozen polls: every one of them finds the queue paused.
	time.Sleep(250 * time.Millisecond)
	if n := ran.Load(); n != 0 {
		t.Fatalf("%d jobs ran on a paused queue", n)
	}
	eventually(t, time.Second, "every job to be back on the queue", func() bool {
		queued, _ := db.ZCard(bg(), qKey("held"))
		claimed, _ := db.ZCard(bg(), pKey("held"))
		return queued == 5 && claimed == 0
	})
	// Where it was, to the millisecond: due time and priority are in the
	// record and survive. The sub-millisecond fraction that orders a burst of
	// emits is only in the sorted set, and reading it back would be a round
	// trip per job — so jobs emitted in the same millisecond may swap places
	// after a pause, as they may after hound's own requeue.
	for _, id := range ids {
		got, _, _ := db.ZScore(bg(), qKey("held"), id)
		// A job the probe never reached still has the score it was emitted
		// with; one that was claimed and put back has it to the millisecond.
		if g, w := parseScore(got), parseScore(scores[id]); g != w && g != math.Floor(w) {
			t.Errorf("%s: score %s after being held, was %s", id, got, scores[id])
		}
	}
	if st, _ := m.Queues.Stats(bg(), "held"); st.Waiting != 5 || st.Failed != 0 {
		t.Fatalf("stats while paused = %+v", st)
	}

	if err := m.Queues.Resume(bg(), "held"); err != nil {
		t.Fatal(err)
	}
	eventually(t, 3*time.Second, "the held jobs to run after resume", func() bool { return ran.Load() == 5 })
	eventually(t, time.Second, "the queue to drain", func() bool {
		st, _ := m.Queues.Stats(bg(), "held")
		return st.Completed == 5 && st.Waiting == 0
	})
}

// A paused queue is found out by claiming from it, and a job put back is due
// again immediately — so without the hold the loop would spin against Redis
// for as long as the pause lasts. What it costs instead: nothing until the
// poll interval passes, then one job's worth of round trips to look again.
func TestRoundTripsPausedQueue(t *testing.T) {
	t.Parallel()
	h, tr, r := roundTripWorker(t, func(o *Options) { o.PollInterval = 80 * time.Millisecond })
	h.On("p.job", func(c *Ctx) error { return nil }, HandlerOptions{Queue: "pq"})
	ids := make([]string, 3)
	for i := range ids {
		ids[i], _ = h.EmitAsync(bg(), "p.job", map[string]int{"i": i})
	}
	if _, err := r.Set(bg(), "queues:pq:paused", "true"); err != nil {
		t.Fatal(err)
	}
	tr.take()
	// An emit's score carries a fraction of a millisecond for ordering, so a
	// job is not due in the very millisecond it was emitted.
	time.Sleep(2 * time.Millisecond)

	proc := newProcessor(h.base, h.o, []string{"pq"}, h.handle, h.log)
	cycle := func() [][]string {
		for _, m := range proc.consumer.claimFrom("pq") {
			_ = proc.consumer.process(m)
		}
		return tr.take()
	}

	// The cycle that discovers the pause has already claimed the batch: each
	// job costs its usual read and one write to go back.
	if first := cycle(); len(first) != 2+2*3 {
		t.Fatalf("discovering the pause took %d round trips, want 8:\n%v", len(first), first)
	}
	// Held: polling again inside the interval sends nothing at all.
	for range 5 {
		if again := cycle(); len(again) != 0 {
			t.Fatalf("a held queue was polled: %v", again)
		}
	}
	// The interval has passed: one job is claimed to see whether it still is.
	time.Sleep(100 * time.Millisecond)
	probe := cycle()
	if len(probe) != 4 {
		t.Fatalf("probing a paused queue took %d round trips, want 4:\n%v", len(probe), probe)
	}
	id := probe[3][0][len("ZREM queues:pq:processing "):]
	base := "queues:pq:" + id
	assertTrips(t, "the probe", probe, [][]string{
		{"EVAL queues:pq:q queues:pq:processing"},
		{"GET " + base + ":waiting", "GET " + base + ":delayed", "GET " + base + ":processing"},
		{"GET queues:pq:paused", "GET " + base + ":waiting"},
		{"ZREM queues:pq:processing " + id, "ZADD queues:pq:q " + id},
	})
	if n, _ := r.ZCard(bg(), qKey("pq")); n != 3 {
		t.Fatalf("%d jobs on the queue, want all 3", n)
	}

	// Resumed: the probe runs, and the next claim is a full one again.
	if _, err := r.Del(bg(), "queues:pq:paused"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	tr.take()
	if resumed := cycle(); len(resumed) != 6 {
		t.Fatalf("the probe after resume took %d round trips, want one job's 6:\n%v", len(resumed), resumed)
	}
	if rest := cycle(); len(rest) != 2+4*2 {
		t.Fatalf("the claim after a successful probe took %d round trips, want 10 for the two jobs left:\n%v", len(rest), rest)
	}
	if n, _ := r.ZCard(bg(), qKey("pq")); n != 0 {
		t.Fatalf("%d jobs left on the queue", n)
	}
}
