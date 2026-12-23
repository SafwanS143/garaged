#!/bin/bash
# Every test and check in the repo, on this computer, all at once.
#
#   scripts/test.sh            everything
#   scripts/test.sh api web    just those: device api live lan web infra
#
# Nothing here talks to AWS or to the garage: the door is simulated, the cloud
# is DynamoDB Local (in Docker, or Java) and stand-ins. docs/testing.md.
# Needs device/.venv (pip install -e "device[dev]"), Go, Node; and for the
# store and end-to-end tests, Docker or Java. Logs: the folder printed below.
# shellcheck disable=SC2317,SC2329  # the parts are called by name
set -uo pipefail

REPO=$(cd "$(dirname "$0")/.." && pwd)
cd "$REPO" || exit 1
LOGS=$(mktemp -d)
PARTS=("$@")
[ $# -gt 0 ] || PARTS=(device api live lan web infra)

PY=$REPO/device/.venv/bin/python
[ -x "$PY" ] || PY=$REPO/device/.venv/Scripts/python.exe
export GARAGED_PYTHON=${GARAGED_PYTHON:-$(cygpath -m "$PY" 2>/dev/null || echo "$PY")}

# -- DynamoDB Local, unless DYNAMODB_ENDPOINT already names one ----------------------
DDB_PID='' DDB_BOX=''
stop() {
    [ -z "$DDB_PID" ] || kill "$DDB_PID" 2>/dev/null
    [ -z "$DDB_BOX" ] || docker rm -f "$DDB_BOX" >/dev/null 2>&1
}
trap stop EXIT
start_dynamodb() {
    local port=8766 dir=${XDG_CACHE_HOME:-$HOME/.cache}/garaged/dynamodb-local
    local url=https://d1ni2b6xgvw0s0.cloudfront.net/v2.x/dynamodb_local_latest.tar.gz
    if docker info >/dev/null 2>&1; then
        DDB_BOX=$(docker run -d --rm -p "127.0.0.1:$port:8000" amazon/dynamodb-local:3.3.0) || return 1
    elif command -v java >/dev/null; then
        if [ ! -f "$dir/DynamoDBLocal.jar" ]; then
            echo "downloading DynamoDB Local (once) to $dir"
            mkdir -p "$dir" && curl -fsSL "$url" -o "$dir/d.tgz" || return 1
            [ "$(curl -fsSL "$url.sha256" | cut -d' ' -f1)" = "$(sha256sum "$dir/d.tgz" | cut -d' ' -f1)" ] ||
                { echo "DynamoDB Local: bad checksum" >&2; rm "$dir/d.tgz"; return 1; }
            tar xzf "$dir/d.tgz" -C "$dir" && rm "$dir/d.tgz"
        fi
        (cd "$dir" && exec java -Djava.library.path=./DynamoDBLocal_lib -jar DynamoDBLocal.jar -inMemory -port "$port") >"$LOGS/dynamodb.log" 2>&1 &
        DDB_PID=$!
    else
        return 1
    fi
    export DYNAMODB_ENDPOINT=http://localhost:$port
    for _ in $(seq 60); do
        curl -s -o /dev/null "$DYNAMODB_ENDPOINT" && return 0
        sleep 0.25
    done
    return 1
}
if [[ " ${PARTS[*]} " == *" api "* && -z "${DYNAMODB_ENDPOINT:-}" ]]; then
    start_dynamodb || { unset DYNAMODB_ENDPOINT; echo "no DynamoDB Local: the store and end-to-end tests will be SKIPPED" >&2; }
fi

# -- the parts (each in its own shell, set -e) -------------------------------------------
go_part() { # folder
    cd "$1"
    test -z "$(gofmt -l . | tee /dev/stderr)"
    go vet ./...
    # -count=1: Go would reuse a result when only Python or Terraform changed.
    go test -count=1 ./...
}
part_device() {
    cd device
    "$PY" -m ruff check . ../scripts
    "$PY" -m ruff format --check . ../scripts
    "$PY" -m pytest -q
}
part_api() { go_part api; }
part_live() { go_part device/live; }
part_lan() { go_part device/lan; }
part_web() {
    cd web
    npm test
    npm run build
    npm run e2e
}
part_infra() {
    terraform fmt -check -recursive infra
    [ ! -d infra/main/.terraform ] || terraform -chdir=infra/main validate
    ! command -v shellcheck >/dev/null || shellcheck scripts/*.sh scripts/pi/*.sh device/pi/*.sh
}

echo "logs: $LOGS"
pids=()
for p in "${PARTS[@]}"; do
    declare -F "part_$p" >/dev/null || { echo "no part called $p" >&2; exit 2; }
    (set -e; "part_$p") >"$LOGS/$p.log" 2>&1 &
    pids+=($!)
done
failed=0
for i in "${!PARTS[@]}"; do
    if wait "${pids[$i]}"; then
        echo "ok      ${PARTS[$i]}"
    else
        failed=1
        echo "FAILED  ${PARTS[$i]}"
        tail -40 "$LOGS/${PARTS[$i]}.log" | sed 's/^/        /'
    fi
done
exit $failed
