#!/bin/sh
# Sourced by the serversideup entrypoint before S6 starts; must not exit.
# Backups only accept relative symlinks inside the site files, so keep the
# public storage link relative even if `artisan storage:link` made it absolute.
if [ -d /var/www/html/public ] && [ -d /var/www/html/storage/app/public ]; then
    aeris_storage_link="$(readlink /var/www/html/public/storage 2>/dev/null || true)"
    if [ ! -e /var/www/html/public/storage ] && [ ! -L /var/www/html/public/storage ] || \
        [ "$aeris_storage_link" = /var/www/html/storage/app/public ]; then
        ln -sfn ../storage/app/public /var/www/html/public/storage || \
            echo "aeris: could not normalise public/storage link" >&2
    fi
    unset aeris_storage_link
fi
