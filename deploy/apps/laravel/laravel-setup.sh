#!/bin/sh
set -eu
umask 077

: "${MARIADB_HOST:?Set MARIADB_HOST}"
: "${MARIADB_DATABASE:?Set MARIADB_DATABASE}"
: "${MARIADB_USER:?Set MARIADB_USER}"
: "${MARIADB_PASSWORD:?Set MARIADB_PASSWORD}"
: "${DB_PASSWORD:?Set DB_PASSWORD}"
: "${APP_URL:?Set APP_URL}"
: "${SITE_TITLE:?Set SITE_TITLE}"
: "${SITE_SOURCE:?Set SITE_SOURCE}"

case "$MARIADB_PASSWORD" in
    *'
'*) echo "The database password cannot contain newlines." >&2; exit 1 ;;
esac
case "$SITE_SOURCE" in
    composer)
        if [ -n "${SITE_SOURCE_REPOSITORY:-}" ] || [ -n "${SITE_SOURCE_REF:-}" ]; then
            echo "SITE_SOURCE_REPOSITORY and SITE_SOURCE_REF are only valid for a Git source." >&2
            exit 1
        fi
        ;;
    git)
        : "${SITE_SOURCE_REPOSITORY:?Set SITE_SOURCE_REPOSITORY}"
        case "$SITE_SOURCE_REPOSITORY" in
            https://*/*) ;;
            *) echo "SITE_SOURCE_REPOSITORY must be an HTTPS URL." >&2; exit 1 ;;
        esac
        case "$SITE_SOURCE_REPOSITORY" in
            *'@'*|*'?'*|*'#'*|*'%'*|*' '*|*'
'*) echo "SITE_SOURCE_REPOSITORY must not contain credentials, query strings or escapes." >&2; exit 1 ;;
        esac
        ;;
    site)
        if [ -n "${SITE_SOURCE_REPOSITORY:-}" ] || [ -n "${SITE_SOURCE_REF:-}" ] || [ ! -d /run/aeris-source ]; then
            echo "Invalid source site code." >&2
            exit 1
        fi
        ;;
    *) echo "SITE_SOURCE must be composer, git or site." >&2; exit 1 ;;
esac

root=/var/www/html
lock="$root/.laravel-setup-lock"
if ! mkdir "$lock"; then
    if [ -d "$lock" ]; then
        echo "Setup is already running or a setup lock remains at $lock." >&2
    else
        echo "Cannot create setup lock at $lock; check site directory ownership and permissions." >&2
    fi
    exit 1
fi
stage=$(mktemp -d)
trap 'rmdir "$lock"; rm -rf "$stage"' EXIT

entries=$(find "$root" -mindepth 1 -maxdepth 1 ! -name .laravel-setup-lock -print -quit)
if [ -n "$entries" ]; then
    echo "Refusing to set up a non-empty site directory: $root" >&2
    exit 1
fi

php -r '
mysqli_report(MYSQLI_REPORT_OFF);
$db = mysqli_connect(getenv("MARIADB_HOST"), getenv("MARIADB_USER"), getenv("MARIADB_PASSWORD"), getenv("MARIADB_DATABASE"));
if (!$db) {
    fwrite(STDERR, "Cannot connect to the site database: " . mysqli_connect_error() . PHP_EOL);
    exit(1);
}
$result = mysqli_query($db, "SHOW FULL TABLES");
if (!$result) {
    fwrite(STDERR, "Cannot inspect the site database: " . mysqli_error($db) . PHP_EOL);
    exit(1);
}
if (mysqli_num_rows($result) !== 0) {
    fwrite(STDERR, "Refusing to set up a non-empty site database." . PHP_EOL);
    exit(1);
}
'
unset MARIADB_PASSWORD

# Stage the code outside the site directory, which holds the setup lock.
code="$stage/code"
case "$SITE_SOURCE" in
    composer)
        env -u DB_PASSWORD composer create-project --no-interaction --no-install --no-scripts laravel/laravel "$code"
        ;;
    git)
        if [ -n "${SITE_SOURCE_REF:-}" ]; then
            git -c http.followRedirects=false -c protocol.allow=never -c protocol.https.allow=always clone \
                --branch "$SITE_SOURCE_REF" -- "$SITE_SOURCE_REPOSITORY" "$code"
        else
            git -c http.followRedirects=false -c protocol.allow=never -c protocol.https.allow=always clone \
                -- "$SITE_SOURCE_REPOSITORY" "$code"
        fi
        ;;
    site)
        mkdir "$code"
        cp -R /run/aeris-source/. "$code/"
        ;;
esac
if [ ! -f "$code/artisan" ] || [ ! -f "$code/composer.json" ]; then
    echo "The source is not a Laravel application (artisan and composer.json are required)." >&2
    exit 1
fi
if [ -e "$code/.env" ] || [ -L "$code/.env" ]; then
    echo "Refusing to use a source that contains a .env file." >&2
    exit 1
fi
cp -R "$code/." "$root/"
cd "$root"

mkdir -p storage/app/public storage/framework/cache/data storage/framework/sessions \
    storage/framework/views storage/logs bootstrap/cache
if [ -f .env.example ]; then
    cp .env.example .env
else
    : > .env
fi
chmod 600 .env

composer install --no-interaction --prefer-dist --optimize-autoloader

# Platform settings (database, URL and environment) come from the container
# environment; .env holds the application's own name and encryption key.
php -r '
$path = ".env";
$env = file_get_contents($path);
if ($env === false) {
    fwrite(STDERR, "Cannot read .env." . PHP_EOL);
    exit(1);
}
$set = function (string $key, string $value) use (&$env): void {
    $line = $key . "=" . $value;
    $pattern = "/^" . preg_quote($key, "/") . "=.*$/m";
    if (preg_match($pattern, $env)) {
        $env = preg_replace_callback($pattern, fn () => $line, $env, 1);
    } else {
        $env = ($env === "" ? "" : rtrim($env) . PHP_EOL) . $line . PHP_EOL;
    }
};
$name = trim(preg_replace("/[^\\p{L}\\p{N} ._-]+/u", "", getenv("SITE_TITLE")) ?? "");
$set("APP_NAME", "\"" . ($name === "" ? "Laravel" : $name) . "\"");
$set("APP_KEY", "base64:" . base64_encode(random_bytes(32)));
if (file_put_contents($path, $env, LOCK_EX) !== strlen($env)) {
    fwrite(STDERR, "Cannot write .env." . PHP_EOL);
    exit(1);
}
'
echo "Laravel environment file created."

# Relative so backups can carry the link; absolute links are not portable.
ln -sfn ../storage/app/public public/storage
php artisan migrate --force
echo "Laravel database migrated."

if [ -f package.json ] && [ ! -f public/build/manifest.json ]; then
    if [ -f package-lock.json ]; then
        npm ci --no-audit --no-fund
    else
        npm install --no-audit --no-fund
    fi
    npm run build --if-present
fi
echo "Laravel application installed."
