package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// dashboardServer mounts a dashboard the way an application does: under a
// prefix, behind StripPrefix.
func dashboardServer(t *testing.T, h *Hound, mod ...func(*DashboardOptions)) string {
	t.Helper()
	o := DashboardOptions{Hound: h, Guard: Open, Title: "tests"}
	for _, m := range mod {
		m(&o)
	}
	mux := http.NewServeMux()
	mux.Handle("/admin/jobs/", http.StripPrefix("/admin/jobs", Dashboard(o)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL + "/admin/jobs"
}

func dashboardOverviewOf(t *testing.T, base string) dashboardOverview {
	t.Helper()
	res := gwDo(t, http.MethodGet, base+"/api/overview", nil)
	if res.status != http.StatusOK {
		t.Fatalf("overview: %d %s", res.status, res.body)
	}
	var ov dashboardOverview
	if err := json.Unmarshal(res.body, &ov); err != nil {
		t.Fatal(err)
	}
	return ov
}

func queueNamed(t *testing.T, ov dashboardOverview, name string) dashboardQueue {
	t.Helper()
	for _, q := range ov.Queues {
		if q.Name == name {
			return q
		}
	}
	t.Fatalf("no queue %q in %+v", name, ov.Queues)
	return dashboardQueue{}
}

const sent = "X-Hound-Dashboard"

func TestDashboardNeedsAGuard(t *testing.T) {
	h, _ := newTestHound(t)
	defer func() {
		msg := fmt.Sprint(recover())
		if !strings.Contains(msg, "Guard") || !strings.Contains(msg, "jobs.Open") {
			t.Fatalf("a dashboard without a guard should refuse to be built and say how to say so; got %q", msg)
		}
	}()
	Dashboard(DashboardOptions{Hound: h})
}

func TestDashboardGuardStandsInFrontOfEveryRoute(t *testing.T) {
	h, _ := newTestHound(t)
	base := dashboardServer(t, h, func(o *DashboardOptions) {
		o.Guard = func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
		}
	})
	for _, path := range []string{"/", "/dashboard.js", "/dashboard.css", "/api/overview", "/api/jobs", "/api/events"} {
		if res := gwDo(t, http.MethodGet, base+path, nil); res.status != http.StatusTeapot {
			t.Errorf("GET %s got past the guard: %d", path, res.status)
		}
	}
	if res := gwDo(t, http.MethodPost, base+"/api/emit", `{"event":"x"}`, sent, "1"); res.status != http.StatusTeapot {
		t.Errorf("POST /api/emit got past the guard: %d", res.status)
	}
}

func TestDashboardServesItsPage(t *testing.T) {
	h, _ := newTestHound(t)
	base := dashboardServer(t, h)

	page := gwDo(t, http.MethodGet, base+"/", nil)
	if page.status != http.StatusOK || !strings.HasPrefix(page.header.Get("Content-Type"), "text/html") {
		t.Fatalf("page: %d %s", page.status, page.header.Get("Content-Type"))
	}
	csp := page.header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || strings.Contains(csp, "unsafe-inline") {
		t.Errorf("the page shows other people's text and must not allow inline script: %q", csp)
	}
	// Which is only true while the page has none to allow.
	html := string(page.body)
	if strings.Contains(html, "<script>") || strings.Contains(html, "<style") || strings.Contains(html, " style=") || strings.Contains(html, " onclick=") {
		t.Error("index.html carries inline script or style, which its own policy blocks")
	}
	for _, ref := range []string{`href="dashboard.css"`, `src="dashboard.js"`} {
		if !strings.Contains(html, ref) {
			t.Errorf("the page should load %s by a relative URL, so it works under any prefix", ref)
		}
	}

	etag := page.header.Get("ETag")
	if again := gwDo(t, http.MethodGet, base+"/", nil, "If-None-Match", etag); again.status != http.StatusNotModified || len(again.body) != 0 {
		t.Errorf("an unchanged page should be a 304 with no body: %d, %d bytes", again.status, len(again.body))
	}
	for path, kind := range map[string]string{"/dashboard.css": "text/css", "/dashboard.js": "text/javascript"} {
		res := gwDo(t, http.MethodGet, base+path, nil)
		if res.status != http.StatusOK || !strings.HasPrefix(res.header.Get("Content-Type"), kind) || len(res.body) == 0 {
			t.Errorf("%s: %d %q, %d bytes", path, res.status, res.header.Get("Content-Type"), len(res.body))
		}
	}
	if res := gwDo(t, http.MethodGet, base+"/nothing", nil); res.status != http.StatusNotFound {
		t.Errorf("an unknown path: %d", res.status)
	}
}

// The browser cannot be told not to send a cross-site POST with the operator's
// cookies. It can be relied on not to add a header to one.
func TestDashboardRefusesAWriteWithoutItsHeader(t *testing.T) {
	h, _ := newTestHound(t)
	h.On("mail", func(*Ctx) error { return nil })
	base := dashboardServer(t, h)

	body := `{"event":"mail","data":{"to":"a"}}`
	if res := gwDo(t, http.MethodPost, base+"/api/emit", body); res.status != http.StatusForbidden {
		t.Fatalf("a POST without %s: %d %s", sent, res.status, res.body)
	}
	if res := gwDo(t, http.MethodPost, base+"/api/queues/default/pause", nil); res.status != http.StatusForbidden {
		t.Fatalf("a pause without %s: %d", sent, res.status)
	}
	if ov := dashboardOverviewOf(t, base); queueNamed(t, ov, "default").Total != 0 || queueNamed(t, ov, "default").Paused {
		t.Fatalf("a refused request changed something: %+v", ov.Queues)
	}

	res := gwDo(t, http.MethodPost, base+"/api/emit", body, sent, "1")
	var out struct{ JobID string }
	if err := json.Unmarshal(res.body, &out); err != nil || res.status != http.StatusOK || out.JobID != JobID("mail", map[string]string{"to": "a"}) {
		t.Fatalf("an emit with the header: %d %s", res.status, res.body)
	}
	if got := queueNamed(t, dashboardOverviewOf(t, base), "default").Waiting; got != 1 {
		t.Fatalf("waiting = %d after one emit", got)
	}
}

func TestDashboardReadOnly(t *testing.T) {
	h, _ := newTestHound(t)
	h.On("mail", func(*Ctx) error { return nil })
	base := dashboardServer(t, h, func(o *DashboardOptions) { o.ReadOnly = true })

	if !dashboardOverviewOf(t, base).ReadOnly {
		t.Error("the page is not told it is read-only, and would offer the buttons")
	}
	for _, path := range []string{"/api/emit", "/api/queues/default/pause", "/api/jobs/default/x/retry"} {
		if res := gwDo(t, http.MethodPost, base+path, `{"event":"mail"}`, sent, "1"); res.status != http.StatusForbidden {
			t.Errorf("POST %s on a read-only dashboard: %d", path, res.status)
		}
	}
	if res := gwDo(t, http.MethodDelete, base+"/api/jobs/default/x", nil, sent, "1"); res.status != http.StatusForbidden {
		t.Errorf("DELETE on a read-only dashboard: %d", res.status)
	}
}

func TestDashboardOverview(t *testing.T) {
	h, _ := newTestHound(t)
	h.On("mail", func(*Ctx) error { return nil }, HandlerOptions{Queue: "tasks", Concurrency: 2, Timeout: 30 * time.Second})
	h.On("broken", func(*Ctx) error { return errors.New("no route to host") }, HandlerOptions{Queue: "tasks"})
	h.On("nightly", func(*Ctx) error { return nil }, HandlerOptions{Queue: "scheduled", Repeat: Cron("0 3 * * *"), Attempts: 3})
	h.On("idle", func(*Ctx) error { return nil }, HandlerOptions{Queue: "quiet"})
	base := dashboardServer(t, h, func(o *DashboardOptions) { o.TraceURL = "https://traces.test/{traceId}" })
	if err := h.Start(bg()); err != nil {
		t.Fatal(err)
	}

	if _, err := h.EmitAndWait(bg(), "mail", map[string]int{"n": 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.EmitAndWait(bg(), "broken", nil); err == nil {
		t.Fatal("the broken job should have failed")
	}

	ov := dashboardOverviewOf(t, base)
	if ov.Title != "tests" || !ov.Running || ov.Concurrency != 10 || ov.TraceURL == "" {
		t.Errorf("header: %+v", ov)
	}
	tasks := queueNamed(t, ov, "tasks")
	if tasks.Completed != 1 || tasks.Failed != 1 || tasks.Total != 2 {
		t.Errorf("tasks = %+v, want one completed and one failed", tasks.QueueStats)
	}
	// A queue with a handler and no job yet is in nobody's registry, and is
	// still a queue.
	if quiet := queueNamed(t, ov, "quiet"); quiet.Total != 0 {
		t.Errorf("quiet = %+v", quiet)
	}

	byEvent := map[string]dashboardJob{}
	for _, j := range ov.Jobs {
		byEvent[j.Event] = j
	}
	if j := byEvent["mail"]; j.Queue != "tasks" || j.Concurrency != 2 || j.TimeoutMs != 30000 || j.Cron != "" || j.NextRun != 0 {
		t.Errorf("mail = %+v", j)
	}
	if j := byEvent["nightly"]; j.Cron != "0 3 * * *" || j.Attempts != 3 || j.NextRun <= ov.Now {
		t.Errorf("nightly = %+v, want its pattern and a next run after now (%d)", j, ov.Now)
	}

	var done, failed int
	for i := range ov.Runs.Completed {
		done, failed = done+ov.Runs.Completed[i], failed+ov.Runs.Failed[i]
	}
	if len(ov.Runs.Completed) != runBins || done != 1 || failed != 1 {
		t.Errorf("the strip holds %d completed and %d failed in %d bins, want 1 and 1 in %d", done, failed, len(ov.Runs.Completed), runBins)
	}
	if len(ov.Recent) != 2 || ov.Recent[0].Status != Failed || ov.Recent[0].Error != "no route to host" || ov.Recent[1].Status != Completed {
		t.Errorf("recent = %+v, want the failure first: it finished last", ov.Recent)
	}
}

// Stats counts a job under every state it has a record in. A screen that
// lists the jobs needing attention has to count each once, where it is now.
func TestDashboardCountsAJobWhereItIsNow(t *testing.T) {
	h, db := newTestHound(t)
	var calls atomic.Int32
	h.On("flaky", func(*Ctx) error {
		if calls.Add(1) == 1 {
			return errors.New("first try")
		}
		return nil
	})
	base := dashboardServer(t, h)
	if err := h.Start(bg()); err != nil {
		t.Fatal(err)
	}
	if _, err := h.EmitAndWait(bg(), "flaky", nil, EmitOptions{Attempts: 1, RetryDelay: 10 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}

	m := NewManagement(db, h)
	stats, err := m.Queues.Stats(bg(), "default")
	if err != nil || stats.Failed != 1 || stats.Completed != 1 {
		t.Fatalf("Stats = %+v (%v): the premise is one job on record as both", stats, err)
	}
	if q := queueNamed(t, dashboardOverviewOf(t, base), "default"); q.Failed != 0 || q.Completed != 1 || q.Total != 1 {
		t.Errorf("the dashboard counts %+v, want the one job, completed", q.QueueStats)
	}

	list := func(status string) []JobRecord {
		res := gwDo(t, http.MethodGet, base+"/api/jobs?status="+status, nil)
		var out []JobRecord
		if err := json.Unmarshal(res.body, &out); err != nil || res.status != http.StatusOK {
			t.Fatalf("jobs?status=%s: %d %s", status, res.status, res.body)
		}
		return out
	}
	if failed := list("failed"); len(failed) != 0 {
		t.Errorf("the failed tab lists a job that recovered: %+v", failed)
	}
	if completed := list("completed"); len(completed) != 1 || completed[0].Name != "flaky" {
		t.Errorf("the completed tab = %+v", completed)
	}
	// Hound's own listing is unchanged: every job with a failed record.
	if viaHound, err := m.Jobs.Find(bg(), FindJobsOptions{Status: Failed}); err != nil || len(viaHound) != 1 {
		t.Errorf("Management.Jobs.Find(failed) = %d records (%v), want hound's 1", len(viaHound), err)
	}
	if res := gwDo(t, http.MethodGet, base+"/api/jobs?limit=x", nil); res.status != http.StatusBadRequest {
		t.Errorf("a limit that is not a number: %d", res.status)
	}
}

func TestDashboardActsOnAJob(t *testing.T) {
	h, _ := newTestHound(t)
	h.On("mail", func(*Ctx) error { return nil })
	base := dashboardServer(t, h)

	// An id with a slash in it is one path segment, encoded.
	id := "tenant/42"
	if _, err := h.EmitAsync(bg(), "mail", map[string]int{"n": 1}, EmitOptions{ID: id, Delay: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	job := base + "/api/jobs/default/tenant%2F42"

	read := func() JobRecord {
		res := gwDo(t, http.MethodGet, job, nil)
		var rec JobRecord
		if err := json.Unmarshal(res.body, &rec); err != nil || res.status != http.StatusOK {
			t.Fatalf("GET job: %d %s", res.status, res.body)
		}
		return rec
	}
	if rec := read(); rec.ID != id || rec.Name != "mail" || rec.Paused {
		t.Fatalf("job = %+v", rec)
	}
	if res := gwDo(t, http.MethodPost, job+"/pause", nil, sent, "1"); res.status != http.StatusOK || !read().Paused {
		t.Fatalf("pause: %d %s", res.status, res.body)
	}
	if res := gwDo(t, http.MethodPost, job+"/resume", nil, sent, "1"); res.status != http.StatusOK || read().Paused {
		t.Fatalf("resume: %d %s", res.status, res.body)
	}
	if res := gwDo(t, http.MethodDelete, job, nil, sent, "1"); res.status != http.StatusOK {
		t.Fatalf("delete: %d %s", res.status, res.body)
	}
	if res := gwDo(t, http.MethodGet, job, nil); res.status != http.StatusNotFound {
		t.Fatalf("a deleted job: %d", res.status)
	}
}

func TestRunLogHoldsAQuarterOfAnHour(t *testing.T) {
	var l runLog
	for range 3 {
		l.add(Finished{JobID: "a", Queue: "q", Status: Completed})
	}
	l.add(Finished{JobID: "b", Queue: "q", Status: Failed, Error: "x"})

	now := time.Now()
	runs, recent := l.snapshot(now)
	last := len(runs.Completed) - 1
	// The clock may have crossed a bin between add and snapshot.
	if got := runs.Completed[last] + runs.Completed[last-1]; got != 3 {
		t.Errorf("completed in the newest bins = %d, want 3", got)
	}
	if got := runs.Failed[last] + runs.Failed[last-1]; got != 1 {
		t.Errorf("failed in the newest bins = %d, want 1", got)
	}
	if len(recent) != 4 || recent[0].JobID != "b" {
		t.Errorf("recent = %+v, want four, the newest first", recent)
	}
	if end := runs.Start + int64(runBins)*int64(runBin/time.Millisecond); end <= now.UnixMilli() || end-now.UnixMilli() > int64(runBin/time.Millisecond) {
		t.Errorf("the window ends %d ms after now, want inside the current bin", end-now.UnixMilli())
	}

	// The ring is reused: a bin written a lap ago must read as empty.
	later, _ := l.snapshot(now.Add(runBins * runBin))
	for i := range later.Completed {
		if later.Completed[i]+later.Failed[i] != 0 {
			t.Fatalf("bin %d still holds counts a lap later: %+v", i, later)
		}
	}

	for range recentRuns + 5 {
		l.add(Finished{JobID: "c", Status: Completed})
	}
	if _, recent := l.snapshot(time.Now()); len(recent) != recentRuns {
		t.Errorf("recent grew to %d, want it capped at %d", len(recent), recentRuns)
	}
}

func TestRegisteredListsHandlersInOrder(t *testing.T) {
	h, _ := newTestHound(t)
	h.On("b", func(*Ctx) error { return nil }, HandlerOptions{Queue: "tasks", Debounce: 1500 * time.Millisecond})
	h.On("a", func(*Ctx) error { return nil }, HandlerOptions{Repeat: Cron("*/5 * * * *"), Attempts: 2})

	got := h.Registered()
	want := []Registration{
		// Debounce is rounded up to whole seconds at registration.
		{Event: "b", Queue: "tasks", DebounceMs: 2000},
		{Event: "a", Queue: "default", Cron: "*/5 * * * *", Attempts: 2},
	}
	if len(got) != len(want) {
		t.Fatalf("Registered() = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Registered()[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}
