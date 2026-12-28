# Aeris Worker

A standalone Go worker and `aeris` CLI for WordPress environment operations;
the portal connects through its authenticated API. The worker does not access
the portal database or application key.

## Portal worker bundles and cloudflared

Portal-generated bundles include `install-cloudflared.sh`; the bundle's
`install.sh` runs it before installing the worker. The script downloads the
official Cloudflare release for Linux or macOS on amd64 or arm64, verifies the
asset against its SHA-256 digest published by GitHub, and installs it at
`/usr/local/bin/cloudflared`. It requires `curl`, Python 3, `tar`, a SHA-256
utility, and `sudo` when not run as root. Unsupported systems, missing tools,
download failures, checksum mismatches, and installation failures stop the
installation. `bundle.json` marks these bundles as requiring a working
cloudflared executable, so invoking `aeris install --bundle` directly without
the helper also fails clearly.

The worker's authenticated `/v1/cloudflare/connector` status checks that
cloudflared can actually run, rather than only checking whether a file with
that name is on `PATH`. Standalone workers and bundles without the
`cloudflared_required` marker do not require Cloudflare software.

The bundle installer supports `./install.sh --unattended` for provisioning.
This skips terminal prompts, but still validates the bundle, container runtime,
host capacity and worker readiness. Resource defaults must be present in
`bundle.json`. Linux also requires explicit `--network-uplinks`,
`--network-protected-subnets`, `--site-id-start` and `--site-id-end` values;
the installer does not guess network isolation or host UID/GID reservations.
Include every non-public routed network in the protected subnet list.
New DNS-managed site networks inherit the smallest MTU among the configured
uplinks to avoid path-MTU black holes on tunneled or overlay networks.
Provisioning bundles may also include the snapshotted runtime version and
immutable image digest. Before the worker API starts, the service retains and
validates that release as the default for new environments. A conflicting
existing default or an unavailable/mismatched release prevents startup; it is
never silently replaced.

## Worker usage inspection

`GET /v1/worker` reports `usage_supported`, which is true for Docker workers.
An authenticated `GET /v1/worker/usage` performs a manual, read-only snapshot:

```json
{"environments":[{"slug":"example","environment":"development","containers":2,"cpu_percent":122.5,"memory_bytes":3145728,"memory_limit_bytes":2684354560}]}
```

Only environments with running containers appear; an empty result is
`{"environments":[]}`. Values are sums across the environment's running owned
containers. `cpu_percent` is a number expressed as a percentage of one CPU
core, so 100 means one core and values may exceed 100. `memory_bytes` and
`memory_limit_bytes` are numbers in bytes. Docker formats its input metrics,
so both CPU and memory values are approximate and reflect Docker's displayed
precision, not exact byte or CPU accounting. This snapshot is not a capacity
reservation and does not include unrelated containers.

The endpoint has a 30-second Docker inspection deadline, does not cache
responses, and permits one inspection at a time. An authenticated request gets
JSON `{"error":"usage_unsupported"}` (HTTP 501) for unsupported engines,
`{"error":"usage_unavailable"}` (503) if inspection fails, or
`{"error":"usage_busy"}` (429, `Retry-After: 1`) while another inspection is
running. Unauthenticated requests receive HTTP 401. Errors do not expose
engine output or credentials. Container changes during a snapshot can cause
inspection to fail; retry manually.

## Environment down detection

Monitoring is opt-in per environment. `GET /v1/worker` advertises
`uptime_supported: true`; site GET/list responses include an `uptime` object.
The portal's environment controls manage this setting through the authenticated
endpoint:

```http
PUT /v1/sites/example-production/uptime
Content-Type: application/json

{
  "enabled": true,
  "token": "10000000-0000-4000-8000-000000000001",
  "expected_url": "http://localhost:18082"
}
```

Use the site's exact current URL as `expected_url`. The UUID identifies a
preference revision, not an authentication credential: repeat the same setting
and UUID to retry idempotently; use a new UUID when changing the setting.
A new revision resets the failure count and transition history. The endpoint
does not accept an arbitrary probe address.

