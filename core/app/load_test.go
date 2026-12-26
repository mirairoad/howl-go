package app

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/a-h/templ"

	"github.com/mirairoad/howl-go/core/observe"
	"github.com/mirairoad/howl-go/core/router"
)

type clientData struct{ Name, Seen string }

type nameKey struct{}

// Frame is how the page names itself in the layout above it.
func (d clientData) Frame(ctx context.Context) context.Context {
	return context.WithValue(ctx, nameKey{}, d.Name)
}

func drawn(f func(ctx context.Context) string) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		_, err := io.WriteString(w, f(ctx))
		return err
	})
}

// clientsApp is one page with a loader, in a layout that wants the page's name.
func clientsApp(client bool) *App {
	return New(Config{
		Routes: []router.Route{{
			Pattern: "/clients/{id}", Client: client,
			View: router.ViewOf(func(d clientData) templ.Component {
				return drawn(func(context.Context) string { return "<p>" + d.Name + " " + d.Seen + "</p>" })
			}, func(d clientData) templ.Component {
				return drawn(func(context.Context) string { return "<title>" + html.EscapeString(d.Name) + "</title>" })
			}),
			Layouts: []router.Wrapper{func() templ.Component {
				return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
					name, _ := ctx.Value(nameKey{}).(string)
					io.WriteString(w, "<h1>"+name+"</h1>") //nolint:errcheck
					return templ.GetChildren(ctx).Render(ctx, w)
				})
			}},
		}},
		Shell: func(string, string) templ.Component {
			return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
				io.WriteString(w, "<html>") //nolint:errcheck
				return templ.GetChildren(ctx).Render(ctx, w)
			})
		},
		NotFound: func(string) templ.Component { return drawn(func(context.Context) string { return "no such page" }) },
		Data:     func(ctx context.Context, _ string) context.Context { return context.WithValue(ctx, viewerKey{}, "ada") },
		Bootstrap: func(ctx context.Context, path string) any {
			return map[string]any{"viewer": ctx.Value(viewerKey{}), "path": path}
		},
		OnError: func(w http.ResponseWriter, _ *http.Request, err error) { http.Error(w, "sorry: "+err.Error(), 500) },
		Loaders: []Loader{Load(func(r *http.Request) (clientData, error) {
			switch id := r.PathValue("id"); id {
			case "gone":
				return clientData{}, ErrNotFound
			case "moved":
				return clientData{}, Goto{"/clients/new"}
			case "broken":
				return clientData{}, errors.New("the database is away")
			default:
				viewer, _ := r.Context().Value(viewerKey{}).(string)
				return clientData{Name: id, Seen: "by " + viewer}, nil
			}
		})},
	})
}

type viewerKey struct{}

func ask(a *App, path string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	for _, h := range headers {
		r.Header.Set(h, "1")
	}
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, r)
	return w
}

func TestAPageIsDrawnFromItsLoader(t *testing.T) {
	const page = "<h1>acme</h1><p>acme by ada</p>"
	if got := ask(clientsApp(true), "/clients/acme").Body.String(); got != "<html>"+page {
		t.Errorf("document: %s", got)
	}
	if got := ask(clientsApp(true), "/clients/acme", "X-Partial").Body.String(); !strings.HasSuffix(got, "</template>"+page) {
		t.Errorf("fragment: %s", got)
	}
}

// The browser's half: the same loader, the same URL, the same middleware, and
// the page drawn from what it returned is the server's own fragment.
func TestTheBrowserDrawsWhatTheServerWould(t *testing.T) {
	a := clientsApp(true)
	w := ask(a, "/clients/acme", "X-Partial", HeaderData)
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type %q: %s", ct, w.Body)
	}
	if v := strings.Join(w.Header().Values("Vary"), ", "); !strings.Contains(v, HeaderData) {
		t.Errorf("Vary %q: a cache could hand this JSON to a browser that asked for the page", v)
	}
	var viewer string
	got, ok, err := router.Local(a.cfg.Routes, "/clients/acme", w.Body.String(), func(ctx context.Context, p router.RenderPayload) (context.Context, error) {
		var b struct{ Viewer string }
		err := json.Unmarshal(p.Bootstrap, &b)
		viewer = b.Viewer
		return ctx, err
	})
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if want := ask(a, "/clients/acme", "X-Partial").Body.String(); got != want {
		t.Errorf("browser: %s\nserver:  %s", got, want)
	}
	if viewer != "ada" {
		t.Errorf("the state every page shares did not arrive: %q", viewer)
	}
}

