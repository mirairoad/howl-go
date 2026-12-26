# Jobs

Durable background work: delays, retries, cron and crash recovery, on Redis. One file per job, a `Spec` that is the contract and a generated table — the endpoint layer's idea, applied to work instead of requests. `core/jobs` is a port of [hound](https://github.com/hushkey-app/hound), and keeps its storage layout and its Redis round trips exactly.

## A job

```go
// server/jobs/tasks/welcome.job.go
package tasks

type WelcomeData struct {
	Email string `json:"email"`
}

var Welcome = jobs.Define(jobs.Spec[WelcomeData]{
	Name:     "user.welcome",
	Queue:    "tasks",
	Attempts: 3,
	Handler: func(c *jobs.Context[WelcomeData]) error {
		c.Log("mailing " + c.Data.Email)
		return mailer.Send(c.Context(), c.Data.Email)
	},
})
```

`Name` is the event. `Queue` defaults to `"default"`. The payload type is the contract: `Welcome.Emit` takes a `WelcomeData` or does not compile, and the handler is handed one already decoded. A payload type with a `Validate() error` method is validated before the handler runs.

| Spec field | |
|---|---|
| `Name` | the event; required, unique across queues |
| `Queue` | where it runs; default `"default"` |
| `Repeat` | `jobs.Cron("0 9 * * *")` makes it a cron |
| `Attempts` | retries after a failure — a cron's budget, and the default for `Welcome.Emit` |
| `Debounce` | drop a job whose id was processed inside this window (per process) |
| `Concurrency` | at most this many of this job at once, below the Hound's own limit — see [fanning out](#fanning-out) for what a full limit costs |
| `Timeout` | fail the job when the handler has not returned; its context is cancelled |
| `Handler` | the work; return an error to fail the job |

## The tree and the table

```
server/jobs/
  jobs.go                       package doc
  tasks/welcome.job.go          var Welcome = jobs.Define(…)
  scheduled/digest.job.go       var Digest  = jobs.Define(…)
  jobs_gen.go                   GENERATED — func FsJobs() []jobs.Definition
```

```bash
go run github.com/mirairoad/howl-go/core/cmd/fsjobs -dir server/jobs -module example.com/myapp/server/jobs
```

`fsjobs` crawls every `*.job.go`, one `jobs.Define` per file, and writes `jobs_gen.go`. Put it beside `fsroutes` and `fsapis` in the Makefile or a `//go:generate` line; `howl dev` does not run it, as it does not run `fsapis`.

The directories are organisation only. An endpoint's file name is its URL because nothing needs the URL before the table exists; a job's name is the event it is emitted under, and `tasks.Welcome.Emit` has to know it when the package initialises. So it stays in the `Spec`, as hound keeps it in `defineJob`. For the same reason there are no file-name modifiers, and `digest.cron.job.go` is an error rather than a name that quietly means nothing.

`fsjobs` also refuses two files that define the same event. `Register` would refuse it too — by panicking when the worker boots, or, when both are on one queue, by keeping the second handler without a word.

## Wiring

```go
db, err := jobs.NewRedis(os.Getenv("REDIS_URL"))

h := jobs.New(jobs.Options{
	DB:          db,
	Context:     state.With(ctx, deps),   // handlers read it back: state.Get[Deps](c.Context())
	Concurrency: 10,
	JobStateTTL: 24 * time.Hour,
})
h.Register(jobsdir.FsJobs()...)

if err := h.Start(ctx); err != nil {
	log.Fatal(err)
}
```

`New` runs nothing. A process that only emits — a web server handing work to a separate worker — never calls `Start`. One that does both calls it once, before `a.Listen`.

`Start` installs a handler for SIGINT and SIGTERM: it stops the workers, gives running handlers up to two seconds to record how they ended, closes the storage and exits. Without it a Ctrl+C leaves jobs marked `processing` until the Reaper finds them. An application with its own shutdown sequence sets `Options.NoShutdownHook` and calls `h.Stop()` from there.

