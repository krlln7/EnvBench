#!/usr/bin/env bash
set -Eeuo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

ADAPTERS=(docker firecracker neon)
SCENARIOS=(s1 s2 s3 s4 s5 s6)
S5_MIGRATIONS=(scenarios/sql/001_add_col.sql scenarios/sql/002_add_index.sql scenarios/sql/003_add_table.sql)
DATASET=scenarios/sql/test_dump.sql
CHECK_SCHEMAS=bench
PILOT_REPEATS="${PILOT_REPEATS:-}"

fail() { printf '[run-pilot] %s\n' "$*" >&2; exit 1; }
need() { command -v "$1" >/dev/null 2>&1 || fail "Required command not found: $1"; }

[[ -z "$PILOT_REPEATS" || "$PILOT_REPEATS" =~ ^[1-9][0-9]*$ ]] || fail 'PILOT_REPEATS must be a positive integer'
for tool in go python3 curl docker psql pg_dump createdb sha256sum awk date; do need "$tool"; done
[[ -f .env.firecracker && -f .env.neon ]] || fail 'Create .env.firecracker and .env.neon from their .example files'

set -a
source ./.env.firecracker
source ./.env.neon
set +a

: "${FIRECRACKER_KERNEL:?Set FIRECRACKER_KERNEL in .env.firecracker}"
: "${FIRECRACKER_ROOTFS:?Set FIRECRACKER_ROOTFS in .env.firecracker}"
: "${NEON_API_KEY:?Set NEON_API_KEY in .env.neon}"
: "${NEON_PROJECT_ID:?Set NEON_PROJECT_ID in .env.neon}"
: "${NEON_PARENT_BRANCH_ID:?Set NEON_PARENT_BRANCH_ID in .env.neon}"
: "${NEON_DATABASE_NAME:?Set NEON_DATABASE_NAME in .env.neon}"
: "${NEON_ROLE_NAME:?Set NEON_ROLE_NAME in .env.neon}"

[[ -f "$FIRECRACKER_KERNEL" ]] || fail "Firecracker kernel not found: $FIRECRACKER_KERNEL"
[[ -f "$FIRECRACKER_ROOTFS" ]] || fail "Firecracker rootfs not found: $FIRECRACKER_ROOTFS"
[[ -e /dev/kvm ]] || fail '/dev/kvm is not available'
[[ "$NEON_PARENT_BRANCH_ID" =~ ^[a-z0-9-]{1,60}$ ]] || fail 'Invalid NEON_PARENT_BRANCH_ID'
docker info >/dev/null 2>&1 || fail 'Docker daemon is not available'
docker image inspect postgres:17 >/dev/null 2>&1 || fail 'Pull postgres:17 before running the pilot'
FIRECRACKER_BIN="${FIRECRACKER_BIN:-firecracker}"
export FIRECRACKER_BIN
need "$FIRECRACKER_BIN"
[[ -f "$DATASET" ]] || fail "Dataset not found: $DATASET"

DATASET_SHA256="$(sha256sum "$DATASET" | awk '{print $1}')"
SEED_STATE_ID="sha256:$DATASET_SHA256"
EMPTY_STATE_ID=postgres17-empty-v1

for scenario in "${SCENARIOS[@]}"; do
  for adapter in "${ADAPTERS[@]}"; do
    file="scenarios/${scenario}_${adapter}.yaml"
    [[ -f "$file" ]] || fail "Missing scenario: $file"
    expected="$SEED_STATE_ID"
    [[ "$scenario" != s1 ]] || expected="$EMPTY_STATE_ID"
    grep -Fq "logical_id: \"$expected\"" "$file" || fail "Wrong logical_id in $file (expected $expected)"
  done
done

mkdir -p artifacts/pilot
RUN_DIR="$(mktemp -d "artifacts/pilot/run_$(date -u +%Y%m%dT%H%M%S)_XXXXXX")"
mkdir -p "$RUN_DIR/raw" "$RUN_DIR/logs" "$RUN_DIR/configs"
API_URL="${NEON_API_URL:-https://console.neon.tech/api/v2}"
API_URL="${API_URL%/}"
AUTH_CONFIG="$(mktemp)"
chmod 600 "$AUTH_CONFIG"
printf 'header = "Authorization: Bearer %s"\n' "$NEON_API_KEY" > "$AUTH_CONFIG"
REF_CONTAINER="envbench-reference-$$"
EMPTY_BRANCH_ID=""
SEED_BRANCH_ID=""

api() {
  curl --config "$AUTH_CONFIG" --silent --show-error --fail "$@"
}

delete_branch() {
  local branch_id="$1"
  [[ -n "$branch_id" ]] || return 0
  api --request DELETE --output /dev/null \
    "${API_URL}/projects/${NEON_PROJECT_ID}/branches/${branch_id}" || \
    printf '[run-pilot] WARNING: could not delete temporary Neon branch %s\n' "$branch_id" >&2
}

