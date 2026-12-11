package jobs

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The keys in this file are spelled out rather than built with qKey, pKey and
// stateKey: hound's tests pin the layout as literals, and a Go worker that
// shares a Redis with a Deno one has to agree with it byte for byte.

func storeQuietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// storeNowPlus is a sorted-set score offsetMs away from now.
func storeNowPlus(offsetMs int64) float64 { return float64(nowMs() + offsetMs) }

func storeGet(t *testing.T, db Storage, key string) (string, bool) {
	t.Helper()
	v, ok, err := db.Get(bg(), key)
	if err != nil {
		t.Fatalf("GET %s: %v", key, err)
	}
	return v, ok
}

func storeSet(t *testing.T, db Storage, key, value string, args ...any) bool {
	t.Helper()
	ok, err := db.Set(bg(), key, value, args...)
	if err != nil {
		t.Fatalf("SET %s: %v", key, err)
	}
	return ok
}

func storeZAdd(t *testing.T, db Storage, key string, score float64, member string) {
	t.Helper()
	if _, err := db.ZAdd(bg(), key, score, member); err != nil {
		t.Fatalf("ZADD %s %s: %v", key, member, err)
	}
}

func storeCard(t *testing.T, db Storage, key string) int64 {
	t.Helper()
	n, err := db.ZCard(bg(), key)
	if err != nil {
		t.Fatalf("ZCARD %s: %v", key, err)
	}
	return n
}

// storeScore is a member's score as a number, and whether it is in the set.
func storeScore(t *testing.T, db Storage, key, member string) (float64, bool) {
	t.Helper()
	s, ok, err := db.ZScore(bg(), key, member)
	if err != nil {
		t.Fatalf("ZSCORE %s %s: %v", key, member, err)
	}
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		t.Fatalf("ZSCORE %s %s answered %q: %v", key, member, s, err)
	}
	return f, true
}

func storeWantValue(t *testing.T, db Storage, key, want string) {
	t.Helper()
	if got, ok := storeGet(t, db, key); !ok || got != want {
		t.Fatalf("GET %s = %q (found %v), want %q", key, got, ok, want)
	}
}

func storeWantMissing(t *testing.T, db Storage, key string) {
	t.Helper()
	if got, ok := storeGet(t, db, key); ok {
		t.Fatalf("GET %s = %q, want no such key", key, got)
	}
}

func storeWantCard(t *testing.T, db Storage, key string, want int64) {
	t.Helper()
	if got := storeCard(t, db, key); got != want {
		t.Fatalf("ZCARD %s = %d, want %d", key, got, want)
	}
}

func storeWantSet(t *testing.T, got []string, want ...string) {
	t.Helper()
	got, want = slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v in any order", got, want)
	}
}

func TestMemoryKV(t *testing.T) {
	t.Parallel()

	t.Run("get reports a missing key", func(t *testing.T) {
		storeWantMissing(t, NewMemory(), "missing")
	})

	t.Run("set and get roundtrip", func(t *testing.T) {
		db := NewMemory()
		storeSet(t, db, "k", "hello")
		storeWantValue(t, db, "k", "hello")
		storeSet(t, db, "k", "world")
		storeWantValue(t, db, "k", "world")
	})

	t.Run("set PX expires after TTL", func(t *testing.T) {
		db := NewMemory()
		storeSet(t, db, "k", "v", "PX", 50)
		storeWantValue(t, db, "k", "v")
		eventually(t, time.Second, "k to expire", func() bool {
			_, ok := storeGet(t, db, "k")
			return !ok
		})
	})

	t.Run("set EX using seconds", func(t *testing.T) {
		db := NewMemory()
		storeSet(t, db, "k", "v", "EX", 60)
		storeWantValue(t, db, "k", "v")
	})

	t.Run("set NX does not overwrite existing key", func(t *testing.T) {
		db := NewMemory()
		storeSet(t, db, "k", "original")
		if storeSet(t, db, "k", "new", "NX") {
			t.Fatal("SET NX over an existing key reported a write")
		}
		storeWantValue(t, db, "k", "original")
	})

	t.Run("set NX succeeds when key absent", func(t *testing.T) {
		db := NewMemory()
		if !storeSet(t, db, "k", "v", "NX") {
			t.Fatal("SET NX on an absent key was refused")
		}
		storeWantValue(t, db, "k", "v")
	})

	t.Run("del removes kv key", func(t *testing.T) {
		db := NewMemory()
		storeSet(t, db, "a", "1")
		storeSet(t, db, "b", "2")
		n, err := db.Del(bg(), "a", "b", "gone")
		if err != nil || n != 2 {
			t.Fatalf("DEL = %d, %v; want 2", n, err)
		}
		storeWantMissing(t, db, "a")
		storeWantMissing(t, db, "b")
	})
}

