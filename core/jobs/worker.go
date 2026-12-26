package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"sync"
	"time"
)

// maxRetryDelay caps exponential backoff at an hour: 1s doubling reaches a
// day by the seventeenth attempt, and a job that far out is a job nobody is
// watching any more.
const maxRetryDelay = time.Hour

// errHeld is what a handler returns to say "I have already put this job where
// it belongs; do not ack it". It never reaches a caller.
var errHeld = errors.New("jobs: held")

// messageCtx is what the low-level handler is given besides the job: the two
// ways to take it out of the processing set, the way to say its queue is
// paused, and the two halves of a handler's own limit — full, a job found no
// slot and is back on the queue; freed, a slot has come free.
type messageCtx struct {
	ack   func() error
	nack  func() error
	hold  func()
	full  func(l limiter)
	freed func()
}

// limiter is a handler with a Concurrency limit, as the consumer sees it.
type limiter interface {
	// free is how many more of its jobs could start now.
	free() int
}

type messageHandler func(m *message, mc *messageCtx) error

// shouldRetry is the single answer to "will this failed job run again?". The
// processor asks it to decide whether to schedule a retry, and the Hound asks
// it to decide whether to announce the job as failed — and the two must
// agree. If they diverge, EmitAndWait either hangs until its timeout (nobody
// announced a job that will not retry) or is told a job failed that is about
// to succeed.
func shouldRetry(d *Data, err error, retry RetryConfig) bool {
	if IsConfigError(err) {
		return false
	}
	if d.RetryCount <= 0 {
		return false
	}
	return retry.ShouldRetry == nil || retry.ShouldRetry(err, d.RetriedAttempts+1)
}

// processor is the policy around the consumer: ack on success, schedule a
// retry or nack on failure. There is no delay handling here at all — a retry
// is a ZADD with a score in the future.
type processor struct {
	db       Storage
	store    queueStore
	retry    RetryConfig
	ttl      time.Duration
	maxLogs  int
	reg      registry
	consumer *consumer
	base     context.Context
}

func newProcessor(base context.Context, o Options, queues []string, handler messageHandler, log *slog.Logger) *processor {
	p := &processor{
		db: o.DB, store: queueStore{o.DB}, retry: o.Retry,
		ttl: o.JobStateTTL, maxLogs: o.MaxLogsPerJob, base: base,
	}
	p.consumer = newConsumer(base, o, queues, p.wrap(handler), log)
	return p
}

// wrap is run → ack, or on failure retry / nack.
func (p *processor) wrap(handler messageHandler) messageHandler {
	return func(m *message, mc *messageCtx) error {
		err := handler(m, mc)
		if errors.Is(err, errHeld) {
			return nil
		}
		if err == nil {
			err = mc.ack()
		}
		if err != nil {
			return p.failed(m, err, mc)
		}
		return nil
	}
}

func (p *processor) failed(m *message, cause error, mc *messageCtx) error {
	d := m.data
	if !shouldRetry(d, cause, p.retry) {
		return mc.nack()
	}

	// The job's own settings first, then the process-wide policy, then one
	// second fixed. A record emitted by this package always carries its own.
	delay := time.Duration(d.RetryDelayMs) * time.Millisecond
	if delay <= 0 {
		delay = p.retry.RetryDelay
	}
	if delay <= 0 {
		delay = time.Second
	}
	backoff := d.RetryBackoff
	if backoff == "" {
		backoff = p.retry.RetryBackoff
	}
	if backoff == Exponential {
		delay = time.Duration(math.Min(
			float64(delay)*math.Pow(2, float64(d.RetriedAttempts)), float64(maxRetryDelay)))
	}

	now := nowMs()
	due := now + delay.Milliseconds()
	next := *d
	next.DelayUntil = due
	next.LockUntil = now
	next.RetryCount = d.RetryCount - 1
	next.RetriedAttempts = d.RetriedAttempts + 1
	next.Status = Delayed
	m.mu.Lock()
	logs := append([]Log{}, d.Logs...)
	m.mu.Unlock()
	next.Logs = append(logs, Log{
		Message:   fmt.Sprintf("retrying — attempt %d, delay %dms", d.RetriedAttempts+1, delay.Milliseconds()),
		Timestamp: now,
	})
	next.Logs = trimLogs(next.Logs, p.maxLogs)

	body, err := json.Marshal(&next)
	if err != nil {
		return err
	}
	// The delayed record first, so the claim that follows the ZADD finds it.
	if err := setState(p.base, p.db, &p.reg, p.ttl, stateKey(m.queue, m.id, Delayed), string(body)); err != nil {
		return err
	}
	if err := p.store.enqueue(p.base, m.queue, m.id, float64(due)); err != nil {
		return err
	}
	return mc.ack()
}

