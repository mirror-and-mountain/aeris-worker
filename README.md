# Aeris Worker

Aeris Worker is a standalone Go worker and `aeris` CLI for managing
WordPress environments. A separate Laravel portal can connect to workers
through their HTTP APIs. The worker owns runtime operations on its host; it
does not access the portal database or Laravel application key.

## Installation

Requirements:

- Go 1.22 or later for a native build.
- Docker Engine/Desktop with Docker Compose v2 and access to its daemon for
  site operations. Podman with a working Compose provider is also supported.
- A Linux or macOS worker host, private persistent storage, and network access
  to download WordPress, Composer packages and container images.
- OpenSSL for the optional credential helper; `cloudflared` on `PATH` only if
  using managed Cloudflare connectors.

Build from this independent repository (no PHP checkout is required):

```sh
git clone https://github.com/mirror-and-mountain/aeris-worker.git
cd aeris-worker
go build -o bin/aeris ./cmd/aeris
./bin/aeris help
```

`make build` builds the same binary. Keep `deploy/wordpress/` alongside the
installation, or copy it to a permanent absolute path. The binary does not
embed those templates. Aeris provisions Meros WordPress themes; it does not
rename the framework, starter package, theme slug, or `wp meros:*` commands.

### Installable bundles

The worker accepts a bundle containing an executable `aeris`, executable
`install.sh`, `bundle.json`, `deploy/wordpress/`, and private
`credentials/worker.crt`, `worker.key`, `ca.crt` and `token` files. The JSON
contract is `{"listen":"0.0.0.0:8081","version":"v1.2.3"}` (choose an
available port; macOS user services require a port of 1024 or higher). The server
certificate must be a TLS server certificate with DNS/IP SANs for the URL the
portal uses. `ca.crt` must be a CA certificate that trusts the portal's
clientAuth certificate; the server certificate must chain to that CA. The
portal's client certificate must carry clientAuth usage. Its private key and
the CA signing key are not in the bundle. The bundle token must be at least 32
characters.
Portal URL, token and client credentials are pre-registered: install does not
perform enrollment or contact the portal.

From the bundle root, run `./install.sh` and type `install` to confirm.
The installer checks the executable's target OS/architecture and never
replaces an existing installation or command.

On Linux, installation is host-wide and requires administrator privileges
(`install.sh` invokes `sudo` when needed). The executable and WordPress
templates are installed under `/opt/aeris-worker`, credentials under
`/etc/aeris-worker/credentials`, and private site data under
`/var/lib/aeris-worker`. A systemd system service starts at boot, and the
command is `/usr/local/bin/aeris`.

On macOS, install as the signed-in user, without `sudo`. Everything belongs to
that user: the worker is in `~/.aeris/worker`, credentials in
`~/.aeris/credentials`, site data in `~/.aeris/data`, logs in `~/.aeris/logs`,
and its command in `~/.aeris/bin/aeris`. A launch agent starts at login, not
at system boot; the worker and Docker Desktop need the user session. Add
`~/.aeris/bin` to your shell's `PATH` or invoke the command by its full path.
Each macOS user has a separate installation.

After confirming, the installer registers and starts the service and verifies
that the service manager reports it active and that its local listener presents
the exact TLS certificate installed for this worker. It also checks `docker
info` or `podman info` and the matching `compose version` command as the
service will run them, without starting or changing containers. The Linux service
uses a sanitized root-owned `PATH` and root's own `HOME`. On macOS the agent
uses the installing user's `PATH`, `HOME`, and Docker or Podman configuration;
start Docker Desktop or the Podman machine before installing and when using
the worker. This local readiness check does not verify public
DNS, firewall/routing, portal authentication, or an end-to-end portal request.
Docker or Podman must be installed and available to the service account.
The installer cannot detect unrelated manually configured Aeris processes.

After uninstall, the private site data directory remains at
`/var/lib/aeris-worker` on Linux or `~/.aeris/data` on macOS. To explicitly
reattach it, run `sudo ./aeris install --bundle . --reuse-data` on Linux or
`./aeris install --bundle . --reuse-data` on macOS; the installer validates the
private directory, Aeris lock marker, and recorded site/project ownership,
checks that no worker currently holds the data lock, and asks you to type
`install reuse` followed by the displayed data path. Unrelated, malformed, writable, or
symlinked directories are rejected. Reattachment preserves site files and
databases and holds the worker lock while installation files are created.

Run `sudo aeris decommission` on Linux or `~/.aeris/bin/aeris decommission`
on macOS to stop only containers belonging to recorded
Aeris Compose projects. It disables the worker service and preserves site
files, databases, volumes, configuration, and credentials. Use `aeris run`
to re-enable and restart the service. `aeris uninstall` removes only the
Aeris service, command link, installation, and credentials; it refuses while
managed containers are running and preserves all site data. The uninstall
check holds the worker's data lock while it inspects recorded projects, so the
service cannot restart between the check and removal.

Use `sudo` with lifecycle commands on Linux; do not use it on macOS.

Run `aeris status` (or `~/.aeris/bin/aeris status` on macOS) to check the
installed service without changing it. It exits with status 0 when the service
manager reports the worker running, and 1 when it is stopped or cannot be
checked. This does not verify the API listener or portal connectivity. `aeris
run` starts the installed background service; `aeris serve` instead runs the
API in the foreground using environment variables and does not start the
installed service.

To update, stop the worker and run `aeris update --tag v1.2.3`; confirm
the exact tag. Stable and prerelease tags such as `v1.2.3-rc.1` are accepted;
branches and moving refs are not. Update requires Git, Go 1.22+, and outbound
access to the fixed Aeris GitHub repository plus the Go module, checksum, and
toolchain origins required by that tag. It sets `GOTOOLCHAIN=auto` so Go can
bootstrap a newer toolchain when the tagged source requires one. It builds the
executable and WordPress templates from the same exact source tag, then
atomically replaces both while preserving credentials, configuration, and site
data. It starts and checks the updated service; if startup fails, it restores
the prior executable, templates, and configuration and attempts to restart the
previous worker.
The worker verifies the checkout matches the requested Git tag, but does not
verify signed tags or a commit digest; protect release tags from being moved.

