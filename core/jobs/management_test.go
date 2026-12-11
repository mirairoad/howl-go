package jobs

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// mgmtRecord is a stored job record as hound's seedJob writes it. Timestamps
// stay int64 in the map so the seeding code can score the index with them.
func mgmtRecord(queue, jobID string, status Status, overrides map[string]any) map[string]any {
	record := map[string]any{
		"id": jobID,
		"state": map[string]any{
			"name": "test.event", "queue": queue,
			"data": map[string]any{"x": 1}, "options": map[string]any{},
		},
		"status":          string(status),
		"delayUntil":      int64(0),
		"lockUntil":       int64(0),
		"priority":        0,
		"retryCount":      3,
		"retryDelayMs":    1000,
		"retryBackoff":    "fixed",
		"retriedAttempts": 0,
		"repeatCount":     0,
		"repeatDelayMs":   0,
		"logs":            []any{},
		"errors":          []any{},
		"timestamp":       nowMs(),
		"paused":          false,
	}
	for k, v := range overrides {
		record[k] = v
	}
	return record
}

// mgmtPut writes a record under key and mirrors the engine's index upkeep:
// management reads are index-backed, so a record with no index entry is
// invisible to them.
func mgmtPut(t *testing.T, db Storage, key string, record map[string]any) {
	t.Helper()
	parsed, ok := parseStateKey(key)
	if !ok {
		t.Fatalf("mgmtPut: %q is not a state key", key)
	}
	ts, ok := record["timestamp"].(int64)
	if !ok {
		t.Fatalf("mgmtPut: timestamp of %q is %T, want int64", key, record["timestamp"])
	}
	if _, err := db.Set(bg(), key, mustJSON(t, record)); err != nil {
		t.Fatal(err)
	}
	mgmtZAdd(t, db, indexKey(parsed.queue, parsed.status), float64(ts), key)
}

func mgmtSeed(t *testing.T, db Storage, queue, jobID string, status Status, overrides ...map[string]any) {
	t.Helper()
	var o map[string]any
	if len(overrides) > 0 {
		o = overrides[0]
	}
	key := stateKey(queue, jobID, status)
	if status == Completed || status == Failed {
		key += ":exec1"
	}
	mgmtPut(t, db, key, mgmtRecord(queue, jobID, status, o))
	mgmtZAdd(t, db, queueRegistryKey, float64(nowMs()), queue)
}

func mgmtZAdd(t *testing.T, db Storage, key string, score float64, member string) {
	t.Helper()
	if _, err := db.ZAdd(bg(), key, score, member); err != nil {
		t.Fatal(err)
	}
}

func mgmtZCard(t *testing.T, db Storage, key string) int64 {
	t.Helper()
	n, err := db.ZCard(bg(), key)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func mgmtMembers(t *testing.T, db Storage, key string) []string {
	t.Helper()
	members, err := db.ZRangeByScore(bg(), key, negInf, posInf, false)
	if err != nil {
		t.Fatal(err)
	}
	return members
}

func mgmtScore(t *testing.T, db Storage, key, member string) float64 {
	t.Helper()
	raw, ok, err := db.ZScore(bg(), key, member)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatalf("%s has no member %q", key, member)
	}
	score, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		t.Fatalf("score %q of %s: %v", raw, member, err)
	}
	return score
}

func mgmtRaw(t *testing.T, db Storage, key string) map[string]any {
	t.Helper()
	raw, ok, err := db.Get(bg(), key)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatalf("%s does not exist", key)
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	return record
}

func mgmtFind(t *testing.T, m *Management, o FindJobsOptions) []JobRecord {
	t.Helper()
	jobs, err := m.Jobs.Find(bg(), o)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	return jobs
}

func mgmtGet(t *testing.T, m *Management, key string) *JobRecord {
	t.Helper()
	job, err := m.Jobs.Get(bg(), key)
	if err != nil {
		t.Fatalf("Get(%q): %v", key, err)
	}
	return job
}

func mgmtQueues(t *testing.T, m *Management) []QueueRecord {
	t.Helper()
	queues, err := m.Queues.Find(bg())
	if err != nil {
		t.Fatalf("Queues.Find: %v", err)
	}
	return queues
}

func mgmtStats(t *testing.T, m *Management, queue string) QueueStats {
	t.Helper()
	stats, err := m.Queues.Stats(bg(), queue)
	if err != nil {
		t.Fatalf("Stats(%q): %v", queue, err)
	}
	return stats
}

func mgmtRunning(t *testing.T, m *Management, queue string) bool {
	t.Helper()
	running, err := m.Queues.Running(bg(), queue)
	if err != nil {
		t.Fatalf("Running(%q): %v", queue, err)
	}
	return running
}

func mgmtHas(jobs []JobRecord, id string, status Status) bool {
	return slices.ContainsFunc(jobs, func(j JobRecord) bool { return j.ID == id && j.Status == status })
}

func mgmtIDs(jobs []JobRecord) []string {
	ids := make([]string, len(jobs))
	for i, j := range jobs {
		ids[i] = j.ID
	}
	return ids
}

// mgmtWantErr is assertRejects: an error whose message contains want.
func mgmtWantErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want one containing %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not contain %q", err, want)
	}
}

func mgmtStart(t *testing.T, h *Hound) {
	t.Helper()
	if err := h.Start(bg()); err != nil {
		t.Fatalf("Start: %v", err)
	}
}

