// Package router is the route model shared by the generated table, the pages,
// the HTTP mux and the wasm build. It is a leaf: it imports nothing from the
// app, so page packages can import it without creating a cycle with the
// generated table that imports them.
package router

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/a-h/templ"
)

// Wrapper is a layout.templ: a component that renders `{ children... }`.
type Wrapper func() templ.Component

// Route is one filesystem-derived route. Everything here is produced by
// tools/fsroutes at build time; nothing is written by hand.
type Route struct {
	Pattern string // "/dashboard/metrics", "/posts/{id}"
	// Label is the short text for nav and tabs, derived from the file or
	// directory name. The document title is NOT this — it comes from Head.
	Label string
	Page  func() templ.Component
	// View is Page for a page with an argument, `templ Page(d Data)`, and Page
	// is then nil until With gives it one. See View.
	View *View
	// Head is an optional `templ Head()` in the page file. Its output is merged
	// into <head>, so a page can set its own <title> and pull in <link>/<meta>.
	Head func() templ.Component
	// Mount is an optional `func Mount()` in the page file: a lifecycle hook
	// that runs in the browser after the markup is in the DOM. It is a plain
	// func, so it needs no build tag and lives in the same table the server
	// uses — where it is simply never called.
	Mount func()
	// Unmount runs just before this page's markup is replaced. Anything Mount
	// registered — a store subscription, a timer, an observer — is released
	// here. Without it a subscription outlives its DOM and fires against nodes
	// that no longer exist.
	Unmount func()
	Layouts []Wrapper // outermost first
	Client  bool      // file named *.client.templ -> the wasm build renders it
	// Raw marks a route that answers with its own markup and nothing else: no
	// document shell, no head template. From *.raw.templ. For embeds, print
	// views, and fragments consumed by something that is not our client
	// runtime. A *.bare.templ route keeps the shell and only drops its layout
	// chain, which needs no field here — the generator simply emits no layouts.
	Raw bool
	// Data is this route's own client-data endpoint, from `//howl:data`. The
	// browser fetches it before rendering this route and hands the body to the
	// renderer. Empty means fall back to Config.ClientData — which is what
	// every route did before per-route data existed.
	Data string
	// Cache is how long the server may reuse this page's rendered response,
	// from `//howl:cache`. Zero renders every request. core/app only ever
	// shares a response between visitors who send no cookie and no
	// Authorization, so a page that greets the signed-in user is never
	// handed to someone else — see app.Config.Cache.
	Cache time.Duration
	// Public marks a page strangers arrive at cold — a home page, a landing
	// page, pricing — from `//howl:public`. Its first paint is worth more than
	// its second navigation, so router.Styles writes the stylesheet into the
	// document where that pays, and `howl check` holds the file to what a
	// search engine and Lighthouse will ask of it.
	Public bool
}

var titleTag = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

// HeadParts renders the route's Head and splits the <title> out of it. The
// title is returned separately because the shell must emit exactly one <title>
// element: two in a document and the browser keeps the first, which would make
// a page's own title silently lose to the fallback.
//
// The returned title is plain text, not markup: it is unescaped here because it
// was extracted from rendered HTML, and every consumer escapes for its own
// context — templ for `<title>{ title }</title>`, html.EscapeString for the
// fragment, percent-encoding for the X-Title header. Returning it still escaped
// would double-escape the shell's title, so `A & B` reads as `A &amp;amp; B`.
func (r Route) HeadParts(ctx context.Context, fallback string) (title, rest string) {
	if r.Head == nil {
		return fallback, ""
	}
	var sb strings.Builder
	if err := r.Head().Render(ctx, &sb); err != nil {
		return fallback, ""
	}
	rendered := sb.String()
	title = fallback
	if m := titleTag.FindStringSubmatch(rendered); m != nil {
		title = html.UnescapeString(strings.TrimSpace(m[1]))
		rendered = titleTag.ReplaceAllString(rendered, "")
	}
	return title, strings.TrimSpace(rendered)
}

