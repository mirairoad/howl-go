package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mirairoad/howl-go/core/observe"
)

// Handler runs one job. Returning an error fails the job, and the job's retry
// budget decides whether it runs again.
type Handler func(c *Ctx) error

// Middleware wraps every handler on every queue — for what is true of all of
// them: timing, tracing, a log line. Call next to continue; return an error to
// fail the job.
//
// Returning nil without calling next skips the handler and the job is still
// recorded as completed, because nothing failed. Return an error if failing it
// is what you mean.
type Middleware func(c *Ctx, next func() error) error

// HandlerOptions are the options of On and of a Spec.
type HandlerOptions struct {
	// Queue the handler listens on. Default "default". An event belongs to
	// exactly one queue.
	Queue string
	// Repeat makes this a cron: the job schedules itself on Start and again
	// after every run.
	Repeat *Repeat
	// Attempts is the retry budget of the cron job this registers. A job
	// emitted by hand carries its own in EmitOptions.
	Attempts int
	// Debounce drops a job whose id was processed inside this window. It is
	// rounded up to whole seconds and kept in this process's memory, so two
	// workers do not share it.
	Debounce time.Duration
	// Concurrency caps how many of this handler run at once, below the
	// Hound's own limit — for the heavy job that should not take every slot.
	// A job that finds the cap full waits on the queue, where a restart or
	// another worker finds it, and is claimed again when a slot comes free.
	Concurrency int
	// Timeout fails the job when the handler (and the middleware around it)
	// has not returned in time. The handler's Context is cancelled at that
	// moment, so work that honours its context stops; work that does not
	// keeps running in the background with nothing waiting for it. It bounds
	// the job's lifecycle — it cannot kill a goroutine.
	Timeout time.Duration
}

// Definition is a handler and where it is registered, with its payload type
// erased so a slice can hold jobs of different shapes. Define produces one.
type Definition struct {
	Event   string
	Handler Handler
	Options HandlerOptions
}

type registered struct {
	event, queue string
	fn           Handler
	debounce     *debouncer
	limit        int
	active       atomic.Int64
	timeout      time.Duration
}

// free is how many more of this handler's jobs could start now. The count is
// taken by adding one and looking, so for a moment it reads one too many;
// never below zero is all a caller needs.
func (r *registered) free() int { return max(0, r.limit-int(r.active.Load())) }

type cronJob struct {
	event, queue string
	repeat       Repeat
	attempts     int
}

type waiter struct{ done chan error }

type counter struct{ completed, failed int64 }

// Hound is the job runtime: it registers handlers, emits jobs, and runs the
// workers that process them. One per process is the usual shape.
type Hound struct {
	o     Options
	db    Storage
	store queueStore
	log   *slog.Logger
	// base is the context every storage call is made with. It is never
	// cancelled by Stop: a handler that is finishing while the workers shut
	// down still has to record how it ended.
	base context.Context
	reg  registry
	// emitSeq orders jobs emitted in the same millisecond, as far as a score
	// can hold it (see buildPayload). It is taken synchronously inside Emit,
	// so where a burst of fire-and-forget emits lands in the queue does not
	// depend on the order their writes complete in.
	emitSeq    atomic.Uint64
	instanceID string
	startedAt  time.Time

	mu         sync.RWMutex
	handlers   map[string]*registered
	order      []string // handler keys in registration order
	queues     []string
	cron       []cronJob
	middleware []Middleware
	proc       *processor
	reap       *reaper
	started    bool
	server     *http.Server
	unhook     func()

	lmu         sync.Mutex
	listeners   map[uint64]func(Finished)
	nextID      uint64
	waiters     map[string]map[*waiter]struct{}
	counters    map[string]*counter
	brokerUnsub func()
}

// New creates a Hound. Nothing runs until Start; a process that only emits —
// a web server handing work to a separate worker — never calls it.
func New(o Options) *Hound {
	if o.DB == nil {
		panic("jobs: Options.DB is required — jobs.NewRedis(url) or jobs.NewMemory()")
	}
	if o.Concurrency <= 0 {
		o.Concurrency = 1
	}
	if o.PollInterval <= 0 {
		o.PollInterval = 3 * time.Second
	}
	if o.VisibilityTimeout <= 0 {
		o.VisibilityTimeout = 30 * time.Second
	}
	if o.MaxReclaims <= 0 {
		o.MaxReclaims = 5
	}
	if o.ClaimCount <= 0 {
		o.ClaimCount = 200
	}
	if o.Log == nil {
		o.Log = slog.New(defaultLog{})
	}
	if o.Context == nil {
		o.Context = context.Background()
	}
	var id [16]byte
	_, _ = rand.Read(id[:])

	h := &Hound{
		o: o, db: o.DB, store: queueStore{o.DB}, log: o.Log,
		base: context.WithoutCancel(o.Context), instanceID: hex.EncodeToString(id[:]),
		startedAt: time.Now(),
		handlers:  map[string]*registered{}, listeners: map[uint64]func(Finished){},
		waiters: map[string]map[*waiter]struct{}{}, counters: map[string]*counter{},
	}
	// Subscribed here rather than in Start, so a gateway-only process that
	// never runs a worker still hears about jobs the workers finished.
	h.ensureBrokerSubscription()
	return h
}

// defaultLog is slog.Default() looked up per record rather than once. A Hound
// is usually a package-level value — it has to exist before the handlers that
// emit through it — so New runs before main has called slog.SetDefault, and a
// logger captured there is the one the program started with. That one writes
// through the log package, which SetDefault then points back at the new
// handler: every job error arrived as an INFO line whose message began
// "ERROR jobs: claim failed".
type defaultLog struct{}

func (defaultLog) Enabled(ctx context.Context, l slog.Level) bool {
	return slog.Default().Enabled(ctx, l)
}

func (defaultLog) Handle(ctx context.Context, r slog.Record) error {
	return slog.Default().Handler().Handle(ctx, r)
}

func (defaultLog) WithAttrs(a []slog.Attr) slog.Handler { return slog.Default().Handler().WithAttrs(a) }
func (defaultLog) WithGroup(name string) slog.Handler {
	return slog.Default().Handler().WithGroup(name)
}

// DB is the storage the Hound was created with — what NewManagement and
// NewBroker are built over when they are built next to it.
func (h *Hound) DB() Storage { return h.db }

// ─── Registration ───────────────────────────────────────────────────────────

// On registers a handler for an event. It panics on a wiring mistake — an
// empty event, a nil handler, an event already registered on another queue, a
// cron pattern that does not parse — because every one of those is a job that
// would otherwise sit in a queue forever with nothing to say why.
func (h *Hound) On(event string, fn Handler, opts ...HandlerOptions) *Hound {
	var o HandlerOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	return h.Register(Definition{Event: event, Handler: fn, Options: o})
}