// mgmtSettled waits until the default queue has finished exactly this many
// jobs and acked them all. The ack is the last thing the worker does for a
// job, after it has called every job-finished listener — so past this point a
// listener that has not fired is not going to. It is what hound's tests sleep
// 300ms to approximate.
func mgmtSettled(t *testing.T, db Storage, completed, failed int64) {
	t.Helper()
	eventually(t, 5*time.Second, fmt.Sprintf("%d completed and %d failed, all acked", completed, failed), func() bool {
		return mgmtZCard(t, db, indexKey("default", Completed)) == completed &&
			mgmtZCard(t, db, indexKey("default", Failed)) == failed &&
			mgmtZCard(t, db, pKey("default")) == 0
	})
}

// mgmtStatuses collects the statuses a job-finished listener is handed, from
// whichever worker goroutine hands them over.
type mgmtStatuses struct {
	mu   sync.Mutex
	seen []Status
}

func (s *mgmtStatuses) add(f Finished) {
	s.mu.Lock()
	s.seen = append(s.seen, f.Status)
	s.mu.Unlock()
}

func (s *mgmtStatuses) list() []Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen)
}

func TestManagementJobsFind(t *testing.T) {
	t.Parallel()

	t.Run("returns empty array when no jobs exist", func(t *testing.T) {
		t.Parallel()
		m := NewManagement(NewMemory(), nil)
		if jobs := mgmtFind(t, m, FindJobsOptions{}); len(jobs) != 0 {
			t.Fatalf("jobs = %+v, want none", jobs)
		}
	})

	t.Run("returns jobs across all active statuses", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "default", "job-a", Waiting)
		mgmtSeed(t, db, "default", "job-b", Delayed)
		mgmtSeed(t, db, "default", "job-c", Processing)
		jobs := mgmtFind(t, NewManagement(db, nil), FindJobsOptions{})
		if len(jobs) != 3 {
			t.Fatalf("len = %d, want 3: %+v", len(jobs), jobs)
		}
		if !mgmtHas(jobs, "job-a", Waiting) || !mgmtHas(jobs, "job-b", Delayed) || !mgmtHas(jobs, "job-c", Processing) {
			t.Fatalf("jobs = %+v", jobs)
		}
	})

	t.Run("returns jobs in terminal statuses", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "default", "job-x", Completed)
		mgmtSeed(t, db, "default", "job-y", Failed)
		jobs := mgmtFind(t, NewManagement(db, nil), FindJobsOptions{})
		if len(jobs) != 2 {
			t.Fatalf("len = %d, want 2: %+v", len(jobs), jobs)
		}
		if !mgmtHas(jobs, "job-x", Completed) || !mgmtHas(jobs, "job-y", Failed) {
			t.Fatalf("jobs = %+v", jobs)
		}
	})

	t.Run("deduplicates terminal jobs, latest timestamp wins", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		now := nowMs()
		// Two completed executions of the same job id.
		for exec, ts := range map[string]int64{"exec1": now - 1000, "exec2": now} {
			mgmtPut(t, db, "queues:default:job-dup:completed:"+exec, mgmtRecord("default", "job-dup", Completed, map[string]any{
				"state":      map[string]any{"name": "test.event", "queue": "default", "data": map[string]any{}, "options": map[string]any{}},
				"retryCount": 0, "timestamp": ts,
			}))
		}
		mgmtZAdd(t, db, queueRegistryKey, float64(now), "default")

		jobs := mgmtFind(t, NewManagement(db, nil), FindJobsOptions{})
		if len(jobs) != 1 {
			t.Fatalf("len = %d, want 1: %+v", len(jobs), jobs)
		}
		if jobs[0].ExecID != "exec2" {
			t.Fatalf("ExecID = %q, want exec2", jobs[0].ExecID)
		}
	})

	t.Run("filters by queue", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "q-a", "job-1", Waiting)
		mgmtSeed(t, db, "q-b", "job-2", Waiting)
		jobs := mgmtFind(t, NewManagement(db, nil), FindJobsOptions{Queue: "q-a"})
		if len(jobs) != 1 || jobs[0].Queue != "q-a" {
			t.Fatalf("jobs = %+v, want the one on q-a", jobs)
		}
	})

	t.Run("filters by status", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "default", "job-w", Waiting)
		mgmtSeed(t, db, "default", "job-d", Delayed)
		mgmtSeed(t, db, "default", "job-f", Failed)
		waiting := mgmtFind(t, NewManagement(db, nil), FindJobsOptions{Status: Waiting})
		if len(waiting) != 1 || waiting[0].ID != "job-w" {
			t.Fatalf("waiting = %+v, want job-w alone", waiting)
		}
	})

	t.Run("filters by queue AND status", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "q-a", "job-1", Waiting)
		mgmtSeed(t, db, "q-a", "job-2", Delayed)
		mgmtSeed(t, db, "q-b", "job-3", Waiting)
		results := mgmtFind(t, NewManagement(db, nil), FindJobsOptions{Queue: "q-a", Status: Waiting})
		if len(results) != 1 || results[0].ID != "job-1" {
			t.Fatalf("results = %+v, want job-1 alone", results)
		}
	})

	t.Run("limit and offset paginate after sorting", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		now := nowMs()
		mgmtSeed(t, db, "default", "job-1", Waiting, map[string]any{"timestamp": now - 2000})
		mgmtSeed(t, db, "default", "job-2", Waiting, map[string]any{"timestamp": now - 1000})
		mgmtSeed(t, db, "default", "job-3", Waiting, map[string]any{"timestamp": now})
		m := NewManagement(db, nil)

		page1 := mgmtIDs(mgmtFind(t, m, FindJobsOptions{Limit: 2}))
		if !slices.Equal(page1, []string{"job-3", "job-2"}) { // newest first
			t.Fatalf("page1 = %v, want [job-3 job-2]", page1)
		}
		page2 := mgmtIDs(mgmtFind(t, m, FindJobsOptions{Limit: 2, Offset: 2}))
		if !slices.Equal(page2, []string{"job-1"}) {
			t.Fatalf("page2 = %v, want [job-1]", page2)
		}
	})
}

