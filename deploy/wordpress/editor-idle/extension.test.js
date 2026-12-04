"use strict";

const assert = require("node:assert/strict");
const test = require("node:test");
const { createController } = require("./extension");

function fixture(statusOverrides = {}, choice) {
  let time = Date.UTC(2026, 11, 3, 12);
  const callbacks = {}, writes = [], warnings = [], errors = [], delayed = new Map();
  const document = { uri: { scheme: "file" }, isDirty: true };
  const editor = { document };
  const status = {
    state: "ready", generation: "session", updated_at: new Date(time).toISOString(),
    idle_expires_at: new Date(time + 1800000).toISOString(), idle_warning_seconds: 300, ...statusOverrides
  };
  const bar = { show() { this.visible = true; }, hide() { this.visible = false; }, dispose() {} };
  const register = name => callback => { callbacks[name] = callback; return { dispose() {} }; };
  const vscode = {
    StatusBarAlignment: { Left: 1 },
    TextEditorSelectionChangeKind: { Keyboard: 1, Mouse: 2, Command: 3 },
    workspace: { onDidChangeTextDocument: register("change"), onDidSaveTextDocument: register("save") },
    window: {
      activeTextEditor: editor, createStatusBarItem: () => bar,
      onDidChangeTextEditorSelection: register("selection"),
      showWarningMessage(message) { warnings.push(message); return Promise.resolve(choice); },
      showErrorMessage(message) { errors.push(message); }
    }
  };
  const timers = {
    setInterval(callback) { callbacks.poll = callback; return 1; }, clearInterval() {},
    setTimeout(callback) { delayed.set(1, callback); return 1; }, clearTimeout(id) { delayed.delete(id); }
  };
  const controller = createController(vscode, {
    home: "/home/www-data", now: () => time, timers,
    fs: { mkdirSync() {}, writeFileSync(file, content) { writes.push({ file, content }); },
      readFileSync() { return JSON.stringify(status); } }
  });
  return { callbacks, writes, warnings, errors, document, editor, bar, status, controller,
    advance(ms) { time += ms; status.updated_at = new Date(time).toISOString(); },
    flush() { for (const callback of delayed.values()) callback(); delayed.clear(); } };
}

test("unsaved typing and user selection signal activity; polling/background changes do not", () => {
  const f = fixture();
  try {
    f.callbacks.poll();
    f.document.isDirty = false;
    f.callbacks.change({ document: f.document, contentChanges: [{}] });
    f.callbacks.selection({ textEditor: f.editor, kind: 3 });
    assert.equal(f.writes.length, 0);
    f.document.isDirty = true;
    f.callbacks.change({ document: f.document, contentChanges: [{}] });
    assert.equal(f.writes.length, 1);
    assert.equal(f.writes[0].file, "/home/www-data/.aeris-editor/activity");
    f.advance(1000);
    f.callbacks.selection({ textEditor: f.editor, kind: 1 });
    assert.equal(f.writes.length, 1);
    f.advance(9000);
    f.flush();
    assert.equal(f.writes.length, 2);
    f.advance(10000);
    f.callbacks.save(f.document);
    assert.equal(f.writes.length, 3);
    f.callbacks.poll();
    assert.equal(f.writes.length, 3);
  } finally { f.controller.dispose(); }
});

test("native warning without a terminal offers Keep editing and does not repeat", async () => {
  const f = fixture({ idle_expires_at: new Date(Date.UTC(2026, 11, 3, 12, 4)).toISOString() }, "Keep editing");
  try {
    await Promise.resolve();
    assert.equal(f.warnings.length, 1);
    assert.match(f.warnings[0], /4 minute/);
    assert.equal(f.writes.length, 1);
    f.callbacks.poll();
    assert.equal(f.warnings.length, 1);
    f.advance(5 * 60000);
    f.callbacks.poll();
    assert.match(f.bar.text, /awaiting worker confirmation/);
    assert.doesNotMatch(f.bar.tooltip, /is closed/);
  } finally { f.controller.dispose(); }
});

test("stale worker status produces explicit native error without manufacturing activity", t => {
  t.mock.method(console, "error", () => {});
  const f = fixture({ updated_at: "2020-01-01T00:00:00Z" });
  try {
    assert.equal(f.errors.length, 1);
    assert.match(f.bar.text, /unavailable/);
    assert.equal(f.writes.length, 0);
    f.callbacks.poll();
    assert.equal(f.errors.length, 1);
    assert.equal(console.error.mock.callCount(), 2);
  } finally { f.controller.dispose(); }
});
