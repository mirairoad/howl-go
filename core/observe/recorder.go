package observe

import (
	"context"
	"strconv"
	"strings"
	"sync"
)

// Recorder is a Tracer that keeps every span it opened, for tests: the
// framework's own, and an application's that want to assert "this request
// touched the database once". Spans nest through the context the way real
// ones do, so Parent is set for a span opened with a context another span
// returned.
type Recorder struct {
	mu    sync.Mutex
	spans []*Recorded
}

// Recorded is what a Recorder kept of one span.
type Recorded struct {
	Name   string
	Parent *Recorded
	Attrs  map[string]any
	Events []string
	Err    error
	Ended  bool
}

type recordedKey struct{}

// Start implements Tracer.
func (r *Recorder) Start(ctx context.Context, name string) (context.Context, Span) {
	s := &Recorded{Name: name, Attrs: map[string]any{}}
	s.Parent, _ = ctx.Value(recordedKey{}).(*Recorded)
	r.mu.Lock()
	r.spans = append(r.spans, s)
	r.mu.Unlock()
	return context.WithValue(ctx, recordedKey{}, s), s
}

// Current implements Tracer.
func (r *Recorder) Current(ctx context.Context) Span {
	if s, ok := ctx.Value(recordedKey{}).(*Recorded); ok {
		return s
	}
	return noop{}
}

// Inject implements Carrier: the span on ctx, as a string that means
// something only to the Recorder that wrote it.
func (r *Recorder) Inject(ctx context.Context) string {
	s, ok := ctx.Value(recordedKey{}).(*Recorded)
	if !ok {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, known := range r.spans {
		if known == s {
			return "recorded-" + strconv.Itoa(i)
		}
	}
	return ""
}

// Extract implements Carrier: a span opened with the returned context has
// the injected one as its Parent, as if no process boundary had been crossed.
func (r *Recorder) Extract(ctx context.Context, carried string) context.Context {
	i, err := strconv.Atoi(strings.TrimPrefix(carried, "recorded-"))
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil || i < 0 || i >= len(r.spans) {
		return ctx
	}
	return context.WithValue(ctx, recordedKey{}, r.spans[i])
}

// Spans is everything recorded so far, in the order it was opened.
func (r *Recorder) Spans() []*Recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*Recorded(nil), r.spans...)
}

// Named is the recorded spans with this name.
func (r *Recorder) Named(name string) []*Recorded {
	var out []*Recorded
	for _, s := range r.Spans() {
		if s.Name == name {
			out = append(out, s)
		}
	}
	return out
}

func (s *Recorded) Set(key string, value any) { s.Attrs[key] = value }
func (s *Recorded) Event(name string)         { s.Events = append(s.Events, name) }
func (s *Recorded) End(err error)             { s.Err, s.Ended = err, true }
