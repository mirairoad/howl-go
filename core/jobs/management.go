package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// JobRecord is a job as the management API reports it: the stored record,
// flattened, with the status and execution its key names.
type JobRecord struct {
	ID              string          `json:"id"`
	Queue           string          `json:"queue"`
	Name            string          `json:"name"`
	Status          Status          `json:"status"`
	Data            json.RawMessage `json:"data"`
	RetryCount      int             `json:"retryCount"`
	RetriedAttempts int             `json:"retriedAttempts"`
	RetryDelayMs    int64           `json:"retryDelayMs"`
	RetryBackoff    Backoff         `json:"retryBackoff"`
	Priority        int             `json:"priority"`
	DelayUntil      int64           `json:"delayUntil"`
	LockUntil       int64           `json:"lockUntil"`
	RepeatCount     int             `json:"repeatCount"`
	Logs            []Log           `json:"logs"`
	Errors          []JobError      `json:"errors"`
	Timestamp       int64           `json:"timestamp"`
	LastRun         int64           `json:"lastRun,omitempty"`
	Paused          bool            `json:"paused"`
	// ExecID names the execution, on a completed or failed record.
	ExecID string `json:"execId,omitempty"`
	// TraceID is the trace this record belongs to, when the application is
	// traced: the emitter's while the job waits, the run's own once it has
	// run. It is what to search a tracing backend for.
	TraceID string `json:"traceId,omitempty"`
}

// QueueRecord is one queue of Queues.Find.
type QueueRecord struct {
	Name   string `json:"name"`
	Paused bool   `json:"paused"`
	Length int64  `json:"length"`
}

// QueueStats are a queue's job counts by status. Completed and Failed count
// jobs, not executions: a job that failed three times is one.
type QueueStats struct {
	Waiting    int64 `json:"waiting"`
	Delayed    int64 `json:"delayed"`
	Processing int64 `json:"processing"`
	Completed  int64 `json:"completed"`
	Failed     int64 `json:"failed"`
	Total      int64 `json:"total"`
}

// FindJobsOptions narrow Jobs.Find.
type FindJobsOptions struct {
	Queue  string
	Status Status
	// Limit is the most records to return, applied after sorting. Zero is no
	// limit. Only the requested page's records are fetched.
	Limit int
	// Offset skips records before Limit.
	Offset int

	// current lists a status by where each job is now: a job with a failed
	// attempt that has since completed is not a failed job. The dashboard
	// asks for it; hound's own routes list every job with a record of the
	// status, and stay that way.
	current bool

	// none asks for the page of no records — ?limit=0 over HTTP, which hound
	// answers with []. Zero cannot say it, because zero is "no limit" here.
	none bool
}

// Management is queue and job administration: what a dashboard is built on.
// It reads the index sorted sets the engine maintains, never the keyspace.
type Management struct {
	Jobs   *JobsAPI
	Queues *QueuesAPI

	hound *Hound
}

// NewManagement returns the management API over db. h may be nil: reads,
// pause, resume, delete and reset need only storage, while Promote, Retry and
// the events need the Hound that runs the jobs.
func NewManagement(db Storage, h *Hound) *Management {
	return &Management{
		Jobs:   &JobsAPI{db: db, hound: h, store: queueStore{db: db}},
		Queues: &QueuesAPI{db: db, store: queueStore{db: db}},
		hound:  h,
	}
}

// Reindex rebuilds the queue registry and every index from one scan of the
// keyspace, and returns how many state records it indexed. It exists for a
// deployment whose data predates the indexes; everything written since
// indexes itself.
func (m *Management) Reindex(ctx context.Context) (int, error) { return m.Jobs.reindex(ctx) }

// OnFinished calls fn for every job that completes or fails. It panics
// without a Hound, as a wiring mistake should.
func (m *Management) OnFinished(fn func(Finished)) func() {
	if m.hound == nil {
		panic("management events requires a Hound instance: jobs.NewManagement(db, hound)")
	}
	return m.hound.OnJobFinished(fn)
}

