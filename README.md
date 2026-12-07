# Aeris Worker

A standalone Go worker and `aeris` CLI for WordPress environment operations;
the portal connects through its authenticated API. The worker does not access
the portal database or application key.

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

The worker's `resources` status advertises `hybrid_reservations: true` and
`full_site_reservations: false`. By default, the three-entry `resource_plan`
describes desired limits, not capacity reserved for uncreated environments.
An installed development or staging environment reserves CPU and memory
until all its project containers and sidecars are confirmed stopped; failed
or uncertain operations retain the reservation. Production retains CPU and
memory even when stopped. Disk and the logical site slot remain reserved until
confirmed purge. Starts, creates and restores acquire capacity under the worker
lock before work begins.

Site creation and restore `create` accept `reserve_all_environments: true` on
the root to opt into the complete-site guarantee, including uncreated
environments. `PUT /v1/sites/{slug}/resource-plan` retains the current policy
unless its optional `reserve_all_environments` is supplied; clients can also
send `expected_reserve_all_environments` for optimistic concurrency. Migrators
must carry the root policy to the destination.

Site GET and site-valued mutation responses expose `reserve_all_environments`,
the current root `resource_plan` even on members, and `reserved_resources`
(`cpu_millis`, `memory_mb`, `disk_mb`): the authoritative credit for that
installed environment, not the entire site's reservation. A confirmed stopped
hybrid development/staging environment has zero CPU/memory credit. Protected
production and guaranteed environments retain credit. Resize admission compares
the requested total with worker remaining capacity plus this credit; disk uses
the retained disk credit. A hybrid resize also updates the desired plan entry.
Start or resize rejected solely for capacity before any state change returns
HTTP 409 JSON `{"error":"insufficient_resources"}`; other errors do not imply
that an operation was safely rejected.

### Advertised size profiles

Bundles created with host resource estimates can provide initial CPU, RAM and
logical-site defaults and opt into recommended sizes. The installer checks the
real container host, prompts for the resource defaults and accepts
`--cpu-millis`, `--memory-mb`, `--max-sites` and `--size-presets
recommended|none` overrides. Bundles without resource estimates retain the
existing installer defaults.

Worker resource status reports `environments_registered` as the number of
environment records on that worker, including stopped and failed records. It is
accompanied by `environment_limit` and `environments_remaining`, both null
when no ceiling is set. Authenticated operators can set the persistent ceiling
with `PUT /v1/worker/environment-limit` and `{"limit": 10}` or clear it with
`{"limit": null}`. New environment and restore admissions enforce this limit
under the worker lock, alongside CPU, memory and disk capacity checks. Reducing
the ceiling does not remove existing records.
It also reports the runtime hostname when available. Containerized workers may
report a container hostname; set `AERIS_WORKER_HOSTNAME` to the server hostname
if the runtime hostname is not representative, and restart the worker.

Set `AERIS_SIZE_PRESETS=recommended` to opt into the portal's recommended sizes,
or set `AERIS_SIZE_PROFILES_FILE` to an operator-controlled JSON file. The
worker advertises these choices on authenticated `GET /v1/worker`; without
either setting it does not offer named sizes. When both are set, the file
overrides the matching recommended sizes. Profiles are advertisements only:
normal worker resource and capacity admission checks still apply.

The file must be a nonempty object containing only `lightweight`, `standard`
and/or `expanded`. Each value is a complete plan with `development`, `staging`
and `production`. Each allocation must include all seven services with integer
`cpu_millis` and `memory_mb`, and an explicit `disk_mb: 0`. CPU is 10–1000000
millicores and memory is 16–1048576 MiB for each used service.
`dev_tools`, `editor` and `test_db` are used only in development and must
have both values zero in staging and production. Unknown or duplicate fields,
missing fields, other disk values and invalid JSON are rejected. Among supplied
sizes in lightweight → standard → expanded order, each service's CPU and
memory must be nondecreasing in each environment (including when a size is
omitted); equal values are permitted.

For example, a single `standard` override:

```json
{
  "standard": {
    "development": {
      "wordpress": {"cpu_millis": 500, "memory_mb": 512},
      "database": {"cpu_millis": 500, "memory_mb": 512},
      "setup": {"cpu_millis": 500, "memory_mb": 512},
      "ssh": {"cpu_millis": 250, "memory_mb": 256},
      "dev_tools": {"cpu_millis": 500, "memory_mb": 512},
      "editor": {"cpu_millis": 500, "memory_mb": 512},
      "test_db": {"cpu_millis": 250, "memory_mb": 256},
      "disk_mb": 0
    },
    "staging": {
      "wordpress": {"cpu_millis": 500, "memory_mb": 512},
      "database": {"cpu_millis": 500, "memory_mb": 512},
      "setup": {"cpu_millis": 500, "memory_mb": 512},
      "ssh": {"cpu_millis": 250, "memory_mb": 256},
      "dev_tools": {"cpu_millis": 0, "memory_mb": 0},
      "editor": {"cpu_millis": 0, "memory_mb": 0},
      "test_db": {"cpu_millis": 0, "memory_mb": 0},
      "disk_mb": 0
    },
    "production": {
      "wordpress": {"cpu_millis": 500, "memory_mb": 512},
      "database": {"cpu_millis": 500, "memory_mb": 512},
      "setup": {"cpu_millis": 500, "memory_mb": 512},
      "ssh": {"cpu_millis": 250, "memory_mb": 256},
      "dev_tools": {"cpu_millis": 0, "memory_mb": 0},
      "editor": {"cpu_millis": 0, "memory_mb": 0},
      "test_db": {"cpu_millis": 0, "memory_mb": 0},
      "disk_mb": 0
    }
  }
}
```

For foreground `aeris serve`, export the variable before starting the process.
For an installed Linux worker, configure it in a systemd drop-in for
`aeris-worker.service`, for example `[Service]` followed by
`Environment="AERIS_SIZE_PROFILES_FILE=/etc/aeris/size-profiles.json"`, then
reload systemd and restart the worker. On macOS, add the variable to the
installed launch agent's `EnvironmentVariables` and reload the agent; installer
updates may regenerate that plist, so reapply the setting afterward. Keep the
file and service configuration operator-controlled. The worker reads and
validates the file once at startup; editing it requires a worker restart.
Invalid or unreadable configuration prevents startup; remove the setting to
disable overrides.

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
`theme_source: "seed"`. This creates a fresh WordPress installation rather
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

Start at [Aeris documentation](https://github.com/mirror-and-mountain/aeris-docs),
[worker installation](https://github.com/mirror-and-mountain/aeris-docs/blob/main/worker/install.md),
[capacity](https://github.com/mirror-and-mountain/aeris-docs/blob/main/worker/capacity.md) and
[worker API](https://github.com/mirror-and-mountain/aeris-docs/blob/main/api/README.md). The prospective repository
`https://github.com/mirror-and-mountain/aeris-docs` is not yet published.

## Development

Requires Go 1.22 or later; site operations require Docker or Podman and Compose.

```sh
go build -o bin/aeris ./cmd/aeris
go test -race ./...
go vet ./...
```

Keep the `deploy/wordpress/` templates available alongside the worker. See
the [testing guide](https://github.com/mirror-and-mountain/aeris-docs/blob/main/development/worker-testing.md) for optional
integration tests and their prerequisites.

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
