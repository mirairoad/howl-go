package jobs

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GatewayOptions configure Gateway.
type GatewayOptions struct {
	Hound *Hound
	// Management enables /management/*. Without it those routes are 404.
	Management *Management
	// Auth, when set, is the token every request must carry as
	// Authorization: Bearer <token>.
	Auth string
	// MaxBodyBytes caps a request body. Default 1 MiB; a larger one is 413.
	MaxBodyBytes int64
	// CORS, when set, is the allowed origin — "*" for any. It is added to
	// every response, and OPTIONS preflights are answered before the auth
	// check, because a browser sends them without the Authorization header.
	CORS string
}

const (
	defaultMaxBodyBytes = 1 << 20
	// maxWait is the ceiling on /emit/wait, whatever the client asks for: a
	// held connection is a held connection.
	maxWait = 120 * time.Second
	// sseHeartbeat defeats idle-proxy timeouts and surfaces dead clients.
	sseHeartbeat = 15 * time.Second
)

// Gateway is a Hound over HTTP — for a process that has no Redis, or is not
// written in Go. It is an http.Handler, so it mounts where the application
// says:
//
//	mux.Handle("/hound/", http.StripPrefix("/hound", jobs.Gateway(jobs.GatewayOptions{Hound: h, Auth: token})))
//
// or stands alone with Hound.Listen. The routes, bodies and status codes are
// hound's:
//
//	GET  /                 the endpoint index
//	GET  /health           {"status":"ok"}
//	GET  /metrics          Prometheus text
//	GET  /events           server-sent job-finished events (?queue=)
//	POST /emit             {event, data?, options?}   → {jobId}
//	POST /emit/batch       [{event, data?, options?}] → {jobIds}
//	POST /emit/wait        holds the connection until the job finishes;
//	                       {jobId, status} — or 408 when the wait runs out
//
//	GET    /management/jobs                       ?queue= &status= &limit= &offset=
//	GET    /management/jobs/{queue}/{jobId}
//	DELETE /management/jobs/{queue}/{jobId}
//	POST   /management/jobs/{queue}/{jobId}/{pause|resume|promote|retry}
//	GET    /management/queues
//	GET    /management/queues/{queue}/stats
//	POST   /management/queues/{queue}/{pause|resume|reset}
//	POST   /management/reindex
func Gateway(o GatewayOptions) http.Handler {
	if o.Hound == nil {
		panic("jobs: Gateway needs GatewayOptions.Hound")
	}
	if o.MaxBodyBytes <= 0 {
		o.MaxBodyBytes = defaultMaxBodyBytes
	}
	return &gateway{o: o}
}

type gateway struct{ o GatewayOptions }

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