// Register registers definitions — what Define returns, and what the table
// fsjobs generates is made of:
//
//	h.Register(jobs.FsJobs()...)
func (h *Hound) Register(defs ...Definition) *Hound {
	for _, d := range defs {
		h.register(d)
	}
	return h
}

func (h *Hound) register(d Definition) {
	if d.Event == "" {
		panic("jobs: event is required")
	}
	if d.Handler == nil {
		panic("jobs: " + d.Event + " has no handler")
	}
	o := d.Options
	queue := o.Queue
	if queue == "" {
		queue = "default"
	}
	key := queue + ":" + d.Event

	if o.Repeat != nil && o.Repeat.CatchUp != nil && o.Repeat.Pattern == "" {
		panic(fmt.Sprintf("[hound] '%s': repeat.catchUp is only valid for cron jobs. "+
			"Set repeat.pattern, or remove catchUp — non-cron jobs are always recovered by the Reaper.", d.Event))
	}
	if p := o.Repeat.pattern(); p != "" {
		if _, err := ParseCron(p); err != nil {
			panic(fmt.Sprintf("jobs: %s: cron pattern %q: %v", d.Event, p, err))
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	// One queue per event. The job id is derived from the event, and Emit
	// finds the queue from the event, so the same name on two queues would
	// make both ambiguous.
	for _, k := range h.order {
		r := h.handlers[k]
		if r.event == d.Event && k != key {
			panic(fmt.Sprintf("[hound] Duplicate event name '%s': already registered on queue '%s'. "+
				"Event names must be unique across all queues.", d.Event, r.queue))
		}
	}

	r := &registered{event: d.Event, queue: queue, fn: d.Handler, timeout: o.Timeout}
	if o.Concurrency > 0 {
		r.limit = o.Concurrency
	}
	if o.Debounce > 0 {
		r.debounce = newDebouncer(time.Duration(math.Ceil(o.Debounce.Seconds())) * time.Second)
	}
	if _, exists := h.handlers[key]; !exists {
		h.order = append(h.order, key)
	}
	h.handlers[key] = r
	h.addQueue(queue)

	if p := o.Repeat.pattern(); p != "" {
		job := cronJob{event: d.Event, queue: queue, repeat: *o.Repeat, attempts: o.Attempts}
		replaced := false
		for i := range h.cron {
			if h.cron[i].event == d.Event && h.cron[i].queue == queue {
				h.cron[i], replaced = job, true
			}
		}
		if !replaced {
			h.cron = append(h.cron, job)
		}
	}
}

// Registration is one registered handler as Registered reports it: what a
// dashboard needs to offer the job and say when a cron runs next.
type Registration struct {
	Event string `json:"event"`
	Queue string `json:"queue"`
	// Cron is the pattern of a job that schedules itself; empty for a job
	// that runs when something emits it.
	Cron        string `json:"cron,omitempty"`
	Attempts    int    `json:"attempts,omitempty"`
	Concurrency int    `json:"concurrency,omitempty"`
	TimeoutMs   int64  `json:"timeoutMs,omitempty"`
	DebounceMs  int64  `json:"debounceMs,omitempty"`
}

// Registered lists the handlers in registration order. It reads this
// process's table and nothing else: no round trip.
func (h *Hound) Registered() []Registration {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]Registration, 0, len(h.order))
	for _, key := range h.order {
		r := h.handlers[key]
		reg := Registration{Event: r.event, Queue: r.queue, Concurrency: r.limit, TimeoutMs: r.timeout.Milliseconds()}
		if r.debounce != nil {
			reg.DebounceMs = r.debounce.window.Milliseconds()
		}
		for _, c := range h.cron {
			if c.event == r.event && c.queue == r.queue {
				reg.Cron, reg.Attempts = c.repeat.Pattern, c.attempts
			}
		}
		out = append(out, reg)
	}
	return out
}

func (h *Hound) addQueue(queue string) {
	for _, q := range h.queues {
		if q == queue {
			return
		}
	}
	h.queues = append(h.queues, queue)
}

// Use adds a middleware. Middleware runs in the order it was added.
func (h *Hound) Use(fn Middleware) *Hound {
	h.mu.Lock()
	h.middleware = append(h.middleware, fn)
	h.mu.Unlock()
	return h
}

// resolveQueue is the queue an event's handler was registered on.
func (h *Hound) resolveQueue(event string) string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, k := range h.order {
		if r := h.handlers[k]; r.event == event {
			return r.queue
		}
	}
	return ""
}

// ─── Emission ───────────────────────────────────────────────────────────────

type payload struct {
	jobID, queue, stateKey, body string
	score                        float64
}

func (h *Hound) buildPayload(carried, event string, data any, opts EmitOptions) (payload, error) {
	if event == "" {
		return payload{}, errors.New("event is required")
	}
	if opts.Repeat != nil && opts.Repeat.CatchUp != nil && opts.Repeat.Pattern == "" {
		return payload{}, fmt.Errorf("[hound] emit('%s'): repeat.catchUp is only valid for cron jobs. "+
			"Set repeat.pattern, or remove catchUp — non-cron jobs are always recovered by the Reaper.", event)
	}
	queue := opts.Queue
	if queue == "" {
		queue = h.resolveQueue(event)
	}
	if queue == "" {
		queue = "default"
	}
	raw := rawJSON(data)
	jobID := opts.ID
	if jobID == "" {
		jobID = JobID(event, raw)
	}

	now := time.Now()
	pattern := opts.Repeat.pattern()
	delayUntil := now.UnixMilli()
	switch {
	case !opts.Delay.IsZero():
		delayUntil = opts.Delay.UnixMilli()
	case pattern != "":
		next, err := nextCron(pattern, now)
		if err != nil {
			return payload{}, err
		}
		delayUntil = next
	}

	retries := opts.RetryCount
	if retries == 0 {
		retries = opts.Attempts
	}
	retryDelay := opts.RetryDelay
	if retryDelay <= 0 {
		retryDelay = time.Second
	}
	backoff := opts.RetryBackoff
	if backoff == "" {
		backoff = Fixed
	}
	stored := opts
	stored.Timeout = 0 // EmitAndWait's, not the job's

	d := Data{
		ID:           jobID,
		State:        State{Name: event, Queue: queue, Data: raw, Options: stored},
		Status:       Waiting,
		DelayUntil:   delayUntil,
		LockUntil:    now.UnixMilli(),
		Priority:     opts.Priority,
		RetryCount:   retries,
		RetryDelayMs: retryDelay.Milliseconds(),
		RetryBackoff: backoff,
		Logs:         []Log{{Message: "Added to the queue", Timestamp: now.UnixMilli()}},
		Errors:       []JobError{},
		Timestamp:    now.UnixMilli(),
		Traceparent:  carried,
	}
	if pattern != "" {
		d.Status, d.RepeatCount = Delayed, 1
	}
	body, err := json.Marshal(&d)
	if err != nil {
		return payload{}, err
	}

	// Due time, less the priority so a higher one sorts earlier, plus a
	// fraction of a millisecond that grows with each emit, so a burst queues
	// in roughly the order it was emitted. Roughly: the step is hound's
	// 0.0001, and a float64 holding today's epoch milliseconds resolves
	// 0.00024, so ten consecutive emits land on five scores, and Redis orders
	// a tie by member — the job id, which is a hash. Kept as hound computes
	// it: the score is on the wire, and both kinds of worker have to agree
	// about the order of a queue they share. What is exact is the priority.
	seq := h.emitSeq.Add(1) - 1
	score := float64(delayUntil) - float64(opts.Priority) + float64(seq%10_000)*0.0001

	return payload{jobID: jobID, queue: queue, stateKey: stateKey(queue, jobID, d.Status), body: string(body), score: score}, nil
}