// Component composes the layout chain around the page. Layouts receive the
// inner tree as templ children, so `layout.templ` is written the obvious way.
func (r Route) Component() templ.Component {
	if r.Page == nil {
		// The browser's table (fsroutes_wasm_gen.go) carries the markup of
		// .client routes only. A renderer that asks for any other route's has
		// skipped the `rt.Client` check — and the answer to that is an error it
		// can report, not a nil call that takes the whole wasm instance, and
		// every Mount running in it, down with one panic.
		return templ.ComponentFunc(func(context.Context, io.Writer) error {
			return errors.New("router: " + r.Pattern + " has no markup in this build: only .client routes are compiled into the browser's table, and the server renders the rest")
		})
	}
	c := r.Page()
	for i := len(r.Layouts) - 1; i >= 0; i-- {
		c = wrap(r.Layouts[i], c)
	}
	return c
}

func wrap(l Wrapper, inner templ.Component) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		return l().Render(templ.WithChildren(ctx, inner), w)
	})
}

// Match reports whether a concrete path matches this route's pattern, filling
// in any {param} segments. Used by the wasm renderer, which has no mux.
func (r Route) Match(path string) (map[string]string, bool) {
	want := split(r.Pattern)
	got := split(path)
	if len(want) != len(got) {
		return nil, false
	}
	params := map[string]string{}
	for i, seg := range want {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			params[seg[1:len(seg)-1]] = got[i]
			continue
		}
		if seg != got[i] {
			return nil, false
		}
	}
	return params, true
}

