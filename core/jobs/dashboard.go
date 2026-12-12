package jobs

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// The dashboard is three static files and a handful of JSON routes, embedded
// so an application that mounts it ships nothing else: no templ, no wasm, no
// build step, no font, nothing fetched from another origin.
//
//go:embed dashboard/index.html dashboard/dashboard.css dashboard/dashboard.js
var dashboardFiles embed.FS

// DashboardOptions configure Dashboard.
type DashboardOptions struct {
	Hound *Hound
	// Management is what the dashboard reads and acts through. Default
	// NewManagement(Hound.DB(), Hound).
	Management *Management
	// Guard decides who may open the dashboard, and is required: it shows
	// every payload and can delete a queue, so "nobody thought about it" is
	// not allowed to mean "everybody". It is ordinary middleware — the
	// application's session check, mw.Named("guard.admin", guard), basic
	// auth. jobs.Open says, in the source, that there is none.
	Guard func(http.Handler) http.Handler
	// ReadOnly serves the dashboard for looking: every action is hidden, and
	// refused with a 403 if it is sent anyway.
	ReadOnly bool
	// Title names the application in the header. Default "Jobs".
	Title string
	// TraceURL turns a job's trace id into a link to the tracing backend. The
	// text {traceId} is replaced: "https://jaeger.internal/trace/{traceId}".
	// Without it the id is shown to copy.
	TraceURL string
	// MaxBodyBytes caps a request body. Default 1 MiB.
	MaxBodyBytes int64
}

// withSlash is the URL the request was made to with a slash on its path —
// from RequestURI, because StripPrefix has already taken the prefix off
// r.URL. It reports false when there is nothing to add one to.
func withSlash(r *http.Request) (string, bool) {
	u, err := url.ParseRequestURI(r.RequestURI)
	if err != nil || u.Path == "" || strings.HasSuffix(u.Path, "/") {
		return "", false
	}
	// One leading slash, whatever was sent: "//host/" in a Location header
	// is another site.
	to := "/" + strings.TrimLeft(u.EscapedPath(), "/") + "/"
	if u.RawQuery != "" {
		to += "?" + u.RawQuery
	}
	return to, true
}

// Open is the Guard that lets every request in. It exists so that an
// unguarded dashboard is something a reviewer can grep for.
func Open(next http.Handler) http.Handler { return next }

// dashboardHeader must be on every request that changes something. A form or
// an image on another site can make a browser send a POST here with the
// operator's cookies, but it cannot add a header without a CORS preflight,
// and this handler answers none.
const dashboardHeader = "X-Hound-Dashboard"

const (
	// runBin and runBins are the resolution and the reach of the run strip:
	// sixty columns of fifteen seconds is the last quarter of an hour.
	runBin  = 15 * time.Second
	runBins = 60
	// recentRuns is how many finished jobs the live list is seeded with.
	recentRuns = 40
)

// Dashboard is the operator's view of a Hound: what is queued, what is
// running, what failed and why, and a form to run a job with a payload typed
// by hand. It is an http.Handler, mounted where the application says:
//
//	jobs.Mount(mux, "/admin/jobs", jobs.Dashboard(jobs.DashboardOptions{
//	    Hound: h,
//	    Guard: adminOnly,
//	}))
//
// The path is the application's to choose and that string is the whole of
// it: every URL the page uses is relative, so nothing else knows where it is
// mounted. Under another router, strip the prefix and it works the same; a
// request for the path without its slash is redirected to the one with.
//
// It reads through Management — the index sorted sets, never the keyspace —
// and only while a page is open. Nothing here is on the path of a job.
func Dashboard(o DashboardOptions) http.Handler {
	if o.Hound == nil {
		panic("jobs: Dashboard needs DashboardOptions.Hound")
	}
	if o.Guard == nil {
		panic("jobs: Dashboard needs DashboardOptions.Guard — the middleware that decides who may open it. " +
			"Pass jobs.Open to serve it to anyone who can reach the URL.")
	}
	if o.Management == nil {
		o.Management = NewManagement(o.Hound.DB(), o.Hound)
	}
	if o.MaxBodyBytes <= 0 {
		o.MaxBodyBytes = defaultMaxBodyBytes
	}
	if o.Title == "" {
		o.Title = "Jobs"
	}
	d := &dashboard{
		o:      o,
		api:    &gateway{o: GatewayOptions{Hound: o.Hound, Management: o.Management, MaxBodyBytes: o.MaxBodyBytes}},
		assets: map[string]dashboardAsset{},
	}
	for path, kind := range map[string]string{
		"index.html":    "text/html; charset=utf-8",
		"dashboard.css": "text/css; charset=utf-8",
		"dashboard.js":  "text/javascript; charset=utf-8",
	} {
		body, err := dashboardFiles.ReadFile("dashboard/" + path)
		if err != nil {
			panic(err) // the file is embedded: this is a build that lost it
		}
		sum := sha256.Sum256(body)
		d.assets[path] = dashboardAsset{body: body, kind: kind, etag: `"` + hex.EncodeToString(sum[:8]) + `"`}
	}
	// Subscribed for the life of the process, like the handler itself: the
	// strip has to hold the minutes before anyone opened the page.
	o.Hound.OnJobFinished(d.runs.add)
	return o.Guard(d)
}

