package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"

	"github.com/mirairoad/howl-go/core/observe"
	"github.com/mirairoad/howl-go/core/router"
)

// Loader fetches what one page draws. Made by Load, listed in Config.Loaders.
type Loader struct {
	of   reflect.Type
	load func(*http.Request) (any, error)
}

// Load names the function that fetches a page's Data. The type it returns is
// what joins the two, so there is no path to keep in step:
//
//	app.Load(func(r *http.Request) (clients.Data, error) { … })
//
// It is called after the middleware and Config.Data, with both on r's context
// and the route's parameters in r.PathValue. The error is the page's answer:
// ErrNotFound is the 404 page, a Goto is a redirect, and anything else is
// Config.OnError — never a page drawn as if there were nothing to show.
//
// Everything it returns may reach the browser as JSON, whatever the page does
// with it. Who may see what is decided here.
func Load[T any](f func(*http.Request) (T, error)) Loader {
	return Loader{of: reflect.TypeFor[T](), load: func(r *http.Request) (any, error) { return f(r) }}
}

// ErrNotFound is a loader's answer for a page about something that is not
// there, or not this visitor's to know about.
var ErrNotFound = errors.New("not found")

// Goto is a loader's answer for a page that is somewhere else.
type Goto struct{ URL string }

func (g Goto) Error() string { return "see " + g.URL }

// HeaderData says the browser can draw this page itself and wants only its
// data. It is sent beside X-Partial, so every middleware that already treats a
// navigation differently from a document treats this one the same way, and a
// server that has no loader for the page answers with the fragment.
const HeaderData = "X-Howl-Data"

// loaders indexes cfg.Loaders by type, and refuses a table with a page that
// has none: at startup, where a test or a deploy sees it, and not on the first
// visit to that page.
func loaders(cfg Config) map[reflect.Type]Loader {
	out := make(map[reflect.Type]Loader, len(cfg.Loaders))
	for _, l := range cfg.Loaders {
		if _, twice := out[l.of]; twice {
			panic(fmt.Sprintf("app: two loaders return %s", l.of))
		}
		out[l.of] = l
	}
	for _, rt := range cfg.Routes {
		if rt.View == nil {
			continue
		}
		if _, ok := out[rt.View.Type]; !ok {
			panic(fmt.Sprintf("app: %s draws %s and no loader returns one: add app.Load to Config.Loaders", rt.Pattern, rt.View.Type))
		}
	}
	return out
}

// answer writes a loader's error. Two of them are answers and not failures, and
// a trace that called every missing page an error would hide the ones that are.
func (a *App) answer(w http.ResponseWriter, r *http.Request, span observe.Span, err error) {
	var to Goto
	switch {
	case errors.As(err, &to):
		span.End(nil)
		Redirect(w, r, to.URL, http.StatusSeeOther)
	case errors.Is(err, ErrNotFound):
		span.End(nil)
		a.notFound(w, r)
	default:
		span.End(err)
		a.fail(w, r, fmt.Errorf("load %s: %w", r.URL.Path, err))
	}
}

// sendData answers a navigation the browser draws.
func (a *App) sendData(w http.ResponseWriter, r *http.Request, bootstrap, data any) (int, error) {
	b, err := json.Marshal(struct {
		Bootstrap any `json:"bootstrap,omitempty"`
		RouteData any `json:"routeData"`
	}{bootstrap, data})
	if err != nil {
		return 0, fmt.Errorf("data of %s: %w", r.URL.Path, err)
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "private, no-cache")
	h.Add("Vary", "X-Partial, "+HeaderData)
	w.Write(b) //nolint:errcheck // the client is gone; nothing to do
	return len(b), nil
}

func wantsData(r *http.Request, rt router.Route) bool {
	return rt.Client && rt.View != nil && r.Header.Get(HeaderData) != ""
}