func TestMemorySortedSets(t *testing.T) {
	t.Parallel()

	wantScore := func(t *testing.T, db *Memory, member, want string) {
		t.Helper()
		got, ok, err := db.ZScore(bg(), "z", member)
		if err != nil || !ok || got != want {
			t.Fatalf("ZSCORE z %s = %q (found %v, err %v), want %q", member, got, ok, err, want)
		}
	}
	wantNoScore := func(t *testing.T, db *Memory, member string) {
		t.Helper()
		if got, ok, err := db.ZScore(bg(), "z", member); err != nil || ok {
			t.Fatalf("ZSCORE z %s = %q (err %v), want no such member", member, got, err)
		}
	}
	wantRange := func(t *testing.T, db *Memory, min, max string, want ...string) {
		t.Helper()
		got, err := db.ZRangeByScore(bg(), "z", min, max, false)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("ZRANGEBYSCORE z %s %s = %v, %v; want %v", min, max, got, err, want)
		}
	}

	t.Run("zadd / zscore", func(t *testing.T) {
		db := NewMemory()
		storeZAdd(t, db, "z", 10, "a")
		wantScore(t, db, "a", "10")
		wantNoScore(t, db, "missing")
	})

	t.Run("zadd updates score on duplicate member", func(t *testing.T) {
		db := NewMemory()
		storeZAdd(t, db, "z", 1, "a")
		storeZAdd(t, db, "z", 5, "a")
		wantScore(t, db, "a", "5")
		storeWantCard(t, db, "z", 1)
	})

	t.Run("zrangebyscore returns members in range, sorted", func(t *testing.T) {
		db := NewMemory()
		storeZAdd(t, db, "z", 3, "c")
		storeZAdd(t, db, "z", 1, "a")
		storeZAdd(t, db, "z", 5, "b")
		wantRange(t, db, "1", "3", "a", "c")
		wantRange(t, db, "-inf", "+inf", "a", "c", "b")
		wantRange(t, db, "10", "20")
	})

	t.Run("zrem removes member", func(t *testing.T) {
		db := NewMemory()
		storeZAdd(t, db, "z", 1, "a")
		storeZAdd(t, db, "z", 2, "b")
		n, err := db.ZRem(bg(), "z", "a")
		if err != nil || n != 1 {
			t.Fatalf("ZREM = %d, %v; want 1", n, err)
		}
		storeWantCard(t, db, "z", 1)
		wantNoScore(t, db, "a")
	})

	t.Run("zcard returns count", func(t *testing.T) {
		db := NewMemory()
		storeWantCard(t, db, "z", 0)
		storeZAdd(t, db, "z", 1, "a")
		storeZAdd(t, db, "z", 2, "b")
		storeWantCard(t, db, "z", 2)
	})
}

func TestMemoryEvalClaim(t *testing.T) {
	t.Parallel()

	claim := func(t *testing.T, db *Memory, now int64, count int) []string {
		t.Helper()
		res, err := db.Eval(bg(), claimScript, []string{"queues:q:q", "queues:q:processing"}, now, count, now)
		if err != nil {
			t.Fatalf("EVAL: %v", err)
		}
		ids, ok := res.([]string)
		if !ok {
			t.Fatalf("EVAL answered %T, want []string", res)
		}
		return ids
	}

	t.Run("moves ready jobs to processing set", func(t *testing.T) {
		db := NewMemory()
		now := nowMs()
		storeZAdd(t, db, "queues:q:q", float64(now-2000), "job-a")
		storeZAdd(t, db, "queues:q:q", float64(now-1000), "job-b")
		storeZAdd(t, db, "queues:q:q", float64(now+99_999), "future")

		storeWantSet(t, claim(t, db, now, 10), "job-a", "job-b")
		storeWantCard(t, db, "queues:q:q", 1)
		storeWantCard(t, db, "queues:q:processing", 2)
	})

	t.Run("respects count limit", func(t *testing.T) {
		db := NewMemory()
		now := nowMs()
		for i := range 5 {
			storeZAdd(t, db, "queues:q:q", float64(now-int64(i)), fmt.Sprintf("job%d", i))
		}
		if claimed := claim(t, db, now, 3); len(claimed) != 3 {
			t.Fatalf("claimed %v, want 3 jobs", claimed)
		}
		storeWantCard(t, db, "queues:q:q", 2)
	})

	t.Run("returns empty when no ready jobs", func(t *testing.T) {
		db := NewMemory()
		now := nowMs()
		storeZAdd(t, db, "queues:q:q", float64(now+99_999), "future")
		if claimed := claim(t, db, now, 10); len(claimed) != 0 {
			t.Fatalf("claimed %v, want nothing", claimed)
		}
		storeWantCard(t, db, "queues:q:processing", 0)
	})
}

func TestMemoryPipeline(t *testing.T) {
	t.Parallel()

	t.Run("executes all ops", func(t *testing.T) {
		db := NewMemory()
		pipe := db.Pipeline()
		pipe.Set("k1", "v1")
		pipe.Set("k2", "v2")
		if _, err := pipe.Exec(bg()); err != nil {
			t.Fatal(err)
		}
		storeWantValue(t, db, "k1", "v1")
		storeWantValue(t, db, "k2", "v2")
	})

	t.Run("returns result per op", func(t *testing.T) {
		db := NewMemory()
		storeSet(t, db, "k", "v")
		pipe := db.Pipeline()
		pipe.Get("k")
		pipe.Get("missing")
		res, err := pipe.Exec(bg())
		if err != nil || len(res) != 2 {
			t.Fatalf("Exec = %v, %v; want two results", res, err)
		}
		if !res[0].OK || res[0].Value != "v" || res[0].Err != nil {
			t.Fatalf("result 0 = %+v, want the value v", res[0])
		}
		if res[1].OK || res[1].Err != nil {
			t.Fatalf("result 1 = %+v, want a nil reply", res[1])
		}
	})

	t.Run("del + set transitions state key", func(t *testing.T) {
		db := NewMemory()
		storeSet(t, db, "old", "data")
		pipe := db.Pipeline()
		pipe.Del("old")
		pipe.Set("new", "data")
		if _, err := pipe.Exec(bg()); err != nil {
			t.Fatal(err)
		}
		storeWantMissing(t, db, "old")
		storeWantValue(t, db, "new", "data")
	})
}