// OnCompleted is OnFinished for the jobs that completed.
func (m *Management) OnCompleted(fn func(Finished)) func() {
	return m.OnFinished(func(f Finished) {
		if f.Status == Completed {
			fn(f)
		}
	})
}

// OnFailed is OnFinished for the jobs that failed.
func (m *Management) OnFailed(fn func(Finished)) func() {
	return m.OnFinished(func(f Finished) {
		if f.Status == Failed {
			fn(f)
		}
	})
}

// ─── Jobs ───────────────────────────────────────────────────────────────────

// JobsAPI is Management.Jobs. A job is addressed by "{queue}:{jobId}".
type JobsAPI struct {
	db    Storage
	hound *Hound
	store queueStore
}

type indexEntry struct {
	key    string
	score  float64
	parsed parsedKey
}

// activeRank orders a job's active records when more than one exists, which
// happens for the moment between two writes of a transition.
var activeRank = map[Status]int{Processing: 0, Waiting: 1, Delayed: 2}

// Find lists jobs, newest first, one record per job id: where a job has both
// an active record and a finished one, the newer wins. It reads the index
// sorted sets, pages before it fetches, and removes index members whose
// record has expired as it meets them.
func (a *JobsAPI) Find(ctx context.Context, o FindJobsOptions) ([]JobRecord, error) {
	statuses := allStatuses
	if o.Status != "" && !o.current {
		statuses = []Status{o.Status}
	}
	queues := []string{o.Queue}
	if o.Queue == "" {
		var err error
		if queues, err = a.db.ZRangeByScore(ctx, queueRegistryKey, negInf, posInf, false); err != nil {
			return nil, err
		}
	}
	page, err := a.latest(ctx, queues, statuses)
	if err != nil {
		return nil, err
	}
	if o.current && o.Status != "" {
		kept := page[:0]
		for _, e := range page {
			if e.parsed.status == o.Status {
				kept = append(kept, e)
			}
		}
		page = kept
	}

	sort.SliceStable(page, func(i, j int) bool { return page[i].score > page[j].score })
	if o.Offset > 0 {
		if o.Offset >= len(page) {
			page = nil
		} else {
			page = page[o.Offset:]
		}
	}
	if o.none {
		page = nil
	} else if o.Limit > 0 && o.Limit < len(page) {
		page = page[:o.Limit]
	}
	jobs := []JobRecord{}
	if len(page) == 0 {
		return jobs, nil
	}

	pipe := a.db.Pipeline()
	for _, e := range page {
		pipe.Get(e.key)
	}
	results, err := pipe.Exec(ctx)
	if err != nil {
		return nil, err
	}

	var stale []indexEntry
	for i, e := range page {
		if r := results[i]; r.Err != nil || !r.OK || r.Value == "" {
			stale = append(stale, e)
			continue
		}
		if job, ok := parseJob(results[i].Value, e.parsed.status, e.key, e.parsed.execID); ok {
			jobs = append(jobs, job)
		}
	}

	if len(stale) > 0 {
		clean := a.db.Pipeline()
		for _, e := range stale {
			clean.ZRem(indexKey(e.parsed.queue, e.parsed.status), e.key)
		}
		if _, err := clean.Exec(ctx); err != nil {
			return nil, err
		}
	}
	return jobs, nil
}