| Option | default | |
|---|---|---|
| `DB` | — | `jobs.NewRedis(url)`, `jobs.NewMemory()`, or any `jobs.Storage` |
| `Context` | `context.Background()` | what every handler's `c.Context()` derives from |
| `Concurrency` | 1 | jobs running at once, across all queues |
| `PollInterval` | 3s | the longest an emitted job waits on an idle queue |
| `VisibilityTimeout` | 30s | how long a claimed job may run before the Reaper takes it back — size it above the slowest handler |
| `MaxReclaims` | 5 | reclaims before a job is failed instead |
| `ClaimCount` | 200 | jobs one poll may claim, and the chunk size of `EmitBatch` |
| `JobStateTTL` | none | **set it in production** — without it every finished job's record is kept forever |
| `Retry` | — | process-wide delay, backoff and a `ShouldRetry` veto |
| `Broker` | none | carries job-finished events between processes |
| `Auth` | none | the bearer token `Listen`'s gateway requires |

## Emitting

```go
tasks.Welcome.Emit(h, tasks.WelcomeData{Email: "a@b.c"})                  // returns the id at once
id, err := tasks.Welcome.EmitAsync(ctx, h, data)                         // returns once written
id, err := tasks.Welcome.EmitAndWait(ctx, h, data)                       // blocks until it finishes
ids, err := h.EmitBatch(ctx, []jobs.BatchEntry{tasks.Welcome.Entry(a), tasks.Welcome.Entry(b)})

tasks.Welcome.Emit(h, data, jobs.EmitOptions{
	Delay:        time.Now().Add(time.Hour),
	Attempts:     5,
	RetryDelay:   time.Second,
	RetryBackoff: jobs.Exponential,   // 1s, 2s, 4s … capped at an hour
	Priority:     10,                 // higher runs first
})
```

### Retries

A handler that returns an error, panics or runs past its `Timeout` has failed. What happens next is the emit's to say:

| | |
|---|---|
| nothing | failed, once. The default |
| `Attempts: 3` | run again up to three times, `RetryDelay` apart — one second unless said |
| `RetryBackoff: jobs.Exponential` | the delay doubles each time: `RetryDelay`, ×2, ×4 … and stops growing at an hour |
| `Options.Retry.ShouldRetry` | process-wide: return false and the job fails now, whatever is left of its budget |
| return a `*jobs.ConfigError` | the handler's way to say this will never work; not retried |

Each attempt is its own record — `failed` with the error, then `delayed` until the next — so the management API shows every one, and each retry leaves a line on the job's log: `retrying — attempt 2, delay 200ms`. A retry is due at a time; it starts at the first poll after it, when a worker is free. `c.RetriedAttempts` is how many have gone before, and `c.RetryCount` how many are left.

A `Spec`'s `Attempts` is the default for a typed emit, so `Welcome.Emit(h, data)` retries as the job declares without the call saying so.

Inside a handler, the handler's own context is the emitter: `tasks.Welcome.Emit(c, data)`. Emitting by name works too — `h.Emit("user.welcome", data)` — and is what hound's `emit` is; it takes `any` and consults only its own options, so the `Spec`'s `Attempts` does not apply to it.

A job's id is the event plus a hash of the payload. Emitting the same thing twice is one job, not two: a double click, a retried request and a redelivered webhook cost nothing extra, and `EmitBatch` is safe to retry whole. Pass `EmitOptions.ID` to choose the id yourself.

`EmitAndWait` returns the job's error when it fails and a `*jobs.TimeoutError` when the wait runs out — which is not the job failing; it may still be queued. Without `Options.Broker` it sees only jobs this process ran.

## Cron

```go
var Digest = jobs.Define(jobs.Spec[jobs.None]{
	Name:   "digest.daily",
	Queue:  "scheduled",
	Repeat: jobs.Cron("0 9 * * *"),
	Handler: func(c *jobs.Context[jobs.None]) error { … },
})
```

