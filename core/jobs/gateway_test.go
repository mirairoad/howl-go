package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// ─── Helpers ────────────────────────────────────────────────────────────────

type gwResponse struct {
	status int
	header http.Header
	body   []byte
}

// gwDo sends one request. A string body goes out as it is — that is how a
// test sends something that is not JSON — and anything else is marshalled.
func gwDo(t *testing.T, method, url string, body any, headers ...string) gwResponse {
	t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	case io.Reader:
		rd = b
	default:
		rd = strings.NewReader(mustJSON(t, b))
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("%s %s: reading the body: %v", method, url, err)
	}
	return gwResponse{status: res.StatusCode, header: res.Header, body: raw}
}

func gwGet(t *testing.T, url string, headers ...string) gwResponse {
	t.Helper()
	return gwDo(t, http.MethodGet, url, nil, headers...)
}

func gwPost(t *testing.T, url string, body any, headers ...string) gwResponse {
	t.Helper()
	return gwDo(t, http.MethodPost, url, body, headers...)
}

func (r gwResponse) wantStatus(t *testing.T, status int) {
	t.Helper()
	if r.status != status {
		t.Fatalf("status = %d, want %d (body %q)", r.status, status, r.body)
	}
}

// decode checks the status and that the answer is JSON labelled as JSON: the
// generated TypeScript client calls res.json() on every one of these.
func (r gwResponse) decode(t *testing.T, status int, into any) {
	t.Helper()
	r.wantStatus(t, status)
	if ct := r.header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if err := json.Unmarshal(r.body, into); err != nil {
		t.Fatalf("body %q is not JSON: %v", r.body, err)
	}
}

// wantJSON is the whole body, compared as values so key order is free.
func (r gwResponse) wantJSON(t *testing.T, status int, want string) {
	t.Helper()
	var got, expected any
	r.decode(t, status, &got)
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatalf("the expectation %q is not JSON: %v", want, err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("body = %s, want %s", bytes.TrimSpace(r.body), want)
	}
}

func (r gwResponse) wantError(t *testing.T, status int, contains string) {
	t.Helper()
	var body struct {
		Error string `json:"error"`
	}
	r.decode(t, status, &body)
	if !strings.Contains(body.Error, contains) {
		t.Errorf("error = %q, want it to contain %q", body.Error, contains)
	}
}

func (r gwResponse) objects(t *testing.T, status int) []map[string]any {
	t.Helper()
	var list []map[string]any
	r.decode(t, status, &list)
	if list == nil {
		t.Fatalf("body = %s, want a JSON array", bytes.TrimSpace(r.body))
	}
	return list
}

func (r gwResponse) object(t *testing.T, status int) map[string]any {
	t.Helper()
	var obj map[string]any
	r.decode(t, status, &obj)
	return obj
}

func gwServe(t *testing.T, o GatewayOptions) string {
	t.Helper()
	srv := httptest.NewServer(Gateway(o))
	t.Cleanup(srv.Close)
	return srv.URL
}

// gwGateway is hound's withGateway: a gateway over a Hound nothing has
// started, which is all the emit routes need.
func gwGateway(t *testing.T, mod ...func(*GatewayOptions)) (base string, h *Hound, db *Memory) {
	t.Helper()
	h, db = newTestHound(t)
	o := GatewayOptions{Hound: h}
	for _, m := range mod {
		m(&o)
	}
	return gwServe(t, o), h, db
}

// gwManaged is hound's withMgmtGateway. Its Management has no Hound, as
// hound's has none: every route these tests reach needs only storage.
func gwManaged(t *testing.T) (base string, db *Memory) {
	t.Helper()
	h, db := newTestHound(t)
	return gwServe(t, GatewayOptions{Hound: h, Management: NewManagement(db, nil)}), db
}

func gwStart(t *testing.T, h *Hound) {
	t.Helper()
	if err := h.Start(bg()); err != nil {
		t.Fatalf("Start: %v", err)
	}
}

func gwOK(*Ctx) error { return nil }

// gwSeedJob writes a job record straight to storage, with the index entries
// the engine would have written beside it — management reads the indexes and
// never the keyspace, so a record without them does not exist.
func gwSeedJob(t *testing.T, db *Memory, queue, jobID string, status Status, overrides map[string]any) {
	t.Helper()
	now := time.Now().UnixMilli()
	payload := map[string]any{
		"id":              jobID,
		"state":           map[string]any{"name": "test.event", "queue": queue, "data": map[string]any{}, "options": map[string]any{}},
		"status":          status,
		"delayUntil":      0,
		"lockUntil":       0,
		"priority":        0,
		"retryCount":      0,
		"retryDelayMs":    1000,
		"retryBackoff":    "fixed",
		"retriedAttempts": 0,
		"repeatCount":     0,
		"repeatDelayMs":   0,
		"logs":            []any{},
		"errors":          []any{},
		"timestamp":       now,
		"paused":          false,
	}
	maps.Copy(payload, overrides)
	key := stateKey(queue, jobID, status)
	if status == Completed || status == Failed {
		key += ":exec1"
	}
	_, err := db.Set(bg(), key, mustJSON(t, payload))
	if err == nil {
		_, err = db.ZAdd(bg(), indexKey(queue, status), float64(payload["timestamp"].(int64)), key)
	}
	if err == nil {
		_, err = db.ZAdd(bg(), queueRegistryKey, float64(now), queue)
	}
	if err != nil {
		t.Fatalf("seeding %s: %v", key, err)
	}
}

func gwListeners(h *Hound) int {
	h.lmu.Lock()
	defer h.lmu.Unlock()
	return len(h.listeners)
}

// gwFailingStorage is a Memory whose state write fails for one event: the
// stand-in for hound's mock whose emitAsync throws.
type gwFailingStorage struct {
	*Memory
	failOn string
}

func (s *gwFailingStorage) Pipeline() Pipeline {
	return &gwFailingPipeline{Pipeline: s.Memory.Pipeline(), failOn: s.failOn}
}

type gwFailingPipeline struct {
	Pipeline
	failOn string
	hit    bool
}

func (p *gwFailingPipeline) Set(key, value string, args ...any) {
	p.hit = p.hit || strings.Contains(key, p.failOn)
	p.Pipeline.Set(key, value, args...)
}

func (p *gwFailingPipeline) Exec(ctx context.Context) ([]Result, error) {
	if p.hit {
		return nil, errors.New("forced failure on " + p.failOn)
	}
	return p.Pipeline.Exec(ctx)
}

// gwEventStream is an open GET /events.
type gwEventStream struct {
	res    *http.Response
	cancel context.CancelFunc
	read   strings.Builder
}

func gwOpenEvents(t *testing.T, url string) *gwEventStream {
	t.Helper()
	// The deadline is what makes a frame that never comes a failed read
	// rather than a test that hangs.
	ctx, cancel := context.WithTimeout(bg(), 5*time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("GET %s: %v", url, err)
	}
	s := &gwEventStream{res: res, cancel: cancel}
	// Registered after the server's own cleanup, so it runs before it: a
	// server does not finish closing while a stream is still being served.
	t.Cleanup(s.close)
	return s
}

func (s *gwEventStream) close() {
	s.cancel()
	_ = s.res.Body.Close()
}

// until reads until the stream has carried want, and answers everything read
// so far.
func (s *gwEventStream) until(t *testing.T, want string) string {
	t.Helper()
	chunk := make([]byte, 4096)
	for !strings.Contains(s.read.String(), want) {
		n, err := s.res.Body.Read(chunk)
		s.read.Write(chunk[:n])
		if err != nil && !strings.Contains(s.read.String(), want) {
			t.Fatalf("the stream ended (%v) before %q; it carried %q", err, want, s.read.String())
		}
	}
	return s.read.String()
}

// ─── Health ─────────────────────────────────────────────────────────────────

func TestGatewayHealth(t *testing.T) {
	t.Parallel()
	base, _, _ := gwGateway(t)
	gwGet(t, base+"/health").wantJSON(t, 200, `{"status":"ok"}`)
}

// ─── POST /emit ─────────────────────────────────────────────────────────────