func split(p string) []string {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// Lookup finds the route for a path. Static patterns win over dynamic ones, so
// /posts/new is not swallowed by /posts/{id}.
func Lookup(rs []Route, path string) (Route, map[string]string, bool) {
	var dyn Route
	var dynParams map[string]string
	found := false
	for _, r := range rs {
		params, ok := r.Match(path)
		if !ok {
			continue
		}
		if len(params) == 0 {
			return r, params, true
		}
		if !found {
			dyn, dynParams, found = r, params, true
		}
	}
	return dyn, dynParams, found
}

// Nav returns the routes that belong in the header: top level and static.
// Derived rather than declared — a nested route like /dashboard/metrics reaches
// the user through its own layout's tabs, and a route with a parameter has no
// single URL to link to.
func Nav(rs []Route) []Route {
	var out []Route
	for _, r := range rs {
		if strings.Contains(r.Pattern, "{") {
			continue
		}
		if strings.Count(strings.Trim(r.Pattern, "/"), "/") == 0 {
			out = append(out, r)
		}
	}
	return out
}

// PageData maps each pattern that declares its own client-data endpoint to
// that endpoint. Derived from the table, so adding a `//howl:data` line is
// enough and nothing is configured twice.
func PageData(rs []Route) map[string]string {
	var out map[string]string
	for _, r := range rs {
		if r.Data == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[r.Pattern] = r.Data
	}
	return out
}

// RawRoutes lists the patterns that are their own document. Derived from the
// table, so marking a file *.raw.templ is enough.
func RawRoutes(rs []Route) []string {
	var out []string
	for _, r := range rs {
		if r.Raw {
			out = append(out, r.Pattern)
		}
	}
	return out
}

// NeedsWasm lists the patterns that require the wasm binary — either because
// the browser renders them or because they have a lifecycle hook. The shell
// hands this to the client so nothing has to hardcode a path prefix.
func NeedsWasm(rs []Route) []string {
	var out []string
	for _, r := range rs {
		if r.Client || r.Mount != nil || r.Unmount != nil {
			out = append(out, r.Pattern)
		}
	}
	return out
}

// ViewRoutes lists the patterns the browser draws from a loader's data.
func ViewRoutes(rs []Route) []string {
	var out []string
	for _, r := range rs {
		if r.Client && r.View != nil {
			out = append(out, r.Pattern)
		}
	}
	return out
}

// Children returns the routes nested directly or indirectly under prefix,
// excluding prefix itself. Layouts use it to draw their own tab bars without
// knowing what lives beneath them.
func Children(rs []Route, prefix string) []Route {
	var out []Route
	for _, r := range rs {
		if strings.HasPrefix(r.Pattern, strings.TrimSuffix(prefix, "/")+"/") {
			out = append(out, r)
		}
	}
	return out
}

// StaticFile maps a pattern to its file on disk: "/about" -> "about/index.html".
func (r Route) StaticFile() string {
	p := strings.Trim(r.Pattern, "/")
	if p == "" {
		return "index.html"
	}
	return p + "/index.html"
}

// ---------------------------------------------------------------------------
// Context: layouts need the route table (to draw nav) and the active path (to
// highlight it) without importing the package that holds them.
// ---------------------------------------------------------------------------

type ctxKey int

const (
	routesKey ctxKey = iota
	currentKey
	paramsKey
	clientKey
	statusKey
	assetsKey
	stylesKey
)

func WithRoutes(ctx context.Context, rs []Route) context.Context {
	return context.WithValue(ctx, routesKey, rs)
}

func Routes(ctx context.Context) []Route {
	rs, _ := ctx.Value(routesKey).([]Route)
	return rs
}

func WithCurrent(ctx context.Context, path string) context.Context {
	return context.WithValue(ctx, currentKey, path)
}

func Current(ctx context.Context) string {
	s, _ := ctx.Value(currentKey).(string)
	return s
}

func WithParams(ctx context.Context, p map[string]string) context.Context {
	return context.WithValue(ctx, paramsKey, p)
}

func Param(ctx context.Context, name string) string {
	p, _ := ctx.Value(paramsKey).(map[string]string)
	return p[name]
}

// ---------------------------------------------------------------------------
// Response status
//
// A page that discovers, mid-render, that the thing it was asked for does not
// exist has to be able to say so. Without this a route like /blog/{id} answers
// "no such article" markup with HTTP 200 — a soft 404, invisible to crawlers
// and uptime checks alike.
//
// It lives here, not in the app package, because a page must be able to call it
// and a page may not import the server runtime: the generated table is in the
// page tree, so anything a page imports must stay a leaf. It is also why the
// wasm build does not carry net/http on account of a 404.
// ---------------------------------------------------------------------------

type statusHolder struct{ code int }

// WithStatus installs the status a render starts from. The server does this
// before rendering; anything else reading Status gets 200.
func WithStatus(ctx context.Context, code int) context.Context {
	return context.WithValue(ctx, statusKey, &statusHolder{code: code})
}

// SetStatus sets the response status from inside a component. It works because
// the page is rendered into a buffer first, so nothing has been sent yet.
func SetStatus(ctx context.Context, code int) {
	if h, ok := ctx.Value(statusKey).(*statusHolder); ok {
		h.code = code
	}
}

// NotFound is SetStatus(ctx, 404): the page renders its own "no such thing"
// markup and the response carries the status that says so.
func NotFound(ctx context.Context) { SetStatus(ctx, 404) }

// Status reports the status the response will carry.
func Status(ctx context.Context) int {
	if h, ok := ctx.Value(statusKey).(*statusHolder); ok {
		return h.code
	}
	return 200
}

// ---------------------------------------------------------------------------
// Client configuration
//
// What the browser needs to know about the Go half, published by the shell:
//
//	@templ.JSONScript("howl-client", router.ClientConfig(ctx))
//
// It lives here rather than in the app package because the shell is a page,
// and a page may not import the server runtime without a cycle.
// ---------------------------------------------------------------------------

// Client is the JSON app.js reads at boot.
type Client struct {
	// Wasm lists the patterns that require the wasm binary — routes the browser
	// renders, and routes with a lifecycle hook. Derived from the route table,
	// so adding .client to a file is enough; nothing is told about it twice.
	Wasm []string `json:"wasm"`
	// Data is the fallback JSON endpoint: fetched once and handed to any route
	// that does not name its own. Empty means no fetch at all.
	Data string `json:"data,omitempty"`
	// Pages maps a route pattern to its own data endpoint, from `//howl:data`.
	// A route listed here is fetched separately and gets only its own payload,
	// so ten client routes no longer share one blob unmarshalled as one type.
	// Absent from the JSON entirely when no route declares one.
	Pages map[string]string `json:"pages,omitempty"`
	// Bootstrap is runtime application state for this document: viewer,
	// permissions, settings, the running version. Unlike the route table above
	// it is evaluated per request, then kept by app.js for every local render.
	// Components must read the decoded value from ctx, never from process
	// globals whose server and wasm builds can disagree.
	Bootstrap any `json:"bootstrap,omitempty"`
	// Telemetry is where app.js posts what the server cannot see: how long a
	// navigation took in the browser, and the ones it rendered locally without
	// asking. Empty means the reporting code never runs. See otel.Navigations.
	Telemetry string `json:"telemetry,omitempty"`
	// Views lists the .client patterns whose data comes from their own URL, by
	// a loader. The browser asks for the page as it asks for a fragment, and
	// says it can draw this one.
	Views []string `json:"views,omitempty"`
	// Preload asks for the wasm renderer on whatever page this is, once it is
	// idle, and not only on or near a page it draws. From Config.Preload.
	Preload bool `json:"preload,omitempty"`
	// Live is the dev server's reload endpoint, set only when `howl dev` is in
	// front. Empty in production, where the client then loads no dev code at
	// all — not even the check for it.
	Live string `json:"live,omitempty"`
	// Raw lists the patterns that answer with their own document — no shell,
	// no layouts, from `*.raw.templ`. The client must not intercept a link to
	// one: swapping it into #outlet would wrap a standalone document in the
	// chrome of whatever page the user happened to be on, which is exactly the
	// thing .raw exists to avoid. Absent when no route is raw.
	Raw []string `json:"raw,omitempty"`
	// Binary and Exec are the content-hashed URLs of the wasm renderer and its
	// Go runtime shim. The client uses them instead of guessing a path, which
	// is what lets those two be cached for a year: the URL changes when the
	// build does, so the browser never has to ask whether it is still current.
	Binary string `json:"binary,omitempty"`
	Exec   string `json:"exec,omitempty"`
	// Build identifies the build that rendered this document. Every response
	// repeats it in X-Howl-Build; when the two disagree the client has outlived
	// its build, and its next navigation is a full load instead of a swap.
	Build string `json:"build,omitempty"`
}

// RenderPayload is the one value handed from app.js to the wasm renderer.
// Bootstrap survives navigation; RouteData is the payload fetched for this
// route. RawMessage keeps the framework independent of application types while
// letting the wasm entrypoint decode both into the same types SSR installed.
type RenderPayload struct {
	Bootstrap json.RawMessage `json:"bootstrap"`
	RouteData json.RawMessage `json:"routeData"`
}

// DecodeRenderPayload parses the second argument passed to howlRender.
func DecodeRenderPayload(data string) (RenderPayload, error) {
	var p RenderPayload
	err := json.Unmarshal([]byte(data), &p)
	return p, err
}

// Asset resolves a static file to its content-hashed URL:
//
//	<link rel="stylesheet" href={ router.Asset(ctx, "app.css") }/>
//
// A hashed URL can be cached forever, because changing the file changes the
// name. Without the resolver in context — a wasm build, a static export — it
// falls back to the plain path, which still works and merely revalidates.
func Asset(ctx context.Context, name string) string {
	if resolve, ok := ctx.Value(assetsKey).(func(string) string); ok {
		return resolve(name)
	}
	return "/static/" + name
}

// WithAssets installs the resolver. The server does this for every render.
func WithAssets(ctx context.Context, resolve func(string) string) context.Context {
	return context.WithValue(ctx, assetsKey, resolve)
}

func WithClient(ctx context.Context, c Client) context.Context {
	return context.WithValue(ctx, clientKey, c)
}

// ClientConfig returns what the shell should publish for the client runtime.
func ClientConfig(ctx context.Context) Client {
	c, _ := ctx.Value(clientKey).(Client)
	return c
}

// Under reports whether the active path sits inside prefix — for nav
// highlighting, where /dashboard should stay lit on /dashboard/metrics.
//
// "/" is an exact match only. Treating it as a prefix makes the root link
// current on every page, which is how a sidebar ends up with two entries lit at
// once — and, worse, how the server and the client runtime came to disagree:
// the client had the exclusion, this did not.
func Under(ctx context.Context, prefix string) bool {
	cur := Current(ctx)
	if cur == prefix {
		return true
	}
	if prefix == "" || prefix == "/" {
		return false
	}
	return strings.HasPrefix(cur, strings.TrimSuffix(prefix, "/")+"/")
}