Five fields, or six with seconds first; `@hourly`, `@daily`, `@weekly`, `@monthly`, `@yearly`; names for months and weekdays. A pattern fires in the server's local time.

Nothing emits a cron: `Start` writes the first tick and each run writes the next. Its id comes from the event alone, so ten replicas registering the same cron address one job and one of them runs each tick.

A tick missed while every worker was down is skipped and the next natural fire takes over. `jobs.Cron("0 9 * * *").WithCatchUp(true)` is for the job that must not skip — the missed tick runs as soon as a worker is back.

### Fanning out

A cron that does its work in a loop is one job that is two-thirds done when it fails. A cron that emits a job per item finishes at once, and each item has its own retries:

```go
var Sweep = jobs.Define(jobs.Spec[jobs.None]{
	Name:   "accounts.sweep",
	Queue:  "scheduled",
	Repeat: jobs.Cron("* * * * *"),
	Handler: func(c *jobs.Context[jobs.None]) error {
		tick := time.Now().Truncate(time.Minute).UnixMilli()
		for n := 1; n <= 10; n++ {
			tasks.Step.Emit(c, tasks.StepData{Tick: tick, N: n})
		}
		return nil
	},
})
```

`c.Emit` returns the id and writes behind it, so the loop does not wait on Redis. A job's place in line is its score — when it is due, less its `Priority` — and not the moment its write lands. Between jobs of equal priority emitted in the same millisecond the order is only roughly the order emitted: hound's tiebreaker is a ten-thousandth of a millisecond, a `float64` holding today's timestamps resolves 0.00024, so ten consecutive emits land on five scores and a tie goes by job id. When order matters, say so with `Priority`. `c.EmitBatch` with `tasks.Step.Entry(…)` writes all of them in one round trip and returns the error, for a tick that should fail when a step could not be queued. The tick is in the payload so that it is in the id: a tick that runs twice — a retry, a reclaim — emits the same ten jobs, not ten more.

`examples/toy_app/server/jobs/scheduled/fan_out.job.go` is this with one step given a `Priority`, one a `Delay`, two a retry budget, and a `Concurrency` of 2 on the step. One tick of it on Redis, four workers, 200 ms a step, milliseconds after the tick:

| started | step | |
|---|---|---|
| 252 | 8, 1 | the priority step takes a slot first, though seven were emitted ahead of it |
| 452, 653, 854 | 6 2, then 5 7, then 3 10 | a pair starts as the last finishes, in no fixed order |
| 1106 | 4, and 6 again | 6 failed at 652; 250 ms, then the next poll |
| 1357 | 5 again | failed at 853, `RetryDelay` 500 ms |
| 1861 | 6 a third time | failed again at 1307; exponential, so 500 ms |
| 3118 | 9 | `Delay` of 3 s |

Hound, given the same ten jobs on the same server, runs them the same way: 8 in the first pair, the rest in pairs in no fixed order, the same retries at the same distances.

**A full `Concurrency` limit is a wait.** A step that finds both slots taken goes back on the queue where it was, in one write, and the worker does not ask for it again until a slot comes free — then it claims one job for that slot, which is why the next pair starts within a millisecond or two of the last finishing rather than at the next poll. Nothing about a waiting job is kept in the worker: it is on the queue, where a restart or another worker finds it. Once a poll interval the queue is claimed from in full, for the jobs on it that some other handler could run; the ones still waiting are read and put back, two round trips each, so a job that shares a queue with a full handler waits no longer than it would on an idle queue.

Hound claims a waiting job and puts it back for as long as the handler is full, and this port did until it was counted. Ten 200 ms jobs two at a time on a 250 ms poll, by the server's count: 30,751 commands and 1.31 s then, 395 and 1.21 s now, 197 on a Hound of their own with `Options.Concurrency: 2`. A hundred 20 ms jobs: 75,533 then, 4,400 now. On the default 3 s poll the ten took 9.6 s and take 4.0 s, three of them the idle poll that found the jobs.

## Concurrency is goroutines

