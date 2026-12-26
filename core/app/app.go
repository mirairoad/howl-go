// Package app is the server runtime: everything an application would otherwise
// copy into its own main.go. Give it a route table and a document shell and it
// serves SSR, SPA fragments, the wasm renderer's assets, and a static export.
package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/a-h/templ"

	"github.com/mirairoad/howl-go/core/cache"
	"github.com/mirairoad/howl-go/core/mw"
	"github.com/mirairoad/howl-go/core/observe"
	"github.com/mirairoad/howl-go/core/router"
	"github.com/mirairoad/howl-go/core/runtime"
)

// Shell renders the document around a page. An application supplies this from
// its own app.templ; the framework only needs the title and the head fragment.
type Shell func(title, head string) templ.Component

// Config is everything the runtime needs that it cannot derive.
type Config struct {
	Routes []router.Route
	Shell  Shell
	// NotFound renders the body of a 404. Optional.
	NotFound func(path string) templ.Component
	// Public is the application's own static files, served under /static/.
	// The framework's client runtime is layered underneath automatically.
	Public fs.FS
	// Data decorates the context for every render: page data, plus anything an
	// application wants its components to read. Optional.
	Data func(ctx context.Context, path string) context.Context
	Addr string

	// Use is the middleware chain, outermost first. It wraps everything —
	// pages, static files and any handler the application adds to the mux.
	Use []mw.Middleware
	// OnError renders the response when a component fails to render. Because
	// pages are rendered into a buffer before anything is sent, this still owns
	// the status line: a half-written page is never flushed to the client.
	// Optional; the default is a plain 500.
	OnError func(w http.ResponseWriter, r *http.Request, err error)

	// StaticMaxAge is the Cache-Control lifetime for /static/. Zero means
	// revalidate-with-ETag, which is the safe default for unhashed names.
	StaticMaxAge time.Duration
	// StaticImmutable marks files that may be cached for a year — pass
	// app.Hashed for the usual app.9f8c2a1b.css convention.
	StaticImmutable func(name string) bool
	// Dev re-reads static files on every request instead of caching them.
	Dev bool
	// PublicDir serves /static/ from this directory instead of Public. Set it
	// to edit CSS without rebuilding the binary that embeds it; `howl dev` sets
	// it for you through HOWL_PUBLIC_DIR.
	PublicDir string

	// Log is the runtime's own logger — the startup line, render failures.
	// Defaults to slog.Default(); see core/console for the tinted one.
	Log *slog.Logger
	// RedirectTrailingSlash answers /about/ with a 301 to /about for every
	// page route — howl (TS)'s trailingSlashes('never'). One URL per page, so
	// a crawler does not index two copies and analytics do not split one
	// page's traffic. Off, both spellings render.
	//
	// A setting on the page routes rather than a middleware in front of the
	// mux: ServeMux itself redirects /files to /files/ for any subtree pattern
	// (`mux.Handle("/files/", …)`), and a middleware stripping the slash again
	// sends that request round in a loop until the browser gives up. Only the
	// routes this App registered, which it knows have no subtree, redirect.
	RedirectTrailingSlash bool

	// Logger logs one line per request through Log — howl (TS)'s
	// `logger: true`. It is mw.RequestID and mw.LogWith with Callers and
	// SkipNoise, placed outside Use so the line times everything Use does.
	// Leave it off when Use already lists a logger: every request would be
	// logged twice.
	Logger bool

	// Telemetry is the URL app.js posts navigation timings to, and nothing is
	// reported unless it is set. The otel module serves the other end:
	//
	//	mux.Handle("POST /api/telemetry/navigations", otel.Navigations())
	//	app.Config{Telemetry: "/api/telemetry/navigations"}
	//
	// It is the only half of a navigation the server cannot measure — a
	// browser-rendered route never contacts it at all.
	Telemetry string

	// Cache stores the rendered responses of pages that declare
	// `//howl:cache 30s`. Nil is an in-process LRU of 1000 entries, created
	// only when some route asks for it. The same core/cache Store can back
	// api.Config.Cache and db's document cache.
	//
	// A page response is stored and served only for a request with no Cookie
	// and no Authorization, and only when the response sets no cookie. A
	// rendered page is somebody's — it may greet the signed-in user or carry
	// their CSRF token — and a visitor who sends no cookie is the one visitor
	// it provably is not. The rule has a consequence worth knowing: an
	// application whose middleware hands every new visitor a cookie (mw.CSRF
	// does) never stores a page, because every cookie-less response sets one.
	// That is the rule working, not failing; cache those pages' data instead.
	Cache cache.Store

	// ClientData is a JSON endpoint the browser fetches once before its first
	// local render, and hands to the wasm renderer as its data argument. Leave
	// it empty when client routes need no data — the fetch is then skipped
	// entirely rather than failing on a URL that does not exist.
	ClientData string
	// Bootstrap returns runtime state that client-renderable components need on
	// every navigation: the running version, viewer, permissions or settings.
	// It runs per request after Data, is serialized into howl-client by the
	// shell, and is restored by the application's wasm renderer before render.
	// Where every such page has a loader it is sent with each page's data, and
	// no document carries it.
	// Do not put secrets here: the value is sent to the browser.
	Bootstrap func(ctx context.Context, path string) any
	// Loaders fetch what the pages with an argument draw, one per Data type.
	// See Load.
	Loaders []Loader
	// Preload says whether this visitor will want the browser's renderer
	// before they are near a page it draws: somebody signed in, on the home
	// page. It is megabytes, so nil — and false for everybody else — leaves it
	// until a page or a link that needs it.
	Preload func(ctx context.Context) bool
}