// latest reads the indexes of statuses on queues and answers one entry per
// job: where a job has both an active record and a finished one, or several
// executions, the newer.
func (a *JobsAPI) latest(ctx context.Context, queues []string, statuses []Status) ([]indexEntry, error) {
	var entries []indexEntry
	for _, queue := range queues {
		for _, status := range statuses {
			flat, err := a.db.ZRangeByScore(ctx, indexKey(queue, status), negInf, posInf, true)
			if err != nil {
				return nil, err
			}
			for i := 0; i+1 < len(flat); i += 2 {
				parsed, ok := parseStateKey(flat[i])
				if !ok {
					continue
				}
				score, _ := strconv.ParseFloat(flat[i+1], 64)
				entries = append(entries, indexEntry{key: flat[i], score: score, parsed: parsed})
			}
		}
	}

	chosen := map[string]int{} // "{queue}:{jobId}" → index into page
	page := make([]indexEntry, 0, len(entries))
	for _, e := range entries {
		id := e.parsed.queue + ":" + e.parsed.jobID
		i, seen := chosen[id]
		if !seen {
			chosen[id] = len(page)
			page = append(page, e)
			continue
		}
		cur := page[i]
		if e.parsed.execID == "" && cur.parsed.execID == "" {
			if activeRank[e.parsed.status] > activeRank[cur.parsed.status] {
				page[i] = e
			}
		} else if e.score > cur.score {
			page[i] = e
		}
	}
	return page, nil
}

// current counts a queue's jobs by the state each is in now. Stats counts a
// job under every state it has a record in — one that failed twice and then
// completed is a failed job and a completed one there — which is the right
// answer to "how many executions failed" and the wrong one to put beside a
// list of jobs that need attention. Five range reads, as Stats makes.
func (a *JobsAPI) current(ctx context.Context, queue string) (QueueStats, error) {
	var st QueueStats
	entries, err := a.latest(ctx, []string{queue}, allStatuses)
	if err != nil {
		return st, err
	}
	for _, e := range entries {
		switch e.parsed.status {
		case Waiting:
			st.Waiting++
		case Delayed:
			st.Delayed++
		case Processing:
			st.Processing++
		case Completed:
			st.Completed++
		case Failed:
			st.Failed++
		}
	}
	st.Total = int64(len(entries))
	return st, nil
}

// splitJobKey splits "{queue}:{jobId}" at the first colon: a queue name has
// none, a job id may.
func splitJobKey(key string) (queue, jobID string, err error) {
	queue, jobID, _ = strings.Cut(key, ":")
	if queue == "" || jobID == "" {
		return "", "", errors.New(`key must be in format "{queue}:{jobId}"`)
	}
	return queue, jobID, nil
}

// Get returns one job, or nil when there is none. Direct lookups: the three
// active keys in one round trip, then each terminal index.
func (a *JobsAPI) Get(ctx context.Context, key string) (*JobRecord, error) {
	queue, jobID, err := splitJobKey(key)
	if err != nil {
		return nil, err
	}

	pipe := a.db.Pipeline()
	for _, s := range activeStatuses {
		pipe.Get(stateKey(queue, jobID, s))
	}
	fetched, err := pipe.Exec(ctx)
	if err != nil {
		return nil, err
	}
	var job *JobRecord
	for i, s := range activeStatuses {
		if !fetched[i].OK || fetched[i].Value == "" {
			continue
		}
		if parsed, ok := parseJob(fetched[i].Value, s, stateKey(queue, jobID, s), ""); ok {
			job = &parsed
		}
	}

	for _, status := range terminalStatuses {
		keys, err := a.terminalKeys(ctx, queue, jobID, status)
		if err != nil {
			return nil, err
		}
		if len(keys) == 0 {
			continue
		}
		tp := a.db.Pipeline()
		for _, k := range keys {
			tp.Get(k)
		}
		results, err := tp.Exec(ctx)
		if err != nil {
			return nil, err
		}
		for i, r := range results {
			if r.Err != nil || !r.OK || r.Value == "" {
				continue
			}
			parsed, ok := parseJob(r.Value, status, keys[i], keys[i][strings.LastIndexByte(keys[i], ':')+1:])
			if !ok {
				continue
			}
			if job == nil || parsed.Timestamp > job.Timestamp {
				job = &parsed
			}
		}
	}
	return job, nil
}