func TestMemoryScan(t *testing.T) {
	t.Parallel()

	t.Run("glob matches kv and zset keys", func(t *testing.T) {
		db := NewMemory()
		storeSet(t, db, "queues:a:state", "1")
		storeZAdd(t, db, "queues:b:q", 1, "x")
		storeSet(t, db, "other:key", "2")

		cursor, keys, err := db.Scan(bg(), "0", "queues:*", 100)
		if err != nil || cursor != "0" {
			t.Fatalf("SCAN cursor = %q, %v; want 0", cursor, err)
		}
		storeWantSet(t, keys, "queues:a:state", "queues:b:q")
	})

	t.Run("no matches returns empty", func(t *testing.T) {
		db := NewMemory()
		storeSet(t, db, "other", "1")
		_, keys, err := db.Scan(bg(), "0", "queues:*", 100)
		if err != nil || len(keys) != 0 {
			t.Fatalf("SCAN = %v, %v; want no keys", keys, err)
		}
	})
}

func TestMemoryFlushAll(t *testing.T) {
	t.Parallel()
	db := NewMemory()
	storeSet(t, db, "k", "v")
	storeZAdd(t, db, "z", 1, "a")
	db.FlushAll()
	storeWantMissing(t, db, "k")
	storeWantCard(t, db, "z", 0)
}

