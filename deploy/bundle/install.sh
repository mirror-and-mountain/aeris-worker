#!/bin/sh
set -eu

if [ "$(uname -s)" = Darwin ]; then
  exec env "AERIS_INSTALL_PATH=$PATH" ./aeris install --bundle .
fi

if [ "$(id -u)" -eq 0 ]; then
  exec ./aeris install --bundle .
fi

exec sudo env "AERIS_INSTALL_PATH=$PATH" ./aeris install --bundle .