Every running job is a goroutine, and `Options.Concurrency` is how many there may be. They are scheduled across every core, so a handler that computes is given a core, not a turn. Sixteen jobs of 200 ms of CPU each, on a 16-thread machine:

| `Concurrency` | this package | hound, same jobs |
|---|---|---|
| 1 | 3,112 ms | 3,229 ms |
| 2 | 1,566 ms | |
| 4 | 794 ms | 3,217 ms |
| 8 | 442 ms | |
| 16 | 286 ms | 3,208 ms |

Hound's concurrency is how many handlers may be awaiting at once on one thread, which is everything a handler that waits on a network needs and nothing to one that computes. So the setting means more here: for work that waits, set it as high as what it waits on can take; for work that computes, about `runtime.NumCPU()`.

One Hound uses every core: there are no worker threads to start and no pool to size, and a second Hound on the same queues would only claim from them to feed the same cores. (A second one for a queue that needs a different limit is another matter — see [fanning out](#fanning-out).) More processes — on this machine or another, in Go or in Deno — are more workers on the same queue, and that is how it scales past one machine.

**Handlers run at the same time, so what they share needs a lock.** A map two handlers write, a counter they both add to: in hound that is safe by construction, here it is a data race, and `go test -race` will say so.

## What is guaranteed

A job is a record under a state key and a member of a sorted set whose score is the time it is due. There are no timers: a job due in an hour is a member the claim script will not see for an hour.

A worker claims due jobs atomically, runs them and records how each ended. One that dies mid-job leaves an entry in the processing set; the Reaper of whichever worker is alive returns it to the queue after `VisibilityTimeout`. So delivery is **at least once** — a handler has to tolerate running twice — and a job that kills its worker every time is failed after `MaxReclaims` rather than handed to the next worker forever.

A handler that panics is a failed job, not a dead worker. A payload that does not decode into the `Spec`'s type, or that its `Validate` refuses, fails without spending retries: it would be exactly as wrong on the next attempt.

## Throughput

`BenchmarkThroughput` in `core/jobs/bench_test.go` is ten thousand jobs: `EmitBatch` writes them, a worker starts, and the clock runs until the last one is recorded as completed. Nothing sleeps. The handler returns at once, except in the last row of each half, where it computes a SHA-256 of 256 KiB — 0.13 ms of one core. Jobs a second, the mean of three runs, on a Ryzen 7 5800H with Go 1.27.4 and Redis 8 in Docker on the same machine:

| storage | `Concurrency` | handler | 1 core | 10 cores |
|---|---|---|---|---|
| Redis | 1 | returns | 3,831 | 3,742 |
| Redis | 10 | returns | 14,383 | 14,151 |
| Redis | 100 | returns | 16,805 | 19,281 |
| Redis | 100, the job's own limit 10 | returns | 11,125 | 9,483 |
| Redis | 100 | SHA-256 | 5,130 | 16,592 |
| memory | 1 | returns | 34,972 | 34,410 |
| memory | 10 | returns | 34,470 | 35,353 |
| memory | 100 | returns | 35,757 | 48,774 |
| memory | 100, the job's own limit 10 | returns | 35,933 | 8,484 |
| memory | 100 | SHA-256 | 6,313 | 17,734 |

`EmitBatch` wrote the ten thousand at 80,000 a second to Redis and 140,000 to 160,000 to memory.

- **Over Redis, a handler that does nothing is limited by Redis, not by cores.** A job is six round trips on one connection, and one core sends them as fast as ten. What raises the rate is `Concurrency` — more round trips in flight at once — from 3,800 a second at 1 to 14,000 at 10; past that the server is the limit.
- **Cores count when the handler computes.** With 0.13 ms of real work in each job, ten cores drain 3.2 times what one does.
- **A job's own limit of 10 costs a quarter to a third** against ten workers with no limit (11,125 and 9,483, against 14,383 and 14,151): each freed slot is a claim of its own.
- **Memory is one mutex**, and sorts a queue again after each change to it. Ten thousand queued jobs behind a limit, on ten cores, are many small claims of a long queue: 8,484. It is the storage for tests and for an application that does not need its jobs to survive a restart.

```sh
go test -run '^$' -bench Throughput -benchtime 3x -cpu 1 ./core/jobs
REDIS_URL=redis://127.0.0.1:6379/15 go test -run '^$' -bench Throughput -benchtime 3x -cpu 10 ./core/jobs
```

One run for each core count: with `-cpu 1,10 -benchtime 1x` the first of the two is measured before `GOMAXPROCS` is set.

## Storage

`jobs.NewRedis("redis://user:pass@host:6379/0")` is a Redis client written against the standard library — one connection, RESP2, the dozen commands the engine uses, `rediss://` for TLS — so the framework's `go.mod` keeps its one dependency. Requests from every goroutine are written to the one socket in order and answered in order, which is how ioredis behaves under hound and why the round-trip counts below mean what they say. It has no cluster or sentinel support; an application that needs them, or already has a client, implements `jobs.Storage` over it. The interface is fourteen methods.

`jobs.NewMemory()` is the same contract in a map: for tests, and for an application whose jobs do not need to survive a restart.

### The round trips

The key layout and every command sequence are hound's, unchanged, so a Go worker and a Deno worker can share one Redis. `core/jobs/redis_test.go` asserts each sequence command for command; a change that adds one, splits a pipeline or reorders two writes fails there by name.

| operation | round trips |
|---|---|
| emit | 2 — a pipeline (state record + index), then the queue entry |
| emit a batch | 1 per 200 jobs — one `MULTI`/`EXEC` |
| a poll that finds nothing | 1 — the claim script |
| claim → run → complete | 6 for the first job of a poll; 4 for each further job claimed with it |
| a retry | 3 on top of the failure — record, queue entry, release |

Job ids and cron fire times are held to hound's own output as well: `testdata/hound_golden.json` is computed by hound's TypeScript, and `TestParityJobID` and `TestParityCronNext` compare against it.

## Middleware

```go
h.Use(func(c *jobs.Ctx, next func() error) error {
	start := time.Now()
	err := next()
	slog.Info("job", "name", c.Name, "took", time.Since(start), "err", err)
	return err
})
```

Around every handler on every queue. Tracing is already done — the next section — so do not open a span here.

## Tracing

A job is traced with no code in it. Each handler runs in a `job {name}` span through `core/observe`, and the span belongs to the trace that emitted the job: the emitting context's `traceparent` goes on the job record, inside a write the emit already makes, and the worker that claims it — this process or another — continues it.

```
POST /signup                      the request
└─ api Signup
   └─ job user.welcome            the job it emitted, on a worker, some seconds later
      ├─ db.get users
      └─ job mail.send            a job emitted from that handler
```

| | |
|---|---|
| a job joins its emitter's trace | `tasks.Welcome.EmitAsync(r.Context(), h, data)`, `EmitAndWait`, `EmitBatch`, and everything emitted from a handler's `c` |
| it starts a trace of its own | `Emit` outside a handler — fire-and-forget takes no context, so there is nothing to continue — and every tick of a cron |
| a retry | its own span, a child of the attempt before it, so one trace holds every attempt |

The span carries `howl.job`, `howl.job.id`, `howl.job.queue`, `howl.job.attempt` (1 for the first run), `howl.job.wait` (seconds between due and started), `howl.job.outcome` (`completed`, `retry` or `failed`) and `howl.job.data` — the payload, redacted the way a db filter is: its shape always, its values under `jobs.Options.Trace`, which is `observe.Safe` unless set to `observe.Full` or `observe.Off`. An email address is recorded in no mode.

With the [`otel` module](/docs/observability) the same spans are metrics:

| metric | |
|---|---|
| `howl.job.duration` | seconds, by `howl.job`, `howl.job.queue` and `howl.job.outcome` |
| `howl.job.wait` | seconds a job waited past its due time, by queue — the number that says whether to add workers |
| `howl.job.errors` | attempts that returned an error, by job, queue and outcome |
| `howl.job.queue.length`, `howl.job.queue.processing` | gauges by queue, after `otel.WatchJobs(h)`: two commands per queue per collection |

Nothing is written or read when nobody is tracing. The record keeps the trace id — `JobRecord.TraceID`, the emitter's while the job waits and the run's own once it has run — and that is what the dashboard links from.

## Management

```go
m := jobs.NewManagement(db, h)

jobs, _ := m.Jobs.Find(ctx, jobs.FindJobsOptions{Queue: "tasks", Status: jobs.Failed, Limit: 50})
job, _  := m.Jobs.Get(ctx, "tasks:"+id)
m.Jobs.Retry(ctx, key)     // also Pause, Resume, Promote, Delete
m.Queues.Pause(ctx, "tasks")  // also Resume, Reset, Stats, Find, Running
stop := m.OnFailed(func(f jobs.Finished) { … })
```

It reads the index sorted sets the engine maintains and never scans the keyspace. A job is addressed by `"{queue}:{jobId}"`.

## The dashboard

```go
jobs.Mount(mux, "/admin/jobs", jobs.Dashboard(jobs.DashboardOptions{
	Hound:    h,
	Guard:    adminOnly,                                 // required: func(http.Handler) http.Handler
	TraceURL: "https://jaeger.internal/trace/{traceId}", // optional
}))
```

An `http.Handler` with its page embedded in it: three files, 65 kB (18 kB gzipped), no templ, no wasm, no font and nothing from another origin. Mounting it is the whole installation, and where is yours to say: that one string is the only place the path appears, because every URL the page uses is relative. `jobs.Mount` takes it as configuration spells it — `admin/jobs`, `/admin/jobs` and `/admin/jobs/` are one place, and `""` or `/` is the root, for a dashboard with a port of its own — and is `mux.Handle(at+"/", http.StripPrefix(at, h))` with the two strings kept in step, which is all another router needs to be told. It takes a path, not a pattern: a method or a `{wildcard}` in it panics. A request for the path without its slash is redirected to the one with.

| | |
|---|---|
| Overview | whether anything is failing, said in a sentence; every finish of the last fifteen minutes in fifteen-second columns, failures on top; the failed jobs; each queue's counts with pause and resume; what just finished, live; the registered jobs and when each cron runs next |
| A queue's jobs | by status, newest first, a failed row carrying its last error |
| One job | payload, errors with their stacks, the lines `c.Log` wrote, retries used and left, its trace — and retry, run now, pause, resume, delete |
| Run a job | any registered job, or any event by name, with a payload typed by hand and delay, retries, backoff, priority and id; **Run again with changes** on a job opens it filled in |

**`Guard` is required**, and `Dashboard` panics without one. The page shows every payload and can delete a job, so "nobody thought about it" is not allowed to mean "everybody". It is ordinary middleware — the application's session check, `mw.Named("guard.admin", guard)`, basic auth. `jobs.Open` is the guard that lets everyone in, and exists so that an unguarded dashboard is something a reviewer can grep for. `ReadOnly: true` hides every action and answers one with a 403.

Two more locks, on by default. A request that changes anything must carry an `X-Hound-Dashboard` header: another site can make a browser send a POST here with the operator's cookies, but not add a header to it. And the page is served with a `Content-Security-Policy` that allows no inline script, because a payload and an error message are other people's text; the page builds every element from text nodes and never from markup.

**What it costs.** It reads through Management and only while a page is open and visible:

| | round trips |
|---|---|
| the overview, every 5 s | 1 + 7 per queue — 15 with two queues, 43 with six |
| a queue's job list, every 5 s while it is the open view | 6: the five status indexes, and the page's records in one pipeline |
| a job that finishes | none: the strip and the live list move from the event stream |

The strip and the live list are kept in the memory of the process that serves the page — a history in Redis would be a write per job, on the one path this package promised not to lengthen — so they begin when the process does, and see other processes' jobs only through a Broker, below.

**It counts a job once, where it is now.** `m.Queues.Stats` counts a job under every state it has a record in, so one that failed twice and then completed is a failed job and a completed one there. The dashboard's numbers and tabs go by the newest record: the failed tab is the jobs that need attention, and its length is the number on the overview.

## Over HTTP

```go
jobs.Mount(mux, "/hound", jobs.Gateway(jobs.GatewayOptions{
	Hound: h, Management: m, Auth: token,
}))
```

`Gateway` is an `http.Handler` with hound's routes, bodies and status codes: `POST /emit`, `/emit/batch`, `/emit/wait` (408 when the wait runs out), `GET /events` (server-sent job-finished events), `/health`, `/metrics` (Prometheus text) and `/management/*`. Mount it behind a token — the management half can delete a queue. `h.Listen(addr, m)` serves it standalone.

`jobs.NewClient(url, token)` is the other side, for a process with no Redis. It is typed by the job itself, so there is nothing to generate:

```go
client := jobs.NewClient("http://worker:8001", token)
id, err := tasks.Welcome.EmitAsync(ctx, client, tasks.WelcomeData{Email: "a@b.c"})
```

## Events between processes

```go
broker := jobs.NewBroker(db)
h := jobs.New(jobs.Options{DB: db, Broker: broker})
```

A `Broker` is Redis pub/sub: events to whoever is listening now, with no persistence and no replay. Given one, a Hound publishes each finished job, and `EmitAndWait`, `OnJobFinished` and the gateway's `/events` see jobs that another process ran. It is also usable on its own — `broker.Publish(channel, v)`, `broker.Subscribe(channel, fn)` — for anything that should be fast and may be lost.

## Where it differs from hound

- **A paused queue keeps its jobs.** Hound's processor acks a job claimed while its queue is paused; it is then in neither sorted set and never runs. Here it goes back to the queue, due when it was due, in the same single round trip — and the queue is then looked at once per poll interval, four round trips, until it is resumed.
- **A job waiting on a full `Concurrency` limit waits.** Hound claims it and puts it back until a slot is free — 30,751 commands for ten jobs — in two round trips with a moment between them when the job is in neither sorted set, and then acks it once more, which can take a job that has just been claimed again out of the processing set. Hound also puts it back one poll interval later than it was due, so a job that found the limit full once sits out up to 3 s with slots free. Here it goes back where it was, in one write, and is claimed when a slot comes free: 395 commands, and a worker killed at any point leaves every waiting job on the queue. Killed with `SIGKILL` at four moments with twenty jobs behind one slot, the loop lost 2, 0, 1 and 1 of them for good; this lost none, and the worker that took over ran each once.
- **A cron more often than every ten seconds keeps going.** Hound holds the lock that lets one worker schedule the next tick for nine tenths of the interval rounded up to a whole second, which under ten seconds is the whole interval; a tick that finishes a little sooner past its second than the one before finds it held and schedules nothing, and the cron stops until a restart. Of forty crons of `* * * * * *`, all forty had stopped within eight seconds. The lock is held in milliseconds here (`PX`, same key), and none do.
- **Handlers run in parallel.** A job is a goroutine, not a turn on one thread: `Concurrency: 16` ran sixteen CPU-bound jobs 11.2× faster than `Concurrency: 1`, where hound's stayed at 1.0×. State that handlers share needs a lock.
- **No global instance.** `jobs.New` returns a value; `Hound.create`'s singleton and `_reset` have no counterpart.
- **`Options.Context` replaces the `ctx` option**, and carries dependencies through `core/state`.
- **A timeout cancels the handler's context**, so work that honours it stops. Hound can only stop waiting.
- **Durations are `time.Duration`, instants `time.Time`** in the API; the stored record keeps hound's millisecond fields.
- **A `Spec`'s `Attempts` is the default for a typed emit.** By name, as in hound, an emit knows only its own options.
- **Not ported:** the Deno KV storage and the `ctx.socket` stub.
