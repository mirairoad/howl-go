// The client router: a fragment swap, the head merge, the event chrome
// listens for, and the two cases that must become a full document load —
// a build id that changed under the tab, and a .raw route.
import { test } from "node:test";
import assert from "node:assert/strict";
import { boot, fragment } from "./harness.mjs";

test("a navigation swaps the fragment into #outlet, merges the head, and announces itself", async () => {
  const seen = [];
  const { document, howl, window, navigations } = boot({
    fetch: (url, init) => {
      assert.equal(init.headers["X-Partial"], "1", "asks for a fragment, not a document");
      return fragment("About — t", `<h1>About</h1>`);
    },
  });
  document.addEventListener("howl:navigate", (e) => seen.push(e.detail.path));

  await howl.navigate("/about");

  const outlet = document.getElementById("outlet");
  assert.equal(outlet.querySelector("h1")?.textContent, "About");
  assert.equal(outlet.dataset.route, "/about");
  assert.equal(document.title, "About — t");
  assert.equal(window.location.pathname, "/about", "pushState moved the URL");
  assert.deepEqual(seen, ["/about"]);
  assert.equal(navigations.length, 0, "no full load");
});

test("a page-owned head tag is removed on leaving instead of stacking", async () => {
  const { document, howl } = boot({
    fetch: (url) =>
      url.startsWith("/a")
        ? fragment("A", `<p>a</p>`).text().then((t) =>
            new Response(t.replace("</template>", `<meta name="description" content="a"/></template>`), {
              headers: { "X-Howl-Build": "b1" },
            }),
          )
        : fragment("B", `<p>b</p>`),
  });
  await howl.navigate("/a");
  assert.equal(document.head.querySelectorAll('meta[name="description"]').length, 1);
  await howl.navigate("/b");
  assert.equal(document.head.querySelectorAll('meta[name="description"]').length, 0);
});

test("a fragment from a newer build turns the navigation into a full document load", async () => {
  const { document, howl, navigations } = boot({
    fetch: () => fragment("About", `<h1>About</h1>`, { "X-Howl-Build": "b2" }),
  });
  await howl.navigate("/about");
  assert.equal(navigations.length, 1, "location.href was assigned");
  assert.equal(document.getElementById("outlet").querySelector("h1"), null, "the stale runtime did not swap it in");
});

test("a prefetch that sees a newer build marks the tab stale for the next navigation", async () => {
  // Hover warms a fragment long before the click. The id on that response
  // counts too: the next navigation, whatever it fetches, is a full load.
  const { howl, navigations } = boot({
    fetch: (url) => fragment("X", `<p>x</p>`, { "X-Howl-Build": url === "/hovered" ? "b2" : "b1" }),
  });
  await howl.prefetch("/hovered");
  assert.equal(navigations.length, 0, "a prefetch never reloads on its own");
  await howl.navigate("/elsewhere");
  assert.equal(navigations.length, 1);
});

test("a .raw route is its own document and is never swapped in", async () => {
  const { howl, navigations } = boot({
    config: { raw: ["/print"] },
    fetch: () => fragment("never", `<p>never</p>`),
  });
  await howl.navigate("/print");
  assert.equal(navigations.length, 1);
});

test("a click on an in-app link is intercepted; a data-no-spa link is not", async () => {
  const { document, window, navigations } = boot({
    outlet: `<a id="in" href="/about">about</a><a id="out" href="/legacy" data-no-spa>legacy</a>`,
    fetch: () => fragment("About", `<h1>About</h1>`),
  });
  // The opted-out link first: the swap that follows the other click replaces
  // the outlet, and this link with it.
  const out = new window.MouseEvent("click", { bubbles: true, cancelable: true, button: 0 });
  document.getElementById("out").dispatchEvent(out);
  assert.equal(out.defaultPrevented, false, "left to the browser");

  const inApp = new window.MouseEvent("click", { bubbles: true, cancelable: true, button: 0 });
  document.getElementById("in").dispatchEvent(inApp);
  assert.equal(inApp.defaultPrevented, true, "intercepted");
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(window.location.pathname, "/about");
  assert.equal(document.getElementById("outlet").querySelector("h1")?.textContent, "About");
  // Exactly one full navigation, and it is the browser following the
  // opted-out link — the intercepted one never reached it.
  assert.equal(navigations.length, 1);
});

// redirected marks a Response the way fetch() does after following a redirect:
// res.redirected and res.url are read-only on a constructed Response, so the
// harness defines them on the instance.
function redirected(res, url) {
  Object.defineProperty(res, "redirected", { value: true });
  Object.defineProperty(res, "url", { value: url });
  return res;
}