The monitor runs independently of portal polling. Due environments are checked
at one-minute intervals, with a five-second deadline, using the existing
`AERIS_SITE_HEALTH_MODE` local or container probe. HTTP 2xx/3xx counts as
responding and redirects are not followed. Three consecutive failures emit
one `down` transition; the first subsequent success emits `up`. Intermittent
success resets the failure count, and a healthy baseline emits no recovery.

For provisioning and lifecycle readiness in local mode, the worker waits up to
one minute, allowing each HTTP request up to 20 seconds. This tolerates slow
responses but does not resolve their cause. The uptime monitor retains its
shorter five-second deadline and may report a site as down if it responds more
slowly.

Planned provisioning, backup, clone, sync, restore and emergency operations
pause sampling. Explicit stop/remove operations remain paused until a start;
unexpected container stops are not treated as planned maintenance. Samples
overlapping an operation, address change or preference change are discarded.

The private per-environment `uptime.json` persists configuration, observations,
sequence numbers and the most recent 100 transitions across worker restarts.
Status distinguishes `disabled`, `waiting`, `paused`, `up`, `degraded` and
`down`. The portal collects transitions and sends opt-in email; the worker does
not send mail itself.

These are checks of the **worker-local application**, not its public route,
Cloudflare or DNS. An unavailable worker cannot report its own outage. The
portal displays unreachable or stale monitoring as unknown, without asserting
that the application is down. Upgrade existing workers to this implementation
before enabling the portal's monitoring controls.

## Resource reservations

The worker's `resources` status advertises `environment_reservations: true`.
Each environment is admitted independently using its explicit `resources`
allocation; uncreated environments reserve no capacity. An installed
development or staging environment reserves CPU and memory
until all its project containers and sidecars are confirmed stopped; failed
or uncertain operations retain the reservation. Production retains CPU and
memory even when stopped. Disk remains reserved until
confirmed purge. Starts, creates and restores acquire capacity under the worker
lock before work begins.

Site GET and site-valued mutation responses expose `reserved_resources`
(`cpu_millis`, `memory_mb`, `disk_mb`): the authoritative credit for that
installed environment. A confirmed stopped development/staging environment
has zero CPU/memory credit; production retains credit. Resize admission compares
the requested total with worker remaining capacity plus this credit; disk uses
the retained disk credit.
Site responses also expose `resource_overhead` (`cpu_millis`, `memory_mb`),
including the managed DNS proxy's 100m / 64 MiB when enabled, even while stopped.
Resource previews must add this overhead to the service allocation and include
it in the maximum retained credit for production. It is not host headroom.
The worker's `resources.new_environment_overhead` reports the overhead for each
new environment, including zero when managed DNS is disabled.
Start or resize rejected solely for capacity before any state change returns
HTTP 409 JSON `{"error":"insufficient_resources"}`; other errors do not imply
that an operation was safely rejected.

### Worker capacity

The installer checks the container host and prompts for a shared site CPU/RAM
budget. `--cpu-millis` and `--memory-mb`
override the prompts. Portal host estimates are optional. Environment sizes
are managed in the portal; the worker reports and enforces its capacity.

The setup container only runs during first provisioning, before WordPress
starts. WordPress therefore runs with its own limit plus the setup limit. The
environment's reservation still counts each allocation once.

Detected capacity is shared with other workloads, including other workers using
the same Docker Desktop VM. Leave additional headroom; accepting the maximum
does not reserve resources exclusively for this worker.

To change an installed worker, finish in-flight operations, stop it, configure
only the settings to change, then start it again:

```sh
aeris stop
aeris configure --cpu-millis 3000 --memory-mb 5120
aeris run
```

On Linux, `configure` requires root (for example `sudo aeris configure ...`);
on macOS, run it as the signed-in user without sudo. The command refuses to
race an active worker or update,
checks host capacity and existing reservations, verifies configured environment
identity state, and retains unrelated settings.
An optional `--max-environments` limit counts installed environments and
active checkout reservations, including stopped environments. Consuming a
reservation does not count it twice. Set it on `aeris install` or on a stopped
worker with `aeris configure --max-environments 3`; `0` removes the count
limit. Configuration refuses a positive limit below existing commitments.
The worker reports `environment_limit_supported`, `max_environments`, and
`environment_slots_used` in its resource status. CPU, memory, and disk limits
continue to apply independently.
Optional per-type limits are configured with `--max-development-environments`,
`--max-staging-environments`, and `--max-production-environments` on install or
configure. Zero removes that type's limit. These limits count installed and held
environments together and apply alongside the total limit. Resource status
reports `environment_type_limits_supported`, `environment_type_limits`, and
`environment_type_slots_used`. Configuration rejects limits below existing
commitments.
If disk quotas are enabled, run configuration with the same `AERIS_XFS_*` and
`AERIS_HOST_DISK_MB` settings as the service so reservations can be checked.
Configuration does not restart the worker automatically; a failed change
leaves it stopped and does not replace the saved configuration.