// terminalKeys are a job's finished records, found by prefix in the index.
func (a *JobsAPI) terminalKeys(ctx context.Context, queue, jobID string, status Status) ([]string, error) {
	members, err := a.db.ZRangeByScore(ctx, indexKey(queue, status), negInf, posInf, false)
	if err != nil {
		return nil, err
	}
	prefix := stateKey(queue, jobID, status) + ":"
	var keys []string
	for _, m := range members {
		if strings.HasPrefix(m, prefix) {
			keys = append(keys, m)
		}
	}
	return keys, nil
}

// Delete removes every record of a job, active and finished, and reports
// whether there was anything to remove.
func (a *JobsAPI) Delete(ctx context.Context, key string) (bool, error) {
	queue, jobID, err := splitJobKey(key)
	if err != nil {
		return false, err
	}

	pipe := a.db.Pipeline()
	for _, s := range activeStatuses {
		pipe.Get(stateKey(queue, jobID, s))
	}
	fetched, err := pipe.Exec(ctx)
	if err != nil {
		return false, err
	}
	var all []string
	for i, s := range activeStatuses {
		if fetched[i].OK {
			all = append(all, stateKey(queue, jobID, s))
		}
	}
	for _, status := range terminalStatuses {
		keys, err := a.terminalKeys(ctx, queue, jobID, status)
		if err != nil {
			return false, err
		}
		all = append(all, keys...)
	}
	if len(all) == 0 {
		return false, nil
	}

	del := a.db.Pipeline()
	del.Del(all...)
	for _, k := range all {
		if idx := indexKeyForState(k); idx != "" {
			del.ZRem(idx, k)
		}
	}
	_, err = del.Exec(ctx)
	return err == nil, err
}

// rewrite reads a job's stored record, lets change edit it, and writes it
// back. The stored record and not the JobRecord: the projection has dropped
// state.name, state.queue and state.options, and writing it back would
// corrupt the job.
func (a *JobsAPI) rewrite(ctx context.Context, job *JobRecord, change func(record map[string]any)) (map[string]any, error) {
	key := stateKey(job.Queue, job.ID, job.Status)
	raw, ok, err := a.db.Get(ctx, key)
	if err != nil || !ok || raw == "" {
		return nil, err
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		return nil, err
	}
	change(record)
	body, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	if _, err := a.db.Set(ctx, key, string(body)); err != nil {
		return nil, err
	}
	return record, nil
}

// Promote makes a waiting or delayed job due now. A cron stays a cron: the
// record is re-queued as it is rather than emitted again.
func (a *JobsAPI) Promote(ctx context.Context, key string) (*JobRecord, error) {
	if a.hound == nil {
		return nil, errors.New("promote() requires a Hound instance: jobs.NewManagement(db, hound)")
	}
	job, err := a.Get(ctx, key)
	if err != nil || job == nil {
		return nil, err
	}
	if job.Status != Delayed && job.Status != Waiting {
		return nil, fmt.Errorf(`Cannot promote job with status "%s". Only delayed or waiting jobs can be promoted.`, job.Status)
	}
	now := nowMs()
	record, err := a.rewrite(ctx, job, func(r map[string]any) {
		r["delayUntil"], r["lockUntil"] = float64(now), float64(now)
	})
	if err != nil || record == nil {
		return nil, err
	}
	if err := a.hound.EnqueueJob(ctx, job.Queue, record); err != nil {
		return nil, err
	}
	job.DelayUntil, job.LockUntil = now, now
	return job, nil
}