type errorBody struct {
	Error string `json:"error"`
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorBody{Error: msg})
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g.o.CORS != "" {
		w.Header().Set("Access-Control-Allow-Origin", g.o.CORS)
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Max-Age", "86400")
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}

	if g.o.Auth != "" {
		provided, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			provided = ""
		}
		// Constant time: a plain comparison stops at the first byte that
		// differs, and how long it took says how much of the token was right.
		if subtle.ConstantTimeCompare([]byte(provided), []byte(g.o.Auth)) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "Unauthorized")
			return
		}
	}

	// A handler that panics is a 500 with the reason, like any other error
	// here, rather than a dropped connection.
	defer func() {
		if rec := recover(); rec != nil {
			if rec == http.ErrAbortHandler {
				panic(rec)
			}
			writeError(w, http.StatusInternalServerError, fmt.Sprint(rec))
		}
	}()

	path := r.URL.Path
	if path == "" {
		path = "/"
	}
	h := g.o.Hound
	switch {
	case r.Method == http.MethodGet && path == "/":
		g.index(w)
	case r.Method == http.MethodGet && path == "/health":
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case r.Method == http.MethodGet && path == "/metrics":
		m, err := h.Metrics(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = io.WriteString(w, renderPrometheus(m))
	case r.Method == http.MethodGet && path == "/events":
		g.events(w, r)
	case r.Method == http.MethodPost && path == "/emit":
		g.emit(w, r)
	case r.Method == http.MethodPost && path == "/emit/batch":
		g.emitBatch(w, r)
	case r.Method == http.MethodPost && path == "/emit/wait":
		g.emitWait(w, r)
	case strings.HasPrefix(path, "/management"):
		if g.o.Management == nil {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		g.management(w, r)
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

func (g *gateway) index(w http.ResponseWriter) {
	endpoints := []string{
		"GET  /",
		"GET  /health",
		"GET  /metrics",
		"GET  /events",
		"POST /emit",
		"POST /emit/batch",
		"POST /emit/wait",
	}
	if g.o.Management != nil {
		endpoints = append(endpoints,
			"GET  /management/jobs",
			"GET  /management/jobs/:queue/:jobId",
			"DELETE /management/jobs/:queue/:jobId",
			"POST /management/jobs/:queue/:jobId/{pause|resume|promote|retry}",
			"GET  /management/queues",
			"GET  /management/queues/:queue/stats",
			"POST /management/queues/:queue/{pause|resume|reset}",
		)
	}
	writeJSON(w, http.StatusOK, map[string]any{"service": "hound-gateway", "endpoints": endpoints})
}

// emitBody is one job as a client sends it. Data stays raw: the job id is a
// hash of it, and a round trip through float64 would change a large integer.
type emitBody struct {
	Event   string          `json:"event"`
	Data    json.RawMessage `json:"data"`
	Options EmitOptions     `json:"options"`
}

// readBody reads a JSON body within the size cap. It has answered the request
// itself when ok is false.
func (g *gateway) readBody(w http.ResponseWriter, r *http.Request) (body []byte, ok bool) {
	tooLarge := func() {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body exceeds %d bytes", g.o.MaxBodyBytes))
	}
	if r.ContentLength > g.o.MaxBodyBytes {
		tooLarge()
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, g.o.MaxBodyBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return nil, false
	}
	if int64(len(body)) > g.o.MaxBodyBytes {
		tooLarge()
		return nil, false
	}
	if !json.Valid(body) {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return nil, false
	}
	return body, true
}

// readEmit reads one {event, data, options}. A body that is JSON but not an
// object has no event, and is told so.
func (g *gateway) readEmit(w http.ResponseWriter, r *http.Request) (emitBody, bool) {
	var b emitBody
	raw, ok := g.readBody(w, r)
	if !ok {
		return b, false
	}
	err := json.Unmarshal(raw, &b)
	if b.Event == "" {
		writeError(w, http.StatusBadRequest, "event is required")
		return b, false
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return b, false
	}
	return b, true
}

func (g *gateway) emit(w http.ResponseWriter, r *http.Request) {
	b, ok := g.readEmit(w, r)
	if !ok {
		return
	}
	id, err := g.o.Hound.EmitAsync(r.Context(), b.Event, b.Data, b.Options)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"jobId": id})
}

func (g *gateway) emitBatch(w http.ResponseWriter, r *http.Request) {
	raw, ok := g.readBody(w, r)
	if !ok {
		return
	}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || trimmed[0] != '[' {
		writeError(w, http.StatusBadRequest, "body must be an array")
		return
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		writeError(w, http.StatusBadRequest, "body must be an array")
		return
	}
	entries := make([]BatchEntry, len(items))
	for i, item := range items {
		var b emitBody
		err := json.Unmarshal(item, &b)
		if b.Event == "" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("jobs[%d].event is required", i))
			return
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("jobs[%d]: %v", i, err))
			return
		}
		entries[i] = BatchEntry{Event: b.Event, Data: b.Data, Options: b.Options}
	}
	ids, err := g.o.Hound.EmitBatch(r.Context(), entries)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string][]string{"jobIds": ids})
}