test("a followed redirect shows the page it landed on, under that page's URL", async () => {
  let calls = 0;
  const { document, howl, window, navigations } = boot({
    fetch: (url) => {
      calls++;
      return redirected(fragment("Sign in", `<h1>Sign in</h1>`), "http://localhost/sign-in?next=%2Fdashboard");
    },
  });
  await howl.navigate("/dashboard");

  assert.equal(document.getElementById("outlet").querySelector("h1")?.textContent, "Sign in");
  assert.equal(window.location.pathname + window.location.search, "/sign-in?next=%2Fdashboard",
    "the URL is the page on screen, not the one that redirected");
  assert.equal(navigations.length, 0, "a swap, not a full load");

  // Not cached under /dashboard: once signed in, the same link must ask again.
  await howl.navigate("/dashboard");
  assert.equal(calls, 2);
});

test("X-Howl-Location from app.Redirect turns the navigation into a document load", async () => {
  const { document, howl, navigations } = boot({
    fetch: () => new Response(null, { status: 204, headers: { "X-Howl-Location": "/sign-in", "X-Howl-Build": "b1" } }),
  });
  await howl.navigate("/dashboard");
  assert.equal(navigations.length, 1, "location.href was assigned");
  assert.equal(document.getElementById("outlet").textContent, "home", "nothing was swapped in");
});

test("a redirect that leaves the origin, or lands on a .raw route, is a document load", async () => {
  const away = boot({
    fetch: () => redirected(fragment("x", `<p>x</p>`), "https://accounts.example.com/authorize"),
  });
  await away.howl.navigate("/oauth/start");
  assert.equal(away.navigations.length, 1);

  const raw = boot({
    config: { raw: ["/print"] },
    fetch: () => redirected(fragment("x", `<p>x</p>`), "http://localhost/print"),
  });
  await raw.howl.navigate("/invoice");
  assert.equal(raw.navigations.length, 1);
});

test("active links follow router.Under by default and router.Current with data-active=exact", async () => {
  // A header link to the section and a tab bar inside it, as the toy app has —
  // outside #outlet, where a real shell keeps them, so they survive the swap.
  const { document, howl } = boot({
    path: "/dashboard/metrics",
    fetch: () => fragment("Overview", `<p>overview</p>`),
  });
  document.body.insertAdjacentHTML("afterbegin", `<a id="section" href="/dashboard">Dashboard</a>
    <nav><a id="overview" href="/dashboard" data-active="exact">Overview</a>
         <a id="metrics" href="/dashboard/metrics" data-active="exact">Metrics</a></nav>`);
  const active = () => [...document.querySelectorAll("a.active")].map((a) => a.id);

  // The boot pass ran before the links existed; a navigation re-marks everything.
  await howl.navigate("/dashboard/metrics/deeper");
  assert.deepEqual(active(), ["section"], "under /dashboard, but no tab is exactly this path");

  await howl.navigate("/dashboard/metrics");
  assert.deepEqual(active(), ["section", "metrics"], "the section is under; Overview is a sibling, not a parent");
  assert.equal(document.getElementById("overview").getAttribute("aria-current"), null);
  assert.equal(document.getElementById("metrics").getAttribute("aria-current"), "page");

  await howl.navigate("/dashboard");
  assert.deepEqual(active(), ["section", "overview"]);
});

// exported is a page of a static export, as a file server answers for it: the
// whole document, whatever was asked for, and none of the server's headers.
function exported(title, body, { build = "b1", head = "", status = 200 } = {}) {
  return new Response(`<!DOCTYPE html><html><head><title>${title}</title><link rel="icon" href="/shell.svg">
<script id="howl-client" type="application/json">{"build":"${build}"}</script>
<!--page-head-->${head}<!--/page-head--></head>
<body><header>chrome</header><main id="outlet" data-route="/about">${body}</main><footer>chrome</footer></body></html>`,
    { status, headers: { "Content-Type": "text/html" } });
}