// The state every page shares goes with the data and nowhere else: one
// application's search box had put what was typed into every document.
func TestADocumentDoesNotCarryWhatEveryAnswerBrings(t *testing.T) {
	client := func(a *App) any {
		var got any
		rt := router.Route{Pattern: "/plain", Page: func() templ.Component {
			return drawn(func(ctx context.Context) string { got = router.ClientConfig(ctx).Bootstrap; return "" })
		}}
		a.Render(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/plain", nil), rt, rt.Component())
		return got
	}
	if got := client(clientsApp(true)); got != nil {
		t.Errorf("a document carries %v", got)
	}
	if got := client(clientsApp(false)); got == nil {
		t.Error("an application with no page that brings it lost its bootstrap")
	}
}

func TestTheHeadIsDrawnFromTheDataToo(t *testing.T) {
	a := clientsApp(true)
	title := "<title>acme &amp; co</title>"
	if got := ask(a, "/clients/acme%20&%20co", "X-Partial").Body.String(); !strings.Contains(got, title) {
		t.Errorf("fragment: %s", got)
	}
}

// A missing page is an answer. Counted as a failed render it would bury the
// renders that failed.
func TestOnlyAFailureFailsTheSpan(t *testing.T) {
	a := clientsApp(true)
	for path, failed := range map[string]bool{"/clients/acme": false, "/clients/gone": false, "/clients/moved": false, "/clients/broken": true} {
		rec := &observe.Recorder{}
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-Partial", "1")
		r.Header.Set(HeaderData, "1")
		a.Handler().ServeHTTP(httptest.NewRecorder(), r.WithContext(observe.With(r.Context(), rec)))
		spans := rec.Named("howl.render /clients/{id}")
		if len(spans) != 1 || !spans[0].Ended || spans[0].Attrs["howl.mode"] != "data" || (spans[0].Err != nil) != failed {
			t.Errorf("%s: %+v, want failed %v", path, spans, failed)
		}
	}
}

func TestALoadersErrorIsTheAnswer(t *testing.T) {
	a := clientsApp(true)
	for _, headers := range [][]string{nil, {"X-Partial"}, {"X-Partial", HeaderData}} {
		if w := ask(a, "/clients/gone", headers...); w.Code != 404 || !strings.Contains(w.Body.String(), "no such page") {
			t.Errorf("%v: missing: %d %s", headers, w.Code, w.Body)
		}
		if w := ask(a, "/clients/broken", headers...); w.Code != 500 || !strings.Contains(w.Body.String(), "the database is away") {
			t.Errorf("%v: failing: %d %s", headers, w.Code, w.Body)
		}
		w := ask(a, "/clients/moved", headers...)
		if len(headers) == 0 && (w.Code != 303 || w.Header().Get("Location") != "/clients/new") {
			t.Errorf("moved: %d %v", w.Code, w.Header())
		}
		if len(headers) > 0 && w.Header().Get(HeaderLocation) != "/clients/new" {
			t.Errorf("%v: moved: %d %v", headers, w.Code, w.Header())
		}
	}
}

func TestAServerPageNeverSendsItsData(t *testing.T) {
	w := ask(clientsApp(false), "/clients/acme", "X-Partial", HeaderData)
	if !strings.Contains(w.Body.String(), "<p>acme by ada</p>") {
		t.Errorf("asked for data the page is not marked to give: %s", w.Body)
	}
}

func TestAPageWithoutItsLoaderStopsTheProgram(t *testing.T) {
	defer func() {
		if msg, _ := recover().(string); !strings.Contains(msg, "/x draws app.clientData and no loader returns one") {
			t.Errorf("said %q", msg)
		}
	}()
	New(Config{Routes: []router.Route{{Pattern: "/x", View: router.ViewOf(func(clientData) templ.Component { return nil })}}})
}