func TestQueueStore(t *testing.T) {
	t.Parallel()

	const q, p = "queues:default:q", "queues:default:processing"
	fresh := func() (queueStore, *Memory) {
		db := NewMemory()
		return queueStore{db}, db
	}
	enqueue := func(t *testing.T, s queueStore, id string, score float64) {
		t.Helper()
		if err := s.enqueue(bg(), "default", id, score); err != nil {
			t.Fatalf("enqueue %s: %v", id, err)
		}
	}
	claim := func(t *testing.T, s queueStore, count int) []string {
		t.Helper()
		ids, err := s.claim(bg(), "default", count)
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		return ids
	}
	jobData := func(t *testing.T, s queueStore, ids ...string) map[string]string {
		t.Helper()
		out, err := s.jobData(bg(), "default", ids)
		if err != nil {
			t.Fatalf("jobData: %v", err)
		}
		return out
	}

	t.Run("enqueue adds job to queue sorted set", func(t *testing.T) {
		s, db := fresh()
		enqueue(t, s, "job1", storeNowPlus(0))
		storeWantCard(t, db, q, 1)
	})

	t.Run("claim moves ready jobs to processing", func(t *testing.T) {
		s, db := fresh()
		past := storeNowPlus(-1000)
		enqueue(t, s, "job-a", past)
		enqueue(t, s, "job-b", past)

		storeWantSet(t, claim(t, s, 10), "job-a", "job-b")
		storeWantCard(t, db, q, 0)
		storeWantCard(t, db, p, 2)
	})

	t.Run("claim skips future-scored jobs (delayed)", func(t *testing.T) {
		s, _ := fresh()
		enqueue(t, s, "ready", storeNowPlus(-100))
		enqueue(t, s, "delayed", storeNowPlus(99_999))
		if claimed := claim(t, s, 10); !slices.Equal(claimed, []string{"ready"}) {
			t.Fatalf("claimed %v, want [ready]", claimed)
		}
	})

	t.Run("claim respects count argument", func(t *testing.T) {
		s, _ := fresh()
		past := storeNowPlus(-1)
		for i := range 5 {
			enqueue(t, s, fmt.Sprintf("job%d", i), past)
		}
		if claimed := claim(t, s, 3); len(claimed) != 3 {
			t.Fatalf("claimed %v, want 3 jobs", claimed)
		}
	})

	t.Run("claim returns empty when queue is empty", func(t *testing.T) {
		s, _ := fresh()
		if claimed := claim(t, s, 10); len(claimed) != 0 {
			t.Fatalf("claimed %v, want nothing", claimed)
		}
	})

	t.Run("ack removes job from processing", func(t *testing.T) {
		s, db := fresh()
		enqueue(t, s, "job1", storeNowPlus(-1))
		claim(t, s, 1)
		storeWantCard(t, db, p, 1)

		if err := s.ack(bg(), "default", "job1"); err != nil {
			t.Fatal(err)
		}
		storeWantCard(t, db, p, 0)
	})

	t.Run("nack removes job from processing", func(t *testing.T) {
		s, db := fresh()
		enqueue(t, s, "job1", storeNowPlus(-1))
		claim(t, s, 1)

		// queueStore has no nack of its own — it is the same ZREM as ack — so
		// this goes through the one place the word exists: the messageCtx the
		// consumer hands a handler.
		c := newConsumer(bg(), Options{DB: db, Concurrency: 1}, []string{"default"},
			func(_ *message, mc *messageCtx) error { return mc.nack() }, storeQuietLog())
		if err := c.process(&message{id: "job1", queue: "default", data: &Data{}}); err != nil {
			t.Fatal(err)
		}
		storeWantCard(t, db, p, 0)
	})

	t.Run("requeue moves job from processing back to queue", func(t *testing.T) {
		s, db := fresh()
		enqueue(t, s, "job1", storeNowPlus(-1))
		claim(t, s, 1)
		storeWantCard(t, db, p, 1)

		if err := s.requeue(bg(), "default", "job1", storeNowPlus(5000)); err != nil {
			t.Fatal(err)
		}
		storeWantCard(t, db, p, 0)
		storeWantCard(t, db, q, 1)
	})

	t.Run("queueLength reflects waiting + delayed jobs", func(t *testing.T) {
		s, _ := fresh()
		length := func() int64 {
			n, err := s.queueLength(bg(), "default")
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
		if n := length(); n != 0 {
			t.Fatalf("queueLength = %d, want 0", n)
		}
		enqueue(t, s, "a", storeNowPlus(-1))
		enqueue(t, s, "b", storeNowPlus(9999))
		if n := length(); n != 2 {
			t.Fatalf("queueLength = %d, want 2", n)
		}
	})

	t.Run("stalled returns jobs older than threshold", func(t *testing.T) {
		s, db := fresh()
		storeZAdd(t, db, p, storeNowPlus(-60_000), "stalled")
		storeZAdd(t, db, p, storeNowPlus(-100), "fresh")

		stalled, err := s.stalled(bg(), "default", 30*time.Second)
		if err != nil || !slices.Equal(stalled, []string{"stalled"}) {
			t.Fatalf("stalled = %v, %v; want [stalled]", stalled, err)
		}
	})

	t.Run("stalled returns empty when none are stalled", func(t *testing.T) {
		s, db := fresh()
		storeZAdd(t, db, p, storeNowPlus(0), "fresh")
		stalled, err := s.stalled(bg(), "default", 30*time.Second)
		if err != nil || len(stalled) != 0 {
			t.Fatalf("stalled = %v, %v; want nothing", stalled, err)
		}
	})

	t.Run("jobData reads waiting and delayed state keys", func(t *testing.T) {
		s, db := fresh()
		raw := mustJSON(t, map[string]any{
			"id":    "j1",
			"state": map[string]any{"name": "evt", "queue": "default"},
		})
		storeSet(t, db, "queues:default:j1:waiting", raw)

		got := jobData(t, s, "j1", "missing")
		if got["j1"] != raw {
			t.Fatalf("j1 = %q, want %q", got["j1"], raw)
		}
		if v, ok := got["missing"]; ok {
			t.Fatalf("missing = %q, want no entry", v)
		}
	})

	t.Run("jobData prefers the waiting state key over delayed", func(t *testing.T) {
		s, db := fresh()
		storeSet(t, db, "queues:default:j1:waiting", "waiting-data")
		storeSet(t, db, "queues:default:j1:delayed", "delayed-data")
		if got := jobData(t, s, "j1"); got["j1"] != "waiting-data" {
			t.Fatalf("j1 = %q, want waiting-data", got["j1"])
		}
	})

	t.Run("jobData falls back to processing state key (crash recovery)", func(t *testing.T) {
		s, db := fresh()
		// The worker died mid-job: the record had already moved to :processing
		// when the Reaper put the id back on the queue.
		raw := mustJSON(t, map[string]any{
			"id":     "j1",
			"state":  map[string]any{"name": "evt", "queue": "default"},
			"status": "processing",
		})
		storeSet(t, db, "queues:default:j1:processing", raw)
		if got := jobData(t, s, "j1"); got["j1"] != raw {
			t.Fatalf("j1 = %q, want %q", got["j1"], raw)
		}
	})

	t.Run("deleteQueue removes both sorted sets", func(t *testing.T) {
		s, db := fresh()
		enqueue(t, s, "job1", storeNowPlus(-1))
		claim(t, s, 1)
		storeWantCard(t, db, q, 0)
		storeWantCard(t, db, p, 1)

		if err := s.deleteQueue(bg(), "default"); err != nil {
			t.Fatal(err)
		}
		storeWantCard(t, db, q, 0)
		storeWantCard(t, db, p, 0)
	})
}

// storeForceCleanup runs the debouncer's eviction pass now. Hound exposes it
// as cleanup(); here it only happens inside shouldProcess, once lastCleanup is
// two windows old — so age it, and ask about a key nobody has marked.
func storeForceCleanup(d *debouncer) {
	d.mu.Lock()
	d.lastCleanup = 0
	d.mu.Unlock()
	d.shouldProcess("store-never-marked")
}

func TestDebounce(t *testing.T) {
	t.Parallel()

	wantSize := func(t *testing.T, d *debouncer, want int) {
		t.Helper()
		if got := d.size(); got != want {
			t.Fatalf("size = %d, want %d", got, want)
		}
	}

	t.Run("allows first-ever call (no history)", func(t *testing.T) {
		if !newDebouncer(60 * time.Second).shouldProcess("a") {
			t.Fatal("a key with no history was debounced")
		}
	})

	t.Run("suppresses duplicate within window after markProcessed", func(t *testing.T) {
		d := newDebouncer(60 * time.Second)
		d.markProcessed("a")
		if d.shouldProcess("a") {
			t.Fatal("a duplicate inside the window was allowed")
		}
	})

	t.Run("allows same key after window expires", func(t *testing.T) {
		d := newDebouncer(10 * time.Millisecond)
		d.markProcessed("a")
		time.Sleep(20 * time.Millisecond)
		if !d.shouldProcess("a") {
			t.Fatal("the key was still debounced after its window")
		}
	})

	t.Run("independent keys do not interfere", func(t *testing.T) {
		d := newDebouncer(60 * time.Second)
		d.markProcessed("a")
		if d.shouldProcess("a") {
			t.Fatal("a was allowed inside its window")
		}
		if !d.shouldProcess("b") {
			t.Fatal("b was debounced by a")
		}
	})

	t.Run("cleanup removes entries older than 2x window", func(t *testing.T) {
		d := newDebouncer(10 * time.Millisecond)
		d.markProcessed("a")
		wantSize(t, d, 1)
		time.Sleep(30 * time.Millisecond)
		storeForceCleanup(d)
		wantSize(t, d, 0)
	})

	t.Run("cleanup does not remove entries within 2x window", func(t *testing.T) {
		d := newDebouncer(60 * time.Second)
		d.markProcessed("a")
		storeForceCleanup(d)
		wantSize(t, d, 1)
	})

	t.Run("stale entries are evicted automatically via shouldProcess", func(t *testing.T) {
		d := newDebouncer(10 * time.Millisecond)
		d.markProcessed("a")
		d.markProcessed("b")
		wantSize(t, d, 2)
		time.Sleep(30 * time.Millisecond)
		d.shouldProcess("c")
		wantSize(t, d, 0)
	})
}

// storeNewReaper is a reaper with hound's defaults. newReaper is handed
// Options that New has already filled in, so nothing here is optional: a zero
// MaxReclaims fails a job the first time it is reclaimed.
func storeNewReaper(db Storage, queues []string, mod ...func(*Options)) *reaper {
	o := Options{DB: db, VisibilityTimeout: 30 * time.Second, MaxReclaims: 5}
	for _, m := range mod {
		m(&o)
	}
	return newReaper(bg(), o, queues, storeQuietLog())
}

// storeSeedProcessing writes the least a :processing record can be.
func storeSeedProcessing(t *testing.T, db Storage, queue, id string) {
	t.Helper()
	storeSet(t, db, "queues:"+queue+":"+id+":processing", mustJSON(t, map[string]any{
		"id":     id,
		"state":  map[string]any{"name": "test.event", "queue": queue, "data": map[string]any{}, "options": map[string]any{}},
		"status": "processing",
		"errors": []any{},
	}))
}

func TestReaperReclaimsStalledJobs(t *testing.T) {
	t.Parallel()
	db := NewMemory()
	// A minute in processing — well past the 30s visibility timeout.
	storeSeedProcessing(t, db, "default", "stalled-job")
	storeZAdd(t, db, "queues:default:processing", storeNowPlus(-60_000), "stalled-job")

	r := storeNewReaper(db, []string{"default"})
	r.start()
	t.Cleanup(r.stop)
	eventually(t, 2*time.Second, "start's immediate sweep to requeue the job", func() bool {
		return storeCard(t, db, "queues:default:q") == 1
	})
	r.stop()

	storeWantCard(t, db, "queues:default:processing", 0)
	storeWantCard(t, db, "queues:default:q", 1)
	raw, _ := storeGet(t, db, "queues:default:stalled-job:processing")
	var got struct {
		Reclaims int `json:"reclaims"`
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil || got.Reclaims != 1 {
		t.Fatalf("record %q (err %v): reclaims = %d, want 1", raw, err, got.Reclaims)
	}
}

func TestReaperLeavesFreshProcessingJobs(t *testing.T) {
	t.Parallel()
	db := NewMemory()
	storeSeedProcessing(t, db, "default", "fresh-job")
	storeZAdd(t, db, "queues:default:processing", storeNowPlus(0), "fresh-job")

	// sweep rather than start: start sweeps on a goroutine, and "nothing was
	// reclaimed" only means something once the sweep is known to be over.
	storeNewReaper(db, []string{"default"}).sweep()

	storeWantCard(t, db, "queues:default:processing", 1)
	storeWantCard(t, db, "queues:default:q", 0)
}

func TestReaperReclaimsAcrossQueuesInOneSweep(t *testing.T) {
	t.Parallel()
	db := NewMemory()
	old := storeNowPlus(-60_000)
	storeSeedProcessing(t, db, "alpha", "job-a")
	storeSeedProcessing(t, db, "beta", "job-b")
	storeZAdd(t, db, "queues:alpha:processing", old, "job-a")
	storeZAdd(t, db, "queues:beta:processing", old, "job-b")

	r := storeNewReaper(db, []string{"alpha", "beta"})
	r.start()
	t.Cleanup(r.stop)
	eventually(t, 2*time.Second, "both queues to be swept", func() bool {
		return storeCard(t, db, "queues:alpha:q") == 1 && storeCard(t, db, "queues:beta:q") == 1
	})
	r.stop()

	storeWantCard(t, db, "queues:alpha:processing", 0)
	storeWantCard(t, db, "queues:beta:processing", 0)
	storeWantCard(t, db, "queues:alpha:q", 1)
	storeWantCard(t, db, "queues:beta:q", 1)
}

func TestReaperStopPreventsFurtherSweeps(t *testing.T) {
	t.Parallel()

	fast := func(db Storage) *reaper {
		r := storeNewReaper(db, []string{"default"}, func(o *Options) { o.VisibilityTimeout = time.Millisecond })
		// newReaper never sweeps more often than every five seconds; hound's
		// test asks for 30ms so a sweeper that outlived stop shows in 100ms.
		r.interval = 30 * time.Millisecond
		return r
	}
	// stalledAfterStop is a job that only becomes stalled once stop has
	// returned. Nothing may reclaim it.
	stalledAfterStop := func(t *testing.T, db Storage) {
		t.Helper()
		storeSeedProcessing(t, db, "default", "late-job")
		storeZAdd(t, db, "queues:default:processing", storeNowPlus(-10_000), "late-job")
		time.Sleep(100 * time.Millisecond)
		if _, reclaimed := storeScore(t, db, "queues:default:q", "late-job"); reclaimed {
			t.Fatal("a sweep ran after stop and requeued late-job")
		}
		storeWantCard(t, db, "queues:default:processing", 1)
	}

	// Hound's test, as written: stop on the heels of start.
	t.Run("straight after start", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		r := fast(db)
		r.start()
		r.stop()
		stalledAfterStop(t, db)
	})

	// The same claim with the first sweep provably out of the way, so that
	// what is left under test is the interval alone.
	t.Run("once the first sweep is over", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		storeSeedProcessing(t, db, "default", "first-job")
		storeZAdd(t, db, "queues:default:processing", storeNowPlus(-10_000), "first-job")
		r := fast(db)
		r.start()
		eventually(t, 2*time.Second, "the first sweep", func() bool {
			return storeCard(t, db, "queues:default:q") == 1
		})
		r.stop()
		stalledAfterStop(t, db)
	})
}

