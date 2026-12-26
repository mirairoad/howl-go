package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/mirairoad/howl-go/core/observe"
)

// Status is where a job is in its life. The value is the last segment of the
// job's state key, so it is also the wire format.
type Status string

const (
	Waiting    Status = "waiting"
	Delayed    Status = "delayed"
	Processing Status = "processing"
	Completed  Status = "completed"
	Failed     Status = "failed"
)

// Backoff is how the delay between retries grows.
type Backoff string

const (
	Fixed       Backoff = "fixed"
	Exponential Backoff = "exponential"
)

// Repeat makes a job self-scheduling on a cron pattern.
type Repeat struct {
	// Pattern is a cron expression: five fields (minute hour day month
	// weekday), six with a leading seconds field, or a nickname like @daily.
	Pattern string `json:"pattern"`
	// CatchUp decides what happens to a tick that was missed while nothing
	// was running. False (the default) skips it — only the next natural fire
	// runs, which is what a sync or a cache rebuild wants. True backfills it,
	// for the crons where every tick must happen.
	//
	// A pointer because hound distinguishes "not set" from false: a pattern
	// registered without it inherits whatever the persisted job says.
	CatchUp *bool `json:"catchUp,omitempty"`
}

func (r *Repeat) pattern() string {
	if r == nil {
		return ""
	}
	return r.Pattern
}

func (r *Repeat) catchUp() bool { return r != nil && r.CatchUp != nil && *r.CatchUp }

// EmitOptions are the options of Emit, EmitAsync, EmitAndWait and one
// EmitBatch entry. Every field is optional.
type EmitOptions struct {
	// Queue to enqueue on. Empty means the queue the event's handler was
	// registered on, or "default".
	Queue string
	// ID overrides the job id. Empty derives it from the event and the
	// payload (FNV-1a), which is what makes an identical emit a no-op rather
	// than a second job.
	ID string
	// Delay holds the job until this instant.
	Delay time.Time
	// Repeat makes the job a cron.
	Repeat *Repeat
	// Attempts is how many times a failed job is retried.
	Attempts int
	// RetryCount is an alias of Attempts that wins when both are set.
	RetryCount int
	// RetryDelay between retries. Zero means one second.
	RetryDelay time.Duration
	// RetryBackoff defaults to Fixed.
	RetryBackoff Backoff
	// Priority: a higher number is processed first.
	Priority int
	// Timeout bounds EmitAndWait's wait, and nothing else. Zero means 30s.
	Timeout time.Duration
}

// emitOptionsWire is EmitOptions as hound writes it: camelCase, milliseconds,
// and a delay that is an epoch number. The Go struct keeps time.Time and
// time.Duration because that is what a Go caller should be handed; this is
// what a TypeScript worker on the same Redis reads.
type emitOptionsWire struct {
	Queue        string    `json:"queue,omitempty"`
	ID           string    `json:"id,omitempty"`
	Delay        *flexTime `json:"delay,omitempty"`
	Repeat       *Repeat   `json:"repeat,omitempty"`
	Attempts     int       `json:"attempts,omitempty"`
	RetryCount   int       `json:"retryCount,omitempty"`
	RetryDelayMs int64     `json:"retryDelayMs,omitempty"`
	RetryBackoff Backoff   `json:"retryBackoff,omitempty"`
	Priority     int       `json:"priority,omitempty"`
	TimeoutMs    int64     `json:"timeoutMs,omitempty"`
}

func (o EmitOptions) MarshalJSON() ([]byte, error) {
	w := emitOptionsWire{
		Queue: o.Queue, ID: o.ID, Repeat: o.Repeat, Attempts: o.Attempts,
		RetryCount: o.RetryCount, RetryDelayMs: o.RetryDelay.Milliseconds(),
		RetryBackoff: o.RetryBackoff, Priority: o.Priority, TimeoutMs: o.Timeout.Milliseconds(),
	}
	if !o.Delay.IsZero() {
		t := flexTime(o.Delay)
		w.Delay = &t
	}
	return json.Marshal(w)
}

func (o *EmitOptions) UnmarshalJSON(b []byte) error {
	var w emitOptionsWire
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*o = EmitOptions{
		Queue: w.Queue, ID: w.ID, Repeat: w.Repeat, Attempts: w.Attempts,
		RetryCount: w.RetryCount, RetryDelay: time.Duration(w.RetryDelayMs) * time.Millisecond,
		RetryBackoff: w.RetryBackoff, Priority: w.Priority,
		Timeout: time.Duration(w.TimeoutMs) * time.Millisecond,
	}
	if w.Delay != nil {
		o.Delay = time.Time(*w.Delay)
	}
	return nil
}