type App struct {
	cfg    Config
	mounts []mount
	static *Static
	cache  cache.Store // pages' //howl:cache store; nil when no route declares one
	// client is everything the shell publishes that cannot change between
	// requests. Derived from the route table, which is generated at build time
	// and never mutated afterwards.
	client router.Client
	// params maps a route pattern to the names of its {placeholders}, so a
	// request reads them from the mux instead of re-matching the table.
	params map[string][]string
	// loaders is Config.Loaders by the type each returns.
	loaders map[reflect.Type]Loader
	// embeds is whether a document carries Config.Bootstrap. Not when every
	// .client page has a loader: each brings it in its own answer, fresh, and a
	// document would be sending who is signed in and what they typed for nothing.
	embeds bool
	// inlined is each stylesheet as a public page carries it; see styles.go.
	inlined sync.Map  // name → inlined
	refused sync.Once // the policy that keeps every sheet a link, said once

	exeOnce sync.Once
	exeHash string // sha256 of the running binary, hex; see build
}

type mount struct {
	prefix  string
	handler http.Handler
}

func New(cfg Config) *App {
	// The dev server configures the application through the environment, so an
	// application needs no dev-mode code of its own and no flag it must
	// remember to pass. Nothing here is magic in production: these variables
	// are namespaced, documented, and unset unless `howl dev` set them.
	if v := os.Getenv("HOWL_ADDR"); v != "" {
		cfg.Addr = v
	}
	if v := os.Getenv("HOWL_PUBLIC_DIR"); v != "" {
		cfg.PublicDir, cfg.Dev = v, true
	}
	if cfg.Addr == "" {
		cfg.Addr = ":9000"
	}

	public := cfg.Public
	if cfg.PublicDir != "" {
		public = os.DirFS(cfg.PublicDir)
	}
	params := map[string][]string{}
	var pages cache.Store
	for _, rt := range cfg.Routes {
		if names := paramNames(rt.Pattern); len(names) > 0 {
			params[rt.Pattern] = names
		}
		if rt.Cache > 0 && pages == nil {
			pages = cfg.Cache
			if pages == nil {
				pages = cache.NewLRU(1000)
			}
		}
	}

	return &App{
		cfg: cfg,
		static: &Static{
			FS:        assets(public),
			MaxAge:    cfg.StaticMaxAge,
			Immutable: cfg.StaticImmutable,
			Reload:    cfg.Dev || cfg.PublicDir != "",
		},
		client: router.Client{
			Wasm:      router.NeedsWasm(cfg.Routes),
			Telemetry: cfg.Telemetry,
			Raw:       router.RawRoutes(cfg.Routes),
			Data:      cfg.ClientData,
			Pages:     router.PageData(cfg.Routes),
			Views:     router.ViewRoutes(cfg.Routes),
			Live:      liveEndpoint(),
		},
		params:  params,
		loaders: loaders(cfg),
		embeds: len(router.ViewRoutes(cfg.Routes)) == 0 ||
			slices.ContainsFunc(cfg.Routes, func(rt router.Route) bool { return rt.Client && rt.View == nil }),
		cache: pages,
	}
}