test("a page of a static export is taken out of its document and swapped in", async () => {
  const { document, howl, window, navigations, fetches, tick } = boot({
    fetch: () => exported("Q &amp; A — t", `<h1>About</h1><p>text</p>`, { head: `<meta name="description" content="a">` }),
  });
  const nav = document.createElement("nav");
  document.body.prepend(nav);

  howl.prefetch("/about");
  await tick(20); // arrived and cached, not merely on its way
  await howl.navigate("/about");

  assert.equal(navigations.length, 0, "no full load");
  assert.equal(fetches.length, 1, "and the page was fetched once, by the hover");
  assert.equal(document.getElementById("outlet").innerHTML, `<h1>About</h1><p>text</p>`, "the page, without the shell round it");
  assert.equal(document.title, "Q & A — t");
  assert.equal(document.querySelectorAll('meta[name="description"]').length, 1);
  assert.equal(document.querySelector('link[rel="icon"]'), null, "the shell's head is not the page's");
  assert.equal(window.location.pathname, "/about");
  assert.ok(nav.isConnected, "the document is the same one");
});

test("a file server's redirect to the trailing slash is the page that was asked for", async () => {
  const { document, howl, window, navigations, fetches, tick } = boot({
    fetch: (url) => redirected(exported("About", `<h1>About</h1>`), `http://localhost${url}/`),
  });
  howl.prefetch("/about");
  await tick(20);
  await howl.navigate("/about");
  assert.equal(document.querySelector("#outlet h1")?.textContent, "About");
  assert.equal(window.location.pathname, "/about");
  assert.equal(fetches.length, 1, "cached, unlike a redirect to another page");
  assert.equal(navigations.length, 0);
});

test("a redirect to another page of an export is shown under that page's URL", async () => {
  const { howl, window, navigations } = boot({
    fetch: () => redirected(exported("New", `<h1>New</h1>`), "http://localhost/new/"),
  });
  await howl.navigate("/old");
  assert.equal(window.location.pathname, "/new/");
  assert.equal(navigations.length, 0);
});

test("a page a file server answers at a trailing slash is still its route", async () => {
  const { document, howl } = boot({
    path: "/about/",
    fetch: () => exported("About", `<h1>About</h1>`),
  });
  document.body.insertAdjacentHTML("afterbegin", `<a id="tab" href="/about" data-active="exact">About</a>`);
  await howl.navigate("/about/", { fresh: true });
  assert.equal(document.getElementById("outlet").dataset.route, "/about");
  assert.equal(document.getElementById("tab").getAttribute("aria-current"), "page");
});

test("a whole document that is not a page of this build is loaded, not swapped in", async () => {
  for (const [what, answer] of Object.entries({
    "another application's": () => new Response(`<!DOCTYPE html><html><body><header>chrome</header><main id="outlet"></main></body></html>`),
    "a newer build's": () => exported("About", `<h1>About</h1>`, { build: "b2" }),
    "one without a build": () => exported("About", `<h1>About</h1>`, { build: "" }),
    "the host's 404 page": () => exported("Not found", `<h1>404</h1>`, { status: 404 }),
    "one whose shell has no page-head markers": async () =>
      new Response((await exported("About", `<h1>About</h1>`).text()).replaceAll("page-head", "x")),
    "a .raw page": async () =>
      new Response((await exported("Print", `<h1>Print</h1>`).text()).replace(`id="outlet"`, "")),
  })) {
    const { document, howl, navigations } = boot({ fetch: answer });
    await howl.navigate("/about");
    assert.equal(navigations.length, 1, `${what}: location.href was assigned`);
    assert.equal(document.getElementById("outlet").textContent, "home", `${what}: nothing was swapped in`);
  }
});

test("a static site deployed under an open tab is loaded on the next click, without asking twice", async () => {
  const { howl, navigations, fetches, tick } = boot({
    fetch: () => exported("X", `<p>x</p>`, { build: "b2" }),
  });
  howl.prefetch("/hovered");
  await tick(20);
  assert.equal(navigations.length, 0, "a prefetch never reloads on its own");
  await howl.navigate("/elsewhere");
  assert.equal(navigations.length, 1);
  assert.equal(fetches.length, 1);
});

test("leaving a public page waits for the application's stylesheet", async () => {
  const { document, howl, window } = boot({
    head: `<link rel="stylesheet" media="not all" data-howl-late href="/static/app.css">`,
    fetch: () => fragment("Dash", `<h1>Dash</h1>`),
  });
  const sheet = document.querySelector("link[data-howl-late]");
  const heading = () => document.querySelector("#outlet h1")?.textContent;

  howl.navigate("/dashboard");
  await new Promise((r) => setTimeout(r, 50));
  assert.equal(sheet.media, "all", "the sheet is turned on for whoever is leaving");
  assert.equal(heading(), undefined, "swapped before its styles arrived");

  sheet.dispatchEvent(new window.Event("load"));
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(heading(), "Dash");
});
