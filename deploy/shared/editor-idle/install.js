"use strict";

const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");

function install(home = os.homedir(), source = __dirname, agent = process.env.VSCODE_AGENT_FOLDER) {
  const manifest = JSON.parse(fs.readFileSync(path.join(source, "package.json"), "utf8"));
  const id = manifest.publisher + "." + manifest.name;
  const roots = new Set([
    path.join(home, ".vscode-server", "extensions"),
    path.join(home, ".vscode-server-insiders", "extensions"),
    path.join(home, ".local", "share", "code-server", "extensions")
  ]);
  if (agent) roots.add(path.join(agent, "extensions"));
  for (const root of roots) {
    const relative = id + "-" + manifest.version;
    const target = path.join(root, relative);
    fs.mkdirSync(target, { recursive: true, mode: 0o700 });
    for (const filename of ["package.json", "extension.js"]) {
      fs.copyFileSync(path.join(source, filename), path.join(target, filename));
    }
    const registry = path.join(root, "extensions.json");
    // With no registry, VS Code's initial scan discovers all directories.
    // An existing profile registry must retain every unrelated extension.
    if (fs.existsSync(registry)) {
      const entries = JSON.parse(fs.readFileSync(registry, "utf8"));
      if (!Array.isArray(entries)) throw new Error("Invalid extension registry: " + registry);
      const retained = entries.filter(entry => entry.identifier?.id?.toLowerCase() !== id);
      retained.push({
        identifier: { id }, version: manifest.version, relativeLocation: relative,
        location: { $mid: 1, scheme: "file", path: target },
        metadata: { isApplicationScoped: true, installedTimestamp: Date.now(), source: "vsix" }
      });
      fs.writeFileSync(registry + ".aeris-next", JSON.stringify(retained), { mode: 0o600 });
      fs.renameSync(registry + ".aeris-next", registry);
    }
  }
  const bridge = path.join(home, ".aeris-editor");
  fs.mkdirSync(bridge, { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(bridge, "idle-status.json"), JSON.stringify({
    state: "starting", updated_at: new Date().toISOString(), idle_expires_at: null,
    idle_timeout_seconds: 1800, idle_warning_seconds: 300
  }), { mode: 0o600 });
}

exports.install = install;
if (require.main === module) install();