// Use appends middleware to the chain, outermost first. Same as Config.Use, for
// applications that build their chain conditionally.
func (a *App) Use(ms ...mw.Middleware) *App {
	a.cfg.Use = append(a.cfg.Use, ms...)
	return a
}

// Mount serves another handler under a prefix, with the prefix stripped: an
// admin app, a metrics endpoint, a third-party mux. Sub-applications are just
// http.Handlers, so there is no special "sub-app" type to learn.
func (a *App) Mount(prefix string, h http.Handler) *App {
	prefix = "/" + strings.Trim(prefix, "/")
	a.mounts = append(a.mounts, mount{prefix: prefix, handler: h})
	return a
}

// Canonical trims a trailing slash so "/a/" and "/a" are the same route.
func Canonical(p string) string {
	if len(p) > 1 {
		return strings.TrimSuffix(p, "/")
	}
	return p
}

// context assembles what every render reads. Everything here that does not
// change between requests is computed once in New: this used to re-scan the
// whole route table twice per request — once in NeedsWasm to rebuild a constant
// slice, once in Lookup to find a route the mux had already matched — which at
// 128 routes was 11.4µs and 282 allocations before a byte of page existed.
//
// params comes from the caller because the mux already extracted it. Re-deriving
// it here is the O(routes) scan, and it produced exactly what r.PathValue has.
func (a *App) context(ctx context.Context, path string, params map[string]string) context.Context {
	ctx = router.WithRoutes(ctx, a.cfg.Routes)
	ctx = router.WithCurrent(ctx, path)
	if len(params) > 0 {
		ctx = router.WithParams(ctx, params)
	}
	ctx = router.WithAssets(ctx, a.asset)

	client := a.client
	// The hashed names are resolved per request, not cached with the rest:
	// under Dev/PublicDir the file may change between requests, and the whole
	// point of a content-hashed URL is that it tracks the file. It is a map
	// lookup, not a scan.
	if len(client.Wasm) > 0 {
		client.Binary = a.asset("views.wasm")
		client.Exec = a.asset("wasm_exec.js")
	}
	client.Build = a.build()
	// Data has historically been able to inspect ClientConfig. Install the
	// static part first, then replace it below with the per-request bootstrap.
	ctx = router.WithClient(ctx, client)
	if a.cfg.Data != nil {
		ctx = a.cfg.Data(ctx, path)
	}
	if a.embeds && a.cfg.Bootstrap != nil {
		client.Bootstrap = a.cfg.Bootstrap(ctx, path)
	}
	client.Preload = a.cfg.Preload != nil && a.cfg.Preload(ctx)
	ctx = router.WithClient(ctx, client)
	return ctx
}

// pathValues reads this route's parameters back out of the request. The mux
// matched the pattern to get here, so the values are already parsed; the names
// were extracted once at New.
func (a *App) pathValues(pattern string, r *http.Request) map[string]string {
	names := a.params[pattern]
	if len(names) == 0 {
		return nil // a static route allocates nothing
	}
	out := make(map[string]string, len(names))
	for _, n := range names {
		out[n] = r.PathValue(n)
	}
	return out
}

