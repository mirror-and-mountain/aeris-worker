#!/bin/sh
set -eu
[ "${MEROS_ENVIRONMENT:-}" = development ] || { echo "Editor requires development" >&2; exit 1; }
[ -d "$EDITOR_THEME_PATH" ] || { echo "Theme directory is unavailable" >&2; exit 1; }
PASSWORD="$(cat /run/aeris-editor-password)"
[ "${#PASSWORD}" -eq 64 ] || { echo "Invalid editor credential" >&2; exit 1; }
export PASSWORD
runuser -u www-data -- node /opt/aeris-editor-idle/install.js
exec runuser -u www-data -- /opt/code-server/bin/code-server \
    --bind-addr 0.0.0.0:8080 --auth password --disable-telemetry \
    --disable-update-check --disable-proxy \
    --user-data-dir /home/www-data/.local/share/code-server \
    --extensions-dir /home/www-data/.local/share/code-server/extensions \
    "$EDITOR_THEME_PATH"
