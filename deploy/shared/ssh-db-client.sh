#!/bin/bash
set -eu
case "${0##*/}" in
    mysql|mariadb) client=/usr/bin/mariadb ;;
    mysqldump|mariadb-dump) client=/usr/bin/mariadb-dump ;;
    *) exit 1 ;;
esac
host_count=0
managed=false
expect_host=false
explicit_tls=false
for arg in "$@"; do
    if $expect_host; then
        host_count=$((host_count + 1))
        [ "$arg" != database ] || managed=true
        expect_host=false
        continue
    fi
    case "$arg" in
        --host|-h) expect_host=true ;;
        --host=*|-h?*)
            host_count=$((host_count + 1))
            case "$arg" in --host=database|-hdatabase) managed=true ;; esac
            ;;
        --ssl*|--skip-ssl*) explicit_tls=true ;;
    esac
done
if [ "${AERIS_LOCAL_DB_COMPAT:-}" = 1 ] && [ "$host_count" = 1 ] && $managed && ! $expect_host && ! $explicit_tls; then
    exec "$client" "$@" --skip-ssl
fi
exec "$client" "$@"