// flexTime is an instant that goes out as epoch milliseconds and comes in as
// either that or an ISO string — JSON.stringify turns a JavaScript Date into
// the string, so both are on the wire depending on which side wrote it.
type flexTime time.Time

func (t flexTime) MarshalJSON() ([]byte, error) {
	return []byte(fmtInt(time.Time(t).UnixMilli())), nil
}

func (t *flexTime) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		parsed, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return fmt.Errorf("jobs: delay %q is neither epoch milliseconds nor an ISO date", s)
		}
		*t = flexTime(parsed)
		return nil
	}
	var ms float64
	if err := json.Unmarshal(b, &ms); err != nil {
		return err
	}
	*t = flexTime(time.UnixMilli(int64(ms)))
	return nil
}

// BatchEntry is one job of an EmitBatch call.
type BatchEntry struct {
	Event   string      `json:"event"`
	Data    any         `json:"data,omitempty"`
	Options EmitOptions `json:"options"`
}

// Log is one line a handler wrote with Ctx.Log, or one the engine wrote about
// the job's progress. They travel in the job's state record.
type Log struct {
	Message   string `json:"message"`
	Timestamp int64  `json:"timestamp"`
}

// JobError is a failure recorded on a job.
type JobError struct {
	Message   string `json:"message"`
	Stack     string `json:"stack,omitempty"`
	Timestamp int64  `json:"timestamp"`
}

// State is a job's identity: what it is called, where it runs, what it was
// given, and the options it was emitted with.
type State struct {
	Name    string          `json:"name"`
	Queue   string          `json:"queue"`
	Data    json.RawMessage `json:"data"`
	Options EmitOptions     `json:"options"`
}

// Data is the whole job as it is stored under its state key. Field names and
// units are hound's, so both runtimes read each other's records.
type Data struct {
	ID              string     `json:"id"`
	State           State      `json:"state"`
	Status          Status     `json:"status"`
	DelayUntil      int64      `json:"delayUntil"`
	LockUntil       int64      `json:"lockUntil"`
	Priority        int        `json:"priority"`
	RetryCount      int        `json:"retryCount"`
	RetryDelayMs    int64      `json:"retryDelayMs"`
	RetryBackoff    Backoff    `json:"retryBackoff"`
	RetriedAttempts int        `json:"retriedAttempts"`
	RepeatCount     int        `json:"repeatCount"`
	RepeatDelayMs   int64      `json:"repeatDelayMs"`
	Logs            []Log      `json:"logs"`
	Errors          []JobError `json:"errors"`
	Timestamp       int64      `json:"timestamp"`
	LastRun         int64      `json:"lastRun,omitempty"`
	// Paused is set by Management.Jobs.Pause, and Reclaims is counted by the
	// Reaper. Hound keeps both as loose properties on the same object; they
	// are fields here so a record survives a round trip through this struct.
	Paused   bool `json:"paused,omitempty"`
	Reclaims int  `json:"reclaims,omitempty"`
	// Traceparent is the trace this job belongs to, as core/observe carried
	// it: the emitter's until the job runs, the run's own after. Absent, and
	// the record byte for byte hound's, unless a tracer is installed.
	Traceparent string `json:"traceparent,omitempty"`
}

// message is a job as claimed from the queue. mu guards data.Logs: a handler
// may log from its own goroutines, and one that timed out is still running
// while the engine writes the job's failure.
type message struct {
	id    string
	queue string
	data  *Data
	mu    sync.Mutex

	// The order the consumer dispatched in. before is closed when the message
	// dispatched ahead of this one has taken its turn; turn is this one's.
	before <-chan struct{}
	turn   chan struct{}
	took   sync.Once

	// narrow marks a job claimed for a handler's freed slot rather than in a
	// full claim. See consumer.claimSize.
	narrow bool
}

// awaitTurn returns once every message dispatched before this one has decided
// whether it runs. A handler with a Concurrency limit has fewer slots than
// the worker has goroutines, and the goroutines of one claim reach that limit
// in whatever order the scheduler and the network gave them — so, left alone,
// the slots went to whoever arrived, and a priority job could be claimed
// first and run last. Hound has no such race to lose: one thread, replies in
// the order the requests were sent, so the head of the claim takes the slots.
// This is that order, kept on purpose. It adds no round trip and no wait
// beyond the previous message's own, which is already in flight.
func (m *message) awaitTurn() {
	if m.before != nil {
		<-m.before
	}
}

// takeTurn lets the next message decide. It is called where the decision is
// made and again when the message is done, so a message that never reaches
// the limit — paused queue, no handler, an error — does not hold the line.
func (m *message) takeTurn() {
	if m.turn != nil {
		m.took.Do(func() { close(m.turn) })
	}
}

