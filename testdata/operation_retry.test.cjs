// Run with node --test testdata/operation_retry.test.cjs.
const assert = require("node:assert/strict");
const { randomUUID } = require("node:crypto");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const vm = require("node:vm");

// Exercise the actual button and request handler without starting the rest of the panel.
const app = readFileSync(join(__dirname, "../web/app.js"), "utf8");
const controls = app.slice(app.indexOf("  const RUNS_EVERY_MS"), app.indexOf("  function operationStep("));

for (const otherTab of ["acknowledged", "replaced", "unchanged"]) {
  test(`Retry after a lost response, shared request ${otherTab}`, async () => {
    const storage = new Map();
    const posts = [];
    let reads = 0;
    let button;
    const panel = vm.runInNewContext(controls + `
      ({ render: () => runControls({ name: "marker" }, { mode: "apply", change_machine: "oak" }), acknowledgeChange })
    `, {
      state: { authenticated: true, canApply: true, data: { capabilities: { actor: "operator" } } },
      operations: { view: { revision: "abc" } },
      operationsCurrent: () => true, operationsShown: () => true, serverNowMs: Date.now,
      crypto: { randomUUID }, AbortSignal, clearTimeout, FETCH_TIMEOUT_MS: 4000,
      keepFocus() {}, renderOperations() {}, fetchOperations() {}, t: en => en,
      el(tag, cls, label) {
        const node = { label, dataset: {}, append() {}, addEventListener(event, fn) { this[event] = fn; } };
        if (tag === "button") button = node;
        return node;
      },
      localStorage: {
        getItem: key => storage.get(key) ?? null,
        setItem: (key, value) => storage.set(key, value),
        removeItem: key => storage.delete(key),
      },
      async fetch(url, options) {
        if (options.method === "POST") posts.push(options.body);
        else reads++;
        throw new Error("Response lost and history unavailable");
      },
    });

    panel.render();
    await button.click();
    panel.render();
    assert.match(button.label, /Retry/);
    const [key, value] = storage.entries().next().value;
    if (otherTab === "acknowledged") panel.acknowledgeChange(key, JSON.parse(value).id);
    if (otherTab === "replaced") storage.set(key, JSON.stringify({ id: randomUUID() }));

    const before = reads;
    await button.click();
    assert.ok(reads > before);
    if (otherTab === "unchanged") assert.deepEqual(posts, [posts[0], posts[0]]);
    else assert.equal(posts.length, 1, "a stale Retry must not send another POST");
  });
}
