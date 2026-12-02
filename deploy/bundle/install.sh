#!/bin/sh
set -eu

if [ "$(id -u)" -eq 0 ]; then
  exec ./aeris install --bundle .
fi

exec sudo env "AERIS_INSTALL_PATH=$PATH" ./aeris install --bundle .
