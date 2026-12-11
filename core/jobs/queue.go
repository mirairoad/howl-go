package jobs

import (
	"context"
	"strings"
	"sync"
	"time"
)

// # The key layout
//
//	queues:{queue}:q                         zset  the queue; score = when the job is due (ms)
//	queues:{queue}:processing                zset  claimed jobs; score = when they were claimed
//	queues:{queue}:{jobId}:{status}          the job, while waiting | delayed | processing
//	queues:{queue}:{jobId}:{status}:{execId} one record per finished execution
//	queues:{queue}:paused                    "true" while the queue is paused
//	queues:{queue}:cron-lock:{event}         NX lock: one scheduler per tick
//	queues:{queue}:cron-exec:{jobId}:{due}   NX lock: one execution per tick
//	hound:queues                             zset  the queue registry
//	hound:idx:{queue}:{status}               zset  member = state key, score = transition ms
//
// It is hound's, unchanged, and so is every command sequence that touches it.
// A delay is not a timer anywhere in this package: the score IS the delay, and
// a job due in an hour is simply a member the claim script will not see for an
// hour.

// queueRegistryKey is the queue registry — member a queue name, score the
// last time something registered it. Outside the queues:* namespace, like the
// indexes, so a state-key pattern never matches either.
const queueRegistryKey = "hound:queues"

var (
	activeStatuses   = []Status{Processing, Waiting, Delayed}
	terminalStatuses = []Status{Completed, Failed}
	allStatuses      = []Status{Processing, Waiting, Delayed, Completed, Failed}
)

func qKey(queue string) string { return "queues:" + queue + ":q" }
func pKey(queue string) string { return "queues:" + queue + ":processing" }

func stateKey(queue, jobID string, status Status) string {
	return "queues:" + queue + ":" + jobID + ":" + string(status)
}

// indexKey is the per-queue-per-status index: what lets the management API
// list and count jobs by reading a sorted set instead of SCANning the
// keyspace.
func indexKey(queue string, status Status) string {
	return "hound:idx:" + queue + ":" + string(status)
}

type parsedKey struct {
	queue, jobID string
	status       Status
	execID       string // terminal records only
}

func isStatus(s string, set []Status) bool {
	for _, v := range set {
		if string(v) == s {
			return true
		}
	}
	return false
}

// parseStateKey reads a state key back into its parts. The status is anchored
// at the end against the closed set, so a job id that itself contains colons
// still parses:
//
//	queues:{queue}:{jobId}:{status}            active
//	queues:{queue}:{jobId}:{status}:{execId}   terminal
func parseStateKey(key string) (parsedKey, bool) {
	segs := strings.Split(key, ":")
	if len(segs) < 4 || segs[0] != "queues" {
		return parsedKey{}, false
	}
	queue, last := segs[1], segs[len(segs)-1]
	if isStatus(last, activeStatuses) {
		id := strings.Join(segs[2:len(segs)-1], ":")
		if id == "" {
			return parsedKey{}, false
		}
		return parsedKey{queue: queue, jobID: id, status: Status(last)}, true
	}
	if prev := segs[len(segs)-2]; isStatus(prev, terminalStatuses) {
		id := strings.Join(segs[2:len(segs)-2], ":")
		if id == "" {
			return parsedKey{}, false
		}
		return parsedKey{queue: queue, jobID: id, status: Status(prev), execID: last}, true
	}
	return parsedKey{}, false
}

// indexKeyForState is the index a state key belongs in, or "" for a key that
// is not a job's.
func indexKeyForState(key string) string {
	if p, ok := parseStateKey(key); ok {
		return indexKey(p.queue, p.status)
	}
	return ""
}

// claimScript moves up to ARGV[2] due jobs (score <= ARGV[1]) from the queue
// to the processing set and answers their ids. One script, so two workers
// polling the same queue can never both take a job — the only place in the
// engine that needs atomicity across keys, and the only Lua in it.
const claimScript = `
local qKey = KEYS[1]
local pKey = KEYS[2]
local now = tonumber(ARGV[1])
local count = tonumber(ARGV[2])
local claimedAt = tonumber(ARGV[3])
local jobs = redis.call('ZRANGEBYSCORE', qKey, 0, now, 'LIMIT', 0, count)
if #jobs == 0 then return {} end
for _, jobId in ipairs(jobs) do
  redis.call('ZREM', qKey, jobId)
  redis.call('ZADD', pKey, claimedAt, jobId)
end
return jobs
`

// queueStore is the sorted-set queue: enqueue, claim, ack, requeue.
type queueStore struct{ db Storage }

// enqueue adds a job to the queue. The score already carries any tiebreaker.
func (s queueStore) enqueue(ctx context.Context, queue, jobID string, score float64) error {
	_, err := s.db.ZAdd(ctx, qKey(queue), score, jobID)
	return err
}

// claim atomically takes up to count due jobs. One round trip.
func (s queueStore) claim(ctx context.Context, queue string, count int) ([]string, error) {
	now := nowMs()
	res, err := s.db.Eval(ctx, claimScript, []string{qKey(queue), pKey(queue)}, now, count, now)
	if err != nil {
		return nil, err
	}
	switch v := res.(type) {
	case []string:
		return v, nil
	case []any:
		out := make([]string, 0, len(v))
		for _, id := range v {
			if s, ok := id.(string); ok {
				out = append(out, s)
			}
		}
		return out, nil
	}
	return nil, nil
}

