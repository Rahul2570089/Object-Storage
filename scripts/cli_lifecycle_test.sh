#!/usr/bin/env bash
# Week 3 demo: measured compression ratio on sample logs, objects expiring on
# schedule, and the Prometheus counters behind both.
# Run from the repo root after `make build`. Needs port 8080 free.
set -u

ROOT=$(pwd)
SERVER=$ROOT/build/storage-server
CLI=$ROOT/build/storage-cli
URL=http://localhost:8080

work=$(mktemp -d)
SRV=""
cleanup() { cd /; [ -n "$SRV" ] && { kill "$SRV" 2>/dev/null; wait "$SRV" 2>/dev/null; }; rm -rf "$work"; }
trap cleanup EXIT
cd "$work" || exit 1

"$SERVER" -lifecycle-interval 2s >server.log 2>&1 &
SRV=$!
for _ in $(seq 1 50); do curl -sf $URL/health >/dev/null && break; sleep 0.1; done
curl -sf $URL/health >/dev/null || { echo "server did not start"; cat server.log; exit 1; }

gen_logs() { # file lines seed: web-server style log lines with realistic variety
  awk -v n="$2" -v seed="$3" 'BEGIN {
    srand(seed)
    split("GET POST PUT DELETE", m, " ")
    split("200 200 200 201 304 404 500", st, " ")
    for (i = 0; i < n; i++)
      printf "2026-11-%02d %02d:%02d:%02d INFO req=%08x method=%s path=/api/v1/%s/%d status=%s latency_ms=%d user=u%d\n",
        1 + int(i / 40000), int(i / 1800) % 24, int(i / 30) % 60, i % 60,
        int(rand() * 2147483647), m[1 + int(rand() * 4)],
        (rand() < 0.5 ? "items" : "orders"), int(rand() * 5000),
        st[1 + int(rand() * 7)], int(rand() * 900), int(rand() * 300)
  }' > "$1"
}

echo "== 1. Archive sample logs (6 files each for app/ and ingress/)"
mkdir -p sample/app sample/ingress
for i in 1 2 3 4 5 6; do
  gen_logs "sample/app/app-$i.log" 20000 "$i"
  gen_logs "sample/ingress/ingress-$i.log" 20000 "$((i + 100))"
done
"$CLI" mb logs
"$CLI" -q sync ./sample logs
echo

echo "== 2. Measured compression"
"$CLI" du logs
echo
"$CLI" stat logs/app/app-1.log
echo

echo "== 3. Expire app/ after 8s; ingress/ has no rule"
"$CLI" lifecycle add logs app/ 8s
"$CLI" lifecycle get logs
echo "objects before: $("$CLI" ls -r logs | grep -c '\.log')"
for _ in $(seq 1 30); do
  [ "$("$CLI" ls -r logs | grep -c 'app/app-')" -eq 0 ] && break
  sleep 1
done
echo "objects after:  $("$CLI" ls -r logs | grep -c '\.log')   (only ingress/ should remain)"
"$CLI" ls -r logs
echo

echo "== 4. Prometheus"
curl -s $URL/metrics | grep -E '^storage_(ingested_(logical|stored)_bytes_total|objects_expired_total|lifecycle_runs_total|http_requests_total\{code="200",operation="put_object")'
echo

left=$("$CLI" ls -r logs | grep -c 'app/app-')
[ "$left" -eq 0 ] && echo "demo OK" || { echo "demo FAILED: $left app/ objects left"; exit 1; }