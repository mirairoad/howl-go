// Lighthouse over the pages marked //howl:public, failing when one drops below
// the bar.
//
//   node run.mjs --app <binary> --table <fsroutes_gen.go>   start it, audit every public page
//   node run.mjs --url http://localhost:9000 / /pricing     audit pages of a running application
//
//   --min 95      the performance floor (the other categories have to be 100)
//   --jobs 3      pages at once; more and they start taking each other's CPU
//
// The pages come from the generated route table, so marking a file is all it
// takes to have it audited. Audit a production build: `howl dev` links the
// stylesheets it would otherwise inline and adds its own client.
//
// Scores are Lighthouse's simulated phone — 150 ms round trips, 1.6 Mbps, a CPU
// four times slower than this one — so a page on localhost is still measured as
// if it were far away. What localhost cannot show is the server's distance
// from the visitor, or what a proxy in front of it does to the headers.
import { execFile, spawn } from "node:child_process";
import { readFileSync } from "node:fs";
import { createServer } from "node:net";
import { fileURLToPath } from "node:url";
import { parseArgs, promisify } from "node:util";

const { values: opt, positionals } = parseArgs({
  allowPositionals: true,
  options: {
    app: { type: "string" },
    table: { type: "string" },
    url: { type: "string" },
    min: { type: "string", default: "95" },
    jobs: { type: "string", default: "3" },
  },
});

// A route with a {parameter} has no one URL to audit; pass one by hand.
const publicPages = (table) =>
  readFileSync(table, "utf8").split("\n")
    .filter((line) => line.includes("Public: true"))
    .map((line) => /Pattern: "([^"]*)"/.exec(line)[1])
    .filter((pattern) => !pattern.includes("{"));

const freePort = () =>
  new Promise((done) => {
    const s = createServer().listen(0, "127.0.0.1", () => {
      const { port } = s.address();
      s.close(() => done(port));
    });
  });

async function start(binary) {
  const url = `http://127.0.0.1:${await freePort()}`;
  const child = spawn(binary, { env: { ...process.env, HOWL_ADDR: new URL(url).host }, stdio: "ignore" });
  for (let i = 0; i < 100; i++) {
    if (child.exitCode !== null) break;
    if (await fetch(url).then(() => true, () => false)) return { url, stop: () => child.kill() };
    await new Promise((r) => setTimeout(r, 100));
  }
  child.kill();
  throw new Error(`${binary} did not answer on ${url}`);
}

// A process per page. Lighthouse keeps its timing marks in module globals, so
// two audits in one process end each other's: "no known mark: lh:runner:gather".
const cli = fileURLToPath(new URL("node_modules/lighthouse/cli/index.js", import.meta.url));
const run = promisify(execFile);
async function audit(url) {
  const args = [cli, url, "--quiet", "--output=json", "--chrome-flags=--headless=new --no-first-run"];
  const { stdout } = await run(process.execPath, args, { maxBuffer: 64 << 20 });
  return JSON.parse(stdout);
}

const floors = { performance: Number(opt.min) / 100, accessibility: 1, "best-practices": 1, seo: 1 };

// report prints one page and returns whether it held.
function report(page, lhr) {
  const score = (id) => lhr.categories[id].score ?? 0;
  const value = (id) => (lhr.audits[id].displayValue ?? "–").replace(/\s/g, "");
  const failed = Object.keys(floors).filter((id) => score(id) < floors[id]);
  console.log(
    `${failed.length ? "✗" : "✓"} ${page.padEnd(28)}` +
      Object.keys(floors).map((id) => `${id} ${String(Math.round(score(id) * 100)).padStart(3)}`).join("  ") +
      `   LCP ${value("largest-contentful-paint")}  TBT ${value("total-blocking-time")}  CLS ${value("cumulative-layout-shift")}`,
  );
  for (const id of failed) {
    for (const { id: ref, weight } of lhr.categories[id].auditRefs) {
      const a = lhr.audits[ref];
      if (!weight || a.score === null || a.score >= 0.9) continue;
      const at = a.details?.items?.[0];
      console.log(`    ${id}: ${a.title}${at ? ` — ${at.node?.snippet ?? at.url ?? at.source?.url ?? at.description ?? ""}` : ""}`);
    }
  }
  return failed.length === 0;
}

const app = opt.app ? await start(opt.app) : { url: opt.url, stop() {} };
let ok = true;
try {
  const pages = positionals.length ? positionals : publicPages(opt.table);
  if (!app.url || !pages.length) throw new Error("nothing to audit: see the usage at the top of run.mjs");
  const queue = [...pages];
  await Promise.all(Array.from({ length: Number(opt.jobs) }, async () => {
    for (let page = queue.shift(); page; page = queue.shift()) {
      if (!report(page, await audit(app.url + page))) ok = false;
    }
  }));
} finally {
  app.stop();
}
process.exit(ok ? 0 : 1);