func TestManagementJobsGet(t *testing.T) {
	t.Parallel()

	t.Run("returns nil for nonexistent job", func(t *testing.T) {
		t.Parallel()
		m := NewManagement(NewMemory(), nil)
		if job := mgmtGet(t, m, "default:ghost"); job != nil {
			t.Fatalf("job = %+v, want nil", job)
		}
	})

	t.Run("returns job record for existing key", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "default", "job-1", Waiting)
		job := mgmtGet(t, NewManagement(db, nil), "default:job-1")
		if job == nil {
			t.Fatal("job is nil")
		}
		if job.ID != "job-1" || job.Queue != "default" || job.Status != Waiting {
			t.Fatalf("job = %+v", job)
		}
	})

	t.Run("errors for malformed key", func(t *testing.T) {
		t.Parallel()
		_, err := NewManagement(NewMemory(), nil).Jobs.Get(bg(), "nocolon")
		mgmtWantErr(t, err, "key must be in format")
	})

	t.Run("newest terminal execution wins", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		now := nowMs()
		mgmtSeed(t, db, "default", "job-g", Completed, map[string]any{"timestamp": now - 1000})
		mgmtPut(t, db, "queues:default:job-g:completed:exec2",
			mgmtRecord("default", "job-g", Completed, map[string]any{"retryCount": 0, "timestamp": now}))
		job := mgmtGet(t, NewManagement(db, nil), "default:job-g")
		if job == nil {
			t.Fatal("job is nil")
		}
		if job.ExecID != "exec2" {
			t.Fatalf("ExecID = %q, want exec2", job.ExecID)
		}
	})
}

func TestManagementJobsDelete(t *testing.T) {
	t.Parallel()

	t.Run("returns false for nonexistent job", func(t *testing.T) {
		t.Parallel()
		deleted, err := NewManagement(NewMemory(), nil).Jobs.Delete(bg(), "default:ghost")
		if err != nil || deleted {
			t.Fatalf("Delete = %v, %v; want false, nil", deleted, err)
		}
	})

	for name, status := range map[string]Status{
		"removes active status key":    Waiting,
		"removes terminal status keys": Failed,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db := NewMemory()
			mgmtSeed(t, db, "default", "job-1", status)
			m := NewManagement(db, nil)
			deleted, err := m.Jobs.Delete(bg(), "default:job-1")
			if err != nil || !deleted {
				t.Fatalf("Delete = %v, %v; want true, nil", deleted, err)
			}
			if job := mgmtGet(t, m, "default:job-1"); job != nil {
				t.Fatalf("job survived its delete: %+v", job)
			}
		})
	}
}

func TestManagementJobsPause(t *testing.T) {
	t.Parallel()

	t.Run("returns nil for nonexistent job", func(t *testing.T) {
		t.Parallel()
		job, err := NewManagement(NewMemory(), nil).Jobs.Pause(bg(), "default:ghost")
		if err != nil || job != nil {
			t.Fatalf("Pause = %+v, %v; want nil, nil", job, err)
		}
	})

	t.Run("sets paused and delayUntil=MAX_SAFE_INTEGER for waiting job", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "default", "job-1", Waiting)
		paused, err := NewManagement(db, nil).Jobs.Pause(bg(), "default:job-1")
		if err != nil {
			t.Fatalf("Pause: %v", err)
		}
		if paused == nil {
			t.Fatal("paused is nil")
		}
		if !paused.Paused || paused.DelayUntil != maxSafeInteger {
			t.Fatalf("Paused = %v, DelayUntil = %d; want true, %d", paused.Paused, paused.DelayUntil, int64(maxSafeInteger))
		}
	})

	t.Run("errors for non-waiting/delayed job", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "default", "job-1", Processing)
		_, err := NewManagement(db, nil).Jobs.Pause(bg(), "default:job-1")
		mgmtWantErr(t, err, "Cannot pause")
	})
}

func TestManagementJobsResume(t *testing.T) {
	t.Parallel()

	t.Run("returns nil for nonexistent job", func(t *testing.T) {
		t.Parallel()
		job, err := NewManagement(NewMemory(), nil).Jobs.Resume(bg(), "default:ghost")
		if err != nil || job != nil {
			t.Fatalf("Resume = %+v, %v; want nil, nil", job, err)
		}
	})

	t.Run("resets paused flag and delayUntil for paused job", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "default", "job-1", Waiting)
		m := NewManagement(db, nil)

		if _, err := m.Jobs.Pause(bg(), "default:job-1"); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		if before := mgmtGet(t, m, "default:job-1"); before == nil || !before.Paused {
			t.Fatalf("before resume = %+v, want paused", before)
		}

		resumed, err := m.Jobs.Resume(bg(), "default:job-1")
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
		if resumed == nil {
			t.Fatal("resumed is nil")
		}
		if resumed.Paused {
			t.Fatal("still paused after resume")
		}
		if now := nowMs(); resumed.DelayUntil > now+10 {
			t.Fatalf("DelayUntil = %d, want <= %d", resumed.DelayUntil, now+10)
		}
	})

	t.Run("errors for non-paused job", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "default", "job-1", Waiting)
		_, err := NewManagement(db, nil).Jobs.Resume(bg(), "default:job-1")
		mgmtWantErr(t, err, "not paused")
	})
}

