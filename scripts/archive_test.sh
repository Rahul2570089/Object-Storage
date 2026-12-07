#!/usr/bin/env bash
# End-to-end test of the archiver job (scripts/archive-logs.sh) against a real server.
# Run from the repo root after `make build`. Needs port 8080 free and GNU touch (Linux or WSL).
set -u

ROOT=$(pwd)
SERVER=$ROOT/build/storage-server
CLI=$ROOT/build/storage-cli
JOB=$ROOT/scripts/archive-logs.sh
URL=http://localhost:8080
export STORAGE_CLI=$CLI STORAGE_SERVER=$URL

work=$(mktemp -d)
SRV=""
cleanup() { [ -n "$SRV" ] && kill "$SRV" 2>/dev/null; rm -rf "$work"; }
trap cleanup EXIT
cd "$work" || exit 1

start_server() {
  "$SERVER" >>server.log 2>&1 &
  SRV=$!
  for _ in $(seq 1 50); do curl -sf $URL/health >/dev/null && return 0; sleep 0.1; done
  echo "server did not start"; cat server.log; exit 1
}
start_server

pass=0; fail=0
ok()  { pass=$((pass + 1)); echo "ok    $1"; }
bad() { fail=$((fail + 1)); echo "FAIL  $1"; }
check()       { local d=$1; shift; if "$@" >/dev/null 2>&1; then ok "$d"; else bad "$d"; fi; }
check_fails() { local d=$1; shift; if "$@" >/dev/null 2>&1; then bad "$d"; else ok "$d"; fi; }

# ---- a log directory: two old files (one nested), one big old file, one fresh file ----
logs=$work/logs
mkdir -p "$logs/2026/11" orig
echo "old line" > "$logs/old.log"
echo "nested old line" > "$logs/2026/11/old2.log"
for i in $(seq 1 20000); do echo "2026-11-29T06:00:00Z level=info msg=\"request handled\" path=/v1/items/$((i % 97)) status=200"; done > "$logs/big.log"
echo "being written right now" > "$logs/fresh.log"
cp -r "$logs"/. orig/
touch -d '3 days ago' "$logs/old.log" "$logs/2026/11/old2.log" "$logs/big.log"

run_job() { LOG_DIR=$logs DEST=logs/app "$JOB" "$@"; }

# ---- dry run ----
DRY_RUN=1 run_job >dry.out 2>&1
check "dry run exits 0"                 test $? -eq 0
check "dry run deletes nothing"         test -e "$logs/old.log" -a -e "$logs/big.log"
check "dry run uploads nothing"         bash -c "! '$CLI' stat logs/app/old.log && ! '$CLI' stat logs/app/big.log"
check "dry run says what it would do"   grep -q '(dryrun)' dry.out

# ---- real run ----
check "job succeeds"                    run_job
check "old files are gone locally"      bash -c "[ ! -e '$logs/old.log' ] && [ ! -e '$logs/2026/11/old2.log' ] && [ ! -e '$logs/big.log' ]"
check "fresh file stays local"          test -e "$logs/fresh.log"
check "fresh file was not uploaded"     bash -c "! '$CLI' stat logs/app/fresh.log"
check "archived copies are identical"   bash -c "'$CLI' cp s3://logs/app/old.log ./v1 && cmp v1 orig/old.log && '$CLI' cp s3://logs/app/2026/11/old2.log ./v2 && cmp v2 orig/2026/11/old2.log && '$CLI' cp s3://logs/app/big.log ./v3 && cmp v3 orig/big.log"

# ---- idempotent ----
out=$(run_job 2>&1); rc=$?
check "second run succeeds"             test $rc -eq 0
check "second run has nothing to do"    bash -c "echo '$out' | grep -q '0 to transfer'"

# ---- the fresh file ages, next run archives it ----
touch -d '2 days ago' "$logs/fresh.log"
check "aged file is archived"           bash -c "LOG_DIR='$logs' DEST=logs/app '$JOB' && [ ! -e '$logs/fresh.log' ] && '$CLI' cp s3://logs/app/fresh.log ./v4 && cmp v4 orig/fresh.log"

# ---- interrupted earlier run: uploaded but not deleted ----
echo "crashed before delete" > "$logs/leftover.log"; cp "$logs/leftover.log" orig/
touch -d '5 days ago' "$logs/leftover.log"
"$CLI" cp "$logs/leftover.log" s3://logs/app/leftover.log >/dev/null
check "already-archived file is removed locally" bash -c "LOG_DIR='$logs' DEST=logs/app '$JOB' && [ ! -e '$logs/leftover.log' ] && '$CLI' cp s3://logs/app/leftover.log ./v5 && cmp v5 orig/leftover.log"

# ---- a file that changed since it was archived is uploaded again ----
echo "version 1" > "$logs/rotated.log"; touch -d '3 days ago' "$logs/rotated.log"; run_job >/dev/null 2>&1
echo "version 2 (different)" > "$logs/rotated.log"; touch -d '3 days ago' "$logs/rotated.log"
check "changed file replaces the archived copy" bash -c "LOG_DIR='$logs' DEST=logs/app '$JOB' && [ \"\$('$CLI' cat s3://logs/app/rotated.log)\" = 'version 2 (different)' ] && [ ! -e '$logs/rotated.log' ]"

# ---- safety ----
echo "keep me" > "$logs/safe.log"; touch -d '3 days ago' "$logs/safe.log"
check_fails "--remove-source without --min-age is refused" "$CLI" sync --remove-source "$logs" s3://logs/app
check "...and nothing was touched"      test -e "$logs/safe.log"
kill "$SRV"; wait "$SRV" 2>/dev/null; SRV=""
check_fails "job fails when the server is down" run_job
check "local files survive a failed run" test -e "$logs/safe.log"
check_fails "job rejects a missing log dir" env LOG_DIR="$work/nope" DEST=logs/app "$JOB"
check_fails "job requires DEST"         env -u DEST LOG_DIR="$logs" "$JOB"

echo
echo "passed: $pass   failed: $fail"
[ "$fail" -eq 0 ]