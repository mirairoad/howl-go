// The SPA path: what app.js does for a route the wasm build renders. The
// renderer itself is a stub — the contract app.js has with it is three globals
// and one JSON envelope, and that is what these tests pin down. The real
// binary is driven in test/e2e; the Go half's render context in wasm/render.
import { test } from "node:test";
import assert from "node:assert/strict";
import { boot, fragment } from "./harness.mjs";

const json = (v, headers = {}) =>
  new Response(JSON.stringify(v), { headers: { "Content-Type": "application/json", "X-Howl-Build": "b1", ...headers } });

// A wasm route table with a static and a dynamic pattern, a renderer that
// echoes the route so a test can see which one it drew, and a ledger of every
// call across the boundary.
function spa({ path = "/dashboard", config = {}, fetch: handler, render, mount, unmount, outlet } = {}) {
  const calls = { render: [], mount: [], unmount: [] };
  const b = boot({
    path,
    outlet,
    config: { wasm: ["/dashboard", "/dashboard/{tab}"], bootstrap: { viewer: "leo" }, ...config },
    fetch: handler ?? (() => fragment("server", `<p data-server>server</p>`)),
    wasm: {
      render: (route, payload) => {
        calls.render.push({ route, payload });
        return render ? render(route, payload) : `<template data-head><title>${route}</title></template><h1 data-local>${route}</h1>`;
      },
      mount: (p) => {
        calls.mount.push(p);
        mount?.(p);
      },
      unmount: (p) => {
        calls.unmount.push(p);
        unmount?.(p);
      },
    },
  });
  return { ...b, calls };
}

const partials = (fetches) => fetches.filter((f) => f.init.headers?.["X-Partial"] === "1").map((f) => f.url);

test("a navigation to a wasm route is rendered locally: no fragment fetched, head merged, event fired", async () => {
  const s = spa();
  await s.ready();
  const seen = [];
  s.document.addEventListener("howl:navigate", (e) => seen.push(e.detail.path));

  await s.howl.navigate("/dashboard/metrics");

  const outlet = s.document.getElementById("outlet");
  assert.equal(outlet.querySelector("[data-local]")?.textContent, "/dashboard/metrics");
  assert.equal(outlet.dataset.route, "/dashboard/metrics");
  assert.equal(s.document.title, "/dashboard/metrics", "the wasm head template is merged like the server's");
  assert.equal(s.window.location.pathname, "/dashboard/metrics");
  assert.deepEqual(partials(s.fetches), [], "0 bytes: the server was not asked for markup");
  assert.deepEqual(seen, ["/dashboard/metrics"]);
  assert.equal(s.navigations.length, 0);
});

test("the renderer is handed {bootstrap, routeData}: the document's bootstrap and the route's own data", async () => {
  const s = spa({
    config: { wasm: ["/dashboard", "/blog/{id}"], pages: { "/blog/{id}": "/api/article" }, data: "/api/shared" },
    fetch: (url) => (url === "/api/article" ? json({ article: 1 }) : json({ shared: 1 })),
  });
  await s.ready();

  await s.howl.navigate("/blog/hello");
  await s.howl.navigate("/blog/world");
  await s.howl.navigate("/dashboard");

  const [a, b, c] = s.calls.render;
  assert.deepEqual(a.payload, { bootstrap: { viewer: "leo" }, routeData: { article: 1 } }, "a dynamic route resolves its pages entry");
  assert.deepEqual(b.payload.routeData, { article: 1 });
  assert.deepEqual(c.payload, { bootstrap: { viewer: "leo" }, routeData: { shared: 1 } }, "a route without its own entry gets the shared data");
  const hits = (u) => s.fetches.filter((f) => f.url === u).length;
  assert.equal(hits("/api/article"), 1, "two routes on one endpoint cost one request");
  assert.equal(hits("/api/shared"), 1, "the shared endpoint was warmed once, at load");
});

test("a data endpoint that fails hands the renderer {} and is asked again next time", async () => {
  let attempts = 0;
  const s = spa({
    config: { wasm: ["/blog/{id}"], pages: { "/blog/{id}": "/api/article" } },
    path: "/blog/first",
    fetch: () => (++attempts === 1 ? new Response("boom", { status: 500 }) : json({ article: 1 })),
  });
  await s.ready();

  await s.howl.navigate("/blog/a");
  assert.deepEqual(s.calls.render.at(-1).payload.routeData, {}, "the page decides what empty means; the renderer is not taken down");
  await s.howl.navigate("/blog/b");
  assert.equal(attempts, 2, "a failure is not cached");
  assert.deepEqual(s.calls.render.at(-1).payload.routeData, { article: 1 });
});