func trimLogs(logs []Log, max int) []Log {
	if max <= 0 || len(logs) <= max {
		return logs
	}
	return logs[len(logs)-max:]
}

// consumer is the poll loop: claim from every queue, dispatch up to the
// concurrency limit, sleep when there is nothing.
type consumer struct {
	store        queueStore
	queues       []string
	handler      messageHandler
	pollInterval time.Duration
	claimCount   int
	slots        chan struct{}
	log          *slog.Logger
	base         context.Context

	mu     sync.Mutex
	cancel context.CancelFunc
	active sync.WaitGroup

	// last is the turn of the message dispatched most recently; only the loop
	// touches it. See message.awaitTurn.
	last chan struct{}

	// held is the queues last seen paused, and when each is next looked at.
	// waits is the queues with a job waiting on a handler that has no slot.
	hmu   sync.Mutex
	held  map[string]time.Time
	waits map[string]*waitingQueue

	// wake ends the idle sleep early: a slot came free and a job is waiting
	// for it.
	wake chan struct{}
}

// A paused queue is discovered, not asked about: the pause flag rides in the
// round trip every job already makes for its own record, so an unpaused queue
// pays nothing for the feature. The price is that the flag is only seen after
// a claim — and a job put back because its queue is paused is due again at
// once. Left alone, the loop would claim it, put it back and claim it again as
// fast as Redis answers.
//
// So the first job that finds its queue paused holds the queue for one poll
// interval, and when that passes the consumer claims a single job to look
// again. A paused queue costs four round trips per interval, whatever is
// waiting in it; a running one costs what it always did.
func (c *consumer) hold(queue string) {
	c.hmu.Lock()
	c.held[queue] = time.Now().Add(c.pollInterval)
	c.hmu.Unlock()
}

// release is every job that got past the pause check: the queue is running.
func (c *consumer) release(queue string) {
	c.hmu.Lock()
	delete(c.held, queue)
	c.hmu.Unlock()
}

// claimSize is how many jobs to claim from queue now. Paused: none while it
// is held, one to probe when the hold has run out. Jobs waiting on a full
// handler: one per slot that has come free, and narrow says so. Otherwise
// the full count.
func (c *consumer) claimSize(queue string) (n int, narrow bool) {
	c.hmu.Lock()
	defer c.hmu.Unlock()
	if until, held := c.held[queue]; held {
		if time.Now().Before(until) {
			return 0, false
		}
		return 1, false
	}
	w := c.waits[queue]
	if w == nil {
		return c.claimCount, false
	}
	if !time.Now().Before(w.until) {
		// The full claim. If the handler is still full, the first job to find
		// that out starts the next interval.
		delete(c.waits, queue)
		return c.claimCount, false
	}
	if !w.open {
		return 0, true
	}
	for _, l := range w.handlers {
		n += l.free()
	}
	return min(n, c.claimCount), true
}

// settled is a claim for freed slots that found nothing due: whatever was
// waiting is not waiting any more, and the queue goes back to full claims.
func (c *consumer) settled(queue string) {
	c.hmu.Lock()
	delete(c.waits, queue)
	c.hmu.Unlock()
}

// A full handler is discovered the way a paused queue is — by claiming a job
// that turns out not to be runnable — and has the same failure: the job goes
// back due at once, and the loop claims it and puts it back for as long as
// the handler stays full. Counted by a Redis server, ten 200ms jobs behind a
// limit of 2 on a 250ms poll were 30,751 commands, and 197 on a Hound of
// their own with two workers.
//
// A job that waits is on the queue like any other, at the score it was
// emitted with, where a restart or another worker finds it. Nothing about it
// is kept here. What changes is when this process asks again:
//
//   - not at all while the handler is full;
//   - when one of its slots comes free, for as many jobs as there are slots,
//     so a freed slot is taken as promptly as the loop took it;
//   - in full once a poll interval, for the jobs on the same queue that some
//     other handler could run, which waited that long on an idle queue too.
//
// The same ten jobs are 395 commands, in 1.21s where they took 1.31s. What
// is left over the 197 is the full claim: a job still waiting when it comes
// round is read and put back, two round trips. A hundred 20ms jobs were
// 75,533 commands and are 4,400. On the default 3s poll the ten took 9.6s and
// take 4.0s, which is what a Hound of their own takes: three of those seconds
// are the idle poll that found them.
type waitingQueue struct {
	// until is when the queue is next claimed from in full.
	until time.Time
	// open is whether a slot has come free since a job last found none.
	// Without it, two handlers on one queue could bring the loop back: one
	// with a free slot and nothing due, one full with its job at the head.
	open bool
	// handlers are the ones jobs here are waiting on.
	handlers []limiter
}