// waitResult is /emit/wait's answer: {jobId, status} when the job finished,
// {jobId, error} with a 408 when the wait did.
type waitResult struct {
	JobID  string `json:"jobId"`
	Status Status `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
}

func (g *gateway) emitWait(w http.ResponseWriter, r *http.Request) {
	b, ok := g.readEmit(w, r)
	if !ok {
		return
	}
	opts := b.Options
	if opts.Timeout <= 0 {
		opts.Timeout = 30 * time.Second
	}
	opts.Timeout = min(opts.Timeout, maxWait)
	// Pinned here, so the answer can name the job even when it failed.
	if opts.ID == "" {
		opts.ID = JobID(b.Event, rawJSON(b.Data))
	}

	_, err := g.o.Hound.EmitAndWait(r.Context(), b.Event, b.Data, opts)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, waitResult{JobID: opts.ID, Status: Completed})
	case IsTimeoutError(err):
		// The wait ran out, which is not the job failing: it may still be
		// queued, or running.
		writeJSON(w, http.StatusRequestTimeout, waitResult{JobID: opts.ID, Error: err.Error()})
	default:
		writeJSON(w, http.StatusOK, waitResult{JobID: opts.ID, Status: Failed, Error: err.Error()})
	}
}

// ─── Metrics ────────────────────────────────────────────────────────────────

var promEscaper = strings.NewReplacer(`"`, `\"`, `\`, `\\`)

func renderPrometheus(m Metrics) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# TYPE hound_uptime_seconds gauge\nhound_uptime_seconds %d\n", m.UptimeSeconds)
	series := func(name, kind string, value func(QueueMetrics) int64) {
		fmt.Fprintf(&b, "# TYPE %s %s\n", name, kind)
		for _, q := range m.Queues {
			fmt.Fprintf(&b, "%s{queue=\"%s\"} %d\n", name, promEscaper.Replace(q.Name), value(q))
		}
	}
	series("hound_queue_length", "gauge", func(q QueueMetrics) int64 { return q.Length })
	series("hound_jobs_processing", "gauge", func(q QueueMetrics) int64 { return q.Processing })
	series("hound_jobs_completed_total", "counter", func(q QueueMetrics) int64 { return q.Completed })
	series("hound_jobs_failed_total", "counter", func(q QueueMetrics) int64 { return q.Failed })
	return b.String()
}

// ─── Events ─────────────────────────────────────────────────────────────────

func (g *gateway) events(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	filter := r.URL.Query().Get("queue")

	// Subscribed before the greeting is written: a client that has read
	// ": connected" may emit at once, and must not miss that job. The
	// listener runs on the worker that finished it, so it must not wait on
	// this client's socket — it appends, and this goroutine writes.
	var (
		mu      sync.Mutex
		pending []Finished
		wake    = make(chan struct{}, 1)
	)
	unsubscribe := g.o.Hound.OnJobFinished(func(f Finished) {
		if filter != "" && f.Queue != filter {
			return
		}
		mu.Lock()
		pending = append(pending, f)
		mu.Unlock()
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	defer unsubscribe()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if _, err := io.WriteString(w, ": connected\n\n"); err != nil {
		return
	}
	if err := rc.Flush(); err != nil {
		return // a writer that cannot flush cannot stream
	}

	ping := time.NewTicker(sseHeartbeat)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
		case <-wake:
			mu.Lock()
			batch := pending
			pending = nil
			mu.Unlock()
			for _, f := range batch {
				data, _ := json.Marshal(f)
				if _, err := fmt.Fprintf(w, "event: job.finished\ndata: %s\n\n", data); err != nil {
					return
				}
			}
		}
		if err := rc.Flush(); err != nil {
			return
		}
	}
}

// ─── Management ─────────────────────────────────────────────────────────────

// queryInt reads a count the way hound's Number() does, so the same URL means
// the same page under both: "" is 0, and "2.0" and "1e2" are integers.
func queryInt(raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, true
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || f < 0 || f != math.Trunc(f) || f > 1<<31 {
		return 0, false
	}
	return int(f), true
}