test("a renderer that declines a route lets the server answer", async () => {
  const s = spa({ render: () => "" });
  await s.ready();
  await s.howl.navigate("/dashboard/metrics");
  assert.deepEqual(partials(s.fetches), ["/dashboard/metrics"]);
  assert.ok(s.document.getElementById("outlet").querySelector("[data-server]"), "the server fragment was swapped in");
});

test("before the renderer is loaded a wasm route is served by the server, and the load starts", async () => {
  // Booted on a plain page: nothing has loaded wasm yet, and this navigation
  // arrives without a pointerover — a keyboard user, a howl.navigate() call.
  const s = spa({ path: "/" });
  assert.equal(typeof s.window.howlRender, "undefined");

  await s.howl.navigate("/dashboard");
  assert.deepEqual(partials(s.fetches), ["/dashboard"], "served from the server");
  assert.ok(s.document.getElementById("outlet").querySelector("[data-server]"));
  await s.tick(5); // the exec shim "loads" on a timer; the binary is fetched after it
  assert.ok(s.fetches.some((f) => f.url.endsWith("views.wasm")), "and the binary download began");

  await s.ready();
  await s.howl.navigate("/dashboard/metrics");
  assert.deepEqual(partials(s.fetches), ["/dashboard"], "the next one is local");
  assert.ok(s.document.getElementById("outlet").querySelector("[data-local]"));
});

test("unmount runs on the outgoing page before its DOM goes; mount on the incoming after it arrives; once each", async () => {
  const outletAt = (s) => s.document.getElementById("outlet").textContent;
  const seen = [];
  let s;
  s = spa({
    outlet: `<p>overview</p>`,
    unmount: (p) => seen.push(["unmount", p, outletAt(s)]),
    mount: (p) => seen.push(["mount", p, outletAt(s)]),
  });
  await s.ready();
  // The cold load mounts the page it landed on, after the renderer is up.
  assert.deepEqual(seen, [["mount", "/dashboard", "overview"]]);

  await s.howl.navigate("/dashboard/metrics");
  assert.deepEqual(seen.slice(1), [
    ["unmount", "/dashboard", "overview"],
    ["mount", "/dashboard/metrics", "/dashboard/metrics"],
  ]);
});

test("a mount hook that throws does not take the navigation down", async () => {
  const s = spa({ mount: () => { throw new Error("page bug"); } });
  await s.ready();
  const done = new Promise((r) => s.document.addEventListener("howl:navigate", r, { once: true }));
  await s.howl.navigate("/dashboard/metrics");
  await done;
  assert.equal(s.document.getElementById("outlet").dataset.route, "/dashboard/metrics");
  assert.equal(s.errors.length, 0, "caught and warned, not thrown");
});

test("once local, hovering a wasm link warms its data but fetches no fragment; a plain link still prefetches", async () => {
  const s = spa({
    outlet: `<a id="w" href="/dashboard/metrics">metrics</a><a id="p" href="/about">about</a>`,
    config: { pages: { "/dashboard/{tab}": "/api/tab" } },
    fetch: (url) => (url === "/api/tab" ? json({ tab: 1 }) : fragment("About", `<h1>About</h1>`)),
  });
  await s.ready();

  // One pointer, one intent: moving to the second link cancels the first
  // link's pending timer, so each hover gets its full PREFETCH_DELAY.
  s.document.getElementById("w").dispatchEvent(new s.window.Event("pointerenter"));
  await s.tick(150);
  s.document.getElementById("p").dispatchEvent(new s.window.Event("pointerenter"));
  await s.tick(150);

  assert.deepEqual(partials(s.fetches), ["/about"], "the wasm route's HTML is pure waste now; the other is a useful head start");
  assert.equal(s.fetches.filter((f) => f.url === "/api/tab").length, 1, "its data is what hover warms");
});

test("a server-only application never asks for the binary or the exec shim", async () => {
  const s = spa({ config: { wasm: [] } });
  await s.tick(30);
  assert.equal(typeof s.window.howlRender, "undefined");
  assert.equal(s.fetches.filter((f) => /wasm/.test(f.url)).length, 0);
  assert.equal(s.document.head.querySelector("script[src]"), null);
});

test("a build id that changed lets the current local render finish, then makes the next one a full load", async () => {
  const s = spa({
    config: { pages: { "/dashboard/{tab}": "/api/tab" } },
    fetch: () => json({ tab: 1 }, { "X-Howl-Build": "b2" }),
  });
  await s.ready();

  await s.howl.navigate("/dashboard/metrics");
  assert.equal(s.navigations.length, 0, "the swap the user is looking at completes");
  assert.ok(s.document.getElementById("outlet").querySelector("[data-local]"));

  await s.howl.navigate("/dashboard/settings");
  assert.equal(s.navigations.length, 1, "the next one reloads: the binary in this tab is from the old build");
});