### Development testing database

Development environments always run a disposable `test-db` MariaDB service on
tmpfs, so its data is lost whenever it restarts. Meros integration tests can be
run from SSH or the browser editor with `bash .devcontainer/setup-tests.sh`
followed by `bash .devcontainer/test.sh integration`; the scripts default to
host `test-db`. Staging and production do not run it. Development environments
have no separate development-tools container.

### SSH access and browser editor

Native SSH is opt-in per environment (development, staging or production) and
uses ordinary public-key SSH, independently of the browser editor, which
remains development-only. The worker advertises `environment_ssh_supported`
from `/v1/worker`. Configure the worker's literal bind IP and publicly reachable
hostname or IP once, with the worker stopped:

```sh
aeris stop
aeris configure --ssh-bind-address 0.0.0.0 --ssh-public-host worker.example.com
aeris run
```

The defaults remain `127.0.0.1` and `localhost` for local development;
they cannot enable native access. A private, non-loopback LAN address is
permitted when clients can route to it. The operator must arrange routing,
firewall access and DNS. Native ports come from the exclusive range
49152–65535 by default, configurable with `--ssh-port-start` and `--ssh-port-end`.
Portal-managed `ssh.` aliases must be DNS-only, not proxied.
SSH is direct, not a Cloudflare Access connection or desktop tunnel. Check the
reported host key before connecting as `www-data` to the reported port.

Firewall mode defaults to `manual`, which leaves host rules unchanged and is
appropriate for the local Mac worker or externally managed ingress. For a
Linux Docker worker, operators can enable native managed ingress:

```sh
aeris stop
aeris configure --ssh-firewall-mode managed --ssh-port-start 52000 --ssh-port-end 52999
aeris run
```

Reserve that TCP range exclusively for this worker's native SSH listeners.
Multiple workers on the same host need non-overlapping ranges or different
literal bind addresses. Managed mode uses a dedicated worker-owned nftables
table, before Docker destination NAT, to deny unassigned ports in the range.
Only enabled native listeners are allowed. Disabling, idle expiry and startup
recovery remove their allowance; the activity monitor reconciles policy drift.
Firewall errors stop affected native listeners and report failure rather than
silently falling back to manual mode. Switching explicitly to manual mode
removes only this worker's table. Administrative SSH (normally port 22),
other ports and the existing environment-isolation policy remain untouched.
Replies to worker-initiated TCP connections are preserved, even when their
ephemeral source ports overlap the reserved SSH range.
Provider security groups and NAT forwarding still require initial operator
configuration; an allow-list here does not override their restrictions.

Direct worker development uses `AERIS_SSH_FIREWALL_MODE`,
`AERIS_SSH_PORT_START` and `AERIS_SSH_PORT_END`. Managed mode requires Linux,
Docker and a working `nft` executable with host firewall privileges.

### Checkout capacity holds

The authenticated worker API can reserve the exact environment allocations
of a customer plan before payment. `POST /v1/resource-holds` accepts a unique
32-character lowercase hexadecimal `id`, the initial environment's `root_slug`,
an `expires_in_seconds` duration (60–3600; default 1800), and an `environments`
map of included development, staging and/or production entries. Each entry
contains its exact worker `slug` and normal `resources` allocation. Retrying
an identical active ID returns the original expiry without extending it.

`GET /v1/resource-holds/{id}` inspects the active reservation and `DELETE`
releases remaining unconsumed capacity idempotently. `GET /v1/worker` reports
`resources.resource_holds_supported` and `resources.held_capacity`; all
ordinary admission and resize paths count held capacity. Hold metadata is
private, durable and survives worker restart. Expired holds are reclaimed.

