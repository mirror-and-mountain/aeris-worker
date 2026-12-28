#!/bin/sh
set -eu
[ "$1" = www-data ] || exit 1
exec cat /etc/ssh/aeris_authorized_keys