test("back and forward through wasm routes render locally and run the lifecycle", async () => {
  const s = spa();
  await s.ready();
  await s.howl.navigate("/dashboard/metrics");
  await s.howl.navigate("/dashboard/settings");

  const back = new Promise((r) => s.document.addEventListener("howl:navigate", r, { once: true }));
  s.window.history.back();
  await back;

  assert.equal(s.window.location.pathname, "/dashboard/metrics");
  assert.equal(s.document.getElementById("outlet").querySelector("[data-local]")?.textContent, "/dashboard/metrics");
  assert.deepEqual(partials(s.fetches), []);
  assert.deepEqual(s.calls.unmount.at(-1), "/dashboard/settings");
  assert.deepEqual(s.calls.mount.at(-1), "/dashboard/metrics");
});

// ---------------------------------------------------------------------------
// Pages with a loader (CONFIG.views): the page's own URL answers with its data.
// ---------------------------------------------------------------------------

const views = { wasm: ["/clients", "/clients/{id}"], views: ["/clients", "/clients/{id}"] };
const page = (url) => json({ bootstrap: { viewer: "ada" }, routeData: { url } });
const asksForData = (f) => f.init.headers?.["X-Howl-Data"] === "1" && f.init.headers?.["X-Partial"] === "1";

test("a page with a loader is asked for at its own URL, as data, and drawn here", async () => {
  const s = spa({ path: "/", config: { ...views, preload: true }, fetch: (url) => page(url) });
  await s.ready();
  await s.howl.navigate("/clients/7?tab=team");

  const asked = s.fetches.filter((f) => f.url === "/clients/7?tab=team");
  assert.equal(asked.length, 1);
  assert.ok(asksForData(asked[0]));
  assert.deepEqual(s.calls.render, [{ route: "/clients/7", payload: { bootstrap: { viewer: "ada" }, routeData: { url: "/clients/7?tab=team" } } }]);
  assert.equal(s.document.querySelector("#outlet [data-local]").textContent, "/clients/7");
});

test("before the renderer is here, and for a page the server draws, it is markup", async () => {
  const s = spa({ path: "/", config: views, fetch: () => fragment("server", "<p data-server>server</p>") });
  await s.howl.navigate("/clients/7");
  await s.howl.navigate("/about");
  const asked = s.fetches.filter((f) => f.url === "/clients/7" || f.url === "/about");
  assert.equal(asked.length, 2);
  assert.ok(!asked.some(asksForData));
  assert.ok(s.document.querySelector("#outlet [data-server]"));
  assert.deepEqual(s.calls.render, []);
});

test("the server may answer a request for data with markup, and that is shown", async () => {
  const s = spa({ path: "/", config: { ...views, preload: true }, fetch: () => fragment("no such client", "<p data-server>404</p>") });
  await s.ready();
  await s.howl.navigate("/clients/gone");
  assert.equal(s.document.querySelector("#outlet [data-server]").textContent, "404");
  assert.deepEqual(s.calls.render, []);
});

test("links in [data-warm] are fetched while idle, once each, and shown without asking", async () => {
  const nav = `<nav data-warm><a href="/clients">All</a><a href="/clients/7">Seven</a><a href="/about">About</a></nav><a href="/clients/8">Eight</a>`;
  const s = spa({
    path: "/", outlet: nav, config: { ...views, preload: true },
    fetch: (url, init) => (init.headers?.["X-Howl-Data"] ? page(url) : fragment("server", "<p data-server>server</p>")),
  });
  await s.ready();
  await s.tick(60);
  const asked = () => s.fetches.filter((f) => f.init.headers?.["X-Partial"]).map((f) => [f.url, asksForData(f)]);
  const once = [["/about", false], ["/clients", true], ["/clients/7", true]];
  assert.deepEqual(asked().sort(), once, "as data where the browser draws, as markup elsewhere, and not the unmarked link");

  await s.howl.navigate("/clients/7");
  assert.equal(s.document.querySelector("#outlet [data-local]").textContent, "/clients/7");
  await s.tick(30);
  assert.deepEqual(asked().sort(), once, "the click asked for nothing");
});

test("[data-warm] needs no renderer: the server's pages are fetched the same", async () => {
  const s = spa({ path: "/", outlet: `<nav data-warm><a href="/clients">All</a></nav>`, config: views });
  await s.tick(60);
  assert.deepEqual(partials(s.fetches), ["/clients"]);
  assert.ok(!s.fetches.some(asksForData));
});

