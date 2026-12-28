#!/bin/bash
set -eu

# Only the managed WordPress installation on its private Compose DB gets this
# compatibility option; remote WP-CLI targets and other DBs keep their defaults.
db_command=false
db_operation=false
managed_path=false
remote=false
case "$PWD" in
    /var/www/html/public|/var/www/html/public/*) managed_path=true ;;
esac
for arg in "$@"; do
    case "$arg" in
        db) db_command=true ;;
        export|import) db_operation=true ;;
        --path=/var/www/html/public|--path=/var/www/html/public/) managed_path=true ;;
        --path=*|--path|--ssh|--ssh=*|--http|--http=*|--require|--require=*|--exec|--exec=*) remote=true ;;
    esac
done
if $db_command && $db_operation && $managed_path && ! $remote; then
    if ! host=$(/usr/local/bin/wp-real --path=/var/www/html/public config get DB_HOST --skip-plugins --skip-themes); then
        echo "Cannot determine the managed WordPress database host." >&2
        exit 1
    fi
    if [ "$host" = database ]; then
        export AERIS_LOCAL_DB_COMPAT=1
    fi
fi
exec /usr/local/bin/wp-real "$@"