func TestReaperDropsOrphanProcessingEntries(t *testing.T) {
	t.Parallel()
	db := NewMemory()
	// No record behind it — deleted, or expired.
	storeZAdd(t, db, "queues:default:processing", storeNowPlus(-60_000), "ghost")

	r := storeNewReaper(db, []string{"default"})
	r.start()
	t.Cleanup(r.stop)
	eventually(t, 2*time.Second, "the orphan to be dropped", func() bool {
		return storeCard(t, db, "queues:default:processing") == 0
	})
	r.stop()

	// Gone, not requeued into a claim-and-ack loop.
	storeWantCard(t, db, "queues:default:processing", 0)
	storeWantCard(t, db, "queues:default:q", 0)
}

func TestReaperFailsPoisonJobAfterMaxReclaims(t *testing.T) {
	t.Parallel()
	db := NewMemory()
	stale := storeNowPlus(-60_000)
	storeSeedProcessing(t, db, "default", "poison-1")
	storeZAdd(t, db, "queues:default:processing", stale, "poison-1")

	// Options.Broker is the concrete *Broker, so the publishes are observed by
	// subscribing to a real one over the same Memory.
	broker := NewBroker(db)
	var mu sync.Mutex
	var published []Finished
	t.Cleanup(broker.Subscribe(JobFinishedChannel, func(raw json.RawMessage) {
		var f Finished
		if err := json.Unmarshal(raw, &f); err != nil {
			return
		}
		mu.Lock()
		published = append(published, f)
		mu.Unlock()
	}))
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(published)
	}

	r := storeNewReaper(db, []string{"default"}, func(o *Options) {
		o.MaxReclaims = 2
		o.Broker = broker
	})

	// The crash loop: the reaper requeues, a consumer claims, the worker dies
	// again and the entry is back in processing, stale.
	for range 3 {
		r.sweep()
		if _, queued := storeScore(t, db, "queues:default:q", "poison-1"); queued {
			if _, err := db.ZRem(bg(), "queues:default:q", "poison-1"); err != nil {
				t.Fatal(err)
			}
			storeZAdd(t, db, "queues:default:processing", stale, "poison-1")
		}
	}

	// The third reclaim is one more than MaxReclaims allows.
	_, failedKeys, err := db.Scan(bg(), "0", "queues:default:poison-1:failed:*", 100)
	if err != nil || len(failedKeys) != 1 {
		t.Fatalf("failed records = %v, %v; want exactly one", failedKeys, err)
	}
	raw, _ := storeGet(t, db, failedKeys[0])
	var failed struct {
		Errors []JobError `json:"errors"`
	}
	if err := json.Unmarshal([]byte(raw), &failed); err != nil {
		t.Fatalf("failed record %q: %v", raw, err)
	}
	if !slices.ContainsFunc(failed.Errors, func(e JobError) bool { return strings.Contains(e.Message, "poison") }) {
		t.Fatalf("errors = %+v, want one that says poison", failed.Errors)
	}
	storeWantMissing(t, db, "queues:default:poison-1:processing")
	storeWantCard(t, db, "queues:default:processing", 0)
	storeWantCard(t, db, "queues:default:q", 0)

	// The failure is announced once, for waiters in other processes. Delivery
	// is asynchronous, so a second publish gets a moment to turn up too.
	eventually(t, 2*time.Second, "the failure to be published", func() bool { return count() >= 1 })
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(published) != 1 {
		t.Fatalf("published %d events, want 1: %+v", len(published), published)
	}
	if published[0].Status != Failed || published[0].JobID != "poison-1" {
		t.Fatalf("published %+v, want poison-1 failed", published[0])
	}
}