func (g *gateway) management(w http.ResponseWriter, r *http.Request) {
	m, ctx := g.o.Management, r.Context()

	// Split the path as it was sent and decode each segment after, so a job
	// id containing an encoded slash is still one segment.
	rest := strings.TrimPrefix(strings.TrimPrefix(r.URL.EscapedPath(), "/management"), "/")
	var segs []string
	if rest != "" {
		segs = strings.Split(rest, "/")
		for i, s := range segs {
			if decoded, err := url.PathUnescape(s); err == nil {
				segs[i] = decoded
			}
		}
	}
	seg := func(i int) string {
		if i < len(segs) {
			return segs[i]
		}
		return ""
	}
	fail := func(err error) { writeError(w, http.StatusInternalServerError, err.Error()) }
	// The jobs API answers nil for a job that does not exist: a 404.
	jobOr404 := func(job *JobRecord, err error) {
		switch {
		case err != nil:
			fail(err)
		case job == nil:
			writeError(w, http.StatusNotFound, "job not found")
		default:
			writeJSON(w, http.StatusOK, job)
		}
	}
	done := func(err error) {
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}

	switch seg(0) {
	case "jobs":
		if r.Method == http.MethodGet && len(segs) == 1 {
			q := r.URL.Query()
			opts := FindJobsOptions{Queue: q.Get("queue"), Status: Status(q.Get("status"))}
			for _, param := range []string{"limit", "offset"} {
				if !q.Has(param) {
					continue
				}
				n, ok := queryInt(q.Get(param))
				if !ok {
					writeError(w, http.StatusBadRequest, param+" must be a non-negative integer")
					return
				}
				if param == "limit" {
					opts.Limit, opts.none = n, n == 0
				} else {
					opts.Offset = n
				}
			}
			jobs, err := m.Jobs.Find(ctx, opts)
			if err != nil {
				fail(err)
				return
			}
			writeJSON(w, http.StatusOK, jobs)
			return
		}

		queue, jobID, action := seg(1), seg(2), seg(3)
		if queue == "" || jobID == "" {
			writeError(w, http.StatusBadRequest, "missing queue or jobId in path")
			return
		}
		key := queue + ":" + jobID
		switch {
		case r.Method == http.MethodGet && action == "":
			jobOr404(m.Jobs.Get(ctx, key))
			return
		case r.Method == http.MethodDelete && action == "":
			deleted, err := m.Jobs.Delete(ctx, key)
			if err != nil {
				fail(err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]bool{"deleted": deleted})
			return
		case r.Method == http.MethodPost && action == "pause":
			jobOr404(m.Jobs.Pause(ctx, key))
			return
		case r.Method == http.MethodPost && action == "resume":
			jobOr404(m.Jobs.Resume(ctx, key))
			return
		case r.Method == http.MethodPost && action == "promote":
			jobOr404(m.Jobs.Promote(ctx, key))
			return
		case r.Method == http.MethodPost && action == "retry":
			jobOr404(m.Jobs.Retry(ctx, key))
			return
		}

	case "reindex":
		if r.Method == http.MethodPost {
			n, err := m.Reindex(ctx)
			if err != nil {
				fail(err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]int{"indexed": n})
			return
		}

	case "queues":
		if r.Method == http.MethodGet && len(segs) == 1 {
			queues, err := m.Queues.Find(ctx)
			if err != nil {
				fail(err)
				return
			}
			writeJSON(w, http.StatusOK, queues)
			return
		}
		queue, action := seg(1), seg(2)
		if queue == "" {
			writeError(w, http.StatusBadRequest, "missing queue in path")
			return
		}
		switch {
		case r.Method == http.MethodGet && action == "stats":
			stats, err := m.Queues.Stats(ctx, queue)
			if err != nil {
				fail(err)
				return
			}
			writeJSON(w, http.StatusOK, stats)
			return
		case r.Method == http.MethodPost && action == "pause":
			done(m.Queues.Pause(ctx, queue))
			return
		case r.Method == http.MethodPost && action == "resume":
			done(m.Queues.Resume(ctx, queue))
			return
		case r.Method == http.MethodPost && action == "reset":
			done(m.Queues.Reset(ctx, queue))
			return
		}
	}
	writeError(w, http.StatusNotFound, "not found")
}
