// ---------------------------------------------------------------------------
// Island registry — the "SPA" half. Each island is a plain function that gets
// the already-server-rendered element plus its props. No virtual DOM, no
// hydration diff: the server owns the markup, the client owns the behaviour.
//
// The framework ships the registry, never the islands: an application declares
// its own with howl.island(name, setup) from its own script. A registration
// that arrives after boot hydrates immediately, so load order does not matter.
// ---------------------------------------------------------------------------

const islands = Object.create(null);

function register(name, setup) {
  islands[name] = setup;
  if (document.readyState !== "loading") hydrate(document);
}

// Hydrate every island inside `root` exactly once.
function hydrate(root) {
  for (const el of root.querySelectorAll("[data-island]")) {
    if (el.dataset.hydrated) continue;
    const setup = islands[el.dataset.island];
    if (!setup) continue;
    el.dataset.hydrated = "1";
    setup(el, JSON.parse(el.dataset.props || "{}"));
  }
}

// ---------------------------------------------------------------------------
// Client router — intercepts same-origin links, asks the server for a fragment,
// swaps #outlet. The document, its scripts, and any island outside the outlet
// are never torn down. That is what makes it feel like an SPA.
// ---------------------------------------------------------------------------

const outlet = document.getElementById("outlet");
const navLog = document.getElementById("nav-log");
let seq = 0;

// ---------------------------------------------------------------------------
// WASM renderer. The same templ components, compiled with GOOS=js GOARCH=wasm
// and shipped to the browser. Once loaded, a route change renders locally —
// nothing is fetched, not even a fragment. Only data ever crosses the network.
// ---------------------------------------------------------------------------

// Everything the client needs to know about the Go half, published by the
// shell from the same generated route table the server uses:
//
//   { "wasm": ["/dashboard"], "data": "/api/metrics",
//     "bootstrap": { "version": "v0.2.1" } }
//
// No hardcoded prefix, and no hardcoded endpoint either — an app whose client
// routes need no data simply omits "data" and the fetch never happens.
// Bootstrap is server runtime state embedded in the document, not fetched.
const CONFIG = (() => {
  const read = (id) => {
    try {
      return JSON.parse(document.getElementById(id)?.textContent || "null");
    } catch {
      return null;
    }
  };
  const c = read("howl-client");
  // The wasm URLs are content-hashed and published by the shell, so they can be
  // cached for a year: a new build is a new URL, and the browser never spends a
  // conditional request asking whether a 6 MB binary changed.
  if (c) {
    // Normalised rather than passed through, so a missing key never reaches the
    // router as undefined. Every field the shell publishes has to be listed
    // here: one that is not is silently dropped, and the feature behind it
    // fails by falling back rather than by erroring.
    return {
      wasm: c.wasm || [],
      raw: c.raw || [],
      views: c.views || [],
      preload: Boolean(c.preload),
      data: c.data || null,
      pages: c.pages || null,
      bootstrap: c.bootstrap ?? null,
      live: c.live || null,
      telemetry: c.telemetry || null,
      binary: c.binary || "/static/views.wasm",
      exec: c.exec || "/static/wasm_exec.js",
      build: c.build || null,
    };
  }
  return { wasm: read("howl-wasm-routes") || [], raw: [], data: null, pages: null, bootstrap: null, live: null, telemetry: null,
           binary: "/static/views.wasm", exec: "/static/wasm_exec.js", build: null }; // pre-0.2 shells
})();

// A document outlives its build. Nothing here is refetched for as long as the
// tab is open — not the wasm instance, not this file, not CONFIG — so after a
// deploy a .client route keeps rendering from the old binary while every
// fragment and data response comes from the new one. The server stamps each
// response with its build id; the first one that disagrees with the id this
// document was rendered with marks the tab stale, and the next navigation is
// a full load instead of a swap. Nothing is torn out from under the user
// mid-page: the swap they are looking at completes, the next one reloads.
let stale = false;
function checkBuild(res) {
  const build = res?.headers?.get?.("X-Howl-Build");
  if (CONFIG.build && build && build !== CONFIG.build) stale = true;
}

// The dev client — the /_howl/alive stream, CSS swapping, the build-error
// overlay — is served by `howl dev`, not embedded here. A production build
// ships one dead `if` instead of a kilobyte of code it will never run.
if (CONFIG.live) {
  import(CONFIG.live + ".js").catch((e) => console.warn("howl: dev client unavailable:", e));
}

// ---------------------------------------------------------------------------
// Tracing. The browser starts the trace and the server joins it, so a
// navigation is ONE trace from the click to the render to the query behind it
// — which is the only way to answer "was that slow here or there".
//
// W3C traceparent: version-traceid-spanid-flags. Sixteen random bytes and
// eight, from crypto.getRandomValues; no library, and nothing to load before
// the first request can be made. Sampled is always 01 — the decision belongs
// to the server's sampler, which sees the route and the load.
// ---------------------------------------------------------------------------
const hex = (n) => {
  const b = new Uint8Array(n);
  crypto.getRandomValues(b);
  return Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
};

// The navigation being served right now. Everything it causes — the fragment,
// the route's data endpoint, a fetch the page makes from Go — carries this, so
// they arrive at the server as one trace with the navigation as their parent.
// Null between navigations: a fetch that belongs to no navigation starts its
// own trace at the server rather than joining a stale one.
let trace = null;

function startTrace(path) {
  trace = { id: hex(16), span: hex(8), path, at: performance.now() };
  return trace;
}

// traceparent is the header value, or "" when nothing is being traced. The
// span id is the navigation's own: the server's request span becomes its
// child, and the navigation is reported afterwards under the same id.
const traceparent = () => (trace ? `00-${trace.id}-${trace.span}-01` : "");

// traced adds the header to a fetch's options without disturbing the rest.
function traced(init = {}) {
  const parent = traceparent();
  if (!parent) return init;
  return { ...init, headers: { ...(init.headers || {}), traceparent: parent } };
}

const WASM_ROUTES = CONFIG.wasm;

// Patterns that answer with their own document. A .raw route has no shell and
// no layouts by definition, so swapping its body into #outlet would dress it in
// the chrome of whatever page the user came from — and a reload would then
// disagree with the navigation that got there. The router hands these to the
// browser instead.
const RAW_ROUTES = CONFIG.raw ?? [];
const isRawRoute = (pathname) => RAW_ROUTES.some((p) => patternMatches(p, canonical(pathname)));

// Mirrors router.Route.Match: segment count plus {param} wildcards.
function patternMatches(pattern, path) {
  const a = pattern.split("/").filter(Boolean);
  const b = path.split("/").filter(Boolean);
  if (a.length !== b.length) return false;
  return a.every((seg, i) => (seg.startsWith("{") && seg.endsWith("}")) || seg === b[i]);
}
let wasmPromise = null;
let wasmReady = false;

