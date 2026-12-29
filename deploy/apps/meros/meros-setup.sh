#!/bin/sh
set -eu
umask 077
export MEROS_ENVIRONMENT="${SITE_ENVIRONMENT:-development}"

: "${MARIADB_HOST:?Set MARIADB_HOST}"
: "${MARIADB_DATABASE:?Set MARIADB_DATABASE}"
: "${MARIADB_USER:?Set MARIADB_USER}"
: "${MARIADB_PASSWORD:?Set MARIADB_PASSWORD}"
: "${SITE_URL:?Set SITE_URL}"
: "${SITE_TITLE:?Set SITE_TITLE}"
: "${SITE_ADMIN_USER:?Set SITE_ADMIN_USER}"
: "${SITE_ADMIN_PASSWORD:?Set SITE_ADMIN_PASSWORD}"
: "${SITE_ADMIN_EMAIL:?Set SITE_ADMIN_EMAIL}"
: "${SITE_THEME_SLUG:?Set SITE_THEME_SLUG}"
: "${SITE_SOURCE:?Set SITE_SOURCE}"

case "$MARIADB_PASSWORD$SITE_ADMIN_PASSWORD" in
    *'
'*) echo "Database and administrator passwords cannot contain newlines." >&2; exit 1 ;;
esac
case "$SITE_THEME_SLUG" in
    *[!a-z0-9_-]*|'') echo "SITE_THEME_SLUG must contain only lowercase letters, digits, hyphens and underscores." >&2; exit 1 ;;
esac
case "$SITE_THEME_SLUG" in
    [a-z0-9]*) ;;
    *) echo "SITE_THEME_SLUG must begin with a lowercase letter or digit." >&2; exit 1 ;;
esac
case "$SITE_SOURCE" in
    composer)
        if [ -n "${SITE_SOURCE_REPOSITORY:-}" ] || [ -n "${SITE_SOURCE_REF:-}" ]; then
            echo "SITE_SOURCE_REPOSITORY and SITE_SOURCE_REF are only valid for a Git theme." >&2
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
            echo "Invalid source site theme." >&2
            exit 1
        fi
        ;;
    *) echo "SITE_SOURCE must be composer, git or site." >&2; exit 1 ;;
esac

root=/var/www/html/public
app_env=/var/www/html/.env
lock=/var/www/html/.meros-setup-lock
if ! mkdir "$lock"; then
    if [ -d "$lock" ]; then
        echo "Setup is already running or a setup lock remains at $lock." >&2
    else
        echo "Cannot create setup lock at $lock; check site directory ownership and permissions." >&2
    fi
    exit 1
fi
trap 'rmdir "$lock"' EXIT

entries=$(find /var/www/html -mindepth 1 -maxdepth 1 ! -name .meros-setup-lock ! -name public -print -quit)
if [ -n "$entries" ]; then
    echo "Refusing to set up a non-empty site directory: /var/www/html" >&2
    exit 1
fi
if [ -L "$root" ] || { [ -e "$root" ] && [ ! -d "$root" ]; }; then
    echo "The WordPress path is not a directory: $root" >&2
    exit 1
fi
if [ -d "$root" ]; then
    entries=$(find "$root" -mindepth 1 -maxdepth 1 -print -quit)
    if [ -n "$entries" ]; then
        echo "Refusing to set up a non-empty WordPress directory: $root" >&2
        exit 1
    fi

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

mkdir -p "$root"
wp core download --path="$root"
# WP-CLI echoes prompted secrets to stdout; retain stderr for diagnostics.
if ! printf '%s\n' "$MARIADB_PASSWORD" | wp config create \
    --path="$root" --dbname="$MARIADB_DATABASE" --dbuser="$MARIADB_USER" \
    --dbhost="$MARIADB_HOST" --dbcharset=utf8mb4 --dbcollate=utf8mb4_unicode_ci \
    --prompt=dbpass > /dev/null; then
    echo "WordPress configuration failed." >&2
    exit 1
fi
echo "WordPress configuration created."
sh /etc/entrypoint.d/20-aeris-wordpress.sh

case "$SITE_URL" in
    https://*)
        php -r '
