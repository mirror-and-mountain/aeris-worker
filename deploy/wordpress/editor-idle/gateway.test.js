"use strict";

const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const test = require("node:test");

const source = fs.readFileSync(path.join(__dirname, "../../../internal/sites/editor_gateway.go"), "utf8")
  .match(/const editorIdleClient = `([\s\S]*?)`/)[1];

test("browser failures are visible and countdown expiry does not claim confirmed closure", async () => {
  const intervals = new Map(), errors = [];
  let banner, response = { ok: true, json: async () => ({
    state: "ready", idle_expires_at: "2020-01-01T00:00:00Z", idle_warning_seconds: 300
  }) };
  vm.runInNewContext(source, {
    URL, Date, console: { error(...args) { errors.push(args); } },
    document: {
      currentScript: { src: "https://editor.example/editor/site/_aeris/idle.js" },
      createElement() { return { style: {}, setAttribute() {} }; },
      body: { appendChild(element) { banner = element; } }, addEventListener() {}
    },
    async fetch() { if (response instanceof Error) throw response; return response; },
    setInterval(callback, ms) { intervals.set(ms, callback); }
  });
  const flush = async () => { for (let i = 0; i < 10; i++) await Promise.resolve(); };
  await flush();
  assert.match(banner.textContent, /waiting for worker confirmation/);
  assert.doesNotMatch(banner.textContent, /is closed|has expired/);
  response = { ok: false, status: 503 };
  await intervals.get(15000)();
  assert.match(banner.textContent, /Cannot check.*HTTP 503/);
  assert.equal(errors.length, 1);
  response = new Error("offline");
  await intervals.get(15000)();
  assert.match(banner.textContent, /offline/);
  assert.equal(errors.length, 2);
  response = { ok: true, json: async () => ({
    state: "stopped", idle_expires_at: null, idle_warning_seconds: 300
  }) };
  await intervals.get(15000)();
  assert.match(banner.textContent, /worker confirmed.*is closed/);
});