// storeJobPayload is a whole job record as the engine writes it, as a map so a
// test can seed a state the engine itself never would.
func storeJobPayload(id, event string, overrides map[string]any) map[string]any {
	now := nowMs()
	p := map[string]any{
		"id":              id,
		"state":           storeState(event, map[string]any{}),
		"status":          "processing",
		"delayUntil":      now,
		"lockUntil":       now,
		"priority":        0,
		"retryCount":      0,
		"retryDelayMs":    1000,
		"retryBackoff":    "fixed",
		"retriedAttempts": 0,
		"repeatCount":     0,
		"repeatDelayMs":   0,
		"logs":            []any{},
		"errors":          []any{},
		"timestamp":       now,
	}
	maps.Copy(p, overrides)
	return p
}

func storeState(event string, options map[string]any) map[string]any {
	return map[string]any{"name": event, "queue": "default", "data": map[string]any{}, "options": options}
}

// storeDelayUntil reads delayUntil out of a stored record.
func storeDelayUntil(t *testing.T, raw string) int64 {
	t.Helper()
	var d struct {
		DelayUntil int64 `json:"delayUntil"`
	}
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatalf("record %q: %v", raw, err)
	}
	return d.DelayUntil
}

// storeAwayFromMinuteEdge waits out the last moments of a minute. Every cron
// below is "* * * * *", and "the next tick is in the future and has not run"
// stops being true for a test that straddles :00.
func storeAwayFromMinuteEdge() {
	if left := time.Until(time.Now().Truncate(time.Minute).Add(time.Minute)); left < 1500*time.Millisecond {
		time.Sleep(left + 50*time.Millisecond)
	}
}

func storeStart(t *testing.T, h *Hound) {
	t.Helper()
	if err := h.Start(bg()); err != nil {
		t.Fatalf("Start: %v", err)
	}
}