$path = "/var/www/html/public/wp-config.php";
$config = file_get_contents($path);
if ($config === false || !str_starts_with($config, "<?php")) {
    fwrite(STDERR, "Cannot configure HTTPS for WordPress." . PHP_EOL);
    exit(1);
}
$config = "<?php\n\$_SERVER[\"HTTPS\"] = \"on\";\n" . substr($config, 5);
if (file_put_contents($path, $config, LOCK_EX) !== strlen($config)) {
    fwrite(STDERR, "Cannot write WordPress HTTPS configuration." . PHP_EOL);
    exit(1);
}
'
        ;;
esac

theme="$root/wp-content/themes/$SITE_THEME_SLUG"
case "$SITE_SOURCE" in
    composer)
        # Prefer a stable release; fall back to pre-releases only when resolution failed before creating the theme.
        if ! env -u MARIADB_PASSWORD -u SITE_ADMIN_PASSWORD \
            composer create-project --no-interaction --no-scripts mirror-and-mountain/meros "$theme"; then
            [ ! -e "$theme" ] || exit 1
            echo "No stable Meros release is available; installing the latest beta release." >&2
            env -u MARIADB_PASSWORD -u SITE_ADMIN_PASSWORD \
                composer create-project --no-interaction --no-scripts --stability=beta mirror-and-mountain/meros "$theme"
        fi
        ;;
    git)
        if [ -n "${SITE_SOURCE_REF:-}" ]; then
            git -c http.followRedirects=false -c protocol.allow=never -c protocol.https.allow=always clone \
                --separate-git-dir=/var/www/html/.meros-git --branch "$SITE_SOURCE_REF" -- "$SITE_SOURCE_REPOSITORY" "$theme"
        else
            git -c http.followRedirects=false -c protocol.allow=never -c protocol.https.allow=always clone \
                --separate-git-dir=/var/www/html/.meros-git -- "$SITE_SOURCE_REPOSITORY" "$theme"
        fi
        env -u MARIADB_PASSWORD -u SITE_ADMIN_PASSWORD \
            composer --working-dir="$theme" install --no-interaction --no-scripts
        ;;
    site)
        mkdir -p "$theme"
        cp -R /run/aeris-source/. "$theme/"
        env -u MARIADB_PASSWORD -u SITE_ADMIN_PASSWORD \
            composer --working-dir="$theme" install --no-interaction --no-scripts
        ;;
esac

if [ -e "$theme/.env" ] || [ -L "$theme/.env" ]; then
    echo "Refusing to replace an existing theme .env file." >&2
    exit 1
fi
printf 'APP_KEY=base64:%s\n' "$(php -r 'echo base64_encode(random_bytes(32));')" > "$app_env"

if ! printf '%s\n' "$SITE_ADMIN_PASSWORD" | wp core install \
    --path="$root" --url="$SITE_URL" --title="$SITE_TITLE" \
    --admin_user="$SITE_ADMIN_USER" --admin_email="$SITE_ADMIN_EMAIL" \
    --skip-email --prompt=admin_password > /dev/null; then
    echo "WordPress installation failed." >&2
    exit 1
fi
echo "WordPress installed."
unset MARIADB_PASSWORD SITE_ADMIN_PASSWORD
wp theme activate "$SITE_THEME_SLUG" --path="$root"
wp meros:install framework --required-only --path="$root"
rewrite_config=$(mktemp)
printf 'apache_modules:\n  - mod_rewrite\n' > "$rewrite_config"
WP_CLI_CONFIG_PATH="$rewrite_config" wp rewrite structure '/%postname%/' --hard --path="$root"
WP_CLI_CONFIG_PATH="$rewrite_config" wp rewrite flush --hard --path="$root"
rm "$rewrite_config"
if [ ! -f "$root/.htaccess" ]; then
    echo "WordPress rewrite rules were not written." >&2
    exit 1
fi
wp eval '
if (!config("app.key")) {
    WP_CLI::error("Meros application key is missing.");
}
foreach (\MM\Meros\Facades\Framework::tables()->init() as $table) {
    if ($table->isRequired() && !$table->isInstalled()) {
        WP_CLI::error("Required Meros table is missing: " . $table->getName());
    }
}
WP_CLI::success("Meros application key and required tables verified.");
' --path="$root"