The install also registers an independent update runner (a systemd oneshot
service or launchd agent). The authenticated portal API reports the running
binary's `version` and boolean `updates_supported` at `GET /v1/worker`.
Updates are unavailable until the service environment has Git and Go
1.22+ executables; the endpoint includes an actionable
`updates_unavailable_reason`, and `POST /v1/worker/updates` rejects requests
without recording acceptance when those prerequisites are missing.

An authenticated `POST /v1/worker/updates` with
`{"version":"v1.2.3"}` returns HTTP 202. Prerelease targets such as
`v1.2.4-rc.1` are accepted only when the installed worker is already a
prerelease version.
The endpoint returns `{"state":"accepted","version":"v1.2.3"}` after the
request is durably stored and the independent runner is scheduled.
`GET /v1/worker/updates` reports `idle`, `accepted`, `running`, `succeeded`, or
`failed`, with nullable
`version` and `error` fields. State is stored privately under
the installation directory and survives worker service restarts; a successful result
remains `succeeded` until another update is accepted, rather than resetting to
`idle`. If the worker restarts with an accepted or running update, startup
restarts the independent executor even when the requested binary is already
installed. Only that executor records `succeeded`, after confirming service
TLS readiness and the exact installed version.

The runner is independent of the worker service so stopping/restarting the API
does not kill its update job. Update requests are serialized, rejected while
site provisioning/lifecycle or synchronization work is active, and site plus
native connector mutation endpoints remain blocked while an update is accepted
or running.
The runner stops the worker gracefully before replacing its executable and
matching WordPress templates, then verifies TLS readiness and the new binary
version. It restores the prior executable, templates, and configuration if
readiness fails. Updates still require outbound GitHub and Go module/toolchain
access; if an accepted job cannot build, its status becomes `failed` and is
never represented as success.

### Docker images

Build the standalone worker image from the repository root:

```sh
docker build -t aeris-worker:local .
docker run --rm aeris-worker:local version
```

The image includes the `aeris` binary, Docker CLI/Compose and WordPress Compose
templates. It does not contain a Docker daemon, portal, site data or credentials.
For runtime operation it needs explicit access to a trusted Docker daemon.
Mounting a daemon socket grants host-level control; never expose it to untrusted
users. Bind-mount the private data directory at the **same absolute path** on
the Docker host and inside the worker, since Compose creates sibling containers.
Mount token/TLS files read-only and use the TLS settings below for a non-loopback
API listener. Set `AERIS_SITE_HEALTH_MODE=container` if host-published HTTP ports
are unreachable from the worker container. Portal SSH sync and managed ingress
also require reachability to the host's published ports; a bridged worker's
loopback is not the Docker host's loopback. Native execution is recommended,
particularly on Docker Desktop; Docker host networking requires explicit
platform support and is not portable.

The site images are separate from the worker image and are normally built by
Compose on first provisioning. To prebuild the default UID/GID 33 variants:

```sh
docker build --target runtime -t aeris-site-runtime:33-33 deploy/wordpress
docker build --target development-tools -t aeris-site-dev-tools:33-33 deploy/wordpress
docker build --target setup -t aeris-site-setup:33-33 deploy/wordpress
docker build --target ssh -t aeris-site-ssh:33-33 deploy/wordpress
```

Use matching `--build-arg WWW_UID=... --build-arg WWW_GID=...` and image tags
when overriding the site UID/GID.

### Start a native worker

Start the API with a unique random token of at least 32 characters and private
local storage. The Compose directory must be an absolute path:

```sh
export AERIS_API_TOKEN='<your-random-token>'
export AERIS_DATA_DIR="$HOME/aeris-worker-data"
export AERIS_COMPOSE_DIR="$(pwd)/deploy/wordpress"
export AERIS_CONTAINER_ENGINE=docker # or podman
./bin/aeris serve
```

The data directory must not be accessible to group or other users; it is
created with mode `0700` if it does not exist. Podman or Docker and a working
Compose provider are required.

It listens on `127.0.0.1:8081` by default; `serve --listen` selects another
address. Plain HTTP is permitted only on explicit loopback IP listeners.
`GET /healthz` requires no bearer token, while `GET /v1/worker` and site endpoints
require `Authorization: Bearer <token>`.

### Secure portal connections

Set `AERIS_TLS_CERT` and `AERIS_TLS_KEY` to a PEM server certificate chain and
private key to enable native HTTPS. Non-loopback listeners require TLS.
The certificate must match the DNS name/IP used by clients. TLS 1.2 or newer
is required. Optionally set `AERIS_TLS_CLIENT_CA` to a PEM client CA bundle to
require mutual TLS on **all** endpoints, including health checks. Bearer tokens
remain required for protected API endpoints even with a valid client certificate.

`AERIS_API_TOKEN_FILE` reads a mounted token file instead of an environment
token; set only one token source. Tokens must have at least 32 characters and
no whitespace (a final newline in a token file is allowed).

For a portable private-CA test setup:

```sh
sh deploy/create-worker-credentials.sh /new/private/credentials worker.example.com
export AERIS_TLS_CERT=/new/private/credentials/worker/worker.crt
export AERIS_TLS_KEY=/new/private/credentials/worker/worker.key
export AERIS_TLS_CLIENT_CA=/new/private/credentials/worker/ca.crt
export AERIS_API_TOKEN_FILE=/new/private/credentials/worker/token
./bin/aeris serve --listen 0.0.0.0:8081
```

The helper refuses existing output directories. It issues 90-day certificates;
renewal and revocation are not automated. Keep the CA signing key private and
mount only the `portal/` subdirectory into the portal, never the worker's
server key. For container-to-host testing use `host.docker.internal` as the
certificate DNS name and endpoint, or your actual resolvable host name.
This script is optional; existing PKI and public certificates are supported.

