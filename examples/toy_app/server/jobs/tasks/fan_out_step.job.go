package tasks

import (
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/mirairoad/howl-go/core/jobs"
)

// FanOutStepData is one unit of the work scheduled.FanOut hands out.
type FanOutStepData struct {
	// Tick is the minute the cron ran in. It is in the payload so that it is
	// in the id: the same step of the same tick is one job however many times
	// it is emitted, and the next tick's step is another.
	Tick int64 `json:"tick"`
	N    int   `json:"n"`
	// FailTimes makes the first attempts fail, which is how the example shows
	// a retry without waiting for something to break.
	FailTimes int `json:"failTimes,omitempty"`
}

// stepsRunning is only here to be logged: it is what shows the cap below
// holding.
var stepsRunning atomic.Int64

// FanOutStep is the job a cron spawns many of.
//
// Concurrency is the limit for this job alone. The queue runs four jobs at a
// time (Options.Concurrency in boot); of those, at most two may be steps. The
// two slots go to steps in the order they were claimed, so a step emitted
// with a Priority gets one first. A step that finds both taken does not wait
// holding a worker: it goes back on the queue and the worker takes something
// else.
//
// It is claimed again at once, though, and again, until a slot is free. That
// is what makes the next step start the moment one finishes, and on Redis it
// is not cheap: this fan-out is about 45,000 commands a tick with the limit
// and about 500 without. A limit is for the job that must not crowd out the
// others, not a way to pace a queue.
var FanOutStep = jobs.Define(jobs.Spec[FanOutStepData]{
	Name:        "fanout.step",
	Queue:       "tasks",
	Concurrency: 2,
	Handler: func(c *jobs.Context[FanOutStepData]) error {
		running := stepsRunning.Add(1)
		defer stepsRunning.Add(-1)

		log := slog.With("n", c.Data.N, "attempt", c.RetriedAttempts+1, "running", running)
		// The work. Long enough that ten of them overlap.
		select {
		case <-time.After(200 * time.Millisecond):
		case <-c.Context().Done():
			return c.Context().Err()
		}
		if c.RetriedAttempts < c.Data.FailTimes {
			log.WarnContext(c.Context(), "fan-out step failed")
			return fmt.Errorf("step %d: attempt %d of %d fails on purpose", c.Data.N, c.RetriedAttempts+1, c.Data.FailTimes+1)
		}
		log.InfoContext(c.Context(), "fan-out step done")
		return nil
	},
})