func TestManagementJobsPauseResume(t *testing.T) {
	t.Parallel()

	t.Run("preserve the raw state payload", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "default", "job-1", Waiting)
		m := NewManagement(db, nil)

		if _, err := m.Jobs.Pause(bg(), "default:job-1"); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		raw := mgmtRaw(t, db, "queues:default:job-1:waiting")
		state, _ := raw["state"].(map[string]any)
		if state["name"] != "test.event" || state["queue"] != "default" {
			t.Fatalf("state after pause = %v", state)
		}
		if data, _ := state["data"].(map[string]any); len(data) != 1 || data["x"] != float64(1) {
			t.Fatalf("state.data after pause = %v, want {x: 1}", state["data"])
		}
		if raw["paused"] != true {
			t.Fatalf("paused = %v, want true", raw["paused"])
		}
		if raw["delayUntil"] != float64(maxSafeInteger) {
			t.Fatalf("delayUntil = %v, want %d", raw["delayUntil"], int64(maxSafeInteger))
		}

		if _, err := m.Jobs.Resume(bg(), "default:job-1"); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		raw = mgmtRaw(t, db, "queues:default:job-1:waiting")
		state, _ = raw["state"].(map[string]any)
		if state["name"] != "test.event" {
			t.Fatalf("state after resume = %v", state)
		}
		if raw["paused"] != false {
			t.Fatalf("paused = %v, want false", raw["paused"])
		}
		if delay, ok := raw["delayUntil"].(float64); !ok || delay > float64(nowMs()) {
			t.Fatalf("delayUntil = %v, want a time that has passed", raw["delayUntil"])
		}
	})

	t.Run("pause re-scores the queue sorted set so the job is not claimable", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "default", "job-1", Waiting)
		mgmtZAdd(t, db, "queues:default:q", float64(nowMs()-1000), "job-1") // ready to claim
		m := NewManagement(db, nil)

		if _, err := m.Jobs.Pause(bg(), "default:job-1"); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		if score := mgmtScore(t, db, "queues:default:q", "job-1"); score != maxSafeInteger {
			t.Fatalf("score while paused = %v, want %d", score, int64(maxSafeInteger))
		}

		if _, err := m.Jobs.Resume(bg(), "default:job-1"); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		if score := mgmtScore(t, db, "queues:default:q", "job-1"); score > float64(nowMs()) {
			t.Fatalf("score after resume = %v: resume should make the job claimable again", score)
		}
	})

	t.Run("resumed job still executes end-to-end", func(t *testing.T) {
		t.Parallel()
		h, db := newTestHound(t)
		var ran atomic.Int32
		h.On("pause.resume.e2e", func(c *Ctx) error { ran.Add(1); return nil })
		mgmtStart(t, h)

		jobID, err := h.EmitAsync(bg(), "pause.resume.e2e", map[string]any{"a": 1},
			EmitOptions{Delay: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatalf("EmitAsync: %v", err)
		}
		m := NewManagement(db, h)
		if _, err := m.Jobs.Pause(bg(), "default:"+jobID); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		if _, err := m.Jobs.Resume(bg(), "default:"+jobID); err != nil {
			t.Fatalf("Resume: %v", err)
		}

		eventually(t, 5*time.Second, "the resumed job to run", func() bool { return ran.Load() > 0 })
		if n := ran.Load(); n != 1 {
			t.Fatalf("ran %d times, want 1", n)
		}
	})
}

