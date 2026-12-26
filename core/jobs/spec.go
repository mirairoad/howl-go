package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/mirairoad/howl-go/core/observe"
)

// Spec is one job's contract: what it is called, where it runs, when, and the
// Go type of its payload.
//
//	// server/jobs/tasks/user_read.job.go
//	var UserRead = jobs.Define(jobs.Spec[UserReadData]{
//	    Name:  "user.read",
//	    Queue: "tasks",
//	    Handler: func(c *jobs.Context[UserReadData]) error {
//	        c.Log("reading " + c.Data.Email)
//	        return nil
//	    },
//	})
//
// It is hound's defineJob as a composite literal, for the reason core/api's
// Spec is one: the payload type the handler is written against IS the
// contract, so there is nothing to generate a type map from. In TypeScript
// the codegen step exists to recover the payload type at the call site; here
// UserRead already carries it, and UserRead.Emit takes a UserReadData or does
// not compile.
type Spec[D any] struct {
	// Name is the event — what Emit is called with, and the first half of
	// every job id. Required, and unique across all queues.
	Name string
	// Queue the job runs on. Default "default".
	Queue string
	// Repeat makes it a cron: jobs.Cron("0 * * * *").
	Repeat *Repeat
	// Attempts is how many times a failed run is retried: the budget of a
	// cron's ticks, and the default for a job emitted through this value —
	// Welcome.Emit(h, data) — when the call names none of its own.
	//
	// Emitting by name, h.Emit("user.welcome", data), does not consult it.
	// That is hound's behaviour, kept: there, as here, an emit knows only its
	// own options, and a process that only emits has no handler to ask.
	Attempts int
	// Debounce drops a job whose id was processed inside this window.
	Debounce time.Duration
	// Concurrency caps how many of this job run at once in this process. The
	// slots go to jobs in the order they were claimed, highest priority
	// first. A job that finds the cap full waits on the queue and is claimed
	// again when a slot comes free: see HandlerOptions.Concurrency.
	Concurrency int
	// Timeout fails the job when the handler has not returned in time.
	Timeout time.Duration
	// Handler does the work. Return an error to fail the job.
	Handler func(c *Context[D]) error
}

// None is the payload of a job that takes none — a cron, usually:
//
//	jobs.Define(jobs.Spec[jobs.None]{Name: "digest.daily", Repeat: jobs.Cron("0 9 * * *"), …})
type None struct{}

// Cron is a Repeat for a pattern: jobs.Cron("*/5 * * * *"). Chain CatchUp for
// a schedule where a missed tick must still run.
func Cron(pattern string) *Repeat { return &Repeat{Pattern: pattern} }

// WithCatchUp returns the schedule with missed ticks backfilled or skipped.
func (r *Repeat) WithCatchUp(on bool) *Repeat {
	out := *r
	out.CatchUp = &on
	return &out
}

// Context is what a typed handler is given: everything on Ctx, plus the
// payload decoded into D.
type Context[D any] struct {
	*Ctx
	Data D
}

// Job is a defined job: registerable through Definition, and emittable with
// its payload type intact.
type Job[D any] struct{ def Definition }

// validator is the optional method a payload type may have. It is the same
// shape core/api looks for on a query or a body, so one type can guard both an
// endpoint and the job the endpoint emits.
type validator interface{ Validate() error }

// Define erases the payload type and produces the registerable Job. It panics
// on a spec nothing could run — no name, no handler, a pattern that does not
// parse — at package initialisation, which is the earliest it can be said.
func Define[D any](s Spec[D]) *Job[D] {
	if s.Name == "" {
		panic("jobs: a Spec needs a Name — it is the event the job is emitted under")
	}
	if s.Handler == nil {
		panic("jobs: " + s.Name + " has no Handler")
	}
	if s.Repeat != nil && s.Repeat.Pattern != "" {
		if _, err := ParseCron(s.Repeat.Pattern); err != nil {
			panic(fmt.Sprintf("jobs: %s: cron pattern %q: %v", s.Name, s.Repeat.Pattern, err))
		}
	}
	return &Job[D]{def: Definition{
		Event: s.Name,
		Options: HandlerOptions{
			Queue: s.Queue, Repeat: s.Repeat, Attempts: s.Attempts,
			Debounce: s.Debounce, Concurrency: s.Concurrency, Timeout: s.Timeout,
		},
		Handler: func(c *Ctx) error {
			var data D
			// A payload that is not a D, or that its own Validate refuses,
			// will be exactly as wrong on the next attempt. Both are config
			// errors, so neither spends the job's retries.
			if err := json.Unmarshal(c.Raw, &data); err != nil {
				return &ConfigError{Message: fmt.Sprintf("jobs: %s: payload does not decode: %v", s.Name, err)}
			}
			if v, ok := any(data).(validator); ok {
				if err := v.Validate(); err != nil {
					return &ConfigError{Message: fmt.Sprintf("jobs: %s: invalid payload: %v", s.Name, err)}
				}
			} else if v, ok := any(&data).(validator); ok {
				if err := v.Validate(); err != nil {
					return &ConfigError{Message: fmt.Sprintf("jobs: %s: invalid payload: %v", s.Name, err)}
				}
			}
			return s.Handler(&Context[D]{Ctx: c, Data: data})
		},
	}}
}

// Definition is the job with its type erased, for Hound.Register and the
// table fsjobs generates.
func (j *Job[D]) Definition() Definition { return j.def }