cleanup() {
  local status=$?
  trap - EXIT INT TERM
  delete_branch "$SEED_BRANCH_ID"
  delete_branch "$EMPTY_BRANCH_ID"
  docker rm -f "$REF_CONTAINER" >/dev/null 2>&1 || true
  rm -f "$AUTH_CONFIG"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

create_neon_baseline() {
  local name="$1" seed="$2" payload response branch_id dsn ready=0
  payload="$(python3 - "$NEON_PARENT_BRANCH_ID" "$name" <<'PY'
import json, sys, time
print(json.dumps({
    "branch": {"parent_id": sys.argv[1], "name": f"envbench-{sys.argv[2]}-{time.time_ns()}"},
    "endpoints": [{"type": "read_write"}],
}))
PY
)"
  response="$(api --header 'Accept: application/json' --header 'Content-Type: application/json' \
    --data "$payload" "${API_URL}/projects/${NEON_PROJECT_ID}/branches")" || fail "Could not create Neon baseline $name"
  branch_id="$(python3 -c 'import json,sys; print(json.load(sys.stdin).get("branch",{}).get("id", ""))' <<<"$response")"
  [[ -n "$branch_id" ]] || fail "Neon did not return a branch ID for $name"
  if [[ "$name" == empty ]]; then EMPTY_BRANCH_ID="$branch_id"; else SEED_BRANCH_ID="$branch_id"; fi

  dsn="$(api --get --data-urlencode "branch_id=$branch_id" \
    --data-urlencode "database_name=$NEON_DATABASE_NAME" \
    --data-urlencode "role_name=$NEON_ROLE_NAME" --data-urlencode 'pooled=false' \
    "${API_URL}/projects/${NEON_PROJECT_ID}/connection_uri" | \
    python3 -c 'import json,sys; print(json.load(sys.stdin).get("uri", ""))')" || fail "Could not get Neon DSN for $name"
  [[ -n "$dsn" ]] || fail "Neon returned an empty DSN for $name"

  for _ in {1..90}; do
    if psql --no-psqlrc --set ON_ERROR_STOP=1 --dbname "$dsn" --command 'SELECT 1' >/dev/null 2>&1; then
      ready=1
      break
    fi
    sleep 5
  done
  [[ "$ready" -eq 1 ]] || fail "Neon baseline $name did not become ready"

  psql --no-psqlrc --set ON_ERROR_STOP=1 --dbname "$dsn" \
    --command 'DROP SCHEMA IF EXISTS bench CASCADE' >"$RUN_DIR/logs/${name}-reset.log" 2>&1 || fail "Could not reset bench schema in $name"
  if [[ "$seed" == yes ]]; then
    psql --no-psqlrc --set ON_ERROR_STOP=1 --dbname "$dsn" --file "$DATASET" \
      >"$RUN_DIR/logs/${name}-seed.log" 2>&1 || fail "Could not load dataset into $name"
  fi
}

# One neutral PostgreSQL 17 reference is used for correctness checks by every
# adapter. Neon branches below are only prepared parents for Neon test targets.
docker run --detach --rm --name "$REF_CONTAINER" \
  --publish 127.0.0.1::5432 --env POSTGRES_PASSWORD=bench --env POSTGRES_DB=bench postgres:17 >/dev/null
REF_PORT="$(docker inspect --format '{{(index (index .NetworkSettings.Ports "5432/tcp") 0).HostPort}}' "$REF_CONTAINER")"
[[ -n "$REF_PORT" ]] || fail 'Could not determine local reference PostgreSQL port'
export PGPASSWORD=bench
REF_DSN="postgres://postgres:bench@127.0.0.1:${REF_PORT}/bench?sslmode=disable"
EMPTY_REF_DSN="postgres://postgres:bench@127.0.0.1:${REF_PORT}/bench_empty?sslmode=disable"
ready=0
for _ in {1..60}; do
  if psql --no-psqlrc --set ON_ERROR_STOP=1 --dbname "$REF_DSN" --command 'SELECT 1' >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 2
done
[[ "$ready" -eq 1 ]] || fail 'Local PostgreSQL reference did not become ready'
createdb --host=127.0.0.1 --port="$REF_PORT" --username=postgres bench_empty
psql --no-psqlrc --set ON_ERROR_STOP=1 --dbname "$REF_DSN" --file "$DATASET" \
  >"$RUN_DIR/logs/reference-seed.log" 2>&1 || fail 'Could not load the canonical dataset into the local reference'

create_neon_baseline empty no
create_neon_baseline prepared yes

go build -trimpath -o ./envbench ./cmd/envbench
ADAPTER_VERSION="$(sed -n 's/^[[:space:]]*const AdapterVersion = "\(.*\)"/\1/p' internal/version/version.go | head -n 1)"
[[ -n "$ADAPTER_VERSION" ]] || fail 'AdapterVersion is missing'