func first(opts []EmitOptions) EmitOptions {
	if len(opts) > 0 {
		return opts[0]
	}
	return EmitOptions{}
}

// Emit enqueues a job and returns its id at once; the two writes happen
// behind it. A failed write is logged, not returned — use EmitAsync when the
// caller has to know the job landed.
//
// It panics on an argument no job could be built from: an empty event,
// catchUp without a pattern, a cron pattern that does not parse.
func (h *Hound) Emit(event string, data any, opts ...EmitOptions) string {
	return h.emit("", event, data, first(opts))
}

// emit is Emit with the trace to continue, which the public one has no
// context to take from: a job emitted inside a handler carries the handler's.
func (h *Hound) emit(carried, event string, data any, o EmitOptions) string {
	p, err := h.buildPayload(carried, event, data, o)
	if err != nil {
		panic(err)
	}
	go func() {
		if err := h.write(h.base, p); err != nil {
			h.log.Error("jobs: emit failed", slog.String("event", event), slog.Any("err", err))
		}
	}()
	return p.jobID
}

// EmitAsync enqueues a job and returns once it is written: the state record
// and its index entry in one round trip, the queue entry in a second.
func (h *Hound) EmitAsync(ctx context.Context, event string, data any, opts ...EmitOptions) (string, error) {
	return h.emitAsync(ctx, observe.Inject(ctx), event, data, first(opts))
}

func (h *Hound) emitAsync(ctx context.Context, carried, event string, data any, o EmitOptions) (string, error) {
	p, err := h.buildPayload(carried, event, data, o)
	if err != nil {
		return "", err
	}
	if err := h.write(ctx, p); err != nil {
		return "", err
	}
	return p.jobID, nil
}

func (h *Hound) write(ctx context.Context, p payload) error {
	if err := h.setJobState(ctx, p.stateKey, p.body); err != nil {
		return err
	}
	return h.store.enqueue(ctx, p.queue, p.jobID, p.score)
}

// EmitAndWait emits a job and blocks until it reaches a terminal state. It
// returns the id on completion, the job's error on failure, and a
// *TimeoutError when the wait runs out — which is not the job failing: it may
// still be queued or running.
//
// Without Options.Broker it only sees jobs this process ran.
func (h *Hound) EmitAndWait(ctx context.Context, event string, data any, opts ...EmitOptions) (string, error) {
	return h.emitAndWait(ctx, observe.Inject(ctx), event, data, first(opts))
}

func (h *Hound) emitAndWait(ctx context.Context, carried, event string, data any, o EmitOptions) (string, error) {
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	o.Timeout = 0
	if o.ID == "" {
		o.ID = JobID(event, rawJSON(data))
	}
	jobID := o.ID

	// Registered before the emit, so a job that finishes faster than this
	// function gets to the select is not missed.
	w := h.addWaiter(jobID)
	defer h.removeWaiter(jobID, w)

	go func() {
		// An enqueue that fails ends the wait now rather than at the timeout.
		if _, err := h.emitAsync(ctx, carried, event, data, o); err != nil {
			select {
			case w.done <- err:
			default:
			}
		}
	}()

	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case err := <-w.done:
		if err != nil {
			return jobID, err
		}
		return jobID, nil
	case <-t.C:
		return jobID, &TimeoutError{Message: fmt.Sprintf("Job %s timed out after %dms", jobID, timeout.Milliseconds())}
	case <-ctx.Done():
		return jobID, ctx.Err()
	}
}

// A set per job id, not one waiter: ids are deterministic, so two concurrent
// EmitAndWait calls with the same event and payload wait on the same job, and
// both must be answered.
func (h *Hound) addWaiter(jobID string) *waiter {
	w := &waiter{done: make(chan error, 1)}
	h.lmu.Lock()
	set := h.waiters[jobID]
	if set == nil {
		set = map[*waiter]struct{}{}
		h.waiters[jobID] = set
	}
	set[w] = struct{}{}
	h.lmu.Unlock()
	return w
}

func (h *Hound) removeWaiter(jobID string, w *waiter) {
	h.lmu.Lock()
	if set := h.waiters[jobID]; set != nil {
		delete(set, w)
		if len(set) == 0 {
			delete(h.waiters, jobID)
		}
	}
	h.lmu.Unlock()
}

// EmitBatch enqueues many jobs in atomic chunks. Each chunk is one MULTI/EXEC
// — every job in it lands or none does — so on an error nothing from the
// failed chunk was enqueued, everything from the chunks before it was, and
// retrying the whole call is safe because the ids are deterministic.
//
// The chunk size is Options.ClaimCount (200): ten thousand jobs are fifty
// transactions rather than one that holds Redis, which is single-threaded,
// away from every other client for as long as it takes.
func (h *Hound) EmitBatch(ctx context.Context, entries []BatchEntry) ([]string, error) {
	return h.emitBatch(ctx, observe.Inject(ctx), entries)
}

