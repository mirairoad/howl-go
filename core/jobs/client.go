package jobs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Client is a Hound from the far side of its Gateway: the same emits and the
// same management calls, over HTTP, for a process that has no Redis.
//
// It is an AsyncEmitter and a WaitEmitter, so a job defined with Define is
// sent through it the way it is sent through a Hound, and typed the same:
//
//	client := jobs.NewClient("http://worker:8001", token)
//	id, err := tasks.UserRead.EmitAsync(ctx, client, tasks.UserReadData{Email: "a@b.c"})
//
// Hound generates a typed client for this. Go does not need to: the type is
// already on the Job.
type Client struct {
	// URL is the gateway's base URL, without a trailing slash.
	URL string
	// Auth is the bearer token, when the gateway requires one.
	Auth string
	// HTTP defaults to http.DefaultClient. EmitAndWait holds a request open
	// for as long as the job takes, so a client with a short Timeout cuts it
	// off.
	HTTP *http.Client

	Jobs   ClientJobs
	Queues ClientQueues
}

// NewClient returns a client for the gateway at baseURL.
func NewClient(baseURL, auth string) *Client {
	c := &Client{URL: strings.TrimRight(baseURL, "/"), Auth: auth}
	c.Jobs.c, c.Queues.c = c, c
	return c
}

// errNotFound is a 404: for a job, "there is none", which is not an error.
var errNotFound = errors.New("not found")

