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
cp /etc/ssh/aeris_sshd_config /run/aeris_sshd_config
if [ "${MEROS_ENVIRONMENT:-}" = development ] && [ "${AERIS_EDITOR_FORWARDING:-no}" = yes ]; then
    runuser -u www-data -- node /opt/aeris-editor-idle/install.js
    sed -i 's/^AllowTcpForwarding no$/AllowTcpForwarding local/' /run/aeris_sshd_config
    printf 'PermitOpen 127.0.0.1:* localhost:* [::1]:*\nPermitListen none\n' >> /run/aeris_sshd_config
fi
printf 'SetEnv MEROS_ENVIRONMENT=%s\n' "${MEROS_ENVIRONMENT:-development}" >> /run/aeris_sshd_config
printf 'SetEnv AERIS_MANAGED=true AERIS_ENVIRONMENT_TYPE=%s\n' "$AERIS_ENVIRONMENT_TYPE" >> /run/aeris_sshd_config
exec /usr/sbin/sshd -D -e -f /run/aeris_sshd_config
