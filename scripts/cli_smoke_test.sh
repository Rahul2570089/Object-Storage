#!/usr/bin/env bash
# End-to-end test of storage-cli against a real storage-server.
# Run from the repo root after `make build` (or `make cli server`). Needs port 8080 free.
set -u

ROOT=$(pwd)
SERVER=$ROOT/build/storage-server
CLI=$ROOT/build/storage-cli
URL=http://localhost:8080

work=$(mktemp -d)
SRV=""
cleanup() { [ -n "$SRV" ] && kill "$SRV" 2>/dev/null; rm -rf "$work"; }
trap cleanup EXIT

cd "$work" || exit 1
"$SERVER" >server.log 2>&1 &
SRV=$!
for _ in $(seq 1 50); do curl -sf $URL/health >/dev/null && break; sleep 0.1; done
curl -sf $URL/health >/dev/null || { echo "server did not start"; cat server.log; exit 1; }

pass=0; fail=0
ok()   { pass=$((pass + 1)); echo "ok    $1"; }
bad()  { fail=$((fail + 1)); echo "FAIL  $1"; }
check() { local desc=$1; shift; if "$@" >/dev/null 2>&1; then ok "$desc"; else bad "$desc"; fi; }
check_fails() { local desc=$1; shift; if "$@" >/dev/null 2>&1; then bad "$desc"; else ok "$desc"; fi; }
exists() { "$CLI" ls -r "$1" 2>/dev/null | grep -qF -- "$2"; }

# ---- buckets and single objects ----
check "mb creates buckets"             bash -c "'$CLI' mb logs && '$CLI' mb archive"
echo "hello" > "my file #1.txt"
check "cp uploads (spaces, #)"         "$CLI" cp "my file #1.txt" "logs/app/my file #1.txt"
check "cp downloads identical bytes"   bash -c "'$CLI' cp 'logs/app/my file #1.txt' ./dl.txt && cmp 'my file #1.txt' dl.txt"
check "cat prints the object"          bash -c "[ \"\$('$CLI' cat 'logs/app/my file #1.txt')\" = hello ]"
: > empty.txt
check "empty file round trip"          bash -c "'$CLI' cp empty.txt logs/empty.txt && '$CLI' cp logs/empty.txt ./empty.back && cmp empty.txt empty.back"

# ---- content type survives copy and move ----
echo "not gzip" > t.gz
"$CLI" cp t.gz logs/t.gz >/dev/null
check "stat shows stored content type" bash -c "'$CLI' stat logs/t.gz | grep -q 'application/gzip'"
check "mv keeps content type"          bash -c "'$CLI' mv logs/t.gz s3://archive/t.gz && '$CLI' stat archive/t.gz | grep -q 'application/gzip'"
check "mv removed the source"          bash -c "! '$CLI' stat logs/t.gz"

# ---- recursive copy, sync ----
mkdir -p src/sub/deep
echo one > src/a.txt; echo two > src/sub/b.txt; echo three > src/sub/deep/c.txt
head -c 2000000 /dev/urandom > src/big.bin
check "cp -r uploads a tree"           "$CLI" cp -r ./src logs/data
check "cp -r downloads identical tree" bash -c "'$CLI' cp -r logs/data ./dst && diff -r src dst"
check "sync is a no-op when unchanged" bash -c "'$CLI' sync ./src logs/data | grep -q '0 to transfer'"
echo changed > src/a.txt
check "sync sends only the change"     bash -c "'$CLI' sync ./src logs/data | grep -q '1 to transfer'"
check "sync down matches the source"   bash -c "'$CLI' sync logs/data ./dst2 >/dev/null && diff -r src dst2"
check "--dryrun changes nothing"       bash -c "'$CLI' rm -r --dryrun logs/data >/dev/null && '$CLI' ls -r logs/data | grep -q a.txt"

# ---- safety ----
check_fails "mv onto itself is refused" "$CLI" mv logs/data/a.txt s3://logs/data/a.txt
check "...and the object survives"     bash -c "'$CLI' stat logs/data/a.txt"
echo x > f.txt; "$CLI" cp f.txt logs/data2/f.txt >/dev/null
"$CLI" rm -r logs/data >/dev/null
check "rm -r removes the folder"       bash -c "! '$CLI' ls -r logs/data/ | grep -q 'sub/b.txt'"
check "rm -r leaves logs/data2 alone"  exists logs "data2/f.txt"
check_fails "rm without -r on a bucket" "$CLI" rm logs
check_fails "missing object -> exit 1"  "$CLI" cp logs/nope.txt ./nope.txt
check_fails "missing bucket -> exit 1"  "$CLI" ls nosuchbucket

# ---- integrity: corrupt the stored bytes on the server ----
echo "good data" > g.txt; "$CLI" cp g.txt archive/g.txt >/dev/null
echo "precious original" > out.txt
printf 'X' | dd of=storage/data/archive/g.txt bs=1 seek=0 conv=notrunc 2>/dev/null
check_fails "corrupt download is rejected" "$CLI" cp archive/g.txt ./out.txt
check "existing file left untouched"   bash -c "[ \"\$(cat out.txt)\" = 'precious original' ]"
check "no temp files left behind"      bash -c "! ls -A | grep -q storage-cli"

# ---- removing buckets ----
check_fails "rb refuses a non-empty bucket" "$CLI" rb archive
"$CLI" rm -r archive >/dev/null 2>&1
check "rb removes an empty bucket"     "$CLI" rb archive
check "bucket is gone from ls"         bash -c "! '$CLI' ls | grep -q archive"

echo
echo "passed: $pass   failed: $fail"
[ "$fail" -eq 0 ]