// Client data, one entry per endpoint rather than one blob for the whole app.
// A route names its own with `//howl:data`; anything that does not falls back
// to CONFIG.data, which is what every route shared before this existed.
const DATA = new Map(); // endpoint URL -> Promise<JSON string>

// The endpoint for a concrete path. CONFIG.pages is keyed by route pattern, so
// a dynamic route resolves through the same matcher the wasm candidate check
// uses — /blog/hello finds the entry filed under /blog/{article_id}.
function dataURLFor(route) {
  if (CONFIG.pages) {
    for (const pattern in CONFIG.pages) {
      if (patternMatches(pattern, route)) return CONFIG.pages[pattern];
    }
  }
  return CONFIG.data || "";
}

// fetchData caches the promise, not the result, so N concurrent renders of the
// same route share one request. A failure is not cached: the entry is dropped
// so the next navigation retries, and the renderer is handed "{}" rather than
// being taken down — a page that needs data decides for itself what empty means.
function fetchData(url) {
  if (!url) return Promise.resolve("{}");
  let p = DATA.get(url);
  if (!p) {
    p = fetch(url, traced({ credentials: "same-origin" }))
      .then((r) => {
        checkBuild(r);
        return r.json();
      })
      .then((v) => JSON.stringify(v))
      .catch((e) => {
        console.warn("howl: client data unavailable:", url, e);
        DATA.delete(url);
        return "{}";
      });
    DATA.set(url, p);
  }
  return p;
}

// warmData starts a route's data fetch without waiting for it — hover and
// focus fire well before the click, so the render usually finds it resolved.
const warmData = (url) => {
  if (isLocal(url)) fetchData(dataURLFor(canonical(url)));
};

const canonical = (u) => (u.length > 1 && u.endsWith("/") ? u.slice(0, -1) : u);

function loadWasm() {
  if (wasmPromise) return wasmPromise;
  wasmPromise = (async () => {
    const t0 = performance.now();
    await new Promise((ok, fail) => {
      const s = document.createElement("script");
      s.src = CONFIG.exec;
      s.onload = ok;
      s.onerror = fail;
      document.head.appendChild(s);
    });
    const go = new Go();
    const { instance } = await WebAssembly.instantiateStreaming(
      fetch(CONFIG.binary),
      go.importObject,
    );
    go.run(instance); // never resolves (Go main blocks on select{}) — do not await
    if (typeof howlRender !== "function") throw new Error("howlRender missing");
    // Data is optional. A site whose client routes render from their own
    // markup (the docs site) publishes no endpoint at all. The shared fallback
    // is warmed here because it was always fetched at this point; per-route
    // endpoints are fetched when their route is first wanted.
    if (CONFIG.data) await fetchData(CONFIG.data);
    wasmReady = true;
    idle(warmNext);
    return performance.now() - t0;
  })().catch((e) => {
    wasmPromise = null; // fall back to server fragments
    console.warn("wasm renderer unavailable:", e);
    idle(warmNext); // as markup, then
    return null;
  });
  return wasmPromise;
}

// Warm the renderer as soon as the user is anywhere near the app section.
const wasmCandidate = (u) => WASM_ROUTES.some((p) => patternMatches(p, u));

// A page with a loader. What it draws is at its own URL, so going there is a
// request like any other, prefetched, cached and revalidated as one; only what
// comes back is its data, and the fragment is made here. The server decides:
// a redirect is still a redirect, and one that has only HTML to give sends it.
const isView = (u) => CONFIG.views.some((p) => patternMatches(p, canonical(new URL(u, location.origin).pathname)));
const canDraw = (u) => wasmReady && isView(u);
// Everything a page needs is already in the tab: no request at all.
const isLocal = (u) => wasmCandidate(u) && !isView(u);
const isData = (res) => /^application\/json/i.test(res.headers.get("Content-Type") || "");

async function renderLocally(url) {
  if (!wasmReady || typeof howlRender !== "function") return null;
  const route = canonical(url);
  // Awaited, but normally already resolved: hover, focus and touchstart all
  // warm it, and the same endpoint is fetched once however many routes share it.
  const routeData = JSON.parse(await fetchData(dataURLFor(route)));
  const html = howlRender(route, JSON.stringify({
    bootstrap: CONFIG.bootstrap,
    routeData,
  }));
  if (!html) return null; // unknown route — let the server answer (it 404s)
  // The wasm build returns the same <template data-head> prefix the server
  // sends, so head merging works identically on both paths.
  const meta = (globalThis.howlRoutes ?? []).find((r) => r.path === route);
  return { html, title: meta?.label };
}

// ---------------------------------------------------------------------------
// Prefetch cache. A fragment fetched before the click costs the user 0ms at
// click time, however far away the server is. Hover alone typically buys
// 200-800ms of head start — more than a Sydney->us-east RTT.
// ---------------------------------------------------------------------------

// Header values are bytes, and fetch() surfaces them decoded as ISO-8859-1 —
// a raw UTF-8 title would read back as "Overview â€” Guard". The server
// percent-encodes X-Title; undo that here.
function headerTitle(res) {
  const raw = res.headers.get("X-Title");
  if (!raw) return null;
  try {
    return decodeURIComponent(raw);
  } catch {
    return raw; // malformed escape — a wrong title beats a thrown navigation
  }
}

const CACHE = new Map(); // url -> {html, title}
const INFLIGHT = new Map();
const FRESH_MS = 15000;

// Every page fetched before a write describes the state before it, and not only
// the page the write was about: a new client is on the clients' list, in the
// overview's count and in two menus. A request still on its way was drawn
// before it too, so it may finish and is not kept.
//
// The links in [data-warm] are fetched again, once it has been quiet for
// REWARM_MS: three saves in a row are one round, and a page that asks for
// itself every two seconds while a build runs is none.
const REWARM_MS = 5000;
let writes = 0;
let rewarm = null;
function forget() {
  writes++;
  CACHE.clear();
  INFLIGHT.clear();
  clearTimeout(rewarm);
  rewarm = setTimeout(() => {
    WARM.clear();
    idle(warmNext);
  }, REWARM_MS);
}

// Stylesheets already asked for, by href — a preload is pointless twice and a
// second <link rel=preload> for a sheet the document already has is noise in
// the network panel.
const WARMED = new Set();

// A prefetched fragment carries its page's head, so its stylesheet can be
// fetched now rather than at swap time. Hover fires 200-800ms before the click;
// that is the whole budget the swap would otherwise have to wait out.
function warmStyles(html) {
  const head = splitHead(html).head;
  if (!head) return;
  const tpl = document.createElement("template");
  tpl.innerHTML = head;
  for (const node of tpl.content.querySelectorAll('link[rel="stylesheet"][href]')) {
    const href = node.getAttribute("href");
    if (WARMED.has(href)) continue;
    WARMED.add(href);
    const pre = document.createElement("link");
    pre.rel = "preload";
    pre.as = "style";
    pre.href = href;
    document.head.appendChild(pre);
  }
}