// Pause holds one waiting or delayed job until Resume. The queue entry's
// score is pushed out with the record's: otherwise the consumer would still
// claim the job when its original time came.
func (a *JobsAPI) Pause(ctx context.Context, key string) (*JobRecord, error) {
	job, err := a.Get(ctx, key)
	if err != nil || job == nil {
		return nil, err
	}
	if job.Status != Waiting && job.Status != Delayed {
		return nil, fmt.Errorf(`Cannot pause job with status "%s". Only waiting or delayed jobs can be paused.`, job.Status)
	}
	record, err := a.rewrite(ctx, job, func(r map[string]any) {
		r["delayUntil"], r["lockUntil"] = float64(maxSafeInteger), float64(maxSafeInteger)
		r["paused"] = true
	})
	if err != nil || record == nil {
		return nil, err
	}
	if err := a.store.enqueue(ctx, job.Queue, job.ID, maxSafeInteger); err != nil {
		return nil, err
	}
	job.DelayUntil, job.LockUntil, job.Paused = maxSafeInteger, maxSafeInteger, true
	return job, nil
}

// Resume undoes Pause: the job is due now.
func (a *JobsAPI) Resume(ctx context.Context, key string) (*JobRecord, error) {
	job, err := a.Get(ctx, key)
	if err != nil || job == nil {
		return nil, err
	}
	if !job.Paused {
		return nil, fmt.Errorf(`Cannot resume job that is not paused. Current status: "%s"`, job.Status)
	}
	now := nowMs()
	record, err := a.rewrite(ctx, job, func(r map[string]any) {
		r["delayUntil"], r["lockUntil"] = float64(now), float64(now)
		r["paused"] = false
	})
	if err != nil || record == nil {
		return nil, err
	}
	if err := a.store.enqueue(ctx, job.Queue, job.ID, float64(now)); err != nil {
		return nil, err
	}
	job.DelayUntil, job.LockUntil, job.Paused = now, now, false
	return job, nil
}

// Retry emits a failed job again, under the same id, due now.
func (a *JobsAPI) Retry(ctx context.Context, key string) (*JobRecord, error) {
	if a.hound == nil {
		return nil, errors.New("retry() requires a Hound instance: jobs.NewManagement(db, hound)")
	}
	job, err := a.Get(ctx, key)
	if err != nil || job == nil {
		return nil, err
	}
	if job.Status != Failed {
		return nil, fmt.Errorf(`Cannot retry job with status "%s". Only failed jobs can be retried.`, job.Status)
	}
	if job.Name == "" {
		return nil, errors.New("event is required")
	}
	a.hound.Emit(job.Name, job.Data, EmitOptions{Queue: job.Queue, ID: job.ID, Delay: time.Now()})
	return job, nil
}

func (a *JobsAPI) reindex(ctx context.Context) (int, error) {
	// The old indexes go first, so a member whose record is gone does not
	// survive the rebuild.
	old, err := scanKeys(ctx, a.db, "hound:idx:*")
	if err != nil {
		return 0, err
	}
	if len(old) > 0 {
		if _, err := a.db.Del(ctx, old...); err != nil {
			return 0, err
		}
	}
	if _, err := a.db.Del(ctx, queueRegistryKey); err != nil {
		return 0, err
	}

	var patterns []string
	for _, s := range activeStatuses {
		patterns = append(patterns, "queues:*:*:"+string(s))
	}
	for _, s := range terminalStatuses {
		patterns = append(patterns, "queues:*:*:"+string(s)+":*")
	}

	count := 0
	for _, pattern := range patterns {
		keys, err := scanKeys(ctx, a.db, pattern)
		if err != nil {
			return count, err
		}
		if len(keys) == 0 {
			continue
		}
		get := a.db.Pipeline()
		for _, k := range keys {
			get.Get(k)
		}
		results, err := get.Exec(ctx)
		if err != nil {
			return count, err
		}

		idx := a.db.Pipeline()
		staged := 0
		for i, k := range keys {
			// Expired since the scan, or a key of another type the pattern
			// happened to match.
			if r := results[i]; r.Err != nil || !r.OK || r.Value == "" {
				continue
			}
			parsed, ok := parseStateKey(k)
			if !ok {
				continue
			}
			var record struct {
				Timestamp *float64 `json:"timestamp"`
			}
			if json.Unmarshal([]byte(results[i].Value), &record) != nil {
				continue // not a job
			}
			ts := float64(nowMs())
			if record.Timestamp != nil {
				ts = *record.Timestamp
			}
			idx.ZAdd(indexKey(parsed.queue, parsed.status), ts, k)
			idx.ZAdd(queueRegistryKey, ts, parsed.queue)
			staged++
		}
		if staged > 0 {
			if _, err := idx.Exec(ctx); err != nil {
				return count, err
			}
		}
		count += staged
	}
	return count, nil
}

