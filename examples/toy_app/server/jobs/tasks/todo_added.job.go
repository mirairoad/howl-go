package tasks

import (
	"log/slog"

	"github.com/mirairoad/howl-go/core/jobs"
	"github.com/mirairoad/howl-go/core/state"
	appstore "github.com/mirairoad/howl-go/examples/toy_app/client/store"
)

// TodoAddedData is the payload, and the whole contract: TodoAdded.Emit takes
// one of these or does not compile, and the handler is handed one already
// decoded.
type TodoAddedData struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
}

// TodoAdded runs after a todo is created — the place for whatever should not
// hold up the response: an email, a webhook, a search index. Here it only says
// so, which is enough to watch a job leave the request and arrive on a worker.
//
// The id is a hash of the event and the payload, so the same todo emitted
// twice is one job. Attempts is the retry budget: fail twice and it is
// recorded as failed, with both errors, for the management API to show.
var TodoAdded = jobs.Define(jobs.Spec[TodoAddedData]{
	Name:     "todo.added",
	Queue:    "tasks",
	Attempts: 2,
	Handler: func(c *jobs.Context[TodoAddedData]) error {
		// boot put the store on Options.Context; every handler's context
		// derives from it.
		todos := state.Get[*appstore.Store](c.Context())
		c.Log("indexed")
		slog.InfoContext(c.Context(), "todo added", "job", c.ID, "todo", c.Data.ID, "text", c.Data.Text, "total", todos.Count())
		return nil
	},
})