// Something that does not know X-Partial answers with a whole document: a file
// server holding a static export, a handler the application wrote itself.
// Swapped in as it is, that is a second header and footer inside #outlet.
const isDocument = (html) => /^\s*<!doctype/i.test(html);

// The fragment such a document was made from. Every page of an export is this
// application's own shell round this application's own page, so what the server
// would have answered is all there: the title, what is between the page-head
// markers, and what is in #outlet. Loading the document instead threw this copy
// away, asked for a second one, and lost the nav's scroll position and every
// island with the old page.
//
// Null is a document to load after all. Another application's, one from before
// the markers, a .raw page — and one from another build, whose styles and
// scripts this tab does not have: a file server sends no X-Howl-Build, so the
// id its shell embeds is the only word of a deploy.
function fragmentIn(html) {
  const doc = new DOMParser().parseFromString(html, "text/html");
  let build;
  try {
    build = JSON.parse(doc.getElementById("howl-client").textContent).build;
  } catch {
    return null;
  }
  if (!CONFIG.build || !build) return null;
  if (build !== CONFIG.build) {
    stale = true;
    return null;
  }
  const head = /<!--page-head-->([\s\S]*?)<!--\/page-head-->/.exec(html);
  const page = doc.getElementById("outlet");
  if (!head || !page) return null;
  const title = doc.querySelector("title")?.outerHTML ?? "";
  return `<template data-head>${title}${head[1]}</template>${page.innerHTML}`;
}

// A fragment request can be redirected, and the entry says so rather than
// pretending it is the page that was asked for:
//
//   { location }   leave for this URL as a whole document. The server sent
//                  X-Howl-Location (app.Redirect), or fetch() followed a
//                  redirect to something that is not one of our fragments.
//   { url, html }  fetch() followed a redirect to another page; this is that
//                  page, and it is shown under its own URL.
//
// Neither is cached. A redirect usually depends on who is asking — signed in,
// signed out — and that is exactly what changes between a hover and a click.
// Before this, a guard's 302 was followed silently and the sign-in page was
// swapped in under /dashboard's URL; a reload then disagreed with the screen.
//
// A file server's redirect from /about to /about/ is not one of these. The page
// is a folder with an index.html in it, and still the page that was asked for:
// shown under the URL in the link, and cached.
function prefetch(url) {
  if (CACHE.has(url) || INFLIGHT.has(url)) return INFLIGHT.get(url);
  const headers = { "X-Partial": "1", ...(canDraw(url) && { "X-Howl-Data": "1" }) };
  const before = writes;
  const p = fetch(url, traced({ headers, credentials: "same-origin" }))
    .then(async (res) => {
      checkBuild(res);
      const leave = res.headers.get("X-Howl-Location");
      if (leave) return { location: leave };
      const landed = res.redirected ? res.url : url;
      const to = new URL(landed, location.href);
      if (res.redirected) {
        const html = isData(res) || /^text\/html/i.test(res.headers.get("Content-Type") || "");
        if (to.origin !== location.origin || !html) return { location: landed };
      }
      let html = await res.text();
      if (isData(res) && canDraw(to.href)) html = howlRender(canonical(to.pathname), html) || null;
      const whole = html !== null && isDocument(html);
      // A file server's 404 page is one of ours too, and is loaded: the status
      // belongs to the document, and to whoever is reading the console.
      if (whole) html = res.ok ? fragmentIn(html) : null;
      if (html === null) return { location: landed };
      const entry = { html, title: headerTitle(res), at: performance.now() };
      const asked = new URL(url, location.href);
      const slash = whole && to.pathname === asked.pathname + "/" && to.search === asked.search;
      if (res.redirected && !slash) return { url: to.pathname + to.search, ...entry };
      if (before === writes) CACHE.set(url, entry);
      warmStyles(entry.html);
      return entry;
    })
    .catch(() => null)
    .finally(() => INFLIGHT.get(url) === p && INFLIGHT.delete(url));
  INFLIGHT.set(url, p);
  return p;
}

// Two SEPARATE questions. Conflating them is a bug: a link we decline to
// prefetch is still a link the router must intercept, otherwise the browser
// performs a full page load and the SPA illusion dies.

// (a) Should the client router handle this click?
const spaTarget = (a) => {
  // Boolean data attributes normally have an empty value (`data-no-spa=""`).
  // Check presence: dataset.noSpa is then an empty, falsey string.
  if (!a || a.target || a.hasAttribute("download") || a.hasAttribute("data-no-spa")) return null;
  const u = new URL(a.href, location.origin);
  if (u.origin !== location.origin || u.pathname.startsWith("/static/")) return null;
  // Its own document: let the browser load it, the same as data-no-spa.
  if (isRawRoute(u.pathname)) return null;
  return u.pathname + u.search;
};

// (b) Is this a link intent applies to at all: somewhere else, and ours to
// swap in rather than the browser's to load?
const intended = (url) =>
  Boolean(url) && url !== location.pathname + location.search &&
  !isRawRoute(new URL(url, location.origin).pathname);

// (c) Should we spend a round-trip on its HTML? Once wasm can render this
// prefix locally, fetching its HTML is pure waste; before that it is a useful
// bridge, so allow it while wasm is still loading. Its DATA is never waste —
// renderLocally awaits that endpoint — which is why warmData sits beside this
// gate rather than behind it. It used to sit behind it, and in the steady state
// the first visit to every data-bearing client route paid the RTT hover was
// meant to hide; test/browser/wasm.test.mjs holds the line now.
const shouldPrefetch = (url) =>
  intended(url) && !(wasmReady && isLocal(new URL(url, location.origin).pathname));

// ---------------------------------------------------------------------------
// Intent detection, modelled on Turbo Drive.
//
// The important part is the DELAY. Firing on the first pointerover means every
// mouse sweep across a nav bar issues requests for links the user never meant
// to open — on a 5-link header that is 5 server renders per idle mouse
// movement. Turbo waits ~100ms and cancels if the pointer leaves first, which
// filters incidental passes from actual intent.
// ---------------------------------------------------------------------------

const PREFETCH_DELAY = 100;
let hoverTimer = null;
let hoverEl = null;

function cancelIntent() {
  if (hoverTimer) clearTimeout(hoverTimer);
  hoverTimer = null;
  hoverEl = null;
}

function scheduleIntent(el, url) {
  if (hoverEl === el) return;
  cancelIntent();
  hoverEl = el;
  hoverTimer = setTimeout(() => {
    hoverTimer = null;
    warmData(url);
    if (shouldPrefetch(url)) prefetch(url);
  }, PREFETCH_DELAY);
}

// Don't spend someone else's data plan speculatively.
const conn = navigator.connection;
const frugal = () =>
  Boolean(conn && (conn.saveData || /(^|-)2g$/.test(conn.effectiveType || "")));