Provision held environments through the existing site API with
`resource_hold_id`. The environment, slug and allocation must match the hold
exactly; child environments must reference the held root as their
`source_site_slug`. Installed reservations consume their portion without
double counting, and deleting a hold never frees installed capacity. Release
the hold after plan provisioning or cancellation; resize is blocked while
its checkout hold remains active. Capacity holds are not payment approval:
the portal must verify payment before requesting provisioning.

Workers reporting `restore_resource_holds_supported` also accept
`resource_hold_id` in a restore's `create` object, with the same identity and
capacity checks. A restore without a hold cannot claim a held slug.

Workers reporting `resource_hold_renewal_supported` accept
`POST /v1/resource-holds/{id}/renew` with `expected_expires_at` and `expires_at`
as RFC 3339 timestamps. The new deadline must extend the current expiry, be at
least one minute ahead and no more than one hour ahead. Retrying the same request
is idempotent; stale or expired holds cannot be extended. Callers must renew
before expiry and reconcile any uncertain outcome.

The optional firewall regression uses only a disposable Docker network namespace,
not the host's nftables tables. Build its local fixture and run it with:

```sh
docker build -t aeris-ssh-firewall-test:local - <<'DOCKERFILE'
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends nftables python3
DOCKERFILE
AERIS_TEST_SSH_FIREWALL_CONTAINER=1 go test ./internal/networkguard -run TestSSHIngressContainer -count=1
```

SSH containers retain `AUDIT_WRITE` so OpenSSH can record terminal logins on
Linux hosts with auditing enabled; without it, authentication succeeds but
terminal sessions immediately disconnect. Other capabilities remain restricted.

The SSH workspace mounts only the environment's `files/public` at
`/var/www/html/public`, including `wp-content`; its separate private home
persists SSH editor binaries and settings. This is not a full host chroot.
SSH has its configured CPU and memory limits. Native SSH and the legacy
desktop SSH workspace cannot be enabled simultaneously; the browser editor
is independent of both. Disable native access before sync, backup, restore,
runtime upgrade or other operations affecting the environment group.

Native access expires after 30 minutes without observed terminal or VS Code
editing activity, with a five-minute warning. Noninteractive SSH/SFTP traffic
alone is not an activity signal. Closing the browser does not disable native
SSH, and disabling native SSH does not close the browser. A worker restart
fences and stops interrupted native access; its container also stops if worker
heartbeats cease. Re-enable it from the portal after recovery.

Workers reporting `development_ssh_supported` expose authenticated
`GET`, `PUT`, and `DELETE /v1/sites/{slug}/development-ssh`; PUT replaces
the public key list. Browser-editor origins are configured independently via
authenticated `PUT /v1/sites/{slug}/theme-editor/origin` with an exact HTTPS
origin. The response includes the actual loopback gateway port for a managed
tunnel; browser tickets and Host checks use the per-environment origin.
Existing `AERIS_EDITOR_PUBLIC_URL` behavior remains the fallback.

Worker resource status reports `environments_registered` as the number of
environment records on that worker, including stopped and failed records.
It also reports the runtime hostname when available. Containerized workers may
report a container hostname; set `AERIS_WORKER_HOSTNAME` to the server hostname
if the runtime hostname is not representative, and restart the worker.

For sequential migrations, charge installed persistent disk, running/uncertain
and protected production CPU/memory, plus the peak transient stopped
development/staging restore allocation. Set `create.restore_stopped: true`
when the source was stopped: the destination is stopped and verified before
restore succeeds. A confirmed stopped root can receive child restores. Backups
with `keep_stopped: true` also accept a stopped source: they reserve its full
allocation temporarily, run MariaDB and a one-off WP-CLI process for the dump
without starting the web or development services, then stop and confirm the
project. An interrupted or uncertain operation remains charged for recovery.

Workers reporting `external_restore_supported` accept an authenticated restore
request with `external_source: {"site_slug": "...", "environment": "..."}`.
This explicitly authorizes a backup from outside the destination's local site
group; its manifest must match both fields and the destination theme. The
caller must verify that the source belongs to the same logical site. The
approval is bound to the restore operation and its uploaded archive digest.

