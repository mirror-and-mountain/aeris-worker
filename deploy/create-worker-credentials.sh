#!/bin/sh
set -eu
umask 077

if [ "$#" -ne 2 ]; then
    echo "Usage: sh create-worker-credentials.sh NEW_DIRECTORY WORKER_DNS_NAME" >&2
    exit 2
fi
out=$1
host=$2
case "$out" in
    -*) echo "Use an absolute directory path or prefix it with ./." >&2; exit 2 ;;
esac
if ! printf '%s\n' "$host" | grep -Eq '^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$'; then
    echo "Provide a DNS name, such as host.docker.internal or worker.example.com." >&2
    exit 2
fi
command -v openssl >/dev/null
mkdir "$out"
mkdir "$out/worker" "$out/portal"

cat > "$out/ca.cnf" <<'EOF'
[req]
distinguished_name = dn
x509_extensions = ca
prompt = no
[dn]
CN = Aeris worker private CA
[ca]
basicConstraints = critical,CA:TRUE,pathlen:0
keyUsage = critical,keyCertSign,cRLSign
EOF
cat > "$out/worker.ext" <<EOF
basicConstraints = critical,CA:FALSE
keyUsage = critical,digitalSignature,keyEncipherment
extendedKeyUsage = serverAuth
subjectAltName = DNS:$host
EOF
cat > "$out/portal.ext" <<'EOF'
basicConstraints = critical,CA:FALSE
keyUsage = critical,digitalSignature
extendedKeyUsage = clientAuth
EOF

openssl req -x509 -newkey rsa:3072 -nodes -days 365 -config "$out/ca.cnf" -keyout "$out/ca.key" -out "$out/ca.crt"
openssl req -new -newkey rsa:3072 -nodes -subj "/CN=$host" -keyout "$out/worker/worker.key" -out "$out/worker.csr"
openssl x509 -req -in "$out/worker.csr" -CA "$out/ca.crt" -CAkey "$out/ca.key" -set_serial "0x$(openssl rand -hex 16)" \
    -days 90 -extfile "$out/worker.ext" -out "$out/worker/worker.crt"
openssl req -new -newkey rsa:3072 -nodes -subj "/CN=aeris-portal" -keyout "$out/portal/portal.key" -out "$out/portal.csr"
openssl x509 -req -in "$out/portal.csr" -CA "$out/ca.crt" -CAkey "$out/ca.key" -set_serial "0x$(openssl rand -hex 16)" \
    -days 90 -extfile "$out/portal.ext" -out "$out/portal/portal.crt"
openssl rand -hex 32 > "$out/worker/token"
cp "$out/worker/token" "$out/portal/token"
cp "$out/ca.crt" "$out/worker/ca.crt"
cp "$out/ca.crt" "$out/portal/ca.crt"
chmod 750 "$out/portal"
chmod 640 "$out/portal/"*
echo "Created worker and portal credentials. Certificates expire in 90 days."
echo "Keep ca.key offline/private; mount ONLY the portal subdirectory into the portal."
echo "For a group-readable bind mount, set WORKER_CREDENTIALS_GID to the portal directory's group ID."