// Opt out per link or per subtree, like data-turbo-prefetch="false".
const optedOut = (a) => a.closest("[data-no-prefetch]") !== null;

function intentTarget(e) {
  const a = e.target.closest?.("a[href]");
  if (!a || optedOut(a) || frugal()) return null;
  const url = spaTarget(a);
  return intended(url) ? { a, url } : null;
}

document.addEventListener("pointerenter", (e) => {
  const t = intentTarget(e);
  if (t) scheduleIntent(t.a, t.url);
}, { capture: true, passive: true });

document.addEventListener("pointerleave", (e) => {
  if (hoverEl && e.target.closest?.("a[href]") === hoverEl) cancelIntent();
}, { capture: true, passive: true });

// Keyboard focus and a committed press are intent already — no delay.
for (const ev of ["focusin", "pointerdown", "touchstart"]) {
  document.addEventListener(ev, (e) => {
    const t = intentTarget(e);
    if (t) {
      cancelIntent();
      warmData(t.url);
      if (shouldPrefetch(t.url)) prefetch(t.url);
    }
  }, { passive: true });
}

// Deliberately NOT warming every nav link on load: that turns one visit into
// N server renders for pages the user may never open. Hover/focus/touchstart
// fire 200-800ms before the click, which is already more than an RTT. The one
// exception is warmNext, and only where the application asks for it.
// NB: requestIdleCallback's 2nd arg is IdleRequestOptions, not a delay — and it
// must stay bound to window. Getting this wrong throws at module top level and
// silently disables the whole router.
const idle = (fn) => (window.requestIdleCallback ? window.requestIdleCallback(() => fn()) : setTimeout(fn, 1));

// A finger does not hover, so on a phone the first visit to every page waited
// for the server. The pages behind a link inside [data-warm] are fetched before
// anybody presses it: one at a time, while the tab is idle, each once. They are
// then in CACHE and as fresh as anything in it. It is the application that says
// where, because it is the application's server that draws them: a menu, the
// rows of a table, and not every link there is.
//
// Not in a tab nobody is looking at. A change is heard by every tab there is,
// and one save would have each of them ask for a whole menu.
const WARM = new Set();
let warming = false; // every navigation asks; the round already going answers
function warmNext() {
  if (warming || document.hidden || frugal()) return;
  for (const a of document.querySelectorAll("[data-warm] a[href], a[data-warm][href]")) {
    const url = spaTarget(a);
    if (!shouldPrefetch(url) || WARM.has(url) || CACHE.has(url)) continue;
    // The renderer is on its way, and as data this page is a twelfth of the
    // size: 1.2 KB where its markup was 14.8. loadWasm calls again.
    if (wasmPromise && !wasmReady && wasmCandidate(new URL(url, location.origin).pathname)) continue;
    WARM.add(url);
    warming = true;
    Promise.resolve(prefetch(url)).finally(() => {
      warming = false;
      idle(warmNext);
    });
    return;
  }
}

document.addEventListener("visibilitychange", () => idle(warmNext));

// Pull the WASM renderer down only for users heading into /fast — it is far too
// big to put on the critical path of a content page.
idle(() => {
  if (CONFIG.preload || wasmCandidate(location.pathname)) loadWasm();
  warmNext();
});
document.addEventListener("pointerover", (e) => {
  const a = e.target.closest?.("a[href]");
  if (a && wasmCandidate(new URL(a.href, location.origin).pathname)) loadWasm();
}, { passive: true });


// ---------------------------------------------------------------------------
// Scroll restoration. The browser's own restoration assumes a document load;
// with innerHTML swaps it either does nothing or fires at the wrong moment, so
// take it over: remember the position before leaving, restore it on
// back/forward, and start at the top on a new navigation.
// ---------------------------------------------------------------------------

if ("scrollRestoration" in history) history.scrollRestoration = "manual";

const rememberScroll = () =>
  history.replaceState({ ...(history.state || {}), scroll: window.scrollY }, "");

// The page in #outlet, as a URL without its hash. A step between two sections
// of one page changes the hash and fires popstate exactly as leaving the page
// does, and this is what tells them apart.
let shown = location.pathname + location.search;

// Where a page starts: the offset asked for, else the element the hash names,
// else the top.
function scrollIn(restore, hash) {
  let id = hash.slice(1);
  try {
    id = decodeURIComponent(id);
  } catch { /* "#100%" is a legal hash and not a legal encoding */ }
  const target = restore == null && id && document.getElementById(id);
  if (target) target.scrollIntoView();
  else window.scrollTo(0, restore ?? 0);
}

// ---------------------------------------------------------------------------
// Progress bar, shown only after a delay. A bar that flashes on every fast
// navigation reads as jank; one that never appears makes a slow link feel
// broken. Turbo uses 500ms.
// ---------------------------------------------------------------------------

const PROGRESS_AFTER = 500;
let progressTimer = null;
const bar = document.createElement("div");
bar.className = "progress";
bar.hidden = true;
document.body.appendChild(bar);

function progressStart() {
  clearTimeout(progressTimer);
  progressTimer = setTimeout(() => {
    bar.hidden = false;
    bar.classList.add("running");
  }, PROGRESS_AFTER);
}

function progressDone() {
  clearTimeout(progressTimer);
  bar.hidden = true;
  bar.classList.remove("running");
}

// ---------------------------------------------------------------------------
// <head> merging. A fragment carries its page's head in an inert
// <template data-head>; the shell's own tags are marked once at boot so page
// tags can be swapped out without touching them.
// ---------------------------------------------------------------------------

(function markShellHead() {
  // Everything the server put between the markers belongs to the page.
  let inPage = false;
  for (const node of [...document.head.childNodes]) {
    if (node.nodeType === Node.COMMENT_NODE) {
      if (node.data === "page-head") inPage = true;
      else if (node.data === "/page-head") inPage = false;
      continue;
    }
    if (inPage && node.nodeType === Node.ELEMENT_NODE) {
      node.setAttribute("data-page-head", "");
    }
  }
})();

// The page's Go-side lifecycle hook, if it declared one. Runs after the markup
// is in the DOM, on cold load and after every client-side navigation.
function runUnmount(path) {
  if (!path) return;
  try {
    globalThis.howlUnmount?.(path);
  } catch (e) {
    console.warn("unmount hook failed:", e);
  }
}

function runMount(path) {
  try {
    globalThis.howlMount?.(path, outlet);
  } catch (e) {
    console.warn("mount hook failed:", e);
  }
}

function splitHead(html) {
  const m = html.match(/^<template data-head>([\s\S]*?)<\/template>/);
  return m ? { head: m[1], body: html.slice(m[0].length) } : { head: "", body: html };
}