Workers advertising `demo_restore_supported` accept an authenticated
`POST /v1/sites/{slug}/demo-restores` containing `restore`, `options` and
`administrator` objects. Upload the matching restore bundle first; poll the
ordinary restore status endpoint after submission instead of retrying the
password-bearing request. `restore` requires a new standalone development
destination with managed ingress and an approved external source; `options`
contains `lifetime_seconds` and exact prefixed `reset_tables`. WordPress users
and usermeta are always reset. `administrator` contains `username`, `email`
and `password`. The worker does not return or journal the password.
Demo records returned by site inspection include `is_demo`, `demo_provision_by`,
and, once ready, `demo_expires_at`. Ordinary demo mutations are restricted to
ingress removal and deletion; expiry stops the worker-owned containers.
Cloudflare route cleanup and final deletion must be coordinated by the portal.
Interrupted work may require manual inspection before cleanup is permitted.
The portal coordinates clone requests, one-time credential claims and cleanup;
its Demo Site settings can exercise the same workflow as REST API clients.
The permanent editable source remains `dev`; disposable clones use
`AERIS_ENVIRONMENT_TYPE=demo`.

The worker persists `lifetime_seconds`, `started_at` and `expires_at` for each
clone. After the restored site first passes readiness, it starts that clock once,
then recreates only the PHP runtime services with `AERIS_DEMO_LIFETIME_SECONDS`,
`AERIS_DEMO_STARTED_AT` and `AERIS_DEMO_EXPIRES_AT`. The timestamps are Unix seconds
and match the autonomous expiry deadline; a restart never restarts the lifetime.
The runtime bootstrap defines corresponding typed PHP constants for demo themes.
During provisioning the timestamp variables are empty and their constants are
`null`. Missing or inconsistent countdown metadata is rejected explicitly.
Normal development/staging/production environments do not define demo constants.
These changes require updated runtime images and templates; clones retain their
source's pinned runtime, so update that source before creating a new snapshot.

The disposable Docker restore smoke uses only local base images and random image
tags. If the legacy `aeris-site-runtime:33-33` and `aeris-site-dev-tools:33-33`
images are unavailable, set `AERIS_DOCKER_RESTORE_RUNTIME_IMAGE` and
`AERIS_DOCKER_RESTORE_DEV_IMAGE` to compatible locally cached runtime/development
images. It verifies the running demo PHP container receives the persisted clock
and confirms independent expiry destroys its files and database.
Demo sources currently cannot use WordPress multisite or the `object-cache.php`
and `db.php` drop-ins, and the options table cannot be selected for reset.
These checks do not isolate arbitrary plugin or theme integrations: operators
must use a dedicated source without production secrets or shared services.

For native selective sync, `GET /v1/worker` advertises
`retained_sync_cancellation_supported` when cancellation can preserve a
failed operation's fence. Callers that need this guarantee must check the
capability and send `retain_fence: true` to the sync cancellation endpoint.
An inspected failure can then be explicitly released through the sync
restore endpoint. Omitting the flag retains the legacy cancellation behavior.
Workers with the required native backup and sync support advertise
`distributed_sync_supported` and expose authenticated distributed sync
fence, backup, transfer, import and release endpoints. Callers must coordinate
both worker fences and verify the safety backup before importing data.

Workers reporting `theme_seed_supported` can export only a fenced source theme
through `POST /v1/sites/SLUG/distributed-sync/seed-export`. The caller verifies
the bundle size and digest, uploads it to private restore staging, and supplies
its receipt and approved source identity in a fresh site's `theme_seed` with
`source: "seed"`. This creates a fresh WordPress installation rather
than restoring the source database. The upload is bound to one destination.
To abandon an unbound seed, `POST /v1/restores/ID/seed-cancel` with its
`operation_id`, `size`, and `sha256` durably blocks late uploads; `active`
remains true until earlier uploads finish. The caller must also settle and
release the source fence. A seed already bound to a destination requires
inspection instead of cancellation.

## Emergency stop (worker only)

