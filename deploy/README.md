# Environment templates

The worker builds every hosted site from the templates in this directory. They
are published unchanged in worker bundles and runtime releases, and the worker
assembles them per app at start-up (`<data>/.templates/<app>`) or when it
retains a runtime release (`<data>/.runtime-releases/<digest>/templates/<app>`).

```text
deploy/
├── shared/          files every app uses
│   ├── Dockerfile   base, development-tools, ssh and editor stages
│   └── compose*.yaml
└── apps/
    └── <app>/       one directory per app ID, e.g. meros or laravel
        ├── Dockerfile.<app>         runtime and setup stages
        ├── compose*.<app>.yaml      optional overlays for shared Compose layers
        ├── <app>-setup.sh           setup container entrypoint
        ├── <app>-*                  other app-only scripts, config or directories
        └── README.md                documentation (not assembled)
```

Shared files use generic names. Every app file carries its app ID, so an
assembled context shows at a glance which files belong to the app. The worker
rejects an app file that does not follow this rule.
When loading templates from disk, it ignores macOS Finder's `.DS_Store` files.

## Assembly

An app's build context is `shared/` merged with `apps/<app>/`:

- Files are combined into one flat directory. A file present in both is an
  error; to change a shared Compose layer, add an overlay instead.
- `Dockerfile.<app>` is appended to the shared `Dockerfile`, giving one
  assembled `Dockerfile` whose app stages build `FROM base` or
  `FROM development-tools`.
- A shared layer `compose[.X].yaml` is followed by the app overlay
  `compose[.X].<app>.yaml` when the app provides one.

To inspect an assembled context:

```sh
go run ./cmd/aeris-stack apps deploy
go run ./cmd/aeris-stack assemble deploy meros /tmp/meros-context
```

## The app contract

Every app must provide, after assembly, the files in
`stack.RequiredTemplates`, including:

- Dockerfile stages `runtime` (the application container) and `setup` (the
  one-shot provisioning container, entrypoint `/usr/local/bin/aeris-site-setup`
  from the app's `<app>-setup.sh`).
- Compose services as named by the shared layers: `app`, `database`, `test-db`,
  `setup`, `ssh` and `editor`. Apps change them only through overlays.

The site's application files are mounted at `/var/www/html`. The database
and user name come from the app's registered `Database` name. The worker
passes the app's working directory to the shared SSH overlays as
`SITE_WORKSPACE_PATH` (host) and `SITE_WORKSPACE_TARGET` (container), and the
app's own variables (`Definition.Variables`) to every Compose command.

Runtime images built on serversideup/php can run start-up hooks from
`/etc/entrypoint.d/`. Hooks are sourced, so they must not call `exit`; Laravel
uses one to keep `public/storage` a relative link.

Every PHP request and CLI command first runs the shared
`/opt/aeris/managed-environment.php`, which then requires
`/opt/aeris/app-prepend.php` when the app's runtime stage installs one. Meros
uses it to add the analytics tracker to `wp_head`.

## Analytics

Production environments receive `AERIS_ANALYTICS_SCRIPT_URL` and
`AERIS_ANALYTICS_WEBSITE_ID` when the portal enables analytics through
`PUT /v1/sites/{slug}/analytics`; both are empty everywhere else. Apps decide
how to use them: Meros injects the tracker automatically, Laravel apps opt in
with the snippet in `apps/laravel/README.md`.

## Images

Published images are named by role. Roles shared by every app have no app
prefix. Roles that are built per app include the app ID:

| Role | Built from | Image |
| --- | --- | --- |
| `development-tools`, `ssh`, `editor` | `shared/` | `aeris-worker-<role>` |
| `runtime`, `setup` | `apps/<app>/` | `aeris-worker-<app>-<role>` |

Local site images use the same names (for example
`aeris-worker-meros-runtime:<uid>-<gid>`). A runtime release manifest
(`schema_version` 2) lists the shared images under `images` (with the pinned
MariaDB image) and each app's images under `applications.<app>`.

## Adding an app

1. Create `apps/<id>/` with a `Dockerfile.<id>` defining `runtime` and
   `setup`, an `<id>-setup.sh`, and any `compose[.X].<id>.yaml` overlays or
   `<id>-*` files.
2. Register a `Definition` in `internal/apps` (one file per app, for example
   `internal/apps/<id>.go`). IDs are lower-case, must not shadow a role or
   service name, and are used unchanged by the portal, API, templates and image
   names. The definition describes:
   - `Label` and `Database` (the MariaDB database and user name).
   - `Sources`: setup sources the setup script accepts, default first.
   - `WorkspaceDir` and `CodeDir`: where SSH sessions open and which
     directory holds the customer's code (the editor root and what new
     environments copy).
   - `CodeExcludes`: dependency, build and cache entries environment copies
     skip besides `.git` and `.env*` (`.env.example` is kept).
   - `SiteLocal`: per-site infrastructure files (setup locks, generated
     config) that restores never import from a backup.
   - `Variables`: per-environment Compose variables.
   - `Capabilities` (`wordpress-cli`, `wordpress-admin`, `portal-sync`,
     `theme-seed`, `search-replace`), matching the portal app's capabilities.
     Backups, restores, clones and address changes work for every app; the
     worker refuses the WordPress-specific operations an app does not declare.
     Apps without `wordpress-admin` take no administrator on creation.
3. Run `go test ./...`. The publish workflow discovers the app through
   `aeris-stack apps` and builds its images automatically.
4. Register the matching `HostedApplication` in the portal
   (aeris-foundations `config/aeris.php`, `aeris.applications`), with the same
   ID and capabilities and its copy under `applications.<id>` (including the
   `editor.*` and `ssh.description` strings). Its `sshWorkspacePath()` and
   `editorWorkspacePath()` must return the container paths of `WorkspaceDir`
   and `CodeDir` (under `/var/www/html`); the portal rejects any other path.
   Add the editor guides
   (`overview`, `browser`, `closing`, `connection`, `automatic-closing`) in
   `resources/guides/applications/<id>/editor/`, with matching views in
   `resources/views/guides/applications/<id>/editor/`.
