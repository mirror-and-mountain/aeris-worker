#!/bin/sh
set -eu

fail() {
  printf '%s\n' "cloudflared installation failed: $*" >&2
  exit 1
}

if [ -L /usr/local/bin ] || [ -L /usr/local/bin/cloudflared ]; then
  fail "/usr/local/bin or its cloudflared entry is a symbolic link; repair it before installing."
fi

if [ -x /usr/local/bin/cloudflared ] && /usr/local/bin/cloudflared --version >/dev/null 2>&1; then
  printf '%s\n' "cloudflared is already available at /usr/local/bin/cloudflared."
  exit 0
fi

os=$(uname -s)
machine=$(uname -m)
case "$os:$machine" in
  Linux:x86_64|Linux:amd64)
    asset=cloudflared-linux-amd64
    ;;
  Linux:aarch64|Linux:arm64)
    asset=cloudflared-linux-arm64
    ;;
  Darwin:x86_64)
    asset=cloudflared-darwin-amd64.tgz
    ;;
  Darwin:arm64|Darwin:aarch64)
    asset=cloudflared-darwin-arm64.tgz
    ;;
  *)
    fail "unsupported operating system or architecture: $os/$machine (supported: Linux and macOS, amd64 and arm64)."
    ;;
esac

command -v curl >/dev/null 2>&1 || fail "curl is required."
command -v python3 >/dev/null 2>&1 || fail "Python 3 is required to verify the official release checksum."
command -v tar >/dev/null 2>&1 || fail "tar is required."

home=${HOME:-}
case "$home" in
  /*) [ "$home" != / ] || fail "HOME cannot be the filesystem root." ;;
  *) fail "HOME must be set to an absolute path for private download storage." ;;
esac
[ -d "$home" ] && [ ! -L "$home" ] || fail "HOME must be a real directory."
umask 077
work="$home/.aeris-cloudflared-install-$$"
mkdir "$work" 2>/dev/null || fail "could not create private download storage."
trap 'rm -rf "$work"' 0
trap 'exit 1' HUP INT TERM

curl -fsSL --proto '=https' --tlsv1.2 --connect-timeout 15 --max-time 60 \
  -H 'Accept: application/vnd.github+json' \
  -H 'X-GitHub-Api-Version: 2022-11-28' \
  https://api.github.com/repos/cloudflare/cloudflared/releases/latest \
  -o "$work/release.json" || fail "could not retrieve the official Cloudflare release metadata."

metadata=$(python3 - "$work/release.json" "$asset" <<'PY'
import json
import re
import sys

with open(sys.argv[1], encoding="utf-8") as release_file:
    release = json.load(release_file)
tag = release.get("tag_name", "")
if not re.fullmatch(r"[0-9]{4}\.[0-9]{1,2}\.[0-9]{1,3}", tag):
    raise SystemExit("invalid Cloudflare release tag")
matches = [item for item in release.get("assets", []) if item.get("name") == sys.argv[2]]
if len(matches) != 1:
    raise SystemExit("the official release does not contain the supported platform asset")
digest = matches[0].get("digest", "")
if not re.fullmatch(r"sha256:[0-9a-f]{64}", digest):
    raise SystemExit("the official release did not provide a SHA-256 asset digest")
print(tag, digest[7:])
PY
) || fail "could not validate the official Cloudflare release metadata."
set -- $metadata
tag=$1
expected_digest=$2

url="https://github.com/cloudflare/cloudflared/releases/download/$tag/$asset"
curl -fsSL --proto '=https' --tlsv1.2 --connect-timeout 15 --max-time 180 \
  "$url" -o "$work/$asset" || fail "could not download the official Cloudflare release asset."

if command -v sha256sum >/dev/null 2>&1; then
  actual_digest=$(sha256sum "$work/$asset" | awk '{print $1}')
elif command -v shasum >/dev/null 2>&1; then
  actual_digest=$(shasum -a 256 "$work/$asset" | awk '{print $1}')
else
  fail "sha256sum or shasum is required to verify the downloaded executable."
fi
[ "$actual_digest" = "$expected_digest" ] || fail "the downloaded asset did not match its published SHA-256 digest."

if [ "$os" = Darwin ]; then
  members=$(tar -tzf "$work/$asset") || fail "the macOS release archive could not be inspected."
  [ "$members" = cloudflared ] || fail "the macOS release archive contained unexpected paths."
  tar -xzf "$work/$asset" -C "$work" || fail "the macOS executable could not be extracted."
else
  cp "$work/$asset" "$work/cloudflared" || fail "the Linux executable could not be staged."
fi
chmod 0700 "$work/cloudflared" || fail "could not mark the downloaded executable."

if [ "$(id -u)" -eq 0 ]; then
  mkdir -p /usr/local/bin || fail "could not create /usr/local/bin."
  install -m 0755 "$work/cloudflared" /usr/local/bin/cloudflared || fail "could not install cloudflared."
else
  command -v sudo >/dev/null 2>&1 || fail "sudo is required to install cloudflared in /usr/local/bin."
  sudo mkdir -p /usr/local/bin || fail "could not create /usr/local/bin."
  sudo install -m 0755 "$work/cloudflared" /usr/local/bin/cloudflared || fail "could not install cloudflared."
fi

/usr/local/bin/cloudflared --version >/dev/null 2>&1 || fail "the installed cloudflared executable did not run."
printf '%s\n' "Installed cloudflared $tag at /usr/local/bin/cloudflared."