// RetryConfig is the process-wide retry policy. A job's own retry budget
// (EmitOptions.Attempts) decides whether there is anything to retry; this
// decides how, and may veto.
type RetryConfig struct {
	RetryDelay   time.Duration
	RetryBackoff Backoff
	// ShouldRetry may refuse a retry the budget would allow. attempt is the
	// attempt that would be made, counting from 1.
	ShouldRetry func(err error, attempt int) bool
}

// Options configure a Hound. Only DB is required.
type Options struct {
	// DB holds everything: state records, the queue sorted sets, locks and
	// pause flags. NewRedis for production, NewMemory for tests and for an
	// application that does not need a job to survive a restart.
	DB Storage
	// Context is what every handler's Ctx.Context() derives from — hound's
	// `ctx` option. Put what handlers need on it with core/state
	// (state.With(ctx, deps)) and read it back with state.Get[Deps]. Nil is
	// context.Background().
	Context context.Context
	// Concurrency is how many jobs run at once across every queue. Default 1.
	Concurrency int
	// Auth, when set, is the bearer token the HTTP gateway requires.
	Auth string
	// Broker carries job-finished events between processes, so EmitAndWait and
	// the gateway's /events stream see a job another worker ran. Without one
	// they see only this process's jobs.
	Broker *Broker
	// Trace is how much of a job's payload its span records, as
	// db.Options.Trace and api.Config.Trace do for a filter and a body: the
	// shape always, a value only when it cannot be personal data, an email
	// address never. observe.Off records none of it.
	Trace observe.Mode
	// Log defaults to slog.Default() as it is when a line is written, not as
	// it was at New — which is usually before main has installed a handler.
	Log *slog.Logger
	// NoShutdownHook leaves SIGINT and SIGTERM alone. By default Start
	// installs a handler that stops the workers, gives running handlers a
	// moment to record how they ended, closes DB and exits — which is what
	// keeps a Ctrl+C from leaving jobs marked "processing" until the Reaper
	// finds them. Set it when the application has its own shutdown sequence
	// and calls Stop from there.
	NoShutdownHook bool

	// JobStateTTL expires state records. Set it in production: without it
	// every completed job's record is kept forever.
	JobStateTTL time.Duration
	// MaxLogsPerJob caps the log lines kept on a job, oldest dropped first.
	MaxLogsPerJob int
	// PollInterval is how long the consumer sleeps when it finds nothing.
	// Default 3s. This is the worst-case latency of a job emitted into an
	// idle queue.
	PollInterval time.Duration
	// VisibilityTimeout is how long a claimed job may go without finishing
	// before the Reaper takes it back. Default 30s. Size it above the slowest
	// handler, or a legitimately slow job runs twice.
	VisibilityTimeout time.Duration
	// MaxReclaims is how many times the Reaper takes the same job back before
	// failing it instead. Default 5. A job that kills its worker every time
	// would otherwise loop forever.
	MaxReclaims int
	// ClaimCount is how many jobs one poll may claim per queue, and the chunk
	// size of EmitBatch. Default 200.
	ClaimCount int
	Retry      RetryConfig
	// QueuePriority orders polling: a lower number is polled first, and a
	// queue that is not listed is polled last.
	QueuePriority map[string]int
}

// QueueMetrics is one queue's part of Metrics.
type QueueMetrics struct {
	Name string `json:"name"`
	// Length is waiting plus delayed, read live.
	Length int64 `json:"length"`
	// Processing is how many are claimed right now, read live.
	Processing int64 `json:"processing"`
	// Completed and Failed count this process's jobs since it started.
	Completed int64 `json:"completed"`
	Failed    int64 `json:"failed"`
}

// Metrics is the snapshot Hound.Metrics returns and GET /metrics renders.
type Metrics struct {
	UptimeSeconds int64          `json:"uptimeSeconds"`
	Queues        []QueueMetrics `json:"queues"`
	Totals        struct {
		Completed int64 `json:"completed"`
		Failed    int64 `json:"failed"`
	} `json:"totals"`
}

// Finished is what a job-finished listener receives: a job reached a terminal
// state, and how.
type Finished struct {
	JobID  string `json:"jobId"`
	Queue  string `json:"queue"`
	Status Status `json:"status"`
	Error  string `json:"error,omitempty"`
}

// BenchmarkOptions configure Hound.Benchmark.
type BenchmarkOptions struct {
	TotalJobs     int
	SimulatedWork time.Duration
	// Timeout per job. Default 30s.
	Timeout time.Duration
}

// BenchmarkResult is what Hound.Benchmark measured. Latencies are
// milliseconds from emit to the handler finishing.
type BenchmarkResult struct {
	TotalJobs  int
	Duration   time.Duration
	Throughput float64 // jobs per second
	Latency    struct {
		Min, Max, P50, P95, P99, Avg float64
	}
}

func nowMs() int64 { return time.Now().UnixMilli() }