// wait is a job that found its handler full and has been put back.
func (c *consumer) wait(queue string, l limiter) {
	c.hmu.Lock()
	w := c.waits[queue]
	if w == nil {
		w = &waitingQueue{until: time.Now().Add(c.pollInterval)}
		c.waits[queue] = w
	}
	if !slices.Contains(w.handlers, l) {
		w.handlers = append(w.handlers, l)
	}
	// A slot may have come free while this job was on its way back, and
	// freed, finding nothing waiting yet, said nothing.
	w.open = l.free() > 0
	open := w.open
	c.hmu.Unlock()
	if open {
		c.nudge()
	}
}

// freed is a slot coming free on a handler of queue.
func (c *consumer) freed(queue string) {
	c.hmu.Lock()
	w := c.waits[queue]
	if w != nil {
		w.open = true
	}
	c.hmu.Unlock()
	if w != nil {
		c.nudge()
	}
}

func (c *consumer) nudge() {
	select {
	case c.wake <- struct{}{}:
	default: // one is already on its way
	}
}

// idle is how long the loop sleeps when it found nothing: the poll interval,
// or less when a queue with jobs waiting on a handler is due its full claim
// sooner. That is what makes "once a poll interval" a promise rather than
// "once or twice".
func (c *consumer) idle() time.Duration {
	d := c.pollInterval
	c.hmu.Lock()
	for _, w := range c.waits {
		d = min(d, time.Until(w.until))
	}
	c.hmu.Unlock()
	return max(d, time.Millisecond)
}

func newConsumer(base context.Context, o Options, queues []string, handler messageHandler, log *slog.Logger) *consumer {
	// Lower number first; a queue with no priority goes last, in the order it
	// was registered. Stable, so two unlisted queues keep that order.
	sorted := append([]string(nil), queues...)
	rank := func(q string) int {
		if p, ok := o.QueuePriority[q]; ok {
			return p
		}
		return math.MaxInt
	}
	sort.SliceStable(sorted, func(i, j int) bool { return rank(sorted[i]) < rank(sorted[j]) })

	return &consumer{
		store: queueStore{o.DB}, queues: sorted, handler: handler,
		pollInterval: o.PollInterval, claimCount: o.ClaimCount,
		slots: make(chan struct{}, o.Concurrency), log: log, base: base,
		held: map[string]time.Time{}, waits: map[string]*waitingQueue{},
		wake: make(chan struct{}, 1),
	}
}

func (c *consumer) start() {
	ctx, cancel := context.WithCancel(context.Background())
	c.mu.Lock()
	c.cancel = cancel
	c.mu.Unlock()
	go c.loop(ctx)
}

// stop ends the loop. It does not interrupt a handler that is already
// running; waitForActive is how a caller waits for those.
func (c *consumer) stop() {
	c.mu.Lock()
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	c.mu.Unlock()
}

func (c *consumer) waitForActive() { c.active.Wait() }

func (c *consumer) loop(ctx context.Context) {
	for ctx.Err() == nil {
		var messages []*message
		narrow := false
		for _, q := range c.queues {
			messages = append(messages, c.claimFrom(q)...)
		}
		if len(messages) == 0 {
			// Wakes on stop, so shutting down does not wait out the interval,
			// and on a handler's slot coming free with a job waiting for it.
			select {
			case <-ctx.Done():
			case <-c.wake:
			case <-time.After(c.idle()):
			}
			continue
		}

		// Higher priority first within the batch. The queue order above
		// decided which queue was claimed from first; this decides what runs
		// first out of everything that was claimed.
		sort.SliceStable(messages, func(i, j int) bool {
			return messages[i].data.Priority > messages[j].data.Priority
		})

		for _, m := range messages {
			// What is left of the batch stays in the processing set when the
			// loop stops, and the Reaper returns it to the queue. Claimed but
			// never started is exactly the crash the Reaper exists for.
			select {
			case <-ctx.Done():
				return
			case c.slots <- struct{}{}:
			}
			m.before, m.turn = c.last, make(chan struct{})
			c.last = m.turn
			c.active.Add(1)
			go c.run(m)
			narrow = narrow || m.narrow
		}
		if narrow {
			// Claimed for a freed slot. Until these have taken it the handler
			// still counts it free, and the next claim would bring a job for
			// a slot that is already spoken for. Turns are taken in order, so
			// the last one's is all of them: about one round trip.
			select {
			case <-ctx.Done():
				return
			case <-c.last:
			}
		}
	}
}