// paramNames pulls {these} out of a pattern, once, at startup.
func paramNames(pattern string) []string {
	var out []string
	for {
		open := strings.IndexByte(pattern, '{')
		if open < 0 {
			return out
		}
		close := strings.IndexByte(pattern[open:], '}')
		if close < 0 {
			return out
		}
		out = append(out, pattern[open+1:open+close])
		pattern = pattern[open+close:]
	}
}

// ---------------------------------------------------------------------------
// Rendering
// ---------------------------------------------------------------------------

var bufPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}

func getBuf() *bytes.Buffer {
	b := bufPool.Get().(*bytes.Buffer)
	b.Reset()
	return b
}

// raw hands already-rendered bytes to templ as a component, without copying
// them into a string first.
func raw(b []byte) templ.Component {
	return templ.ComponentFunc(func(_ context.Context, w io.Writer) error {
		_, err := w.Write(b)
		return err
	})
}

// Render is the hybrid switch — the only code that knows about SSR vs SPA.
func (a *App) Render(w http.ResponseWriter, r *http.Request, rt router.Route, c templ.Component) {
	a.render(w, r, rt, c, http.StatusOK)
}

// render draws the page into a buffer before touching the response. Buffering
// buys three things a streaming render cannot have: a status a component can
// still change (see router.SetStatus), an error page instead of a truncated document
// when a component fails, and a Content-Length.
func (a *App) render(w http.ResponseWriter, r *http.Request, rt router.Route, c templ.Component, status int) {
	// The request span belongs to whoever opened it (the otel module's
	// middleware, or nobody); this is where the route is first known, so this
	// is where it learns its name. The render is a child under it, opened
	// before Config.Data runs so that a database read the page depends on
	// nests inside the page — the span that tells a slow server from a slow
	// network on a fragment navigation, which is the question the whole client
	// runtime exists to make moot.
	//
	// The 404 render has no pattern: it is the catch-all, reached by any
	// method and any path. Naming it after the route it did not match would
	// put an empty http.route on the request span and rename it to a bare
	// method — so it is named for what it is, and the mux's own pattern (the
	// catch-all "/") is left to say where it came from.
	name, route := rt.Label, rt.Pattern
	if route != "" {
		name = route
	}
	if route != "" {
		observe.Current(r.Context()).Set("http.route", route)
	}
	ctx, span := observe.Start(r.Context(), "howl.render "+name)
	span.Set(observe.Kind, "render")
	span.Set("howl.route", name)
	span.Set("howl.client", rt.Client)
	switch {
	case wantsData(r, rt):
		span.Set("howl.mode", "data")
	case IsPartial(r):
		span.Set("howl.mode", "fragment")
	case rt.Raw:
		span.Set("howl.mode", "raw")
	default:
		span.Set("howl.mode", "document")
	}

	// A component may change this while it renders — see router.NotFound.
	ctx = router.WithStatus(a.context(ctx, Canonical(r.URL.Path), a.pathValues(rt.Pattern, r)), status)
	if rt.Public {
		ctx = a.withStyles(ctx, rt, w.Header())
	}
	if rt.View != nil {
		data, err := a.loaders[rt.View.Type].load(r.WithContext(ctx))
		if err != nil {
			a.answer(w, r, span, err)
			return
		}
		if wantsData(r, rt) {
			var shared any
			if a.cfg.Bootstrap != nil {
				shared = a.cfg.Bootstrap(ctx, r.URL.Path)
			}
			n, err := a.sendData(w, r, shared, data)
			span.Set("howl.bytes", n)
			span.End(err)
			if err != nil {
				a.fail(w, r, err)
			}
			return
		}
		rt, ctx = rt.With(ctx, data)
		c = rt.Component()
	}

	body := getBuf()
	defer bufPool.Put(body)
	if err := c.Render(ctx, body); err != nil {
		span.End(err)
		a.fail(w, r, fmt.Errorf("render %s: %w", r.URL.Path, err))
		return
	}
	title, head := rt.HeadParts(ctx, rt.Label)
	span.Set("howl.bytes", body.Len())
	span.End(nil)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// A rendered page is never reused without asking.
	//
	// Without this a response carrying no Cache-Control, no Expires and no
	// Last-Modified is eligible for heuristic caching, and browsers take that
	// offer. The failure it produces is the confusing kind rather than the
	// obvious kind: assets are content-hashed and immutable, so a stale
	// document keeps pointing at the exact assets it was built with, and the
	// whole application stays coherently one version behind until somebody
	// thinks to hard-reload. Everything works; it is just yesterday.
	//
	// `no-cache` rather than `no-store`: the browser may keep the bytes, it
	// simply has to revalidate, so an unchanged page still costs a 304 rather
	// than a re-render. `private` because a rendered page is somebody's — a
	// shared cache holding one signed-in person's dashboard is the other half
	// of this bug.
	w.Header().Set("Cache-Control", "private, no-cache")

	// SPA navigation: the page plus its layouts, without the document shell.
	// A fragment has no <head>, so the page's head travels with it in an inert
	// <template> for the client to merge.
	if IsPartial(r) {
		// The title travels in the body, not the header. A header is bytes, and
		// fetch() decodes response headers as ISO-8859-1, so a UTF-8 em dash
		// would surface as "â€”"; the body is decoded as UTF-8 per Content-Type.
		// This also matches the wasm renderer, which has always emitted <title>
		// inside the head template — one wire shape, one merge path.
		//
		// X-Title stays as a fallback for a client that has the body but wants
		// the title without parsing it (the prefetch cache). Percent-encoded for
		// the same ISO-8859-1 reason, and decoded by the client.
		w.Header().Set("X-Title", url.PathEscape(title))
		w.Header().Set("Vary", "X-Partial")
		w.WriteHeader(router.Status(ctx))
		fmt.Fprintf(w, "<template data-head><title>%s</title>%s</template>", html.EscapeString(title), head)
		w.Write(body.Bytes()) //nolint:errcheck // the client is gone; nothing to do
		return
	}

	// A .raw route is its own document: no shell, no head template. For
	// embeds, print views and anything fetched as a partial by something that
	// is not our client runtime.
	if rt.Raw {
		w.WriteHeader(router.Status(ctx))
		w.Write(body.Bytes()) //nolint:errcheck
		return
	}

	doc := getBuf()
	defer bufPool.Put(doc)
	if err := a.cfg.Shell(title, head).Render(templ.WithChildren(ctx, raw(body.Bytes())), doc); err != nil {
		a.fail(w, r, fmt.Errorf("render shell %s: %w", r.URL.Path, err))
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(doc.Len()))
	w.WriteHeader(router.Status(ctx))
	w.Write(doc.Bytes()) //nolint:errcheck
}