// jobData fetches the records of claimed jobs in one round trip: three GETs
// per id — waiting, delayed, processing — first hit wins.
//
// The :processing fallback is what makes crash recovery lossless. A job the
// Reaper took back from a worker that died mid-handler has already had its
// record moved to :processing; without looking there the job would be found
// to have no record, acked away as "deleted externally", and silently lost.
func (s queueStore) jobData(ctx context.Context, queue string, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	pipe := s.db.Pipeline()
	for _, id := range ids {
		pipe.Get(stateKey(queue, id, Waiting))
		pipe.Get(stateKey(queue, id, Delayed))
		pipe.Get(stateKey(queue, id, Processing))
	}
	res, err := pipe.Exec(ctx)
	if err != nil {
		return nil, err
	}
	for i, id := range ids {
		for j := 0; j < 3; j++ {
			if r := res[i*3+j]; r.OK && r.Value != "" {
				out[id] = r.Value
				break
			}
		}
	}
	return out, nil
}

// ack removes a job from the processing set. A nack is the same command: by
// the time either is sent the job's outcome is already in its state record.
func (s queueStore) ack(ctx context.Context, queue, jobID string) error {
	_, err := s.db.ZRem(ctx, pKey(queue), jobID)
	return err
}

// requeue moves a claimed job back to the queue with a new score.
func (s queueStore) requeue(ctx context.Context, queue, jobID string, score float64) error {
	pipe := s.db.Pipeline()
	pipe.ZRem(pKey(queue), jobID)
	pipe.ZAdd(qKey(queue), score, jobID)
	_, err := pipe.Exec(ctx)
	return err
}

func (s queueStore) queueLength(ctx context.Context, queue string) (int64, error) {
	return s.db.ZCard(ctx, qKey(queue))
}

func (s queueStore) processingCount(ctx context.Context, queue string) (int64, error) {
	return s.db.ZCard(ctx, pKey(queue))
}

// stalled lists the jobs claimed longer ago than olderThan.
func (s queueStore) stalled(ctx context.Context, queue string, olderThan time.Duration) ([]string, error) {
	cutoff := nowMs() - olderThan.Milliseconds()
	return s.db.ZRangeByScore(ctx, pKey(queue), "0", fmtInt(cutoff), false)
}

func (s queueStore) deleteQueue(ctx context.Context, queue string) error {
	_, err := s.db.Del(ctx, qKey(queue), pKey(queue))
	return err
}

// setState writes a state record and its index entry in one round trip, and
// registers the queue the first time this process writes to it.
func setState(ctx context.Context, db Storage, reg *registry, ttl time.Duration, key, value string) error {
	pipe := db.Pipeline()
	stageSet(pipe, ttl, key, value)
	reg.stageIndex(pipe, key)
	_, err := pipe.Exec(ctx)
	return err
}

func stageSet(pipe Pipeline, ttl time.Duration, key, value string) {
	if secs := int64(ttl / time.Second); secs > 0 {
		pipe.Set(key, value, "EX", secs)
	} else {
		pipe.Set(key, value)
	}
}

// registry remembers which queues this process has already written to the
// queue registry. Registering once is enough, so the hot path stops paying
// for the extra ZADD after the first job.
type registry struct {
	mu   sync.Mutex
	seen map[string]bool
}

// stageIndex stages the index upkeep for a state-key write onto a pipeline
// that is already going out: extra commands, never an extra round trip.
func (r *registry) stageIndex(pipe Pipeline, key string) {
	p, ok := parseStateKey(key)
	if !ok {
		return
	}
	now := float64(nowMs())
	pipe.ZAdd(indexKey(p.queue, p.status), now, key)
	r.mu.Lock()
	first := !r.seen[p.queue]
	if first {
		if r.seen == nil {
			r.seen = map[string]bool{}
		}
		r.seen[p.queue] = true
	}
	r.mu.Unlock()
	if first {
		pipe.ZAdd(queueRegistryKey, now, p.queue)
	}
}

// debouncer drops a job whose key was processed inside the window. It lives in
// this process's memory: two workers on one queue do not share it, so a
// duplicate can still run once per worker. Stale entries are evicted on the
// way past, so the map stays bounded with no timer of its own.
type debouncer struct {
	window      time.Duration
	mu          sync.Mutex
	processed   map[string]int64
	lastCleanup int64
}

func newDebouncer(window time.Duration) *debouncer {
	return &debouncer{window: window, processed: map[string]int64{}, lastCleanup: nowMs()}
}

func (d *debouncer) shouldProcess(key string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	now, win := nowMs(), d.window.Milliseconds()
	if now-d.lastCleanup >= win*2 {
		d.lastCleanup = now
		for k, at := range d.processed {
			if now-at > win*2 {
				delete(d.processed, k)
			}
		}
	}
	last, ok := d.processed[key]
	if !ok {
		return true
	}
	if now-last >= win {
		d.processed[key] = now
		return true
	}
	return false
}

func (d *debouncer) markProcessed(key string) {
	d.mu.Lock()
	d.processed[key] = nowMs()
	d.mu.Unlock()
}

func (d *debouncer) size() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.processed)
}
