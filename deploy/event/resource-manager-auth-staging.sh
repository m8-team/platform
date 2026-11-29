#!/usr/bin/env bash
# Runs the Resource Manager binary composition against an isolated TLS stage.
set -euo pipefail
umask 077
scratch=$(mktemp -d)
ydb=m8-rm-auth-stage-ydb
spice=m8-rm-auth-stage-spice
created_ydb=0
created_spice=0
cleanup() {
  if (( created_spice )); then docker rm -f "$spice" >/dev/null; fi
  if (( created_ydb )); then docker rm -f "$ydb" >/dev/null; fi
  rm -rf "$scratch"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
for container in "$ydb" "$spice"; do
  if docker inspect "$container" >/dev/null 2>&1; then
    echo "Staging container already exists: $container" >&2
    exit 1
  fi
done
mkdir "$scratch/certs"
chmod 755 "$scratch" "$scratch/certs"
openssl req -new -newkey rsa:2048 -nodes -x509 -days 2 -subj /CN=localhost \
  -addext 'subjectAltName=DNS:localhost,IP:127.0.0.1' -keyout "$scratch/certs/key.pem" \
  -out "$scratch/certs/cert.pem" >/dev/null 2>&1
cp "$scratch/certs/cert.pem" "$scratch/certs/ca.pem"
chmod 644 "$scratch/certs/"{cert,ca}.pem
docker run -d --platform linux/amd64 --hostname localhost --name "$ydb" \
  -p 127.0.0.1:2135:2135 -p 127.0.0.1:2136:2136 \
  --mount "type=bind,source=$scratch/certs,target=/ydb_certs,readonly" ydbplatform/local-ydb:26.3.1.25 >/dev/null
created_ydb=1
spice_key=$(openssl rand -hex 32)
docker run -d --name "$spice" -p 127.0.0.1:55051:50051 authzed/spicedb:v1.56.2 \
  serve --grpc-preshared-key "$spice_key" --datastore-engine memory >/dev/null
created_spice=1
healthy=0
for _ in {1..45}; do
  if docker exec "$ydb" /health_check >/dev/null 2>&1; then healthy=1; break; fi
  sleep 1
done
[[ "$healthy" == 1 ]]
password="StageAa1$(openssl rand -hex 24)"
printf "CREATE USER rmpublisher PASSWORD '%s';\nGRANT CONNECT ON \x60/local\x60 TO rmpublisher;\n" "$password" |
  docker exec -i "$ydb" /ydb --endpoint grpc://localhost:2136 --database /local --no-discovery sql -f - >"$scratch/user.log" 2>&1
printf '%s' "$password" | docker exec -i "$ydb" sh -c 'umask 077; cat > /tmp/rm-password'
unset password
docker exec "$ydb" /ydb -e grpcs://localhost:2135 -d /local --ca-file /ydb_certs/ca.pem \
  --user rmpublisher --password-file /tmp/rm-password auth get-token --force >"$scratch/ydb-token" 2>"$scratch/token.err"
docker exec "$ydb" rm -f /tmp/rm-password
[[ -s "$scratch/ydb-token" ]]
printf '%s' "$spice_key" > "$scratch/spice-key"
unset spice_key
go build -o "$scratch/resource-manager" ./cmd/resource-manager
M8_RM_STAGING_FIXTURE_DIR="$scratch" M8_RM_STAGING_YDB_CONTAINER="$ydb" go test -race -count=1 -timeout=35m -v \
  -run '^TestOrganizationAuthorizationStaging$' ./cmd/resource-manager