// run processes one claimed message on its own goroutine and gives its slot
// back.
func (c *consumer) run(m *message) {
	defer func() { m.takeTurn(); <-c.slots; c.active.Done() }()
	if err := c.process(m); err != nil {
		c.log.Error("jobs: message failed", slog.String("id", m.id), slog.Any("err", err))
	}
}

func (c *consumer) claimFrom(queue string) []*message {
	count, narrow := c.claimSize(queue)
	if count == 0 {
		return nil
	}
	ids, err := c.store.claim(c.base, queue, count)
	if err != nil {
		c.log.Error("jobs: claim failed", slog.String("queue", queue), slog.Any("err", err))
		return nil
	}
	if len(ids) == 0 {
		if narrow {
			c.settled(queue)
		}
		return nil
	}
	records, err := c.store.jobData(c.base, queue, ids)
	if err != nil {
		c.log.Error("jobs: claim failed", slog.String("queue", queue), slog.Any("err", err))
		return nil
	}

	messages := make([]*message, 0, len(ids))
	for _, id := range ids {
		raw, ok := records[id]
		if !ok {
			// No record: the job was deleted while queued. Drop the entry
			// rather than cycle it through claim and reap forever.
			_ = c.store.ack(c.base, queue, id)
			continue
		}
		var d Data
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			c.log.Error("jobs: unreadable job record", slog.String("id", id), slog.Any("err", err))
			_ = c.store.ack(c.base, queue, id)
			continue
		}
		messages = append(messages, &message{id: id, queue: queue, data: &d, narrow: narrow})
	}
	return messages
}

func (c *consumer) process(m *message) (err error) {
	defer func() {
		// A handler that panics would take the whole worker with it. It is a
		// failed job, and is retried like one.
		if r := recover(); r != nil {
			err = fmt.Errorf("jobs: panic in %s: %v", m.id, r)
		}
	}()
	held := false
	err = c.handler(m, &messageCtx{
		ack:   func() error { return c.store.ack(c.base, m.queue, m.id) },
		nack:  func() error { return c.store.ack(c.base, m.queue, m.id) },
		hold:  func() { held = true; c.hold(m.queue) },
		full:  func(l limiter) { c.wait(m.queue, l) },
		freed: func() { c.freed(m.queue) },
	})
	if !held {
		c.release(m.queue)
	}
	return err
}

// reaper takes back jobs whose worker died. A job is stalled when it has sat
// in the processing set longer than the visibility timeout without being
// acked; the reaper returns it to the queue, and counts how many times it has
// had to. Past maxReclaims the job is failed instead — one that kills its
// worker on every attempt must not be handed to the next worker forever.
type reaper struct {
	db          Storage
	store       queueStore
	queues      []string
	visibility  time.Duration
	interval    time.Duration
	maxReclaims int
	ttl         time.Duration
	broker      *Broker
	log         *slog.Logger
	base        context.Context

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

func newReaper(base context.Context, o Options, queues []string, log *slog.Logger) *reaper {
	// Half the visibility timeout, so a stalled job waits at most one and a
	// half of them — but never more often than every five seconds.
	interval := o.VisibilityTimeout / 2
	if interval < 5*time.Second {
		interval = 5 * time.Second
	}
	return &reaper{
		db: o.DB, store: queueStore{o.DB}, queues: queues,
		visibility: o.VisibilityTimeout, interval: interval, maxReclaims: o.MaxReclaims,
		ttl: o.JobStateTTL, broker: o.Broker, log: log, base: base,
	}
}

// start sweeps once immediately — whatever stalled before this process came
// up is the first thing it recovers — and then on the interval.
func (r *reaper) start() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.mu.Lock()
	r.cancel, r.done = cancel, done
	r.mu.Unlock()
	go func() {
		defer close(done)
		// The goroutine may first be scheduled after stop has been called;
		// hound's first sweep is issued inside start, so it cannot be.
		if ctx.Err() != nil {
			return
		}
		r.sweep()
		t := time.NewTicker(r.interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				r.sweep()
			}
		}
	}()
}