func TestGatewayEmit(t *testing.T) {
	t.Parallel()

	t.Run("returns the job id", func(t *testing.T) {
		t.Parallel()
		base, _, db := gwGateway(t)
		var body struct {
			JobID string `json:"jobId"`
		}
		gwPost(t, base+"/emit", map[string]any{"event": "user.created", "data": map[string]any{"id": 1}}).decode(t, 200, &body)
		if !strings.Contains(body.JobID, "user.created") {
			t.Errorf("jobId = %q, want it to name the event", body.JobID)
		}
		// The id a Hound in this process would have derived: the payload must
		// reach the hash as it was sent.
		if want := JobID("user.created", map[string]any{"id": 1}); body.JobID != want {
			t.Errorf("jobId = %q, want %q", body.JobID, want)
		}
		if _, ok, _ := db.Get(bg(), stateKey("default", body.JobID, Waiting)); !ok {
			t.Error("the job was answered for but not written")
		}
	})

	t.Run("400 when event is missing", func(t *testing.T) {
		t.Parallel()
		base, _, _ := gwGateway(t)
		gwPost(t, base+"/emit", map[string]any{"data": map[string]any{}}).wantError(t, 400, "event is required")
	})

	t.Run("500 when the emit fails", func(t *testing.T) {
		t.Parallel()
		h, _ := newTestHound(t, func(o *Options) {
			o.DB = &gwFailingStorage{Memory: o.DB.(*Memory), failOn: "broken.event"}
		})
		base := gwServe(t, GatewayOptions{Hound: h})
		gwPost(t, base+"/emit", map[string]any{"event": "broken.event"}).wantError(t, 500, "forced failure")
	})

	t.Run("400 on a malformed body", func(t *testing.T) {
		t.Parallel()
		base, _, _ := gwGateway(t)
		gwPost(t, base+"/emit", "not-json{{").wantError(t, 400, "invalid JSON")
	})

	// JSON that parses but is not an object has no event to read; hound says
	// so with the same message as an object that lacks one.
	t.Run("400 when the body is JSON but not an object", func(t *testing.T) {
		t.Parallel()
		base, _, _ := gwGateway(t)
		for _, body := range []string{`null`, `"user.created"`, `["user.created"]`, `42`} {
			gwPost(t, base+"/emit", body).wantError(t, 400, "event is required")
		}
	})
}

// ─── POST /emit/batch ───────────────────────────────────────────────────────

func TestGatewayEmitBatch(t *testing.T) {
	t.Parallel()

	t.Run("returns the job ids", func(t *testing.T) {
		t.Parallel()
		base, _, _ := gwGateway(t)
		var body struct {
			JobIDs []string `json:"jobIds"`
		}
		gwPost(t, base+"/emit/batch", []map[string]any{
			{"event": "order.placed", "data": map[string]any{"orderId": 1}},
			{"event": "order.placed", "data": map[string]any{"orderId": 2}},
		}).decode(t, 200, &body)
		if len(body.JobIDs) != 2 {
			t.Fatalf("jobIds = %v, want two", body.JobIDs)
		}
	})

	t.Run("400 when the body is not an array", func(t *testing.T) {
		t.Parallel()
		base, _, _ := gwGateway(t)
		gwPost(t, base+"/emit/batch", map[string]any{"event": "oops"}).wantError(t, 400, "array")
	})

	t.Run("400 names the entry that has no event", func(t *testing.T) {
		t.Parallel()
		base, _, db := gwGateway(t)
		gwPost(t, base+"/emit/batch", []map[string]any{
			{"event": "order.placed", "data": map[string]any{"id": 1}},
			{"data": map[string]any{"id": 2}},
		}).wantError(t, 400, "jobs[1]")
		// The batch is validated whole before any of it is emitted.
		if n, _ := db.ZCard(bg(), qKey("default")); n != 0 {
			t.Errorf("%d job(s) were enqueued from a rejected batch", n)
		}
	})

	// Hound's test captures what a mock emitBatch was called with. Here the
	// Hound is real, so the evidence is the record it wrote.
	t.Run("forwards data and options unchanged", func(t *testing.T) {
		t.Parallel()
		base, _, db := gwGateway(t)
		var body struct {
			JobIDs []string `json:"jobIds"`
		}
		gwPost(t, base+"/emit/batch", []map[string]any{{
			"event":   "order.placed",
			"data":    map[string]any{"orderId": 42},
			"options": map[string]any{"queue": "priority", "priority": 10, "attempts": 3},
		}}).decode(t, 200, &body)
		if len(body.JobIDs) != 1 {
			t.Fatalf("jobIds = %v, want one", body.JobIDs)
		}

		raw, ok, _ := db.Get(bg(), stateKey("priority", body.JobIDs[0], Waiting))
		if !ok {
			t.Fatal("no record on the queue the options named")
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(raw), &record); err != nil {
			t.Fatal(err)
		}
		wantState := map[string]any{
			"name":    "order.placed",
			"queue":   "priority",
			"data":    map[string]any{"orderId": 42.0},
			"options": map[string]any{"queue": "priority", "priority": 10.0, "attempts": 3.0},
		}
		if !reflect.DeepEqual(record["state"], wantState) {
			t.Errorf("state = %v, want %v", record["state"], wantState)
		}
		if record["priority"] != 10.0 || record["retryCount"] != 3.0 {
			t.Errorf("priority = %v, retryCount = %v; want 10 and 3", record["priority"], record["retryCount"])
		}
		if _, queued, _ := db.ZScore(bg(), qKey("priority"), body.JobIDs[0]); !queued {
			t.Error("the job is not on its queue")
		}
	})
}

// ─── Auth ───────────────────────────────────────────────────────────────────

func TestGatewayAuth(t *testing.T) {
	t.Parallel()
	base, _, _ := gwGateway(t, func(o *GatewayOptions) { o.Auth = "secret-token" })

	t.Run("no token is 401", func(t *testing.T) {
		res := gwGet(t, base+"/health")
		res.wantStatus(t, 401)
		if string(res.body) != "Unauthorized" {
			t.Errorf("body = %q, want Unauthorized", res.body)
		}
	})

	t.Run("the right bearer token is accepted", func(t *testing.T) {
		gwGet(t, base+"/health", "Authorization", "Bearer secret-token").wantJSON(t, 200, `{"status":"ok"}`)
	})

	t.Run("the wrong token is 401", func(t *testing.T) {
		gwGet(t, base+"/health", "Authorization", "Bearer wrong-token").wantStatus(t, 401)
	})
}

// ─── 404 ────────────────────────────────────────────────────────────────────

func TestGatewayUnknownRoute(t *testing.T) {
	t.Parallel()
	base, _, _ := gwGateway(t)

	t.Run("is 404", func(t *testing.T) {
		gwGet(t, base+"/unknown").wantStatus(t, 404)
	})

	t.Run("answers in JSON", func(t *testing.T) {
		gwGet(t, base+"/nope").wantError(t, 404, "not found")
	})
}

// ─── Management ─────────────────────────────────────────────────────────────

func TestGatewayManagementIs404WithoutOne(t *testing.T) {
	t.Parallel()
	base, _, _ := gwGateway(t)
	gwGet(t, base+"/management/jobs").wantStatus(t, 404)
}