// parseJob flattens a stored record. The defaults are the ones hound applies
// to a record written by a version that did not have the field yet.
func parseJob(data string, status Status, key, execID string) (JobRecord, bool) {
	var raw struct {
		ID    string `json:"id"`
		State *struct {
			Name  *string         `json:"name"`
			Queue *string         `json:"queue"`
			Data  json.RawMessage `json:"data"`
		} `json:"state"`
		RetryCount      int        `json:"retryCount"`
		RetriedAttempts int        `json:"retriedAttempts"`
		RetryDelayMs    *int64     `json:"retryDelayMs"`
		RetryBackoff    Backoff    `json:"retryBackoff"`
		Priority        int        `json:"priority"`
		DelayUntil      float64    `json:"delayUntil"`
		LockUntil       float64    `json:"lockUntil"`
		RepeatCount     int        `json:"repeatCount"`
		Logs            []Log      `json:"logs"`
		Errors          []JobError `json:"errors"`
		Timestamp       int64      `json:"timestamp"`
		LastRun         int64      `json:"lastRun"`
		Paused          bool       `json:"paused"`
		Traceparent     string     `json:"traceparent"`
	}
	if err := json.Unmarshal([]byte(data), &raw); err != nil {
		slog.Error("[hound] Failed to parse job from key: " + key)
		return JobRecord{}, false
	}
	job := JobRecord{
		ID: raw.ID, Status: status, Data: json.RawMessage("null"),
		RetryCount: raw.RetryCount, RetriedAttempts: raw.RetriedAttempts,
		RetryDelayMs: 1000, RetryBackoff: raw.RetryBackoff, Priority: raw.Priority,
		DelayUntil: int64(raw.DelayUntil), LockUntil: int64(raw.LockUntil),
		RepeatCount: raw.RepeatCount, Logs: raw.Logs, Errors: raw.Errors,
		Timestamp: raw.Timestamp, LastRun: raw.LastRun, Paused: raw.Paused, ExecID: execID,
	}
	// A W3C traceparent is version-traceid-spanid-flags.
	if parts := strings.Split(raw.Traceparent, "-"); len(parts) == 4 {
		job.TraceID = parts[1]
	}
	if parts := strings.Split(key, ":"); len(parts) > 1 {
		job.Queue = parts[1]
	}
	if raw.State != nil {
		if raw.State.Queue != nil {
			job.Queue = *raw.State.Queue
		}
		if raw.State.Name != nil {
			job.Name = *raw.State.Name
		}
		if len(raw.State.Data) > 0 {
			job.Data = raw.State.Data
		}
	}
	if raw.RetryDelayMs != nil {
		job.RetryDelayMs = *raw.RetryDelayMs
	}
	if job.RetryBackoff == "" {
		job.RetryBackoff = Fixed
	}
	if job.Logs == nil {
		job.Logs = []Log{}
	}
	if job.Errors == nil {
		job.Errors = []JobError{}
	}
	return job, true
}

func scanKeys(ctx context.Context, db Storage, pattern string) ([]string, error) {
	var keys []string
	cursor := "0"
	for {
		next, batch, err := db.Scan(ctx, cursor, pattern, 100)
		if err != nil {
			return nil, err
		}
		keys = append(keys, batch...)
		if cursor = next; cursor == "0" {
			return keys, nil
		}
	}
}

// ─── Queues ─────────────────────────────────────────────────────────────────