// stop returns once no sweep is running and none will start: a job that
// stalls after it is the next process's to recover, not this one's.
func (r *reaper) stop() {
	r.mu.Lock()
	cancel, done := r.cancel, r.done
	r.cancel, r.done = nil, nil
	r.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

func (r *reaper) sweep() {
	for _, queue := range r.queues {
		if err := r.sweepQueue(queue); err != nil {
			r.log.Error("jobs: reaper", slog.String("queue", queue), slog.Any("err", err))
		}
	}
}

func (r *reaper) sweepQueue(queue string) error {
	if err := r.trimIndexes(queue); err != nil {
		return err
	}
	stalled, err := r.store.stalled(r.base, queue, r.visibility)
	if err != nil || len(stalled) == 0 {
		return err
	}
	r.log.Debug("jobs: reclaiming stalled jobs", slog.String("queue", queue), slog.Int("count", len(stalled)))
	for _, id := range stalled {
		if err := r.reclaimOrFail(queue, id); err != nil {
			return err
		}
	}
	return nil
}

func (r *reaper) reclaimOrFail(queue, id string) error {
	// :processing for a job that died mid-handler; :waiting or :delayed for
	// one that died between the claim and the first state transition.
	key, raw := "", ""
	for _, status := range activeStatuses {
		k := stateKey(queue, id, status)
		v, ok, err := r.db.Get(r.base, k)
		if err != nil {
			return err
		}
		if ok && v != "" {
			key, raw = k, v
			break
		}
	}
	if raw == "" {
		// An entry with no record behind it — deleted, or expired. Drop it.
		return r.store.ack(r.base, queue, id)
	}

	// A map, not Data: the record goes back with every field it came with,
	// including ones this version of the struct has never heard of.
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return r.store.ack(r.base, queue, id)
	}
	reclaims := 1
	if n, ok := payload["reclaims"].(float64); ok {
		reclaims = int(n) + 1
	}

	if reclaims > r.maxReclaims {
		msg := fmt.Sprintf("[hound] Reaper: reclaimed %d times without completing — "+
			"possible poison job, or visibilityTimeoutMs is below the handler's real duration", r.maxReclaims)
		now := nowMs()
		errs, _ := payload["errors"].([]any)
		payload["status"] = string(Failed)
		payload["timestamp"] = now
		payload["errors"] = append(append([]any{}, errs...), map[string]any{"message": msg, "timestamp": now})
		body, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		if err := r.setKey(stateKey(queue, id, Failed)+":"+execID(), string(body)); err != nil {
			return err
		}
		pipe := r.db.Pipeline()
		pipe.Del(key)
		if idx := indexKeyForState(key); idx != "" {
			pipe.ZRem(idx, key)
		}
		if _, err := pipe.Exec(r.base); err != nil {
			return err
		}
		if err := r.store.ack(r.base, queue, id); err != nil {
			return err
		}
		if r.broker != nil {
			r.broker.Publish(JobFinishedChannel, Finished{JobID: id, Queue: queue, Status: Failed, Error: msg})
		}
		r.log.Debug("jobs: reaper failed a job at maxReclaims", slog.String("id", id))
		return nil
	}

	payload["reclaims"] = reclaims
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if err := r.setKey(key, string(body)); err != nil {
		return err
	}
	return r.store.requeue(r.base, queue, id, float64(nowMs()))
}

func (r *reaper) setKey(key, value string) error {
	pipe := r.db.Pipeline()
	stageSet(pipe, r.ttl, key, value)
	if idx := indexKeyForState(key); idx != "" {
		pipe.ZAdd(idx, float64(nowMs()), key)
	}
	_, err := pipe.Exec(r.base)
	return err
}

// trimIndexes drops index entries older than the state TTL. A state record
// expires; the sorted-set member that points at it does not, so without this
// the counts and listings of a TTL'd deployment drift upward forever.
func (r *reaper) trimIndexes(queue string) error {
	if r.ttl < time.Second {
		return nil
	}
	cutoff := fmtInt(nowMs() - (r.ttl / time.Second * time.Second).Milliseconds())
	for _, status := range allStatuses {
		if _, err := r.db.ZRemRangeByScore(r.base, indexKey(queue, status), "0", cutoff); err != nil {
			return err
		}
	}
	return nil
}
