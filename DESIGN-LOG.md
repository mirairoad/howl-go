# howl-go — design log

A running record of what was tried, what was measured, and what the Go
toolchain refused to allow. Written so the dead ends do not get re-explored.

The question throughout: **how far can Go + templ go toward an SPA, and where
does it actually break?**

---

## 1. SSR and SPA from one component tree

`templ.Component` is just `Render(ctx, io.Writer)`. A component cannot tell
whether the writer is an HTTP response, a file, or a `strings.Builder` inside
WebAssembly. That single fact is what the whole spike rests on.

One switch, in `main.go`, is the only code that knows the difference:

```go
if r.Header.Get("X-Partial") == "1" {
    c.Render(ctx, w)                    // fragment for the SPA
    return
}
pages.App(title, head).Render(templ.WithChildren(ctx, c), w)   // full document
```

**Measured (cold load, 240ms simulated RTT):** full document vs a 1175 B
fragment in 5 ms. Islands outside `#outlet` keep state across navigation;
islands inside re-hydrate. That boundary *is* the SSR/SPA seam.

---

## 2. The React detour, and why it was deleted

Built a React SPA at `/app`, bundled with **esbuild's Go library** plus a
resolver plugin pulling React from esm.sh — no Node, no npm, no `node_modules`.
It worked: 151 KB bundle in 613 ms, client nav in 1.6–3.1 ms.

Then the same dashboard was built in templ with prefetching, and won on every
axis:

| | templ + precache | React SPA |
|---|---|---|
| route change | **0.3 ms** | 1.6–3.1 ms |
| framework shipped | **0 KB** | 151 KB |
| SEO on every route | **yes** | shell only |
| static export | **yes** | no |

An `innerHTML` swap of a small fragment beats a VDOM reconcile. React was
deleted along with esbuild.

**Conclusion:** latency is a prefetching problem, not a framework problem.
React earns its place when the *client state graph* outgrows what you want to
hand-write — not because of navigation speed.

---

## 3. Prefetching is not precompiling

Prefetching only moves *when* you pay. The server still renders every route's
HTML, every time; a route nobody hovered still costs a round-trip.

So the renderer itself was shipped: `GOOS=js GOARCH=wasm` compiles the **same**
`pages` package. `howlRender(path, data)` resolves the path through the same
`router.Lookup` the server uses and renders locally.

| | |
|---|---|
| steady-state render | **0.08 ms** |
| bytes per navigation | **0** |
| works for never-visited routes | **yes** (a prefetch cache cannot) |
| `views.wasm` | 6.1 MB raw, **1.71 MB gzipped** |

**The cost is the payload** — 18× React's client runtime and 45× Vue's, both
measured, before either has shipped a line of application code: React 19.2
production is 99.2 kB gzipped (`react` 4.4 + `react-dom-client` 94.7), Vue 3.5's
runtime is 40.0 kB. Go's runtime and GC ship whether used or not. Fine behind a
login on desktop; not for a public page on mobile data. Lazy-loaded only for
routes that need it.

Figures for `views.wasm` are `examples/toy_app` compressed at
`gzip.BestCompression` — the level `core/app/static.go` actually serves at, so
it is the number a browser downloads rather than a number about compression.
Worth re-measuring when the example grows: it read 5.6 MB / 1.63 MB when this
was first written, and neither figure was updated by the changes that moved it.

Untested: TinyGo, which usually lands Go/wasm at 200–800 KB. Whether templ's
generated code survives its reflection limits is the open question.

Also: `net/http` does not compress by default. Uncompressed this ships 6.1 MB,
so `gzipStatic` is not optional at this size.

---

## 4. The store runs in the browser too

`store.Store` has no `net/http`, no database, no filesystem — so it compiles for
both targets. The browser runs the identical mutation code:

```go
func (s *Store) Apply(op Op) {   // called by the HTTP handler AND by the browser
    switch op.Kind {
    case "add": s.Add(op.Text)
    case "del": s.Del(op.ID)
    }
}
```

Add paints in **1.0–4.2 ms** with the server 240 ms away; the op is POSTed to
`/api/todos/sync` afterwards, off the critical path.

This is what makes local-first cheap here. Normally it costs a second
implementation of every rule in TypeScript, hand-synced with the backend — and
the bug is always in the divergence. There is one implementation.

---

## 5. Filesystem routing

`tools/fsroutes` walks `client/pages` and generates `fsroutes_gen.go`. The mux,
layout chain, static export and wasm renderer all read that one table.

### What the Go toolchain refused

These are hard constraints, verified rather than assumed:

| attempted | result |
|---|---|
| `_layout.templ`, `_index.templ` | templ emits `_layout_templ.go`; Go reports **"no Go files in package"** — it ignores every file/dir starting with `_` |
| `[article_id].templ` | **"invalid input file name"** |
| `[article_id]/` directory | **"malformed import path: invalid char '['"** |
| `{article_id}/` directory | same, invalid char `{` |
| `article_id.dyn.templ` | **OK** — dots are legal in file names and import paths |
| `at-article_id/` | OK — hyphens legal too |

So howl's underscore and bracket conventions **cannot be ported to Go**. Dots
carry the convention instead.

### The convention that survived

```
app.templ                    document shell — reserved, never a route
layout.templ                 wraps its directory and below
index.templ                  /dir
index.client.templ           also rendered in the browser by wasm
article_id.dyn.templ         /dir/{article_id}
article_id.dyn.client.templ  both, either order
```

Modifiers are dot-separated and parse generically, so they compose. An unknown
modifier is a hard error — a silently ignored typo is a route that quietly
loses a capability.

### Metadata: consts → directives → file names

1. Started with `const Title` / `const Client` per page. Broke as soon as two
   routes shared a directory: same Go package, duplicate consts, no compile.
2. Moved to `//howl:` directive comments — attached to the file, not a symbol.
3. Then behaviour moved into the file name (`.client`, `.dyn`), because that is
   what the user actually reaches for. Only `//howl:route` remains, for the
   pattern override the filesystem cannot express.