func (h *Hound) emitBatch(ctx context.Context, carried string, entries []BatchEntry) ([]string, error) {
	ids := make([]string, 0, len(entries))
	for i := 0; i < len(entries); i += h.o.ClaimCount {
		chunk := entries[i:min(i+h.o.ClaimCount, len(entries))]
		payloads := make([]payload, 0, len(chunk))
		for _, e := range chunk {
			p, err := h.buildPayload(carried, e.Event, e.Data, e.Options)
			if err != nil {
				return nil, err
			}
			payloads = append(payloads, p)
		}

		tx := h.db.Multi()
		for _, p := range payloads {
			stageSet(tx, h.o.JobStateTTL, p.stateKey, p.body)
			h.reg.stageIndex(tx, p.stateKey)
		}
		for _, p := range payloads {
			tx.ZAdd(qKey(p.queue), p.score, p.jobID)
		}
		res, err := tx.Exec(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range res {
			if r.Err != nil {
				return nil, r.Err
			}
		}
		for _, p := range payloads {
			ids = append(ids, p.jobID)
		}
	}
	return ids, nil
}

// EnqueueJob puts an existing job record back on its queue as it is. Emit
// would rebuild the record, and for a cron that means losing the repeat
// metadata that makes it one — which is why promoting a job uses this.
func (h *Hound) EnqueueJob(ctx context.Context, queue string, record map[string]any) error {
	id, _ := record["id"].(string)
	due := float64(nowMs())
	if v, ok := record["delayUntil"].(float64); ok {
		due = v
	}
	priority, _ := record["priority"].(float64)
	return h.store.enqueue(ctx, queue, id, due-priority)
}

// ─── Job-finished events ────────────────────────────────────────────────────

// OnJobFinished calls fn for every job that reaches a terminal state — the
// ones this process ran, and with a Broker the ones every other process ran.
// It returns the function that unsubscribes.
func (h *Hound) OnJobFinished(fn func(Finished)) func() {
	h.lmu.Lock()
	h.nextID++
	id := h.nextID
	h.listeners[id] = fn
	h.lmu.Unlock()
	return func() {
		h.lmu.Lock()
		delete(h.listeners, id)
		h.lmu.Unlock()
	}
}

// notifyJobFinished is a job this process ran: count it, tell the local
// listeners, and fan it out for everyone else's.
func (h *Hound) notifyJobFinished(f Finished) {
	h.lmu.Lock()
	c := h.counters[f.Queue]
	if c == nil {
		c = &counter{}
		h.counters[f.Queue] = c
	}
	if f.Status == Completed {
		c.completed++
	} else {
		c.failed++
	}
	h.lmu.Unlock()

	h.dispatchJobFinished(f)
	if h.o.Broker != nil {
		h.o.Broker.Publish(JobFinishedChannel, brokerEvent{Finished: f, Origin: h.instanceID})
	}
}

// brokerEvent is Finished with the instance that published it, so a process
// can tell its own event coming back around from somebody else's.
type brokerEvent struct {
	Finished
	Origin string `json:"__origin,omitempty"`
}

func (h *Hound) dispatchJobFinished(f Finished) {
	h.lmu.Lock()
	fns := make([]func(Finished), 0, len(h.listeners))
	for _, fn := range h.listeners {
		fns = append(fns, fn)
	}
	set := h.waiters[f.JobID]
	delete(h.waiters, f.JobID)
	h.lmu.Unlock()

	// Listeners first: by the time EmitAndWait returns, every OnJobFinished
	// callback has seen the job — as in hound, where the waiter is resolved
	// on a later tick than the one the listeners run in.
	for _, fn := range fns {
		h.callListener(fn, f)
	}
	for w := range set {
		var err error
		if f.Status == Failed {
			msg := f.Error
			if msg == "" {
				msg = "Job failed"
			}
			err = errors.New(msg)
		}
		select {
		case w.done <- err:
		default:
		}
	}
}

// callListener keeps one listener's panic from costing the others their
// event, or the worker its job.
func (h *Hound) callListener(fn func(Finished), f Finished) {
	defer func() {
		if r := recover(); r != nil {
			h.log.Error("jobs: job-finished listener panicked", slog.Any("panic", r))
		}
	}()
	fn(f)
}

func (h *Hound) ensureBrokerSubscription() {
	if h.o.Broker == nil {
		return
	}
	h.lmu.Lock()
	defer h.lmu.Unlock()
	if h.brokerUnsub != nil {
		return
	}
	h.brokerUnsub = h.o.Broker.Subscribe(JobFinishedChannel, func(raw json.RawMessage) {
		var e brokerEvent
		if json.Unmarshal(raw, &e) != nil || e.JobID == "" || e.Queue == "" || e.Status == "" {
			return
		}
		if e.Origin == h.instanceID {
			return // our own event, already dispatched locally
		}
		h.dispatchJobFinished(e.Finished)
	})
}

// ─── Metrics ────────────────────────────────────────────────────────────────

// Metrics is a live snapshot: queue lengths read from storage, completed and
// failed counted by this process since it started.
func (h *Hound) Metrics(ctx context.Context) (Metrics, error) {
	names := map[string]bool{}
	h.mu.RLock()
	for _, q := range h.queues {
		names[q] = true
	}
	h.mu.RUnlock()
	h.lmu.Lock()
	counts := make(map[string]counter, len(h.counters))
	for q, c := range h.counters {
		names[q] = true
		counts[q] = *c
	}
	h.lmu.Unlock()

	sorted := make([]string, 0, len(names))
	for q := range names {
		sorted = append(sorted, q)
	}
	sort.Strings(sorted)

	m := Metrics{UptimeSeconds: int64(time.Since(h.startedAt) / time.Second), Queues: []QueueMetrics{}}
	for _, q := range sorted {
		length, err := h.store.queueLength(ctx, q)
		if err != nil {
			return m, err
		}
		processing, err := h.store.processingCount(ctx, q)
		if err != nil {
			return m, err
		}
		c := counts[q]
		m.Queues = append(m.Queues, QueueMetrics{Name: q, Length: length, Processing: processing, Completed: c.completed, Failed: c.failed})
		m.Totals.Completed += c.completed
		m.Totals.Failed += c.failed
	}
	return m, nil
}

// ─── State writes: each is one round trip ───────────────────────────────────

func (h *Hound) setJobState(ctx context.Context, key, value string) error {
	return setState(ctx, h.db, &h.reg, h.o.JobStateTTL, key, value)
}

// transitionState deletes the old record and writes the new one, with both
// index updates, in one pipeline. A job's status is its key, so "moving" a job
// is this and nothing else.
func (h *Hound) transitionState(ctx context.Context, delKey, setKey, value string) error {
	pipe := h.db.Pipeline()
	pipe.Del(delKey)
	stageSet(pipe, h.o.JobStateTTL, setKey, value)
	if idx := indexKeyForState(delKey); idx != "" {
		pipe.ZRem(idx, delKey)
	}
	h.reg.stageIndex(pipe, setKey)
	_, err := pipe.Exec(ctx)
	return err
}

func (h *Hound) deleteJobState(ctx context.Context, key string) error {
	pipe := h.db.Pipeline()
	pipe.Del(key)
	if idx := indexKeyForState(key); idx != "" {
		pipe.ZRem(idx, key)
	}
	_, err := pipe.Exec(ctx)
	return err
}

// ─── Start / stop ───────────────────────────────────────────────────────────

// Start schedules the crons, starts the workers and the Reaper, and returns.
// Calling it again while running is a no-op.
func (h *Hound) Start(ctx context.Context) error {
	h.mu.Lock()
	if h.started {
		h.mu.Unlock()
		return nil
	}
	old := h.proc
	crons := append([]cronJob(nil), h.cron...)
	queues := append([]string(nil), h.queues...)
	h.mu.Unlock()

	if len(queues) == 0 {
		return errors.New("jobs: At least one queue must be specified — register a handler before Start")
	}
	if old != nil {
		old.consumer.stop()
		old.consumer.waitForActive()
	}

	for _, c := range crons {
		if err := h.scheduleCron(ctx, c); err != nil {
			// Named, because this is the line a program dies on when its
			// Redis is down at boot, and "connection refused" alone does not
			// say what was connecting.
			return fmt.Errorf("jobs: start: scheduling %s: %w", c.event, err)
		}
	}

	proc := newProcessor(h.base, h.o, queues, h.handle, h.log)
	proc.consumer.start()

	// Registered here as well as on first write, so the management API can
	// list a queue nothing has been emitted to yet.
	now := float64(nowMs())
	pipe := h.db.Pipeline()
	for _, q := range queues {
		pipe.ZAdd(queueRegistryKey, now, q)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		proc.consumer.stop()
		return fmt.Errorf("jobs: start: registering queues: %w", err)
	}

	reap := newReaper(h.base, h.o, queues, h.log)
	reap.start()

	h.mu.Lock()
	if h.reap != nil {
		h.reap.stop() // Start can run twice — Benchmark does — and one sweeper is enough
	}
	h.proc, h.reap, h.started = proc, reap, true
	h.mu.Unlock()

	h.ensureBrokerSubscription()
	h.installShutdownHook()
	h.log.Debug("jobs: started", slog.String("queues", strings.Join(queues, ", ")), slog.Int("concurrency", h.o.Concurrency))
	return nil
}

// scheduleCron makes sure a cron has exactly one pending tick. Its job id is
// derived from the event alone, so every process that registers the same cron
// addresses the same job, and a restart finds the tick the last run left.
func (h *Hound) scheduleCron(ctx context.Context, c cronJob) error {
	jobID := JobID(c.event, nil)
	delayedKey := stateKey(c.queue, jobID, Delayed)
	fresh := func() error {
		_, err := h.EmitAsync(ctx, c.event, nil, EmitOptions{Queue: c.queue, Repeat: &c.repeat, Attempts: c.attempts})
		return err
	}

	raw, ok, err := h.db.Get(ctx, delayedKey)
	if err != nil {
		return err
	}
	if !ok || raw == "" {
		// Nothing pending. If it is being run right now, its own completion
		// schedules the next tick (and the Reaper recovers it if it stalls).
		_, running, err := h.db.ZScore(ctx, pKey(c.queue), jobID)
		if err != nil || running {
			return err
		}
		return fresh()
	}

	var record map[string]any
	var existing Data
	if json.Unmarshal([]byte(raw), &record) != nil || json.Unmarshal([]byte(raw), &existing) != nil {
		return fresh() // unreadable — start over
	}

	now := nowMs()
	catchUp := c.repeat.catchUp()
	if persisted := existing.State.Options.Repeat; persisted != nil && persisted.CatchUp != nil {
		catchUp = *persisted.CatchUp
	}
	due := existing.DelayUntil
	if _, has := record["delayUntil"]; !has {
		due = now
	}

	if due < now && !catchUp {
		// The tick was missed while nothing was running. Skip it: move the
		// same job to the next natural fire rather than run it late.
		next, err := nextCron(c.repeat.Pattern, time.Now())
		if err != nil {
			return err
		}
		record["delayUntil"], record["timestamp"] = next, now
		body, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if err := h.setJobState(ctx, delayedKey, string(body)); err != nil {
			return err
		}
		return h.store.enqueue(ctx, c.queue, jobID, float64(next-int64(existing.Priority)))
	}
	// Still pending (or owed, with catchUp). Re-add it in case the queue was
	// flushed while the record survived.
	return h.store.enqueue(ctx, c.queue, jobID, float64(due-int64(existing.Priority)))
}

// Listen starts the HTTP gateway on addr, with the management API when m is
// not nil. Inside a howl application, mount Gateway on the app's own mux
// instead and there is one server rather than two.
func (h *Hound) Listen(addr string, m *Management) error {
	srv := &http.Server{Addr: addr, Handler: Gateway(GatewayOptions{Hound: h, Management: m, Auth: h.o.Auth})}
	h.mu.Lock()
	old := h.server
	h.server = srv
	h.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	err := srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Stop stops the workers and the Reaper and waits up to two seconds for
// running handlers to record how they ended. A handler still running after
// that is left to the Reaper of whichever process starts next.
func (h *Hound) Stop() {
	h.lmu.Lock()
	pending := h.waiters
	h.waiters = map[string]map[*waiter]struct{}{}
	unsub := h.brokerUnsub
	h.brokerUnsub = nil
	h.lmu.Unlock()
	for _, set := range pending {
		for w := range set {
			select {
			case w.done <- ErrStopped:
			default:
			}
		}
	}

	h.mu.Lock()
	proc, reap, srv, unhook := h.proc, h.reap, h.server, h.unhook
	h.reap, h.server, h.unhook, h.started = nil, nil, nil, false
	h.mu.Unlock()

	if unhook != nil {
		unhook()
	}
	if reap != nil {
		reap.stop()
	}
	if unsub != nil {
		unsub()
	}
	if proc != nil {
		proc.consumer.stop()
		drained := make(chan struct{})
		go func() { proc.consumer.waitForActive(); close(drained) }()
		select {
		case <-drained:
		case <-time.After(2 * time.Second):
		}
	}
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
		_ = srv.Close()
	}
}

// Drain waits, without a limit, for the handlers running now to finish.
func (h *Hound) Drain() {
	h.mu.RLock()
	proc := h.proc
	h.mu.RUnlock()
	if proc != nil {
		proc.consumer.waitForActive()
	}
}

func (h *Hound) installShutdownHook() {
	if h.o.NoShutdownHook {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.unhook != nil {
		return
	}
	sig := make(chan os.Signal, 1)
	done := make(chan struct{})
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	h.unhook = func() { signal.Stop(sig); close(done) }
	go func() {
		select {
		case <-done:
			return
		case s := <-sig:
			h.log.Debug("jobs: shutting down", slog.String("signal", s.String()))
			stopped := make(chan struct{})
			go func() { h.Stop(); close(stopped) }()
			select {
			case <-stopped:
			case <-time.After(3 * time.Second):
			}
			_ = h.db.Close()
			// Notify replaced the default action, so nothing else will end
			// the process: without this a SIGTERM would stop the jobs and
			// leave everything else running.
			os.Exit(0)
		}
	}()
}

// ─── Processing ─────────────────────────────────────────────────────────────

const (
	msgProcessing = "Job execution started"
	msgCompleted  = "Job completed successfully"
)

// handle is what the consumer calls for every claimed job.
func (h *Hound) handle(m *message, mc *messageCtx) error {
	d := m.data
	if d.State.Name == "" || d.State.Queue == "" {
		return &ConfigError{Message: "Invalid job data: missing state.name or state.queue"}
	}
	queue, name := d.State.Queue, d.State.Name
	key := queue + ":" + name
	jobID := d.ID
	if jobID == "" {
		jobID = m.id
	}
	status := d.Status
	if status == "" {
		status = Waiting
	}

	// The pause flag and the job's own record, in one round trip.
	pipe := h.db.Pipeline()
	pipe.Get("queues:" + queue + ":paused")
	pipe.Get(stateKey(queue, jobID, status))
	res, err := pipe.Exec(h.base)
	if err != nil {
		return err
	}

	if res[0].OK && res[0].Value == "true" {
		// The queue is paused: put the job back where it was, due when it was
		// due. Hound returns here meaning to leave the job claimed, and its
		// processor then acks it — which removes it from both sorted sets and
		// strands it: the record says "waiting" and nothing will ever claim
		// it. Putting it back is the same one round trip and loses nothing.
		// hold is what keeps the consumer from claiming it straight back.
		if err := h.store.requeue(h.base, queue, jobID, float64(d.DelayUntil-int64(d.Priority))); err != nil {
			return err
		}
		mc.hold()
		return errHeld
	}

	if res[1].OK && res[1].Value != "" {
		var current struct {
			Status Status `json:"status"`
			Paused bool   `json:"paused"`
		}
		if json.Unmarshal([]byte(res[1].Value), &current) == nil {
			if current.Status == Completed || current.Status == Failed {
				return mc.ack()
			}
			if current.Paused {
				// Parked at a score nothing will ever reach, rather than left
				// in the processing set for the Reaper to take back and hand
				// out again every sweep. Resume re-scores it to now.
				if err := mc.ack(); err != nil {
					return err
				}
				return h.store.enqueue(h.base, queue, jobID, maxSafeInteger)
			}
		}
	}

	h.mu.RLock()
	r := h.handlers[key]
	h.mu.RUnlock()
	if r == nil {
		h.mu.RLock()
		known := strings.Join(h.order, ", ")
		h.mu.RUnlock()
		cfgErr := &ConfigError{Message: fmt.Sprintf("No handler for queue: %s, event: %s. Registered: %s", queue, name, known)}
		// processJob's failure path is what normally writes the failed record
		// and wakes EmitAndWait. This error never gets there, so both happen
		// here, and the processor nacks — a config error is never retried.
		now := nowMs()
		failed := *d
		failed.Status, failed.Timestamp = Failed, now
		failed.Errors = []JobError{{Message: cfgErr.Message, Timestamp: now}}
		body, err := json.Marshal(&failed)
		if err != nil {
			return err
		}
		if err := h.transitionState(h.base, stateKey(queue, jobID, status), stateKey(queue, jobID, Failed)+":"+execID(), string(body)); err != nil {
			return err
		}
		h.notifyJobFinished(Finished{JobID: jobID, Queue: queue, Status: Failed, Error: cfgErr.Message})
		return cfgErr
	}

	// The handler's own limit. A job that finds every slot taken goes back on
	// the queue where it was, due when it was due, and gives the worker's
	// slot to something that can run.
	//
	// Hound adds one poll interval to that score, which is all that stands
	// between it and claiming the job straight back — and it stands once:
	// the interval is added to the emit time, not to now, so after it has
	// passed a job put back is due again immediately, and hound, like this
	// port until it was measured, claims it and puts it back for as long as
	// the handler stays full. What stops that here is in the consumer (see
	// waitingQueue): mc.full says a job is waiting, mc.freed that a slot is,
	// and it claims for the slot. With that the interval only cost: a job
	// that found the limit full once sat out up to 3s while slots stood
	// free, and ten thousand jobs behind a limit of 10 drained at 2,500 a
	// second. Without it, 9,500.
	//
	// Going back is one write, ZREM and ZADD together, where hound sends the
	// two apart and its processor then acks the job a third time. Between
	// the two a job is in neither sorted set, and a process killed there has
	// lost it: the record says "waiting" and nothing will claim it. And the
	// third could land after the job had been claimed again, leaving it to
	// run with nothing in the processing set for the Reaper to find if that
	// run died — over Redis, 4 and 8 of 800 looks at a running job. errHeld
	// is what keeps the processor's ack away. limit_test.go holds both shut.
	//
	// The slots go in the order the jobs were claimed, not the order their
	// goroutines got here: see message.awaitTurn.
	m.awaitTurn()
	if r.limit > 0 {
		full := r.active.Add(1) > int64(r.limit)
		m.takeTurn()
		if full {
			r.active.Add(-1)
			score := float64(d.DelayUntil - int64(d.Priority))
			if err := h.store.requeue(h.base, queue, jobID, score); err != nil {
				return err
			}
			mc.full(r)
			return errHeld
		}
		defer func() { r.active.Add(-1); mc.freed() }()
	}
	m.takeTurn()

	fn := r.fn
	if r.debounce != nil {
		if !r.debounce.shouldProcess(m.id) {
			return mc.ack()
		}
		inner := fn
		fn = func(c *Ctx) error {
			if err := inner(c); err != nil {
				return err
			}
			r.debounce.markProcessed(m.id)
			return nil
		}
	}
	return h.processJob(m, jobID, queue, fn, r.timeout, mc)
}

func (h *Hound) processJob(m *message, jobID, queue string, fn Handler, timeout time.Duration, mc *messageCtx) error {
	entry := m.data
	c := &Ctx{
		ID: jobID, Name: entry.State.Name, Queue: entry.State.Queue, Status: Processing,
		EnqueuedAt: entry.Timestamp, RetryCount: entry.RetryCount, RetriedAttempts: entry.RetriedAttempts,
		Raw: entry.State.Data, h: h, m: m,
	}
	processingKey := stateKey(queue, jobID, Processing)

	cause := h.runJob(c, m, jobID, queue, processingKey, fn, timeout, mc)
	if cause == nil {
		return nil
	}

	now := nowMs()
	failed := *entry
	m.mu.Lock()
	failed.Logs = trimLogs(append([]Log(nil), entry.Logs...), h.o.MaxLogsPerJob)
	m.mu.Unlock()
	failed.Status, failed.Timestamp = Failed, now
	failed.Errors = []JobError{{Message: cause.Error(), Timestamp: now}}
	body, err := json.Marshal(&failed)
	if err != nil {
		return err
	}
	if err := h.transitionState(h.base, processingKey, stateKey(queue, jobID, Failed)+":"+execID(), string(body)); err != nil {
		return err
	}
	// Announced only when this is the end. A job that will be retried has not
	// failed yet, and telling EmitAndWait otherwise would return an error for
	// a job that goes on to succeed.
	if !shouldRetry(entry, cause, h.o.Retry) {
		h.notifyJobFinished(Finished{JobID: jobID, Queue: queue, Status: Failed, Error: cause.Error()})
	}
	if err := h.scheduleCronNextTick(entry, queue); err != nil {
		return err
	}
	return cause
}

// runJob is the path a job takes when nothing goes wrong. Any error it
// returns is the job's failure, recorded by processJob.
func (h *Hound) runJob(c *Ctx, m *message, jobID, queue, processingKey string, fn Handler, timeout time.Duration, mc *messageCtx) error {
	entry := m.data
	now := nowMs()
	if entry.Status != Processing {
		started := false
		for _, l := range entry.Logs {
			if l.Message == msgProcessing {
				started = true
				break
			}
		}
		if !started {
			m.mu.Lock()
			entry.Logs = trimLogs(append(entry.Logs, Log{Message: msgProcessing, Timestamp: now}), h.o.MaxLogsPerJob)
			m.mu.Unlock()
		}
	}

	processing := *entry
	processing.LastRun, processing.Status = now, Processing
	body, err := json.Marshal(&processing)
	if err != nil {
		return err
	}
	if err := h.transitionState(h.base, stateKey(queue, jobID, entry.Status), processingKey, string(body)); err != nil {
		return err
	}

	pattern := entry.State.Options.Repeat.pattern()
	isCron := pattern != "" && entry.RepeatCount > 0

	// A cron tick that is more than one interval late is a missed tick that
	// came back — the Reaper returned it after a restart, say. Without
	// catchUp it is dropped and the next natural fire takes over.
	if isCron && !entry.State.Options.Repeat.catchUp() {
		next, err := nextCron(pattern, time.Now())
		if err != nil {
			return err
		}
		if staleness := now - entry.DelayUntil; staleness > next-now {
			if err := h.deleteJobState(h.base, processingKey); err != nil {
				return err
			}
			if err := h.scheduleCronNextTick(entry, queue); err != nil {
				return err
			}
			h.log.Debug("jobs: stale cron tick skipped", slog.String("event", entry.State.Name), slog.Int64("staleness_ms", staleness))
			return mc.ack()
		}
	}

	// One execution per tick. Two processes recovering from the same restart
	// can both hold this tick; the first to take the lock runs it.
	if isCron {
		lockTTL := int64(h.o.JobStateTTL / time.Second)
		if lockTTL <= 0 {
			lockTTL = 3600
		}
		lockKey := fmt.Sprintf("queues:%s:cron-exec:%s:%d", queue, jobID, entry.DelayUntil)
		acquired, err := h.db.Set(h.base, lockKey, "1", "EX", lockTTL, "NX")
		if err != nil {
			return err
		}
		if !acquired {
			// Somebody holds this tick — possibly a worker that took the lock
			// and died before scheduling the next one. Schedule it anyway:
			// that write is NX-guarded too, so a live holder cannot be doubled.
			if err := h.scheduleCronNextTick(entry, queue); err != nil {
				return err
			}
			return mc.ack()
		}
	}

	if err := h.runHandler(c, fn, timeout); err != nil {
		return err
	}

	completed := processing
	m.mu.Lock()
	completed.Logs = append(append([]Log(nil), entry.Logs...), Log{Message: msgCompleted, Timestamp: nowMs()})
	m.mu.Unlock()
	completed.Logs = trimLogs(completed.Logs, h.o.MaxLogsPerJob)
	completed.Status = Completed
	completed.Traceparent = entry.Traceparent
	body, err = json.Marshal(&completed)
	if err != nil {
		return err
	}
	if err := h.transitionState(h.base, processingKey, stateKey(queue, jobID, Completed)+":"+execID(), string(body)); err != nil {
		return err
	}
	h.notifyJobFinished(Finished{JobID: jobID, Queue: queue, Status: Completed})
	return h.scheduleCronNextTick(entry, queue)
}

// scheduleCronNextTick writes a cron's next tick after a run, a skip or a
// failure — a cron keeps its schedule whatever happened to this tick.
func (h *Hound) scheduleCronNextTick(entry *Data, queue string) error {
	pattern := entry.State.Options.Repeat.pattern()
	if entry.RepeatCount == 0 || pattern == "" {
		return nil
	}
	now := nowMs()
	next, err := nextCron(pattern, time.Now())
	if err != nil {
		return err
	}
	// Held for most of the interval, so of all the workers that finish, skip
	// or fail the same tick, exactly one schedules the next.
	//
	// In milliseconds. Hound holds it for that nine tenths rounded up to a
	// whole second, and under ten seconds the rounding is the whole interval
	// or more: 0.9s becomes 1s, 4.5s becomes 5s. The lock taken after one
	// tick is then still held after the next unless that one finishes at
	// least as late past its own second, and a tick that finds it held
	// schedules nothing — the cron stops, with nothing on the queue, until
	// the process restarts. Forty crons of "* * * * * *" on a 50ms poll: all
	// forty had stopped inside eight seconds.
	lockTTL := int64(float64(next-now) * 0.9)
	if lockTTL < 1 {
		lockTTL = 1
	}
	locked, err := h.db.Set(h.base, "queues:"+queue+":cron-lock:"+entry.State.Name, "1", "PX", lockTTL, "NX")
	if err != nil || !locked {
		return err
	}

	tick := *entry
	tick.LockUntil, tick.DelayUntil = next, next
	// Every tick is a trace of its own. Left on the record, the traceparent
	// would make this year's ticks children of the first.
	tick.Traceparent = ""
	tick.Timestamp, tick.LastRun, tick.Status = now, now, Delayed
	body, err := json.Marshal(&tick)
	if err != nil {
		return err
	}
	if err := h.setJobState(h.base, stateKey(queue, entry.ID, Delayed), string(body)); err != nil {
		return err
	}
	return h.store.enqueue(h.base, queue, entry.ID, float64(next-int64(entry.Priority)))
}

// runHandler runs the middleware chain around the handler, under the
// handler's timeout if it has one.
func (h *Hound) runHandler(c *Ctx, fn Handler, timeout time.Duration) (err error) {
	h.mu.RLock()
	middleware := h.middleware
	h.mu.RUnlock()

	// Under the trace that emitted it, when one was carried: a request and
	// the job it left behind are one trace, however much later and in
	// whichever process the job runs.
	entry := c.m.data
	ctx, span := observe.Start(observe.Extract(h.o.Context, entry.Traceparent), "job "+c.Name)
	span.Set(observe.Kind, "job")
	span.Set("howl.job", c.Name)
	span.Set("howl.job.id", c.ID)
	span.Set("howl.job.queue", c.Queue)
	span.Set("howl.job.attempt", c.RetriedAttempts+1)
	if observe.Enabled(ctx) {
		// How long it sat due before a worker took it: the number that says
		// a queue is falling behind before its length does. Zero is recorded
		// too — a job taken the millisecond it was due is the good case, and
		// a histogram without the good cases reads worse than the queue is.
		wait := max(time.Duration(nowMs()-entry.DelayUntil)*time.Millisecond, 0)
		span.Set("howl.job.wait", wait.Seconds())
		if h.o.Trace != observe.Off && len(c.Raw) > 0 {
			var payload any
			if json.Unmarshal(c.Raw, &payload) == nil {
				span.Set("howl.job.data", observe.Render(payload, h.o.Trace))
			}
		}
		// From here the record carries this run rather than whoever emitted
		// it: the attempt after a failure nests under the one that failed,
		// and the finished record says which trace to open.
		if own := observe.Inject(ctx); own != "" {
			entry.Traceparent = own
		}
	}
	defer func() {
		outcome := "completed"
		switch {
		case err == nil:
		case shouldRetry(entry, err, h.o.Retry):
			outcome = "retry"
		default:
			outcome = "failed"
		}
		span.Set("howl.job.outcome", outcome)
		span.End(err)
	}()

	run := func() (err error) {
		defer func() {
			// A panicking handler is a failed job, retried like any other,
			// rather than the end of every worker in the process.
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		index := -1
		var dispatch func(i int) error
		dispatch = func(i int) error {
			if i <= index {
				return errors.New("[hound] next() called multiple times")
			}
			index = i
			if i == len(middleware) {
				return fn(c)
			}
			return middleware[i](c, func() error { return dispatch(i + 1) })
		}
		return dispatch(0)
	}

	if timeout <= 0 {
		c.ctx = ctx
		return run()
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.ctx = ctx
	done := make(chan error, 1)
	go func() { done <- run() }()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case err := <-done:
		return err
	case <-t.C:
		return fmt.Errorf("[hound] Job %q timed out after %dms", c.Name, timeout.Milliseconds())
	}
}

// ─── Benchmark ──────────────────────────────────────────────────────────────

// Benchmark runs TotalJobs no-op jobs through the real queue and measures
// throughput and emit-to-done latency. It registers its own handler on the
// default queue and starts the Hound if that queue was not being worked.
func (h *Hound) Benchmark(ctx context.Context, cfg BenchmarkOptions) (BenchmarkResult, error) {
	const event, queue = "__hound.benchmark__", "default"
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	var res BenchmarkResult

	h.mu.RLock()
	hadQueue := false
	for _, q := range h.queues {
		hadQueue = hadQueue || q == queue
	}
	h.mu.RUnlock()

	var mu sync.Mutex
	var latencies []float64
	h.On(event, func(c *Ctx) error {
		if cfg.SimulatedWork > 0 {
			time.Sleep(cfg.SimulatedWork)
		}
		mu.Lock()
		latencies = append(latencies, float64(nowMs()-c.EnqueuedAt))
		mu.Unlock()
		return nil
	})
	defer func() {
		h.mu.Lock()
		delete(h.handlers, queue+":"+event)
		for i, k := range h.order {
			if k == queue+":"+event {
				h.order = append(h.order[:i], h.order[i+1:]...)
				break
			}
		}
		h.mu.Unlock()
	}()

	if !hadQueue {
		h.mu.Lock()
		h.started = false
		h.mu.Unlock()
	}
	if err := h.Start(ctx); err != nil {
		return res, err
	}

	wait := func(id string) (*waiter, func() error) {
		w := h.addWaiter(id)
		return w, func() error {
			defer h.removeWaiter(id, w)
			select {
			case err := <-w.done:
				return err
			case <-time.After(cfg.Timeout):
				return &TimeoutError{Message: fmt.Sprintf("Job %s timed out after %dms", id, cfg.Timeout.Milliseconds())}
			}
		}
	}

	// One job first, so the consumer is out of its idle sleep before anything
	// is timed.
	warm := "__bench__warmup__" + execID() + execID()
	_, done := wait(warm)
	if _, err := h.EmitAsync(ctx, event, nil, EmitOptions{Queue: queue, ID: warm}); err != nil {
		return res, err
	}
	if err := done(); err != nil {
		return res, err
	}

	// Waiters before emits, and every job queued before the clock starts:
	// what is timed is the drain.
	run := execID() + execID()
	ids := make([]string, cfg.TotalJobs)
	waits := make([]func() error, cfg.TotalJobs)
	for i := range ids {
		ids[i] = fmt.Sprintf("__bench__%d__%s", i, run)
		_, waits[i] = wait(ids[i])
	}
	var wg sync.WaitGroup
	errs := make(chan error, cfg.TotalJobs)
	for _, id := range ids {
		wg.Go(func() {
			if _, err := h.EmitAsync(ctx, event, nil, EmitOptions{Queue: queue, ID: id}); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	select {
	case err := <-errs:
		return res, err
	default:
	}

	start := time.Now()
	for _, w := range waits {
		wg.Go(func() {
			if err := w(); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	res.Duration = time.Since(start)
	select {
	case err := <-errs:
		return res, err
	default:
	}

	mu.Lock()
	sorted := append([]float64(nil), latencies...)
	mu.Unlock()
	// The warm-up job reported too; it is not part of the measurement.
	if len(sorted) > cfg.TotalJobs {
		sorted = sorted[len(sorted)-cfg.TotalJobs:]
	}
	sort.Float64s(sorted)
	n := len(sorted)
	res.TotalJobs = n
	if n == 0 {
		return res, nil
	}
	res.Throughput = float64(n) / res.Duration.Seconds()
	at := func(q float64) float64 { return sorted[min(int(float64(n)*q), n-1)] }
	sum := 0.0
	for _, l := range sorted {
		sum += l
	}
	res.Latency.Min, res.Latency.Max = sorted[0], sorted[n-1]
	res.Latency.P50, res.Latency.P95, res.Latency.P99 = at(0.5), at(0.95), at(0.99)
	res.Latency.Avg = sum / float64(n)
	return res, nil
}
