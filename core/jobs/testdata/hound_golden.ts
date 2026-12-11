// Golden values for parity_test.go, computed by hound's own utilities — the
// job-id hash and the cron schedule are the two places where the Go port has
// to agree with the TypeScript to the bit, because both runtimes may share one
// Redis.
//
// Regenerate (from a checkout of github.com/hushkey-app/hound; UTC, because
// cron fires in local time and the golden values must not depend on whose):
//
//   TZ=UTC deno run --allow-read=<hound> hound_golden.ts <hound> > hound_golden.json
//
// Generated from hound d2ee707.
const root = Deno.args[0].replace(/\/$/, '');
const { genJobIdSync } = await import(`${root}/core/utils/id-gen.ts`);
const { parseCronExpression } = await import(`${root}/core/utils/cron.ts`);

const payloads: unknown[] = [
  undefined, null, {}, { a: 1 }, { b: 2, a: 1 }, { a: 1, b: 2 },
  { nested: { z: [3, 2, 1], y: { d: true, c: null } }, list: [{ k: 'v', a: 0 }] },
  'plain string', 42, 0, -1.5, 0.1 + 0.2, 1e21, 1e-7, 123456789012345680000, 9007199254740991,
  true, false, [], [1, 'two', { three: 3 }],
  { email: 'a@b.c', html: '<b>&amp;</b>', quote: 'she said "hi"', slash: 'a/b\\c' },
  { text: 'ünïcödé — 日本語 — عربى', emoji: '🐺🚀', tab: 'a\tb\nc' },
  { 'ключ': 1, 'key': 2, 'Key': 3, '10': 'ten', '9': 'nine', '': 'empty' },
  { ctrl: '\u0001\u001f', del: '\u007f' },
  { '01': 'leading zero', '1': 'one', '4294967294': 'max index', '4294967295': 'not an index', '-1': 'neg', '1.5': 'frac', '0': 'zero', 'b': 2, 'a': 1 },
  { sep: 'line\u2028para\u2029end', bom: '\ufeff', nul: 'a\u0000b' },
  { '\u{1F43A}': 'astral key', '\uFFFD': 'bmp key above the surrogates', '\uE000': 'private use', 'z': 1 },
  { negZero: -0, big: 1.7976931348623157e308, tiny: 5e-324, third: 1 / 3, exp: 1.5e-10, int: 1e20 },
  [[1, [2, [3, { b: 1, a: [{ d: 1, c: 2 }] }]]]],
  { deep: { 2: 'two', 1: 'one', x: { 20: 'b', 3: 'a' } } },
];
const events = ['user.read', 'email:send', 'cron.tick', 'événement'];
const ids = [];
for (const event of events) {
  for (const p of payloads) {
    ids.push({ event, payload: p === undefined ? null : JSON.stringify(p), absent: p === undefined, id: genJobIdSync(event, p ?? {}) });
  }
}

const patterns = [
  '* * * * *', '*/5 * * * *', '0 0 * * *', '0 9 * * 1-5', '30 2 1 * *', '0 0 29 2 *',
  '*/10 * * * * *', '0 */15 * * * *', '@hourly', '@daily', '@weekly', '@monthly', '@yearly',
  '0 0 * * 7', '0 12 * jan,jul mon', '15,45 8-18/2 * * *', '0 0 31 * *', '0 0 1,15 * 5',
  '59 23 31 12 *', '0 0 * * sun', '5-10/2 * * * *', '0 0 1 */3 *', '0 22 * * 1-5', '23 0-20/2 * * *',
];
const starts = [
  '2024-01-01T00:00:00.000Z', '2024-02-28T23:59:59.999Z', '2024-02-29T12:30:15.500Z',
  '2025-02-28T23:59:30.000Z', '2025-12-31T23:59:59.000Z', '2026-06-15T08:14:59.999Z',
  '2026-12-12T10:00:00.000Z', '2027-03-31T02:30:00.000Z', '2023-10-29T00:59:59.000Z',
];
const crons = [];
for (const pattern of patterns) {
  const c = parseCronExpression(pattern);
  for (const start of starts) {
    crons.push({ pattern, start: Date.parse(start), next: c.getNextDate(new Date(start)).getTime() });
  }
}
const bad = ['', '* * * *', '60 * * * *', '* 24 * * *', '* * 0 * *', '* * * 13 *', '* * * * 8', 'a b c d e', '*/0 * * * *', '5-1 * * * *', '* * * * * * *'];
const invalid = bad.map((pattern) => {
  try { parseCronExpression(pattern); return { pattern, ok: true }; } catch { return { pattern, ok: false }; }
});
console.log(JSON.stringify({ ids, crons, invalid }));
