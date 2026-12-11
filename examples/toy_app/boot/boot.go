// Package boot assembles the application. It exists because two binaries need
// the identical app — the server in main.go and the desktop shell in desktop/ —
// and the only difference between them is how the listener is opened.
package boot

import (
	"context"
	"log"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"time"

	"github.com/mirairoad/howl-go/core/api"
	"github.com/mirairoad/howl-go/core/app"
	"github.com/mirairoad/howl-go/core/jobs"
	"github.com/mirairoad/howl-go/core/mw"
	"github.com/mirairoad/howl-go/core/state"
	"github.com/mirairoad/howl-go/examples/toy_app/client"
	"github.com/mirairoad/howl-go/examples/toy_app/client/pages"
	"github.com/mirairoad/howl-go/examples/toy_app/client/store"
	"github.com/mirairoad/howl-go/examples/toy_app/client/ui"
	"github.com/mirairoad/howl-go/examples/toy_app/server/apis"
	apistore "github.com/mirairoad/howl-go/examples/toy_app/server/apis/store"
	jobsdir "github.com/mirairoad/howl-go/examples/toy_app/server/jobs"
	"github.com/mirairoad/howl-go/examples/toy_app/server/jobs/tasks"
)

var db = store.New()

// queue is the application's job queue: server/jobs, one file per job,
// generated into jobs_gen.go and registered here in one line.
//
// It is built with the package and started by main — not by New, because a
// static export and every test build this same application, and neither should
// be running a cron. Until Start, an emit simply queues.
var queue = newQueue()

// Jobs is the queue, for main to Start and for anything else that emits.
func Jobs() *jobs.Hound { return queue }

func newQueue() *jobs.Hound {
	// In memory unless told otherwise, so the example runs with nothing
	// installed. A job that has to survive a restart needs Redis, and that is
	// the only line that changes.
	var storage jobs.Storage = jobs.NewMemory()
	if url := os.Getenv("REDIS_URL"); url != "" {
		redis, err := jobs.NewRedis(url)
		if err != nil {
			log.Fatal(err)
		}
		storage = redis
	}
	h := jobs.New(jobs.Options{
		DB: storage,
		// What handlers need, they read back with state.Get — a job has no
		// request to carry it.
		Context:     state.With(context.Background(), db),
		Concurrency: 4,
		// The longest an emitted job waits on an idle queue. The default is
		// 3s, sized for a Redis that bills by the command; polling memory
		// costs nothing.
		PollInterval: 250 * time.Millisecond,
		JobStateTTL:  time.Hour,
	})
	return h.Register(jobsdir.FsJobs()...)
}

// Data is the application's contribution to every render's context. Pages take
// no arguments — the generated table needs one uniform signature — so this is
// how they receive everything. Exported for wasm/render's test, which renders
// each .client route from this context and from the browser's payload and
// requires the two to agree.
func Data(ctx context.Context, path string) context.Context {
	ctx = store.WithMetrics(ctx, apistore.Metrics())
	ctx = store.WithTodos(ctx, db.Snapshot())
	return store.WithMeta(ctx, store.Meta{
		RenderedAt: time.Now().Format("15:04:05.000"),
		GoVersion:  runtime.Version(),
		Region:     "us-east-1",
	})
}

// New returns the application and the handler to serve it with. Pass the
// handler to a.Listen for a server, or to a.Serve for a listener you opened
// yourself.
func New() (*app.App, http.Handler) {
	db.Add("render the same component three ways")
	db.Add("keep island state across navigation")

	a := app.New(app.Config{
		Routes:   pages.FsClientRoutes(),
		Shell:    pages.App,
		NotFound: pages.NotFound,
		Public:   client.Public(),
		Data:     Data,
		// The browser fetches this once before its first local render and
		// hands it to the wasm renderer. Omit it and no fetch happens.
		ClientData: "/api/metrics",
		// Runtime values are serialized from this server process and restored
		// into the wasm render context. The component never calls time.Now or
		// runtime.Version itself, so SSR and local navigation see the same value.
		Bootstrap: func(ctx context.Context, _ string) any {
			return store.MetaFrom(ctx)
		},
		// Outermost first. Ordinary net/http decorators — nothing here knows
		// about templ, routes or this application.
		Use: []mw.Middleware{
			mw.RequestID,
			mw.LogWith(mw.LogOptions{Callers: true, Skip: mw.SkipNoise}),
			mw.Recover(nil),
			mw.Compress{}.Handler,
		},
	})

	mux := a.Mux()

	// The JSON API lives in server/apis, one file per endpoint, generated into
	// apis_gen.go and into the typed client the pages call. Registering it is
	// two lines and there is no URL string in this file any more.
	apistore.Use(db)
	api.Register(mux, api.Config{}, apis.FsApiRoutes()...)

	// Fragment API: the body is a rendered <li>, not JSON — the no-wasm path.
	mux.HandleFunc("POST /api/todos", func(w http.ResponseWriter, r *http.Request) {
		text := r.FormValue("text")
		if text == "" {
			http.Error(w, "text required", http.StatusBadRequest)
			return
		}
		t := db.Add(text)
		// Returns at once; the two writes happen behind it and the work
		// happens on a worker. Typed by the job itself: this takes a
		// TodoAddedData or does not compile.
		tasks.TodoAdded.Emit(queue, tasks.TodoAddedData{ID: t.ID, Text: t.Text})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Todo-Count", strconv.Itoa(db.Count()))
		if err := ui.TodoItem(t).Render(r.Context(), w); err != nil {
			log.Printf("render todo: %v", err)
		}
	})

	mux.HandleFunc("DELETE /api/todos/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(r.PathValue("id"))
		if err != nil {
			http.Error(w, "bad id", http.StatusBadRequest)
			return
		}
		db.Del(id)
		w.Header().Set("X-Todo-Count", strconv.Itoa(db.Count()))
		w.WriteHeader(http.StatusNoContent)
	})

	// The queue over HTTP — emit, wait, list, pause, retry — for a process
	// without Redis and for a dashboard. Mounted only behind a token: the
	// management half can delete a queue.
	if token := os.Getenv("HOUND_TOKEN"); token != "" {
		mux.Handle("/hound/", http.StripPrefix("/hound", jobs.Gateway(jobs.GatewayOptions{
			Hound:      queue,
			Management: jobs.NewManagement(queue.DB(), queue),
			Auth:       token,
		})))
	}

	// The operator's view of the same queue: what is waiting, what failed
	// and why, and a form to run a job by hand. Guard is required, and an
	// example has no users to ask about — so it checks the one thing it can.
	mux.Handle("/admin/jobs/", http.StripPrefix("/admin/jobs", jobs.Dashboard(jobs.DashboardOptions{
		Hound: queue,
		Title: "toy_app",
		Guard: loopbackOnly,
		// With tracing on, a job's trace id becomes a link into the backend.
		TraceURL: os.Getenv("TRACE_URL"),
	})))

	return a, mux
}

// loopbackOnly is the jobs dashboard's guard: a request from this machine, or
// a 404. It reads the socket's address, so it is only right while nothing
// proxies to this process — an application with users passes its session
// check here instead.
func loopbackOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
