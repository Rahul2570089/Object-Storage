# Object-Storage

A simple, self-hosted storage server in Go for keeping old data cheap.

It stores files on a normal disk, compresses them automatically, and deletes them when they get too old. It comes with a small command-line tool (`storage-cli`) that works like `aws s3`.

## Why

Log and monitoring systems keep recent data on fast, expensive storage. After a few days, that data is rarely read but still has to be kept. This project is the cheap place to put it.

What it does:

- **Compresses data** — logs and text shrink a lot, so the same disk holds more.
- **Deletes old data on a schedule** — set a rule like "delete objects older than 30 days" per bucket.
- **Never loses data to crashes** — uploads are written safely, so a crash mid-upload can't leave a broken file.
- **Checks every byte** — every upload gets a SHA-256 fingerprint; downloads are checked against it.
- **One binary, no database** — just files on disk. Easy to run, easy to back up.

## Quick start

```bash
make build
./build/storage-server          # starts on port 8080, data in ./storage
```

Server options:

```
./build/storage-server -addr :9090 -data /var/lib/storage \
    -compression zstd -zstd-level default -lifecycle-interval 1h
```

`-compression none` turns compression off. `-lifecycle-interval 0` turns off the background expiry job.

## Using the CLI

```bash
./build/storage-cli mb logs                          # create a bucket
./build/storage-cli cp app.log logs/app/app.log       # upload a file
./build/storage-cli ls logs                           # list objects
./build/storage-cli cat logs/app/app.log              # print a file
./build/storage-cli stat logs/app/app.log             # file details
./build/storage-cli du logs                           # how much space is really used
./build/storage-cli cp -r logs/app ./restore          # download a whole folder
```

Paths look like `bucket/key` or `s3://bucket/key`. Run `storage-cli help` for everything.

## Archiving old logs

The main use case: move log files off the machine that writes them, into cheap storage.

```bash
./build/storage-cli sync --min-age 24h --remove-source /var/log/app s3://logs/app
```

This uploads every file not modified in the last 24 hours, checks the copy, then deletes the local file. Files still being written are left alone. Safe to run every hour from cron, running it twice does nothing the second time.

`scripts/archive-logs.sh` wraps this for cron:

```bash
LOG_DIR=/var/log/app DEST=logs/app MIN_AGE=24h \
  STORAGE_SERVER=http://storage.internal:8080 \
  ./scripts/archive-logs.sh
```

Then tell the server to eventually delete the archived copies:

```bash
./build/storage-cli lifecycle add logs app/ 2160h    # delete after 90 days
```

`--remove-source` needs `--min-age` on purpose: it makes sure a file that's still being written can never be deleted by mistake.

## HTTP API

| Method | Endpoint | Does what |
|---|---|---|
| `PUT` | `/buckets/{name}` | Create a bucket |
| `DELETE` | `/buckets/{name}` | Delete an empty bucket |
| `GET` | `/buckets` | List buckets |
| `GET/PUT/DELETE` | `/buckets/{name}/lifecycle` | Get, set, or clear expiry rules |
| `PUT` | `/objects/{bucket}/{key}` | Upload a file |
| `GET` | `/objects/{bucket}/{key}` | Download a file (supports `Range`) |
| `HEAD` | `/objects/{bucket}/{key}` | Headers only |
| `DELETE` | `/objects/{bucket}/{key}` | Delete a file |
| `GET` | `/objects/{bucket}` | List files in a bucket |
| `GET` | `/health` | Health check |
| `GET` | `/metrics` | Prometheus metrics |

Example:

```bash
curl -X PUT http://localhost:8080/buckets/logs
curl --data-binary @app.log -H "Content-Type: text/plain" \
     http://localhost:8080/objects/logs/app/app.log
curl http://localhost:8080/objects/logs/app/app.log
```

## Lifecycle rules

A rule says: "objects under this prefix expire N time after upload." Time is a Go duration — `2160h` is 90 days.

```bash
storage-cli lifecycle get logs                          # show rules
storage-cli lifecycle add logs app/ 720h                # expire app/ after 30 days
storage-cli lifecycle add logs - 8760h --id yearly      # expire everything after a year
storage-cli lifecycle rm logs yearly                    # remove one rule
storage-cli lifecycle rm logs                           # remove all rules
```

The server checks rules every `--lifecycle-interval` (1 hour by default). If two rules match a file, the shorter one wins. Before deleting, it checks the file wasn't rewritten since the scan started.

Or set rules directly over HTTP:

```bash
curl -X PUT -H "Content-Type: application/json" \
     -d '{"rules":[{"id":"30d","prefix":"app/","expire_after":"720h"}]}' \
     http://localhost:8080/buckets/logs/lifecycle
```

## Compression

On upload, the server peeks at the first bytes and decides whether compressing is worth it. It skips things that are already compressed (gzip, zip, images, video, PDFs) and anything that doesn't shrink in a trial run.

On download, compressed files are decompressed automatically — callers always see the original bytes. `storage-cli du` shows the real savings:

```
NAME  OBJECTS  COMPRESSED  LOGICAL SIZE  STORED SIZE  RATIO  SAVED
logs  42       40          1.2GB         180MB        6.8x   85.0%
```

## Metrics

`GET /metrics` gives Prometheus metrics: request counts and latencies, bytes received vs bytes stored, objects expired, and corruption detected. Point Prometheus or Grafana at it.

## Where files live

```
storage/
  data/<bucket>/<key>       the files (compressed where it helps)
  metadata/<bucket>.json    bucket info, including its lifecycle rules
  metadata/<bucket>/<key>.json   info about each file
  tmp/                      files being uploaded right now (wiped on startup)
```

Each file's info records its original size, stored size, SHA-256, MD5, and whether it was compressed.

## Tests

```bash
make test            # Go unit tests
make cli-test        # CLI against a real server
make crash-test      # kill the server mid-upload, verify nothing is corrupt
make lifecycle-demo  # compression + expiry + metrics, end to end
make archive-test    # the archiver workflow, end to end
```

The last three need Linux, macOS, or WSL (they use `kill`, `dd`, `awk`). On Windows the directory-fsync step is skipped, so crash durability is only fully covered on Linux/macOS.

## Layout

```
cmd/server/    the server (API, storage engine, compression, lifecycle, metrics)
cmd/cli/       the storage-cli tool
scripts/       test scripts and the cron archiver
```
