#!/usr/bin/env bash
# Archive rotated logs into the object store and free local disk.
#
#   LOG_DIR=/var/log/app DEST=logs/app ./scripts/archive-logs.sh
#
# Files not modified for MIN_AGE are uploaded (SHA-256 verified) and then deleted
# locally. Files still being written are left alone. Safe to re-run: files that
# are already archived are just removed locally, and nothing is uploaded twice.
#
# Environment:
#   LOG_DIR         directory holding the log files (required)
#   DEST            bucket/prefix to archive into, e.g. logs/app (required)
#   MIN_AGE         only archive files not modified for this long (default 24h)
#   STORAGE_SERVER  server URL (default http://localhost:8080)
#   STORAGE_CLI     path to the CLI binary (default: storage-cli on PATH)
#   DRY_RUN=1       show what would happen without uploading or deleting
#
# Exit status is non-zero if anything failed, so cron or a Kubernetes Job reports it.
set -euo pipefail

: "${LOG_DIR:?set LOG_DIR to the directory with the log files}"
: "${DEST:?set DEST to bucket/prefix, e.g. logs/app}"
MIN_AGE=${MIN_AGE:-24h}
SERVER=${STORAGE_SERVER:-http://localhost:8080}
CLI=${STORAGE_CLI:-storage-cli}

[ -d "$LOG_DIR" ] || { echo "archive: $LOG_DIR is not a directory" >&2; exit 2; }
LOG_DIR=$(cd "$LOG_DIR" && pwd)   # absolute, so it can never be mistaken for a bucket path
bucket=${DEST%%/*}

args=(--min-age "$MIN_AGE" --remove-source)
[ "${DRY_RUN:-0}" = 1 ] && args+=(--dryrun)

echo "archive: $LOG_DIR -> $DEST (files not modified for $MIN_AGE)"
"$CLI" --server "$SERVER" mb "$bucket" >/dev/null     # no-op if the bucket exists
"$CLI" --server "$SERVER" sync "${args[@]}" "$LOG_DIR" "s3://$DEST"