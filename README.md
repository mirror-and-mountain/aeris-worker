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
`title`, optional `public_url` and `managed_ingress`, and, for staging or
production, `source_site_slug` naming the ready destination development root.
When the managed ingress hostname differs from the current public URL, supply
`managed_ingress_hostname` to preserve the separately owned vanity hostname;
otherwise it defaults to the public URL's hostname. The field requires
`managed_ingress:true` and a valid lowercase DNS hostname.
The worker assigns a port and fresh database/project credentials without a
repository or Composer setup; SSH is disabled. A missing public URL yields
`http://localhost:<port>`. Public URLs require the worker opt-in described
below. New siblings must match their root's theme and occupy an unused slot.
Cross-worker moves must restore the development root first and preserve the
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
socket, host-wide filesystem or another site's files. Root/password login, forwarding, agent and
X11 forwarding are disabled. The per-site Ed25519 host key persists across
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

## Same-worker environments and managed sync

For a staging or production site, create a unique worker slug on the **same
worker** using `theme_source:"site"`, `source_site_slug` naming the ready
development root, and `environment:"staging"` or `"production"`. `theme_slug`
is inherited from the root (or must match it); it is independent of the worker
slug. The copy is limited to the source theme, excludes `.git`, `.env*`,
`.meros-sync` and symlinks, and is bounded to 512 MiB/50,000 entries. The
destination gets a fresh WordPress install, database and uploads, not a database
or media clone. Example:

```sh
./bin/aeris site create --slug example-stage --title "Example staging" \
  --auto-port --theme-source site --source-site-slug example \
  --environment staging --admin-user admin --admin-email admin@example.test \
  --password-stdin
```

For ready or stopped sites, authenticated `PUT /v1/sites/{root}/environment-config`
with `{"sync_templates":{...}}` prepares/reconciles their managed group and
returns `{"configured":true,"environments":["development","staging"],"pending":[]}`.
It creates a worker-only Ed25519 identity, per-site host-key pins and an
isolated group network; no private key is returned or transmitted to the
portal. Configuration never enables a disabled SSH endpoint or starts a stopped
site; `configured:true` describes installed configuration, not SSH availability.
Ready members' runtime/tools are attached to the same-site group network;
other unfinished members are listed in `pending`. Each site's runtime, tools and SSH sidecar receive read-only
`/run/meros-sync/environments.json`, `/run/meros-sync/id` and
`/run/meros-sync/known_hosts`. The JSON contains `portal.environment`,
`remote_environments` with `url`, `path`, `ssh` (host, port, key,
known_hosts), `options`, and the supplied `sync_templates`. Reapply after
children become ready, are deleted, or their address changes. Managed keys
survive replacement of human or portal automation SSH keys. SSH must be
explicitly enabled, or temporarily enabled with per-operation consent below,
before synchronization can run. Root deletion is refused while child environments exist.
These environments share the current development runtime and remain
experimental; production hardening, backups, tenant isolation and promotion
policy are operator responsibilities.

### Asynchronous portal synchronization

Run the worker natively with its container engine's published SSH ports
reachable from the worker (including the default loopback bind). Use the
existing HTTPS/mTLS connection and bearer token:

`POST /v1/sites/{developmentRoot}/environment-sync`

```json
{
  "operation_id": "d907bd9c-a740-4753-9020-34d227b19bfe",
  "source": "development",
  "destination": "staging",
  "private_key": "<OpenSSH Ed25519 private key from encrypted portal storage>",
  "temporary_ssh": true
}
```

Only `development`, `staging`, and `production` are accepted; endpoints must
be different, ready, owned by this root and have managed configuration. The
private key must match the **source** site's portal automation public key.
The portal must collect production confirmation before submission.
There are no caller-controlled commands or paths.

POST promptly returns HTTP 202, including on cold SSH image builds:
`{"operation_id":"...","state":"queued","error":null,"ssh_restored":false}`.
Poll authenticated `GET /v1/sites/{developmentRoot}/environment-sync/{operationUUID}`
for the same schema; `state` is `queued`, `running`, `succeeded` or `failed`.
`ssh_restored` indicates whether original SSH state has been restored; it is
false while temporary listeners may be present, or if cleanup is uncertain.
Failures have bounded, sanitized `error` strings, never command output.

Both SSH endpoints must be enabled. Without `temporary_ssh:true`, a disabled
endpoint rejects submission before a data mutation. Consent enables only
disabled endpoints, then disables exactly those endpoints on success, failure,
timeout or cancellation. A manual DELETE SSH is never undone. Disabling an
endpoint cancels its sync and terminates the source's remote process; this
may leave partial data changes and is **not** a data rollback.

The worker uses native SSH with a pinned source host public key and its
host-bound port, executing only
`wp --path=/var/www/html/public meros:env sync <source> <destination> --yes`.
The portal private key is first-hop control only; the worker-owned managed
group key remains the identity used by the framework's inner SSH transfers.
The supplied private key is used only in memory and an operation-scoped
0600 identity file, removed in cleanup and interrupted-startup recovery.
It is never included in site metadata, operation JSON, logs, responses or argv.

UUIDs are durable idempotency keys: repeated submission returns the prior
status and never reruns a mutation, even after restart. Reusing an ID with a
different root/source/destination is a conflict. The worker's private
`.environment-sync/` directory retains 0600 operation journals independently
of site deletion; back up this directory and do not delete journals to retry.
Only one sync per logical group runs at a time; lifecycle, destructive,
address, enrollment/rotation and configuration changes conflict while it runs.
Operations have a 30-minute deadline and independent bounded cleanup.
On restart, interrupted operations restore temporary SSH, are marked failed,
and are never resumed. Uncertain restoration keeps the group blocked.
Authenticated `POST /v1/sites/{developmentRoot}/environment-sync/{operationUUID}/restore`
(empty body or `{}`) retries **only** the originally temporary endpoints'
SSH shutdown/cleanup and returns HTTP 200 with the same status schema. It
never executes data synchronization or enables any endpoint; the operation
remains `failed`, even after `ssh_restored:true`. Repeated successful restore
is a no-op; an active sync rejects restore with HTTP 409. Correct underlying
SSH/container failures and retry this endpoint if cleanup remains uncertain.
If source-session termination on an originally enabled endpoint was uncertain,
explicitly disable that source's SSH first; restore-only will not restart or
otherwise mutate non-temporary endpoints.
There is deliberately no automatic data-mutation retry.

An opt-in disposable Docker smoke uses native portal-key SSH and the actual
framework managed CLI to transfer a theme marker, then verifies both temporary
SSH containers were removed:

```sh
AERIS_DOCKER_SYNC_SMOKE=1 AERIS_DOCKER_FRAMEWORK_SOURCE=/path/to/meros-framework \
  go test ./internal/sites -run '^TestDockerManagedGroupSmoke$' -count=1 -v -timeout=15m
```

It uses UID/GID 33 images, downloads a fresh WordPress install, creates only
randomly named disposable projects and volumes, and removes its group network
and project-local scratch directory. It does not use any existing site data.

## Development

```sh
go test -race ./...
go vet ./...
make build
```

Docker integration tests remain opt-in: `AERIS_DOCKER_ADDRESS_SMOKE=1`,
`AERIS_DOCKER_SYNC_SMOKE=1` with `AERIS_DOCKER_FRAMEWORK_SOURCE` pointing to
the actual Meros framework source, `AERIS_DOCKER_RESTORE_SMOKE=1` for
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
