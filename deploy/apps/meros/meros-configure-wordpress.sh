#!/bin/sh
set -eu

if [ -f /var/www/html/public/wp-config.php ]; then
    wp config set WP_DEBUG "defined('AERIS_ENVIRONMENT_TYPE') && AERIS_ENVIRONMENT_TYPE === 'dev'" \
        --raw --path=/var/www/html/public
fi