type dashboardAsset struct {
	body []byte
	kind string
	etag string
}

type dashboard struct {
	o      DashboardOptions
	api    *gateway
	assets map[string]dashboardAsset
	runs   runLog
}

// runLog is what finished lately, kept in this process: counts per fifteen
// seconds for the strip, and the last few jobs for the list. In memory on
// purpose — a history in Redis would be a write per job, on the one path this
// package promised not to lengthen.
type runLog struct {
	mu   sync.Mutex
	bins [runBins]runBinCount
	last []recentRun // newest last, at most recentRuns
}

type runBinCount struct {
	slot              int64 // which fifteen seconds since the epoch this bin holds
	completed, failed int
}

type recentRun struct {
	Finished
	At int64 `json:"at"`
}

func (l *runLog) add(f Finished) {
	now := time.Now()
	slot := now.UnixNano() / int64(runBin)
	l.mu.Lock()
	defer l.mu.Unlock()
	b := &l.bins[slot%runBins]
	if b.slot != slot {
		*b = runBinCount{slot: slot}
	}
	if f.Status == Failed {
		b.failed++
	} else {
		b.completed++
	}
	l.last = append(l.last, recentRun{Finished: f, At: now.UnixMilli()})
	if len(l.last) > recentRuns {
		l.last = l.last[len(l.last)-recentRuns:]
	}
}

type dashboardRuns struct {
	// Start is the beginning of the first bin, epoch milliseconds.
	Start      int64 `json:"start"`
	BinSeconds int   `json:"binSeconds"`
	Completed  []int `json:"completed"`
	Failed     []int `json:"failed"`
}

