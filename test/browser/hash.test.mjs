// Links with a #fragment. The router is path-based, and for a while that meant
// it threw the hash away: an in-page link was intercepted, compared equal to
// the page already on screen, and dropped — nothing moved and the URL did not
// change — and a link to a section of another page landed at its top.
import { test } from "node:test";
import assert from "node:assert/strict";
import { boot, fragment } from "./harness.mjs";

const click = (window, el) => {
  const e = new window.MouseEvent("click", { bubbles: true, cancelable: true, button: 0 });
  el.dispatchEvent(e);
  return e;
};

// jsdom has no layout, so both ways of moving the page are recorded instead.
function scrolls(window) {
  const seen = [];
  window.Element.prototype.scrollIntoView = function () { seen.push("#" + this.id); };
  window.scrollTo = (_, y) => seen.push(y);
  return seen;
}

test("a link to a section of the page on screen is the browser's", async () => {
  const { document, window, fetches, tick } = boot({
    path: "/docs",
    outlet: `<a id="in" href="#there">there</a><h2 id="there">There</h2>`,
  });
  scrolls(window);
  const e = click(window, document.getElementById("in"));
  assert.equal(e.defaultPrevented, false, "left to the browser");
  await tick(20);
  assert.equal(window.location.hash, "#there");
  assert.equal(fetches.length, 0, "the page is already here: the popstate a hash change fires is not a navigation");
  assert.ok(document.getElementById("there"), "and is not swapped out");
});

test("a link to a section of another page lands on the section", async () => {
  const { document, window, fetches, tick } = boot({
    outlet: `<a id="in" href="/docs?v=2#there">there</a>`,
    fetch: () => fragment("Docs", `<h2 id="there">There</h2>`),
  });
  const seen = scrolls(window);
  click(window, document.getElementById("in"));
  await tick(20);
  assert.equal(window.location.href, "http://localhost/docs?v=2#there");
  assert.deepEqual(fetches.map((f) => f.url), ["/docs?v=2"], "the server is never sent a hash");
  assert.deepEqual(seen, ["#there"]);
});

test("a hash that names nothing starts at the top", async () => {
  const { howl, window } = boot({ fetch: () => fragment("Docs", `<p>x</p>`) });
  const seen = scrolls(window);
  await howl.navigate("/docs#gone");
  assert.equal(window.location.hash, "#gone");
  await howl.navigate("/docs#100%");
  assert.deepEqual(seen, [0, 0], "a hash that does not decode included");
});

test("an explicit scroll wins over the hash", async () => {
  const { howl, window } = boot({ fetch: () => fragment("Docs", `<h2 id="there">There</h2>`) });
  const seen = scrolls(window);
  await howl.navigate("/docs#there", { scroll: 40 });
  assert.deepEqual(seen, [40]);
});

test("back from a section returns to where the reader was, without a fetch", async () => {
  const { document, window, fetches, tick } = boot({
    path: "/docs",
    outlet: `<a id="in" href="#there">there</a><h2 id="there">There</h2>`,
  });
  const seen = scrolls(window);
  window.scrollY = 120;
  click(window, document.getElementById("in"));
  await tick(20);
  seen.length = 0;
  window.history.back();
  await tick(50);
  assert.equal(window.location.hash, "");
  assert.deepEqual(seen, [120]);
  assert.equal(fetches.length, 0);
});
