#!/bin/sh
set -eu

: "${VERSION:?VERSION is required}"
: "${SOURCE_COMMIT:?SOURCE_COMMIT is required}"
: "${REPOSITORY:?REPOSITORY is required}"
: "${MARIADB_DIGEST:?MARIADB_DIGEST is required}"
: "${MARIADB_SERIES:?MARIADB_SERIES is required}"

if [ "$#" -ne 1 ] || [ ! -d "$1" ]; then
    echo "Expected the directory containing the five runtime digests." >&2
    exit 1
fi

jq -s -e \
    --arg version "$VERSION" \
    --arg commit "$SOURCE_COMMIT" \
    --arg repository "$(printf '%s' "$REPOSITORY" | tr '[:upper:]' '[:lower:]')" \
    --arg mariadb "$MARIADB_DIGEST" \
    --arg series "$MARIADB_SERIES" '
    def valid_version: type == "string" and test("^[0-9]+\\.[0-9]+\\.[0-9]+([.-][0-9A-Za-z.-]+)?$") and length <= 64;
    ["runtime", "development-tools", "setup", "ssh", "editor"] as $targets |
    ["amd64", "arm64"] as $architectures |
    (map(select(.target == "runtime"))[0].versions // {}) as $runtime |
    (map(select(.target == "development-tools"))[0].versions // {}) as $development |
    if ($version | length > 128)
       or ($version | test("^v(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)(-((0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\\.(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*))?(\\+[0-9A-Za-z-]+(\\.[0-9A-Za-z-]+)*)?$") | not)
       or ($commit | test("^[a-f0-9]{40}$") | not)
       or ($repository | test("^[a-z0-9][a-z0-9._-]*/[a-z0-9][a-z0-9._-]*$") | not)
       or ($mariadb | test("^sha256:[a-f0-9]{64}$") | not)
       or ($series | test("^[1-9][0-9]*\\.(0|[1-9][0-9]*)$") | not)
       or (length != ($targets | length))
       or ((map(.target) | sort) != ($targets | sort))
       or (any(.[]; .target as $target |
           (.image | type != "string" or
             (startswith("ghcr.io/" + $repository + "-" + $target + "@sha256:") | not) or
             (test("@sha256:[a-f0-9]{64}$") | not))))
       or (any(.[]; . as $entry |
           ($entry.versions | type != "object" or (keys | sort) != ($architectures | sort)) or
           any($architectures[]; . as $arch |
               ($entry.versions[$arch] | type != "object" or
                   (keys | sort) != (["php", "wp_cli", "composer", "node", "npm"] | sort)) or
               any(["php", "wp_cli", "composer"][]; . as $name |
                   ($entry.versions[$arch][$name] | valid_version | not) or
                   $entry.versions[$arch][$name] != $runtime[$arch][$name]) or
               (if $entry.target == "runtime" and $entry.versions[$arch].node == "unavailable"
                   and $entry.versions[$arch].npm == "unavailable" then false
                else any(["node", "npm"][]; . as $name |
                   ($entry.versions[$arch][$name] | valid_version | not) or
                   $entry.versions[$arch][$name] != $development[$arch][$name])
                end))))
    then error("Invalid runtime release manifest inputs")
    else {
        schema_version: 1,
        version: $version,
        source_commit: $commit,
        site_uid: 33,
        site_gid: 33,
        mariadb_series: $series,
        versions: $development,
        images: ((map({key: .target, value: .image}) | from_entries) +
            {mariadb: ("docker.io/library/mariadb@" + $mariadb)})
    }
    end' "$1"/*.json