func TestCrashRecoveryProcessingRecordRunsAgainAfterRequeue(t *testing.T) {
	t.Parallel()
	h, db := newTestHound(t)
	var ran atomic.Int32
	h.On("crash.recovered", func(*Ctx) error { ran.Add(1); return nil })

	// What the Reaper leaves after a crash: the dead worker had already moved
	// the record to :processing, and the id is back on the queue.
	const id = "crashed-1"
	storeSet(t, db, "queues:default:"+id+":processing", mustJSON(t, storeJobPayload(id, "crash.recovered", nil)))
	storeZAdd(t, db, "queues:default:q", storeNowPlus(-1000), id)

	storeStart(t, h)
	eventually(t, 5*time.Second, "the recovered job to run", func() bool { return ran.Load() == 1 })
	// The ack follows the handler, so it gets a moment of its own.
	eventually(t, 2*time.Second, "the job to be acked", func() bool {
		return storeCard(t, db, "queues:default:processing") == 0
	})

	if n := ran.Load(); n != 1 {
		t.Fatalf("ran %d times, want 1", n)
	}
	storeWantCard(t, db, "queues:default:q", 0)
	storeWantCard(t, db, "queues:default:processing", 0)
}

func TestCrashRecoveryCronTickWithHeldExecLockSchedulesNextTick(t *testing.T) {
	t.Parallel()
	storeAwayFromMinuteEdge()
	h, db := newTestHound(t)
	var ran atomic.Int32
	// Registered without Repeat: the seeded record carries the cron options, as
	// a tick emitted by a process that has since died would.
	h.On("crash.cron", func(*Ctx) error { ran.Add(1); return nil })

	const id = "cron-crashed-1"
	delayUntil := nowMs() - 1000
	storeSet(t, db, "queues:default:"+id+":processing", mustJSON(t, storeJobPayload(id, "crash.cron", map[string]any{
		"state": storeState("crash.cron", map[string]any{
			"repeat": map[string]any{"pattern": "* * * * *", "catchUp": true},
		}),
		"delayUntil":  delayUntil,
		"repeatCount": 1,
	})))
	// The crashed run took the per-tick lock before it died.
	storeSet(t, db, fmt.Sprintf("queues:default:cron-exec:%s:%d", id, delayUntil), "1")
	storeZAdd(t, db, "queues:default:q", storeNowPlus(-1000), id)

	storeStart(t, h)
	delayedKey := "queues:default:" + id + ":delayed"
	eventually(t, 3*time.Second, "the next cron tick's state key to exist", func() bool {
		_, ok := storeGet(t, db, delayedKey)
		return ok && storeCard(t, db, "queues:default:processing") == 0
	})

	// The lock deduplicated this tick, and the next one is scheduled anyway.
	if n := ran.Load(); n != 0 {
		t.Fatalf("ran %d times, want 0", n)
	}
	raw, _ := storeGet(t, db, delayedKey)
	if due := storeDelayUntil(t, raw); due <= nowMs() {
		t.Fatalf("next tick delayUntil = %d, want the future", due)
	}
	if score, ok := storeScore(t, db, "queues:default:q", id); !ok || score <= float64(nowMs()) {
		t.Fatalf("queue score = %v (queued %v), want a future score", score, ok)
	}
	storeWantCard(t, db, "queues:default:processing", 0)
}

func TestCrashRecoveryPausedJobIsParkedAtFarFutureScore(t *testing.T) {
	t.Parallel()
	h, db := newTestHound(t)
	var ran atomic.Int32
	h.On("pause.parked", func(*Ctx) error { ran.Add(1); return nil })

	// Flagged paused, but its queue score is already due: the claim-time check
	// has to ack it and park it, not leave it for the Reaper to hand out again
	// on every sweep.
	const id = "paused-1"
	storeSet(t, db, "queues:default:"+id+":waiting", mustJSON(t, storeJobPayload(id, "pause.parked", map[string]any{
		"status": "waiting",
		"paused": true,
	})))
	storeZAdd(t, db, "queues:default:q", storeNowPlus(-1000), id)

	storeStart(t, h)
	eventually(t, 3*time.Second, "the paused job to be parked", func() bool {
		score, ok := storeScore(t, db, "queues:default:q", id)
		return ok && score == maxSafeInteger
	})

	if n := ran.Load(); n != 0 {
		t.Fatalf("ran %d times, want 0", n)
	}
	storeWantCard(t, db, "queues:default:processing", 0)
	if score, _ := storeScore(t, db, "queues:default:q", id); score != maxSafeInteger {
		t.Fatalf("queue score = %v, want %d", score, int64(maxSafeInteger))
	}
}

// storeStaleCron is a cron's :delayed record whose tick was due at `at` — what
// a restart finds when nothing was running at the time.
func storeStaleCron(id, event string, at int64, repeat map[string]any) map[string]any {
	return storeJobPayload(id, event, map[string]any{
		"state":       storeState(event, map[string]any{"queue": "default", "repeat": repeat}),
		"status":      "delayed",
		"delayUntil":  at,
		"lockUntil":   at,
		"repeatCount": 1,
		"timestamp":   at,
	})
}

