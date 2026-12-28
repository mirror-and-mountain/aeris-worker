#!/bin/sh
set -eu
[ "${AERIS_SITE_ENVIRONMENT:-}" = development ] || { echo "Editor requires development" >&2; exit 1; }
[ -d "$EDITOR_WORKSPACE_PATH" ] || { echo "Editor workspace is unavailable" >&2; exit 1; }
HASHED_PASSWORD="$(node -e '
const fs = require("node:fs");
const argon2 = require("/opt/code-server/node_modules/argon2");
const password = fs.readFileSync("/run/aeris-editor-password", "utf8");
if (!/^[0-9a-f]{64}$/.test(password)) throw new Error("Invalid editor credential");
argon2.hash(password).then(hash => process.stdout.write(hash));
')"
export HASHED_PASSWORD
runuser -u www-data -- node /opt/aeris-editor-idle/install.js
exec runuser -u www-data -- /opt/code-server/bin/code-server \
    --bind-addr 0.0.0.0:8080 --auth password --disable-telemetry \
    --disable-update-check --disable-proxy \
    --user-data-dir /home/www-data/.local/share/code-server \
    --extensions-dir /home/www-data/.local/share/code-server/extensions \
    "$EDITOR_WORKSPACE_PATH"