func TestManagementJobsPromote(t *testing.T) {
	t.Parallel()

	t.Run("errors without Hound instance", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "default", "job-1", Delayed)
		_, err := NewManagement(db, nil).Jobs.Promote(bg(), "default:job-1")
		mgmtWantErr(t, err, "requires a Hound instance")
	})

	t.Run("returns nil for nonexistent job", func(t *testing.T) {
		t.Parallel()
		h, db := newTestHound(t)
		job, err := NewManagement(db, h).Jobs.Promote(bg(), "default:ghost")
		if err != nil || job != nil {
			t.Fatalf("Promote = %+v, %v; want nil, nil", job, err)
		}
	})

	t.Run("errors for non-delayed/waiting job", func(t *testing.T) {
		t.Parallel()
		h, db := newTestHound(t)
		mgmtSeed(t, db, "default", "job-1", Processing)
		_, err := NewManagement(db, h).Jobs.Promote(bg(), "default:job-1")
		mgmtWantErr(t, err, "Cannot promote")
	})

	t.Run("sets delayUntil to now and re-enqueues delayed job", func(t *testing.T) {
		t.Parallel()
		h, db := newTestHound(t)
		h.On("test.event", func(c *Ctx) error { return nil })
		mgmtSeed(t, db, "default", "job-1", Delayed, map[string]any{"delayUntil": nowMs() + 60_000})
		promoted, err := NewManagement(db, h).Jobs.Promote(bg(), "default:job-1")
		if err != nil {
			t.Fatalf("Promote: %v", err)
		}
		if promoted == nil {
			t.Fatal("promoted is nil")
		}
		now := nowMs()
		if promoted.DelayUntil > now+10 {
			t.Fatalf("DelayUntil = %d, want <= %d", promoted.DelayUntil, now+10)
		}
		// The Hound is not started, so the queue entry is still there to read.
		if score := mgmtScore(t, db, qKey("default"), "job-1"); score > float64(now+10) {
			t.Fatalf("queue score = %v, want the job due now", score)
		}
	})

	t.Run("cron job runs early and recurrence survives", func(t *testing.T) {
		t.Parallel()
		h, db := newTestHound(t)
		var runs atomic.Int32
		h.On("cron.event", func(c *Ctx) error { runs.Add(1); return nil })
		mgmtStart(t, h)

		// A cron tick scheduled far in the future.
		future := nowMs() + 60_000
		mgmtSeed(t, db, "default", "cron-1", Delayed, map[string]any{
			"delayUntil": future, "lockUntil": future, "repeatCount": 1,
			"state": map[string]any{
				"name": "cron.event", "queue": "default", "data": map[string]any{},
				"options": map[string]any{"repeat": map[string]any{"pattern": "*/5 * * * *", "catchUp": false}},
			},
		})

		promoted, err := NewManagement(db, h).Jobs.Promote(bg(), "default:cron-1")
		if err != nil {
			t.Fatalf("Promote: %v", err)
		}
		if promoted == nil {
			t.Fatal("promoted is nil")
		}
		if now := nowMs(); promoted.DelayUntil > now+10 {
			t.Fatalf("DelayUntil = %d, want <= %d", promoted.DelayUntil, now+10)
		}

		// The next tick is written after the run, under the same id and key.
		// Until then the key holds the promoted tick, due in the past, or
		// nothing at all while the job is processing — so a delayed record due
		// in the future is the recurrence, and emitting the job again instead
		// of re-queueing it would never have produced one.
		var next map[string]any
		eventually(t, 5*time.Second, "the cron's next tick to be scheduled", func() bool {
			raw, ok, err := db.Get(bg(), "queues:default:cron-1:delayed")
			if err != nil || !ok {
				return false
			}
			var record map[string]any
			if json.Unmarshal([]byte(raw), &record) != nil {
				return false
			}
			due, _ := record["delayUntil"].(float64)
			if due <= float64(nowMs()) {
				return false
			}
			next = record
			return true
		})
		if n := runs.Load(); n != 1 {
			t.Fatalf("ran %d times, want 1", n)
		}
		if next["repeatCount"] != float64(1) {
			t.Fatalf("repeatCount = %v, want 1", next["repeatCount"])
		}
		state, _ := next["state"].(map[string]any)
		options, _ := state["options"].(map[string]any)
		repeat, _ := options["repeat"].(map[string]any)
		if repeat["pattern"] != "*/5 * * * *" {
			t.Fatalf("state.options.repeat = %v, want the pattern kept", options["repeat"])
		}
	})
}

func TestManagementJobsRetry(t *testing.T) {
	t.Parallel()

	t.Run("errors without Hound instance", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "default", "job-1", Failed)
		_, err := NewManagement(db, nil).Jobs.Retry(bg(), "default:job-1")
		mgmtWantErr(t, err, "requires a Hound instance")
	})

	t.Run("returns nil for nonexistent job", func(t *testing.T) {
		t.Parallel()
		h, db := newTestHound(t)
		job, err := NewManagement(db, h).Jobs.Retry(bg(), "default:ghost")
		if err != nil || job != nil {
			t.Fatalf("Retry = %+v, %v; want nil, nil", job, err)
		}
	})

	t.Run("errors for non-failed job", func(t *testing.T) {
		t.Parallel()
		h, db := newTestHound(t)
		mgmtSeed(t, db, "default", "job-1", Completed)
		_, err := NewManagement(db, h).Jobs.Retry(bg(), "default:job-1")
		mgmtWantErr(t, err, "Cannot retry")
	})

	t.Run("re-enqueues failed job and runs it to completion", func(t *testing.T) {
		t.Parallel()
		h, db := newTestHound(t)
		var ran atomic.Bool
		h.On("test.event", func(c *Ctx) error { ran.Store(true); return nil })
		mgmtStart(t, h)

		mgmtSeed(t, db, "default", "job-1", Failed, map[string]any{
			"state": map[string]any{"name": "test.event", "queue": "default", "data": map[string]any{}, "options": map[string]any{}},
		})

		result, err := NewManagement(db, h).Jobs.Retry(bg(), "default:job-1")
		if err != nil {
			t.Fatalf("Retry: %v", err)
		}
		if result == nil {
			t.Fatal("result is nil")
		}
		if result.Status != Failed {
			t.Fatalf("Status = %q, want the failed record that was retried", result.Status)
		}
		eventually(t, 5*time.Second, "the retried job to run", ran.Load)
	})
}

