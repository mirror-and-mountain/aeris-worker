#!/bin/sh
set -eu
case "${MEROS_ENVIRONMENT:-development}" in
    development|staging|production) ;;
    *) echo "Invalid site environment" >&2; exit 1 ;;
esac
case "${AERIS_ENVIRONMENT_TYPE:-}" in
    dev|stage|production|demo) ;;
    *) echo "Invalid Aeris environment type" >&2; exit 1 ;;
esac
install -d -o root -g root -m 755 /run /run/sshd
cp /etc/ssh/aeris_sshd_config /run/aeris_sshd_config
if [ "${MEROS_ENVIRONMENT:-}" = development ] && [ "${AERIS_EDITOR_FORWARDING:-no}" = yes ]; then
    runuser -u www-data -- node /opt/aeris-editor-idle/install.js
    sed -i 's/^AllowTcpForwarding no$/AllowTcpForwarding local/' /run/aeris_sshd_config
    printf 'PermitOpen 127.0.0.1:* localhost:* [::1]:*\nPermitListen none\n' >> /run/aeris_sshd_config
fi
printf 'SetEnv MEROS_ENVIRONMENT=%s AERIS_MANAGED=true AERIS_ENVIRONMENT_TYPE=%s' \
    "${MEROS_ENVIRONMENT:-development}" "$AERIS_ENVIRONMENT_TYPE" >> /run/aeris_sshd_config
for value in "${AERIS_DEMO_LIFETIME_SECONDS:-}" "${AERIS_DEMO_STARTED_AT:-}" "${AERIS_DEMO_EXPIRES_AT:-}"; do
    case "$value" in
        *[!0-9]*) echo "Invalid Aeris demo timing" >&2; exit 1 ;;
    esac
done
[ -z "${AERIS_DEMO_LIFETIME_SECONDS:-}" ] || printf ' AERIS_DEMO_LIFETIME_SECONDS=%s' "$AERIS_DEMO_LIFETIME_SECONDS" >> /run/aeris_sshd_config
[ -z "${AERIS_DEMO_STARTED_AT:-}" ] || printf ' AERIS_DEMO_STARTED_AT=%s' "$AERIS_DEMO_STARTED_AT" >> /run/aeris_sshd_config
[ -z "${AERIS_DEMO_EXPIRES_AT:-}" ] || printf ' AERIS_DEMO_EXPIRES_AT=%s' "$AERIS_DEMO_EXPIRES_AT" >> /run/aeris_sshd_config
printf '\n' >> /run/aeris_sshd_config
exec /usr/sbin/sshd -D -e -f /run/aeris_sshd_config