The CLI always verifies server certificates using system trust or a private CA
at `AERIS_WORKER_CA_CERT`. Configure `AERIS_WORKER_CLIENT_CERT` and
`AERIS_WORKER_CLIENT_KEY` for mutual TLS. Redirects are not followed. Each
worker should have a unique token; rotate credentials and restart processes
after replacing certificates or tokens. Restrict listener reachability as
appropriate for your network.

Alternatively terminate HTTPS at an operator-managed proxy and forward to an
explicit loopback HTTP listener. Verify/enforce client certificates at that
proxy if using mutual TLS. Neither Cloudflare nor a particular host OS is
required.

### Pairing with a PHP portal

Register the worker's reachable HTTPS base URL in the portal, with the same
bearer token and the CA certificate that signs the worker certificate. If
`AERIS_TLS_CLIENT_CA` is set, also configure the portal's client certificate
and private key (the helper's `portal/portal.crt` and `portal/portal.key`).
These files must be readable by the PHP process, not merely by the host.
Do not disable certificate verification. Check authenticated `GET /v1/worker`
before provisioning; `/healthz` alone does not verify bearer authentication.

The HTTP interoperability change is limited to the worker identity:
`GET /v1/worker` now returns
`{"api_version":"1","service":"aeris-worker"}`. Update any PHP validation of
the old `service` value. All `/v1` paths, request/response field names, status
codes, bearer authentication and TLS behavior are unchanged. No PHP package
or live portal is modified here; existing portal-specific environment/config
names do not automatically change. Map its URL/token/TLS settings to the
values below, and update any process invocation from `meros` to `aeris`.

There are no legacy worker environment aliases. Replace the old `MEROS_`
prefix with `AERIS_` for these settings:

| Worker environment variable | Purpose/default |
| --- | --- |
| `AERIS_API_TOKEN` | Bearer token, at least 32 non-whitespace characters |
| `AERIS_API_TOKEN_FILE` | Alternative mounted token file; mutually exclusive with the token above |
| `AERIS_DATA_DIR` | Required private persistent worker directory |
| `AERIS_COMPOSE_DIR` | Required WordPress Compose template directory |
| `AERIS_CONTAINER_ENGINE` | `docker` or `podman`; default `podman` |
| `AERIS_TLS_CERT` | PEM server certificate chain |
| `AERIS_TLS_KEY` | PEM server private key; required with certificate |
| `AERIS_TLS_CLIENT_CA` | Optional PEM CA bundle requiring client certificates |
| `AERIS_SITE_UID`, `AERIS_SITE_GID` | Site ownership IDs; default `33` each |
| `AERIS_SSH_BIND_ADDRESS` | Published site SSH bind IP; default `127.0.0.1` |
| `AERIS_SSH_PUBLIC_HOST` | DNS name or unbracketed IP returned for desktop editing; default `localhost`; does not change binding or configure reachability |
| `AERIS_EDITOR_LISTEN` | Separate browser gateway, literal loopback IP and port; default `127.0.0.1:8091`; `off` disables browser editing |
| `AERIS_EDITOR_PUBLIC_URL` | Browser gateway origin; HTTPS for remote access, HTTP only for loopback; default `http://localhost:<gateway-port>` |
| `AERIS_GIT_ALLOWED_HOSTS` | Comma-separated trusted theme hosts; defaults to `github.com,gitlab.com` |
| `AERIS_SITE_HEALTH_MODE` | `local` (default) or `container` |
| `AERIS_EXPERIMENTAL_PUBLIC_SITE_URLS` | Enable experimental public HTTPS addresses; default `false` |

The Go CLI's client settings are `AERIS_WORKER_URL` (default
`http://127.0.0.1:8081`), `AERIS_WORKER_CA_CERT`,
`AERIS_WORKER_CLIENT_CERT`, `AERIS_WORKER_CLIENT_KEY`, and the same
`AERIS_API_TOKEN`/`AERIS_API_TOKEN_FILE` token settings. PHP clients do not
read these Go CLI settings automatically.

The container-only DB helper flag is now `AERIS_LOCAL_DB_COMPAT`.
The Meros framework integration deliberately retains `MEROS_ENVIRONMENT`,
`MEROS_TEST_DB_*`, `mirror-and-mountain/meros`, `wp meros:install`,
`wp meros:env`, theme slugs and the framework's `/run/meros-sync` paths.
Container images/projects/networks and the group label now use Aeris names
(`aeris-site-*`, `aeris-*`, `aeris-sync-*`, `aeris.site.group`); this is a fresh
installation, not an in-place migration of existing worker data.

In another terminal, with the same `AERIS_API_TOKEN`:

```sh
./bin/aeris site create --slug example --title "Example" --port 8082 \
  --admin-user admin --admin-email admin@example.test --password-stdin
./bin/aeris site list
./bin/aeris site status example
./bin/aeris site stop example
./bin/aeris site remove example
./bin/aeris site start example
```

Site status and list requests inspect the owned Compose services for settled
sites. All required services must be running, with no pending or failed health
check, to report `ready`; stopped containers report `stopped`, absent containers
`removed`, and partial/unhealthy runtimes `failed` with an explanation. Engine
inspection errors are returned, never replaced with a saved ready state.
Observations preserve pending/failed operations and never start containers.
Starting the worker API does not automatically start stopped sites.

The create command reads the password from standard input (finish with EOF);
avoid putting passwords in shell history or command arguments. Set
`AERIS_WORKER_URL` to connect to a different worker. Non-loopback URLs must
use HTTPS. Site creation is asynchronous: poll the status until `ready` or
`failed`. A site's files, private metadata and provisioning log are stored in
`AERIS_DATA_DIR/<slug>/`; failed or existing data is not overwritten or
automatically deleted. Inspect `provision.log` before any manual recovery.
New sites use `/%postname%/` pretty permalinks and Apache rewrite rules.