// QueuesAPI is Management.Queues.
type QueuesAPI struct {
	db    Storage
	store queueStore
}

// Find lists every queue anything has been written to, by name, from the
// registry.
func (a *QueuesAPI) Find(ctx context.Context) ([]QueueRecord, error) {
	names, err := a.db.ZRangeByScore(ctx, queueRegistryKey, negInf, posInf, false)
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	uniq := names[:0]
	for i, n := range names {
		if i == 0 || n != names[i-1] {
			uniq = append(uniq, n)
		}
	}

	// Every queue's two reads go out together and are answered on the one
	// connection, as hound's Promise.all sends them.
	records := make([]QueueRecord, len(uniq))
	errs := make([]error, len(uniq)*2)
	var wg sync.WaitGroup
	for i, name := range uniq {
		records[i].Name = name
		wg.Go(func() {
			running, err := a.Running(ctx, name)
			records[i].Paused, errs[i*2] = !running, err
		})
		wg.Go(func() {
			records[i].Length, errs[i*2+1] = a.store.queueLength(ctx, name)
		})
	}
	wg.Wait()
	return records, errors.Join(errs...)
}

func pausedKey(queue string) string { return "queues:" + queue + ":paused" }

// Pause stops the queue's jobs from running. They stay queued: a paused
// queue's jobs are put back as they come due.
func (a *QueuesAPI) Pause(ctx context.Context, queue string) error {
	_, err := a.db.Set(ctx, pausedKey(queue), "true")
	return err
}

// Resume undoes Pause.
func (a *QueuesAPI) Resume(ctx context.Context, queue string) error {
	_, err := a.db.Del(ctx, pausedKey(queue))
	return err
}

// Reset deletes a queue: every record, its indexes, the queue and the
// processing set. There is no undo.
func (a *QueuesAPI) Reset(ctx context.Context, queue string) error {
	keys, err := scanKeys(ctx, a.db, "queues:"+queue+":*")
	if err != nil {
		return err
	}
	for i := 0; i < len(keys); i += 1000 {
		if _, err := a.db.Del(ctx, keys[i:min(i+1000, len(keys))]...); err != nil {
			return err
		}
	}
	// The indexes live outside queues:*, so the scan did not find them.
	idx := make([]string, len(allStatuses))
	for i, s := range allStatuses {
		idx[i] = indexKey(queue, s)
	}
	if _, err := a.db.Del(ctx, idx...); err != nil {
		return err
	}
	return a.store.deleteQueue(ctx, queue)
}

// Running reports whether the queue is not paused.
func (a *QueuesAPI) Running(ctx context.Context, queue string) (bool, error) {
	v, _, err := a.db.Get(ctx, pausedKey(queue))
	return v != "true", err
}

// Stats counts a queue's jobs by status, from the indexes alone.
func (a *QueuesAPI) Stats(ctx context.Context, queue string) (QueueStats, error) {
	var st QueueStats
	// An active index has one member per job: its size is the count.
	for _, status := range activeStatuses {
		n, err := a.db.ZCard(ctx, indexKey(queue, status))
		if err != nil {
			return st, err
		}
		switch status {
		case Waiting:
			st.Waiting = n
		case Delayed:
			st.Delayed = n
		case Processing:
			st.Processing = n
		}
	}
	// A terminal index has one member per execution: count distinct jobs.
	for _, status := range terminalStatuses {
		members, err := a.db.ZRangeByScore(ctx, indexKey(queue, status), negInf, posInf, false)
		if err != nil {
			return st, err
		}
		ids := map[string]struct{}{}
		for _, m := range members {
			if p, ok := parseStateKey(m); ok {
				ids[p.jobID] = struct{}{}
			}
		}
		if status == Completed {
			st.Completed = int64(len(ids))
		} else {
			st.Failed = int64(len(ids))
		}
	}
	st.Total = st.Waiting + st.Delayed + st.Processing + st.Completed + st.Failed
	return st, nil
}