func TestGatewayManagementJobs(t *testing.T) {
	t.Parallel()

	t.Run("lists every job", func(t *testing.T) {
		t.Parallel()
		base, db := gwManaged(t)
		gwSeedJob(t, db, "default", "job-a", Waiting, nil)
		gwSeedJob(t, db, "default", "job-b", Failed, nil)
		if jobs := gwGet(t, base+"/management/jobs").objects(t, 200); len(jobs) != 2 {
			t.Fatalf("%d jobs, want 2", len(jobs))
		}
	})

	t.Run("?queue= filters by queue", func(t *testing.T) {
		t.Parallel()
		base, db := gwManaged(t)
		gwSeedJob(t, db, "q-a", "job-1", Waiting, nil)
		gwSeedJob(t, db, "q-b", "job-2", Waiting, nil)
		jobs := gwGet(t, base+"/management/jobs?queue=q-a").objects(t, 200)
		if len(jobs) != 1 || jobs[0]["queue"] != "q-a" {
			t.Fatalf("jobs = %v, want the one on q-a", jobs)
		}
	})

	t.Run("?status= filters by status", func(t *testing.T) {
		t.Parallel()
		base, db := gwManaged(t)
		gwSeedJob(t, db, "default", "job-w", Waiting, nil)
		gwSeedJob(t, db, "default", "job-f", Failed, nil)
		jobs := gwGet(t, base+"/management/jobs?status=waiting").objects(t, 200)
		if len(jobs) != 1 || jobs[0]["status"] != "waiting" {
			t.Fatalf("jobs = %v, want the one that is waiting", jobs)
		}
	})

	t.Run("?limit=&offset= paginate, newest first", func(t *testing.T) {
		t.Parallel()
		base, db := gwManaged(t)
		now := time.Now().UnixMilli()
		gwSeedJob(t, db, "default", "job-1", Waiting, map[string]any{"timestamp": now - 2000})
		gwSeedJob(t, db, "default", "job-2", Waiting, map[string]any{"timestamp": now - 1000})
		gwSeedJob(t, db, "default", "job-3", Waiting, map[string]any{"timestamp": now})

		page1 := gwGet(t, base+"/management/jobs?limit=2").objects(t, 200)
		if len(page1) != 2 || page1[0]["id"] != "job-3" {
			t.Fatalf("page 1 = %v, want two starting at job-3", page1)
		}
		page2 := gwGet(t, base+"/management/jobs?limit=2&offset=2").objects(t, 200)
		if len(page2) != 1 || page2[0]["id"] != "job-1" {
			t.Fatalf("page 2 = %v, want job-1 alone", page2)
		}
	})

	t.Run("a limit that is not an integer is 400", func(t *testing.T) {
		t.Parallel()
		base, _ := gwManaged(t)
		gwGet(t, base+"/management/jobs?limit=abc").wantError(t, 400, "limit")
	})

	t.Run("GET :queue/:jobId returns the job", func(t *testing.T) {
		t.Parallel()
		base, db := gwManaged(t)
		gwSeedJob(t, db, "default", "job-1", Waiting, map[string]any{"timestamp": int64(1700000000000)})
		gwSeedJob(t, db, "default", "job-2", Failed, map[string]any{"timestamp": int64(1700000000001)})
		// The whole record, field for field as hound's parseJob builds it: a
		// dashboard written against one gateway reads the other. lastRun and
		// execId are absent rather than null when there is none.
		gwGet(t, base+"/management/jobs/default/job-1").wantJSON(t, 200, `{
			"id": "job-1", "queue": "default", "name": "test.event", "status": "waiting", "data": {},
			"retryCount": 0, "retriedAttempts": 0, "retryDelayMs": 1000, "retryBackoff": "fixed",
			"priority": 0, "delayUntil": 0, "lockUntil": 0, "repeatCount": 0,
			"logs": [], "errors": [], "timestamp": 1700000000000, "paused": false
		}`)
		if job := gwGet(t, base+"/management/jobs/default/job-2").object(t, 200); job["status"] != "failed" || job["execId"] != "exec1" {
			t.Errorf("status = %v, execId = %v; want failed and exec1", job["status"], job["execId"])
		}
	})

	t.Run("GET :queue/:jobId is 404 for a job that does not exist", func(t *testing.T) {
		t.Parallel()
		base, _ := gwManaged(t)
		gwGet(t, base+"/management/jobs/default/ghost").wantError(t, 404, "not found")
	})

	t.Run("DELETE removes the job", func(t *testing.T) {
		t.Parallel()
		base, db := gwManaged(t)
		gwSeedJob(t, db, "default", "job-1", Waiting, nil)
		gwDo(t, http.MethodDelete, base+"/management/jobs/default/job-1", nil).wantJSON(t, 200, `{"deleted":true}`)
	})

	t.Run("DELETE answers deleted false for a job that does not exist", func(t *testing.T) {
		t.Parallel()
		base, _ := gwManaged(t)
		gwDo(t, http.MethodDelete, base+"/management/jobs/default/ghost", nil).wantJSON(t, 200, `{"deleted":false}`)
	})

	t.Run("POST pause pauses a waiting job", func(t *testing.T) {
		t.Parallel()
		base, db := gwManaged(t)
		gwSeedJob(t, db, "default", "job-1", Waiting, nil)
		if job := gwPost(t, base+"/management/jobs/default/job-1/pause", nil).object(t, 200); job["paused"] != true {
			t.Fatalf("paused = %v, want true", job["paused"])
		}
	})

	t.Run("POST pause is 404 for a job that does not exist", func(t *testing.T) {
		t.Parallel()
		base, _ := gwManaged(t)
		gwPost(t, base+"/management/jobs/default/ghost/pause", nil).wantStatus(t, 404)
	})

	t.Run("POST pause is 500 for a job that cannot be paused", func(t *testing.T) {
		t.Parallel()
		base, db := gwManaged(t)
		gwSeedJob(t, db, "default", "job-1", Processing, nil)
		gwPost(t, base+"/management/jobs/default/job-1/pause", nil).wantError(t, 500, "Cannot pause")
	})

	t.Run("POST resume resumes a paused job", func(t *testing.T) {
		t.Parallel()
		base, db := gwManaged(t)
		gwSeedJob(t, db, "default", "job-1", Waiting, map[string]any{"paused": true, "delayUntil": int64(maxSafeInteger)})
		if job := gwPost(t, base+"/management/jobs/default/job-1/resume", nil).object(t, 200); job["paused"] != false {
			t.Fatalf("paused = %v, want false", job["paused"])
		}
	})
}

func TestGatewayManagementQueues(t *testing.T) {
	t.Parallel()

	t.Run("lists the queues", func(t *testing.T) {
		t.Parallel()
		base, db := gwManaged(t)
		gwSeedJob(t, db, "payments", "job-1", Waiting, nil)
		gwGet(t, base+"/management/queues").wantJSON(t, 200, `[{"name":"payments","paused":false,"length":0}]`)
	})

	t.Run("stats count by status", func(t *testing.T) {
		t.Parallel()
		base, db := gwManaged(t)
		gwSeedJob(t, db, "default", "job-w", Waiting, nil)
		gwSeedJob(t, db, "default", "job-f", Failed, nil)
		gwGet(t, base+"/management/queues/default/stats").wantJSON(t, 200,
			`{"waiting":1,"delayed":0,"processing":0,"completed":0,"failed":1,"total":2}`)
	})

	t.Run("pause pauses the queue", func(t *testing.T) {
		t.Parallel()
		base, _ := gwManaged(t)
		gwPost(t, base+"/management/queues/default/pause", nil).wantJSON(t, 200, `{"ok":true}`)
	})

	t.Run("resume resumes the queue", func(t *testing.T) {
		t.Parallel()
		base, _ := gwManaged(t)
		gwPost(t, base+"/management/queues/default/pause", nil).wantStatus(t, 200)
		gwPost(t, base+"/management/queues/default/resume", nil).wantJSON(t, 200, `{"ok":true}`)
	})

	t.Run("reset clears the queue", func(t *testing.T) {
		t.Parallel()
		base, db := gwManaged(t)
		gwSeedJob(t, db, "default", "job-1", Waiting, nil)
		gwPost(t, base+"/management/queues/default/reset", nil).wantJSON(t, 200, `{"ok":true}`)
		if jobs := gwGet(t, base+"/management/jobs?queue=default").objects(t, 200); len(jobs) != 0 {
			t.Fatalf("%d job(s) survived the reset", len(jobs))
		}
	})
}

func TestGatewayManagementReindex(t *testing.T) {
	t.Parallel()
	base, db := gwManaged(t)
	// A deployment from before the indexes: the record is there and nothing
	// points at it.
	if _, err := db.Set(bg(), "queues:legacy:job-1:waiting", mustJSON(t, map[string]any{
		"id":        "job-1",
		"state":     map[string]any{"name": "test.event", "queue": "legacy", "data": map[string]any{}, "options": map[string]any{}},
		"status":    "waiting",
		"timestamp": time.Now().UnixMilli(),
		"logs":      []any{},
		"errors":    []any{},
	})); err != nil {
		t.Fatal(err)
	}

	if before := gwGet(t, base+"/management/jobs?queue=legacy").objects(t, 200); len(before) != 0 {
		t.Fatalf("%d job(s) visible before the reindex, want none", len(before))
	}
	gwPost(t, base+"/management/reindex", nil).wantJSON(t, 200, `{"indexed":1}`)
	if after := gwGet(t, base+"/management/jobs?queue=legacy").objects(t, 200); len(after) != 1 {
		t.Fatalf("%d job(s) visible after the reindex, want 1", len(after))
	}
}

// ─── POST /emit/wait ────────────────────────────────────────────────────────

// Hound's tests stub emitAndWait three ways. These drive the same three
// outcomes out of a real Hound: a handler that returns, one that fails, and a
// queue nothing is working.
func TestGatewayEmitWait(t *testing.T) {
	t.Parallel()
	body := map[string]any{"event": "user.created", "data": map[string]any{"id": 1}}
	jobID := JobID("user.created", map[string]any{"id": 1})

	t.Run("answers completed when the job completes", func(t *testing.T) {
		t.Parallel()
		base, h, _ := gwGateway(t)
		h.On("user.created", gwOK)
		gwStart(t, h)
		gwPost(t, base+"/emit/wait", body).wantJSON(t, 200, fmt.Sprintf(`{"jobId":%q,"status":"completed"}`, jobID))
	})

	t.Run("answers failed, with the error, when the job fails", func(t *testing.T) {
		t.Parallel()
		base, h, _ := gwGateway(t)
		h.On("user.created", func(*Ctx) error { return errors.New("handler exploded") })
		gwStart(t, h)
		gwPost(t, base+"/emit/wait", body).wantJSON(t, 200,
			fmt.Sprintf(`{"jobId":%q,"status":"failed","error":"handler exploded"}`, jobID))
	})

	t.Run("408 when the wait runs out", func(t *testing.T) {
		t.Parallel()
		base, _, _ := gwGateway(t) // never started: the job cannot finish
		timed := maps.Clone(body)
		timed["options"] = map[string]any{"timeoutMs": 50}
		gwPost(t, base+"/emit/wait", timed).wantJSON(t, 408,
			fmt.Sprintf(`{"jobId":%q,"error":"Job %s timed out after 50ms"}`, jobID, jobID))
	})

	t.Run("400 when event is missing", func(t *testing.T) {
		t.Parallel()
		base, _, _ := gwGateway(t)
		gwPost(t, base+"/emit/wait", map[string]any{"data": map[string]any{}}).wantError(t, 400, "event is required")
	})
}