// Event is the job's name.
func (j *Job[D]) Event() string { return j.def.Event }

// Queue is the queue the job runs on.
func (j *Job[D]) Queue() string {
	if j.def.Options.Queue == "" {
		return "default"
	}
	return j.def.Options.Queue
}

// Emitter, AsyncEmitter and WaitEmitter are the three ways to send a job. A
// *Hound and a handler's *Ctx are all three; a *Client — the same calls over
// the HTTP gateway, from a process that has no Redis — is the last two.
type (
	Emitter interface {
		Emit(event string, data any, opts ...EmitOptions) string
	}
	AsyncEmitter interface {
		EmitAsync(ctx context.Context, event string, data any, opts ...EmitOptions) (string, error)
	}
	WaitEmitter interface {
		EmitAndWait(ctx context.Context, event string, data any, opts ...EmitOptions) (string, error)
	}
)

// with fills in what the Spec already said. Hound.Emit finds the queue from
// the handlers registered in this process; a process that only emits has none,
// and without this its jobs would land on "default" and wait there for a
// worker that is listening somewhere else. The retry budget is the same
// argument: a Spec that declares Attempts and an emit that ignores it would
// be a contract with a hole in it.
func (j *Job[D]) with(opts []EmitOptions) EmitOptions {
	o := first(opts)
	if o.Queue == "" {
		o.Queue = j.Queue()
	}
	if o.Attempts == 0 && o.RetryCount == 0 {
		o.Attempts = j.def.Options.Attempts
	}
	return o
}

// Emit enqueues the job and returns its id at once:
//
//	tasks.UserRead.Emit(h, tasks.UserReadData{Email: "a@b.c"})
//
// Inside a handler, the handler's own context is the emitter:
// tasks.UserRead.Emit(c, …).
func (j *Job[D]) Emit(e Emitter, data D, opts ...EmitOptions) string {
	return e.Emit(j.def.Event, data, j.with(opts))
}

// EmitAsync enqueues the job and returns once it is written.
func (j *Job[D]) EmitAsync(ctx context.Context, e AsyncEmitter, data D, opts ...EmitOptions) (string, error) {
	return e.EmitAsync(ctx, j.def.Event, data, j.with(opts))
}

// EmitAndWait enqueues the job and blocks until it finishes.
func (j *Job[D]) EmitAndWait(ctx context.Context, e WaitEmitter, data D, opts ...EmitOptions) (string, error) {
	return e.EmitAndWait(ctx, j.def.Event, data, j.with(opts))
}

// Entry is the job as one EmitBatch entry.
func (j *Job[D]) Entry(data D, opts ...EmitOptions) BatchEntry {
	return BatchEntry{Event: j.def.Event, Data: data, Options: j.with(opts)}
}

// Ctx is what every handler and middleware is given: which job this is, and
// what it may do. A typed handler receives it embedded in Context[D].
type Ctx struct {
	// ID is stable across retries.
	ID    string
	Name  string
	Queue string
	// Status is always Processing inside a handler.
	Status Status
	// EnqueuedAt is when the job was emitted, in epoch milliseconds.
	EnqueuedAt int64
	// RetryCount is how many retries are left; RetriedAttempts how many have
	// been used.
	RetryCount      int
	RetriedAttempts int
	// Raw is the payload as it was stored.
	Raw json.RawMessage

	ctx context.Context
	h   *Hound
	m   *message
}

// Context is the job's context: Options.Context, plus the span this run is
// traced under, cancelled when the handler's Timeout passes.
func (c *Ctx) Context() context.Context {
	if c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

// Bind decodes the payload into v — what a typed handler has done for it.
func (c *Ctx) Bind(v any) error { return json.Unmarshal(c.Raw, v) }

// Log appends a line to the job's own log. It is kept in memory and written
// with the job's next state transition, so it costs no round trip; a string
// is stored as it is, anything else as JSON.
func (c *Ctx) Log(message any) {
	text, ok := message.(string)
	if !ok {
		b, err := json.Marshal(message)
		if err != nil {
			text = fmt.Sprint(message)
		} else {
			text = string(b)
		}
	}
	c.m.mu.Lock()
	c.m.data.Logs = trimLogs(append(c.m.data.Logs, Log{Message: text, Timestamp: nowMs()}), c.h.o.MaxLogsPerJob)
	c.m.mu.Unlock()
}

// carried is the trace a job emitted from this handler continues: the
// caller's context when it has a span, and otherwise this job's own — a
// handler that builds its own context for the write still emits a child.
func (c *Ctx) carried(ctx context.Context) string {
	if own := observe.Inject(ctx); own != "" {
		return own
	}
	return observe.Inject(c.Context())
}

// Emit enqueues another job from inside this one.
func (c *Ctx) Emit(event string, data any, opts ...EmitOptions) string {
	return c.h.emit(observe.Inject(c.Context()), event, data, first(opts))
}

func (c *Ctx) EmitAsync(ctx context.Context, event string, data any, opts ...EmitOptions) (string, error) {
	return c.h.emitAsync(ctx, c.carried(ctx), event, data, first(opts))
}

func (c *Ctx) EmitAndWait(ctx context.Context, event string, data any, opts ...EmitOptions) (string, error) {
	return c.h.emitAndWait(ctx, c.carried(ctx), event, data, first(opts))
}

func (c *Ctx) EmitBatch(ctx context.Context, entries []BatchEntry) ([]string, error) {
	return c.h.emitBatch(ctx, c.carried(ctx), entries)
}
