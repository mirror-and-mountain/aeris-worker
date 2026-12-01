#!/bin/sh
set -eu
case "${MEROS_ENVIRONMENT:-development}" in
    development|staging|production) ;;
    *) echo "Invalid site environment" >&2; exit 1 ;;
esac
cp /etc/ssh/aeris_sshd_config /run/aeris_sshd_config
printf 'SetEnv MEROS_ENVIRONMENT=%s\n' "${MEROS_ENVIRONMENT:-development}" >> /run/aeris_sshd_config
exec /usr/sbin/sshd -D -e -f /run/aeris_sshd_config