`aeris site abort SLUG --confirm SLUG` requests cancellation for one worker
environment and stops only containers carrying its verified Compose project
label. The authenticated API is `POST /v1/sites/SLUG/abort` with
`{"confirmation":"SLUG"}`. This does not cancel portal transfers or stop
other environments or migration placements. Interrupted data may be
inconsistent; inspect the worker and data before recovery. An unconfirmed
result is not proof that all work stopped, including daemon-side work.
After manual data inspection, authenticated `GET /v1/sites/SLUG/abort` returns
a generation-bound proof only when registered work has finished and owned
containers are not running. `POST /v1/sites/SLUG/abort/release` with
`{"confirmation":"SLUG","inspected":true,"proof":{...}}` rechecks that proof
and clears the worker fence without starting containers. An operation left
unconfirmed by a worker restart remains fenced; this version has no automatic
proof that its original processes exited. Do not use this as a normal stop.

## Documentation

Start at [Aeris documentation](https://github.com/mirror-and-mountain/aeris-docs) and
[Deploy a worker](https://github.com/mirror-and-mountain/aeris-docs/blob/main/deployment/workers.md). The prospective repository
`https://github.com/mirror-and-mountain/aeris-docs` is not yet published.

## Development

Requires Go 1.22 or later; site operations require Docker or Podman and Compose.

```sh
go build -o bin/aeris ./cmd/aeris
go test -race ./...
go vet ./...
```

Keep the `deploy/shared/` and `deploy/apps/` templates available alongside the worker
and point `AERIS_TEMPLATES_DIR` at the directory containing them. See
[deploy/README.md](deploy/README.md) for the template layout and how to add an app.

While starting, MariaDB health checks allow five minutes for initialization
before failures count toward the unhealthy threshold. A successful check marks
the database healthy immediately; later failures count normally. Existing
environments pinned to an earlier runtime retain its templates until explicitly
upgraded.

Runtime-observed container failures are reconciled when containers recover;
failed or uncertain worker operations still require investigation. SSH
workspace startup fixes in newer runtimes also require an explicit runtime
upgrade for existing environments.

To test slow MariaDB startup with a locally available `mariadb:10.11` image:

```sh
AERIS_TEST_MARIADB_HEALTH=1 go test ./internal/sites -run '^TestDockerMariaDBSlowStartup$' -count=1 -timeout=6m
```

Set `AERIS_TEST_MARIADB_RUNTIME=runsc` to test with gVisor. The test uses
network-isolated disposable containers and removes them afterward.

Managed DNS networks reserve the proxy address outside Docker's dynamic IP
range. Networks created by older workers do not gain that reservation on
upgrade. Recreate their containers and network using the worker's `remove`
and `start` lifecycle operations; `remove` preserves site files and volumes,
unlike deletion. Inspect and resolve active or uncertain operations first.
Portal-managed environments also require a portal version that accepts a
confirmed stopped or removed worker result after an observed DNS failure.

The DNS restart regression requires root, Docker Compose, a local Alpine image,
an executable worker binary, and an otherwise empty **disposable Linux VM**. It
restarts Docker:

```sh
go build -o /tmp/aeris-dns-test ./cmd/aeris
sudo -A env AERIS_TEST_DNS_RESTART=1 AERIS_TEST_DNS_IMAGE=alpine:3.21 AERIS_TEST_DNS_PROXY_BINARY=/tmp/aeris-dns-test \
  go test ./internal/sites -run '^TestDockerManagedDNS(DaemonRestart|LegacyNetworkRecovery)$' -count=1 -timeout=6m
```

This checks DNS forwarding, address allocation and retained volume data with
synthetic services; it does not replace an end-to-end WordPress test.

The opt-in runtime migration smoke test uses disposable Compose resources and
requires local `mariadb:10.11`, `mariadb:11.4`, `aeris-site-runtime:33-33` and
`aeris-site-dev-tools:33-33` images:

```sh
AERIS_DOCKER_RUNTIME_SMOKE=1 go test ./internal/sites -run '^TestDockerRuntimeUpgradeSmoke$' -count=1 -timeout=20m
```

It exercises worker admission and real MariaDB migration and recovery, but uses
a synthetic release archive and substitutes local WordPress images; it does not
verify a published GHCR release.

To also validate an offline, locally built release archive using the publisher's
scratch image layout and current templates:

```sh
AERIS_DOCKER_RELEASE_SMOKE=1 go test ./internal/runtimerelease -run '^TestDockerBuiltReleaseArchive$' -count=1
```

The runtime release publisher records digest-pinned images and the MariaDB
release series in each manifest. New releases also record the PHP, WP-CLI,
Composer, Node.js and npm versions inspected in the built images for each
supported architecture; Node.js and npm are development tools. Publication
fails if the component versions are inconsistent between images. Older
releases do not contain this metadata. Update workers before selecting a release
that includes it. Authenticated
`POST /v1/worker/runtime-releases/inspect` accepts `{"version":"v1.2.3",
"reference":"ghcr.io/mirror-and-mountain/aeris-worker-release@sha256:..."}`:
the reference must contain the complete release image digest. It pulls but
does not execute the image, validates and privately retains the manifest and
templates, and returns the manifest. This is inspection only; it does not
select or upgrade a site. Alternatively, `POST
/v1/worker/runtime-releases/resolve` accepts `{"version":"v1.2.3"}` and
returns the immutable reference and validated manifest resolved from the
published tag. A version-tag mismatch or ambiguous digest is rejected.
`PUT /v1/worker/runtime-default` accepts the inspected version and immutable
reference as an explicit selection for future environments; `GET` reports the
verified selection. Selecting a default never changes existing environments.
Environments created without a selected default still use the shared templates,
which worker updates replace, and cannot use the pinned-runtime upgrade path.

An authenticated, explicitly confirmed `POST /v1/sites/{slug}/runtime-upgrades`
accepts `operation_id`, `version`, `reference` and `confirmed: true` for a ready,
pinned environment. Poll `GET /v1/sites/{slug}/runtime-upgrades/{operation_id}`
and retry a lost submission with the same UUID and release. A failed operation
remains fenced. `POST /v1/sites/{slug}/runtime-upgrades/{operation_id}/recovery`
accepts a distinct `recovery_id` and `confirmed: true`; retry an unconfirmed
recovery with the same ID. Status includes `recovery_id` once accepted.

Upgrades verify a safety backup and import it into a fresh database; the
previous database and backup remain in place. Recovery imports that backup into
another fresh database under the previous pinned runtime and restores its files.
Changes after the backup are not included. Ensure sufficient free disk for the
backup, extraction and additional databases. An incomplete backup, interrupted
operation or orphaned process can require manual inspection; never bypass an
unconfirmed fence or point an older MariaDB image at newer database files.

After emergency inspection, `POST /v1/sites/{slug}/abort/release` optionally
accepts `cancel_runtime_upgrades`, a list of original runtime operation UUIDs.
Under the generation-bound inspection lock, the worker verifies that none was
accepted (no runtime reservation, journal or safety backup), then writes durable
cancellation markers before releasing the stop. Delayed submissions using those
UUIDs remain rejected, including after a worker restart. Accepted or unconfirmed
runtime work is never cancelled this way. The environment remains stopped.

At demo expiry the worker stops the site and destroys its files, persistent
homes and database even if the portal is unavailable. It keeps a stopped
ownership record and managed-ingress reservation until the portal removes the
Cloudflare route and completes cleanup. Unconfirmed stops, unsafe paths and
unresolved operations remain fenced for inspection and retry.

## Inspect running environments

Run `aeris inspect` on a Docker-configured worker to see its running site
environment count and a table of site slug, environment, running container
count, CPU percentage, memory used and memory limit, plus totals. A site
environment counts once even when it has multiple containers; its Compose
sidecars are included. Stopped environments are omitted.

These are observed Docker statistics, not Aeris reservations or configured
resource budgets. CPU is summed across containers and can exceed 100%;
memory values are Docker's reported usage and limits, summed per environment.
A Docker-reported limit can reflect host memory rather than an explicit
container limit, so summed limits are not necessarily available capacity.
Values are a point-in-time snapshot and may change while being collected.

The command is read-only and uses the installed worker's data directory and
Docker service environment, not the invoking user's Docker context. For a
foreground worker, set `AERIS_DATA_DIR` and `AERIS_CONTAINER_ENGINE=docker`
and use the same Docker environment as `aeris serve`. The caller needs access
to the worker data directory and Docker daemon. An unavailable daemon, missing
metrics, or a changing container set produces an error; retry if necessary.
Podman-configured workers are not supported by this command.