func (a *App) fail(w http.ResponseWriter, r *http.Request, err error) {
	a.Log().Error("render failed", slog.String("path", r.URL.Path), slog.Any("err", err))
	if a.cfg.OnError != nil {
		a.cfg.OnError(w, r, err)
		return
	}
	http.Error(w, "internal server error", http.StatusInternalServerError)
}

// ---------------------------------------------------------------------------
// Serving
// ---------------------------------------------------------------------------

// Mux builds a ServeMux with every route from the table registered, the static
// handler mounted, and a 404 fallback. Applications add their own API routes to
// the returned mux.
func (a *App) Mux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.StripPrefix("/static/", a.static.Handler()))

	for _, m := range a.mounts {
		h := strip(m.prefix, m.handler)
		mux.Handle(m.prefix, h)     // /admin
		mux.Handle(m.prefix+"/", h) // /admin/anything
	}

	for _, rt := range a.cfg.Routes {
		var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a.Render(w, r, rt, rt.Component()) // composed again, with its data, for a page that has a loader
		})
		if rt.Cache > 0 {
			h = mw.Cache{Store: a.cache, TTL: rt.Cache, Key: a.pageKey, Vary: []string{"X-Partial", HeaderData}}.Handler(h)
		}
		if rt.Pattern == "/" {
			// "GET /" is ServeMux's catch-all; "{$}" matches only the root so
			// the 404 handler below still owns everything else.
			mux.Handle("GET /{$}", h)
			continue
		}
		mux.Handle("GET "+rt.Pattern, h)
		if a.cfg.RedirectTrailingSlash {
			mux.HandleFunc("GET "+rt.Pattern+"/{$}", trimSlash)
		} else {
			mux.Handle("GET "+rt.Pattern+"/{$}", h) // trailing slash, served as-is
		}
	}

	// Not "GET /": a method-specific catch-all conflicts with any method-less
	// pattern registered above it, and ServeMux panics at registration time
	// rather than at the request. Owning every method also means a POST to a
	// path that does not exist gets the application's 404 rather than a bare
	// 405 from the mux.
	mux.HandleFunc("/", a.notFound)
	return mux
}

