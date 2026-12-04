# WordPress environment templates

`compose.yaml` defines one WordPress runtime and its private MariaDB database.
Use a unique Compose project name, site-files directory, port and credentials
for every environment. The base template is also the starting point for
staging and production; `compose.dev.yaml` adds a separate development tools
service and an optional testing database. `compose.setup.yaml` adds a
short-lived setup job. The site manager currently uses the development
overlay for every environment; these templates are not production-ready.

The managed runtime and standalone theme Dev Container both use ServerSideUp
PHP 8.4 with Apache, Imagick and MariaDB 10.11. The standalone container
combines the web server and development tools; the managed templates separate
them into separate services. Both development
images include Node 22 and Composer. WP-CLI 2.12 is included in the managed
runtime alongside the MariaDB client required by WP-CLI database commands.
Both are inherited by its development and setup images, so site operations
do not depend on development tools. The runtime also includes Composer from
the ServerSideUp base image.
The standalone image retains its existing passwordless sudo and permissive
development-directory permissions for compatibility; the managed images do
not copy them.

The standalone Dev Container's post-create command remains a Dev Container
lifecycle hook: it runs after the theme is mounted and creates the local
WordPress installation. It is not a general-purpose image entrypoint.
The worker sets `MEROS_ENVIRONMENT` to the site's environment and does not
invoke the legacy bootstrap. SSH and sync overlays remain available for
compatibility, but native selective environment sync is worker-owned and does
not require managed SSH or a sync overlay. See the main README for its API
contract.

## Aeris environment metadata

All managed PHP images expose `AERIS_MANAGED=true` and
`AERIS_ENVIRONMENT_TYPE=dev|stage|production` as environment variables and PHP
**string** constants. The worker maps development to `dev`, staging to `stage`
and production to `production`, overriding inherited worker-host values.
The existing `MEROS_ENVIRONMENT` values are unchanged. When using Compose
manually, keep `SITE_ENVIRONMENT` and `AERIS_ENVIRONMENT_TYPE` paired as shown
in `.env.example`.

PHP loads these constants before application scripts through an image-owned
`auto_prepend_file`, so Meros, plugins and WP-CLI see the same destination
metadata after provisioning, cloning, syncing or restoring a site. The values
are not stored in theme files or copied from the source environment. SSH
sessions also receive both variables. PHP's direct `-r` snippets do not execute
`auto_prepend_file`; run a PHP script or use `wp eval` when inspecting constants.

```php
if (defined('AERIS_MANAGED') && AERIS_MANAGED === 'true') {
    $environment = AERIS_ENVIRONMENT_TYPE; // dev, stage or production
}
```

Rebuild the managed images and recreate existing site containers to apply this
to already-provisioned sites; no WordPress or Meros configuration edits are needed.
Setup and runtime startup configure `WP_DEBUG` as a boolean expression based on
the current environment: enabled for `dev`, disabled for `stage` and `production`.
Restore generates the same expression, and sync leaves the destination
WordPress configuration intact. Runtime startup also updates older managed
configurations, so an existing development site's `WP_DEBUG=false` is corrected
when its rebuilt container starts.

## Managed theme editor

`compose.editor.yaml` is a standalone, worker-controlled development-only
sidecar. It builds the `editor` target: code-server 4.146.0 (official arm64/amd64
tarball with pinned SHA256), PHP/Composer/Git and Node 22/npm. It mounts just
`EDITOR_THEME_SOURCE` at the exact `EDITOR_THEME_PATH`, a private password file
read-only, and the per-project `editor_home` volume. Its HTTP listener is
published to an ephemeral host **loopback** port and always uses password auth.
Do not expose it directly or change auth to `none`.

The browser terminal runs Bash as the unprivileged `www-data` editor account,
with `/home/www-data` as its persistent home. This shell is configured only in
the editor image; it does not enable SSH or change the WordPress runtime account.

The worker's separate gateway authenticates browser sessions, strips its
`/editor/{slug}/` prefix on the backend hop, supplies a server-only code-server
cookie and supports WebSocket upgrades. Management API client TLS and bearer
authentication are unchanged. See the main README for the full endpoint and
`AERIS_EDITOR_*` configuration contract and the disposable Docker transport test.

SSH additionally uses `editor_ssh_home` for persistent VS Code Remote SSH files
and includes Node/npm. Forwarding remains off by default. The worker sets
`SSH_EDITOR_FORWARDING=yes` only for an opened explicit development workspace;
the entrypoint then permits local TCP forwarding to loopback targets only.
It independently refuses to enable forwarding in staging/production. Neither
editor home is mounted into site files or included in backups. Closing editing
is mandatory before backup, sync, clone, restore or destructive lifecycle work.
Deleting site data does not delete these separately managed editor home volumes;
operators may remove only the exact site's volumes if they no longer need them.

Both editor and workspace-enabled development SSH startup install/update the
bundled dependency-free extension `mirror-and-mountain.aeris-editor-idle` version
`1.0.0`. Source lives at `/opt/aeris-editor-idle`; only its own extension files
and registry entries are updated. User settings and unrelated extensions are
preserved. The versioned extension folder
`mirror-and-mountain.aeris-editor-idle-1.0.0` is installed in:

- `/home/www-data/.vscode-server/extensions`
- `/home/www-data/.vscode-server-insiders/extensions`
- `/home/www-data/.local/share/code-server/extensions`
- `$VSCODE_AGENT_FOLDER/extensions`, when explicitly configured at startup.

It activates via `onStartupFinished` in the workspace extension host, including
Remote SSH and code-server. Unsaved document edits, saves and real keyboard/mouse
selection changes write `/home/www-data/.aeris-editor/activity` at most once per
ten seconds (with a trailing write for the last interaction). No document
contents are stored. The worker polls this file's metadata and PTY timestamps,
and atomically publishes `/home/www-data/.aeris-editor/idle-status.json` every
monitor cycle. The bridge directory is mode `0700`, files `0600`, and each is
owned by `www-data`. Status contains `state`, `generation`, UTC `updated_at`,
`idle_expires_at`, `idle_timeout_seconds`, and `idle_warning_seconds`.

The extension displays a native five-minute warning with **Keep editing**, even
when no terminal is open. It reports stale/unavailable worker status explicitly;
polling and worker status/warning writes never count as activity. No marketplace
download, user shell/profile edits, or theme-tree scans are required. Validate
these dependency-free behaviors with
`node --test deploy/wordpress/editor-idle/*.test.js` from the worker repository.

## Files and permissions

The setup job installs WordPress under `SITE_FILES_PATH/public/`.
The runtime serves `/var/www/html/public`, and the dev tools container mounts
the same site directory and starts in that WordPress root. WordPress core,
plugins and themes must be writable by the web user to support wp-admin
installation and updates. Site files, database credentials and generated
configuration must be kept outside version control.

Both images run as `www-data`, defaulting to UID/GID 33. Set `SITE_UID` and
`SITE_GID` before building to match the intended site-files owner where
appropriate; the two images must use the same IDs. Bind-mount ownership is
also affected by Docker Desktop and rootless Podman user-namespace mappings,
so verify the actual permissions on the target host. These templates do not
automatically change host file ownership.

This is not a production security configuration. In particular, writable
uploads need execution protections and the site needs an appropriately secured
ingress, isolated credentials, backups and a reviewed update strategy. The
development test database uses an empty root password on the private Compose
network and must not be used in staging or production.

## Try a local environment

1. Copy the repository's `.env.example` to `.env` and replace both database
   passwords with unique values.
2. Set the site URL, administrator credentials and theme slug in `.env`, then
   create an empty `data/example-dev/` directory. Ensure the container user can
   write there. Protect the `.env` file: it contains credentials.
3. Run the setup job. It starts MariaDB if needed, installs WordPress and the
   Meros theme, and exits. It does not start the web server:

   ```sh
   docker compose --env-file .env -f deploy/wordpress/compose.yaml \
     -f deploy/wordpress/compose.setup.yaml --profile setup \
     --project-name aeris-example-dev run --rm --build setup
   ```

4. Start the site, with or without the development tools service:

   ```sh
   docker compose --env-file .env -f deploy/wordpress/compose.yaml \
     --project-name aeris-example-dev up -d --build

   # For development, add the tools service:
   docker compose --env-file .env -f deploy/wordpress/compose.yaml \
     -f deploy/wordpress/compose.dev.yaml \
     --project-name aeris-example-dev up -d --build
   ```

5. Open the configured `SITE_URL`. WP-CLI works in the runtime without the
   development tools service:

   ```sh
   docker compose --env-file .env -f deploy/wordpress/compose.yaml \
     --project-name aeris-example-dev exec wordpress \
     wp --path=/var/www/html/public core version
   ```

For a new theme, set `SITE_THEME_SOURCE=composer` (the default). The setup
job uses `composer create-project` with scripts disabled to avoid generating
the standalone Dev Container configuration. For an existing Meros theme
repository, set `SITE_THEME_SOURCE=git`, `SITE_THEME_REPOSITORY`, and optionally
`SITE_THEME_REF` to a branch or tag. Composer install scripts are disabled.
Git metadata is kept outside the web root, and the runtime denies `.git` HTTP
paths. Only use repositories you trust. Repository authentication is not
configured yet; do not put credentials in the repository URL. The worker applies
its own Git-host allowlist; direct Compose usage is operator-managed.

The job requires an empty site directory and a dedicated empty database whose
user can see all its tables. It refuses to overwrite existing files or data.
If setup fails partway through, it leaves the partial site and database intact
and refuses a retry until they have been inspected and explicitly recovered.
The generated Meros application key is stored outside the web root. Database
and administrator passwords must not contain newlines; they are passed to the
job via its environment, which is visible to container-runtime administrators.

Add `--profile testing` to start the disposable `test-db` service. Install the
theme's WordPress test checkout and Composer test dependencies before running
its test commands. The checkout inside the tools container is lost if that
container is recreated.

The included MariaDB client requires TLS by default, while the local Compose
database does not provide it. For WP-CLI database commands against this
private local database, pass `--skip-ssl`, for example `wp db check
--skip-ssl`. Do not disable TLS when connecting to a remote database that
requires it.

Use `podman compose` with the same files to try Podman. HTTP is published
only on localhost; TLS, Cloudflare Tunnel and production ingress are not
included. Image tags are versioned but not digest-pinned; review and pin them
before deployment.