// A page's head is applied in two steps, and the split is the whole point.
//
// Doing it in one — remove the old tags, add the new ones, swap the body on the
// next line — paints the incoming markup before its stylesheet has loaded, and
// after the outgoing one has been thrown away. The result is a frame of one
// page's DOM wearing another page's styles: the content is instant and the
// layout arrives late, which reads as the navigation being slow when in fact it
// was too fast.
//
// So: load the incoming stylesheets first, with the outgoing page still on
// screen and still styled, and only then remove the old head and swap. Nothing
// is ever painted unstyled, and a page with no stylesheet of its own — most
// pages — takes no extra frame at all, because preloadHead returns null and the
// swap stays synchronous.
let headGeneration = 0;

// A stylesheet that never answers must not strand the navigation. 300ms is
// longer than a cache hit (~0ms) and than a warm CDN, and short enough that a
// broken one degrades to the old flash rather than to a hang.
const HEAD_TIMEOUT = 300;

function parseHead(html) {
  const gen = String(++headGeneration);
  const out = { gen, title: null, blocking: [], rest: [] };
  if (!html) return out;
  const tpl = document.createElement("template");
  tpl.innerHTML = html;
  for (const node of [...tpl.content.children]) {
    // <title> is set as a property, never appended: a second title element in
    // the document is ignored by the browser, which keeps the first.
    if (node.tagName === "TITLE") {
      out.title = node.textContent;
      continue;
    }
    node.setAttribute("data-page-head", gen);
    const blocks = node.tagName === "LINK" && node.rel === "stylesheet";
    (blocks ? out.blocking : out.rest).push(node);
  }
  return out;
}

// A //howl:public page painted from app.public.css, written into the document,
// and its full stylesheet is here with a media that matches nothing: fetched
// last, blocking nothing. It comes on at `load`, when the paint it would have
// delayed has happened — or earlier, for a visitor who is already leaving for a
// page that needs it.
//
// Returns the sheets that are still on their way.
const LATE = [...document.querySelectorAll("link[data-howl-late]")];
function applyLate() {
  return LATE.splice(0).filter((link) => {
    link.media = "all";
    return !link.sheet;
  });
}
if (document.readyState === "complete") applyLate();
else addEventListener("load", applyLate, { once: true });

// The whole application's styles, not one page's: swapping without them shows
// the next page unstyled for as long as they take, so they get longer.
const LATE_TIMEOUT = 3000;

const settled = (node) =>
  new Promise((done) => {
    node.addEventListener("load", done, { once: true });
    node.addEventListener("error", done, { once: true }); // a 404 must not block the nav
  });

// Appends the incoming stylesheets and resolves when they have loaded. Returns
// null when there is nothing to wait for, so the caller can stay synchronous.
function preloadHead(incoming) {
  const late = applyLate();
  if (!incoming.blocking.length && !late.length) return null;
  const loaded = [...late, ...incoming.blocking].map(settled);
  for (const node of incoming.blocking) document.head.appendChild(node);
  return Promise.race([
    Promise.all(loaded),
    new Promise((r) => setTimeout(r, late.length ? LATE_TIMEOUT : HEAD_TIMEOUT)),
  ]);
}

// Removes the outgoing page's head and applies the rest of the incoming one.
// Called in the same turn as the body swap, so the two are one visual step.
function commitHead(incoming) {
  for (const el of document.head.querySelectorAll("[data-page-head]")) {
    // Anything not from this navigation: the previous page's tags, and the
    // server-rendered ones marked at boot with an empty value.
    if (el.getAttribute("data-page-head") !== incoming.gen) el.remove();
  }
  for (const node of incoming.rest) document.head.appendChild(node);
  if (incoming.title !== null) document.title = incoming.title;
}

// ---------------------------------------------------------------------------
// View transitions. Declared in markup, styled in CSS, resolved here.
//
//   <a href="/x" data-transition-slide-left>   slide, per link
//   <html data-transition-fade>                a default for every navigation
//   <a href="/y" data-transition-none>         opt this one link back out
//
// Nearest declaration wins, so a global default on <html> is overridable per
// link. Nothing animates unless something asks for it: an unstyled browser
// default fade on every navigation is the framework making a design decision
// it has no business making.
//
// The name reaches CSS two ways — `types` for browsers that have it, and a
// data attribute on <html> for those that shipped view transitions first.
// ---------------------------------------------------------------------------

const REDUCE_MOTION = matchMedia("(prefers-reduced-motion: reduce)");
const OPPOSITE = { left: "right", right: "left", up: "down", down: "up" };
const PREFIX = "data-transition-";

const VT_TYPES = (() => {
  try {
    return CSS.supports("selector(:active-view-transition-type(x))");
  } catch {
    return false;
  }
})();

// "data-transition-slide-left" -> "slide-left". First one wins; declaring two
// on one element is a typo, not a composition.
function transitionOn(el) {
  for (const { name } of el.attributes) {
    if (name.startsWith(PREFIX)) return name.slice(PREFIX.length);
  }
  return null;
}

function resolveTransition(el) {
  // A reduced-motion request is not a preference to weigh against the author's
  // — it wins outright, which is why this is checked before anything else.
  if (REDUCE_MOTION.matches) return null;
  for (let n = el; n; n = n.parentElement) {
    const t = transitionOn(n);
    if (t) return t === "none" ? null : t;
  }
  return null;
}

// Back should undo what forward did, or the history stack feels like it only
// moves one way. Only the direction flips; the style stays put.
function reverse(name) {
  if (!name) return name;
  const cut = name.lastIndexOf("-");
  const dir = cut < 0 ? "" : name.slice(cut + 1);
  return OPPOSITE[dir] ? name.slice(0, cut + 1) + OPPOSITE[dir] : name;
}

function runTransition(name, swap) {
  if (!name || !document.startViewTransition) return swap();

  const root = document.documentElement;
  root.dataset.howlTransition = name;
  // Only clear what we set: a navigation that starts mid-transition has already
  // overwritten this, and clearing it then would strip the live one's styling.
  const clear = () => {
    if (root.dataset.howlTransition === name) delete root.dataset.howlTransition;
  };

  try {
    const vt = VT_TYPES
      ? document.startViewTransition({ update: swap, types: [name] })
      : document.startViewTransition(swap);
    vt.updateCallbackDone.catch(swap);
    vt.finished.then(clear, clear);
  } catch {
    clear();
    swap();
  }
}