{
  printf 'started_at=%s\n' "$(date --iso-8601=seconds)"
  printf 'source_revision=%s\n' "$(git rev-parse HEAD 2>/dev/null || printf unknown)"
  printf 'adapter_version=%s\n' "$ADAPTER_VERSION"
  printf 'reference_source=common_local_postgres17\n'
  printf 'reference_schemas=%s\n' "$CHECK_SCHEMAS"
  printf 'dataset=%s\n' "$DATASET"
  printf 'dataset_sha256=%s\n' "$DATASET_SHA256"
  printf 's5_reference_states=s5_step_1,s5_step_2\n'
  printf 'neon_empty_parent_branch=%s\n' "$EMPTY_BRANCH_ID"
  printf 'neon_prepared_parent_branch=%s\n' "$SEED_BRANCH_ID"
  printf 'scenarios=%s\n' "${SCENARIOS[*]}"
  printf 'adapters=%s\n' "${ADAPTERS[*]}"
} > "$RUN_DIR/run-info.txt"

for name in ${!ENVBENCH_REFERENCE_DSN_@}; do unset "$name"; done
for name in ${!ENVBENCH_REFERENCE_ID_@}; do unset "$name"; done

# S5 advances the logical state after each migration. Give each intermediate
# logical state its own common PostgreSQL 17 reference, keyed by its state ID.
for step in 1 2; do
  state="s5_step_${step}"
  db="bench_${state}"
  dsn="postgres://postgres:bench@127.0.0.1:${REF_PORT}/${db}?sslmode=disable"
  createdb --host=127.0.0.1 --port="$REF_PORT" --username=postgres "$db"
  psql --no-psqlrc --set ON_ERROR_STOP=1 --dbname "$dsn" --file "$DATASET" \
    >"$RUN_DIR/logs/${state}-seed.log" 2>&1 || fail "Could not seed reference state $state"
  for ((migration = 0; migration < step; migration++)); do
    psql --no-psqlrc --set ON_ERROR_STOP=1 --dbname "$dsn" \
      --file "${S5_MIGRATIONS[$migration]}" \
      >"$RUN_DIR/logs/${state}-migration-$((migration + 1)).log" 2>&1 || fail "Could not prepare reference state $state"
  done
  dsn_var="ENVBENCH_REFERENCE_DSN_${state^^}"
  id_var="ENVBENCH_REFERENCE_ID_${state^^}"
  printf -v "$dsn_var" '%s' "$dsn"
  printf -v "$id_var" 'postgres17-%s' "$state"
  export "$dsn_var" "$id_var"
done

for scenario in "${SCENARIOS[@]}"; do
  if [[ "$scenario" == s1 ]]; then
    state_id="$EMPTY_STATE_ID"
    reference_dsn="$EMPTY_REF_DSN"
    neon_parent="$EMPTY_BRANCH_ID"
  else
    state_id="$SEED_STATE_ID"
    reference_dsn="$REF_DSN"
    neon_parent="$SEED_BRANCH_ID"
  fi

  export ENVBENCH_REFERENCE_DSN="$reference_dsn"
  export ENVBENCH_REFERENCE_STATE_ID="$state_id"
  export ENVBENCH_REFERENCE_SOURCE=common_local_postgres17
  export ENVBENCH_REFERENCE_ID="postgres17-${state_id}"
  export ENVBENCH_CHECK_SCHEMAS="$CHECK_SCHEMAS"
  export NEON_PARENT_BRANCH_ID="$neon_parent"
  export NEON_PREPARED_BRANCH_ID="$neon_parent"

  for adapter in "${ADAPTERS[@]}"; do
    source_config="scenarios/${scenario}_${adapter}.yaml"
    config="$RUN_DIR/configs/${scenario}_${adapter}.yaml"
    if [[ -n "$PILOT_REPEATS" ]]; then
      awk -v repeats="$PILOT_REPEATS" '
        BEGIN { count = 0 }
        /^repeats:[[:space:]]*[0-9]+[[:space:]]*$/ { print "repeats: " repeats; count++; next }
        { print }
        END { if (count != 1) exit 3 }
      ' "$source_config" > "$config" || fail "Could not override repeats in $source_config"
    else
      cp "$source_config" "$config"
    fi

    printf -v command_text '%q %q' './envbench' "$config"
    printf '%s\n' "$command_text" > "$RUN_DIR/${scenario}_${adapter}.command.txt"
    printf '[run-pilot] %s / %s\n' "$scenario" "$adapter"
    if ./envbench "$config" >"$RUN_DIR/raw/${scenario}_${adapter}.json" \
      2>"$RUN_DIR/logs/${scenario}_${adapter}.log"; then
      exit_code=0
    else
      exit_code=$?
    fi
    printf '%s\n' "$exit_code" > "$RUN_DIR/raw/${scenario}_${adapter}.exit-code"
  done
done

unset ENVBENCH_REFERENCE_DSN ENVBENCH_REFERENCE_STATE_ID ENVBENCH_REFERENCE_SOURCE \
  ENVBENCH_REFERENCE_ID ENVBENCH_CHECK_SCHEMAS NEON_PARENT_BRANCH_ID \
  NEON_PREPARED_BRANCH_ID PGPASSWORD
python3 scripts/collect-pilot-results.py "$RUN_DIR" "$ADAPTER_VERSION"
printf '[run-pilot] Results: %s/measurements.csv\n' "$RUN_DIR"
printf '[run-pilot] Table:   %s/measurements.md\n' "$RUN_DIR"
