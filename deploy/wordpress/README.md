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
invoke the legacy bootstrap. The optional SSH and sync overlays are managed
by the worker; see the main README for enrollment, host-key pinning and the
same-worker managed sync contract.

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