// call sends one request and decodes the answer into out. A status that is
// not 2xx is the gateway's own {"error": …} message, prefixed with what was
// being attempted.
func (c *Client) call(ctx context.Context, what, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Auth != "" {
		req.Header.Set("Authorization", "Bearer "+c.Auth)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return err
	}
	// 408 is /emit/wait's "the wait ran out", and has a body worth reading.
	if (res.StatusCode < 200 || res.StatusCode > 299) && res.StatusCode != http.StatusRequestTimeout {
		var e errorBody
		if json.Unmarshal(raw, &e) != nil || e.Error == "" {
			e.Error = res.Status
		}
		if res.StatusCode == http.StatusNotFound {
			return fmt.Errorf("[hound-client] %s failed: %s%w", what, e.Error, wrapNotFound{})
		}
		return fmt.Errorf("[hound-client] %s failed: %s", what, e.Error)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// wrapNotFound lets a 404 be recognised with errors.Is without adding
// anything to the message.
type wrapNotFound struct{}

func (wrapNotFound) Error() string        { return "" }
func (wrapNotFound) Is(target error) bool { return target == errNotFound }

type clientEmit struct {
	Event   string      `json:"event"`
	Data    any         `json:"data,omitempty"`
	Options EmitOptions `json:"options"`
}

// EmitAsync enqueues a job through the gateway and returns its id.
func (c *Client) EmitAsync(ctx context.Context, event string, data any, opts ...EmitOptions) (string, error) {
	var out struct {
		JobID string `json:"jobId"`
	}
	err := c.call(ctx, "emit", http.MethodPost, "/emit", clientEmit{event, data, first(opts)}, &out)
	return out.JobID, err
}

// EmitBatch enqueues many jobs through the gateway. The request is one body,
// so it is subject to the gateway's size cap: 1 MiB unless raised.
func (c *Client) EmitBatch(ctx context.Context, entries []BatchEntry) ([]string, error) {
	var out struct {
		JobIDs []string `json:"jobIds"`
	}
	if entries == nil {
		entries = []BatchEntry{} // null is not an array, and the gateway says so
	}
	err := c.call(ctx, "emitBatch", http.MethodPost, "/emit/batch", entries, &out)
	return out.JobIDs, err
}

// EmitAndWait enqueues a job and holds the request open until it finishes.
// The error is the job's on failure, and a *TimeoutError when the wait ran
// out — the gateway caps the wait at two minutes whatever Timeout says.
func (c *Client) EmitAndWait(ctx context.Context, event string, data any, opts ...EmitOptions) (string, error) {
	var out waitResult
	if err := c.call(ctx, "emitAndWait", http.MethodPost, "/emit/wait", clientEmit{event, data, first(opts)}, &out); err != nil {
		return "", err
	}
	switch {
	case out.Status == Completed:
		return out.JobID, nil
	case out.Status == "":
		return out.JobID, &TimeoutError{Message: "[hound-client] emitAndWait timed out: " + out.Error}
	}
	if out.Error == "" {
		out.Error = "unknown error"
	}
	return out.JobID, errors.New("[hound-client] job failed: " + out.Error)
}

// OnJobFinished streams job-finished events from the gateway, for one queue
// or — with queue "" — all of them, and blocks until ctx is cancelled or the
// stream ends. It does not reconnect: the caller knows whether a gap matters.
func (c *Client) OnJobFinished(ctx context.Context, queue string, fn func(Finished)) error {
	path := "/events"
	if queue != "" {
		path += "?queue=" + url.QueryEscape(queue)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+path, nil)
	if err != nil {
		return err
	}
	if c.Auth != "" {
		req.Header.Set("Authorization", "Bearer "+c.Auth)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("[hound-client] events failed: %s", res.Status)
	}

	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue // comments, the event name, the blank line between
		}
		var f Finished
		if json.Unmarshal([]byte(data), &f) == nil && f.JobID != "" {
			fn(f)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return sc.Err()
}

// Reindex rebuilds the job indexes. See Management.Reindex.
func (c *Client) Reindex(ctx context.Context) (int, error) {
	var out struct {
		Indexed int `json:"indexed"`
	}
	err := c.call(ctx, "management.reindex", http.MethodPost, "/management/reindex", nil, &out)
	return out.Indexed, err
}

// ClientJobs is Client.Jobs: Management.Jobs over HTTP. A job is addressed by
// queue and id rather than "{queue}:{jobId}", because that is what the path
// is made of.
type ClientJobs struct{ c *Client }

func jobPath(queue, jobID string) string {
	return "/management/jobs/" + url.PathEscape(queue) + "/" + url.PathEscape(jobID)
}

// Find lists jobs. See JobsAPI.Find.
func (j ClientJobs) Find(ctx context.Context, o FindJobsOptions) ([]JobRecord, error) {
	q := url.Values{}
	if o.Queue != "" {
		q.Set("queue", o.Queue)
	}
	if o.Status != "" {
		q.Set("status", string(o.Status))
	}
	if o.Limit > 0 {
		q.Set("limit", strconv.Itoa(o.Limit))
	}
	if o.Offset > 0 {
		q.Set("offset", strconv.Itoa(o.Offset))
	}
	path := "/management/jobs"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out []JobRecord
	err := j.c.call(ctx, "management.jobs.find", http.MethodGet, path, nil, &out)
	return out, err
}

func (j ClientJobs) one(ctx context.Context, what, method, path string) (*JobRecord, error) {
	var out JobRecord
	err := j.c.call(ctx, what, method, path, nil, &out)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Get returns a job, or nil when there is none.
func (j ClientJobs) Get(ctx context.Context, queue, jobID string) (*JobRecord, error) {
	return j.one(ctx, "management.jobs.get", http.MethodGet, jobPath(queue, jobID))
}

// Delete removes a job's records and reports whether there were any.
func (j ClientJobs) Delete(ctx context.Context, queue, jobID string) (bool, error) {
	var out struct {
		Deleted bool `json:"deleted"`
	}
	err := j.c.call(ctx, "management.jobs.delete", http.MethodDelete, jobPath(queue, jobID), nil, &out)
	return out.Deleted, err
}

func (j ClientJobs) act(ctx context.Context, queue, jobID, action string) (*JobRecord, error) {
	return j.one(ctx, "management.jobs."+action, http.MethodPost, jobPath(queue, jobID)+"/"+action)
}

// Pause, Resume, Promote and Retry are JobsAPI's, and like them answer nil
// for a job that does not exist.
func (j ClientJobs) Pause(ctx context.Context, queue, jobID string) (*JobRecord, error) {
	return j.act(ctx, queue, jobID, "pause")
}
func (j ClientJobs) Resume(ctx context.Context, queue, jobID string) (*JobRecord, error) {
	return j.act(ctx, queue, jobID, "resume")
}
func (j ClientJobs) Promote(ctx context.Context, queue, jobID string) (*JobRecord, error) {
	return j.act(ctx, queue, jobID, "promote")
}
func (j ClientJobs) Retry(ctx context.Context, queue, jobID string) (*JobRecord, error) {
	return j.act(ctx, queue, jobID, "retry")
}

// ClientQueues is Client.Queues: Management.Queues over HTTP.
type ClientQueues struct{ c *Client }

// Find lists the queues.
func (q ClientQueues) Find(ctx context.Context) ([]QueueRecord, error) {
	var out []QueueRecord
	err := q.c.call(ctx, "management.queues.find", http.MethodGet, "/management/queues", nil, &out)
	return out, err
}

// Stats counts a queue's jobs by status.
func (q ClientQueues) Stats(ctx context.Context, queue string) (QueueStats, error) {
	var out QueueStats
	err := q.c.call(ctx, "management.queues.stats", http.MethodGet, "/management/queues/"+url.PathEscape(queue)+"/stats", nil, &out)
	return out, err
}

func (q ClientQueues) act(ctx context.Context, queue, action string) error {
	return q.c.call(ctx, "management.queues."+action, http.MethodPost, "/management/queues/"+url.PathEscape(queue)+"/"+action, nil, nil)
}

// Pause, Resume and Reset are QueuesAPI's. Reset has no undo.
func (q ClientQueues) Pause(ctx context.Context, queue string) error {
	return q.act(ctx, queue, "pause")
}
func (q ClientQueues) Resume(ctx context.Context, queue string) error {
	return q.act(ctx, queue, "resume")
}
func (q ClientQueues) Reset(ctx context.Context, queue string) error {
	return q.act(ctx, queue, "reset")
}