func TestCronCatchUpDefaultReschedulesStaleTickOnRestart(t *testing.T) {
	t.Parallel()
	storeAwayFromMinuteEdge()
	const event = "cron.skip"
	jobID := JobID(event, map[string]any{})
	stalePast := nowMs() - 10*60_000

	h, db := newTestHound(t)
	delayedKey := "queues:default:" + jobID + ":delayed"
	storeSet(t, db, delayedKey, mustJSON(t, storeStaleCron(jobID, event, stalePast, map[string]any{"pattern": "* * * * *"})))

	var runs atomic.Int32
	h.On(event, func(*Ctx) error { runs.Add(1); return nil }, HandlerOptions{Queue: "default", Repeat: Cron("* * * * *")})
	storeStart(t, h)

	raw, ok := storeGet(t, db, delayedKey)
	if !ok {
		t.Fatal("delayed state should still exist")
	}
	due, now := storeDelayUntil(t, raw), nowMs()
	if due <= now {
		t.Fatalf("delayUntil = %d, want it rescheduled to the future (now %d)", due, now)
	}
	if due > now+61_000 {
		t.Fatalf("delayUntil = now+%dms, want the next natural fire (within 61s)", due-now)
	}

	// Two poll intervals: the tick is in the future, so nothing runs yet.
	time.Sleep(100 * time.Millisecond)
	if n := runs.Load(); n != 0 {
		t.Fatalf("ran %d times before its tick, want 0", n)
	}
}

func TestCronCatchUpTrueKeepsStaleTickOnRestart(t *testing.T) {
	t.Parallel()
	storeAwayFromMinuteEdge()
	const event = "cron.catch"
	jobID := JobID(event, map[string]any{})
	stalePast := nowMs() - 10*60_000

	h, db := newTestHound(t)
	delayedKey := "queues:default:" + jobID + ":delayed"
	storeSet(t, db, delayedKey, mustJSON(t, storeStaleCron(jobID, event, stalePast,
		map[string]any{"pattern": "* * * * *", "catchUp": true})))

	var runs atomic.Int32
	h.On(event, func(*Ctx) error { runs.Add(1); return nil },
		HandlerOptions{Queue: "default", Repeat: Cron("* * * * *").WithCatchUp(true)})

	// Start runs this for every cron and then starts the workers — which claim
	// the owed tick at once and replace the very record being read back. Hound's
	// test wins that race on the event loop's ordering; here the preflight is
	// called by itself, and Start afterwards.
	if len(h.cron) != 1 {
		t.Fatalf("registered %d crons, want 1", len(h.cron))
	}
	if err := h.scheduleCron(bg(), h.cron[0]); err != nil {
		t.Fatalf("scheduleCron: %v", err)
	}

	raw, ok := storeGet(t, db, delayedKey)
	if !ok {
		t.Fatal("delayed state should still exist")
	}
	if due := storeDelayUntil(t, raw); due != stalePast {
		t.Fatalf("delayUntil = %d, want the original stale %d kept for backfill", due, stalePast)
	}

	// "Fires immediately" is the other half of the test's name.
	storeStart(t, h)
	eventually(t, 3*time.Second, "the owed tick to run", func() bool { return runs.Load() == 1 })
}

func storePanicMessage(t *testing.T, fn func()) (msg string) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected a panic")
		}
		msg = fmt.Sprint(r)
	}()
	fn()
	return ""
}

func TestCronCatchUpWithoutPatternPanicsOnOn(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	msg := storePanicMessage(t, func() {
		h.On("cron.invalid.on", func(*Ctx) error { return nil },
			HandlerOptions{Repeat: (&Repeat{}).WithCatchUp(false)})
	})
	if !strings.Contains(msg, "catchUp is only valid for cron jobs") {
		t.Fatalf("panic = %q", msg)
	}
}

func TestCronCatchUpWithoutPatternIsRefusedOnEmit(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	h.On("cron.invalid.emit", func(*Ctx) error { return nil })
	opts := EmitOptions{Repeat: (&Repeat{}).WithCatchUp(true)}

	// Hound's emit throws; Emit panics and EmitAsync answers the same error.
	t.Run("Emit panics", func(t *testing.T) {
		msg := storePanicMessage(t, func() { h.Emit("cron.invalid.emit", map[string]any{}, opts) })
		if !strings.Contains(msg, "catchUp is only valid for cron jobs") {
			t.Fatalf("panic = %q", msg)
		}
	})
	t.Run("EmitAsync returns the error", func(t *testing.T) {
		_, err := h.EmitAsync(bg(), "cron.invalid.emit", map[string]any{}, opts)
		if err == nil || !strings.Contains(err.Error(), "catchUp is only valid for cron jobs") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestCronCatchUpConsumerSkipsStaleTickClaimedFromQueue(t *testing.T) {
	t.Parallel()
	storeAwayFromMinuteEdge()
	const event = "cron.consume.skip"
	jobID := JobID(event, map[string]any{})
	stalePast := nowMs() - 10*60_000

	h, db := newTestHound(t)
	var runs atomic.Int32
	h.On(event, func(*Ctx) error { runs.Add(1); return nil }, HandlerOptions{Queue: "default", Repeat: Cron("* * * * *")})
	storeStart(t, h)

	// Over whatever Start put down: a stale tick straight onto the queue, due
	// now — what the Reaper does with a stalled cron, and a path that never
	// goes through Start's preflight.
	delayedKey := "queues:default:" + jobID + ":delayed"
	storeSet(t, db, delayedKey, mustJSON(t, storeStaleCron(jobID, event, stalePast, map[string]any{"pattern": "* * * * *"})))
	storeZAdd(t, db, "queues:default:q", storeNowPlus(0), jobID)

	// The handler would run before the next tick is written, so once the
	// record is back with a future delayUntil the count below is final.
	eventually(t, 3*time.Second, "the next tick to be rescheduled into :delayed with a future delayUntil", func() bool {
		raw, ok := storeGet(t, db, delayedKey)
		return ok && storeDelayUntil(t, raw) > nowMs()
	})
	if n := runs.Load(); n != 0 {
		t.Fatalf("stale tick ran %d times with catchUp unset, want 0", n)
	}
}