test("without [data-warm] nothing is fetched before it is wanted", async () => {
  const s = spa({ path: "/", outlet: `<nav><a href="/clients">All</a><a href="/about">About</a></nav>`, config: { ...views, preload: true } });
  await s.ready();
  await s.tick(60);
  assert.deepEqual(partials(s.fetches), []);
});

// fresh: true is the navigation after a write, and the write is on more pages
// than the one it goes to.
test("after a write no page fetched before it is shown, and [data-warm] fetches them again", async () => {
  let saved = "before", slow = null;
  const s = spa({
    path: "/", outlet: `<nav data-warm><a href="/clients">All</a><a href="/slow">Slow</a></nav>`,
    config: { wasm: [], views: [] },
    fetch: async (url) => {
      const drawn = saved; // what the server knew when it was asked
      if (url === "/slow" && !slow) await new Promise((ok) => (slow = ok));
      const nav = url === "/clients/new" ? `<nav data-warm><a href="/clients">All</a></nav>` : "";
      return fragment("server", `<p data-drawn>${drawn}</p>${nav}`);
    },
  });
  const shown = () => s.document.querySelector("#outlet [data-drawn]").textContent;
  // The quiet before the next round, in test time.
  const { setTimeout: wait } = s.window;
  s.window.setTimeout = (fn, ms) => wait(fn, ms === 5000 ? 100 : ms);
  await s.tick(60);
  assert.deepEqual(partials(s.fetches), ["/clients", "/slow"], "both asked for, one not answered yet");

  saved = "after";
  await s.howl.navigate("/clients/new", { fresh: true });
  slow();
  await s.tick(20);
  await s.howl.navigate("/slow");
  assert.equal(shown(), "after", "an answer from before the write is not kept, however late it came");
  for (let i = 0; i < 4; i++) {
    await s.howl.navigate("/clients/new", { fresh: true, replace: true });
    await s.tick(40);
  }
  assert.ok(!partials(s.fetches).slice(2).includes("/clients"), "not while the writes keep coming");
  await s.tick(200);
  const asked = partials(s.fetches);
  assert.equal(asked.filter((u) => u === "/clients").length, 2, "one round after the last of them");
  await s.howl.navigate("/clients");
  assert.equal(shown(), "after");
  assert.equal(partials(s.fetches).length, asked.length, "from that round");
});

test("howl.forget() drops the pages without going anywhere", async () => {
  let saved = "before";
  const s = spa({
    path: "/", outlet: `<a href="/clients">All</a>`, config: { wasm: [], views: [] },
    fetch: () => fragment("server", `<p data-drawn>${saved}</p>`),
  });
  s.howl.prefetch("/clients");
  await s.tick(20);
  saved = "after";
  s.howl.forget();
  assert.equal(s.window.location.pathname, "/");
  await s.howl.navigate("/clients");
  assert.equal(s.document.querySelector("#outlet [data-drawn]").textContent, "after");
});

test("[data-warm] waits until the tab is looked at", async () => {
  const s = spa({ path: "/", outlet: `<nav data-warm><a href="/clients">All</a></nav>`, config: { wasm: [], views: [] } });
  let hidden = true;
  Object.defineProperty(s.document, "hidden", { configurable: true, get: () => hidden });
  await s.tick(60);
  assert.deepEqual(partials(s.fetches), []);
  hidden = false;
  s.document.dispatchEvent(new s.window.Event("visibilitychange"));
  await s.tick(60);
  assert.deepEqual(partials(s.fetches), ["/clients"]);
});

test("[data-warm] is one request at a time, whatever is clicked meanwhile", async () => {
  let open = 0, most = 0;
  const links = [1, 2, 3, 4, 5, 6].map((n) => `<a href="/p/${n}">${n}</a>`).join("");
  const s = spa({
    path: "/", outlet: `<nav data-warm>${links}</nav>`, config: views,
    fetch: async (url) => {
      if (!url.startsWith("/p/")) return fragment("other", `<nav data-warm>${links}</nav>`);
      most = Math.max(most, ++open);
      await new Promise((ok) => setTimeout(ok, 15));
      open--;
      return fragment("server", "<p>server</p>");
    },
  });
  await s.tick(10);
  await s.howl.navigate("/a");
  await s.howl.navigate("/b");
  await s.tick(250);
  assert.equal(most, 1);
  assert.equal(partials(s.fetches).filter((u) => u.startsWith("/p/")).length, 6);
});
