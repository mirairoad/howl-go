// Package jobs is a job queue: durable background work, delays, retries, cron
// and crash recovery, on Redis.
//
// It is a port of hound (github.com/hushkey-app/hound), and the port is
// deliberately a narrow one. The storage layout and every command sequence
// that touches it are hound's, unchanged — the same keys, the same pipelines,
// the same single Lua script, the same number of round trips for each
// operation — so a Go worker and a Deno worker can share one Redis, and so the
// numbers hound was tuned to still hold here. What changed is the surface, and
// only where Go says something different from TypeScript:
//
//	hound                                 this package
//	─────────────────────────────────     ─────────────────────────────────────
//	defineJob(event, handler, options)    jobs.Define(jobs.Spec[D]{Name: event, …})
//	Hound.create({ db, … })               jobs.New(jobs.Options{DB: db, …})
//	hound.on / emit / emitAsync / …       h.On / Emit / EmitAsync / EmitAndWait / EmitBatch
//	jobDirs + generated job map           server/jobs/**/*.job.go + fsjobs → FsJobs()
//	generated typed client                jobs.Client, typed by the Job itself
//	new HoundManagement({ db, hound })    jobs.NewManagement(db, h)
//	new Broker({ pub })                   jobs.NewBroker(db)
//	InMemoryStorage                       jobs.NewMemory()
//	ioredis                               jobs.NewRedis(url) — or any Storage
//
// # An application
//
// Jobs live under server/jobs, one per file, and the file name ends .job.go:
//
//	// server/jobs/tasks/welcome.job.go
//	package tasks
//
//	type WelcomeData struct{ Email string `json:"email"` }
//
//	var Welcome = jobs.Define(jobs.Spec[WelcomeData]{
//	    Name:     "user.welcome",
//	    Queue:    "tasks",
//	    Attempts: 3,
//	    Handler: func(c *jobs.Context[WelcomeData]) error {
//	        c.Log("mailing " + c.Data.Email)
//	        return mailer.Send(c.Context(), c.Data.Email)
//	    },
//	})
//
// fsjobs crawls the tree and writes server/jobs/jobs_gen.go, whose FsJobs()
// is every Definition in it. Boot registers them and starts the workers:
//
//	db, _ := jobs.NewRedis(os.Getenv("REDIS_URL"))
//	h := jobs.New(jobs.Options{DB: db, Concurrency: 10, JobStateTTL: 24 * time.Hour})
//	h.Register(jobsdir.FsJobs()...)
//	if err := h.Start(ctx); err != nil { … }
//
// and anything that can reach h emits, typed:
//
//	tasks.Welcome.Emit(h, tasks.WelcomeData{Email: "a@b.c"})
//
// # What a job is
//
// A job is a record under a state key and a member of a sorted set whose
// score is the time it is due. There are no timers: a job due in an hour is a
// member the claim script will not see for an hour. Its id is a hash of the
// event and the payload, so emitting the same thing twice is one job — which
// is what makes EmitBatch safe to retry and a cron safe to register from every
// replica.
//
// A worker claims due jobs atomically, runs them, and records how each ended.
// One that dies mid-job leaves an entry in the processing set, and the Reaper
// of whichever worker is alive puts it back after Options.VisibilityTimeout —
// so delivery is at-least-once, and a handler has to tolerate running twice.
//
// Tracing is done: each handler runs in a "job {name}" span through
// core/observe, in the trace of whatever emitted the job with a context. Do
// not open one yourself.
//
// Dashboard is the operator's view of all of it — what is queued, what failed
// and why, and a form to run a job by hand — as one http.Handler.
package jobs
