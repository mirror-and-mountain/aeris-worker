#!/bin/sh
set -eu

if [ "$(uname -s)" = Darwin ]; then
  exec env "AERIS_INSTALL_PATH=$PATH" ./aeris install --bundle . "$@"
fi

if [ "$(id -u)" -eq 0 ]; then
  exec ./aeris install --bundle . "$@"
fi

exec sudo env "AERIS_INSTALL_PATH=$PATH" \
  "AERIS_HOST_CPU_MILLIS=${AERIS_HOST_CPU_MILLIS:-}" \
  "AERIS_HOST_MEMORY_MB=${AERIS_HOST_MEMORY_MB:-}" \
  "AERIS_HOST_MAX_SITES=${AERIS_HOST_MAX_SITES:-}" \
  ./aeris install --bundle . "$@"
