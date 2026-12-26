# Routing

Routes come from the directory tree. `core/cmd/fsroutes` walks `client/pages` and generates a table that the HTTP mux, the layout chain, the static export and the wasm renderer all read. Adding a page is adding a file.

## The tree

```
client/pages/
  app.templ                      document shell — reserved, never a route
  index.templ                    /
  about/index.templ              /about
  blog/index.templ               /blog
  blog/article_id.dyn.templ      /blog/{article_id}
  dashboard/layout.templ         wraps /dashboard and everything below
  dashboard/index.client.templ   /dashboard, also rendered in the browser
```

Every `.templ` file is a route except three reserved names:

| name | meaning |
|---|---|
| `app.templ` | the document shell, root only |
| `layout.templ` | wraps its directory and everything below it |
| `*.component.templ` | colocated markup, never a route |

## Modifiers

Behaviour is encoded in dot-separated suffixes on the file name:

| file | route | meaning |
|---|---|---|
| `index.templ` | `/dir` | server-rendered |
| `index.client.templ` | `/dir` | also rendered in the browser by wasm |
| `article_id.dyn.templ` | `/dir/{article_id}` | path parameter |
| `article_id.dyn.client.templ` | `/dir/{article_id}` | both, either order |
| `print.bare.templ` | `/dir/print` | no layouts, keeps the document shell |
| `embed.raw.templ` | `/dir/embed` | no layouts, no shell — the page is the whole reply |

An unknown modifier is a hard error — a silently ignored typo is a route that quietly loses a capability.

`.bare` drops the layout chain at generation time, so it costs nothing at runtime: the route simply has no layouts. Use it for a print view or a checkout step that should not inherit the app chrome.

`.raw` drops the shell as well. The response is the component's markup and nothing else — no `<html>`, no `<head>`, no title merging. That is what you want for an embed, an email preview, or a fragment fetched by something that is not this framework's client runtime.

Read a parameter with `router.Param(ctx, "article_id")`.

## Why suffixes and not `_layout` or `[id]`

Because the Go toolchain rejects both. See [Toolchain constraints](/docs/constraints).

## Components

A route's component is whichever `templ Name()` or `templ Name(d Data)` its file declares first, so files sharing a directory just give their components different names. `Data` is what the page draws, and one function on the server fetches it. That, and the reserved name `Head`, are described in [Rendering](/docs/rendering) and [Lifecycle](/docs/lifecycle).

## Layouts

`layout.templ` wraps its directory and everything beneath it. The chain is resolved at build time by walking up the tree, so a nested page never imports its parent — which is what keeps the generated table free of import cycles.

```templ
templ Layout() {
	<nav class="tabs">
		for _, r := range router.Children(router.Routes(ctx), "/dashboard") {
			@ui.Tab(r.Pattern, r.Label)
		}
	</nav>
	{ children... }
}
```

## Navigation is derived

`router.Nav(routes)` returns the top-level static routes. There is no `nav` flag: a nested route reaches the user through its layout's tabs, and a route with a parameter has no single URL to link to.

## Overriding a pattern

When the filesystem cannot express what you need:

```templ
//howl:route /custom/path
templ Page() { … }
```

## Giving a client route its own data

A `.client` route can name the endpoint it renders from, instead of sharing one payload with every other client route:

```templ
//howl:data /api/metrics
templ Page() { … }
```

The browser fetches it before rendering that route and hands the body to the renderer, so a renderer may decode a different type per route. A route that declares none falls back to `Config.ClientData`. Endpoints are fetched once and cached, so several routes naming the same URL cost one request.

A route that takes its own `Data` needs neither: its data comes from its loader. See *Page data* in [Rendering](/docs/rendering).

## Marking a section the browser draws

```templ
// client/pages/dashboard/layout.templ
//howl:client
templ Layout() { … }
```

Every page below that layout that takes its `Data` is a `.client` route, with nothing in its file name. A page that takes no argument stays on the server, because the browser would have nothing to draw it from, and `fsroutes` prints how many are waiting. The directive on a page file is an error: name that file `*.client.templ`.

## Caching a public page

```templ
//howl:cache 30s
templ Page() { … }
```

The server reuses the rendered response for that long, for visitors who send no cookie and no `Authorization` — see [the HTTP layer](/docs/http). A value `time.ParseDuration` does not accept fails `fsroutes`, not the running server.

## Marking a page strangers arrive at

```templ
//howl:public
templ Page() { … }
```

The page's stylesheet goes into the document where that paints sooner, and `howl check` holds it to a title, a description and sized images — see [Public pages](/docs/public-pages).

Directives attach to the file, not to a Go symbol, which is why several routes can share a package.
