# Public pages

A home page, a landing page, pricing, about: pages a stranger opens cold, on a phone, once. Their first paint is the product, so they are worth treating differently from a dashboard somebody keeps open all day. Mark the file:

```templ
//howl:public

templ Head() {
	<title>Pricing — Acme</title>
	<meta name="description" content="What Acme costs, and what is free."/>
}

templ Page() { … }
```

and let the shell emit the stylesheets, once, for every page:

```templ
<link rel="icon" type="image/svg+xml" href={ router.Asset(ctx, "favicon.svg") }/>
@router.Styles("app.css")
```

Three things follow from the mark. The stylesheet goes into the document, where that is faster. `howl check` holds the page to what Lighthouse takes points for. And `make lighthouse` audits it. Pages without the mark are served exactly as before.

## What costs a score

One page, one change at a time, on Lighthouse 13's simulated phone (150 ms round trips, 1.6 Mbps, a CPU four times slower):

| | Performance | First paint | Blocked | Shift |
|---|---|---|---|---|
| the page, stylesheet linked | 100 | 0.9 s | 0 ms | 0 |
| stylesheet in the document | 100 | **0.6 s** | 0 ms | 0 |
| hero image with no `width`/`height` | 97 | 0.9 s | 0 ms | **0.108** |
| Google Fonts by `<link>` | 99 | **1.6 s** | 0 ms | 0 |
| a tag manager in `<head>` | 97 | **2.0 s** | 100 ms | 0 |
| those last three together | **87** | 2.4 s | 330 ms | 0 |
| the same three, done as below | 100 | 0.6 s | 50 ms | 0 |

The framework is not what costs the points. What a marketing page adds is, and each has a form that does not.

**Images.** Set `width` and `height` to the file's pixels and size it with CSS. Offer sizes with `srcset`. The one image at the top gets `fetchpriority="high"`; images further down get `loading="lazy"`, and the top one never does.

```templ
<img src="/static/hero-1200.webp" width="1200" height="675" alt="…" fetchpriority="high"
	srcset="/static/hero-480.webp 480w, /static/hero-800.webp 800w, /static/hero-1200.webp 1200w"
	sizes="(max-width: 1100px) 100vw, 1100px"/>
```

**Fonts.** Put the `.woff2` in `client/public`, declare it with `font-display: swap`, and preload it from `Head()` with `crossorigin`.

**Third-party scripts.** Never a plain `<script src>` in the head. Load analytics after `load`, or on the first interaction. That moves its cost out of the first paint; it does not remove it, so the tag still has to earn its place.

**WebAssembly.** Leave `.client` and `Mount` off a public page and use an [island](/docs/frontend) for the part that moves.

## A large stylesheet

A sheet up to 14 kB gzipped is written into the document whole. Past that the bytes cost what the request did — a 45 kB one saves 0.1 s — so it stays a link, and `howl check` says so. A Tailwind build for a whole application is usually past it.

Build a second one from the public pages alone and call it `app.public.css`, beside `app.css`:

```css
/* client/styles/public.css
   tailwindcss -i client/styles/public.css -o client/public/app.public.css --minify */
@import "tailwindcss" source(none);
@import "./theme.css";                /* the same tokens and base rules app.css has */
@source "../pages/app.templ";         /* the shell: its header and footer are in the first paint */
@source "../pages/index.templ";
@source "../pages/pricing";
```

`source(none)` turns off Tailwind's own search, so only the files named here count. It does nothing about imports, which are kept whole, and that is usually where the size is. On a real application, gzipped:

| | size |
|---|---|
| `app.css` | 45.5 kB |
| sources narrowed to the public pages, same imports | 34.4 kB |
| the component library's stylesheet left out too | 16.4 kB |
| shared component directories left out of `@source` | **10.4 kB** |

Import what the public pages show and nothing else. Then look at the page with `app.css` blocked in the browser's network panel: that is the first paint, and anything unstyled in it is a rule still missing.

A public page then paints from that, and `app.css` arrives behind it without blocking, switched on at `load`. A visitor who clicks through to the application sooner waits for it rather than seeing an unstyled page. With a real 640 kB (83 kB gzipped) application sheet the first paint went from 1.2 s to 0.6 s. `app.public.css` has to be a subset of `app.css`, or the page moves when the rest arrives.

## When the stylesheet stays a link

- Under `howl dev`, which swaps a changed stylesheet by its `<link>`. Audit a production build.
- When the response's `Content-Security-Policy` would refuse a `<style>`. Put `'nonce-{nonce}'` in `style-src` (or `default-src`) of [`mw.CSP`](/docs/http) and the element carries it. The server logs a warning the first time a policy keeps a sheet linked. A policy added by a proxy in front of the server is out of sight here: allow the nonce or do not mark the page.
- When the page is also `//howl:cache` under a nonce policy: the stored page would carry the first visitor's nonce.
- When the sheet contains `@import` or `image-set()`. Relative `url()`s are rewritten, so those are fine.

## Auditing

```bash
make lighthouse                                                     # both example apps, every public page
node test/lighthouse/run.mjs --url http://localhost:9000 / /pricing # any running application
```

The pages come from the generated route table. Performance has to reach 95 and the other three categories 100. It needs Node and a Chrome, like the other browser suites, and nothing in the framework does.

A score is a lab result. Google ranks on what real visitors measured, and the part of that a localhost audit cannot see is distance: a page served from another continent pays several round trips before its first byte. For pages with no dynamic part, `./app -static ./dist` writes a complete site for a CDN to serve from nearby.