Instead of `--port`, `--auto-port` asks the worker to select an available
loopback port; API clients can send `"auto_port": true` with `port` omitted or
zero. The worker reserves its selection in its own site records, including for
stopped sites. Port availability is checked in the worker's network namespace;
another process (or the container engine's host) can still claim the port
before Compose binds it. A bind failure leaves the site in a failed state for
inspection, not an automatic retry. This is not a host-wide reservation or
tenant-isolation guarantee.

To start from an existing **trusted public** Meros theme repository instead:

```sh
./bin/aeris site create --slug example --title "Example" --port 8082 \
  --admin-user admin --admin-email admin@example.test --password-stdin \
  --theme-source git --theme-repository https://github.com/example/theme.git \
  --theme-ref main
```

The ref is optional and selects a branch or tag; omit it for the default
branch. Git authentication, private repositories and arbitrary commit IDs are
not yet supported. URLs must use HTTPS without credentials, a port, query,
fragment or escapes. The worker allows `github.com` and `gitlab.com` by
default; operators can set `AERIS_GIT_ALLOWED_HOSTS` to a comma-separated list
of explicitly trusted DNS hostnames. Redirects are disabled. The allowlist
is not a network sandbox: trusted repository code and Composer dependencies
can execute inside the site environment. Use only trusted sources, and do not
expose this experimental worker to untrusted customers.

Git metadata lives outside the public WordPress root; the runtime also denies
HTTP access to `.git` paths. Composer installs dependencies with scripts
disabled, matching new-site setup. Themes requiring their own install scripts
need an explicit manual setup step. Repositories containing an existing theme
`.env` are refused and partial setups are retained for inspection.

`stop` stops containers; `remove` removes containers and networks while
retaining site files and named database volumes. `start` restarts a stopped
site or recreates removed containers from the retained data. The optional
test database uses temporary storage and is not preserved. Operations are
refused while provisioning is in progress. Inspect `lifecycle.log` on failure;
failed provisioning is not automatically resumed.

To permanently delete a site, **including its files and database volumes**,
first back up anything you need, then explicitly confirm its slug:

```sh
./bin/aeris site delete example --confirm example
```

Deletion is irreversible. It removes the worker's site directory only after
Compose successfully removes that project's containers and volumes. An
interrupted or partially failed deletion is marked `purge_failed` and may be
retried after inspection. The portal retains a missing-site record when
deletion occurs through the CLI; it does not silently delete portal records.

The authenticated API provides site creation, listing and status plus
`POST /v1/sites/{slug}/start`, `/stop`, `/remove`, and
`DELETE /v1/sites/{slug}` with JSON `{"confirmation":"<slug>"}`. Creation
accepts either the default Composer source or `theme_source: "git"` with
`theme_repository` and an optional `theme_ref`; see same-worker environments
below for `theme_source: "site"`. Remote Git authentication is not implemented.

`aeris site update-information <slug>` (or
`POST /v1/sites/{slug}/refresh-wordpress`) reads WordPress `blogname` and `home`
together using WP-CLI in the running WordPress runtime. It atomically updates
the worker record's title and frontend URL. Invalid or unreadable information
leaves the record unchanged. Supported URLs are the site's original localhost
origin or a public HTTPS origin with the same restrictions below; subdirectory
installations are not supported. Reading an existing HTTPS URL does not require
the provisioning opt-in or configure ingress, TLS, redirects or domain ownership.
The site must be ready. Its slug and worker port remain unchanged.

The authenticated `POST /v1/sites/{slug}/wordpress-administrators` accepts a
`username`, `email` and initial `password` and creates a new administrator in
that running environment only. Existing usernames and email addresses return
HTTP 409 and are not changed. The password is passed to WP-CLI over standard
input, not stored in the worker record or passed as a command argument. If the
result is uncertain, inspect WordPress before retrying. Synchronization and
lifecycle conflicts block the operation.

To change an address, first arrange and verify domain ownership and ingress
independently, then use:

```sh
./bin/aeris site address example https://old.example.test https://new.example.test
```

The equivalent authenticated `POST /v1/sites/{slug}/address` accepts
`{"expected_url":"https://old.example.test","public_url":"https://new.example.test"}`
and returns the updated site. The worker's public-URL opt-in below is required.
It checks both live WordPress URLs, saves a private database backup under
`address-backups/`, then uses serialization-aware search/replace excluding
`guid` and verifies both URLs. A failure after mutation reports a **possibly
partial update**, retains the backup, and marks the site failed for operator
recovery; it does not automatically roll back. An identical successful retry
is idempotent. Local-HTTP-to-HTTPS changes also back up and update wp-config.
Do not delete or expose these sensitive backups without an operator policy.
Changing WordPress does not change DNS, certificates or ingress; remove the
old route before changing the URL. Reapply managed environment configuration
after an address change.

### Backup and restore API

Authenticated `GET /v1/worker` advertises `restores_supported` and
`backup_keep_stopped_supported`; clients must check these before migration.

Authenticated `POST /v1/sites/{slug}/backups` accepts an `operation_id` UUID
and optional `keep_stopped` (default false). A migration must set
`keep_stopped:true`: WordPress, development tools and SSH remain stopped from
the snapshot through cutover. Check that the operation succeeded and the site
is `stopped`; stopping it separately after an ordinary backup leaves a write
window. Reusing an operation ID with different options conflicts.

Restore uploads use `PUT /v1/restores/{operation_id}/bundle`, with raw gzip
bytes and `X-Backup-Size` and lowercase `X-Backup-SHA256` headers. The worker
verifies both before publishing a private bundle and returns
`{"operation_id":"...","size":123,"sha256":"..."}`. Compressed uploads are
limited to 10 GiB; extraction is limited to 100 GiB and one million entries.
Identical uploads are idempotent. `POST /v1/sites/{slug}/restores` accepts
`{"operation_id":"...","size":123,"sha256":"..."}` and returns HTTP 202.
Poll `GET /v1/sites/{slug}/restores/{operation_id}` for `operation_id`,
`site_slug`, `state` (`queued`, `running`, `succeeded`, `failed`), `phase`
and a sanitized `error`. Existing destinations must be ready. Same-site
environment clones may have a different source environment; the theme and
worker-local site group must match.

For a new destination, add `create` containing `theme_slug`, `environment`,
`title`, optional `public_url` and `managed_ingress`, and, for a child
environment, `source_site_slug` naming its ready root site. The root is the
record with an empty `source_site_slug`; it can use any valid environment.
Children must use different, currently unused environment names.
When the managed ingress hostname differs from the current public URL, supply
`managed_ingress_hostname` to preserve the separately owned vanity hostname;
otherwise it defaults to the public URL's hostname. The field requires
`managed_ingress:true` and a valid lowercase DNS hostname.
The worker assigns a port and fresh database/project credentials without a
repository or Composer setup; SSH is disabled. A missing public URL yields
`http://localhost:<port>`. Public URLs require the worker opt-in described
below. New siblings must match their root's theme and occupy an unused slot.
Cross-worker moves must restore the group root first and preserve the
environment site slugs; the portal orchestrates stopping source sites and
cutover. The worker does not delete source sites.

The worker preserves the destination URL, database credentials and worker
sync/SSH identity, restores the source table prefix and Meros `APP_KEY`, and
uses WP-CLI serialization-aware URL replacement while deliberately leaving
`guid` unchanged. Source infrastructure configuration is not executed or
copied. Review application-specific settings and reapply managed environment
configuration after a move. The portal must capture a safety backup before
overwriting an existing destination.

Operation journals survive bundle deletion; an identical retry returns the
original status and never reruns SQL, while differing payloads conflict.
`DELETE /v1/restores/{operation_id}/bundle` removes a settled upload, retaining
its tombstone; active operations cannot be deleted. Failed or interrupted
restores fence the site as failed and are never automatically replayed; inspect
the private restore log and retained previous files before manual recovery.
Protect operation journals, bundles, logs and previous files as sensitive data.
Repeating a failed operation returns the same failure; a new restore cannot
overwrite a failed site, and `create` cannot reuse its existing slug. There is
no API to clear this fence. Keep the migration source stopped, retain the
safety backup, and have an operator inspect and recover the partial destination.
If an operator explicitly decides a newly created destination can be discarded,
first remove and confirm its managed ingress and any dependent children, then
purge that **destination** (which destroys its files and database) and submit a
new operation UUID. Only restart a stopped source after verifying cutover has
not left another writable copy or an active destination route.

If creation sets `managed_ingress: true`, deletion is refused until the caller
has independently verified removal of that hostname's DNS and ingress and sent
`DELETE /v1/sites/{slug}/ingress` with
`{"hostname":"site.example.test","confirmed_removed":true}`. This returns
`{"status":"released"}`. The flag and original managed hostname are private
and remain bound across address changes; release the original hostname, not
the new WordPress address. Legacy records without a stored hostname use their
current URL, and pin it before a subsequent address change. Existing public
URLs without the flag retain their previous behavior.

### Experimental HTTPS site URL

For trusted development and integration testing only, operators may set
`AERIS_EXPERIMENTAL_PUBLIC_SITE_URLS=true` on a worker and provide
`--public-url https://site.example.test` to `aeris site create` (or
`public_url` in the API request). The URL must be an HTTPS origin with a
lowercase ASCII DNS hostname and no port, path, credentials or query. When
omitted, the existing localhost URL is unchanged. The opt-in is off by default.

WordPress is configured to treat requests to that site as HTTPS, but its origin
still listens on host loopback over HTTP. The operator must arrange and secure
DNS, a trusted TLS-terminating proxy or tunnel, hostname routing and origin
access independently. Never expose the origin to untrusted clients: WordPress
will treat even direct origin requests as secure. The worker's `ready` status
checks the local container only; it does not verify public DNS, certificates,
TLS, routing or correct tenant isolation. This is not a production hosting
feature. The portal's separately opt-in customer site flow is likewise limited
to trusted localhost integration testing; see the portal README.

## Site SSH

SSH is off by default. Enroll client-generated public keys only:

```sh
./bin/aeris site ssh enable example --key-file ~/.ssh/id_ed25519.pub
./bin/aeris site ssh status example
./bin/aeris site ssh disable example
```

`--key-file` is repeatable and `--port N` is optional. Human SSH enrollment
sends no private client key to the worker. SSH uses a separate per-site sidecar with that site's
workspace and private network, `www-data`, `/var/www/html/public`, PHP,
Composer, WP-CLI, rsync, SFTP and MariaDB client. The sidecar has no Docker
socket, host-wide filesystem or another site's files. Root/password login, agent and
X11 forwarding are disabled. TCP forwarding is disabled except for the explicitly
opened development theme workspace described below. The per-site Ed25519 host key persists across
disable/re-enable. Pin the returned public `host_key` in `known_hosts`; do not
disable host-key checking. Key replacement restarts the sidecar and ends old
sessions. Stopping, removing or deleting a site also stops SSH; a stopped
site reserves its port and `start` restores SSH only if still enabled.

`GET /v1/sites/{slug}/ssh`, `PUT /v1/sites/{slug}/ssh` with
`{"public_keys":["ssh-ed25519 ..."],"port":0}`, and
`DELETE /v1/sites/{slug}/ssh` return
`{"enabled":true,"port":12345,"username":"www-data","path":"/var/www/html/public","host_key":"ssh-ed25519 ...","fingerprints":["SHA256:..."]}`.
The host key and fingerprints are public; no private key is returned. A
stopped site's status reports `enabled:false` while retaining its reservation.
An interrupted or failed operation reports an error instead of claiming SSH
is running; disable or reconfigure after inspection. Keys are limited to 32,
8 KiB each, with no authorized-key options; supported algorithms are Ed25519,
RSA (at least 2048 bits), and ECDSA.

`AERIS_SSH_BIND_ADDRESS` is a literal IP address, default `127.0.0.1`. An
explicit non-loopback bind exposes the listener and requires independent
network access controls. Port zero selects a currently free port, excluding
all worker-reserved HTTP and SSH ports, including stopped sites. Port checks
are not host-wide reservations; bind races and container engine failures are
reported. The managed sidecar's WP-CLI DB import/export compatibility applies
only to the site's private `mariadb` target, not arbitrary remote databases.

### Live development theme editing

Authenticated `GET /v1/worker` advertises the optional boolean
`theme_editor_supported`. All editor management endpoints retain the existing
management API TLS/client-certificate and bearer-token requirements. No worker
API token or private SSH key belongs in a browser.

| Method and path (under `/v1/sites/{slug}`) | Result |
| --- | --- |
| `GET /theme-editor` | Current workspace status |
| `POST /theme-editor` | Prepare browser editor asynchronously; HTTP 202 while `starting`, otherwise 200 |
| `DELETE /theme-editor` | Stop browser and development SSH sidecars, revoke tickets/cookies/open WebSockets and workspace-only SSH keys; preserve independent keys and editor homes |
| `POST /theme-editor/desktop` with `{"public_key":"ssh-ed25519 ..."}` | Open a desktop workspace even from stopped, add the validated public key to a workspace-only overlay without replacing independent human/automation keys, and synchronously enable SSH |
| `POST /theme-editor/browser` | Mint `{"url":"https://editor.example/editor/{slug}/bootstrap","ticket":"<one-use-token>"}` for a ready browser editor |

Unified workspace response (all fields are present):

```json
{
  "state": "ready",
  "theme_path": "/var/www/html/public/wp-content/themes/actual-theme-slug",
  "browser_available": true,
  "browser_unavailable_reason": null,
  "desktop_available": true,
  "desktop_unavailable_reason": null,
  "ssh_host": "localhost",
  "ssh": null,
  "error": null,
  "idle_timeout_seconds": 1800,
  "idle_warning_seconds": 300,
  "idle_expires_at": "2026-12-03T12:45:00Z",
  "idle_warning": false
}
```

`state` is `stopped`, `starting`, `ready`, or `failed`. `ssh` is null or the
standard SSH status above (including `enabled`, `port`, `username`, `path`,
trimmed public `host_key`, and `fingerprints`). `browser_available` describes a
configured gateway and permitted access, not preparation/readiness: it is true
for stopped, starting, and desktop-only workspaces when the gateway is running
and access is allowed. Its unavailable reason is null when available; `state`
and `error` describe preparation or the need to close a failed workspace.
Desktop can be available before enrollment. Desktop
POST returns confirmed `ssh.enabled:true`, not a private key. Use strict
host-key verification and the returned public key in a dedicated `known_hosts`
file; for nonstandard ports its entry is `[host]:port`. A desktop-only workspace
can be `ready` without a prepared browser backend; always POST the idempotent
base endpoint to prepare its browser transport before polling for `ready` and
requesting a browser ticket. Ticket issuance still requires a healthy prepared
browser backend, never just `browser_available:true`.
Browser preparation has a five-minute deadline; desktop
preparation has a 120-second deadline. A first image build may exceed these
deadlines: inspect logs, close the failed/interrupted workspace and retry.
Desktop keys uploaded through this endpoint are leases for the current
workspace, not permanent enrollment: Close removes them and ends their sessions.
Reopening with a different administrator's key does not reactivate old keys.
Only keys already independently enrolled through the existing SSH API retain
that independent authorization. Browser leases additionally expire after one hour.
Always close editing when finished or when organization access changes.

Ready workspaces automatically close after **30 minutes without activity across
either transport**, using the same secure Close operation (including SSH/session
termination and workspace-key revocation). A five-minute warning appears inside
the browser editor and in existing browser/desktop terminals. Terminal notices
do not modify shell profiles. `idle_expires_at` is a UTC ISO timestamp, or null
when no live idle timer exists; `idle_warning` indicates the final five minutes.
Portal and gateway status polling, health checks, open connections, and SSH or
WebSocket keepalives **never** extend the timer.

Trusted keyboard, input, click and scroll events in the browser editor extend
the shared deadline. The bundled dependency-free first-party VS Code extension
`mirror-and-mountain.aeris-editor-idle` also reports unsaved document edits,
saves, and keyboard/mouse selection changes in the active desktop/browser editor.
Background document reloads and programmatic selection changes are ignored.
It displays a native five-minute warning even with no terminal open; **Keep
editing** explicitly renews activity. Its status-bar item shows the deadline
and reports stale/unavailable worker status as an explicit error.

The private bridge is `/home/www-data/.aeris-editor/activity` (extension-written)
and `/home/www-data/.aeris-editor/idle-status.json` (worker-written). Status
contains `state`, `generation`, UTC `updated_at`, and the timeout/warning/expiry
fields above. Each sidecar has its own persistent-home bridge; activity in
either extends the common workspace deadline. The worker samples activity-file
metadata and Linux PTY access/modification timestamps every five seconds, never
terminal contents or process/network byte counters. It does not recursively
scan the theme tree. Worker status writes, warning notices, extension status
polls, Git refreshes, and socket keepalives do not renew activity. Expiry is
enforced on the monitor cadence plus bounded container cleanup.

The images install/update only this extension at editor/workspace-SSH startup,
preserving unrelated extension files, registry entries and settings. The
extension activates on startup in the workspace extension host. Browser status
failures are visible and logged; neither client claims closure solely because
its local countdown reached zero. Observation failures are logged and do not
silently disable expiration; cleanup failures remain fenced and are logged/retried.

The idle timer is process-local. Worker restart fences previously open workspaces
as `failed` and schedules secure Close on the first monitor tick, rather than
leaving old SSH sessions outside the timer. Existing desktop sessions are
disconnected, not resumed or given a new lease. Cleanup failures remain `failed`
and retry automatically; explicit Close is still available. Coordinate restarts
with editors and Close them first.

Only an **explicit** `development` environment with observed healthy running
WordPress/database/dev-tools and no operation/sync/recovery fence can open.
Theme paths are checked against the real existing theme directory; symlinked
theme ancestry is rejected. An open, starting, or failed workspace fences the
whole environment group against worker sync, clone, restore, backup, destructive
lifecycle and SSH/configuration mutations. Backups also require closing editing:
they pause site services and SSH to package consistent files. Portal preflight
can GET the development workspace and require `state == "stopped"` before
queueing these operations; worker-side checks remain authoritative. Closing a
workspace remains possible despite a later sync/recovery fence. A never-opened
workspace's DELETE does not disturb existing user SSH. Interrupted preparation
or a worker restart leaves a durable `failed` workspace requiring explicit stop,
never automatic session resumption.

`serve` starts a **separate loopback-only browser gateway**; it does not change
the mTLS management listener. For local operators, `http://localhost:8091` is
the default. For remote operators, configure an explicit HTTPS
`AERIS_EDITOR_PUBLIC_URL` and provision a trusted operator-managed reverse proxy
to `AERIS_EDITOR_LISTEN`. Preserve the configured public Host header, all
`/editor/` paths, request bodies and WebSocket upgrades; do not strip the site
prefix, cache editor content or log POST bodies/cookies. The gateway strips the
prefix only on its private code-server hop. Do not expose the backend ports.
The worker does not infer a public URL from site ingress or configure DNS/TLS.
Likewise, `AERIS_SSH_PUBLIC_HOST` is descriptive: remote SSH needs a reachable
`AERIS_SSH_BIND_ADDRESS` and appropriate independent firewall/access controls.

The portal should open a new tab containing a minimal auto-submitting HTML
**POST form**, with `action` equal to the returned `url` and a hidden `ticket`
field. Never put the ticket in a URL. The 60-second ticket is consumed once and
exchanged for an HttpOnly, SameSite=Lax, site-path-scoped cookie (Secure for
HTTPS), expiring after one hour. All assets and WebSockets require that session;
WebSockets and modifying requests require the exact configured Origin. Session
expiry and stop close upgraded connections. Tickets/cookies are memory-only,
cannot survive a worker restart, and carry no management API authority.

The isolated browser service uses code-server **4.146.0**, with official
amd64/arm64 release tarballs SHA256-verified at build time. Its random private
workspace password stays in `<data>/<site>/editor/password`, never in the
bootstrap response; even a local user reaching its ephemeral loopback port must
authenticate. The gateway logs in server-to-server and injects its backend
cookie, removing all backend Set-Cookie headers. code-server's arbitrary-port
proxy routes are disabled. The browser service mounts **only** the actual theme
tree at the exact `theme_path`, not WordPress credentials or other sites, and
has no Docker socket. It includes Node/npm, PHP, Composer and Git but needs no
GitHub account or integration. Fresh browser homes default to AI/chat features
and telemetry disabled without overwriting later user preferences. The existing
per-site SSH sidecar includes the same tools and allows only local TCP forwarding to `127.0.0.1`, `localhost`,
or `::1` while the development workspace is open. Remote forwarding, agent
forwarding and forwarding in staging/production remain disabled.

Browser preferences/extensions and desktop VS Code server files use separate
per-project `editor_home` and `editor_ssh_home` named volumes, outside site files
and backups. Stop/reopen preserves them. Operators can remove these exact
project-owned volumes after permanently deleting a site; never prune unrelated
Docker volumes. Browser credentials/state are not included in site backups.

Validation:

```sh
go test -race ./...
go vet ./...
AERIS_TEST_EDITOR_DOCKER=1 go test -v ./internal/sites \
  -run '^TestEditorDockerTransport$' -count=1 -timeout 9m
```

The opt-in test creates uniquely named disposable editor/SSH containers and
project-local fixture files, checks actual code-server HTML/assets/WebSockets
and SSH forwarding/host verification, then removes only its own resources.
It simulates surrounding WordPress runtime observation rather than touching a
real site or requiring database provisioning.

### Portal automation identity

Authenticated `PUT /v1/sites/{slug}/ssh/automation` accepts
`{"public_key":"ssh-ed25519 ...","enable":false}`. It replaces only the
site's portal automation public key, preserving human keys, worker-managed
sync keys and its host identity. `enable:true` explicitly enables SSH on a
ready site; `enable:false` preserves its current enabled/disabled state.
The automation key must be Ed25519; private keys are refused here.
`GET /v1/sites/{slug}/ssh/automation` and PUT return the six standard SSH
fields above plus `automation_fingerprint` (an empty string if not enrolled).
No private identity is returned.

DELETE SSH stops the sidecar and ends sessions, including an active portal
sync involving that environment. Public enrollments are retained for explicit
re-enabling; the runtime `authorized_keys` file is removed. Rotation while
SSH is disabled does not start a listener.

## Same-worker environments and native sync

The first site in a same-worker group is its root: its `source_site_slug` is
empty, regardless of whether its environment is `development`, `staging`, or
`production`. Create child sites on the same worker with
`theme_source:"site"` and `source_site_slug` set to the root's worker slug.
Children may use either remaining environment, but each environment name may
appear only once in the group. `theme_slug` is inherited from the root (or must
match it); it is independent of the worker slug. Initial theme seeding excludes
`.git`, `.env*`, `.meros-sync` and symlinks, and is bounded to 512 MiB/50,000
entries. The destination gets a fresh WordPress install, database and uploads.
For example:

```sh
./bin/aeris site create --slug example-stage --title "Example staging" \
  --auto-port --theme-source site --source-site-slug example \
  --environment staging --admin-user admin --admin-email admin@example.test \
  --password-stdin
```

The native worker sync does not require `environment-config`, managed JSON
policies, automation credentials, or SSH setup. It uses same-host Compose and
the worker's site-file/database helpers. Authenticated `GET /v1/worker`
advertises `selective_sync_supported:true`, version 1, the request selection
schema, and the table-list route. A portal should preflight that capability and
take its required full destination safety backup before starting an overwrite.

Use `GET /v1/sites/{slug}/tables` to list database tables for that ready site.
The response is `{"tables":["wp_options","wp_posts"]}`; up to 500 table names
are returned, using exact prefixed names that must be submitted unchanged.

Authenticated `POST /v1/sites/{root_slug}/environment-sync` accepts:

```json
{
  "operation_id": "d907bd9c-a740-4753-9020-34d227b19bfe",
  "source": "staging",
  "destination": "production",
  "selection": {
    "theme": true,
    "plugins": true,
    "uploads": false,
    "database": false,
    "tables": []
  }
}
```

At least one component must be selected. `database:true` requests the full
database and cannot be combined with `tables`; a non-empty `tables` array
requests only those source tables (up to 500). Table names are validated
against the source. Theme, plugins, and uploads are replaced as selected
directory trees; uploads are opt-in. Source `.env` variants, `.git`,
`.meros-sync` and `auth.json` are excluded; destination equivalents are retained.
The theme's cached `bootstrap/cache/config.php` is discarded, not transferred.
Database sync requires matching source/destination WordPress table prefixes.
URL replacement is serialization-aware and scoped to the copied tables;
the destination address and database connection credentials are preserved.
The destination's WordPress and tools
services are paused during replacement and resumed on success; uncertain failures
leave the destination fenced and stopped. The source and destination must be different, ready
members of the same root group, with unique environment names. No worker SSH,
framework command, source URL, or user-controlled filesystem path is accepted.

POST returns HTTP 202; poll authenticated
`GET /v1/sites/{root_slug}/environment-sync/{operation_id}` for
`queued`, `running`, `succeeded` or `failed`. `ssh_restored` remains true
because native sync does not change SSH configuration.

Operation UUIDs are durable idempotency keys: a retry with the exact same
root, endpoints, and selection returns the prior status; changing selection
conflicts. The private `.environment-sync/` directory retains operation
journals. Only one operation per logical group may run; lifecycle, destructive,
address, and SSH/configuration mutations in any member conflict while it runs.
The operation has a 30-minute deadline. Failure, cancellation, or worker restart
is never replayed. A failed operation conservatively fences the entire group
until an operator has inspected the destination and its portal safety backup
and acknowledged recovery through
`POST /v1/sites/{root_slug}/environment-sync/{operation_id}/cancel` with
`{"source":"...","destination":"..."}`. For an absent operation, this creates
a durable tombstone preventing a delayed POST from running. For a failed
operation, it releases the worker fence only; it never repeats synchronization
or restores data. The portal's safety backup is the rollback mechanism. The
destination remains failed after a potentially mutating error. The legacy
`/restore` endpoint is also restore-only and does not rerun sync work.

An opt-in Docker smoke test uses only two disposable Compose projects and
verifies full-database and selected-table sync with serialized URL rewriting,
all selectable file trees, and reverse theme-only sync preserving unselected data:

```sh
AERIS_DOCKER_NATIVE_SYNC_SMOKE=1 \
  go test ./internal/sites -run '^TestDockerNativeEnvironmentSyncSmoke$' -count=1 -v -timeout=15m
```

It uses UID/GID 33 images, downloads fresh WordPress installs, creates only
randomly named disposable projects and volumes, and removes its project-local
scratch directory. It does not inspect or use existing worker sites.

## Development

```sh
go test -race ./...
go vet ./...
make build
```

Docker integration tests remain opt-in: `AERIS_DOCKER_ADDRESS_SMOKE=1`,
`AERIS_DOCKER_NATIVE_SYNC_SMOKE=1`, `AERIS_DOCKER_RESTORE_SMOKE=1` for
disposable MariaDB/WordPress restore (including a WordPress download), and
`AERIS_TEST_REAL_COMPOSE=1` for the Podman lifecycle integration. These tests
create disposable resources and require an appropriate running engine;
ordinary Go tests do not.

## Planned environment secrets

General environment secrets are not yet implemented:

- Secrets should be scoped to a site environment, encrypted in the portal,
  write-only after saving, and sent through the authenticated TLS worker API.
  The worker should atomically write private, site-readable files outside the
  web root and mount them read-only, not put values in Compose environment
  variables, metadata, logs or API responses. WordPress bootstrap must load
  them before the Meros theme configuration, with configuration-cache
  invalidation and an explicit apply/reload result on rotation. Existing CRM
  keys such as `SALESFORCE_PRODUCTION_CLIENT_SECRET` already use `env()`;
  credentials need no CRM-specific transport.
## Runtime environments

Development has a dedicated
tools service for Node, Git, `wp meros` tests and editor access, with optional
browser and desktop development access. Staging is a production-like
promotion checkpoint; production should remain minimal.
WP-CLI is included in the shared runtime and inherited by development and
setup images; operational WordPress commands do not require development tools.

The [`deploy/wordpress/`](deploy/wordpress/) templates provide a shared
ServerSideUp runtime, a dev-only tools service, and a one-off setup job. The
worker uses them to provision sites; they are not production-ready
deployments.

The dev and stage/production images may have different permissions: dev needs
an editable theme workspace, while staging and production should limit writes
to the paths needed for uploads and WordPress-admin updates. Administrators
must be able to install and update WordPress core, themes, and plugins through
wp-admin. The exact filesystem layout and permissions remain design decisions.

## All-in-one local development image

The optional all-in-one image now lives in the separate `meros-local-container`
project, which builds the portal and worker from their own checkouts. See that
project's README for its `.env`, setup, migration and security instructions.
It is for trusted local development only, not production or shared hosts.