function applyFragment(url, entry, push, restore, transition, replace, hash = "") {
  // Record the outgoing page's scroll on ITS history entry before pushing the
  // new one, otherwise the offset lands on the wrong entry. A replace throws
  // the outgoing entry away, so there is nothing to remember.
  if (push) {
    if (replace) {
      history.replaceState({ url }, "", url + hash);
    } else {
      rememberScroll();
      history.pushState({ url }, "", url + hash);
    }
  }
  shown = url;

  // View transitions are a nicety; the swap is the contract. A transition that
  // aborts (rapid clicks, hidden tab) never invokes its callback, which would
  // silently leave the old DOM on screen — so always have a fallback path, and
  // guard against running the swap twice.
  let done = false;
  // Waiting on a stylesheet is the one thing here that yields, so a newer
  // navigation can start mid-swap. It must not then be overwritten by this one.
  const mine = seq;

  const swap = async () => {
    if (done) return;
    done = true;

    const { head, body } = splitHead(entry.html);
    const incoming = parseHead(head);
    // Load the incoming page's stylesheets while the outgoing page is still on
    // screen and still styled. Null — no stylesheet of its own — keeps this
    // whole function synchronous, which is the common case.
    const ready = preloadHead(incoming);
    if (ready) {
      await ready;
      if (seq !== mine) return; // a newer navigation won while we waited
    }

    // Tear the outgoing page down before its DOM disappears.
    runUnmount(outlet.dataset.route);
    commitHead(incoming);
    outlet.innerHTML = body;
    // The route, as the server writes it: Back to the page a file server first
    // answered at /about/ is a visit to /about.
    outlet.dataset.route = canonical(new URL(url, location.origin).pathname);
    hydrate(outlet);
    runMount(outlet.dataset.route);
    // Again, now that the incoming markup exists: the first call updated the
    // links that survive a navigation, this one updates the links that arrived
    // with the fragment.
    markActive();
    // Anything that lives outside #outlet and cares where the user is now.
    // markActive is the framework's own use of this; an application script that
    // paints persistent chrome has had no way to know a navigation happened,
    // because nothing outside the outlet is re-rendered. Dispatched after the
    // markup is in the DOM and after Mount, so a listener sees the finished page.
    document.dispatchEvent(new CustomEvent("howl:navigate", {
      detail: { path: outlet.dataset.route, url },
    }));
    // Must happen AFTER the content exists: startViewTransition defers this
    // callback, so scrolling outside it targets the old, possibly shorter DOM
    // and the browser clamps the offset to 0.
    scrollIn(restore, hash);
    idle(warmNext); // links this page brought with it
  };
  runTransition(transition, swap);
  if (entry.title && !/<title/i.test(entry.html)) document.title = entry.title;
  // Immediately, on the links outside #outlet: the nav should light up the
  // moment the URL changes, not when the content lands.
  markActive();
}

async function navigate(to, { push = true, restore = null, transition = null, replace = false, fresh = false } = {}) {
  // The hash is the browser's half of a URL: it belongs in the address bar and
  // decides where the page starts, and is no part of what is fetched or cached.
  const cut = to.indexOf("#");
  const url = cut < 0 ? to : to.slice(0, cut);
  const hash = cut < 0 ? "" : to.slice(cut);
  // A re-render of the page the caller is already on, not a navigation to it.
  //
  // The prefetch cache serves an entry younger than FRESH_MS without asking the
  // server, which is right for a link and wrong for the navigation that follows
  // a mutation: the application has just changed the thing the page describes,
  // and the cached fragment is by definition the state before the change. An
  // application doing form -> endpoint -> re-render sees its own writes vanish
  // for fifteen seconds and then appear.
  if (fresh) forget();
  // The tab has outlived its build: a swap would render the new server's
  // fragment with the old wasm, app.js and config. Load the document instead.
  if (stale) {
    location.href = to;
    return;
  }
  // A .raw route is its own document. spaTarget already declines to intercept a
  // link to one, but howl.navigate() and a restored history entry both arrive
  // here without passing through it.
  if (isRawRoute(new URL(url, location.origin).pathname)) {
    location.href = to;
    return;
  }

  const mine = ++seq;
  const t0 = performance.now();
  const span = startTrace(canonical(new URL(url, location.origin).pathname));

  // Local render: the component runs in the browser. Zero bytes, zero RTT, and
  // unlike the prefetch cache this works for routes never visited before.
  if (isLocal(url)) {
    const local = await renderLocally(url);
    if (seq !== mine) return; // a newer navigation won the race
    if (local) {
      applyFragment(url, local, push, restore, transition, replace, hash);
      const ms = performance.now() - t0;
      navLog && (navLog.textContent =
        `wasm render → ${url} · ${ms.toFixed(1)} ms · 0 bytes · server not contacted`);
      finish(span, "wasm", ms, 0);
      return;
    }
    // Not loaded yet: serve this navigation from the server and start the
    // download so the next one is local. Hovering a link warms it too, but a
    // keyboard user, a programmatic howl.navigate() and a touch tap all arrive
    // here without a pointerover ever having fired.
    loadWasm();
    warmData(url);
  }

  // This visit is the server's if the renderer is not here yet; the next is not.
  if (isView(url)) loadWasm();

  // Cache hit: render now, no network on the critical path.
  const hit = CACHE.get(url);
  if (hit) {
    applyFragment(url, hit, push, restore, transition, replace, hash);
    const age = performance.now() - hit.at;
    const ms = performance.now() - t0;
    navLog && (navLog.textContent =
      `precached nav → ${url} · ${ms.toFixed(1)} ms · 0 RTT` +
      (age > FRESH_MS ? " · revalidating…" : ""));
    finish(span, "cached", ms, hit.html ? hit.html.length : 0);
    // Stale-while-revalidate: refresh in the background, only re-swap if the
    // user is still on this route and the server actually returned something new.
    if (age > FRESH_MS) {
      CACHE.delete(url);
      const latest = await prefetch(url);
      // An innerHTML swap destroys focus, caret position, scroll and any typed
      // input. If the user is mid-interaction, keep the stale DOM — this is the
      // structural limit of swap-based rendering, and where a real VDOM wins.
      const busy = outlet.contains(document.activeElement) &&
        /^(INPUT|TEXTAREA|SELECT)$/.test(document.activeElement.tagName);
      if (busy) {
        navLog && (navLog.textContent = `precached nav → ${url} · 0 RTT · revalidation deferred (input focused)`);
      } else if (latest && !latest.location && !latest.url && seq === mine &&
                 location.pathname + location.search === url && latest.html !== hit.html) {
        // Deliberately untransitioned: this is a background refresh of the page
        // the user is already looking at, and animating it would read as a
        // navigation they did not perform.
        applyFragment(url, latest, false, window.scrollY, null);
        navLog && (navLog.textContent = `precached nav → ${url} · 0 RTT · revalidated in background`);
      }
    }
    return;
  }

  // A same-page re-render is not a navigation, so it does not get navigation
  // chrome. Dimming the outlet to 55% and swapping the cursor to `progress`
  // for the ~10ms an in-flight fragment takes on loopback reads as the page
  // reloading on every click — which is what the caller was avoiding by using
  // a fragment swap in the first place.
  const chrome = !fresh;
  if (chrome) {
    document.body.classList.add("loading");
    progressStart();
  }
  try {
    const entry = await prefetch(url);
    if (seq !== mine) return; // a newer navigation won the race
    if (!entry) throw new Error("fetch failed");
    if (entry.location) {
      location.href = entry.location; // the server asked for a document load
      return;
    }
    const landed = entry.url || url;
    if (stale || isRawRoute(new URL(landed, location.origin).pathname)) {
      location.href = landed; // a newer build, or redirected to a page that is its own document
      return;
    }
    applyFragment(landed, entry, push, restore, transition, replace, hash);
    const ms = performance.now() - t0;
    navLog && (navLog.textContent =
      `cold nav → ${landed} · fragment ${entry.html.length} B · ${Math.round(ms)} ms (paid the RTT)`);
    finish(span, "fragment", ms, entry.html.length);
  } catch {
    location.href = to; // any failure degrades to a normal page load
  } finally {
    if (chrome && seq === mine) {
      document.body.classList.remove("loading");
      progressDone();
    }
  }
}