`Nav` was deleted entirely and derived: `router.Nav()` returns top-level static
routes. `/about` gets a header link; `/dashboard/metrics` (reached via its
layout's tabs) and `/blog/{article_id}` (no single URL) do not.

### Cycle avoidance shaped the packages

The generated table lives in `pages` and imports every page package, so nothing
a page imports may lead back to `pages`. Hence the leaves:

```
client/router/   Route model, layout composition, ctx
client/store/    domain types + state
client/ui/       shared components
client/dom/      browser API, real for wasm and no-ops elsewhere
```

Layouts compose at build time, so `dashboard/metrics` never imports `dashboard`.

---

## 6. Prefetching, Turbo Drive style

The behaviour that mattered was the **100 ms hover delay with cancellation**.
Firing on the first `pointerover` means a mouse crossing a 5-link header issues
5 server renders nobody asked for.

```
fast sweep across every nav link  → 0 fetches
lingering 400 ms on one link      → exactly 1
```

Plus: immediate fetch on `pointerdown`/`focusin` (already commitment), opt-out
via `data-no-prefetch`, skipped under `saveData` or 2G, scroll restoration, and
a progress bar after 500 ms.

---

## 7. `templ Head()`

A page declares a reserved `Head` component; its output is merged into
`<head>`. Four things this forced:

- **Exactly one `<title>` in the document.** Two title elements and the browser
  keeps the *first* — the page would silently lose to the shell fallback. The
  server splits the title out of the head fragment and the shell emits it once.
- **A fragment has no `<head>`.** SPA responses ship it in an inert
  `<template data-head>`; without that, every navigation after the first keeps
  the initial page's title and canonical.
- **Page tags are removed on leaving, not stacked.** Server head tags sit
  between `<!--page-head-->` markers and are tagged at boot.
- **The wasm renderer emits the same wire shape**, so one client path handles
  both.

---

## 8. Lifecycle: `func Mount()`

templ has no lifecycle and cannot have one — a component renders once to a
writer and is finished. So "on first paint" is a plain Go func in the page file.

First attempt put it in `mount_js.go`, because `syscall/js` only exists on
`GOOS=js` and a `.templ`'s generated Go compiles for **both** targets. That
worked but split the page across two files.

Better: move the platform split down instead of pushing the code out.
`client/dom` has one API with two implementations (`dom_js.go` real,
`dom_stub.go` no-ops). The page then writes `dom.Root()` and `dom.Log()`, needs
no build tag, and `Mount` is a plain `func()` — so it sits in the *same*
generated table the server uses, where it is simply never called. The separate
js-only table was deleted.

`net/http` in wasm **is** the browser's `fetch()`. No htmx, no JS glue:

```
[metrics] mounted — rows in DOM: 8
[metrics] fetched from Go in the browser — 8 regions, total 315001
```

It must run in a goroutine — blocking the JS callback deadlocks the Go
scheduler, because the fetch can only resolve once control returns to the event
loop.

**`templ Mount()` is not possible**, and that is not a limitation: a `templ`
block compiles to a function that writes HTML. It has no way to express "run
this, return nothing". Hence the convention: **`templ` for anything that
produces markup, `func` for anything that does something.**

---

## 9. Unmount, the client store, and the end of islands

`Mount` alone is half a lifecycle. A page that subscribes to something on mount
must release it on the way out, or the callback fires against a DOM that was
thrown away — and every visit adds another subscription.

```go
var cancelSub func()

func Mount()   { cancelSub = store.Subscribe(repaint); … }
func Unmount() { cancelSub(); cancelSub = nil }
```

**Measured:** three away-and-back navigations, `subscribers: 1` each time.
Without `Unmount` it climbs 1, 2, 3.

### Reaching the store from a handler

On the server a `Store` is per-process and read through the request context —
two requests must never see each other's state. In the browser there is one
user and one tab, so `store.Client()` is a package-level instance any `Mount`,
`Unmount` or click handler can reach without threading it through a component
tree. Mutations call `store.Notify()`, so a handler never has to know how to
repaint; one subscriber does.

```go
root.Query("[data-add]").On("click", func() {
    mutate(store.Op{Kind: "add", Text: "added from a Go click handler"})
})
```

`mutate` applies locally for an instant repaint and POSTs the op afterwards, so
the user never waits on the round-trip.

### The JS island registry is gone from this page

`/todos` used to be driven by `register("todos", …)` in `app.js`, with a
*second* store instance living inside `wasm/main.go`. Two systems wrote to
`#todo-list` and raced; the visible symptom was a click that appeared to do
nothing. Deleting the island and the duplicate store fixed it: the page now
hydrates, renders (`ui.TodoList`, the same component the server uses), mutates
and syncs entirely in Go.

**Measured:** hydrate 2 items → Go click handler 3 → Go delete 2, subscribers
constant at 1.

Islands are not obsolete in principle — you still need a DOM anchor, and three
remain for genuinely trivial behaviour (`counter`, `table-tools`, `toggle`).
What is obsolete is writing *page state* in JS once the store is in wasm.

### `*.component.templ`

Colocated markup that is never a route, so a component can live beside the page
that uses it without publishing a URL. `counter.component.templ` is the
example. Per-component *lifecycle* is not implemented — components are wired
by their page's `Mount` querying `data-` attributes. Automatic per-component
mount would need a registry keyed by a DOM marker, i.e. islands, but with the
registry generated in Go instead of hand-written in JS.

### `NeedsWasm`

The hardcoded `WASM_PREFIX = "/dashboard"` in `app.js` is gone. The shell
publishes `router.NeedsWasm(routes)` as JSON, derived from the same generated
table, so adding `.client` or a `Mount` to any route is enough — nothing has to
be told about it twice.

---

## 10. Reactivity: signals, computed, effects, watch

`Subscribe` was coarse — one callback, re-run on any mutation. Replaced with
fine-grained dependency tracking in `client/signal`:

```go
Todos     = signal.WithEq([]Todo(nil), sameTodos)          // signal
TodoCount = signal.DeriveEq(func() int { … })              // computed
stopEffect = signal.Effect(repaint)                        // auto-tracked
stopWatch  = signal.Watch(store.TodoCount.Get, func(now, before int) { … })
```

### Why there is no dependency array

React needs `useEffect(fn, [a, b, c])` because **JavaScript cannot observe
reads** — React has no way to know what the function looked at, so you declare
it, and a wrong declaration is the classic stale-closure bug.

Here reads *are* observable: while an effect runs it is installed as the current
computation, and every `Signal.Get()` registers the edge both ways. So the
dependency list cannot be wrong, because there isn't one. `WatchAny(cb, srcs…)`
exists for when you want sources named explicitly, but `Effect` is the
idiomatic form.

Re-running an effect **detaches all old dependencies first**, so a conditional
branch that stops reading a signal stops being woken by it — without that, a
branch leaks a permanent subscription.

`Watch` runs its callback inside `Untrack`, or signals read by the callback
would silently become dependencies of the watcher.

### Equality is what makes it fine-grained

- `Of[T comparable]` — skips notification when the value is unchanged.
- `WithEq` — for slices/maps, where `==` does not compile. `Todos` uses it, so
  re-hydrating identical data wakes nothing.
- `DeriveEq` — a recompute that yields the same value stops there, so a
  mutation that leaves a count alone does not repaint things that only read it.

**Measured:** hydrate → `count changed 0 -> 2`; Go click → `2 -> 3`; Go delete
→ `3 -> 2`. Three away-and-back navigations then one add produced **exactly
one** log line — leaked effects would have produced four. Those same three
remounts produced **zero** change logs, because re-hydrating identical data hits
the equality guard.

### Server safety

Signals are package-level, which would be a data race if server request
handlers wrote them. They do not: `(*Store).publish` mirrors into the signals
only when the receiver is the browser's instance. The server's `Store` is a
different pointer, so concurrent requests never touch shared globals.

---

## 11. Bugs worth remembering

- `(window.requestIdleCallback ?? setTimeout)(fn, 1)` throws — the second arg is
  `IdleRequestOptions`, not a delay, and it must stay bound to `window`. It
  threw at module top level and silently disabled the entire router.
- One helper answering two questions: `prefetchable()` decided both "warm this?"
  and "intercept this click?". When wasm claimed a prefix it returned null for
  the first reason, the click handler read it as the second, skipped
  `preventDefault()`, and **the SPA silently became full page loads on exactly
  the routes that had been optimised**. Now `spaTarget()` and `shouldPrefetch()`.
- `startViewTransition` defers its callback, so a `window.scrollTo` outside it
  targets the old DOM and the browser clamps the offset to 0. Scroll restore has
  to happen *inside* the swap.
- An aborted view transition never invokes its callback, leaving stale DOM on
  screen. Always keep a fallback swap path, guarded against double-running.
- `GET /` is ServeMux's catch-all; the root route needs `GET /{$}` or it
  collides with the 404 handler.
- A `switch` with a `default:` arm as a router made every typo render the
  overview with **200**. A table lookup cannot do that.
- `//go:embed` bakes `app.js` into the binary — editing it does nothing until
  rebuild.
- **A header is bytes, and `fetch()` decodes response headers as ISO-8859-1.**
  The SPA title travelled in `X-Title`, so `Routing — howl-go` reached the
  client as `Routing â€" howl-go`. Cold loads were fine, which made it read as
  a formatting quirk rather than an encoding bug. The title now rides in the
  fragment body, decoded as UTF-8 per `Content-Type`; `X-Title` survives
  percent-encoded for the prefetch cache. The wasm renderer had emitted
  `<title>` inside `<template data-head>` all along — the comment in `app.js`
  claimed both paths shared a wire shape that they did not.
- **Escaping twice is escaping wrong.** `HeadParts` pulled the title out of
  *rendered* HTML and returned it still escaped; the shell then rendered it
  through templ, which escaped it again, so `A & B` displayed as `A &amp;amp;
  B`. Unescape once at extraction and let each consumer escape for its own
  context — templ, `html.EscapeString`, percent-encoding.
- Verifying build isolation with `strings` gave 93 false hits. `go list -deps`
  is the authoritative check.

---

## 12. Motion is not the framework's decision

The router called `startViewTransition` on every navigation, purely because the
API existed. Nobody had chosen that animation: with no `::view-transition` rules
anywhere in the repo, what shipped was the browser's default cross-fade, applied
to every app built on the framework, with no way to turn it off short of not
using the router.

Two things were wrong with it beyond taste. `prefers-reduced-motion` was never
consulted — the API does not honour that query for you, so a user who had asked
their OS for less motion got the fade anyway. And the transition animated the
*root* snapshot, meaning the header and sidebar cross-faded along with the page
content that had actually changed.

Motion is now declared where the rest of the page's presentation is declared:

```html
<a href="/x" data-transition-slide-left>
<html data-transition-fade-up>
<a href="/y" data-transition-none>
```

Nearest declaration wins, so a document-wide default stays overridable per link,
and `-none` exists precisely to opt out of an inherited one. Back and forward
replay the transition with its direction flipped, because a history stack whose
animation only moves one way feels broken.

The runtime's whole job is to resolve a *name*. It reaches CSS twice — as a
view transition `type`, and as `data-howl-transition` on `<html>` for browsers
that shipped view transitions before types — and the styling lives in an opt-in
stylesheet that names `#outlet` so the outlet animates alone and persistent
chrome stays put. Reduced motion is checked before any of it and starts no
transition at all: neutralising the animation in CSS would still pay for the
snapshot.

The default is now **off**. A framework that animates unless told not to has
made a design choice on behalf of every application built on it.

---

## 13. The HTTP layer

Everything above is rendering. This is the part between the socket and a
component, and the question was how much of howl's TypeScript surface to port.

### Middleware is `func(http.Handler) http.Handler`, and nothing else

howl (TS) has `ctx.cookies`, `ctx.query`, `ctx.json`, `ctx.state`, `ctx.headers`
— a wrapper object, because Fresh's context lacked them. Go's standard library
already has all five. Porting the wrapper would mean a second, worse API for
`r.Cookie` and `json.NewEncoder`, and would cut the framework off from every
middleware ever written for `net/http`.

So: `type Middleware func(http.Handler) http.Handler`, applied outermost-first,
wrapping the whole mux — pages, static files and application handlers alike.
`core/mw` ships `RequestID`, `Logger`, `Recover`, `Compress`, `CORS`, `CSRF`,
`CSP` and `Coalesce`, and none of them import anything of ours.

(Revisited in §The rest of howl's HTTP surface: a typed endpoint has no writer
to call `http.SetCookie` on, so `api.Request` gained `Header` and `SetCookie` —
two methods, not a wrapper.)

The one thing worth porting from `ctx.state` was the *typing*, and generics do
it in twenty lines — the key is the type itself:

```go
ctx = state.With(ctx, User{ID: "u_1"})
u := state.Get[User](ctx)
```

### Buffering the render, and the end of the soft 404

`/blog/nope` used to render a 404 body with HTTP 200 (§11). Fixing it requires a
component to change the status *while it renders*, which is impossible while the
response streams — the status line has already gone.

So the page renders into a pooled buffer, the shell into a second one, and only
then is anything written. Three things fall out of that:

| | |
|---|---|
| `router.NotFound(ctx)` inside a `templ` block | the response carries 404 |
| a component that fails halfway | error page, not a truncated document |
| the whole document in hand | `Content-Length` |

`{{ router.NotFound(ctx) }}` is a plain Go statement in the middle of markup —
the same `{{ }}` templ already uses for assignments. It lives in `router`, not
`app`, for the usual cycle reason: the generated table sits inside the page
tree, so anything a page imports must stay a leaf. A page importing the server
runtime to set a status would drag `net/http` into the wasm build.

### Static: compress once, not per request

`GzipStatic` wrapped `http.FileServer` and gzipped **on every request**. At
6.1 MB of wasm that is a core per download — and with no ETag, nothing ever
answered 304. Replaced by a handler that reads each file once, keeps the raw and
gzipped bytes with a content ETag, and hands them to `http.ServeContent`, which
does conditional requests and ranges for free.

The gzipped copy carries its own ETag (`"abc…-gz"`). Two representations under
one validator is how a cache ends up serving compressed bytes to a client that
asked for plain.

### The pooled gzip writer that compressed nothing

`sync.Pool{New: func() any { return &gzip.Writer{} }}` looks obviously right and
is silently wrong: a zero-value `gzip.Writer` has level 0 — `NoCompression` —
and `Reset` keeps whatever level the writer was built with. Every response went
out in a valid gzip frame, decoded correctly by the browser, **larger than the
input**, with `Content-Encoding: gzip` on it.

Measured on the docs site: a 5007 B page became 5035 B "compressed". After the
fix, 1955 B. The test asserts the *ratio* now, not just that it round-trips — a
test that only decodes the body passes happily either way.

### Coalescing, and the four things it must refuse

Single-flighting identical concurrent requests is easy. The interesting part is
what must **not** be shared:

- non-GET;
- requests carrying `Cookie` or `Authorization` — that response is one user's;
- responses that set a cookie: replaying one `Set-Cookie` to every waiter hands
  them all the same session, or the same CSRF token, which quietly disables the
  protection for all of them;
- a panicking handler's half-written buffer — waiters re-run instead.

The key includes `X-Partial`, because a fragment and a document share a URL.

### `GET /` cannot be the catch-all once anything is mounted

`Mount("/admin", h)` registers a method-less pattern, and Go 1.22's ServeMux
**panics at registration** when a method-specific catch-all (`GET /`) meets a
method-less pattern that is more specific in path. The 404 fallback became `/`,
which also means a POST to a nonexistent path gets the application's 404 page
instead of a bare 405.

### The islands the framework had no business shipping

`app.js` contained `counter`, `table-tools` and `toggle` — three toy-app demos,
embedded in the framework and served to every application. The registry stays in
core; the islands moved to the app's own `static/islands.js` and register through
`howl.island(name, setup)`. A late registration re-scans the DOM, so script order
does not matter.

That turned `window.howl` into the deliberate public surface — `navigate`,
`prefetch`, `island`, `config` — which `core/dom` calls into, so `dom.Navigate`
in Go takes exactly the path a link click takes.

### The client config, and the fetch that was never going to succeed

`app.js` fetched `/api/metrics` before enabling the wasm renderer. That path is
the *toy app's*. On the docs site the fetch 404'd, `r.json()` threw, and the
renderer was disabled — the failure mode being "wasm silently never loads",
which is indistinguishable from never having built it.

The shell publishes `router.ClientConfig(ctx)` instead:

```json
{ "wasm": ["/dashboard", "/todos"], "data": "/api/metrics" }
```

No `data` means no fetch; a failed fetch warns and the renderer starts anyway.

### Warming wasm on intent misses everyone who does not hover

`loadWasm()` fired on `pointerover` over a link, or on a cold load of a wasm
route. A keyboard user, a touch tap and `howl.navigate()` all reach a client
route without any `pointerover`, so the binary never downloaded and every
navigation stayed server-rendered — the feature quietly absent rather than
broken. `navigate()` now starts the download when it lands on a wasm route
without one.

Measured after the fix: the first `navigate("/dashboard")` is server-rendered;
the next reports `wasm render → /dashboard/metrics · 0 bytes · server not
contacted`.

### The colourful logger, without a console to patch

howl (TS) prints `[09:25:03.412] [1234]` in a per-method colour by replacing
`globalThis.console`. The Go equivalent is not a console patch — it is a
`log/slog` handler, because slog is *already* the seam every library logs
through. Install one and it covers application code, framework code and
dependency code at once, none of which import `core/console`.

The decision worth recording is when to colour: **whether stdout is a character
device**, i.e. whether a human is reading it right now.

| stdout | output |
|---|---|
| terminal | tinted, aligned columns |
| pipe, file, systemd, Docker | JSON, one object per line |

TS's version prints "plain" in production, which is neither pretty nor
parseable. Splitting on the TTY gives both, with nothing to configure.
`NO_COLOR` wins outright; `FORCE_COLOR` covers the CI viewer that renders
escapes without being a terminal. Detection is `os.File.Stat` and
`os.ModeCharDevice` — a dependency on x/term would buy nothing but a
dependency.

Five attribute names (`method`, `path`, `status`, `bytes`, `took`) render
positionally and in a fixed order, so a request line reads as a request line
regardless of the order the caller passed them — there is a test for exactly
that, because "same record, two different lines" is the kind of thing that
looks fine until you grep.

### Logging who hit the API, and not logging who did not

The startup line moved from `fmt.Printf` to the logger, so it obeys whatever
the process decided about format. A server that is up and a server that is up
*on the port you meant* look identical otherwise.

For requests, the interesting question is not "log the client" — it is "log the
clients that are not us". Every navigation and every fetch from our own pages
would otherwise stamp our own IP on every line and bury the one caller worth
seeing. `Callers: true` adds `ip`/`ua` only when the request did not come from a
page on this host, decided by `Sec-Fetch-Site`, then `Origin`, then `Referer` —
and `cross-site` is believed over a `Referer` that claims otherwise, since the
browser sets the first and script cannot.

`Skip: mw.SkipNoise` drops `/static/`, `/healthz` and `/favicon.ico`: the
majority of requests and the least informative line in any log.

### The dev loop, and refusing to call it HMR

`go run .` plus four commands by hand was the loop. `howl dev` is the loop now:
watch, regenerate, templ, build, restart, reload. **~540 ms** for a templ edit,
**~390 ms** for a Go edit, measured on the toy app.

Go cannot hot-swap a linked binary. howl (TS) hot-reloads a `.vue` file in
~50 ms because Deno compiles it per request; there is no equivalent here and
pretending otherwise would be a lie the first time someone timed it. What can be
removed is the manual part and the reload keystroke — so that is what was.

Three decisions worth keeping:

**A proxy in front of the restarting app.** The browser talks to the dev server,
never to the child, which is started on a private port. The address bar never
stops answering, a request landing mid-rebuild *waits* for the new binary
instead of failing, and — the reason it works at all — the live-reload
connection survives the restart it is reporting. Doing this without a proxy
means the SSE stream dies with the process and the client has to guess when to
come back.

**A failed build keeps the last good binary serving.** The child is not killed;
the compiler error goes to the browser as an overlay instead. Reloading onto a
broken build replaces a working page with a blank one, which is strictly worse
than a stale page with the error printed over it.

**The application has no dev-mode code.** The dev server passes `HOWL_ADDR`,
`HOWL_PUBLIC_DIR` and `HOWL_DEV`, and `app.New` reads them. `HOWL_PUBLIC_DIR` is
the one that earns its place: static files are `//go:embed`ed, so without it a
one-character CSS change would need a full rebuild. With it, CSS is served from
disk and a stylesheet edit skips Go entirely — the client swaps the `<link>`
rather than reloading, which keeps scroll position, focus and open dropdowns.

Polling, not fsnotify. Walking a few hundred files costs well under a
millisecond and keeps the module at one dependency; it also sidesteps the fact
that most editors save by writing a temp file and renaming it over the original,
which arrives as delete-then-create rather than write. Generated files are
excluded from the watch, or generating the route table triggers a rebuild that
generates the route table.

The dev client is served by the dev server and imported dynamically, so a
production build ships one dead `if` instead of a kilobyte of code it will never
run — and the `error` event had to be renamed `build-error`, because
`EventSource` dispatches its own connection failures under that name and the
overlay would have appeared every time the stream hiccuped.

**The reload signal is a revision, not an event.** The first version broadcast a
`reload` event, which is wrong for the same reason polling for state beats
listening for edges: an event fired while the browser was not connected is gone.
A tab that slept through a rebuild, or one left open across a restart of the dev
server itself, sat there stale.

howl (TS) had already solved this on its `/_howl/alive` socket, so howl-go now
uses the same name and the same shape: a monotonic revision, sent on connect
*and* on every change. The client remembers the first number and reloads on
anything higher, which makes a missed rebuild self-correcting — `EventSource`
reconnects by itself, gets greeted with the current revision, and reloads if it
moved. The clock seeds it so a restarted dev server always outranks the one it
replaced; the +1 covers two rebuilds inside one millisecond.

Measured: page open on /about, dev server killed, file edited, dev server
restarted → the page reloaded itself on reconnect with no interaction.

### The docs site stopped building a wasm binary nobody loaded

`www`'s Makefile built `views.wasm` (5.5 MB) and installed `wasm_exec.js` on
every change. Not one route there is `.client`, so `router.NeedsWasm` published
an empty list, the client was told there was nothing to load, and the binary was
never fetched by anything. Dead weight on every build.

The fix was to delete the target, not to opt the site in. A public documentation
site is precisely the case §3's payload argument rules out: 1.71 MB gzipped to
save a round-trip that prefetch-on-intent already reduces to 0.3 ms. The AOT
renderer is demonstrated by `examples/toy_app`, which is behind no such
constraint — measured there as `wasm render → /dashboard/metrics · 0 bytes ·
server not contacted`.

`www/wasm/main.go` stays, with a `wasm-check` target that compiles it to
`/dev/null` and is not part of `all`. Deleting the build step without that
would leave a file nothing compiles, which rots silently under a `js && wasm`
build tag — invisible to `go build ./...` and to every test.

### `.bare` and `.raw`

howl's `skipInheritedLayouts` and `skipAppWrapper`, as file-name modifiers.
`.bare` drops the layout chain — resolved at generation time, so it costs
nothing at runtime. `.raw` drops the document shell too: the component's markup
is the entire response, for embeds and print views.

---

## 14. The document store

A port of the TypeScript `@hushkey/service-core` + `@hushkey/pg-service` pair:
a document store with an audit envelope, soft delete by default, optimistic
locking, and no migration framework. It lives in `db/`, not `core/`, and
nothing in the framework imports it — the non-goal it amends said "no ORM", and
it still holds: there are no relations, no table mapping and no codegen.

### The struct is the schema, so zod has no counterpart

The TypeScript service needs a validator because its types are gone at run
time; something has to check the write boundary. In Go `encoding/json` already
enforces the shape, and the two things zod adds beyond it are defaults and
invariants. Those became two optional methods:

```go
func (u *User) Defaults()       // on create, before validation
func (u *User) Validate() error // on create and every patch -> db.ErrInvalid
```

`Validate() error` is the method `core/api` already calls on a request body, so
a type that is both a stored document and an endpoint body validates once, in
one implementation. This is the same trade the endpoint layer made, and it is
the reason both layers are smaller here than in the original.

### The envelope is embedded, not wrapped

`Record[T]{Data: T}` would have been the obvious Go shape, and it is wrong
twice: the stored JSON grows a `data` key that the TypeScript services do not
write, and every field access grows a `.Data`. Embedding `db.Doc` keeps the
JSON flat, keeps `u.ID` and `u.Email` side by side, and lets a document be an
`api.Spec` response type with no conversion.

It costs a generic pair — `Service[T any, PT Document[T]]` — because mutating
the envelope needs the pointer. Constraint type inference fills `PT` in from
the `*T` term, so the call site is `pg.New[User](…)` and never
`pg.New[User, *User](…)`. `Document`'s method is unexported, which means the
only way to satisfy it is to embed `Doc`: a collection type cannot accidentally
opt out of the envelope the service assumes is there.

### `Patch` takes a closure, and it is better than `Partial<T>`

Go has no partial struct, and the obvious workarounds are both bad: a
`map[string]any` of field names throws away the compiler, and a second
`UserPatch` type has to be maintained beside the first.

The closure falls out of what the operation already is. Validating a whole
document means reading it first, so the caller may as well be handed the value
that was read:

```go
u, err := Users.Patch(ctx, id, func(u *User) { u.Name = "Ada L." })
```

Field names are checked, the write is locked to the version that was read, and
a lost race re-runs the closure against the *fresh* document instead of
replaying a stale delta — which is the bug a partial-struct API cannot avoid,
because by then the delta is all it has. The cost is that the closure may run
more than once, which is documented and is the reason it must stay a pure edit.

What is written is the diff between the document read and the document
produced, as dotted paths, so `Patch` is not a whole-document overwrite: two
writers touching different fields of the same sub-document do not clobber each
other.

### The backend interface has no type parameter

Documents cross the storage boundary as JSON, so `db.Backend` is not generic:
one `pg.Backend` serves every collection in the process instead of one
instantiation per Go type. The generics stop at the service, where they are
buying something — the typed closure, the typed return.

This is the one place the port is *simpler* than the original rather than
equivalent, and it came from Go's constraints, not in spite of them.

### Deep-set, and the removal it cannot express

Updates go through a recursive `howl_jsonb_deep_set` because plain `jsonb_set`
does not create missing intermediate objects: a patch to `profile.plan` on a
document written before `profile` existed is silently dropped. A lost write,
and one that only appears on old rows.

Deep-set has the mirror problem — it cannot remove a key — so `UpdateOptions`
carries an explicit `Unset []string` alongside the paths. Without it a field a
patch cleared would keep its stored value forever, and the schema report would
never come clean.

The diff only unsets a top-level key the *struct still declares*. A stored key
outside that set is an orphan from an older version of the type, and an
ordinary patch must leave it alone; only `DropField` removes those, on purpose.

### The report is exact, not sampled

The TypeScript service samples fifty documents and infers which fields are
missing. Postgres can answer the real question in one grouped query over
`jsonb_object_keys`, so `db.KeyCounter` is an optional backend capability and
the report says which kind of answer it gave. It matters because the report is
what you press "backfill" against.

### The driver stays out of go.mod

`db/pg` talks to an interface `*sql.DB` and `*sql.Tx` both satisfy, so the
application brings pgx or lib/pq and the framework's `go.mod` keeps its single
dependency. A test dependency would have quietly made that untrue, so the live
Postgres conformance run is its own module in `db/pg/livetest`.

`$in` binds one parameter per value rather than `= ANY($1::text[])` for the
same reason: an array bind needs a driver that encodes Go slices, and there is
no driver here to lean on.

### One suite, two backends

`db/memdb` evaluates the same filter grammar over a map. It is a test double,
but the reason it exists is `db/conformance`: a contract described in prose
drifts, because the first implementation defines what the words meant and the
second implements what it read. Both backends run the same 24 cases, and the
Postgres module runs them three times — plain, cached, and with the filtered
paths promoted to columns, since promoting must change which index is used and
no answer at all.

### What Go cannot do here

Projection cannot return a partial struct. An unselected field comes back as
its zero value, indistinguishable from a stored empty one. The mitigation is
the rule the TypeScript service also has for a different reason: a projected
document is never written to its by-id cache key, because half a document must
not be served to a later `Get`.

---

## 15. Teaching the browser half

The server half of this framework is guessable from its types. The browser half
is not, and the evidence was in what people — and agents — produced with it: an
endpoint, a page, a `db` collection all came out right, and anything reactive
came out shaped like React. A signal read through the store instead of the
signal. `Mount` with no `Unmount`. State parked in a page package where a second
page could never reach it.

That is not a documentation failure in the ordinary sense. `www/docs/05` has
been correct the whole time. It is that the two surfaces an agent actually
touches — `howl_conventions` and `howl_scaffold` — described the *API* and
generated the *markup*, and the shape lives in neither. `signal.Effect(fn)` on
its own implies nothing about which file it belongs in, which pointer may write
it, or what releases it. The example app had all of that, correct and commented,
where only somebody already reading the example would find it.

So the shape became three things instead of prose:

**A recipe, not an API list.** "Making a page interactive" in `llms.txt` opens
with a table that talks people *out* of signals — a form is 0 bytes, an island
is a few lines of vanilla, and the wasm renderer is 1.71 MB gzipped. Then the
store split, the three wires (SSR → hydrate → local), and the `Mount`/`Unmount`
contract. Every rule in it is stated with the silent failure it prevents,
because none of them fail loudly.

**A scaffold that writes the wiring.** `kind: "store"` emits two files, and the
split *is* the lesson: `todos.go` compiles for the server and for wasm, and
`todos_client.go` holds the package-level signals with `publish` gated on the
browser's own instance. A page scaffolded with `client: true, store: "todos"`
comes out with the effect bound to a variable `Unmount` can reach, the repaint
reading through the signal, and the hydrate call written out. The previous
version emitted an `<h1>` — which was, for a `.client` route, everything except
the part that is the point.

**Rules, so the mess is reported and not inherited.** `check` now catches a
`Mount` that subscribes with no `Unmount`, a `signal.Effect` whose stop func is
discarded, server code importing `core/signal` at all, and a store importing
something that cannot compile for wasm. The precision matters: a `Mount` that
only reads — the metrics page logs a row count and fetches once — is fine, and a
rule that fires on correct code is a rule people switch off.

The same argument reached one more rule, from a different direction. templ
generates no `//line` directives, so `undefined: components.SettingsShell`
arrives as `settings_templ.go:412` — a file the author never wrote, at a line
that exists in no source, after two generators have run. But the reference is
resolvable without a compiler: a `.templ` file declares its imports, and every
package in the module declares its names. `check` now indexes both and reports
the unknown component, the wrong argument count and the unexported one at the
line that was typed, with a did-you-mean. The precision work was all in what it
must *not* say: an unexported component used inside its own package is the
normal case, `@r.Component()` on a local value reads exactly like a qualified
call and cannot be resolved, and an argument list contains commas — inside
struct literals, JSON blobs and func literals — so counting them naively
reports working code.

The last group came from the same complaint one step further on: not code that
fails, but code that works and costs too much. A regexp compiled per call
instead of once at package level, a string grown with `+=` per row, an HTTP
request or a `db.Get` per iteration, a `defer` inside a loop. The compiler has
no opinion about any of them, so they survive review by looking exactly like
working code — because they are.

Two things made these worth having. The first is that they reach `.templ`
files, which is where `Mount` and `repaint` live: blanking the `templ`, `css`
and `script` blocks with spaces, newlines kept, leaves Go that parses at its
original line numbers. The second is that they are warnings. A judgement call
that fails a build is a rule people delete rather than argue with.

Calibrating them against this repo is the part worth recording, because four of
the six first hits taught the rule something. `regexp.MustCompile` in `mddocs`
was real and got hoisted. `Commas` in the toy app grew a string per digit in a
function that runs per table row; it uses a `strings.Builder` now. The other
two were the rule being wrong: `fsroutes` declares its accumulator *inside* the
loop, which is one short string per iteration and not a quadratic append, and
the `db` conformance suite is a table-driven test whose loop of single queries
is the entire point. Those became exclusions — a target declared in the loop
body, and any function taking a `*testing.T`. A rule compiling a pattern from
`regexp.QuoteMeta(item)` survived a third way: a pattern built from a value
cannot be hoisted, so "hoist it" is advice the author cannot take, and the rule
now only says it about a constant one.

The measurements that prompted the sweep found nothing to fix on the server. A
simple page renders in 1.5 µs and 2 kB; a 200-row table in 16 µs and 23 kB;
over a real socket both disappear into ~62 µs of loopback. The one thing worth
knowing is that per-request context assembly is O(routes) — `router.Lookup`
re-scans the table the mux already matched, and `NeedsWasm` rebuilds a constant
slice — so a 128-route site pays 12 µs and 282 allocations before rendering
anything. It is the largest server-side number in the framework and it is still
smaller than one loopback RTT, which is why it stayed a note rather than a
change.

---

## 16. Three ceilings, removed

Benchmarking the render path to answer "is the server fast" turned up something
the benchmark was not looking for: the server was fast, and getting slower with
every route added. Context assembly was O(routes) — `router.Lookup` re-scanning
a table the mux had already matched, and `NeedsWasm` rebuilding a constant slice
— so at 128 routes a request spent 11.4 µs and 282 allocations before a byte of
page existed, 89% of the whole request. Both halves are constant per process.
`NeedsWasm` now runs once in `New`, and parameters come from `r.PathValue`,
which is the same data the mux parsed to dispatch. Context assembly is flat at
~930 ns and 18 allocations from 4 routes to 128, and a static route allocates no
parameter map at all.

The lesson is narrow and worth keeping: the cost was invisible because it scaled
with the *table*, not with the request. Nothing an individual page did made it
worse, so no page-level profiling would ever have found it.

`dom.On` was the opposite kind of bug — known, documented, and left alone with a
comment saying listeners live as long as their element. That is true of the DOM
listener and false of the `js.Func` behind it: a `js.Func` is held alive from the
JS side until `Release`, and if the handle is dropped nothing can ever reach it.
Pages mount on every client-side navigation, and the todo page's `repaint`
re-binds a delete button per row on every mutation, so "one leak per call" was
one per row per repaint, for the life of the tab. `On` now returns its release
func, and `dom.Off(release...)` takes a slice of them — which composes with
signals for free, because a stop func and a release func are both `func()`. The
signature change is source-compatible: Go lets a caller ignore a single return
value, so a listener that genuinely should outlive the page still reads the same.
`howl check` warns when the handle is discarded inside a page.

Per-route client data was the real design gap. `ClientData` was one endpoint,
fetched once, handed to every client route and unmarshalled as one type — fine
for the toy app, where every client route wanted the same metrics, and unusable
for anything with two client routes that want different things. The fix follows
the grain the rest of the framework already has: a `//howl:data /api/metrics`
directive on the page file, read by `fsroutes` into `Route.Data`, published as
`router.Client.Pages` keyed by pattern. Nothing is written down twice, and the
generated table stays the only source of truth.

Two details in the client were not obvious. The lookup has to go through the
same pattern matcher `wasmCandidate` uses, because `Pages` is keyed by pattern
and a navigation arrives with a concrete path — an object lookup would resolve
`/blog/{article_id}` for nothing. And the cache holds the *promise*, not the
result, so several routes naming one endpoint share a single request and a
concurrent second render does not start a second fetch. A failed fetch drops its
entry rather than caching the failure, and hands the renderer `{}` instead of
taking it down: a page that needs data decides for itself what empty means.

`renderLocally` became async as a result, which needed the staleness guard the
rest of `navigate` already had — `if (seq !== mine) return` — or a slow data
fetch could apply its fragment after a newer navigation had already won.

Deliberately not fixed: `.client` still gates rendering rather than bundling, so
every page's components link into one `views.wasm`. That is the trade the SPA
feel is bought with, and it stays.

## Markup nobody sees is still markup

An application built on this framework moved a list into a modal and the page
got slower — not the modal, the page. The list was rebuilt every three seconds
into a `display:none` dialog nobody had opened: one large subtree per row, at
full cost, for nobody.

The mistake was easy to make and the reason is ours. There is no component tree
here, so an application script has no way to be told what is mounted; the idiom
the architecture pushes it toward is asking whether the markup is present —
`if (qs("[data-rows]")) refresh()`. That question has exactly one answer for a
hidden panel, and it is the wrong one. A framework with a virtual DOM never
lets the question be asked; it tells the component it unmounted. Here nothing
does, and the cost is invisible in the one place it hurts: the work happens, the
symptom shows up somewhere else, and profiling the modal finds nothing because
the modal is shut.

So it is written down next to the overlay recipe rather than left as a thing to
rediscover: build the panel from a checkbox and a sibling selector, and gate
whatever fills it on the panel being open — rendering on open too, or it comes
up stale. The guard is `!toggle || toggle.checked`, because a page with no panel
is one where that markup *is* the page.

It generalises past modals. Anything conditionally hidden — a tab that is not
the current tab, a drawer, a `<details>` that is shut — is present to every
`querySelector` in the application, and the framework will never say otherwise.

---

## The flash that looked like slowness

Reported as "the page is instantaneous but the layout is the old one for a bit",
which is the kind of description worth taking literally: both halves were true,
and the second was caused by the first.

`applyHead` removed the outgoing page's tags, appended the incoming ones, and
returned — and the very next line was `outlet.innerHTML = body`. A
`<link rel="stylesheet">` does not load synchronously. So the new markup was
painted after the old page's CSS had been removed and before the new page's had
arrived: one or more frames of the incoming DOM wearing neither page's styles.
The faster the swap, the wider that window looks, because there is nothing else
on screen to explain the delay.

The fix is only an ordering change, but the order is the whole thing. Load the
incoming stylesheets *first*, while the outgoing page is still on screen and
still styled; then remove the old head, apply the rest and swap the body as one
step. Nothing is painted unstyled at any point. Three details make it safe:

- **The common case must not pay.** A page with no stylesheet of its own gets
  `null` back from `preloadHead` and the swap never awaits, so it stays exactly
  as synchronous as before. Only pages that actually bring CSS wait for it.
- **A stylesheet that never answers must not strand the navigation.** The wait
  is raced against a 300 ms timeout, which is longer than a cache hit and long
  enough for a warm CDN; past that it degrades to the old flash rather than to a
  hang.
- **Waiting introduces a race.** The swap now yields, so a newer navigation can
  start mid-wait; it re-checks `seq` before committing, the same guard the rest
  of `navigate` already used.

Removal moved to a generation counter rather than a bare attribute, because the
incoming tags are in the document *before* the outgoing ones come out — the two
sets have to be told apart. Server-rendered head tags marked at boot carry an
empty value, which is not the current generation, so they are removed correctly
on the first navigation.

Prefetch now also warms the sheet: a prefetched fragment already carries its
head, so hovering a link issues a `<link rel="preload" as="style">` for anything
it finds. Hover fires 200-800 ms before the click, which is the entire budget
the swap would otherwise have to wait out.

Verified by booting the real `app.js` in jsdom and driving `applyFragment`
through a navigation: the outgoing stylesheet is still present and the body is
still the old one after the call returns, both change together once `load`
fires, a page with no stylesheet swaps synchronously, and a sheet that never
answers swaps anyway at the timeout. That test is not checked in — jsdom is a
Node dependency, and "no Node dependency" is a stated non-goal of this
framework.

---

## The scope, and the end of the release slice

The lifecycle contract was correct and it was eleven lines of bookkeeping per
page: a `release` slice, a `rows` slice, `dom.Off` twice, a rebind loop after
every `SetHTML`, and two `howl check` rules to catch the people who forgot one
of them. Every other framework does that bookkeeping for you, and the reason
this one did not was that nothing in it knew when a page ended — except the
runtime, which called `Unmount`, and so did know.

So the runtime now opens a scope around `Mount` and disposes it before the next
page goes in. `signal.Effect`, `Watch` and `Derive` register their stop func
with the open scope; `dom.On` and `Delegate` register their release func the
same way. `Unmount` is still there for a timer or a draft, but the thing it
existed for is gone. This is Solid's `createRoot`/`onCleanup`, and it is the
single change that made a page read like one from a modern framework.

The scope is lexical, and that was a deliberate choice against a page-lifetime
scope that stays open until `Unmount`. The open one is more forgiving — a
goroutine's late registration would be swept too — but it also sweeps anything
registered *while a page happens to be live*, which includes an app-shell
control a script sets up after boot. The lexical one has one rule to learn:
register in `Mount`, let goroutines write signals. Hydration already had that
shape.

Three things fell out of it, each earning its place by deleting something:

- **`Delegate`.** With release automatic, the remaining reason for the `rows`
  slice was that `SetHTML` destroyed the nodes an `On` was bound to. One
  listener on the root, matched by selector, survives every repaint. The rebind
  loop is gone, and so is the one-`js.Func`-per-row-per-repaint growth that
  DESIGN-LOG §16 measured.
- **`Element.Render`.** The `strings.Builder` + `SetHTML` pair, written once.
  It takes a local `Render(ctx, io.Writer) error` interface rather than
  `templ.Component`, so `core/dom` still imports nothing. Its implementation is
  `innerHTML` today; if it becomes a morph that preserves focus, no page changes.
- **`Batch`.** Effects used to run synchronously inside `Set`. Two writes in a
  handler meant two repaints, and an effect reading `a` and `Derive(a)` ran
  twice per change — the diamond. Writes now queue their dependents and the
  outermost write drains the queue, lowest id first. A derived value is
  necessarily created before anything that reads it, so creation order is a
  topological order for free, and the diamond runs once with both inputs
  current. Tested.

Two cuts. `WatchAny` compared `any` values with a `recover` around `!=`, which
is the kind of thing that works until it is the bug; one `Effect` reading
several signals is what it was always the worse spelling of. `WatchImmediate`
was `Effect` with a different name. Twelve names remain.

And one behaviour fix found on the way: `On` called `preventDefault` on every
event. That stopped a checkbox from toggling on `click` and a key from typing
on `keydown`, and nobody had noticed because the example only used it on
buttons and a submit. It is now prevented for `submit` and for a `click` that
lands on a link, which are the two that would navigate away mid-handler, and
for nothing else.

Verified in a real browser against the todos page: a delegated delete on a row
a repaint had rendered; a form submit that did not reload the document; and
three away-and-back navigations followed by one mutation, whose watcher logged
once. Before the scope, the same sequence with one line forgotten logged four.

## A tab outlives its build

The report was "after updating the app I need a hard refresh", and the wasm
URL was already content-hashed and immutable, so it took a moment to see how.
Measured: append a byte to `views.wasm` under a dev server and the shell
publishes a new name on the next request. A cold load could not be stale.

An open tab could. Nothing in it is refetched for as long as it lives — not the
wasm instance, not `app.js`, not the shell's config — and a `.client` route
renders locally on purpose, "server not contacted". After a deploy the
fragments and data come from the new build and the pages come from the old
one, coherently wrong, until someone reloads. `howl dev` never showed it
because its revision stream reloads the tab on every rebuild; `make run`, a
production deploy and a desktop window without `Attach` all did.

Every response now carries `X-Howl-Build` and the shell embeds the same id in
`howl-client`. The client compares on each fragment and data response, marks
the tab stale on the first mismatch, and turns the *next* navigation into a
full document load — the swap the user is looking at completes. The id is a
hash of the executable plus the wasm's content hash, never a start time: a
restart of the same build, or two instances of it behind one balancer, must
not tell every open tab to reload. Verified by changing the wasm under a
running server and navigating twice: the second one was a document load, and
`howl.config.build` came back as the new id.

## The snapshot rides in the page

The store's hydrate step was a fetch: `Mount` called the typed client, got a
`Snapshot`, called `Restore`. It worked, and it was wrong in three small ways
that added up. The server had just rendered the page *from that snapshot* and
was now being asked for it again; the browser store was empty until the
request returned, so a mutation in that window was applied to nothing; and
every page with a store needed an endpoint whose only job was to repeat the
render's input.

Now the page serialises the snapshot into its own markup —
`@templ.JSONScript("todos", store.SnapshotFrom(ctx))`, templ's own element,
nothing new — and `Mount` reads it back with `dom.Embedded("todos", &sn)`.
The fragment carries the script, so a client-side navigation hydrates the
same way a cold load does, and the wasm-rendered path emits it from the same
ctx. The context pair changed shape to make this possible: `WithTodos` takes
the whole `Snapshot`, `TodosFrom` returns its items, `SnapshotFrom` returns
the thing the browser needs. Measured on `/todos`: zero requests before the
first mutation, where there was one.

It is mandatory for a store page, and `howl check` says so with a warning on
a `Restore` that has no `Embedded` beside it. The reason to insist is the
mid-turn message that prompted it: models writing this framework "screw up
the state", and the state they screw up is the one that arrives late. A store
that starts full has nothing to be early or late about.

## Recipes, because rules were not enough

`llms.txt` states the rules and the models still wrote `showModal()`, toggled
classes from click handlers, kept `open` in a Go bool, bound a listener per
row, and fetched what they had just rendered. The rules were all there. What
was missing was the *shape*: a model pattern-matches to the nearest framework
it knows, and a rule that contradicts the pattern loses to the pattern.

`core/cmd/howl/frontend.md` is the same knowledge as recipes, and every recipe
has the same five parts by test: **When**, **Rules**, a complete **Example**
that compiles and runs on `/lab` or `/todos`, what goes **Wrong** — the exact
JS-framework habit, named — and the **Check** that proves it worked. The
"Wrong" section is the one that does the work: it is the pattern the model
was about to reach for, described in its own terms, and the example beside it
is what to reach for instead. `howl_frontend topic="modal"` is the whole
modal, and the MCP instructions tell the agent to call `checklist` before
writing anything that runs in a browser.

Two additions came out of writing the recipes, because the examples needed
them. `Element.Focus`, because a modal that opens without focusing its field
is a modal the keyboard cannot use. And `dom.Frame`, a `requestAnimationFrame`
loop released with the scope, because "animate per frame" was the next thing
asked for and the honest answer is that a signal per frame is sixty repaints
a second of whatever effect reads it. `Frame` sets width and transform
directly and leaves signals for state; the bar on `/lab` moves the repaint
counter by zero. Its first version leaked one "call to released function" per
page leave, because the browser already held the next frame when the scope
released the callback. `cancelAnimationFrame` before `Release` — measured in
the browser, then fixed.

## Taking an optimistic write back

"Local first, tell the server after" had one dishonest line in it: on a
refusal, `dom.Warn` and move on. The user was looking at a row the server had
never accepted, and would keep looking at it until a reload. Optimistic UI is
only honest if it can be un-done.

The store now keeps the last snapshot the server agreed to and the ops applied
since, each with a sequence number. `Commit(op, send)` applies, records, and
sends from a goroutine; a confirmation folds the op into the confirmed
snapshot, a refusal drops it and rebuilds the visible state from confirmed
plus the ops still in flight. Two things fall out of replaying rather than
undoing. An op that succeeded *after* the failed one is kept. And because ops
are deterministic on both sides, an "add" that followed a rejected "add" ends
up with the id the server actually gave it — the local replay assigns the
same next id the server did, since neither saw the rejected one.

The network call is passed in rather than imported, because the generated
client imports the store's types and the store cannot import it back. That
also keeps the store's browser half free of any transport, which is what
lets the scaffold write the whole mechanism for a store that has no endpoint
yet: `send` returns nil until there is something to send to.

`Rejected` is a signal the page shows in its own element with its own effect,
and the next confirmed commit clears it. The toy server refuses a ninth todo,
which is small enough to reach by clicking, and the rollback was watched in a
browser: the row appears, the refusal arrives, the row is gone and the reason
is on screen, and a delete then clears the message.

Route data was the other candidate for embedding, and was left alone on
purpose. The store snapshot could ride in the page because the page was
rendered from it. A `.client` route rendered locally for a URL the user has
not visited has no page to ride in; its data has to be fetched, and that
fetch already happens on hover and is shared by every route naming the same
endpoint. Embedding would have saved one request on a cold load whose first
paint the server had already done.

## The morph, and what it did not change

`Render` was `innerHTML` from the first commit, with a comment that said so
and a rule in the recipes that inputs live outside the repainted region.
Honest, and the rule was doing real work: a checkbox mid-toggle, a focused
field, a scrolled list, all thrown away on every repaint. Item 11 on the
first table, deferred because it was the large one.

It is about 90 lines of JavaScript, and JavaScript on purpose. A diff is
thousands of small DOM calls, and each one across the wasm boundary costs
more than the work it does — the Go side hands `app.js` the markup and
`howl.morph` reconciles. A node of the same kind at the same position is
updated in place; an element with a `data-key` or an `id` is found wherever
it moved to and moved; the element being typed into keeps its value; what is
left over is removed. `checked` and `selected` are synced from the incoming
markup, because they are what the markup describes; `value` is not synced on
the active element, because that is the one piece of state the DOM owns.

What it did not change is the model. There is still no component tree and
no state above the DOM, so a listener bound with `On` to a node the morph
replaced is still gone, and `Delegate` is still the listener for a repainted
region. The rule about inputs outside the region survives as advice rather
than as a requirement. Measured on `/lab`: after a toggle, a reverse, a
delete and a filter, the untouched `<li>` elements are the same objects, and
a checkbox focused inside the list is still focused after its repaint.

## Outage is not refusal

Rollback treated every error the same, and a network failure is not the
server saying no. Two adds during an outage were two rows the user watched
disappear, with a message blaming the server for something it never heard.

The store now tells them apart with `api.Refused` — a `*api.Error` with a
4xx — and only that rolls back. Anything else keeps the op: `Offline` goes
true, `Queued` counts the wait, and one sender goroutine retries the head of
the queue with backoff, one to five seconds. One sender rather than one
goroutine per op is the part that matters: the ops have to arrive in the
order they were applied, or a delete can land before the add it deletes.
`Hydrate` replays the queue on top of the snapshot it installs, so leaving
the page and coming back while offline does not make queued rows vanish
from the screen while they are still queued to be sent.

Watched in a browser with the server killed: two adds stayed on screen, the
page said two were queued, and within the first retry after the server came
back both were on it, in order, with the ids the browser had already shown.

## Rows that arrive and leave

With the morph knowing exactly which nodes it inserts and removes, enter and
leave motion is two attributes and no Go. A list opts in with
`data-animate-rows`; an inserted row carries `data-entering` for a frame, a
removed one carries `data-leaving` until its transition ends or 400 ms, and
the CSS says what those states look like. `prefers-reduced-motion` turns the
transition off in the same stylesheet, which is where every other transition
in this framework is switched off too.

The part that needed thought is that a leaving row is still in the document.
The diff has to not see it: not match it by key, not count it as the cursor,
not remove it a second time. So a row deleted and re-added while it is still
fading is a new row beside a fading one — which is also what the eye
expects. Two frames rather than one for the entering state, because the
browser coalesces a set-and-remove inside a single frame into nothing; and a
100 ms timer beside the frames, because a tab that is not visible gets no
frames, and a row must not sit at opacity 0 waiting for the user to look.

## The modal, scaffolded

The recipe was the modal written out; the scaffold now writes it, behind
`modal: true` on a client page with a store. One signal, one effect, five
ways in and out that all write the signal, an `edit` op the store applies on
both sides, and `Peek` in the effect so the list changing underneath does
not re-fill a field mid-typing. It is generated whole rather than offered as
a snippet because the failure mode was never a missing piece — it was the
pieces assembled from the wrong framework's habits. The snippets are
spliced into the page before the names are substituted, which is the one
thing the first version got backwards.

## Tests that need a browser

Every change to `app.js` and `core/dom` in this branch was verified by hand
in a real browser, and the design log records what was seen. That is
honest, and it does not survive the next person. The obstacle was the
non-goal: no Node, no npm. §The flash that looked like slowness has a jsdom
test that was written and not checked in for that reason.

The resolution is to read the non-goal as what it was for. It is about what
an application needs to build and run: one Go module, no toolchain beside
Go's. A test harness that only a framework contributor runs, in its own
directory, with its own `package.json`, invoked by a `make` target nobody
hits by accident, does not change that — `go.mod` is untouched and `make`
never enters the directory. So `test/browser` boots the real `app.js` in
jsdom and covers what could not be covered before: the morph's identity
guarantees, the typed-into field, the transition attributes and the timer
behind them, the fragment swap and head merge, the build-drift reload and
the `.raw` escape. `core/dom` is still exercised by hand — it needs Go's
wasm test runner, which needs Node and a DOM under it, and that is a second
harness for a package whose logic is thin over `app.js`.

## The rest of howl's HTTP surface

The first application built on the framework with real authentication —
factory, a port of hushkey's sign-in — found the gaps by needing them. Measured
against how hushkey uses howl (TS) rather than against its source, which is not
on hand: 82 `defineApi` files, its middleware list, its client rules.

### An endpoint that could not sign anyone in

§13 refused the `ctx` wrapper because the standard library already has cookies.
It does — on the `http.ResponseWriter`, which an `api.Define` handler never
sees: it returns a value, and the framework writes it. So the one call that
must set a cookie, signing in, could not be an endpoint. factory grew eighteen
routes in a second tree of plain handlers, untyped and outside the generated
client, among them JSON calls that were endpoints in every way but that one.

The fix is two methods, not a wrapper. `r.Header()` is the response's header
map and `r.SetCookie` adds to it; the writer stays unexported, so a handler
still cannot write half a body and then return an error with nowhere to go.
Headers set before an error still go out, because clearing a session cookie on
a 401 is the case that motivated it. A `Request` built by hand in a unit test
has no writer, and gets a map of its own instead of a nil dereference.

### The redirect fetch() swallowed

A guard that answers a fragment request with a 302 was followed by `fetch()`
without a word. `app.js` took the sign-in page's markup and swapped it in under
`/dashboard`'s URL, cached under `/dashboard` for fifteen seconds; a reload then
disagreed with the screen. factory worked around it by answering with a fake
build id, which turned the navigation into a document load by pretending a
deploy had happened.

`res.redirected` was always there. A same-origin redirect to a page is now
shown under `res.url` and never cached — a redirect depends on who is asking,
which is what changes between a hover and a click. A redirect off the origin,
to something that is not HTML, or to a `.raw` route is a document load. And
for the redirect that should be a fresh document regardless, `app.Redirect`
answers a fragment request with 204 and `X-Howl-Location`: a status the browser
would follow itself would hand back the target's fragment, and the signed-in
name in the header outside `#outlet` would stay as it was. The jsdom tests for
all three fail against the previous `app.js`.

### One cache, three callers

howl (TS) had `caching: { ttl }` per endpoint and a store config
(`tryCache(redisCache, memoryCache)`); howl-go had a cache interface in `db`,
for documents only. The interface moved to `core/cache` — standard library
only, so `db`, which imports nothing else from `core`, can depend on it — and
`db.CacheAdapter` became an alias, so no adapter anyone wrote changes. One Redis
adapter now backs documents, endpoints and pages. `cache.Try` is `tryCache`,
with a timeout on the primary: without one, a Redis the network has swallowed
holds each request until the caller's own context gives up.

The response cache itself is one middleware, `mw.Cache`, used by both endpoints
and pages. The rules are the ones `Coalesce` already had to learn, plus the ones
a cache adds by outliving the request:

- GET only, and a cached POST panics at `Register` — a stored POST answers the
  second submission with the first one's result and never runs it;
- 200 only: a cached 500 is an outage that outlives its cause;
- never a response carrying `Set-Cookie`, whether the handler set it or
  middleware inside the cache did;
- what is stored is what the *handler* added to the headers, diffed against the
  map middleware left: replaying the whole map would hand every hit the
  `X-Request-Id` of the request that filled the entry. The test for that fails
  when the diff is replaced with an empty map;
- request `Cache-Control` is ignored, because the store usually exists to
  protect a paid upstream from exactly the traffic a client could generate by
  sending `no-cache`;
- the key is hashed, so a cookie in it never reaches a shared store in the
  clear.

For endpoints the key is path, query and caller — howl (TS)'s
`{method}:{url}:{userId}`. howl-go has no idea what a user id is, so
`api.Config.Identity` names the caller, and without it a request carrying
`Cookie` or `Authorization` is keyed by those headers themselves: never wrong,
and wasteful, since every browser with a CSRF cookie is then its own caller.
`Authorize` runs before the lookup on every request. Removing that ordering
fails `TestCacheNeverSkipsAuthorize`: an admin's entry served to a caller
without the role.

### Pages cache only for strangers

A page cannot use the endpoint rule, because a page is not keyed by caller — it
*renders* the caller. factory's top bar shows who is signed in, and every form
carries that visitor's CSRF token. Keying by cookie would be correct and
useless. So `//howl:cache` stores and serves only for a request with no cookie
and no `Authorization`, from a response that sets none — Varnish's default
policy, arrived at from the same two facts.

The consequence is stated in the docs rather than worked around: an application
whose middleware hands every new visitor a cookie never fills the page cache,
because every cookie-less response sets one. That is the rule doing its job.
A documentation site has no cookies and gets the whole benefit; an application
with sessions caches its data instead. The build id is in the key, so a shared
store never serves a document naming the previous deploy's hashed assets.

### What was ported from hushkey's middleware, and what was not

- `defaultHeaders` became `mw.SecureHeaders` without two of its lines.
  `X-XSS-Protection: 1; mode=block` drove a filter every browser has removed,
  and `mode=block` was itself usable to delete chosen scripts from a page.
  `Cache-Control: no-store` on everything would have disabled the year-long
  immutable assets of §13.
- `createProxy` matched prefixes with `startsWith`, and hushkey's one use of it
  is `/api/v1/admin/:table/restore` — a pattern no real request path starts
  with, so it matches nothing. `mw.Proxy` compares segments, with
  `{name}` matching one. It also rewrites `X-Forwarded-*` from what the server
  saw instead of passing the client's through, and a dead target is a 502 whose
  body does not name the internal address the error message contains.
- `trailingSlashes('never')` was written first as `mw.TrailingSlash`, a
  middleware, and removed before it shipped. ServeMux redirects `/files` to
  `/files/` for any subtree pattern, and a middleware in front of it trimming
  the slash answers that redirect with its opposite — a loop, on the ordinary
  `mux.Handle("/files/", http.FileServer(…))`. It is
  `Config.RedirectTrailingSlash` now, applied to the page routes the App
  registered itself, which have no subtree under them; the test mounts a file
  server beside them. It keeps the guard the middleware needed: a Location
  beginning `//` is a protocol-relative URL to another site, so leading slashes
  are collapsed even though ServeMux has cleaned the path first.
- `staticFiles()` and `logger: true` already existed as `app.Static` and
  `mw.LogWith`; what was missing was the one-line form. `app.StaticFiles` serves
  root names — `/robots.txt`, `/.well-known/…` — from an FS listed once, so a
  page request costs a map lookup, not an open; misses are not remembered one by
  one, which a stream of made-up URLs would grow without bound.
  `Config.Logger` adds the logger outside `Use`, and `mw.RequestID` became
  idempotent so listing it twice logs and answers with one id.
- `app.use('/admin', …)` became `mw.Only` and `mw.Except` rather than a
  `Config.UseFor` map: a function keeps its place in the chain's order, nests,
  and works outside howl-go. Both match whole segments, since a guard written
  with `HasPrefix` covers `/administrator` too.
- `params: z.object({…})` became `path:"id"` on a query field, decoded and
  validated like the rest of the query, with a tag that names no placeholder
  refused at `Register` — otherwise it stays zero on every request, and "load
  order 42" quietly loads order 0.
- Not ported: `redirectOnFailure`. A JSON endpoint that answers 401 with a
  redirect is a page pretending to be an endpoint.

### The route list that lost a third of the routes

`howl_routes` read the generated table with one regexp per line, and its
`[^}]*?` could not cross the `}` of `Layouts: []router.Wrapper{…}`. Every route
with a layout was missing: 6 of the toy app's 9. Nothing failed — an MCP tool
that returns a plausible, shorter list looks like a correct answer. It surfaced
because `Cache:` was about to be appended to the same lines. The reader now
takes each field with its own expression, and the test's table has a layout, a
`Data` and a `Cache` on it.

### llms.txt had forked

`make` copies the root `llms.txt` over the one `howl mcp` embeds. The desktop
packaging commit edited only the embedded copy, so the next `make` would have
deleted `howl package` and the menu bar from what agents are told. The embedded
copy was the newer one and became the root again before anything else was
written to it.

### No limit anywhere

`factory`'s audit asked what protects the sign-in endpoint from being called ten
thousand times, and the answer was nothing — not in the endpoint, not in `mw`,
not in the docs. The assumption was that this had been dropped in the port.
It had not: hushkey has no framework-level limiter either. Its 82 `defineApi`
files declare `caching: { ttl }` and roles and nothing about a rate; the only
limit in the repository is hand-written in `request-data-export.api.ts`, a
30-day cooldown compared against a column and thrown as `HttpError(429)`. The
mobile client maps 429 to "Too many sign-in attempts. Please try again in a few
minutes" — a message for a status the server never sends.

So it is a gap in both, and worth building once at the layer that can:

**A token bucket, not a window counter.** A counter that resets on a boundary
lets 2x the rate through in the seconds either side of it, so "60 per minute"
enforces 120 and the number in the config is not the number in effect. A bucket
refills continuously; `Burst` is the only burst there is.

**Keyed by the registered pattern and, by default, the IP.** Two mistakes were
available here and both are silent. Keying by `r.URL.Path` gives `/orders/1` and
`/orders/2` separate buckets, and the caller escapes the limit by counting.
Keying anonymous callers by identity gives every one of them the same bucket,
and then one attacker locks out every visitor on the sign-in form — which is the
endpoint the feature exists for, and the one place nobody has an identity yet.
So `Identity` names the caller when it can and `mw.ClientIP` does when it
cannot, and `TrustProxy` stays off by default because a limit keyed by a header
the caller writes is not a limit.

**Before `Authorize`, outside `Cache`.** The flood arrives with no session:
checking the limit first makes it cost a bucket lookup instead of a session
lookup and a query. And a cached response still costs bandwidth, so a hit still
spends a token. The refusal is the ordinary error envelope with a correlation
id, which is what makes "somebody is being throttled" visible to `OnError`
rather than a status the application never hears about.

`cache.Store` looked like the place to keep the counts and cannot be: `Get` then
`Set` is not an increment, so two concurrent requests both read 4 and both write
5, and the LRU may drop the counter that is doing the limiting — the same hazard
§16 found with a version counter kept in the store it guards. `mw.Limiter` is
its own one-method interface (`Take(ctx, key, Rate) Decision`) because the whole
reason to put this in Redis is that `INCR` is atomic, and an interface split into
a read and a write cannot be.

The in-process store is a bounded LRU: 20000 buckets, **measured at 3.4 MB**
(178 bytes a bucket plus the key). Plain LRU eviction turned out to be an
attack — a flood under invented keys evicts the bucket that is refusing you,
and refusing traffic is exactly when the table is full — so eviction scans the
oldest eight and prefers one that is *not* currently refusing. When all eight
are, the oldest goes anyway, which is honest about what a single process can
promise: three replicas allow three times the rate until `Store` points at
something shared.

There is no framework-wide default rate. A number nobody chose, applied to every
endpoint, is either too low for the dashboard's polling or too high to matter.

### An endpoint that could not answer robots.txt

The same shape of gap, found the same way. §13 wrote down "it is also JSON-only.
An endpoint speaking protobuf, serving a file, or streaming is an ordinary
`http.Handler` on the mux" — which sounds like a boundary and is really a hole,
because the documents at fixed URLs are not exotic. `robots.txt`, `sitemap.xml`,
`.well-known/security.txt` and `manifest.json` are on every site, and hushkey
has all four as ordinary `defineApi` files under `apis/public/`, returning
`new Response(txt, {headers: {'Content-Type': 'text/plain'}})`.

`Spec.Path` could already put an endpoint at `/robots.txt` — it is in the
`fsapis` package comment, next to `/healthz`. What could not happen was the
body: `write` set `Content-Type: application/json` on every response, and
`Request.Header()`'s own doc said so. A crawler handed `application/json`
ignores the file.

So factory wrote them as three loose packages — `server/crawler`, `server/meta`,
`server/admin` — each with a comment explaining that the framework left it no
choice, and each outside the tree its own `factory check` enforces tests and
README entries over. The framework's boundary had pushed four documents out of
the one place that checks anything.

The fix is howl (TS)'s `ctx.text` / `ctx.html` / `ctx.sse` / `ctx.stream` /
`ctx.redirect`, as **response types** rather than context methods. That is
forced by the shape here and is the better half of the trade: `Spec`'s `R` is
what the OpenAPI document and the generated client are built from, so
`Spec[…, api.Raw]` puts "this endpoint answers bytes, not JSON" in the one place
both of them read. A handler writing to a `ResponseWriter` instead would be
invisible to both, and would also be able to write half a response and then
return an error with nowhere to go — the thing §13 kept the writer away for.

`api.Responder` is one method, `Respond(w, r)`, and the four implementations are
`Raw`, `Redirect`, `Stream` and `SSE`. Three things fell out of writing them:

- **An error is still the JSON envelope.** Answering `text/plain` on success is
  not opting out of the correlation id. `write` dispatches to `Respond`; `fail`
  is untouched.
- **`Cache` on a stream panics at `Define`.** `mw.Cache` stores a response by
  buffering it whole, which for a stream means holding it open until it ends and
  then serving the recording to everyone. A startup panic beats a hung request.
- **The SSE writer already existed**, in `app.SSE`, for the dev server's reload
  channel. Two copies of a format whose failure mode is *half an event
  delivered* is not a duplication worth keeping, so it moved to `core/sse` —
  `Event`/`Frame` in one file, `Open`/`Stream` in another. `core/app` aliases
  both. `core/api` cannot: its shared half is compiled into wasm and
  `core/sse`'s stream half names `net/http`, which is 2.05 MB gzipped there. So
  `api.Event` is declared again, field for field, and `respond.go` converts with
  `sse.Event(e)` — a conversion the compiler rejects the moment the two stop
  matching, which is the guarantee the alias would have given.

What stays an ordinary handler: protobuf, and serving a directory of files.
Those have no fixed URL a route table wants to know about.

## The document cache, audited

`db.Cache` had the shape right — an LRU behind a `cache.Store`, version-prefixed
keys, invalidation on every write, and the conformance suite run a second time
with it on so a stale read fails a test. Reading it against what the reads
actually do turned up six gaps. None of them were wrong answers; each was a cost
or a silence.

### Count was the only read that never asked

`Get` and `Find` consulted the cache; `Count` went to the backend on every call.
A paginated list is a `Find` and a `Count`, so the page with the cached rows
still paid for a query — for the one number on it that changes least. It is now
cached under its own `count:` kind, gated by `SkipFind` (a count is a find that
returns a number), with `Limit`, `Skip`, `Sort` and `Project` left out of the
digest: they do not change a count, so page 4's total is page 1's entry. The
conformance suite's `Count` case creates three documents and then counts, which
means the two cached runs were already checking that a write retires it.

### A cache that did not protect the thing it exists for

The cache stopped repeat reads and did nothing about the burst that fills a cold
key: 20 concurrent `Get`s on a key that had just been evicted were 20 identical
queries, all of them writing the same entry. `db/flight.go` is 72 lines of
single-flight, half of them explaining the ownership — the leader queries under its own deadline, everyone who arrives
while it runs waits on the result, and a follower whose own context ends first
answers with that rather than cancelling the leader, whose result the next reader
still wants cached. `TestConcurrentMissesShareOneQuery` is 20 readers and one
query; it reports 20 when the flight is taken out.

Only cached services coalesce. A caller who asked for no cache did not ask to be
queued behind another caller's deadline, which is what sharing a query is.

### MaxSize counted entries, and an entry could be a table

`mw.Cache` caps a stored response at 8 MiB. The document cache capped the number
of entries and not their size, so one `Find` with no `Limit` on a table that grew
was one entry holding a table — and 999 more slots to do it again.
`MaxEntryBytes` defaults to the same 8 MiB. An oversize result is still returned;
a cap that dropped the answer would be a correctness bug, where a cap that drops
the entry is a slower next read.

### The version that was two different numbers

A failed `Version` read fell back to the in-process counter. Those number
differently — a shared version counts every replica's writes, a local one counts
this process's — so a read during an adapter outage built a key at, say, `v0` and
found whatever an *earlier* outage had left there. Both counters are now always
in the key (`v<shared>.<local>`), and an unreadable shared version means the read
runs uncached rather than guessing: `CacheStats().Bypassed` counts it, logged at
debug, because a warn per cached read is one line per query for as long as the
adapter is down. A failed `Bump` stays a warn — the write has happened, and the
local counter only fixes this replica.

### Nothing implemented Versioner, so nothing tested it

`db.Versioner` was the documented answer for replicas and the tree contained no
implementation, which means the read side, the write side and the failure path
had never run. The test double is 32 lines (`db/memdb/cache_test.go`), and the
conformance suite now runs a third time over it: 25 cases, uncached, then on the
local counter, then on a shared version. It also pinned the hazard that was only
ever a code comment — two services over one collection sharing a plain adapter
serve each other stale documents, because each owns its local counter. The test
asserts the stale read, so the limit stays deliberate.

A `Store`-backed versioner looked shippable and is not: `cache.Store.Set` takes a
TTL and the LRU treats `0` as already expired, so a counter kept in the store it
guards can be evicted, reset to a lower number, and make a whole window of
retired entries reachable again. A version counter needs storage the cache
cannot drop.

### No way to tell a working cache from a silent one

`mw.Cache` says `X-Howl-Cache: hit`. A document read has no response to put that
on, so a TTL shorter than the gap between reads, or a write on every request,
looked exactly like a cache doing its job. `CacheStats()` is four counters —
hits, misses, bypassed, too-large — each one a decision the cache makes and
nothing else could reveal.

## Observability: one seam, one module

The question was where the OpenTelemetry SDK could live in a framework whose
`go.mod` has one dependency on purpose. The answer was already in the repo,
used three times: a nested module. `otel/` has its own `go.mod` and the SDK;
`core/` has `core/observe`, three methods and no imports, called at the places
a request already passes through — `App.render`, the endpoint pipeline,
`mw.Cache`, `mw.RateLimit`, every `db.Service` operation. The no-op default is
what a program that never imports `otel/` runs.

Most of the integration needed no seam at all, which is the payoff of refusing
a framework handler type: `otelhttp.NewHandler` is `func(http.Handler)
http.Handler`, which is `mw.Middleware`, so the request span is the ecosystem's
own instrumentation dropped into `Use`. What did need the seam is the part the
ecosystem cannot see — where the route becomes known (after the mux, inside the
render), where an endpoint fails (decode, validate, authorize or the handler),
and what a document read cost.

Two choices worth writing down. **Metrics come from the spans.** A span the
framework opens says what it is in `howl.kind`; the tracer records the
histogram for that kind when the span ends. One set of hooks, and a trace and a
metric cannot disagree. **The module speaks `http/protobuf` only.** The
contrib `autoexport` package would honour every `OTEL_*_EXPORTER` variable, and
pulls in gRPC, the Prometheus bridge and three stdout exporters to do it. A
deployment asking for `grpc` gets an error at `Setup` instead of a process that
believes it is exporting — the one failure an observability library must not
have.

One gap the first cut had, found by asking whether anything but GET was
covered. Endpoints were fine — a `POST` endpoint is a `Route` like any other —
but a handler registered on the mux by hand had no route to be named after,
because neither `App.render` nor the endpoint pipeline runs for it. In a
server-first application that is *the write path*: every form post traced as a
bare `POST`, all of them one series. `otel.Routes` wraps the mux and reads
`Request.Pattern` after it has matched. It works only directly around the mux:
`ServeMux` sets that field in place on the request it was handed, so any
middleware that clones — `mw.RequestID` — hides it from everything outside.
Verified both ways in `otel/otel_test.go`.

The same question turned up the 404 render setting `http.route` to the empty
string, which renamed the request span to a bare method. The catch-all is
reached by any method and any path; it is now named `howl.render 404` and
leaves `http.route` to the mux pattern that matched.

### What a document operation reports

The first cut span was the operation, its collection and its duration, which
answers "was it the database" and nothing after that. Eight things were
missing, and each of them was a question somebody would ask at 3am.

The backend call is now a span inside the operation, so the difference between
the two is the service's own cost — validating, building keys, unmarshalling,
waiting. A patch records how many attempts its optimistic lock took, and
reaching three is `ErrConflict` about to happen. `One` has its own span above
the `Find` it delegates to, because "not found" is `One`'s answer. A read that
waited on another caller's identical query is marked `howl.db.coalesced`:
before that it was a 40 ms span with nothing under it, which reads as a slow
database rather than as the queue protecting it. A set-wide write says whether
the backend did it in one statement or the service walked the rows. An
operation inside a transaction says so, because that is why its cache did
nothing.

Two of the eight were about shape rather than coverage. Cache lookups were one
span event each, so `GetMany` of fifty ids produced fifty events; they are
counted on the operation and set once as `howl.cache.hits` / `howl.cache.misses`,
which the tracer turns into the counter at `End` — one operation, one line in
the trace, and the metric still counts documents. And `CacheStats`'s other two
counters, `Bypassed` and `TooLarge`, are outcomes with no operation to hang
them on: `otel.WatchCache` reads them at collection time. A rising `Bypassed`
is a broken `Versioner` and looks exactly like a cold cache from anywhere else.

The rule held throughout for metrics: counts and ids are attributes, never
labels — a time series per document id is how a metrics backend dies.

### Recording the query without recording the people

The first cut refused to record the filter at all, on the grounds that a
`Where` clause is user data. That is true and it is also useless: a
`DeleteWhere` that hit forty thousand rows is unreadable without knowing what
it matched, and the id — the one value that finds the document again — was
being thrown away with the names and the search terms.

So the filter is recorded, through a redactor with one structural idea: the
shape is schema and the values are data. Field names, operators and the size of
an `in` clause are always kept; values are kept only when they cannot be
personal — numbers, booleans, null, and strings that are identifiers (UUID,
ULID, hex digest, digits). A name renders as `"?"`, an id renders as itself.

Two rules hold in every mode, including the `Full` one meant for a development
machine. A sensitive field name — `password`, `api_key`, `email`, `phone`,
`dob`, `card` — redacts its whole subtree, matched by word so that `keyword`
and `monkey` are ordinary. And anything shaped like an email address is
unrecordable wherever it appears: under an innocent field name, nested in an
`$or`, inside an array, in key position. That one is a value-level rule rather
than a field-level one precisely because it has to survive a schema nobody
looked at. The test asserts it at every depth in both modes.

Two smaller decisions fell out. Sort and projection fields go in key position
(`{"created":-1}`) rather than as strings, because a key is schema and a string
is data — written as `["-created"]` the redactor would have turned them into
`["?"]`. And an RFC 3339 date-time is an identifier while a bare date is not:
`1985-03-12` is how a date of birth is written, `2026-01-02T03:04:05Z` is not
how anybody writes one by hand, and a range query that reads `{"$lt":"?"}` does
not answer the question anyone opens it to ask. A DOB stored as a `time.Time`
marshals to the second form, so the field name is what stops that one.

Which is where the deny list turned out to be half a list. It split field names
on punctuation only, so `user_email` was sensitive and `userEmail` was
ordinary — and camelCase is how a JSON document usually spells it. That was a
live leak in Safe, not only in Full: `phoneNumber` holding `61400000000` is a
string of digits, digits are how an id looks, and the field name was the only
thing that could have stopped it. Words now break on case changes as well as
punctuation, acronyms included (`APIKey` → `api`, `key`).

Cost: nothing is rendered unless a tracer is installed, and the guard is
checked before the value is even assembled — `db.Find` untraced is
byte-identical to `Trace: observe.Off`, 16.1 µs and 50 allocations on the
in-memory backend. With a tracer it is 27.2 µs, of which the render is 2.3 µs
and 22 allocations; the JSON string escaping is done by hand for the ASCII case
because `json.Marshal` per value was two allocations each on a filter that may
have dozens.

### The browser's half of a trace, without a browser SDK

`@opentelemetry/sdk-trace-web` is a Node build step and about 40 kB of runtime
for what, in `app.js`, is three fetch call sites and one event. So the browser
mints the trace itself — sixteen random bytes and eight from
`crypto.getRandomValues` — puts it in a `traceparent` header, and the server's
propagator joins it. That part is free.

Reporting the other half is where the design decision was. A navigation the
browser rendered itself never contacts the server: the framework's fastest path
is the one with no evidence for it. So `app.js` batches rows and beacons them to
an endpoint the otel module serves.

The trick is that the endpoint creates the navigation span with the **browser's**
span id rather than a generated one. Without it the request the server already
recorded — which arrived parented to that id — would hang off a span that never
exists, and a trace would hold both halves of a navigation showing neither
inside the other. The SDK does not let a caller set a span id, but it does take
an `IDGenerator`, and a generator reads the context: one that answers with the
id on the context and delegates otherwise gives exact parentage with no fork and
no reflection. It is consulted for every span in the process; only the rows from
the beacon carry the key.

Two smaller things. The timings are placed by their duration ending now, because
the browser's clock is not ours and a span starting in the future is worse than
one a batch interval late. And nothing reports unless `Config.Telemetry` is set
— published in the `howl-client` JSON, the same shape the dev client's `live`
endpoint uses, so a production build without it runs none of the code.

### Method is a type

`Spec.Method` was a `string`. `ServeMux` accepts `PURGE /orders` as a pattern
quite happily and then never matches it, so a method the framework does not know
was a route that silently never ran — the same failure class as the
`logs/index.post.api.go` bug above, which is how this one was recognised.

It is now a named string type with seven constants and a `Valid` check that
panics at `Register`. Named rather than an integer enum because an untyped
constant still assigns: every existing `Method: "POST"` and every generated
`api.At("POST", …)` compiled unchanged, which is what made it a ten-minute
change rather than a migration. It lives in its own file with no build
constraint and the constants written as literals rather than `http.MethodGet`:
the generated client speaks the same vocabulary and compiles for wasm, where
importing `net/http` would cost 2.05 MB gzipped. The generator now emits
`api.At(api.POST, …)`, and `fsapis` learned to recognise `Method: api.POST` —
missing that spelling would have been quiet, since `At` overrides the spec with
whatever the generator found.

The seam's cost with the no-op tracer installed (the default), measured on
`core/app`'s benchmarks before and after: `BenchmarkPageSimple` 1697 → 1885
ns/op and 31 → 34 allocs/op — **+190 ns and three allocations per render**, all
three from boxing an attribute value into `any` (the route string, the byte
count, the span name's concatenation). That is 11% of a 1.7 µs synthetic
render of one paragraph, 1% of `BenchmarkPageComplex` (22.0 → 22.3 µs) and
under 1% of the 90 µs loopback request. Worth knowing where it is; not worth
an `Enabled()` branch in every call site yet.

## The dev server that filled a disk

A machine stopped working because its disk was full, and the space was in Go's
build cache. Nothing in howl-go writes there. `howl dev` just runs `go build`,
twice, on every save.

Go's cache keeps every archive it has produced and trims one only after five
days unused. Measured on `examples/toy_app` with a cache of its own: 282 MB
after the first build, then **+7.7 MB for every saved page**, exactly, six saves
running. 6.7 MB of each was one file — the archive of the package that
`//go:embed`s `client/public`. That directory holds `views.wasm`; the save
rebuilt `views.wasm`; so the package's inputs changed and Go archived all of
`client/public` again, every time, to serve from a binary that in dev reads
static files off the disk and never opens the embedded copy. The other megabyte
is the page, the route table and `main`, twice over for two architectures.

An application that embeds `client/public` from `package main` has it worse,
because `main` is downstream of everything: there it is every save of any file,
not only the ones that reach the browser, and one such app here carries 15 MB
of assets. A few hundred saves a day, five days of them retained, on however
many projects — the arithmetic reaches a laptop's free space without help.

### What was not done

**`go clean -cache` on a timer, or on exit.** It is the user's cache, with every
other Go project on the machine in it, and the next build of each would start
from nothing.

**Trimming Go's cache harder than Go does.** Same objection, slower.

**A cache in each project's `.howl/`.** Honest and easy to delete, but the
standard library compiled for the host and for wasm is 280 MB of it, and a
checkout per branch is an ordinary way to work. Ten worktrees would be 2.8 GB
of the same archives, and ten ten-second first builds.

**Only dropping the embed from the dev build.** It removes most of the growth
and none of the mechanism: the page's own archives still accumulate for five
days, and it only works in applications that adopt it. It was done as well —
below — but it could not be the fix.

### One cache, owned, with a ceiling

`howl dev` now sets `GOCACHE` for every command it runs to a cache of its own,
one per machine, and collects it when it passes `-cache-max` (2 GB).

Collecting means knowing what is live, and Go's cache has no index to ask. It
has something better. Go refreshes an entry's mtime whenever a build uses it,
unless the mtime is already under an hour old — that is how its own trim knows
what five days unused means. So the collector ages every entry by two hours,
lets the next rebuild run, and deletes whatever is still old afterwards. A mark
and sweep where the mark is Go's. The collector never reads an entry and knows
nothing about the format except the `-a` and `-d` suffixes Go's trim goes by.

The rebuild alone is not proof enough. Go skips a target that is already up to
date without consulting its dependencies, so a server-only edit leaves
`views.wasm` alone and the entire wasm standard library unproven. The sweep
therefore asks outright — `go list -export -deps`, for the host and for wasm —
which must look up every archive to report where it is. 0.4 s, after the
browser has already reloaded.

Measured, real dev server, limit set to 300 MB to make it happen: the cache
climbed 289 → 328 MB over six saves, the seventh collected it to 278, and the
rebuilds either side took 1075 ms and 976 ms against a usual 980. A rebuild of
the unchanged tree straight after a sweep added zero bytes.

### Three things the first version got wrong

**Two dev servers deleted each other's packages.** From one server's side the
other's archives are garbage. Each now writes a heartbeat file beside the cache
and the collector runs `go list` in every live session's root, not only its
own. A heartbeat rather than a pid: a pid cannot be checked portably, and a file
left by a crash has to stop counting by itself.

**Then two collected at once.** With both over the limit, the second server's
mark landed between the first one's proof and its sweep, re-aged what had just
been proven, and the first was about to delete everything live. It did not,
because of the check below, but it stood down for good — a false alarm. A
collection is now one build long and behind a lock file; a failed build abandons
its collection rather than hold that lock until someone fixes a syntax error.

**The assumption is Go's, not ours.** If a release stops refreshing mtimes,
every entry looks unused and each sweep empties the cache. So before deleting
anything the sweep checks the files `go list` just named: if one still carries
the aged time, the mtimes mean nothing and nothing is deleted. Three of those in
a row and the collector stops, leaving the cache to Go's five-day trim — which
is where things stood before, and no worse. `TestCollectAgainstTheRealToolchain`
builds a real module to catch the same thing in CI rather than on a laptop.

### The loop that was found on the way

Testing two servers meant running the docs site beside the example, and the
docs site rebuilt 55 times in 45 seconds from one edit and did not stop. Its
`-pre` step writes thirteen `.templ` files; the watcher saw thirteen changes;
the rebuild ran the step. Every generated file the watcher ignores is ignored
by name, and a `-pre` step can write any name it likes.

The tree is now scanned again when `-pre` returns and the watcher resumes from
that scan. Anything the step wrote is input to the build that ran it. So is a
save that lands while it runs, because every later step reads the tree after
the scan — and a save after that is still a change, which a blanket "ignore
whatever moved during the build" would have swallowed.

### The embed leaves the dev build

The ceiling bounds the damage; it does not explain why a one-line edit to a page
wrote 6.7 MB. The dev server serves `/static/` from `HOWL_PUBLIC_DIR`. The copy
of `client/public` that `//go:embed` compiles into the binary is never opened
there, and it was the most expensive thing in the build.

It is gone from the dev build, by the only means Go has for leaving a file out:
a build tag. `howl dev` builds with `-tags howldev`. The embed lives in
`client/assets.go` behind `//go:build !howldev`, and `client/assets_dev.go` is
its twin:

```go
func Public() fs.FS { return os.DirFS(os.Getenv("HOWL_PUBLIC_DIR")) }
```

Same dev server, same app, eight page saves each way:

| | embedded | the pair |
|---|---|---|
| build cache per save | 7.68 MB | 1.25 MB |
| the dev binary | 17.4 MB | 10.7 MB |
| rebuild, median | 1037 ms | 1018 ms |

A sixth of the disk. The link was expected to get faster and did not, not
measurably: copying 6.7 MB into a binary is not what a rebuild spends its
second on.

**A convention, not a trick.** `go build -overlay` could have stripped the
directive from whatever file an application happened to put it in, with nobody
adopting anything. It would also have left the variable an empty `embed.FS` in
dev and nowhere else, which is the kind of difference this framework exists to
not have: converting the docs site turned one up immediately, a handler serving
`/llms.txt` straight out of the embedded FS, which under an overlay would have
been a 404 in development only. With the twin, `client.Public()` is the
embedded copy in a release and the live directory under the dev server, and
that handler did not need to know. So the framework says where the embed goes —
it already did, for the desktop shell, which is why the file is called
`client/assets.go` — and the scaffold writes both halves, because the half
nobody would write unprompted is a second file behind a tag only one command
sets.

**`howl check` reports the ones that have not moved.** `embed-in-dev`, a
warning on the directive's own line: an application is correct either way, and
only its disk pays. The three in this repository moved; two of them embedded
from `main.go`.

**The tag has to be everywhere the dev build is.** Three places, and each was a
bug first or would have been:

- `-tags` on the command line replaces the one in `GOFLAGS`; it does not add to
  it. An application built with a tag of its own would have lost it under the
  dev server only. `devTags` merges them, and its test caught the first
  version dropping the single-dash spelling.
- The cache collector proves what is live with `go list`. Without the tag it
  proves the archives of a build nobody runs, and sweeps the ones in use.
- The twin is in no other build, so nothing notices when it stops compiling.
  `howl check` now builds the tree a second time with the tag.
## Go 1.27, and what the `go` line is for

`go.mod` said `go 1.25.0`. That line is a floor, not a pin: a machine with Go
1.27 installed already built everything here with 1.27, and the payload figures
in the README (8.3 MB raw, 2.27 MB gzipped) were measured that way. But a
machine with an older Go downloads exactly the floor, and CI reads its version
from the same line — so the tests ran on 1.25.0, and so did every build on a
laptop that had not been upgraded. The floor was the version in use wherever
nobody had chosen one.

It is now `go 1.27.0` with `toolchain go1.27.4`, in all eight modules. An
application that upgrades howl-go has its own floor raised with it, and the
toolchain fetched if it is missing; the one place that does not happen by
itself is an environment with `GOTOOLCHAIN=local` — the official Docker images
set it — where the image has to be 1.27.

What it buys, `core/app`'s benchmarks, 1.25.0 against 1.27.4, six interleaved
runs on an M1 Pro:

| | 1.25.0 | 1.27.4 | |
|---|---|---|---|
| `PageSimple` | 1.27 µs | 1.13 µs | −10.8% |
| `RouteTable/routes=128` | 2.74 µs | 2.44 µs | −11.0% |
| `Context` | 1.55 µs | 1.39 µs | −10.2% |
| `Static` | 1.46 µs | 1.36 µs | −7.3% |
| `PageComplex` | 15.4 µs | 15.2 µs | −1.4% |
| `MiddlewareChain/compress` | 81.7 µs | 50.4 µs | **−38.3%** |
| `Loopback/simple` | 58.7 µs | 58.9 µs | no difference |
| geomean, all nineteen | | | −8.1% |

Allocations per operation are identical everywhere except the loopback pair,
which gained two. The compress figure is `compress/flate`, which the 1.27
notes say got faster and which is most of what that middleware does. The ten
percent on small requests was not broken down further; the notes credit a new
collector in 1.26 and size-specialised allocation in 1.27. A real request over
a socket is dominated by the socket, and does not move.

What it costs is in the browser, and it is not small:

| `views.wasm`, toy_app | raw | gzipped |
|---|---|---|
| Go 1.25.0 | 6.68 MB | 1.83 MB |
| Go 1.26.11 | 7.33 MB | 1.98 MB |
| Go 1.27.4 | 8.34 MB | 2.25 MB |
| Go 1.27.4, `GOEXPERIMENT=nojsonv2` | 7.40 MB | 2.00 MB |

A quarter of a megabyte of that is `encoding/json` being backed by its v2
implementation as of 1.27. The opt-out works today and is announced as
temporary, so it is not set anywhere: a build flag that will stop existing is
not a way to hold a number. The server binary grew from 19.1 to 20.4 MB.
Builds are not faster — a cold build 4.8 s then and 4.9 s now, a one-page
rebuild 97 ms then and 105 ms now.

One behaviour changed underneath, and it arrives with the toolchain whatever
the `go` line says: since 1.26 `ServeMux` redirects `/static` to `/static/`
with a 307, where it used to send a 301. `RedirectTrailingSlash` is the
framework's own redirect and still answers 301. Go 1.27 also requires macOS 13.
## Brotli, without a compression library in the server

The wasm binary went out gzipped: 2.27 MB of an 8.34 MB file. The same bytes
through Brotli at quality 11 are 1.66 MB — 27% less to download, for every
visitor to a `.client` route, from a format every browser has accepted for
years. It was not being used because of two facts that looked like one
obstacle.

Go's standard library has no Brotli encoder, and the framework's `go.mod` has
one dependency on purpose. And quality 11 takes 16.5 seconds on that file in
pure Go, where gzip takes 0.6 — so even with an encoder, the place gzip is made,
at startup, is the wrong place.

Both point the same way: make it at build time. `core/cmd/precompress` writes a
copy beside each static file worth one, and the static handler serves it when
asked for `br`. The library is a dependency of the tool, as goldmark is of
`mddocs`; the server imports nothing new and does no work it was not doing.

| `views.wasm`, 8.34 MB | size | time |
|---|---|---|
| gzip, best (what was served) | 2.27 MB | 0.6 s |
| Brotli quality 9 | 1.88 MB | 0.8 s |
| Brotli quality 10 | 1.69 MB | 10.0 s |
| Brotli quality 11 | 1.66 MB | 16.5 s |

Eleven is the default because the step runs once per changed file and the
result is downloaded by everybody; `-quality` is there for a build that would
rather have the fifteen seconds. A 16 MB window, so the second half of the
binary could refer back to the first, was tried and bought nothing: 1.657 MB
against 1.656.

**The copy is trusted because of its name.** The server cannot decode Brotli, so
it cannot check a copy against its source — and the obvious layout,
`views.wasm.br` beside `views.wasm`, turns a skipped build step into yesterday's
binary served to every browser, with a fresh ETag on it. So the copy is
`views.wasm.9f8c2a1b3c4d5e6f.br`: sixteen hex characters of the SHA-256 of the
bytes it was made from, which is the hash the handler already takes for the
ETag. The handler looks for that one name. A stale copy is not wrong, it is
simply never found, and the response falls back to gzip; the next run of the
tool deletes it. The contract between the two is a file name and nothing else,
across two packages and a build step, so `TestTheHandlerServesWhatTheToolWrote`
runs the real tool and the real handler and decodes what comes out.

**Two things in the handler changed on the way.** `Vary: Accept-Encoding` was
sent only on the gzipped response; the uncompressed one is as much a
representation as the others and is the one a shared cache would otherwise hand
to everybody, so it carries it too. And `Accept-Encoding: gzip;q=0.8` was read
as a refusal, because the check looked for the text `q=0`: only zero refuses.

Browsers ask for `br` only over HTTPS. A plain-HTTP origin that is not
`localhost` still gets gzip, as does `howl dev`, which never looks.
## The browser's table

`.client` gated rendering and never bundling. The wasm build imported the one
generated table, the table named every page, and a linker cannot drop what a
table names — so `views.wasm` carried the markup of every route in the
application, including the ones it would never be asked to draw. The open
question said so, and declined to act: one binary is what makes a client route
instant once loaded, and splitting it is a download per route group.

Those were two different things. Splitting the `.client` routes between
binaries is a trade. Leaving out the routes that are not `.client` is not: the
browser asks the server for those on every navigation, the renderer returns
`""` for them before it looks at anything else, and their `Page` was linked and
never called.

An application of 44 routes made the case. None of them `.client`; two with a
`Mount`, for a store. It shipped 15.17 MB of wasm, 3.43 MB gzipped, to run two
lifecycle hooks — 4.4 MB of that code was its own pages and the components
under them. "Revisit if the binary outgrows the routes that need it" had
happened without anyone revisiting.

`fsroutes` now writes two files. `fsroutes_gen.go` is the table as it was,
constrained to every build but the browser's. `fsroutes_wasm_gen.go` is the
browser's: the same routes in the same order with the same metadata, and
`Page`, `Head` and `Layouts` only where `Client` is true.

| `views.wasm` | before | after |
|---|---|---|
| that application, 44 routes, none `.client` | 15.17 MB, 3.43 MB gzipped | 8.89 MB, 2.36 MB gzipped |
| `examples/toy_app`, 9 routes, 3 `.client` | 8.34 MB, 2.25 MB gzipped | 8.22 MB, 2.22 MB gzipped |

The example barely moves because its plain pages are small and it has few of
them, which is why this was easy to leave alone for so long.

**The routes all stay.** Only their markup goes. The client lists them, a layout
draws its tab bar from `router.Children`, and `Lookup` has to find a route to
know the server should be asked; a table without the plain routes would have
broken all three, and broken them only in the browser.

**A `Mount` keeps its hook and loses its page.** A route with a lifecycle hook
and no `.client` is rendered by the server like any other plain route. Its
`Mount` repaints with components it imports for itself — `ui.ItemList`, not its
own `Page` — so the hook stays in the table and the page does not.

**`Component()` on a route with no markup is an error, not a nil call.** The
contract was always that a renderer checks `rt.Client` first; every renderer in
this repository does. One that does not used to render a plain route locally,
from whatever payload it had been handed. Now it would call a nil `Page`,
and a panic inside a `js.FuncOf` callback ends the wasm instance and every
`Mount` running in it. So `Component()` returns a component whose `Render`
fails with the route's name instead.

Nothing for an application to adopt: the next run of the generator writes both
files, and `howl dev` runs it on every save.

## Public pages, audited

The question was whether the pages people arrive at — home, landing, about — can
be held to a high Lighthouse score while a dashboard is left alone. Every page of
both example applications was run through Lighthouse 13.9 before anything was
changed. Performance was already 98 to 100. The points were being lost elsewhere:

| audit | why | cost |
|---|---|---|
| errors in console | no icon declared, so `/favicon.ico` was a 404 on every page | best practices 96 |
| meta description | missing on the docs index and all of the toy app | SEO 90 |
| list, heading order | `<a>` straight inside `<ol>`; card titles an `<h3>` under the `<h1>` | accessibility 92–98 |

So a score on an example page says little about a real one. A page was built with
what marketing pages have, one addition at a time: Google Fonts by `<link>` took
first paint from 0.9 s to 1.6 s, a 150 ms tag in the head to 2.0 s, an unsized hero
shifted the layout by 0.108, and the three together scored 87. None of that is the
framework's to fix, but it can be the framework's to notice, which is what the
`public-*` rules are.

### The stylesheet is the part the framework owns

A linked stylesheet is a round trip before the first paint. Real applications built
on this ship 340 to 640 kB of Tailwind for every page, because one sheet serves the
dashboard and the home page both.

| first paint | linked | in the document | small sheet in, the rest after |
|---|---|---|---|
| 12 kB gzipped | 0.8 s | 0.6 s | |
| 45 kB | 1.1 s | 1.0 s | 0.6 s |
| 83 kB | 1.2 s | | 0.6 s |

Inlining everything is the obvious feature and the middle row is why it is not the
one here: past the first congestion window the bytes cost what the request did. So
there is a ceiling, and above it the author says which rules the first paint needs,
in a file name — `app.public.css` — because extracting them automatically needs a
browser in the build.

**The mark is a directive, not a modifier.** `.client` changes which binary renders a
file; this changes nothing about the route, only what is expected of it, which is the
company `//howl:cache` keeps. It is not inferred either. "No sign-in in front of it"
is knowledge the framework does not have.

**The shell does not branch.** `router.Styles` is called the same way for every page
and a resolver in ctx, installed for public routes only, decides. A shell with an
`if` in it would be the first component that knows how it is being rendered.

**A refused `<style>` is worse than a slow one.** Under a Content-Security-Policy
without a nonce for styles the page would have no CSS at all, and only in production,
because `howl dev` never inlines. So the policy already on the response is read, and
anything it would refuse stays a link. The late sheet is switched on by `app.js`
rather than the usual inline `onload` for the same reason.

### What the audit turned up on the way

**`-static` wrote half a site.** Pages name `/static/app.153fe9ee.css`; nothing wrote
it, under that name or any other, so an exported site had no styles and no script.
It has both now, and that uncovered the next one: with `app.js` running, a click asks a
file server for a fragment, is given a whole document, and swapped it into `#outlet` —
a header inside a header. A response that starts with a doctype is loaded instead.
(Since then the page is taken out of it: see *A click on an exported site*, below.)

**`app.js` was twice the size its documentation said**, 17.4 kB gzipped against the 8 kB
it was when that was written, and the difference was comments. They are blanked as the
file is served, 7.9 kB, a line at a time and keeping the line count, so a stack trace
still points into the source. No minifier: names and indentation were the small part.

### What was not done

- **`Cache-Control` for a CDN.** A public page is still `private, no-cache`, so an edge
  will not hold it, and for a distant visitor that is the largest cost left. Doing it
  needs a promise about cookies and `Vary: X-Partial` that the directive does not make.
- **Image resizing.** The standard library cannot write WebP or AVIF.
- **A CI gate.** The target exists; blocked time on a shared runner is noisy enough that
  the floor needs watching there before it is allowed to fail a build.

## Jobs: hound, ported

`core/jobs` is hound — the TypeScript job queue this framework's author already
runs — in Go, inside the main module. The brief had one hard line in it: the
Redis round trips took a long time to get fast and solid, so they do not
change. Everything else followed from taking that literally.

### The storage is the specification

The key layout, the claim script and every command sequence are hound's,
unchanged: the same pipelines, in the same order, with the same commands in
them. That is a stronger claim than "it behaves the same", and it is held by a
test rather than by care. The Redis client has an unexported `trace` hook that
sees each write as a list of commands; `redis_test.go` runs the engine against
a RESP server and asserts the sequences by name:

| operation | round trips |
|---|---|
| emit | 2 — `[SET, ZADD idx, ZADD registry¹]`, then `[ZADD q]` |
| emit a batch | 1 per 200 jobs — one `MULTI … EXEC` |
| a poll that finds nothing | 1 — `EVAL` |
| claim → run → complete | 6 for the first job of a poll, 4 for each further one |
| a retry | 3 after the failure is recorded |
| a Reaper sweep reclaiming one job | 9, six of them the per-queue index trim and scan |

¹ once per process per queue.

A change that adds a command, splits a pipeline or reorders two writes fails
there. The quirks went across with the sequences — the processor and the Hound
each keep their own "queues I have registered" set, so a retry re-registers a
queue the emit already registered; several early-return paths ack twice. They
are a `ZADD` and a `ZREM` that hound sends, so this sends them.

### A Redis client, written here

The framework's `go.mod` has one dependency, and three nested modules exist to
keep it that way. A fourth for jobs was the obvious move and the brief ruled it
out: baked in, not a separate option. So `jobs.NewRedis` is a client written
against the standard library — RESP2, one connection, the dozen commands the
engine uses, 750 lines.

One property of it is load-bearing. ioredis writes every caller's command to
one socket and matches replies by order, so ten handlers finishing at once are
ten requests in flight, not ten waiting for a connection. The Go client does
the same: a mutex orders the writes, a FIFO of pending calls orders the
replies, one goroutine reads. A pool would have been the idiomatic Go answer
and would have changed what a "round trip" costs under concurrency, which is
the thing that was not to change. Everything it does not do — cluster,
sentinel, RESP3 — is behind `jobs.Storage`, fourteen methods, for the
application that needs them.

### The Spec way, and what the path does not decide

`jobs.Define(jobs.Spec[D]{…})` is `api.Define` for work instead of requests:
one file per job under `server/jobs`, a generated table, `h.Register(FsJobs()...)`.
The symmetry stops at the name. An endpoint's file is its URL; a job's file is
not its event. `fsapis` can inject the path with `api.At` because nothing needs
a URL before the table exists — but `tasks.Welcome.Emit(h, data)` needs the
event the moment the package initialises, long before any table. So `Name`
stays in the Spec, as hound keeps it in `defineJob`, and the tree is
organisation only.

That left `fsjobs` with no file-name modifiers, and the convention says an
unknown modifier is a hard error — so a dot in a job's file name is one.
`digest.cron.job.go` looks like it should mean something; silently meaning
nothing is how a convention rots.

Hound has a second generator, for a typed client and a job map. It has no
counterpart, because the reason for it does not exist: `Job[D]` carries `D`, so
`Welcome.Emit` is typed at the call site and `jobs.Client` — the same emits
over the HTTP gateway — is typed by the job handed to it.

### What the tests found

The suite is hound's own, ported — 13 files, ~200 cases — plus the wire tests.
358 cases pass in three seconds and cover 85% of statements; the 359th is
the live-Redis test, skipped unless `REDIS_URL` is set. Four things came out of it that were not
in the brief.

**A job id is not "keys sorted".** Hound hashes `JSON.stringify(sortKeys(payload))`,
and the first port sorted keys. `{"10":…, "9":…}` then hashed differently in
the two runtimes, because a JavaScript object does not keep insertion order
for keys that look like array indices: they come first, numerically, whatever
order `sortKeys` inserted them in. A payload keyed by numeric ids is an
ordinary payload, and a Go emitter and a Deno waiter would have disagreed
about which job it was. The fix is a canonical encoder that orders keys as V8
does — indices numerically, then the rest by UTF-16 code unit — and escapes
strings as `JSON.stringify` does (`<`, `>`, `&`, U+2028 and U+2029 raw, which
`encoding/json` cannot be told to do). What caught it, and now pins it:
`testdata/hound_golden.json`, 120 ids and 216 cron fire times computed by
hound's own TypeScript under deno.

**Pausing a queue lost its jobs — in hound.** The handler returns early for a
paused queue, with a comment saying the job is left in the processing set; the
processor wrapper around it then acks, which removes it. The job is in neither
sorted set, its record says `waiting`, and nothing will claim it again. This is
the one place the port deliberately does something else: the job goes back to
the queue, in the same single round trip the ack was.

That fix had a bug of its own, found while writing its documentation. A job put
back is due again at once, and the consumer only sleeps when a poll finds
nothing — so a paused queue would have been claimed and requeued as fast as
Redis answers, for as long as the pause lasted. The pause flag is read in the
round trip each job already makes, which is why an unpaused queue pays nothing
for the feature and why it cannot be asked about before claiming without
adding a command to the hot path. So the consumer learns it instead: the first
job that finds its queue paused holds the queue for one poll interval, and
then a single job is claimed to look again. A paused queue costs 4 round trips
per interval whatever is waiting in it (`TestRoundTripsPausedQueue`).

**`Jobs.Get` can prefer a failed attempt to the success after it.** A failed
execution is written with `timestamp: now`; a completed one keeps the
timestamp the job was emitted with. `get` picks the newest by that field, so a
job that failed once and then succeeded is reported as failed. `find` reads the
index scores, which are transition times, and gets it right. Kept as it is —
it is hound's, and a record's `timestamp` is not this port's to redefine — and
written down here so it is found by reading rather than by a dashboard.

**A handler's `attempts` is ignored for emitted jobs.** Hound's README
registers `{ queue: "sync", attempts: 3 }`; the code reads `attempts` from the
handler only when scheduling a cron, and an emit knows only its own options.
By name — `h.Emit("x", data)` — this is unchanged. Through the typed value it
is not: `Welcome.Emit` fills in the Spec's `Attempts` when the call names none,
for the reason it fills in the queue. A Spec that declares a retry budget its
own emit ignores is a contract with a hole in it.

### Against a real Redis, and against hound

Written without a Redis server; run against one afterwards — Redis 8.12.2 in
Docker — and against hound itself (d2ee707, Deno 2.9.8, ioredis 5) on the same
server.

`TestLiveRedis` passes: the claim script, the pub/sub and the engine, and
again with `requirepass` set. It leaves the database it used empty.

**The same calls leave the same keyspace.** One scenario — four emits, one
delayed with a priority and a retry budget, one with its own id, and a batch
of three — written by each implementation into its own database: 14 keys,
identical once the clock is masked, down to the order of the fields in a
record. A second — one job that succeeds, one that fails three times — run by
each implementation's worker: 7 keys, identical but for `errors[].stack`,
which a Go error does not have.

**The server counts the same commands.** `INFO commandstats`, reset before
each run. Emitting: 7 `SET`, 17 `ZADD`, 1 `MULTI`/`EXEC`, from both. Working:
8 `DEL`, 20 `GET`, 12 `SET`, 23 `ZADD`, 16 `ZREM`, from both; `EVAL` 52 against
53, which is how many times each happened to poll in 2.5 s. The round-trip
tests count writes on this side of the socket; this is the other side
agreeing about what arrived.

**Each runs the other's jobs.** Hound emits, this worker processes; this
emits, hound's worker processes; `emitAndWait` on one resolved by a handler
on the other through `hound:job.finished`, both ways, a failure arriving with
its message.

One field differs and nothing reads it: `state.options.delay` is epoch
milliseconds here, where hound echoes back whatever it was given — the same
number for a number, an ISO string for a `Date`.

The server restarted under a running application: 12 failed claims over
1.3 s, then the job emitted meanwhile ran. That run is also where a logger
captured at `New` — before `main` had installed its own — turned out to write
every one of those errors as an INFO line beginning "ERROR"; `Options.Log`
now defaults to `slog.Default()` looked up per record.

Still only against the server in the test binary: `rediss://`.

### A cron that fans out, run on both

The toy app's `scheduled.FanOut` is a cron whose handler loops ten times and
emits a step each time — one with a priority, one delayed, two with a retry
budget — onto a handler with a `Concurrency` of 2 under four workers. The same
ten jobs, same ids, were given to hound on the same server.

Both run all ten once, never more than two at a time, the delayed step 3.1 s
after the tick, the retries at the same distances. Two things were not in
either codebase's comments.

**Who gets the slots.** Hound gives the priority step a slot in the first
pair, every run. The port, as first written, started any two: four goroutines reach
a two-slot limit in whatever order the scheduler and the socket gave them,
where hound has one thread and replies in the order the requests went out.
A priority job could be claimed first and run last. `message.awaitTurn` makes
the limit a line in dispatch order — no round trip, no wait but the previous
message's own — and `TestHandlerSlotsGoToTheHeadOfTheClaim`, which failed 97
runs in 100 without it, passes 200 in 200. Past the first claim neither has an
order: hound's own three runs went 2 3 4 5 6 10 7, then 10 2 7 4 6 3 5, then
2 7 3 4 5 10 6.

**Retries.** Fixed, exponential, the one-hour cap, no budget, a `shouldRetry`
veto and a job that recovers, run by each on the same server: 18 keys, the
same but for `errors[].stack`, down to the line each retry leaves on the job —
`retrying — attempt 3, delay 400ms`. `TestRetryStrategies` holds the port to
those lines.

**What "the order emitted" is worth.** Not much, in either. The score is the
due time less the priority plus `seq × 0.0001`, and a `float64` holding an
epoch in milliseconds resolves 0.00024: ten consecutive emits land on five
scores, ten thousand on 4,097, and Redis orders a tie by member, which is a
hash. Hound's own queue shows the same fractions — .0002, .0005, never .0001.
So the toy app's step 2 ran before its step 1 on one of the two ticks watched,
and would under hound. Kept: the score is on the wire and two kinds of worker have
to agree about a shared queue. The priority is exact, and the tests and the
docs now promise only that.

**What a full limit costs.** A job that finds no slot is put back at the score
it was emitted with plus one poll interval. That holds it back once. After
that it is due the moment it is put back, and it is claimed and put back for
as long as the handler is full — which is why a freed slot is taken in a
millisecond or two, and why the server counted 33,084 commands from hound and
44,866 from this port for those ten jobs, against 524 with the limit removed.
The port is the same loop on a faster client. Kept, because it is hound's and
the brief was to leave the traffic alone, and written on `Spec.Concurrency`
where it will be read: ten 200 ms jobs two at a time are 35,842 commands
behind a limit and 178 on a Hound of their own with `Options.Concurrency: 2`,
in the same 1.3 s. If it is ever changed it should be changed in hound too —
adding the interval to now instead of to the emit time ends the loop, and
costs a freed slot up to a poll interval of idleness.

It was changed, another way: see "A full limit that waits", below.

### One engine, a goroutine per job

Hound runs in one thread: its `concurrency` is how many handlers may be
awaiting at once. The port keeps the shape — one loop claims, a bounded
number of jobs run — and makes each running job a goroutine, because that is
what a Go program would expect `Concurrency` to mean and it costs nothing to
give. Sixteen jobs of 200 ms of CPU, on 16 threads: 3,112 ms at
`Concurrency: 1`, 794 at 4, 286 at 16. Hound: 3,229, 3,217 and 3,208.

No worker threads and no pool of engines were added. A second engine on the
same queues would claim from them to feed the same cores, and the goroutines
already reach all of them; "more workers" stays what it is in
hound, more processes on the same Redis. The loop that claims is still one
goroutine, on purpose: it is what makes the order of a claim mean something,
and the one place that order was lost to goroutines — the handler limit,
above — is where it had to be put back by hand.

The cost is the one every Go program pays: two handlers that write the same
map are a data race here and were not in hound. It is in the docs, in bold.

### A trace that crosses the queue

A job span that starts a new trace is half a trace: the request that emitted
the job ends, and the work it asked for appears somewhere else with no line
between them. Joining them needs the emitter's `traceparent` to travel with
the job, and the only place it can travel without a round trip is the record
the emit already writes. So it is a field on the record — `traceparent`,
omitted when empty, which a hound worker reading the same Redis ignores.

`core/observe` could not say any of that: it had `Start` and `Current`, and
neither names a span in a way another process can use. It gained an optional
`Carrier` — `Inject(ctx) string`, `Extract(ctx, carried) context.Context` —
that a tracer implements if it can; the `otel` module does, with the W3C
propagator, and the framework's root module still imports no SDK. A tracer
that is not a Carrier costs a job nothing and leaves it a root span, which is
what it was before.

Three decisions inside that. `Emit` outside a handler carries nothing, because
it takes no context — the caller who wants the link uses `EmitAsync(ctx, …)`,
and the docs say so rather than the engine guessing at a context it was not
given. A cron tick clears the field: a cron re-enqueues itself after every
run, and carrying the trace forward would chain every tick of a job's life
into one trace. And a run overwrites the field with its own span before it
finishes, so a retry is a child of the attempt that failed and the finished
record names the trace the run is in — which is the id the dashboard shows.

The payload goes on the span redacted, under `jobs.Options.Trace`, by the same
`observe.Render` a db filter goes through. The metrics are the `otel` module's
existing trick, a histogram per `howl.kind` at `End`: `howl.job.duration`,
`howl.job.errors`, and `howl.job.wait` from an attribute, because the time a
job spent due and unclaimed is the one number that says whether there are
enough workers, and it is over before the span starts.

### A dashboard in the binary

The management API was "what a dashboard is built on" with no dashboard on it.
`jobs.Dashboard` is one: an `http.Handler` whose page is three embedded files —
65,353 bytes, 18,090 gzipped — in plain DOM JavaScript. Not templ and not
wasm, though this is a templ framework: a page under an application's route
tree would need that application's shell, generator and build, and the point
of the handler is that mounting it is the whole installation. `core/runtime`
already embeds `app.js` the same way.

**The guard is required.** `Dashboard` panics without `Guard`, and `jobs.Open`
is the value that says there is none. The gateway's bearer token would have
been the easy reuse and the wrong one: a browser cannot send it without the
page holding it, and an application with sessions already has the check. Two
things the guard cannot do are done here — a header every write must carry
(another site can make the browser POST, not add a header) and a
Content-Security-Policy with no inline script, on a page that builds every
node from text. A test sends markup as a payload and checks it arrives as
text.

**A status is where the job is now.** The first run of the page said 3 jobs had
failed in the last fifteen minutes and that 7 were failed on the queue, while
its own list showed 3. All three were right: `Queues.Stats` counts a job under
every state it has a record in, and four of the seven had failed an attempt
and then completed. That is hound's answer and stays the gateway's; a screen
whose job is "what needs attention" needs the other one. `JobsAPI.latest` is
the dedupe `Find` already did — newest record per job — pulled out so the
dashboard can count by it and filter a tab by it. Same five reads per queue as
`Stats`; the number on the overview is now the length of the list behind it.

**The history is memory.** "Finished in the last 15 minutes" wants a count per
quarter-minute. Kept in Redis it is a write per job on the path the brief said
not to lengthen, so it is a ring of sixty counters in the process that serves
the page, fed by `OnJobFinished`. It starts when the process does and sees
other workers only through a Broker — both stated on the page's docs rather
than papered over. In return a queue draining ten thousand jobs moves the
strip from the event stream and costs the dashboard no reads at all; the
counts catch up on the next poll.

Measured, against a counting `Storage`: the overview is 1 + 7 round trips per
queue (8, 15, 22 and 43 for one, two, three and six queues), a queue's list is
6, and both are polled every five seconds only while the tab is visible.

### A full limit that waits

The loop behind a full `Concurrency` limit was kept because it was hound's.
Asked how many jobs 35,000 commands were for, the answer was ten, and that was
the end of keeping it. The condition for changing it was that nothing a job
depends on moves: no job twice, the same checks in the same order, and a
restart or a cron no worse off.

So a waiting job is still what it was in Redis — out of the processing set,
onto the queue — and what changed is when the worker asks again. Not while the handler is full. When a slot comes free,
for one job per slot. And in full once a poll interval, for the jobs on the
same queue that another handler could run, which is how long they wait on an
idle queue. A waiting job is never held in the worker's memory and never
re-scored by it: both were considered, and both give a restart, a retry or a
cron's next tick something to collide with. On the queue, there is nothing to
lose.

Ten 200 ms jobs two at a time on a 250 ms poll, counted by the server: 30,751
commands and 1.31 s before, 395 and 1.21 s after, 197 on a Hound of their own.
A hundred 20 ms jobs, 75,533 and 4,400. On the default 3 s poll the ten took
9.6 s and take 4.0 s, three of them the idle poll that found the jobs.

Hound's score for a job put back is its own plus one poll interval, and that
was kept at first, as the one thing between hound and its loop. Ten thousand
jobs behind a limit of 10 then drained at 2,500 a second with a handler that
does nothing: a job that found the limit full once was not due for up to 3 s,
and the run ended waiting for those. With the worker no longer asking, the
interval protects nothing. A job goes back where it was, as it does from a
paused queue, keeps its place in line, and the same ten thousand drain at
9,500.

Looking for what a restart could break found two things hound's put-back
already did. It is two round trips, and between them the job is in neither
sorted set: a worker killed there has lost it, and the loop spent its life
there — a storage that looked each time counted 15,411 such moments in a third
of a second. And hound's processor acks the job once more afterwards, which
can land after the job has been claimed again: over Redis a running job was
missing from the processing set at 4 and 8 of 800 looks, where the Reaper
could not have found it. The put-back is one write now and the extra ack is
gone.

Then a real worker process, twenty jobs behind one slot on a real Redis, and
`SIGKILL` at four different moments. The old loop left 2, 0, 1 and 1 of the
twenty in neither set, and the worker that took over finished 18, 20, 19 and
19. This one left none in any of the four, and the worker that took over
finished twenty each time and ran none of them twice.

### Ten thousand jobs, one core and ten

`BenchmarkThroughput`: `EmitBatch` writes ten thousand jobs, a worker starts,
and the clock runs until the last is recorded as completed. Nothing sleeps.
Jobs a second, three runs each, Ryzen 7 5800H, Redis 8 on loopback:

| storage, `Concurrency` | 1 core | 10 cores |
|---|---|---|
| Redis, 1 | 3,831 | 3,742 |
| Redis, 10 | 14,383 | 14,151 |
| Redis, 100 | 16,805 | 19,281 |
| Redis, 100, the job's limit 10 | 11,125 | 9,483 |
| Redis, 100, SHA-256 of 256 KiB in the handler | 5,130 | 16,592 |
| memory, 100 | 35,757 | 48,774 |
| memory, 100, SHA-256 | 6,313 | 17,734 |

The first measurement had one core as fast as ten in every row, the hashing
one included, which cannot be: ten thousand of those digests are 1.28 s of one
core. `-cpu 1,10 -benchtime 1x` reports, for the first of the two, the trial
iteration the testing package runs before it sets `GOMAXPROCS`. One run per
core count, and the row moved from 17,600 to 6,313.

What is left is the real answer, and it is the same shape: over Redis, with a
handler that does nothing, cores do not matter. A job is six round trips on
one connection and Redis answers them one at a time; `Concurrency` — how many
are in flight — is the dial, and it runs out between 10 and 100. Cores matter
exactly as far as the handler has something to compute.

### A cron that stopped

The test written to show a cron keeps time beside a full handler failed two
runs in twelve — and one in twelve on the old code. The lock that lets one worker schedule
the next tick is held for nine tenths of the interval, rounded up to a whole
second, and under ten seconds that is the whole interval or more. A tick that
finishes sooner past its second than the one before finds the lock held and
schedules nothing; the queue is then empty and only a restart brings the cron
back. Forty crons of `* * * * * *` on a 50 ms poll: all forty had stopped
within eight seconds. It is hound's arithmetic, `Math.ceil(ms * 0.9 / 1000)`
with `EX`. Here it is the same nine tenths in milliseconds, `PX`, on the same
key, and of forty none stopped. A cron of a minute or more was never affected:
its lock is 54 s.

## Links, twice wrong

**A link with a `#hash`.** `app.js` compared URLs without their hash, so a link to a
section of the same page did nothing and one to a section of another page landed at its
top. Sections of the page on screen are the browser's now, and a hash on another page
decides where that page starts. It never reaches the server or the prefetch cache.

### A click on an exported site

It was a full page load, and the page was asked for twice: a file server
answers a fragment request with the document, and `app.js` threw that away and
set `location.href`. But an exported document is this application's shell
round this application's page, so the fragment is in it. `fragmentIn` takes
out the title, what is between the page-head markers and the contents of
`#outlet`, and the rest of the client never knows the difference. On this
documentation's 15 pages, exported, the result is the server's own fragment
navigation, to the byte. Reading the 95 kB page takes 3.6 ms, before the click
if there was a hover. From click to the new heading, with 100 ms of latency:

| host | before | after | after, hovered first |
|---|---|---|---|
| answers at `/about` | 246 ms | 136 ms | 17 ms |
| redirects to `/about/` | 344 ms | 239 ms | 15 ms |

Hovering first did little for the old way: 233 and 236 ms.

A document is still loaded when it is somebody else's, a `.raw` page, a 404, or
from another build. That last one is read from the `howl-client` JSON in it,
because a file server sends no `X-Howl-Build`. And `/about` redirected to
`/about/` counts as the page that was asked for: it is shown at `/about` and
cached, where any other redirect is shown under its own URL and is not.

## Page data, and who draws it

A page took no argument. What it drew, it read from a context that one function in the
application had filled for every route, and a page nobody had filled it for drew its zero
values: no error on the server, an empty list on the screen. Drawing a page in the browser
asked for more of the same. It needed an endpoint that returned the page's data a second
time, with its own copy of the page's guards, and a branch in the wasm renderer to decode
it. An application of 57 dashboard pages had done that for none of them.

So a page may name what it draws, `templ Page(d Data)`, and one function returns that type.

**The type is the join.** A loader registered under a path is a second copy of the file tree
and drifts from it. `app.New` matches the two by the type, and panics on a page with no
loader. The page is never drawn without its data, so there is no zero value to mistake for
an answer.

**The browser asks the page's own URL.** `X-Howl-Data` goes beside `X-Partial`, and the
answer is the loader's return as JSON. The middleware that guards the page has then guarded
its data, because it is the same request. A server with nothing but HTML to give, for a 404
or a page of an older build, sends that, and the client uses it.

**The name `Data` is fixed**, because the generator reads templ with a regular expression
and a page file may hold other exported components with arguments. The price is one `Data` per
Go package, so one per directory.

**A section is marked on its layout.** `//howl:client` there covers the pages below that
take their `Data`. The others wait on the server, and `fsroutes` counts them. A page that
reads `ctx` for something the browser was never sent is drawn wrong there without a word,
which is the failure this replaced, so converting a section one page at a time had to be safe.

### What it is worth, measured

Two pages of that dashboard, converted, with 100 ms of latency. From click to the new page, on
a page never opened and not hovered:

| | desktop | CPU 4× slower |
|---|---|---|
| as it was: a fragment on click | 131 ms | 205 ms |
| drawn in the browser, data on click | 134–146 ms | |
| fragment fetched ahead | 30 ms | 130 ms |
| data fetched ahead, drawn in the browser | 31 ms | 107 ms |

This was built to make navigation fast by drawing in the browser, and the table says that is
not what does it. The wait is the request, and a page of fetched data has one either way.
Fetching ahead removes it, and that needs no wasm. Hence `data-warm`, which is an attribute of
its own and not a part of client sections.

What drawing in the browser does save, per page: 1.2 KB for 14.8 on the wire, 1.86 ms for
2.36 on the server, and 150 KB for 463 KB allocated there. The binary is 2.9 MB gzipped with
those two pages in it, so a visitor is about 210 pages in before the bytes are even; all 57
pages would make it 5.31 MB, 4.03 with Brotli. So it is off until a section asks, and the
reason to ask is a page that filters, sorts or edits in place, not one that is read.

`data-warm` is not free either. A menu of 12 pages is 12 renders and about 198 KB, for a
visitor who may open two of them. That is why it is written on the menu by somebody who knows
the menu, and why it does nothing under Save-Data.

### What went wrong on the way

- `Config.Bootstrap` was in every document. In the first application it was tried on it held
  what a visitor had typed into a search box, and a test there that looks for that text in
  a page found it. Where every client route has a loader, no document carries it now: it
  comes with each page's data, which is also when it is fresh.
- A navigation during a round of `data-warm` started a second round beside the first, and
  two pages were fetched at a time. One flag, and a test that fails without it.
- `fresh: true` dropped the one URL it was given. A page prefetched less than 15 seconds
  before a save was then shown as it was before it, with nothing to correct it, and a menu
  fetched ahead makes that every page. One application had met it already, an Edit link
  hovered before a save, and kept 40 lines of its own to ask again. A write empties the cache
  now. The first version fetched the menu again at once, and the same application has a page
  that asks for itself every two seconds with the same `fresh: true` while a build runs: a
  round per ask. It waits for five quiet seconds.
- A loader's "not found" ended its trace span as an error, so every mistyped URL counted as
  a failure. `ErrNotFound` and `Goto` are answers, and only the rest are errors.

## 17. Open questions


- **TinyGo** — would it bring 1.71 MB gzipped down to the 200–800 KB range, and
  does templ's generated code survive its reflection limits?
- **Splitting `views.wasm` by route group.** Every `.client` route is in the one
  binary, which is what makes any of them instant once it has loaded; a binary
  per group would trade that for a download per group. Still a deliberate no.
  (The other half of what used to be this question — the routes the browser
  never renders at all — is answered above, in *The browser's table*.)
(Answered since: the typed endpoint layer, which was an open question here until
`core/api` and `core/cmd/fsapis` shipped it — method, roles, validated
query/body/responses, OpenAPI built from the registered table, and a generated
typed client. §13.)
