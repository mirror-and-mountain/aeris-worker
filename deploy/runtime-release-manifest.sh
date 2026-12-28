#!/bin/sh
set -eu

: "${VERSION:?VERSION is required}"
: "${SOURCE_COMMIT:?SOURCE_COMMIT is required}"
: "${REPOSITORY:?REPOSITORY is required}"
: "${MARIADB_DIGEST:?MARIADB_DIGEST is required}"
: "${MARIADB_SERIES:?MARIADB_SERIES is required}"
# APPLICATIONS is the JSON array printed by `aeris-stack apps deploy`.
: "${APPLICATIONS:?APPLICATIONS is required}"

if [ "$#" -ne 1 ] || [ ! -d "$1" ]; then
    echo "Expected the directory containing the published image digests." >&2
    exit 1
fi

# Each input is {role, application, image, versions}; application is "" for
# images shared by every app.
jq -s -e \
    --arg version "$VERSION" \
    --arg commit "$SOURCE_COMMIT" \
    --arg repository "$(printf '%s' "$REPOSITORY" | tr '[:upper:]' '[:lower:]')" \
    --arg mariadb "$MARIADB_DIGEST" \
    --arg series "$MARIADB_SERIES" \
    --argjson applications "$APPLICATIONS" '
    def valid_version: type == "string" and test("^[0-9]+\\.[0-9]+\\.[0-9]+([.-][0-9A-Za-z.-]+)?$") and length <= 64;
    def name: if .application == "" then .role else .application + "-" + .role end;
    ["development-tools", "ssh", "editor"] as $shared |
    ["runtime", "setup"] as $app_roles |
    ["amd64", "arm64"] as $architectures |
    ([$shared[] | {application: "", role: .}] +
        [$applications[] as $app | $app_roles[] | {application: $app, role: .}] | map(name) | sort) as $expected |
    (map(select(.application == "" and .role == "development-tools"))[0].versions // {}) as $development |
    if ($version | length > 128)
       or ($version | test("^v(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)(-((0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\\.(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*))?(\\+[0-9A-Za-z-]+(\\.[0-9A-Za-z-]+)*)?$") | not)
       or ($commit | test("^[a-f0-9]{40}$") | not)
       or ($repository | test("^[a-z0-9][a-z0-9._-]*/[a-z0-9][a-z0-9._-]*$") | not)
       or ($mariadb | test("^sha256:[a-f0-9]{64}$") | not)
       or ($series | test("^[1-9][0-9]*\\.(0|[1-9][0-9]*)$") | not)
       or ($applications | type != "array" or length == 0 or length > 32 or (unique | length) != length or
           any(.[]; type != "string" or (test("^[a-z][a-z0-9-]{0,31}$") | not)))
       or any(.[]; (.application | type != "string") or (.role | type != "string"))
       or ((map(name) | sort) != $expected)
       or (any(.[]; name as $name |
           (.image | type != "string" or
             (startswith("ghcr.io/" + $repository + "-" + $name + "@sha256:") | not) or
             (test("@sha256:[a-f0-9]{64}$") | not))))
       or (any(.[]; . as $entry |
           ($entry.versions | type != "object" or (keys | sort) != ($architectures | sort)) or
           any($architectures[]; . as $arch | $entry.versions[$arch] as $observed |
               ($observed | type != "object" or
                   (keys | sort) != (["php", "wp_cli", "composer", "node", "npm"] | sort)) or
               any(["php", "composer"][]; . as $name |
                   ($observed[$name] | valid_version | not) or $observed[$name] != $development[$arch][$name]) or
               # App runtimes may omit WP-CLI and Node; every other image matches the development tools.
               (if $entry.application != "" and $observed.wp_cli == "unavailable" then false
                else ($observed.wp_cli | valid_version | not) or $observed.wp_cli != $development[$arch].wp_cli end) or
               (if $entry.role == "runtime" and $observed.node == "unavailable" and $observed.npm == "unavailable" then false
                else any(["node", "npm"][]; . as $name |
                   ($observed[$name] | valid_version | not) or $observed[$name] != $development[$arch][$name])
                end))))
    then error("Invalid runtime release manifest inputs")
    else {
        schema_version: 2,
        version: $version,
        source_commit: $commit,
        site_uid: 33,
        site_gid: 33,
        mariadb_series: $series,
        versions: $development,
        images: ((map(select(.application == "") | {key: .role, value: .image}) | from_entries) +
            {mariadb: ("docker.io/library/mariadb@" + $mariadb)}),
        applications: (map(select(.application != "")) | group_by(.application) |
            map({key: .[0].application, value: (map({key: .role, value: .image}) | from_entries)}) | from_entries)
    }
    end' "$1"/*.json
