#!/usr/bin/env bash
# Read-only checks for matrix-docker-ansible-deploy with a shared PostgreSQL container.
# No MAX requests, message bodies, identifiers, connection strings or key material.
set -euo pipefail
case "${1:-}" in
  ""|--live) ;;
  *) echo 'Usage: check-max-restore.sh [--live]' >&2; exit 2 ;;
esac
base=/matrix/mautrix-max
for file in "$base/config/config.yaml" "$base/config/registration.yaml"; do
  test -s "$file" || { echo "Missing or empty: $file" >&2; exit 1; }
  mode=$(stat -Lc %a "$file")
  echo "$file mode=$mode"
  (( (8#$mode & 077) == 0 )) || { echo 'Group or other users have access' >&2; exit 1; }
done
for dir in "$base/config" "$base/data" /matrix/postgres/data /matrix/synapse/storage; do
  test -d "$dir" || { echo "Missing directory: $dir" >&2; exit 1; }
  printf '%s mount: ' "$dir"
  findmnt -rn -o TARGET,FSTYPE -T "$dir"
done
if ! mountpoint -q /matrix/synapse/storage; then
  echo 'Check whether media is expected on a separate mount before starting Synapse.' >&2
fi
docker exec -i matrix-postgres bash -se <<'PG'
set -o pipefail
psql -XAtq -U "$POSTGRES_USER" -d matrix_mautrix_max -v ON_ERROR_STOP=1 <<'SQL'
BEGIN READ ONLY;
SELECT 'saved sessions', count(*) FROM users WHERE token <> '';
SELECT 'linked rooms', count(*) FROM portals WHERE room_id <> '' AND NOT ignored;
SELECT 'message mappings', count(*) FROM message_mappings;
SELECT 'crypto accounts', count(*) FROM crypto_account;
SELECT 'crypto secrets', count(*) FROM crypto_secrets;
SELECT 'history checkpoints', count(*) FROM max_history_checkpoints;
SELECT 'outbox',state,count(*) FROM max_outbox WHERE state IN ('pending','sending') GROUP BY state;
SELECT 'orphaned rooms',count(*) FROM portals p WHERE room_id<>'' AND NOT ignored
 AND NOT EXISTS (SELECT 1 FROM users u WHERE u.mxid=p.receiver_mxid);
ROLLBACK;
SQL
# Stream the logical dump to the reader. No archive or SQL file is created.
pg_dump -Fc -U "$POSTGRES_USER" matrix_mautrix_max | pg_restore --exit-on-error --file=/dev/null
echo 'PostgreSQL dump stream readable'
PG
if [[ ${1:-} == --live ]]; then
  systemctl is-active --quiet matrix-mautrix-max
  docker exec -i matrix-synapse python - <<'PY'
import urllib.request, yaml
reg = yaml.safe_load(open('/matrix-mautrix-max-registration.yaml'))
assert reg['id'] == 'max'
req = urllib.request.Request('http://127.0.0.1:8008/_matrix/client/v1/appservice/max/ping',
    data=b'{}', headers={'Authorization':'Bearer '+reg['as_token'], 'Content-Type':'application/json'})
with urllib.request.urlopen(req,timeout=15) as result:
    print('Synapse AS ping',result.status)
with urllib.request.urlopen(reg['url']+'/_matrix/mau/ready',timeout=5) as result:
    print('Bridge ready',result.status)
PY
fi
