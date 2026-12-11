package scheduled

import (
	"log/slog"
	"time"

	"github.com/mirairoad/howl-go/core/jobs"
	"github.com/mirairoad/howl-go/examples/toy_app/server/jobs/tasks"
)

// FanOut is a cron whose whole job is to make other jobs: every minute it
// loops ten times and emits a tasks.FanOutStep each time. It is the shape of
// "each night, for every account, …" — the tick is cheap and finishes at once,
// and the work is ten jobs with their own retries, not one job that is
// two-thirds done when it fails.
//
// The ten are not emitted alike, to show what an emit can ask for:
//
//	8  Priority      runs before steps emitted ahead of it
//	9  Delay         held for three seconds
//	5  retry, fixed  fails once, runs again 500ms later
//	6  retry, exp.   fails twice, runs again after 250ms, then 500ms
//	*  the rest      two at a time, in roughly the order emitted
var FanOut = jobs.Define(jobs.Spec[jobs.None]{
	Name:   "fanout.tick",
	Queue:  "scheduled",
	Repeat: jobs.Cron("* * * * *"),
	Handler: func(c *jobs.Context[jobs.None]) error {
		// The minute, not the instant: if this tick is ever run twice — a
		// retry, a reclaim after a crash — the steps it emits have the ids
		// they had the first time, and are the same ten jobs.
		tick := time.Now().Truncate(time.Minute).UnixMilli()

		for n := 1; n <= 10; n++ {
			data := tasks.FanOutStepData{Tick: tick, N: n}
			var opts jobs.EmitOptions
			switch n {
			case 8:
				opts.Priority = 10
			case 9:
				opts.Delay = time.Now().Add(3 * time.Second)
			case 5:
				data.FailTimes = 1
				opts.Attempts, opts.RetryDelay = 1, 500*time.Millisecond
			case 6:
				data.FailTimes = 2
				opts.Attempts, opts.RetryDelay, opts.RetryBackoff = 2, 250*time.Millisecond, jobs.Exponential
			}
			// Emit does not wait for Redis: it returns the id and writes
			// behind it, so the loop costs this handler nothing. A step's
			// place in line is its score, set here, not the moment its
			// write lands. When the handler should fail if a step could not
			// be queued, c.EmitBatch with tasks.FanOutStep.Entry(data, opts)
			// writes all ten in one round trip and returns the error.
			tasks.FanOutStep.Emit(c, data, opts)
		}
		slog.InfoContext(c.Context(), "fan-out tick", "steps", 10)
		return nil
	},
})