func TestManagementQueuesFind(t *testing.T) {
	t.Parallel()

	t.Run("returns empty array when no queues", func(t *testing.T) {
		t.Parallel()
		if queues := mgmtQueues(t, NewManagement(NewMemory(), nil)); len(queues) != 0 {
			t.Fatalf("queues = %+v, want none", queues)
		}
	})

	t.Run("discovers queues from job state keys", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "q-a", "job-1", Waiting)
		mgmtSeed(t, db, "q-b", "job-2", Processing)
		var names []string
		for _, q := range mgmtQueues(t, NewManagement(db, nil)) {
			names = append(names, q.Name)
		}
		slices.Sort(names)
		if !slices.Equal(names, []string{"q-a", "q-b"}) {
			t.Fatalf("names = %v, want [q-a q-b]", names)
		}
	})

	t.Run("discovers queues from the registry", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtZAdd(t, db, queueRegistryKey, float64(nowMs()), "payments")
		queues := mgmtQueues(t, NewManagement(db, nil))
		if !slices.ContainsFunc(queues, func(q QueueRecord) bool { return q.Name == "payments" }) {
			t.Fatalf("queues = %+v, want payments among them", queues)
		}
	})

	t.Run("reports paused for paused queues", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "q-a", "job-1", Waiting)
		if _, err := db.Set(bg(), "queues:q-a:paused", "true"); err != nil {
			t.Fatal(err)
		}
		queues := mgmtQueues(t, NewManagement(db, nil))
		if len(queues) == 0 || !queues[0].Paused {
			t.Fatalf("queues = %+v, want q-a paused", queues)
		}
	})

	t.Run("returns correct queue length", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		now := float64(nowMs())
		mgmtZAdd(t, db, "queues:default:q", now, "job-1")
		mgmtZAdd(t, db, "queues:default:q", now+1, "job-2")
		mgmtSeed(t, db, "default", "job-1", Waiting)
		queues := mgmtQueues(t, NewManagement(db, nil))
		i := slices.IndexFunc(queues, func(q QueueRecord) bool { return q.Name == "default" })
		if i < 0 {
			t.Fatalf("queues = %+v, want default among them", queues)
		}
		if queues[i].Length != 2 {
			t.Fatalf("Length = %d, want 2", queues[i].Length)
		}
	})
}

func TestManagementQueuesPauseResume(t *testing.T) {
	t.Parallel()

	t.Run("running is true when queue is not paused", func(t *testing.T) {
		t.Parallel()
		if !mgmtRunning(t, NewManagement(NewMemory(), nil), "default") {
			t.Fatal("a queue nobody paused is not running")
		}
	})

	t.Run("pause sets paused flag, running is false", func(t *testing.T) {
		t.Parallel()
		m := NewManagement(NewMemory(), nil)
		if err := m.Queues.Pause(bg(), "default"); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		if mgmtRunning(t, m, "default") {
			t.Fatal("a paused queue is running")
		}
	})

	t.Run("resume removes paused flag, running is true", func(t *testing.T) {
		t.Parallel()
		m := NewManagement(NewMemory(), nil)
		if err := m.Queues.Pause(bg(), "default"); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		if err := m.Queues.Resume(bg(), "default"); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		if !mgmtRunning(t, m, "default") {
			t.Fatal("a resumed queue is not running")
		}
	})
}

func TestManagementQueuesReset(t *testing.T) {
	t.Parallel()

	t.Run("deletes all state keys and sorted-set for a queue", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "default", "job-a", Waiting)
		mgmtSeed(t, db, "default", "job-b", Failed)
		mgmtZAdd(t, db, "queues:default:q", float64(nowMs()), "job-a")
		if _, err := db.Set(bg(), "queues:default:paused", "true"); err != nil {
			t.Fatal(err)
		}

		m := NewManagement(db, nil)
		if err := m.Queues.Reset(bg(), "default"); err != nil {
			t.Fatalf("Reset: %v", err)
		}
		if jobs := mgmtFind(t, m, FindJobsOptions{Queue: "default"}); len(jobs) != 0 {
			t.Fatalf("jobs after reset = %+v, want none", jobs)
		}
		if n := mgmtZCard(t, db, "queues:default:q"); n != 0 {
			t.Fatalf("queue length after reset = %d, want 0", n)
		}
	})

	t.Run("does not affect other queues", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "q-a", "job-1", Waiting)
		mgmtSeed(t, db, "q-b", "job-2", Waiting)
		m := NewManagement(db, nil)
		if err := m.Queues.Reset(bg(), "q-a"); err != nil {
			t.Fatalf("Reset: %v", err)
		}
		remaining := mgmtFind(t, m, FindJobsOptions{})
		if len(remaining) != 1 || remaining[0].Queue != "q-b" {
			t.Fatalf("remaining = %+v, want q-b's one job", remaining)
		}
	})
}

func TestManagementQueuesStats(t *testing.T) {
	t.Parallel()

	t.Run("returns all zeros for empty queue", func(t *testing.T) {
		t.Parallel()
		if stats := mgmtStats(t, NewManagement(NewMemory(), nil), "empty"); stats != (QueueStats{}) {
			t.Fatalf("stats = %+v, want all zeros", stats)
		}
	})

	t.Run("counts each active status independently", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "default", "job-w", Waiting)
		mgmtSeed(t, db, "default", "job-d", Delayed)
		mgmtSeed(t, db, "default", "job-p", Processing)
		stats := mgmtStats(t, NewManagement(db, nil), "default")
		if stats.Waiting != 1 || stats.Delayed != 1 || stats.Processing != 1 || stats.Total != 3 {
			t.Fatalf("stats = %+v, want one of each active status and a total of 3", stats)
		}
	})

	t.Run("deduplicates terminal jobs by jobId", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		// One job id, two executions.
		for _, exec := range []string{"exec1", "exec2"} {
			mgmtPut(t, db, "queues:default:job-x:completed:"+exec,
				mgmtRecord("default", "job-x", Completed, map[string]any{"retryCount": 0}))
		}
		mgmtSeed(t, db, "default", "job-y", Completed)

		stats := mgmtStats(t, NewManagement(db, nil), "default")
		if stats.Completed != 2 { // job-x once, and job-y
			t.Fatalf("Completed = %d, want 2", stats.Completed)
		}
	})

	t.Run("only counts jobs for the target queue", func(t *testing.T) {
		t.Parallel()
		db := NewMemory()
		mgmtSeed(t, db, "q-a", "job-1", Waiting)
		mgmtSeed(t, db, "q-a", "job-2", Failed)
		mgmtSeed(t, db, "q-b", "job-3", Waiting)
		stats := mgmtStats(t, NewManagement(db, nil), "q-a")
		if stats.Total != 2 || stats.Waiting != 1 || stats.Failed != 1 {
			t.Fatalf("stats = %+v, want q-a's one waiting and one failed", stats)
		}
	})
}

