"use strict";

const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const { install } = require("./install");

test("startup updates only our extension and preserves unrelated extensions/settings", () => {
  const home = path.join(__dirname, ".install-test-" + process.pid);
  fs.mkdirSync(home);
  try {
    const root = path.join(home, ".vscode-server", "extensions");
    fs.mkdirSync(root, { recursive: true });
    const unrelated = { identifier: { id: "another.publisher" }, version: "2.0.0", metadata: { custom: true } };
    fs.writeFileSync(path.join(root, "extensions.json"), JSON.stringify([
      unrelated, { identifier: { id: "mirror-and-mountain.aeris-editor-idle" }, version: "0.1.0" }
    ]));
    const settings = path.join(home, ".local/share/code-server/User/settings.json");
    fs.mkdirSync(path.dirname(settings), { recursive: true });
    fs.writeFileSync(settings, '{"user.setting":true}');
    install(home, __dirname, "");
    install(home, __dirname, "");
    const entries = JSON.parse(fs.readFileSync(path.join(root, "extensions.json"), "utf8"));
    assert.equal(entries.length, 2);
    assert.deepEqual(entries[0], unrelated);
    assert.equal(entries[1].version, "1.0.0");
    assert.equal(entries[1].metadata.isApplicationScoped, true);
    assert.equal(fs.readFileSync(settings, "utf8"), '{"user.setting":true}');
    for (const relative of [".vscode-server/extensions", ".vscode-server-insiders/extensions", ".local/share/code-server/extensions"]) {
      assert.ok(fs.existsSync(path.join(home, relative, "mirror-and-mountain.aeris-editor-idle-1.0.0/extension.js")));
    }
    const bridge = path.join(home, ".aeris-editor");
    assert.equal(fs.statSync(bridge).mode & 0o777, 0o700);
    assert.equal(fs.statSync(path.join(bridge, "idle-status.json")).mode & 0o777, 0o600);
  } finally { fs.rmSync(home, { recursive: true, force: true }); }
});
