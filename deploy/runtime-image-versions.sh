#!/bin/sh
set -eu

if [ "$#" -ne 2 ]; then
    echo "Expected an immutable image reference and image role." >&2
    exit 1
fi
image=$1
role=$2
case "$role" in
    runtime|development-tools|setup|ssh|editor) ;;
    *) echo "Invalid image role." >&2; exit 1 ;;
esac
case "$image" in
    *@sha256:*) ;;
    *) echo "An immutable image reference is required." >&2; exit 1 ;;
esac

collect() {
    arch=$1
    docker pull --platform "linux/$arch" "$image" >&2
    observed=$(docker run --rm --platform "linux/$arch" --network none --read-only \
        --tmpfs /tmp --cap-drop ALL --security-opt no-new-privileges \
        --user 33:33 \
        --env HOME=/tmp --env NPM_CONFIG_CACHE=/tmp/npm-cache \
        --entrypoint sh "$image" -c '
            set -eu
            php -r "echo PHP_VERSION, PHP_EOL;"
            if [ -f /usr/local/bin/wp-real ]; then wp=/usr/local/bin/wp-real; else wp=/usr/local/bin/wp; fi
            if [ -x "$wp" ]; then
                wp_version=$("$wp" --version)
                printf "%s\n" "$wp_version" | awk "NR == 1 {print \$2}"
            else
                printf "%s\n" unavailable
            fi
            composer_version=$(composer --version --no-ansi --no-interaction)
            printf "%s\n" "$composer_version" | awk "NR == 1 {print \$3}"
            if command -v node >/dev/null 2>&1; then
                node -p "process.versions.node"
                npm --version
            else
                printf "%s\n" unavailable unavailable
            fi
        ')
    printf '%s\n' "$observed" | jq -R -s -e '
            split("\n") | if .[-1] == "" then .[:-1] else . end |
            if length != 5 then error("Expected five dependency versions")
            else {php: .[0], wp_cli: .[1], composer: .[2], node: .[3], npm: .[4]}
            end'
}

amd64=$(collect amd64)
arm64=$(collect arm64)
jq -n --argjson amd64 "$amd64" --argjson arm64 "$arm64" \
    '{amd64: $amd64, arm64: $arm64}'
