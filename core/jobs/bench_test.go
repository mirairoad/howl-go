package jobs

import (
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// BenchmarkThroughput is ten thousand jobs through the engine, with a handler
// that returns at once: no sleep stands in for work, so what is timed is the
// engine and its storage and nothing else. Run it on one core and on ten,
// each in a run of its own:
//
//	go test -run '^$' -bench Throughput -benchtime 3x -cpu 1 ./core/jobs
//	go test -run '^$' -bench Throughput -benchtime 3x -cpu 10 ./core/jobs
//
// and with REDIS_URL=redis://127.0.0.1:6379/15 in front for the Redis half.
// Not -cpu 1,10 with -benchtime 1x: the testing package then reports, for
// the first of the two, the trial iteration it ran before setting GOMAXPROCS
// — which is how one core was first measured here as fast as ten.
//
// Two numbers come out of each run. emit-jobs/s is EmitBatch writing the ten
// thousand; jobs/s is the drain — from Start, with all of them queued, to the
// last one recorded as completed. ns/op is the two together.
//
// workers is Options.Concurrency. limit=10 puts the same jobs behind a handler
// that takes ten at a time, which is the path a job waiting for a slot takes.
// sha256 gives the handler something to compute — a digest of 256 KiB, about
// 0.13ms of one core — because with a handler that returns at once the cores
// have nothing to do: the storage is the whole of the time, and one core
// drains as fast as ten.
func BenchmarkThroughput(b *testing.B) {
	const jobs = 10_000

	stores := []struct {
		name string
		open func(b *testing.B) Storage
	}{
		{"memory", func(*testing.B) Storage { return NewMemory() }},
	}
	if url := os.Getenv("REDIS_URL"); url != "" {
		stores = append(stores, struct {
			name string
			open func(b *testing.B) Storage
		}{"redis", func(b *testing.B) Storage {
			r, err := NewRedis(url)
			if err != nil {
				b.Fatal(err)
			}
			return r
		}})
	}
	shapes := []struct {
		workers, limit int
		hash           bool
	}{
		{workers: 1}, {workers: 10}, {workers: 100},
		{workers: 100, limit: 10},
		{workers: 100, hash: true},
	}

	for _, store := range stores {
		for _, shape := range shapes {
			name := fmt.Sprintf("%s/workers=%d", store.name, shape.workers)
			if shape.limit > 0 {
				name += fmt.Sprintf("/limit=%d", shape.limit)
			}
			work := func() {}
			if shape.hash {
				name += "/sha256"
				work = func() { benchSink.Store(sha256.Sum256(benchBlock)) }
			}
			b.Run(name, func(b *testing.B) {
				var emit, drain time.Duration
				for range b.N {
					e, d := throughputRun(b, store.open(b), jobs, shape.workers, shape.limit, work)
					emit += e
					drain += d
				}
				total := float64(jobs) * float64(b.N)
				b.ReportMetric(total/emit.Seconds(), "emit-jobs/s")
				b.ReportMetric(total/drain.Seconds(), "jobs/s")
			})
		}
	}
}

// benchBlock is what the sha256 shape digests, and benchSink where the digest
// goes so the compiler cannot decide nobody wanted it.
var (
	benchBlock = make([]byte, 256<<10)
	benchSink  atomic.Value
)

// throughputRun emits jobs, then starts a worker and waits for every one of
// them to be recorded as completed. It answers how long each half took.
func throughputRun(b *testing.B, db Storage, jobs, workers, limit int, work func()) (emit, drain time.Duration) {
	b.Helper()
	queue := "bench" + execID()
	h := New(Options{
		DB: db, Concurrency: workers, JobStateTTL: time.Minute, NoShutdownHook: true,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	var ran, finished atomic.Int64
	done := make(chan struct{})
	h.On("bench.step", func(*Ctx) error { work(); ran.Add(1); return nil }, HandlerOptions{Queue: queue, Concurrency: limit})
	// Finished, not merely run: the completed record is written and indexed
	// before this fires.
	h.OnJobFinished(func(f Finished) {
		if f.Status != Completed {
			b.Errorf("%s: %s %s", f.JobID, f.Status, f.Error)
		}
		if finished.Add(1) == int64(jobs) {
			close(done)
		}
	})

	entries := make([]BatchEntry, jobs)
	for i := range entries {
		entries[i] = BatchEntry{Event: "bench.step", Data: map[string]int{"n": i}}
	}

	start := time.Now()
	if _, err := h.EmitBatch(bg(), entries); err != nil {
		b.Fatal(err)
	}
	emit = time.Since(start)

	start = time.Now()
	if err := h.Start(bg()); err != nil {
		b.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Minute):
		b.Fatalf("%d of %d jobs finished in five minutes", finished.Load(), jobs)
	}
	drain = time.Since(start)

	b.StopTimer()
	h.Stop()
	if n := ran.Load(); n != int64(jobs) {
		b.Errorf("%d handler runs for %d jobs", n, jobs)
	}
	if r, ok := db.(*Redis); ok {
		_ = NewManagement(r, h).Queues.Reset(bg(), queue)
		_, _ = r.ZRem(bg(), queueRegistryKey, queue)
		_ = r.Close()
	}
	b.StartTimer()
	return emit, drain
}