// ─── Body size cap ──────────────────────────────────────────────────────────

func TestGatewayBodyOverTheCapIs413(t *testing.T) {
	t.Parallel()
	base, _, db := gwGateway(t, func(o *GatewayOptions) { o.MaxBodyBytes = 64 })
	big := mustJSON(t, map[string]any{"event": "big.payload", "data": map[string]any{"blob": strings.Repeat("x", 200)}})

	t.Run("declared by Content-Length", func(t *testing.T) {
		gwPost(t, base+"/emit", big).wantError(t, 413, "exceeds 64 bytes")
	})

	// A chunked body declares no length, so the cap has to hold on what was
	// actually read. Hiding the reader's type is what makes net/http chunk it.
	t.Run("not declared at all", func(t *testing.T) {
		gwPost(t, base+"/emit", io.MultiReader(strings.NewReader(big))).wantError(t, 413, "exceeds 64 bytes")
	})

	if n, _ := db.ZCard(bg(), qKey("default")); n != 0 {
		t.Errorf("%d job(s) were enqueued from a rejected body", n)
	}
}

// ─── GET /events ────────────────────────────────────────────────────────────

func TestGatewayEventsStreamJobFinished(t *testing.T) {
	t.Parallel()
	base, h, _ := gwGateway(t)
	stream := gwOpenEvents(t, base+"/events")
	if ct := stream.res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	if cc := stream.res.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("Cache-Control = %q, want no-cache", cc)
	}

	// Fired as soon as the greeting is read, as hound's test fires its mock:
	// a client that has seen ": connected" is subscribed.
	stream.until(t, ": connected\n\n")
	h.dispatchJobFinished(Finished{JobID: "j1", Queue: "default", Status: Completed})
	stream.until(t, "event: job.finished\ndata: {\"jobId\":\"j1\",\"queue\":\"default\",\"status\":\"completed\"}\n\n")
}

func TestGatewayEventsQueueFilter(t *testing.T) {
	t.Parallel()
	base, h, _ := gwGateway(t)
	stream := gwOpenEvents(t, base+"/events?queue=mail")
	stream.until(t, ": connected\n\n")
	h.dispatchJobFinished(Finished{JobID: "other", Queue: "default", Status: Completed})
	h.dispatchJobFinished(Finished{JobID: "wanted", Queue: "mail", Status: Failed, Error: "bounced"})
	got := stream.until(t, "event: job.finished\ndata: {\"jobId\":\"wanted\",\"queue\":\"mail\",\"status\":\"failed\",\"error\":\"bounced\"}\n\n")
	if strings.Contains(got, "other") {
		t.Errorf("the stream for one queue carried another's event: %q", got)
	}
}

// gwFlushRecorder is a ResponseWriter that reports each flush, which is the
// moment the bytes written so far become something a client can have read.
type gwFlushRecorder struct {
	header  http.Header
	mu      sync.Mutex
	written bytes.Buffer
	onFlush func(written string)
}

func (w *gwFlushRecorder) Header() http.Header { return w.header }
func (w *gwFlushRecorder) WriteHeader(int)     {}

func (w *gwFlushRecorder) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.written.Write(p)
}

func (w *gwFlushRecorder) Flush() {
	w.mu.Lock()
	written := w.written.String()
	w.mu.Unlock()
	w.onFlush(written)
}