func (l *runLog) snapshot(now time.Time) (dashboardRuns, []recentRun) {
	slot := now.UnixNano() / int64(runBin)
	first := slot - runBins + 1
	runs := dashboardRuns{
		Start:      first * int64(runBin/time.Millisecond),
		BinSeconds: int(runBin / time.Second),
		Completed:  make([]int, runBins),
		Failed:     make([]int, runBins),
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range runBins {
		s := first + int64(i)
		// A bin written a lap ago holds a different quarter-minute: zero.
		if b := l.bins[s%runBins]; b.slot == s {
			runs.Completed[i], runs.Failed[i] = b.completed, b.failed
		}
	}
	recent := make([]recentRun, len(l.last))
	for i, r := range l.last {
		recent[len(l.last)-1-i] = r // newest first
	}
	return runs, recent
}

func (d *dashboard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if path == "" {
		// The mount point without its slash. ServeMux redirects that itself
		// for a "/admin/jobs/" pattern, but not when the application also
		// registers "/admin/jobs", and not under another router. Served here
		// the page would be a 200 whose stylesheet and script resolve one
		// directory up and 404, so it is sent to where they resolve.
		if to, ok := withSlash(r); ok && read {
			http.Redirect(w, r, to, http.StatusTemporaryRedirect)
			return
		}
		path = "/"
	}
	if !read {
		if r.Header.Get(dashboardHeader) == "" {
			writeError(w, http.StatusForbidden, "missing "+dashboardHeader+" header")
			return
		}
		if d.o.ReadOnly {
			writeError(w, http.StatusForbidden, "this dashboard is read-only")
			return
		}
	}

	// A panic below is a 500 with the reason, as it is in the gateway.
	defer func() {
		if rec := recover(); rec != nil {
			if rec == http.ErrAbortHandler {
				panic(rec)
			}
			writeError(w, http.StatusInternalServerError, "internal error")
			d.o.Hound.log.Error("jobs: dashboard handler panicked", "panic", rec, "path", path)
		}
	}()

	switch {
	case read && path == "/":
		d.asset(w, r, "index.html")
	case read && (path == "/dashboard.css" || path == "/dashboard.js"):
		d.asset(w, r, path[1:])
	case read && path == "/api/overview":
		d.overview(w, r)
	case read && path == "/api/events":
		d.api.events(w, r)
	case r.Method == http.MethodPost && path == "/api/emit":
		d.api.emit(w, r)
	case read && path == "/api/jobs":
		d.jobs(w, r)
	case strings.HasPrefix(path, "/api/jobs/") || strings.HasPrefix(path, "/api/queues/"):
		// The management routes are the gateway's, under this handler's
		// guard instead of a bearer token. The escaped path goes with it: a
		// job id may hold an encoded slash.
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/management" + strings.TrimPrefix(path, "/api")
		r2.URL.RawPath = "/management" + strings.TrimPrefix(r.URL.EscapedPath(), "/api")
		d.api.management(w, r2)
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

func (d *dashboard) asset(w http.ResponseWriter, r *http.Request, name string) {
	a := d.assets[name]
	h := w.Header()
	h.Set("Content-Type", a.kind)
	// Revalidated on every load and answered 304: an upgraded binary serves
	// its new page at once, and an unchanged one sends no body.
	h.Set("Cache-Control", "no-cache")
	h.Set("ETag", a.etag)
	h.Set("X-Content-Type-Options", "nosniff")
	if name == "index.html" {
		// Payloads and error messages are other people's text. The page
		// never writes them as markup; this is the second lock on that door.
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("Referrer-Policy", "no-referrer")
	}
	if r.Header.Get("If-None-Match") == a.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(a.body)
	}
}

type dashboardQueue struct {
	Name   string `json:"name"`
	Paused bool   `json:"paused"`
	QueueStats
}

type dashboardJob struct {
	Registration
	// NextRun is when a cron is next due, epoch milliseconds.
	NextRun int64 `json:"nextRun,omitempty"`
}

type dashboardOverview struct {
	Title         string           `json:"title"`
	ReadOnly      bool             `json:"readOnly"`
	TraceURL      string           `json:"traceUrl,omitempty"`
	Now           int64            `json:"now"`
	UptimeSeconds int64            `json:"uptimeSeconds"`
	Running       bool             `json:"running"`
	Concurrency   int              `json:"concurrency"`
	Queues        []dashboardQueue `json:"queues"`
	Jobs          []dashboardJob   `json:"jobs"`
	Runs          dashboardRuns    `json:"runs"`
	Recent        []recentRun      `json:"recent"`
}

// overview is everything the first screen shows, in one response. Against
// Redis it is one read of the queue registry and seven commands per queue —
// paused, length and the five status indexes — sent while the page is
// visible and never otherwise.
func (d *dashboard) overview(w http.ResponseWriter, r *http.Request) {
	h, ctx, now := d.o.Hound, r.Context(), time.Now()

	found, err := d.o.Management.Queues.Find(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// A queue with a handler and no job yet is not in the registry, and is
	// still a queue the operator expects to see.
	paused := map[string]bool{}
	names := map[string]bool{}
	for _, q := range found {
		names[q.Name], paused[q.Name] = true, q.Paused
	}
	registered := h.Registered()
	for _, reg := range registered {
		names[reg.Queue] = true
	}
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)

	out := dashboardOverview{
		Title:         d.o.Title,
		ReadOnly:      d.o.ReadOnly,
		TraceURL:      d.o.TraceURL,
		Now:           now.UnixMilli(),
		UptimeSeconds: int64(now.Sub(h.startedAt) / time.Second),
		Concurrency:   max(h.o.Concurrency, 1),
		Queues:        make([]dashboardQueue, len(sorted)),
		Jobs:          make([]dashboardJob, len(registered)),
	}
	h.mu.RLock()
	out.Running = h.started
	h.mu.RUnlock()

	errs := make([]error, len(sorted))
	var wg sync.WaitGroup
	for i, name := range sorted {
		out.Queues[i] = dashboardQueue{Name: name, Paused: paused[name]}
		wg.Go(func() {
			out.Queues[i].QueueStats, errs[i] = d.o.Management.Jobs.current(ctx, name)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	for i, reg := range registered {
		out.Jobs[i] = dashboardJob{Registration: reg}
		if reg.Cron != "" {
			if next, err := nextCron(reg.Cron, now); err == nil {
				out.Jobs[i].NextRun = next
			}
		}
	}
	out.Runs, out.Recent = d.runs.snapshot(now)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// jobs is the list behind every tab. Unlike the gateway's, a status here is
// the state a job is in now, so the failed tab is the jobs that need
// attention and its length is the number on the overview.
func (d *dashboard) jobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	opts := FindJobsOptions{Queue: q.Get("queue"), Status: Status(q.Get("status")), current: true}
	limit, ok := queryInt(q.Get("limit"))
	offset, ok2 := queryInt(q.Get("offset"))
	if !ok || !ok2 {
		writeError(w, http.StatusBadRequest, "limit and offset must be non-negative integers")
		return
	}
	// A page, always: this is a browser asking, and "everything" is a
	// response nobody will scroll.
	if limit == 0 || limit > 500 {
		limit = 500
	}
	opts.Limit, opts.Offset = limit, offset
	found, err := d.o.Management.Jobs.Find(r.Context(), opts)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, found)
}