func TestManagementEvents(t *testing.T) {
	t.Parallel()

	t.Run("finished panics without Hound instance", func(t *testing.T) {
		t.Parallel()
		m := NewManagement(NewMemory(), nil)
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			m.OnFinished(func(Finished) {})
		}()
		if recovered == nil {
			t.Fatal("OnFinished without a Hound did not panic")
		}
		// Hound throws "management.events requires a Hound instance: …"; the
		// port's panic is worded for Go, so only the subject is held to.
		if msg := fmt.Sprint(recovered); !strings.Contains(msg, "requires a Hound instance") {
			t.Fatalf("panic %q does not say a Hound is what is missing", msg)
		}
	})

	t.Run("finished receives completed and failed events", func(t *testing.T) {
		t.Parallel()
		h, db := newTestHound(t)
		h.On("ok.event", func(c *Ctx) error { return nil })
		h.On("fail.event", func(c *Ctx) error { return fmt.Errorf("oops") })
		mgmtStart(t, h)

		var received mgmtStatuses
		unsub := NewManagement(db, h).OnFinished(received.add)

		_, _ = h.EmitAndWait(bg(), "ok.event", map[string]any{}, EmitOptions{Timeout: 3 * time.Second})
		h.Emit("fail.event", map[string]any{})
		mgmtSettled(t, db, 1, 1)

		unsub()
		got := received.list()
		if !slices.Contains(got, Completed) || !slices.Contains(got, Failed) {
			t.Fatalf("received = %v, want a completed and a failed", got)
		}
	})

	for _, want := range []Status{Completed, Failed} {
		t.Run(string(want)+" only fires for "+string(want)+" jobs", func(t *testing.T) {
			t.Parallel()
			h, db := newTestHound(t)
			h.On("ok.event", func(c *Ctx) error { return nil })
			h.On("fail.event", func(c *Ctx) error { return fmt.Errorf("x") })
			mgmtStart(t, h)

			m := NewManagement(db, h)
			var statuses mgmtStatuses
			subscribe := m.OnCompleted
			if want == Failed {
				subscribe = m.OnFailed
			}
			unsub := subscribe(statuses.add)

			if _, err := h.EmitAndWait(bg(), "ok.event", map[string]any{}, EmitOptions{Timeout: 3 * time.Second}); err != nil {
				t.Fatalf("EmitAndWait: %v", err)
			}
			h.Emit("fail.event", map[string]any{})
			mgmtSettled(t, db, 1, 1)

			unsub()
			// Both jobs have been announced by now, so exactly one event got
			// through the filter; hound can only assert that none was wrong.
			if got := statuses.list(); !slices.Equal(got, []Status{want}) {
				t.Fatalf("statuses = %v, want [%s]", got, want)
			}
		})
	}

	t.Run("finished unsubscribe stops callback", func(t *testing.T) {
		t.Parallel()
		h, db := newTestHound(t)
		h.On("unsub.event", func(c *Ctx) error { return nil })
		mgmtStart(t, h)

		var count atomic.Int32
		unsub := NewManagement(db, h).OnFinished(func(Finished) { count.Add(1) })
		unsub()

		if _, err := h.EmitAndWait(bg(), "unsub.event", map[string]any{}, EmitOptions{Timeout: 3 * time.Second}); err != nil {
			t.Fatalf("EmitAndWait: %v", err)
		}
		// EmitAndWait is answered before the listeners are called.
		mgmtSettled(t, db, 1, 0)
		if n := count.Load(); n != 0 {
			t.Fatalf("callback ran %d times after unsubscribe", n)
		}
	})
}

func TestJobIndexParseStateKey(t *testing.T) {
	t.Parallel()

	for key, want := range map[string]parsedKey{
		"queues:default:job-1:waiting":        {queue: "default", jobID: "job-1", status: Waiting},
		"queues:emails:job-2:failed:ab12cd34": {queue: "emails", jobID: "job-2", status: Failed, execID: "ab12cd34"},
		// The status is anchored at the end, so a job id may contain colons.
		"queues:q:user:42:delayed":            {queue: "q", jobID: "user:42", status: Delayed},
		"queues:q:user:42:completed:ff00ff00": {queue: "q", jobID: "user:42", status: Completed, execID: "ff00ff00"},
	} {
		got, ok := parseStateKey(key)
		if !ok || got != want {
			t.Errorf("parseStateKey(%q) = %+v, %v; want %+v, true", key, got, ok, want)
		}
	}

	for _, key := range []string{"queues:default:q", "queues:default:paused", "hound:idx:default:waiting"} {
		if got, ok := parseStateKey(key); ok {
			t.Errorf("parseStateKey(%q) = %+v, want it rejected: not a state key", key, got)
		}
	}
}