// Hound enqueues ": connected" and subscribes in the same synchronous step,
// before the response exists, so no client can read the greeting and then
// miss an event. The test above depends on that and would only notice a gap
// by losing a race; this one looks at the gap directly.
func TestGatewayEventsSubscribedBeforeGreeting(t *testing.T) {
	t.Parallel()
	h, _ := newTestHound(t)
	ctx, cancel := context.WithCancel(bg())
	defer cancel()

	atGreeting := make(chan int, 1)
	w := &gwFlushRecorder{header: http.Header{}, onFlush: func(written string) {
		if strings.Contains(written, ": connected") {
			select {
			case atGreeting <- gwListeners(h):
			default:
			}
		}
	}}
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		Gateway(GatewayOptions{Hound: h}).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/events", nil).WithContext(ctx))
	}()

	select {
	case n := <-atGreeting:
		if n != 1 {
			t.Errorf("%d listener(s) subscribed when \": connected\" was flushed, want 1: an event fired now is lost", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the greeting was never flushed")
	}

	cancel()
	select {
	case <-returned:
	case <-time.After(3 * time.Second):
		t.Fatal("the handler did not return when its request was cancelled")
	}
	if n := gwListeners(h); n != 0 {
		t.Errorf("%d listener(s) left behind by a closed stream", n)
	}
}

// Hound's test is that server.shutdown() resolves with a stream open. An
// http.Handler has no shutdown of its own; what it owes the server is to
// return once the client is gone, because nothing shuts down around a handler
// that is still running.
func TestGatewayEventsEndWithTheConnection(t *testing.T) {
	t.Parallel()

	t.Run("the client goes away", func(t *testing.T) {
		t.Parallel()
		base, h, _ := gwGateway(t)
		stream := gwOpenEvents(t, base+"/events")
		stream.until(t, ": connected\n\n")
		eventually(t, 2*time.Second, "the stream to subscribe", func() bool { return gwListeners(h) == 1 })
		stream.close()
		eventually(t, 3*time.Second, "the handler to unsubscribe", func() bool { return gwListeners(h) == 0 })
	})

	t.Run("the server closes its connections", func(t *testing.T) {
		t.Parallel()
		h, _ := newTestHound(t)
		srv := httptest.NewServer(Gateway(GatewayOptions{Hound: h}))
		stream := gwOpenEvents(t, srv.URL+"/events")
		stream.until(t, ": connected\n\n")

		closed := make(chan struct{})
		go func() {
			defer close(closed)
			srv.CloseClientConnections()
			srv.Close() // waits for every handler: this is the shutdown that must not hang
		}()
		select {
		case <-closed:
		case <-time.After(3 * time.Second):
			t.Fatal("the server could not shut down with an event stream open")
		}
		// What is left of the stream drains to its end rather than blocking;
		// a clean EOF and a reset connection are both "done".
		_, _ = io.Copy(io.Discard, stream.res.Body)
		if n := gwListeners(h); n != 0 {
			t.Errorf("%d listener(s) left behind by a closed stream", n)
		}
	})
}

// ─── Root index ─────────────────────────────────────────────────────────────

func TestGatewayIndex(t *testing.T) {
	t.Parallel()
	emit := []string{
		"GET  /",
		"GET  /health",
		"GET  /metrics",
		"GET  /events",
		"POST /emit",
		"POST /emit/batch",
		"POST /emit/wait",
	}
	type index struct {
		Service   string   `json:"service"`
		Endpoints []string `json:"endpoints"`
	}

	t.Run("lists the endpoints", func(t *testing.T) {
		t.Parallel()
		base, _, _ := gwGateway(t)
		var got index
		gwGet(t, base+"/").decode(t, 200, &got)
		if got.Service != "hound-gateway" {
			t.Errorf("service = %q, want hound-gateway", got.Service)
		}
		// No Management, so none of its routes are advertised.
		if !reflect.DeepEqual(got.Endpoints, emit) {
			t.Errorf("endpoints = %q, want %q", got.Endpoints, emit)
		}
	})

	t.Run("lists the management endpoints when there is a Management", func(t *testing.T) {
		t.Parallel()
		base, _ := gwManaged(t)
		var got index
		gwGet(t, base+"/").decode(t, 200, &got)
		want := append(append([]string{}, emit...),
			"GET  /management/jobs",
			"GET  /management/jobs/:queue/:jobId",
			"DELETE /management/jobs/:queue/:jobId",
			"POST /management/jobs/:queue/:jobId/{pause|resume|promote|retry}",
			"GET  /management/queues",
			"GET  /management/queues/:queue/stats",
			"POST /management/queues/:queue/{pause|resume|reset}",
		)
		if !reflect.DeepEqual(got.Endpoints, want) {
			t.Errorf("endpoints = %q, want %q", got.Endpoints, want)
		}
	})
}

// ─── CORS ───────────────────────────────────────────────────────────────────

func TestGatewayCORS(t *testing.T) {
	t.Parallel()
	const allowOrigin = "Access-Control-Allow-Origin"

	t.Run("a preflight is answered without auth, and every response carries the origin", func(t *testing.T) {
		t.Parallel()
		base, _, _ := gwGateway(t, func(o *GatewayOptions) {
			o.Auth, o.CORS = "secret-token", "https://dash.example.com"
		})

		// A browser sends the preflight without Authorization.
		pre := gwDo(t, http.MethodOptions, base+"/emit", nil)
		pre.wantStatus(t, 204)
		if got := pre.header.Get(allowOrigin); got != "https://dash.example.com" {
			t.Errorf("preflight %s = %q", allowOrigin, got)
		}
		if got := pre.header.Get("Access-Control-Allow-Headers"); !strings.Contains(got, "Authorization") {
			t.Errorf("preflight Access-Control-Allow-Headers = %q, want it to allow Authorization", got)
		}

		res := gwGet(t, base+"/health", "Authorization", "Bearer secret-token")
		res.wantStatus(t, 200)
		if got := res.header.Get(allowOrigin); got != "https://dash.example.com" {
			t.Errorf("%s = %q on an authorised request", allowOrigin, got)
		}

		// Without the header a browser cannot even read that it was refused.
		denied := gwGet(t, base+"/health")
		denied.wantStatus(t, 401)
		if got := denied.header.Get(allowOrigin); got != "https://dash.example.com" {
			t.Errorf("%s = %q on a 401", allowOrigin, got)
		}
	})

	t.Run("any origin", func(t *testing.T) {
		t.Parallel()
		base, _, _ := gwGateway(t, func(o *GatewayOptions) { o.CORS = "*" })
		if got := gwGet(t, base+"/health").header.Get(allowOrigin); got != "*" {
			t.Errorf("%s = %q, want *", allowOrigin, got)
		}
	})

	t.Run("off by default", func(t *testing.T) {
		t.Parallel()
		base, _, _ := gwGateway(t)
		if got, ok := gwGet(t, base+"/health").header[allowOrigin]; ok {
			t.Errorf("%s = %q with CORS off", allowOrigin, got)
		}
	})
}

// ─── GET /metrics ───────────────────────────────────────────────────────────

func TestGatewayMetrics(t *testing.T) {
	t.Parallel()
	// Hound's test serves a canned snapshot. This arranges a real Hound into
	// the same one — three queued, one claimed, two completed, one failed,
	// five seconds up — before the server exists, so nothing is written
	// behind a request's back.
	h, db := newTestHound(t)
	for i := range 3 {
		if _, err := db.ZAdd(bg(), qKey("default"), float64(i), fmt.Sprintf("queued-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ZAdd(bg(), pKey("default"), 0, "claimed"); err != nil {
		t.Fatal(err)
	}
	h.notifyJobFinished(Finished{JobID: "a", Queue: "default", Status: Completed})
	h.notifyJobFinished(Finished{JobID: "b", Queue: "default", Status: Completed})
	h.notifyJobFinished(Finished{JobID: "c", Queue: "default", Status: Failed})
	h.startedAt = time.Now().Add(-5*time.Second - 200*time.Millisecond)

	res := gwGet(t, gwServe(t, GatewayOptions{Hound: h})+"/metrics")
	res.wantStatus(t, 200)
	if ct := res.header.Get("Content-Type"); ct != "text/plain; version=0.0.4" {
		t.Errorf("Content-Type = %q, want text/plain; version=0.0.4", ct)
	}
	want := strings.Join([]string{
		`# TYPE hound_uptime_seconds gauge`,
		`hound_uptime_seconds 5`,
		`# TYPE hound_queue_length gauge`,
		`hound_queue_length{queue="default"} 3`,
		`# TYPE hound_jobs_processing gauge`,
		`hound_jobs_processing{queue="default"} 1`,
		`# TYPE hound_jobs_completed_total counter`,
		`hound_jobs_completed_total{queue="default"} 2`,
		`# TYPE hound_jobs_failed_total counter`,
		`hound_jobs_failed_total{queue="default"} 1`,
	}, "\n") + "\n"
	if string(res.body) != want {
		t.Errorf("metrics =\n%s\nwant\n%s", res.body, want)
	}
}

// ─── Broker ─────────────────────────────────────────────────────────────────

// gwInbox collects what a broker listener is called with.
type gwInbox struct {
	mu  sync.Mutex
	got []string
}

func (b *gwInbox) add(payload json.RawMessage) {
	b.mu.Lock()
	b.got = append(b.got, string(payload))
	b.mu.Unlock()
}

func (b *gwInbox) list() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string{}, b.got...)
}

func (b *gwInbox) want(t *testing.T, want ...string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(b.list()) < len(want) && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := b.list(); !reflect.DeepEqual(got, append([]string{}, want...)) {
		t.Fatalf("received %q, want %q", got, want)
	}
}

// gwSettle gives a message that should not arrive the time to arrive anyway.
// Publish is two goroutines deep before a listener runs, so there is nothing
// to wait on for a delivery that is not supposed to happen.
func gwSettle() { time.Sleep(25 * time.Millisecond) }

func gwSubscribed(db *Memory, channel string) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.subscribed[channel]
}

func TestBrokerPublishSubscribeRoundtrip(t *testing.T) {
	t.Parallel()
	broker := NewBroker(NewMemory())
	var got gwInbox
	unsub := broker.Subscribe("ch1", got.add)
	defer unsub()

	broker.Publish("ch1", map[string]any{"a": 1})
	got.want(t, `{"a":1}`)
}

func TestBrokerListenersOnlyReceiveTheirOwnChannel(t *testing.T) {
	t.Parallel()
	broker := NewBroker(NewMemory())
	var ch1, ch2 gwInbox
	defer broker.Subscribe("ch1", ch1.add)()
	defer broker.Subscribe("ch2", ch2.add)()

	broker.Publish("ch1", "one")
	broker.Publish("ch2", "two")
	ch1.want(t, `"one"`)
	ch2.want(t, `"two"`)
	gwSettle()
	ch1.want(t, `"one"`)
	ch2.want(t, `"two"`)
}

func TestBrokerUnsubscribeStopsDeliveryAndTearsDownTheChannel(t *testing.T) {
	t.Parallel()
	db := NewMemory()
	broker := NewBroker(db)
	var got gwInbox
	unsub := broker.Subscribe("ch1", got.add)
	if !gwSubscribed(db, "ch1") {
		t.Fatal("the first listener did not subscribe the channel")
	}

	broker.Publish("ch1", 1)
	got.want(t, `1`)
	unsub()
	if gwSubscribed(db, "ch1") {
		t.Error("the last listener left and the channel is still subscribed")
	}
	broker.Publish("ch1", 2)
	gwSettle()
	got.want(t, `1`)
}

func TestBrokerChannelStaysLiveWhileAnyListenerRemains(t *testing.T) {
	t.Parallel()
	db := NewMemory()
	broker := NewBroker(db)
	var a, b gwInbox
	unsubA := broker.Subscribe("ch", a.add)
	unsubB := broker.Subscribe("ch", b.add)
	defer unsubB()

	unsubA()
	if !gwSubscribed(db, "ch") {
		t.Fatal("one of two listeners left and the channel was unsubscribed")
	}
	broker.Publish("ch", "still-on")
	b.want(t, `"still-on"`)
	gwSettle()
	a.want(t)
}

// gwDeadPubSub is a transport that is down: every publish fails, or blows up.
type gwDeadPubSub struct {
	published chan string
	panics    bool
}

func (p *gwDeadPubSub) Publish(_ context.Context, channel, _ string) error {
	p.published <- channel
	if p.panics {
		panic("redis down")
	}
	return errors.New("redis down")
}
func (*gwDeadPubSub) Subscribe(...string) error      { return nil }
func (*gwDeadPubSub) Unsubscribe(...string) error    { return nil }
func (*gwDeadPubSub) OnMessage(func(string, string)) {}

func TestBrokerPublishSwallowsTransportErrors(t *testing.T) {
	t.Parallel()
	for name, panics := range map[string]bool{"the transport fails": false, "the transport panics": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dead := &gwDeadPubSub{published: make(chan string, 1), panics: panics}
			NewBroker(dead).Publish("ch", map[string]any{"x": 1}) // must not panic, here or later
			select {
			case <-dead.published:
			case <-time.After(2 * time.Second):
				t.Fatal("the publish never reached the transport")
			}
			// The failure happens after the transport was reached, on a
			// goroutine of the broker's own. Unrecovered, it ends the process.
			gwSettle()
		})
	}
}

