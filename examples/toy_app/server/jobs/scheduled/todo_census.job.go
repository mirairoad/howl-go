package scheduled

import (
	"log/slog"

	"github.com/mirairoad/howl-go/core/jobs"
	"github.com/mirairoad/howl-go/core/state"
	appstore "github.com/mirairoad/howl-go/examples/toy_app/client/store"
)

// TodoCensus runs every minute. Nothing emits it: Repeat is the whole
// schedule, and Start writes the first tick.
//
// Its job id comes from the event alone, so ten replicas registering this
// cron address one job and one of them runs each tick. A tick missed while
// every worker was down is skipped, not replayed — WithCatchUp(true) on the
// Repeat is how a job that must not skip says so.
var TodoCensus = jobs.Define(jobs.Spec[jobs.None]{
	Name:   "todo.census",
	Queue:  "scheduled",
	Repeat: jobs.Cron("* * * * *"),
	Handler: func(c *jobs.Context[jobs.None]) error {
		todos := state.Get[*appstore.Store](c.Context())
		slog.InfoContext(c.Context(), "todo census", "total", todos.Count())
		return nil
	},
})