func TestJobIndexEngine(t *testing.T) {
	t.Parallel()

	t.Run("emit indexes the waiting key; completion moves it to completed", func(t *testing.T) {
		t.Parallel()
		h, db := newTestHound(t)
		h.On("idx.flow", func(c *Ctx) error { return nil })
		mgmtStart(t, h)

		jobID, err := h.EmitAndWait(bg(), "idx.flow", map[string]any{"x": 1}, EmitOptions{Timeout: 3 * time.Second})
		if err != nil {
			t.Fatalf("EmitAndWait: %v", err)
		}

		if n := mgmtZCard(t, db, indexKey("default", Waiting)); n != 0 {
			t.Fatalf("waiting index has %d members, want 0", n)
		}
		if n := mgmtZCard(t, db, indexKey("default", Processing)); n != 0 {
			t.Fatalf("processing index has %d members, want 0", n)
		}
		completed := mgmtMembers(t, db, indexKey("default", Completed))
		if len(completed) != 1 {
			t.Fatalf("completed index = %v, want one execution", completed)
		}
		if prefix := "queues:default:" + jobID + ":completed:"; !strings.HasPrefix(completed[0], prefix) {
			t.Fatalf("completed index member = %q, want prefix %q", completed[0], prefix)
		}
		if queues := mgmtMembers(t, db, queueRegistryKey); !slices.Contains(queues, "default") {
			t.Fatalf("registry = %v, want default in it", queues)
		}
	})

	t.Run("failed job lands in the failed index", func(t *testing.T) {
		t.Parallel()
		h, db := newTestHound(t)
		h.On("idx.fail", func(c *Ctx) error { return fmt.Errorf("boom") })
		mgmtStart(t, h)
		_, _ = h.EmitAndWait(bg(), "idx.fail", map[string]any{}, EmitOptions{Timeout: 3 * time.Second})

		if failed := mgmtMembers(t, db, indexKey("default", Failed)); len(failed) != 1 {
			t.Fatalf("failed index = %v, want one execution", failed)
		}
		if n := mgmtZCard(t, db, indexKey("default", Processing)); n != 0 {
			t.Fatalf("processing index has %d members, want 0", n)
		}
	})
}

func TestJobIndexFindRepairsStaleMembers(t *testing.T) {
	t.Parallel()
	db := NewMemory()
	// An index member with no record behind it, as a TTL expiry leaves one.
	mgmtZAdd(t, db, indexKey("default", Waiting), float64(nowMs()), "queues:default:ghost:waiting")
	mgmtZAdd(t, db, queueRegistryKey, float64(nowMs()), "default")

	if jobs := mgmtFind(t, NewManagement(db, nil), FindJobsOptions{}); len(jobs) != 0 {
		t.Fatalf("jobs = %+v, want none", jobs)
	}
	if n := mgmtZCard(t, db, indexKey("default", Waiting)); n != 0 {
		t.Fatalf("waiting index has %d members, want the stale one removed", n)
	}
}

func TestJobIndexReaperTrim(t *testing.T) {
	t.Parallel()
	db := NewMemory()
	idx := indexKey("default", Completed)
	mgmtZAdd(t, db, idx, float64(nowMs()-7_200_000), "queues:default:old:completed:a1") // 2h old
	mgmtZAdd(t, db, idx, float64(nowMs()), "queues:default:new:completed:b2")

	// A 30s visibility timeout puts the next sweep 15s away: only the one
	// start makes immediately is under test, as with hound's 999s interval.
	r := newReaper(bg(), Options{DB: db, VisibilityTimeout: 30 * time.Second, JobStateTTL: time.Hour},
		[]string{"default"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.start()
	defer r.stop()

	eventually(t, 3*time.Second, "the reaper's first sweep to trim the index", func() bool {
		return mgmtZCard(t, db, idx) < 2
	})
	if remaining := mgmtMembers(t, db, idx); !slices.Equal(remaining, []string{"queues:default:new:completed:b2"}) {
		t.Fatalf("remaining = %v, want only the new execution", remaining)
	}
}

func TestJobIndexReindex(t *testing.T) {
	t.Parallel()
	db := NewMemory()
	now := nowMs()
	payload := func(id string, status Status, ts int64) string {
		return mustJSON(t, map[string]any{
			"id":        id,
			"state":     map[string]any{"name": "test.event", "queue": "legacy", "data": map[string]any{}, "options": map[string]any{}},
			"status":    string(status),
			"timestamp": ts,
			"logs":      []any{},
			"errors":    []any{},
		})
	}

	// A deployment from before the indexes: records, no index, no registry.
	if _, err := db.Set(bg(), "queues:legacy:job-a:waiting", payload("job-a", Waiting, now)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Set(bg(), "queues:legacy:job-b:failed:e1", payload("job-b", Failed, now-500)); err != nil {
		t.Fatal(err)
	}

	m := NewManagement(db, nil)
	if jobs := mgmtFind(t, m, FindJobsOptions{}); len(jobs) != 0 {
		t.Fatalf("jobs before reindex = %+v, want none: nothing indexes them yet", jobs)
	}

	indexed, err := m.Reindex(bg())
	if err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	if indexed != 2 {
		t.Fatalf("indexed = %d, want 2", indexed)
	}

	jobs := mgmtFind(t, m, FindJobsOptions{})
	if len(jobs) != 2 {
		t.Fatalf("jobs after reindex = %+v, want 2", jobs)
	}
	if jobs[0].ID != "job-a" { // newest first
		t.Fatalf("first job = %q, want job-a", jobs[0].ID)
	}
	if queues := mgmtQueues(t, m); !slices.ContainsFunc(queues, func(q QueueRecord) bool { return q.Name == "legacy" }) {
		t.Fatalf("queues = %+v, want legacy among them", queues)
	}
	if stats := mgmtStats(t, m, "legacy"); stats.Waiting != 1 || stats.Failed != 1 {
		t.Fatalf("stats = %+v, want one waiting and one failed", stats)
	}
}