func (a *App) notFound(w http.ResponseWriter, r *http.Request) {
	if a.cfg.NotFound == nil {
		http.Error(w, "404 "+r.URL.Path, http.StatusNotFound)
		return
	}
	a.render(w, r, router.Route{Label: "404"}, a.cfg.NotFound(r.URL.Path), http.StatusNotFound)
}

// trimSlash redirects a page's slashed spelling to its canonical one. A
// fragment request is redirected too: fetch() follows it, and the client
// runtime shows the page under the URL it landed on.
func trimSlash(w http.ResponseWriter, r *http.Request) {
	target := strings.TrimRight(r.URL.EscapedPath(), "/")
	// ServeMux has already cleaned "//evil.example/" by the time a pattern
	// matches, but a Location starting with two slashes is a protocol-relative
	// URL to another site, and this line is cheaper than relying on that.
	target = "/" + strings.TrimLeft(target, `/\`)
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusMovedPermanently)
}

// strip removes the mount prefix, mapping the bare prefix to "/" instead of
// the empty path http.StripPrefix would hand the sub-handler — a mux given ""
// matches nothing and answers 404 at its own root.
func strip(prefix string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, prefix)
		if p == "" {
			p = "/"
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = p
		h.ServeHTTP(w, r2)
	})
}

// pageKey is the //howl:cache key: nothing for a request with credentials (see
// Config.Cache), otherwise the canonical path and query under this build. The
// build is in the key because a shared store outlives a deploy, and a stored
// document names the previous build's wasm and asset hashes.
func (a *App) pageKey(r *http.Request) string {
	if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
		return ""
	}
	return "page\x00" + a.build() + "\x00" + Canonical(r.URL.Path) + "?" + r.URL.Query().Encode()
}

// Handler is Mux wrapped in the configured middleware. Use it when you want the
// full chain but not Listen — tests, a custom http.Server, a cloud runtime.
func (a *App) Handler() http.Handler { return a.withBuild(a.Wrap(a.Mux())) }

// Wrap applies the middleware chain to any handler, so an application that
// builds its own mux still gets the same treatment.
func (a *App) Wrap(h http.Handler) http.Handler {
	if !a.cfg.Logger {
		return mw.Chain(h, a.cfg.Use...)
	}
	logged := []mw.Middleware{
		mw.RequestID,
		mw.LogWith(mw.LogOptions{Logger: a.Log(), Callers: true, Skip: mw.SkipNoise}),
	}
	return mw.Chain(h, append(logged, a.cfg.Use...)...)
}

// asset is the content-hashed URL for a static file. See Static.Name.
func (a *App) asset(name string) string { return "/static/" + a.static.Name(name) }

// build identifies the running build: the binary plus the wasm renderer.
//
// A tab that is already open never refetches the document, so it keeps the
// wasm instance, app.js and the shell's config for as long as it lives — and
// after a deploy it keeps rendering .client routes from the old binary while
// the server answers from the new one. Every response carries this id in
// X-Howl-Build and the shell embeds it in howl-client; the client compares the
// two on each fragment or data response and turns the next navigation into a
// full load when they differ. That is the only reload a deploy needs, and it
// is what the dev server's revision stream does for a rebuild.
//
// Hashed from the executable rather than taken from a start time, so a
// restart of the same build — or two instances of it behind one balancer —
// does not tell every open tab to reload.
func (a *App) build() string {
	a.exeOnce.Do(func() {
		if exe, err := os.Executable(); err == nil {
			if raw, err := os.ReadFile(exe); err == nil {
				sum := sha256.Sum256(raw)
				a.exeHash = hex.EncodeToString(sum[:])
			}
		}
		if a.exeHash == "" {
			a.exeHash = time.Now().Format(time.RFC3339Nano) // unreadable binary: fall back to the process
		}
	})
	if len(a.client.Wasm) == 0 {
		return a.exeHash[:8]
	}
	// The wasm can change under a dev server without the binary changing, so
	// its content hash is part of the id. A map lookup, like asset.
	sum := sha256.Sum256([]byte(a.exeHash + a.static.Name("views.wasm")))
	return hex.EncodeToString(sum[:4])
}

// withBuild stamps every response with the build id. Every response, not just
// fragments: a .client route's data endpoint is the application's own handler,
// and it is the response an open tab is most likely to see after a deploy.
func (a *App) withBuild(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Howl-Build", a.build())
		next.ServeHTTP(w, r)
	})
}

// Log is the logger the runtime itself uses: Config.Log, or slog.Default().
// Install core/console at startup and this comes out tinted and aligned.
func (a *App) Log() *slog.Logger {
	if a.cfg.Log != nil {
		return a.cfg.Log
	}
	return slog.Default()
}

// Listen serves h with the middleware chain and the latency simulator attached.
// Pass a.Mux(), or your own handler built on top of it.
//
// The startup line goes through the logger rather than to stdout directly, so
// it obeys whatever the process decided about format — tinted in a terminal,
// JSON under systemd. It is the one line you always want: a server that is up
// and a server that is up *on the port you meant* look identical otherwise.
func (a *App) Listen(h http.Handler) error {
	ln, err := net.Listen("tcp", a.cfg.Addr)
	if err != nil {
		return err
	}
	a.Log().Info("listening",
		slog.String("url", localURL(a.cfg.Addr)),
		slog.Int("routes", len(a.cfg.Routes)),
	)
	return a.Serve(ln, h)
}

// Serve is Listen with the listener already open. Two callers need that: a
// desktop shell, which binds 127.0.0.1:0 and only learns its port afterwards,
// and socket activation, which is handed the listener by the supervisor. It
// logs no address, because at this point only the caller knows one.
func (a *App) Serve(ln net.Listener, h http.Handler) error {
	log := a.Log()
	for _, rt := range a.cfg.Routes {
		log.Debug("route", slog.String("pattern", rt.Pattern), slog.Bool("client", rt.Client))
	}

	// Compress the static files now rather than on someone's first request. In
	// the background, because a large wasm binary takes a few hundred
	// milliseconds and there is no reason to hold the port for it.
	go func() {
		start := time.Now()
		files, bytes := a.static.Warm()
		if files > 0 {
			log.Debug("static warmed",
				slog.Int("files", files),
				slog.String("size", size(bytes)),
				slog.Duration("took", time.Since(start).Round(time.Millisecond)),
			)
		}
	}()
	return http.Serve(ln, Latency(a.withBuild(a.Wrap(h))))
}

// liveEndpoint is where the browser subscribes to rebuild notifications. Only
// `howl dev` sets HOWL_DEV, and only it serves this path — in production the
// field is empty and the client skips the dev module entirely.
func liveEndpoint() string {
	if os.Getenv("HOWL_DEV") == "" {
		return ""
	}
	return "/_howl/alive"
}

func size(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1fMB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fkB", float64(n)/(1<<10))
	}
	return strconv.FormatInt(n, 10) + "B"
}

// localURL turns a listen address into something clickable in a terminal.
func localURL(addr string) string {
	if strings.HasPrefix(addr, ":") {
		return "http://localhost" + addr
	}
	return "http://" + addr
}

// Export renders every static route to a directory — the same components, a
// third caller after SSR and wasm — and writes the static files they name
// beside them, so the directory is a site rather than half of one.
func (a *App) Export(dir string) error {
	// published is every asset URL a page asked for, content hash and all,
	// against the file behind it. The pages name /static/app.153fe9ee.css, and
	// a file server has no unhash to find app.css with.
	published := map[string]string{}
	asset := func(name string) string {
		url := a.asset(name)
		published[strings.TrimPrefix(url, "/static/")] = name
		return url
	}
	for _, rt := range a.cfg.Routes {
		if strings.Contains(rt.Pattern, "{") {
			fmt.Printf("skipped %s (dynamic: needs a parameter source)\n", rt.Pattern)
			continue
		}
		path := filepath.Join(dir, rt.StaticFile())
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		f, err := os.Create(path)
		if err != nil {
			return err
		}
		ctx := router.WithAssets(a.context(context.Background(), rt.Pattern, nil), asset)
		if rt.Public {
			ctx = a.withStyles(ctx, rt, nil)
		}
		if rt.View != nil {
			r, err := http.NewRequestWithContext(ctx, http.MethodGet, rt.Pattern, nil)
			if err != nil {
				return err
			}
			data, err := a.loaders[rt.View.Type].load(r)
			if err != nil {
				return fmt.Errorf("load %s: %w", rt.Pattern, err)
			}
			rt, ctx = rt.With(ctx, data)
		}
		title, head := rt.HeadParts(ctx, rt.Label)
		if rt.Raw {
			err = rt.Component().Render(ctx, f)
		} else {
			err = a.cfg.Shell(title, head).Render(templ.WithChildren(ctx, rt.Component()), f)
		}
		f.Close()
		if err != nil {
			return err
		}
		fmt.Printf("wrote %s\n", path)
	}
	if len(a.client.Wasm) > 0 {
		asset("views.wasm")
		asset("wasm_exec.js")
	}
	return a.exportStatic(filepath.Join(dir, "static"), published)
}

// exportStatic writes every static file under its own name, which is how
// hand-written markup and CSS refer to one, and again under each hashed name in
// published.
func (a *App) exportStatic(dir string, published map[string]string) error {
	for _, fsys := range []fs.FS{runtime.Assets(), a.static.FS} {
		err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
			// The Brotli copies are named for this server's handler to find;
			// no other host would look.
			if err == nil && !d.IsDir() && !strings.HasSuffix(p, ".br") {
				published[p] = p
			}
			return err
		})
		if err != nil {
			return err
		}
	}
	var total int64
	for to, name := range published {
		e, err := a.static.load(name)
		if err != nil {
			continue // a typo in a page is a 404 here exactly as it is when served
		}
		path := filepath.Join(dir, filepath.FromSlash(to))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, e.raw, 0o644); err != nil {
			return err
		}
		total += int64(len(e.raw))
	}
	fmt.Printf("wrote %s (%d files, %s)\n", dir, len(published), size(total))
	return nil
}

// ---------------------------------------------------------------------------
// Static assets
// ---------------------------------------------------------------------------

// assets layers the application's own files over the framework's client
// runtime, so app.js is shared and never copied into an application.
type layered struct{ app, core fs.FS }

func (l layered) Open(name string) (fs.File, error) {
	if l.app != nil {
		if f, err := l.app.Open(name); err == nil {
			return f, nil
		}
	}
	return l.core.Open(name)
}

func assets(appFS fs.FS) fs.FS { return layered{app: appFS, core: runtime.Assets()} }

// Latency simulates distance from the origin. LATENCY=240ms is roughly Sydney
// to us-east-1: every server round-trip pays it, which is exactly the cost a
// client-side renderer avoids.
func Latency(next http.Handler) http.Handler {
	d, _ := time.ParseDuration(os.Getenv("LATENCY"))
	if d <= 0 {
		return next
	}
	slog.Warn("simulating network latency on every request", slog.Duration("delay", d))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			time.Sleep(d)
		}
		next.ServeHTTP(w, r)
	})
}