func TestBrokerDropsAPayloadThatWillNotSerialize(t *testing.T) {
	t.Parallel()
	broker := NewBroker(NewMemory())
	var got gwInbox
	defer broker.Subscribe("ch", got.add)()

	circular := map[string]any{}
	circular["self"] = circular
	broker.Publish("ch", circular) // must not panic
	broker.Publish("ch", "after")
	got.want(t, `"after"`)
}

func TestBrokerPanickingListenerDoesNotBreakTheOthers(t *testing.T) {
	t.Parallel()
	broker := NewBroker(NewMemory())
	var got gwInbox
	defer broker.Subscribe("ch", func(json.RawMessage) { panic("listener bug") })()
	defer broker.Subscribe("ch", got.add)()

	broker.Publish("ch", "ok")
	got.want(t, `"ok"`)
}

// ─── Hound × Broker: job-finished events across processes ───────────────────

func gwWithBroker(broker **Broker) func(*Options) {
	return func(o *Options) {
		*broker = NewBroker(o.DB.(PubSub))
		o.Broker = *broker
	}
}

func TestBrokerRemoteFinishResolvesALocalEmitAndWait(t *testing.T) {
	t.Parallel()
	var broker *Broker
	h, _ := newTestHound(t, gwWithBroker(&broker))

	// Never started, so the job can only finish "in another process".
	type outcome struct {
		id  string
		err error
	}
	waiting := make(chan outcome, 1)
	go func() {
		id, err := h.EmitAndWait(bg(), "remote.evt", map[string]any{}, EmitOptions{ID: "remote-job-1", Timeout: 3 * time.Second})
		waiting <- outcome{id, err}
	}()
	eventually(t, 2*time.Second, "the waiter to register", func() bool {
		h.lmu.Lock()
		defer h.lmu.Unlock()
		return len(h.waiters["remote-job-1"]) == 1
	})

	// A worker somewhere else announcing that it finished the job.
	broker.Publish(JobFinishedChannel, map[string]any{
		"jobId": "remote-job-1", "queue": "default", "status": "completed", "__origin": "some-other-process",
	})
	select {
	case got := <-waiting:
		if got.err != nil || got.id != "remote-job-1" {
			t.Fatalf("EmitAndWait = %q, %v; want remote-job-1", got.id, got.err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("EmitAndWait never returned")
	}
}

func TestBrokerCompletedJobsArePublishedWithAnOrigin(t *testing.T) {
	t.Parallel()
	var broker *Broker
	h, _ := newTestHound(t, gwWithBroker(&broker))
	var received gwInbox
	defer broker.Subscribe(JobFinishedChannel, received.add)()

	h.On("pub.evt", gwOK)
	gwStart(t, h)
	jobID, err := h.EmitAndWait(bg(), "pub.evt", map[string]any{}, EmitOptions{Timeout: 3 * time.Second})
	if err != nil {
		t.Fatalf("EmitAndWait: %v", err)
	}

	var event map[string]any
	eventually(t, 2*time.Second, "the job-finished event to be published", func() bool {
		for _, raw := range received.list() {
			var e map[string]any
			if json.Unmarshal([]byte(raw), &e) == nil && e["jobId"] == jobID {
				event = e
				return true
			}
		}
		return false
	})
	if event["status"] != "completed" {
		t.Errorf("status = %v, want completed", event["status"])
	}
	if origin, _ := event["__origin"].(string); origin == "" {
		t.Errorf("__origin = %v, want the publishing instance's id", event["__origin"])
	}
}

// ─── Client ─────────────────────────────────────────────────────────────────

var (
	_ AsyncEmitter = (*Client)(nil)
	_ WaitEmitter  = (*Client)(nil)
)

// gwClient is a Client on the far side of a real Gateway, with the Hound and
// the storage behind it for the test to arrange and inspect.
func gwClient(t *testing.T, mod ...func(*GatewayOptions)) (*Client, *Hound, *Memory) {
	t.Helper()
	h, db := newTestHound(t)
	o := GatewayOptions{Hound: h, Management: NewManagement(db, h)}
	for _, m := range mod {
		m(&o)
	}
	return NewClient(gwServe(t, o), o.Auth), h, db
}

func gwStored(t *testing.T, db *Memory, key string) Data {
	t.Helper()
	raw, ok, _ := db.Get(bg(), key)
	if !ok {
		t.Fatalf("no record at %s", key)
	}
	var d Data
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatalf("the record at %s does not decode: %v", key, err)
	}
	return d
}

func TestClientEmitAsync(t *testing.T) {
	t.Parallel()

	t.Run("enqueues and returns the id a Hound would", func(t *testing.T) {
		t.Parallel()
		c, _, db := gwClient(t)
		data := map[string]any{"email": "a@b.c"}
		id, err := c.EmitAsync(bg(), "user.welcome", data)
		if err != nil {
			t.Fatalf("EmitAsync: %v", err)
		}
		if want := JobID("user.welcome", data); id != want {
			t.Errorf("id = %q, want %q", id, want)
		}
		if d := gwStored(t, db, stateKey("default", id, Waiting)); string(d.State.Data) != `{"email":"a@b.c"}` {
			t.Errorf("stored data = %s", d.State.Data)
		}
	})

	t.Run("carries every option across the wire", func(t *testing.T) {
		t.Parallel()
		c, _, db := gwClient(t)
		due := time.Now().Add(time.Hour).Truncate(time.Millisecond)
		id, err := c.EmitAsync(bg(), "report.build", map[string]any{"n": 1}, EmitOptions{
			Queue: "reports", ID: "report-7", Delay: due, Attempts: 4,
			RetryDelay: 250 * time.Millisecond, RetryBackoff: Exponential, Priority: 9,
		})
		if err != nil {
			t.Fatalf("EmitAsync: %v", err)
		}
		if id != "report-7" {
			t.Errorf("id = %q, want the one that was asked for", id)
		}
		d := gwStored(t, db, stateKey("reports", "report-7", Waiting))
		if d.State.Queue != "reports" || d.DelayUntil != due.UnixMilli() || d.RetryCount != 4 ||
			d.RetryDelayMs != 250 || d.RetryBackoff != Exponential || d.Priority != 9 {
			t.Errorf("stored record = %+v", d)
		}
	})

	t.Run("reports the gateway's own error", func(t *testing.T) {
		t.Parallel()
		c, _, _ := gwClient(t)
		_, err := c.EmitAsync(bg(), "", nil)
		if err == nil || err.Error() != "[hound-client] emit failed: event is required" {
			t.Fatalf("err = %v, want the gateway's 400", err)
		}
	})
}

func TestClientEmitBatch(t *testing.T) {
	t.Parallel()

	t.Run("enqueues every entry", func(t *testing.T) {
		t.Parallel()
		c, _, db := gwClient(t)
		ids, err := c.EmitBatch(bg(), []BatchEntry{
			{Event: "order.placed", Data: map[string]any{"orderId": 1}},
			{Event: "order.placed", Data: map[string]any{"orderId": 2}, Options: EmitOptions{Queue: "priority", Priority: 10}},
		})
		if err != nil {
			t.Fatalf("EmitBatch: %v", err)
		}
		want := []string{
			JobID("order.placed", map[string]any{"orderId": 1}),
			JobID("order.placed", map[string]any{"orderId": 2}),
		}
		if !reflect.DeepEqual(ids, want) {
			t.Fatalf("ids = %q, want %q", ids, want)
		}
		gwStored(t, db, stateKey("default", ids[0], Waiting))
		if d := gwStored(t, db, stateKey("priority", ids[1], Waiting)); d.Priority != 10 {
			t.Errorf("priority = %d, want 10", d.Priority)
		}
	})

	t.Run("names the entry the gateway refused", func(t *testing.T) {
		t.Parallel()
		c, _, _ := gwClient(t)
		_, err := c.EmitBatch(bg(), []BatchEntry{{Event: "order.placed"}, {}})
		if err == nil || err.Error() != "[hound-client] emitBatch failed: jobs[1].event is required" {
			t.Fatalf("err = %v, want the gateway's 400", err)
		}
	})

	// A nil slice is an empty batch to Hound.EmitBatch, and should be one
	// here: a caller that appended nothing has no reason to get an error.
	t.Run("an empty batch is no jobs and no error", func(t *testing.T) {
		t.Parallel()
		c, _, _ := gwClient(t)
		for name, entries := range map[string][]BatchEntry{"empty": {}, "nil": nil} {
			if ids, err := c.EmitBatch(bg(), entries); err != nil || len(ids) != 0 {
				t.Errorf("EmitBatch(%s) = %q, %v; want no ids and no error", name, ids, err)
			}
		}
	})
}

func TestClientEmitAndWait(t *testing.T) {
	t.Parallel()
	data := map[string]any{"id": 1}
	jobID := JobID("user.created", data)

	t.Run("returns the id when the job completes", func(t *testing.T) {
		t.Parallel()
		c, h, _ := gwClient(t)
		h.On("user.created", gwOK)
		gwStart(t, h)
		id, err := c.EmitAndWait(bg(), "user.created", data, EmitOptions{Timeout: 3 * time.Second})
		if err != nil || id != jobID {
			t.Fatalf("EmitAndWait = %q, %v; want %q", id, err, jobID)
		}
	})

	t.Run("returns the job's error when it fails", func(t *testing.T) {
		t.Parallel()
		c, h, _ := gwClient(t)
		h.On("user.created", func(*Ctx) error { return errors.New("handler exploded") })
		gwStart(t, h)
		id, err := c.EmitAndWait(bg(), "user.created", data, EmitOptions{Timeout: 3 * time.Second})
		if err == nil || !strings.Contains(err.Error(), "handler exploded") {
			t.Fatalf("err = %v, want the handler's", err)
		}
		if IsTimeoutError(err) {
			t.Errorf("a failed job was reported as a timeout: %v", err)
		}
		if id != jobID {
			t.Errorf("id = %q, want %q: the caller should be able to look the job up", id, jobID)
		}
	})

	t.Run("a 408 is a *TimeoutError", func(t *testing.T) {
		t.Parallel()
		c, _, db := gwClient(t) // never started: the job cannot finish
		id, err := c.EmitAndWait(bg(), "user.created", data, EmitOptions{Timeout: 50 * time.Millisecond})
		var timeout *TimeoutError
		if !errors.As(err, &timeout) || !IsTimeoutError(err) {
			t.Fatalf("err = %v (%T), want a *TimeoutError", err, err)
		}
		if !strings.Contains(err.Error(), "timed out after 50ms") {
			t.Errorf("err = %v, want the gateway's message in it", err)
		}
		if id != jobID {
			t.Errorf("id = %q, want %q", id, jobID)
		}
		// The wait ran out; the job did not go anywhere.
		gwStored(t, db, stateKey("default", jobID, Waiting))
	})

	t.Run("a request the gateway refuses is neither", func(t *testing.T) {
		t.Parallel()
		c, _, _ := gwClient(t)
		_, err := c.EmitAndWait(bg(), "", nil)
		if err == nil || err.Error() != "[hound-client] emitAndWait failed: event is required" || IsTimeoutError(err) {
			t.Fatalf("err = %v, want the gateway's 400", err)
		}
	})
}

type gwWelcome struct {
	Email string `json:"email"`
}

// The point of Client being an emitter: a job defined once is sent through it
// exactly as it is sent through a Hound, and lands on the job's own queue
// even though the emitting side has registered nothing.
func TestClientSendsADefinedJob(t *testing.T) {
	t.Parallel()
	c, h, _ := gwClient(t)
	ran := make(chan string, 1)
	welcome := Define(Spec[gwWelcome]{
		Name:  "user.welcome",
		Queue: "mail",
		Handler: func(c *Context[gwWelcome]) error {
			ran <- c.Data.Email + " on " + c.Queue
			return nil
		},
	})
	h.Register(welcome.Definition())
	gwStart(t, h)

	if _, err := welcome.EmitAndWait(bg(), c, gwWelcome{Email: "a@b.c"}, EmitOptions{Timeout: 3 * time.Second}); err != nil {
		t.Fatalf("EmitAndWait: %v", err)
	}
	if got := <-ran; got != "a@b.c on mail" {
		t.Errorf("the handler saw %q", got)
	}
}

func gwNextFinished(t *testing.T, events <-chan Finished, want Finished) {
	t.Helper()
	select {
	case got := <-events:
		if got != want {
			t.Fatalf("event = %+v, want %+v", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("no event; want %+v", want)
	}
}

func TestClientOnJobFinished(t *testing.T) {
	t.Parallel()
	c, h, _ := gwClient(t)
	h.On("evt.ok", gwOK, HandlerOptions{Queue: "q-a"})
	h.On("evt.fail", func(*Ctx) error { return errors.New("boom") }, HandlerOptions{Queue: "q-b"})
	gwStart(t, h)

	ctx, cancel := context.WithCancel(bg())
	defer cancel()
	all, onlyB := make(chan Finished, 8), make(chan Finished, 8)
	ended := make(chan error, 2)
	go func() { ended <- c.OnJobFinished(ctx, "", func(f Finished) { all <- f }) }()
	go func() { ended <- c.OnJobFinished(ctx, "q-b", func(f Finished) { onlyB <- f }) }()
	// OnJobFinished has no "ready": the subscription is the only evidence
	// that an event fired now will be seen.
	eventually(t, 3*time.Second, "both streams to subscribe", func() bool { return gwListeners(h) == 2 })

	okID, err := c.EmitAsync(bg(), "evt.ok", nil)
	if err != nil {
		t.Fatal(err)
	}
	gwNextFinished(t, all, Finished{JobID: okID, Queue: "q-a", Status: Completed})
	failID, err := c.EmitAsync(bg(), "evt.fail", nil)
	if err != nil {
		t.Fatal(err)
	}
	failed := Finished{JobID: failID, Queue: "q-b", Status: Failed, Error: "boom"}
	gwNextFinished(t, all, failed)
	// The first thing the filtered stream sees is the second event: q-a's
	// was already dispatched, and dropped.
	gwNextFinished(t, onlyB, failed)

	cancel()
	for range 2 {
		select {
		case err := <-ended:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("OnJobFinished returned %v, want context.Canceled", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("OnJobFinished did not return when its context was cancelled")
		}
	}
	eventually(t, 3*time.Second, "the gateway to drop both streams", func() bool { return gwListeners(h) == 0 })
}

func TestClientJobs(t *testing.T) {
	t.Parallel()

	t.Run("Get returns the job", func(t *testing.T) {
		t.Parallel()
		c, _, db := gwClient(t)
		gwSeedJob(t, db, "default", "job-1", Waiting, map[string]any{"priority": 3})
		job, err := c.Jobs.Get(bg(), "default", "job-1")
		if err != nil || job == nil {
			t.Fatalf("Get = %v, %v", job, err)
		}
		if job.ID != "job-1" || job.Queue != "default" || job.Name != "test.event" || job.Status != Waiting || job.Priority != 3 {
			t.Errorf("job = %+v", *job)
		}
	})

	t.Run("Get returns nil, not an error, for a 404", func(t *testing.T) {
		t.Parallel()
		c, _, _ := gwClient(t)
		if job, err := c.Jobs.Get(bg(), "default", "ghost"); job != nil || err != nil {
			t.Fatalf("Get = %v, %v; want nil, nil", job, err)
		}
	})

	// The id is one path segment whatever is in it.
	t.Run("Get finds a job whose id needs escaping", func(t *testing.T) {
		t.Parallel()
		c, _, db := gwClient(t)
		const id = "user/42 report?x=1#top"
		gwSeedJob(t, db, "default", id, Waiting, nil)
		job, err := c.Jobs.Get(bg(), "default", id)
		if err != nil || job == nil || job.ID != id {
			t.Fatalf("Get = %v, %v; want the job %q", job, err, id)
		}
	})

	t.Run("Find filters and pages", func(t *testing.T) {
		t.Parallel()
		c, _, db := gwClient(t)
		now := time.Now().UnixMilli()
		gwSeedJob(t, db, "q-a", "job-1", Waiting, map[string]any{"timestamp": now - 3000})
		gwSeedJob(t, db, "q-a", "job-2", Failed, map[string]any{"timestamp": now - 2000})
		gwSeedJob(t, db, "q-a", "job-3", Waiting, map[string]any{"timestamp": now - 1000})
		gwSeedJob(t, db, "q-b", "job-4", Waiting, map[string]any{"timestamp": now})

		ids := func(o FindJobsOptions) []string {
			t.Helper()
			jobs, err := c.Jobs.Find(bg(), o)
			if err != nil {
				t.Fatalf("Find(%+v): %v", o, err)
			}
			out := []string{}
			for _, j := range jobs {
				out = append(out, j.ID)
			}
			return out
		}
		for _, tc := range []struct {
			name string
			opts FindJobsOptions
			want []string
		}{
			{"everything, newest first", FindJobsOptions{}, []string{"job-4", "job-3", "job-2", "job-1"}},
			{"one queue", FindJobsOptions{Queue: "q-a"}, []string{"job-3", "job-2", "job-1"}},
			{"one status", FindJobsOptions{Status: Failed}, []string{"job-2"}},
			{"queue and status", FindJobsOptions{Queue: "q-a", Status: Waiting}, []string{"job-3", "job-1"}},
			{"a page", FindJobsOptions{Limit: 2, Offset: 1}, []string{"job-3", "job-2"}},
			{"nothing matches", FindJobsOptions{Queue: "nowhere"}, []string{}},
		} {
			if got := ids(tc.opts); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
			}
		}
	})

	t.Run("Delete reports whether there was a job", func(t *testing.T) {
		t.Parallel()
		c, _, db := gwClient(t)
		gwSeedJob(t, db, "default", "job-1", Waiting, nil)
		if deleted, err := c.Jobs.Delete(bg(), "default", "job-1"); err != nil || !deleted {
			t.Fatalf("Delete = %v, %v; want true", deleted, err)
		}
		if deleted, err := c.Jobs.Delete(bg(), "default", "job-1"); err != nil || deleted {
			t.Fatalf("second Delete = %v, %v; want false", deleted, err)
		}
	})

	t.Run("Pause and Resume", func(t *testing.T) {
		t.Parallel()
		c, _, db := gwClient(t)
		gwSeedJob(t, db, "default", "job-1", Waiting, nil)
		paused, err := c.Jobs.Pause(bg(), "default", "job-1")
		if err != nil || paused == nil || !paused.Paused || paused.DelayUntil != maxSafeInteger {
			t.Fatalf("Pause = %+v, %v", paused, err)
		}
		resumed, err := c.Jobs.Resume(bg(), "default", "job-1")
		if err != nil || resumed == nil || resumed.Paused {
			t.Fatalf("Resume = %+v, %v", resumed, err)
		}
		if ghost, err := c.Jobs.Pause(bg(), "default", "ghost"); ghost != nil || err != nil {
			t.Fatalf("Pause of nothing = %v, %v; want nil, nil", ghost, err)
		}
	})

	t.Run("a refused action is the gateway's error", func(t *testing.T) {
		t.Parallel()
		c, _, db := gwClient(t)
		gwSeedJob(t, db, "default", "job-1", Processing, nil)
		_, err := c.Jobs.Pause(bg(), "default", "job-1")
		if err == nil || !strings.HasPrefix(err.Error(), `[hound-client] management.jobs.pause failed: Cannot pause job with status "processing"`) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("Promote runs a delayed job now", func(t *testing.T) {
		t.Parallel()
		c, h, _ := gwClient(t)
		ran := make(chan struct{}, 1)
		h.On("later.evt", func(*Ctx) error { ran <- struct{}{}; return nil })
		gwStart(t, h)
		id, err := h.EmitAsync(bg(), "later.evt", nil, EmitOptions{Delay: time.Now().Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		if job, err := c.Jobs.Promote(bg(), "default", id); err != nil || job == nil {
			t.Fatalf("Promote = %v, %v", job, err)
		}
		select {
		case <-ran:
		case <-time.After(3 * time.Second):
			t.Fatal("the promoted job never ran")
		}
	})
}

func TestClientQueues(t *testing.T) {
	t.Parallel()
	c, _, db := gwClient(t)
	gwSeedJob(t, db, "payments", "job-w", Waiting, nil)
	gwSeedJob(t, db, "payments", "job-f", Failed, nil)

	stats, err := c.Queues.Stats(bg(), "payments")
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if want := (QueueStats{Waiting: 1, Failed: 1, Total: 2}); stats != want {
		t.Errorf("Stats = %+v, want %+v", stats, want)
	}

	paused := func() bool {
		t.Helper()
		queues, err := c.Queues.Find(bg())
		if err != nil {
			t.Fatalf("Find: %v", err)
		}
		if len(queues) != 1 || queues[0].Name != "payments" {
			t.Fatalf("Find = %+v, want payments alone", queues)
		}
		return queues[0].Paused
	}
	if paused() {
		t.Fatal("the queue starts paused")
	}
	if err := c.Queues.Pause(bg(), "payments"); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if !paused() {
		t.Error("Pause did not pause the queue")
	}
	if err := c.Queues.Resume(bg(), "payments"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if paused() {
		t.Error("Resume did not resume the queue")
	}

	if err := c.Queues.Reset(bg(), "payments"); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if stats, err := c.Queues.Stats(bg(), "payments"); err != nil || stats != (QueueStats{}) {
		t.Errorf("Stats after Reset = %+v, %v; want nothing left", stats, err)
	}
}

func TestClientReindex(t *testing.T) {
	t.Parallel()
	c, _, db := gwClient(t)
	if _, err := db.Set(bg(), "queues:legacy:job-1:waiting", mustJSON(t, map[string]any{
		"id":        "job-1",
		"state":     map[string]any{"name": "test.event", "queue": "legacy", "data": map[string]any{}, "options": map[string]any{}},
		"status":    "waiting",
		"timestamp": time.Now().UnixMilli(),
	})); err != nil {
		t.Fatal(err)
	}
	if job, _ := c.Jobs.Get(bg(), "legacy", "job-1"); job == nil {
		t.Fatal("Get reads the record directly and should not need the index")
	}
	if jobs, err := c.Jobs.Find(bg(), FindJobsOptions{Queue: "legacy"}); err != nil || len(jobs) != 0 {
		t.Fatalf("Find before Reindex = %v, %v; want nothing", jobs, err)
	}
	if n, err := c.Reindex(bg()); err != nil || n != 1 {
		t.Fatalf("Reindex = %d, %v; want 1", n, err)
	}
	if jobs, err := c.Jobs.Find(bg(), FindJobsOptions{Queue: "legacy"}); err != nil || len(jobs) != 1 {
		t.Fatalf("Find after Reindex = %v, %v; want the job", jobs, err)
	}
}

func TestClientManagementIsAnErrorWithoutOne(t *testing.T) {
	t.Parallel()
	base, _, _ := gwGateway(t) // no Management: every /management route is 404
	c := NewClient(base+"/", "")
	if _, err := c.Jobs.Find(bg(), FindJobsOptions{}); err == nil || err.Error() != "[hound-client] management.jobs.find failed: not found" {
		t.Errorf("Find: err = %v", err)
	}
	if _, err := c.Queues.Stats(bg(), "default"); err == nil {
		t.Error("Stats: no error from a gateway with no management")
	}
	if _, err := c.Reindex(bg()); err == nil {
		t.Error("Reindex: no error from a gateway with no management")
	}
	// The trailing slash on the base URL is trimmed, or this would be //emit.
	if _, err := c.EmitAsync(bg(), "still.works", nil); err != nil {
		t.Errorf("EmitAsync: %v", err)
	}
}

func TestClientAuth(t *testing.T) {
	t.Parallel()
	c, h, db := gwClient(t, func(o *GatewayOptions) { o.Auth = "secret-token" })
	gwSeedJob(t, db, "default", "job-1", Waiting, nil)

	t.Run("sends the bearer token", func(t *testing.T) {
		if _, err := c.EmitAsync(bg(), "user.created", nil); err != nil {
			t.Errorf("EmitAsync: %v", err)
		}
		if job, err := c.Jobs.Get(bg(), "default", "job-1"); err != nil || job == nil {
			t.Errorf("Jobs.Get = %v, %v", job, err)
		}
		// The stream is a request of its own, built apart from the others. A
		// listener on the Hound is the gateway having let it in.
		ctx, cancel := context.WithCancel(bg())
		defer cancel()
		ended := make(chan error, 1)
		go func() { ended <- c.OnJobFinished(ctx, "", func(Finished) {}) }()
		eventually(t, 3*time.Second, "the authorised stream to subscribe", func() bool { return gwListeners(h) == 1 })
		cancel()
		if err := <-ended; !errors.Is(err, context.Canceled) {
			t.Errorf("OnJobFinished returned %v, want context.Canceled", err)
		}
	})

	for name, token := range map[string]string{"no token": "", "the wrong token": "wrong-token"} {
		t.Run(name+" is refused", func(t *testing.T) {
			stranger := NewClient(c.URL, token)
			if _, err := stranger.EmitAsync(bg(), "user.created", nil); err == nil || !strings.Contains(err.Error(), "401") {
				t.Errorf("EmitAsync: err = %v, want a 401", err)
			}
			// A 401 is not "no such job".
			if job, err := stranger.Jobs.Get(bg(), "default", "job-1"); err == nil || job != nil {
				t.Errorf("Jobs.Get = %v, %v; want a 401", job, err)
			}
			if err := stranger.OnJobFinished(bg(), "", func(Finished) {}); err == nil || !strings.Contains(err.Error(), "401") {
				t.Errorf("OnJobFinished: err = %v, want a 401", err)
			}
		})
	}
}
