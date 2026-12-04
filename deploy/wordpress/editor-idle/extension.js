"use strict";

const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");

function createController(vscode, options = {}) {
  const files = options.fs || fs;
  const timers = options.timers || globalThis;
  const now = options.now || Date.now;
  const home = options.home || os.homedir();
  const directory = path.join(home, ".aeris-editor");
  const bar = vscode.window.createStatusBarItem(vscode.StatusBarAlignment.Left, 1);
  const subscriptions = [bar];
  let lastActivity = -Infinity, trailing, lastError = "", warned = "", disposed = false;

  function report(error) {
    const message = "Aeris: Cannot check or update editor idle status. Save your files and check the portal. " + error.message;
    console.error(message, error);
    bar.text = "$(warning) Aeris: idle status unavailable";
    bar.tooltip = message;
    bar.show();
    if (lastError !== message) {
      lastError = message;
      vscode.window.showErrorMessage(message);
    }
  }

  function activity(immediate = false) {
    if (disposed) return;
    const delay = 10000 - (now() - lastActivity);
    if (!immediate && delay > 0) {
      if (!trailing) trailing = timers.setTimeout(() => {
        trailing = undefined;
        activity(true);
      }, delay);
      return;
    }
    if (trailing) timers.clearTimeout(trailing);
    trailing = undefined;
    try {
      files.mkdirSync(directory, { recursive: true, mode: 0o700 });
      files.writeFileSync(path.join(directory, "activity"), String(now()), { mode: 0o600 });
      lastActivity = now();
    } catch (error) {
      report(error);
    }
  }

  function check() {
    if (disposed) return;
    try {
      const status = JSON.parse(files.readFileSync(path.join(directory, "idle-status.json"), "utf8"));
      if (status.state === "stopped" || status.state === "closing") {
        bar.hide();
        return;
      }
      const updated = Date.parse(status.updated_at);
      if (!Number.isFinite(updated) || now() - updated > 30000) throw new Error("Worker status is stale.");
      if (status.state === "failed") throw new Error("Workspace failed or cleanup is pending.");
      if (!status.idle_expires_at) {
        lastError = "";
        bar.text = "$(clock) Aeris: preparing editor";
        bar.tooltip = "Waiting for the worker to prepare the editor session.";
        bar.show();
        return;
      }
      const expires = Date.parse(status.idle_expires_at);
      if (!Number.isFinite(expires)) throw new Error("Worker returned an invalid idle deadline.");
      lastError = "";
      const seconds = Math.ceil((expires - now()) / 1000);
      bar.text = "$(clock) Aeris: " + Math.max(0, Math.ceil(seconds / 60)) + "m idle";
      bar.tooltip = "Theme editor closes after 30 minutes without document, selection, or terminal activity.";
      bar.show();
      if (seconds <= 0) {
        bar.text = "$(warning) Aeris: awaiting worker confirmation";
        bar.tooltip = "Idle deadline reached; closure is not confirmed. Save files and check the portal.";
        return;
      }
      if (seconds > status.idle_warning_seconds) {
        warned = "";
        return;
      }
      const key = status.generation + ":" + status.idle_expires_at;
      if (warned === key) return;
      warned = key;
      Promise.resolve(vscode.window.showWarningMessage(
        "Aeris: Theme editor closes in " + Math.ceil(seconds / 60) + " minute(s) without activity. Save your files.",
        "Keep editing"
      )).then(choice => {
        if (choice === "Keep editing") activity(true);
      }).catch(report);
    } catch (error) {
      report(error);
    }
  }

  const isActive = document => vscode.window.activeTextEditor &&
    vscode.window.activeTextEditor.document === document &&
    (document.uri.scheme === "file" || document.uri.scheme === "untitled");
  subscriptions.push(vscode.workspace.onDidChangeTextDocument(event => {
    if (event.contentChanges.length && isActive(event.document) && (event.document.isDirty || event.reason)) activity();
  }));
  subscriptions.push(vscode.workspace.onDidSaveTextDocument(document => {
    if (isActive(document)) activity();
  }));
  subscriptions.push(vscode.window.onDidChangeTextEditorSelection(event => {
    if (event.textEditor === vscode.window.activeTextEditor &&
        (event.kind === vscode.TextEditorSelectionChangeKind.Keyboard ||
         event.kind === vscode.TextEditorSelectionChangeKind.Mouse)) activity();
  }));
  const interval = timers.setInterval(check, 5000);
  check();
  return {
    dispose() {
      disposed = true;
      timers.clearInterval(interval);
      if (trailing) timers.clearTimeout(trailing);
      for (const subscription of subscriptions) subscription.dispose();
    }
  };
}

exports.createController = createController;
exports.activate = context => context.subscriptions.push(createController(require("vscode")));