// ---------------------------------------------------------------------------
// Reporting. The server has the half of the navigation it served; this is the
// half it cannot see — how long the swap took, and the navigations that never
// reached it at all. A wasm render is invisible to the server by construction,
// so without this the fastest path in the framework is the one with no
// evidence for it.
//
// The rows carry the navigation's own trace and span ids, and the endpoint
// creates a span with exactly those — so the request the server already
// recorded, which arrived as this span's child, nests underneath it. No
// browser SDK: one POST of a small array, coalesced.
// ---------------------------------------------------------------------------
const REPORT_AFTER = 5000; // a batch waits this long for company
let pending = [];
let reportTimer = null;

function finish(span, mode, ms, bytes) {
  if (!span) return;
  trace = null; // nothing after this belongs to the navigation
  document.dispatchEvent(new CustomEvent("howl:navigated", {
    detail: { path: span.path, mode, ms, bytes, traceId: span.id, spanId: span.span },
  }));
  if (!CONFIG.telemetry) return;
  pending.push({ path: span.path, mode, ms: Math.round(ms * 100) / 100, bytes, traceId: span.id, spanId: span.span });
  if (!reportTimer) reportTimer = setTimeout(report, REPORT_AFTER);
}

function report() {
  clearTimeout(reportTimer);
  reportTimer = null;
  if (!pending.length || !CONFIG.telemetry) return;
  const body = JSON.stringify({ navigations: pending });
  pending = [];
  // sendBeacon survives the document being torn down, which is the case that
  // matters: the last navigation before someone closes the tab is the one
  // they were looking at when it went wrong. It is also fire-and-forget, so a
  // telemetry endpoint that is down cannot slow a page down.
  if (navigator.sendBeacon && navigator.sendBeacon(CONFIG.telemetry, new Blob([body], { type: "application/json" }))) return;
  fetch(CONFIG.telemetry, { method: "POST", body, headers: { "Content-Type": "application/json" }, keepalive: true })
    .catch(() => {});
}

// A document that is going away reports what it has. pagehide and not unload,
// for the same reason the dev client uses it: unload makes a document
// ineligible for the back/forward cache.
addEventListener("pagehide", report);

// Any same-origin link in the document, not just the header — a sidebar or a
// breadcrumb lives outside #outlet, so nothing re-renders it on navigation and
// its active state would otherwise stay frozen on the first page visited.
//
// Two things are set, because two different stylesheets want different things:
// the `.active` class for plain CSS, and `aria-current="page"` for utility CSS
// that targets it (Tailwind's `aria-[current=page]:` variant) — and which is
// also what a screen reader announces. The server should render the same
// attribute on a cold load so the first paint agrees with every paint after it.
//
// A link is current when the path matches OR when the page sits underneath it,
// so a sidebar entry for /logs stays lit on /logs/42. That mirrors
// router.Under(ctx, prefix), which is what the server uses — the two halves
// disagreeing about which link is current is a bug you only see mid-navigation.
// "/" is excluded from the prefix rule, or it would be current everywhere.
// The rule is router.Under's: a link is active on its own path and on every
// path below it, so a section link in the header stays lit across the section.
// `data-active="exact"` is router.Current's: its own path only, which is what a
// tab bar wants — on /dashboard/metrics the Overview tab at /dashboard is a
// sibling, not a parent. A link has to use the same rule on both sides: the
// server paints the first frame, this repaints it at boot, and the toy app's
// tabs once showed one active tab and then two. test/e2e holds it now.
function markActive() {
  const here = canonical(location.pathname); // a file server's /about/ is /about
  for (const a of document.querySelectorAll("a[href]")) {
    let path;
    try {
      const u = new URL(a.href, location.origin);
      if (u.origin !== location.origin) continue;
      path = u.pathname;
    } catch {
      continue;
    }
    const exact = a.dataset.active === "exact";
    const on = path === here || (!exact && path !== "/" && here.startsWith(path.replace(/\/$/, "") + "/"));
    a.classList.toggle("active", on);
    if (on) a.setAttribute("aria-current", "page");
    else a.removeAttribute("aria-current");
  }
}

document.addEventListener("click", (e) => {
  if (e.defaultPrevented || e.button !== 0) return;
  if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
  const a = e.target.closest("a[href]");
  const href = spaTarget(a);
  if (!href) return;
  const { hash } = new URL(a.href);
  // A section of the page on screen. The browser scrolls to it, moves focus's
  // starting point there and matches :target, none of which pushState does.
  if (hash && href === shown) {
    rememberScroll();
    return;
  }
  e.preventDefault();
  if (new URL(href, location.origin).href === location.href) return;
  cancelIntent();
  navigate(href + hash, { transition: resolveTransition(a) });
});

addEventListener("popstate", (e) => {
  cancelIntent();
  const url = location.pathname + location.search;
  const restore = e.state?.scroll;
  if (url === shown) {
    scrollIn(restore, location.hash);
    return;
  }
  // No link to read the intent from, so a back/forward step takes the document
  // default — played backwards.
  navigate(url + location.hash, {
    push: false,
    restore,
    transition: reverse(resolveTransition(document.documentElement)),
  });
});

// ---------------------------------------------------------------------------
// Morph. Element.Render on the Go side used to be innerHTML: correct, and it
// threw away every node in the region — focus, selection, scroll, a checkbox
// mid-toggle. This reconciles the existing DOM to the new markup instead. A
// node of the same kind at the same position is updated in place; an element
// with a data-key or an id is found wherever it moved to and moved, not
// rebuilt; the element the user is typing into keeps its value. What is left
// over is removed.
//
// Not a virtual DOM: there is no component tree and no state above the DOM,
// only the markup the server would have produced, applied as a diff. Living
// here rather than in Go because a diff is thousands of small DOM calls, and
// each one across the wasm boundary costs more than the work it does.
// ---------------------------------------------------------------------------
const keyOf = (n) => (n.nodeType === 1 ? n.getAttribute("data-key") || n.id || null : null);
const sameKind = (a, b) => a.nodeType === b.nodeType && (a.nodeType !== 1 || a.tagName === b.tagName);

function morph(target, html) {
  const tpl = document.createElement("template");
  tpl.innerHTML = html;
  morphChildren(target, tpl.content);
}

// Row transitions are opt-in per container with data-animate-rows. An
// inserted element carries data-entering for one frame, so a CSS transition
// from that state plays on the way in; a removed one carries data-leaving and
// stays in the document until its transition ends (or 400ms, whichever comes
// first), then goes. A leaving node is invisible to the diff — not matched,
// not counted, not removed twice — so a row deleted and re-added while it is
// still fading is a new row beside a fading one, not a resurrected one.
const leaving = (n) => n.nodeType === 1 && n.hasAttribute("data-leaving");

function enter(node) {
  node.setAttribute("data-entering", "");
  // Two frames: the first paints the entering state, the second removes it so
  // the transition has somewhere to go. One frame and the browser coalesces
  // set-and-remove into nothing. The timer is for a tab that is not visible,
  // where frames do not fire at all: the row must not stay at opacity 0
  // until the user comes back to look at it.
  const done = () => node.removeAttribute("data-entering");
  requestAnimationFrame(() => requestAnimationFrame(done));
  setTimeout(done, 100);
}

function leave(node) {
  node.setAttribute("data-leaving", "");
  const done = () => node.remove();
  node.addEventListener("transitionend", done, { once: true });
  node.addEventListener("animationend", done, { once: true });
  setTimeout(done, 400); // a row with no transition declared must still go
}

function morphChildren(oldParent, newParent) {
  const animate = oldParent.nodeType === 1 && oldParent.hasAttribute("data-animate-rows");
  const keyed = new Map();
  for (const c of oldParent.childNodes) {
    if (leaving(c)) continue;
    const k = keyOf(c);
    if (k && !keyed.has(k)) keyed.set(k, c);
  }
  // cursor is the old node at the position being filled. A match that is the
  // cursor advances it; a match found elsewhere is moved in front of it; a new
  // node is inserted in front of it. Whatever is still at or after the cursor
  // when the incoming list is exhausted was not wanted.
  let cursor = oldParent.firstChild;
  for (const incoming of [...newParent.childNodes]) {
    while (cursor && leaving(cursor)) cursor = cursor.nextSibling;
    const k = keyOf(incoming);
    let match = null;
    if (k) {
      if (keyed.has(k)) {
        match = keyed.get(k);
        keyed.delete(k);
      }
    } else if (cursor && !keyOf(cursor) && sameKind(cursor, incoming)) {
      match = cursor;
    }
    if (!match) {
      oldParent.insertBefore(incoming, cursor); // adopts the template's node
      if (animate && incoming.nodeType === 1) enter(incoming);
      continue;
    }
    if (match === cursor) cursor = cursor.nextSibling;
    else oldParent.insertBefore(match, cursor);
    morphNode(match, incoming);
  }
  while (cursor) {
    const next = cursor.nextSibling;
    if (leaving(cursor)) {
      // already on its way out
    } else if (animate && cursor.nodeType === 1) {
      leave(cursor);
    } else {
      oldParent.removeChild(cursor);
    }
    cursor = next;
  }
}

function morphNode(old, incoming) {
  if (old.nodeType !== 1) {
    if (old.nodeValue !== incoming.nodeValue) old.nodeValue = incoming.nodeValue;
    return;
  }
  for (const a of [...old.attributes]) {
    if (!incoming.hasAttribute(a.name)) old.removeAttribute(a.name);
  }
  for (const a of incoming.attributes) {
    if (old.getAttribute(a.name) !== a.value) old.setAttribute(a.name, a.value);
  }
  syncProps(old, incoming);
  morphChildren(old, incoming);
}

// Attributes are the markup; these properties are the live state the markup
// describes, and a changed attribute does not move them once the user has.
// The value of the element being typed into is left alone — that is the one
// piece of state the DOM owns and the markup does not.
function syncProps(old, incoming) {
  const typing = old === document.activeElement;
  switch (old.tagName) {
    case "INPUT":
      if (old.type === "checkbox" || old.type === "radio") {
        if (old.checked !== incoming.checked) old.checked = incoming.checked;
      } else if (!typing && old.value !== incoming.value) old.value = incoming.value;
      break;
    case "TEXTAREA":
      if (!typing && old.value !== incoming.value) old.value = incoming.value;
      break;
    case "SELECT":
      if (!typing && old.value !== incoming.value) old.value = incoming.value;
      break;
    case "OPTION":
      if (old.selected !== incoming.selected) old.selected = incoming.selected;
      break;
  }
}

// ---------------------------------------------------------------------------
// Public API. Everything an application — or Go running in wasm, through
// core/dom — is allowed to call. Anything above this line is internal.
//
//   howl.navigate("/dashboard", { replace: true })
//   howl.prefetch("/reports/2024")
//   howl.forget()                              // something changed elsewhere
//   howl.island("counter", (el, props) => { … })
// ---------------------------------------------------------------------------

globalThis.howl = {
  navigate(url, opts = {}) {
    return navigate(String(url), {
      transition: opts.transition || null,
      replace: Boolean(opts.replace),
      restore: typeof opts.scroll === "number" ? opts.scroll : null,
      // Skip the prefetch cache for this one. What it is for is re-rendering
      // the current page after a write, where a cached fragment is guaranteed
      // to be the state before it.
      fresh: Boolean(opts.fresh),
    });
  },
  prefetch(url) {
    prefetch(String(url));
  },
  // What a fresh navigation does by itself, for a change nobody navigates
  // after: a socket says somebody else saved.
  forget,
  island: register,
  hydrate,
  // The current navigation's traceparent, for a fetch made from Go: core/dom
  // sends it so a page's own request joins the navigation that caused it.
  // Empty between navigations.
  traceparent,
  // morph(el, html): reconcile el's children to html. What Element.Render in
  // Go calls; usable from an island for the same reason.
  morph,
  config: CONFIG,
};

hydrate(document);

// Also at boot, not only after a navigation: a shell that renders its own
// active state and one that leaves it to the client should look identical on
// the first paint.
markActive();

// Only routes marked client or declaring a lifecycle hook need Go in the
// browser. Server-only applications publish an empty WASM_ROUTES list and must
// not pay for (or 404 on) wasm_exec.js and views.wasm.
//
// On a qualifying cold load the binary may still be downloading when the DOM
// is ready, so the mount hook waits for the shared promise.
if (wasmCandidate(location.pathname)) {
  // Compiling Go's WASM runtime is substantial work. Let the cold SSR page
  // paint and remain responsive first; pointer intent still starts it sooner
  // when the user heads toward a client route.
  idle(() => loadWasm().then(() => runMount(location.pathname.replace(/(.)\/$/, "$1"))));
}
