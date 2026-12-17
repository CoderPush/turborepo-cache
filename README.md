# turborepo-cache

Self-hosted [Turborepo](https://turborepo.com/docs/openapi) remote cache for Turbo 2.11. One static Go binary, standard library only, meant to run on the xyz-gha VM using the disk that is already there.

The main token reads and writes the `main/` area. The shared token, for pull requests and agents, writes only `shared/` and reads `shared/` with a fallback to `main/`. Agents get hits from main and can never write into it.

## API

Authenticated with `Authorization: Bearer <token>`. `teamId` and `slug` are accepted on every cache route and ignored; this server is single-tenant and the token picks the area.

| Method | Path | Behavior |
| --- | --- | --- |
| `GET` | `/healthz` | Unauthenticated. `{"status":"ok"}` when the data directory is present. |
| `GET` | `/v8/artifacts/status` | `{"status":"enabled"}`. |
| `HEAD` | `/v8/artifacts/{hash}` | `200` with metadata headers, or `404`. |
| `GET` | `/v8/artifacts/{hash}` | Artifact bytes plus the stored headers. |
| `PUT` | `/v8/artifacts/{hash}` | Store an artifact. `200` and `{"urls":[]}`. |
| `POST` | `/v8/artifacts` | Batch existence query. Missing hashes are JSON `null`. |
| `POST` | `/v8/artifacts/events` | Accepted and ignored. |

Stored and returned headers: `x-artifact-duration`, `x-artifact-tag`, and, when the client sent them, `x-artifact-sha` and `x-artifact-dirty-hash`. The hash must be 1–128 hex characters, which rejects path traversal. Bodies larger than the configured cap are rejected with `413` and not stored. A PUT is a temp file in the area directory, `fsync`, then `rename`.

Unknown or missing tokens get `401`. Token comparison is SHA-256 then `crypto/subtle.ConstantTimeCompare` against both configured digests.

`TURBOCACHE_REQUIRE_TAG` defaults to on. A PUT without `x-artifact-tag` is rejected, so clients must sign artifacts with `TURBO_REMOTE_CACHE_SIGNATURE_KEY`. The server stores the tag; it does not know the signing key. Verification happens in Turbo on download. Every client that should reuse an artifact must use the same team and the same signing key, because Turbo mixes both into the HMAC.

## Configuration

Environment variables, or token files. Setting both a token value and its file is an error. A token file may end in a single newline and must not contain other whitespace.

| Variable | Default | Meaning |
| --- | --- | --- |
| `TURBOCACHE_ADDR` | `127.0.0.1:8585` | Listen address. |
| `TURBOCACHE_DIR` | `data` | Data directory. Areas are `main/` and `shared/`. |
| `TURBOCACHE_MAIN_TOKEN` | required | Token that reads and writes `main/` only. |
| `TURBOCACHE_MAIN_TOKEN_FILE` | | File containing that token. |
| `TURBOCACHE_SHARED_TOKEN` | required | Token that writes `shared/` and reads `shared/` then `main/`. |
| `TURBOCACHE_SHARED_TOKEN_FILE` | | File containing that token. |
| `TURBOCACHE_MAX_ARTIFACT_BYTES` | `536870912` (512 MiB) | Per-artifact body cap. |
| `TURBOCACHE_MAX_BYTES` | `10737418240` (10 GiB) | Total on-disk cap. `-1` disables eviction. |
| `TURBOCACHE_REQUIRE_TAG` | `true` | Reject PUTs that omit `x-artifact-tag`. |
| `TURBOCACHE_EVICT_INTERVAL` | `1m` | How often to evict. `0` disables the periodic pass. |

Eviction also runs after each successful PUT. It deletes the oldest artifacts, across both areas, until the directory is within the cap. A reader that already has a file open finishes the read; a reader that loses the race gets a cache miss. Order is file mtime, then path.

Logs are JSON on stdout. Each lookup logs `result` `hit` or `miss` with `role`, `area`, and `hash`. A shared read that misses `shared/` and hits `main/` logs both lines. Writes log `result=write` and the area.

## Storage

`storage.Store` is the backend interface (`Put`, `Get`, `Stat`, `Evict`, `Ready`). `internal/storage/disk` is the local-disk implementation. An S3-compatible backend (AWS S3 or Cloudflare R2) can implement the same interface later with SigV4 signed by `crypto/hmac` and `net/http`, without an SDK. That backend is not built.

Each artifact is one file, `<dir>/<area>/<hash>`:

```
"TRB1" | duration u64be | bodyLen u64be | tagLen u16be | shaLen u16be | dirtyLen u16be | tag | sha | dirtyHash | body
```

## Deploy on xyz-gha

The process uses the VM's existing disk. `StateDirectory=turborepo-cache` is `/var/lib/turborepo-cache` on the root filesystem. There is no extra volume.

Build a static binary (or download `turborepo-cache-linux-amd64` from the workflow artifacts):

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w' -o turborepo-cache ./cmd/turborepo-cache
```

On the VM, keep the previous binary, install the new one, install the unit, and start:

```sh
sudo install -m 0755 /usr/local/bin/turborepo-cache /usr/local/bin/turborepo-cache.prev
sudo install -m 0755 turborepo-cache /usr/local/bin/turborepo-cache
sudo install -m 0644 deploy/turborepo-cache.service /etc/systemd/system/turborepo-cache.service
sudo install -m 0600 /dev/null /etc/turborepo-cache.env
```

`/etc/turborepo-cache.env`:

```sh
TURBOCACHE_MAIN_TOKEN=replace-with-openssl-rand-hex-32
TURBOCACHE_SHARED_TOKEN=replace-with-a-different-token
TURBOCACHE_DIR=/var/lib/turborepo-cache
TURBOCACHE_ADDR=127.0.0.1:8585
```

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now turborepo-cache
sudo systemctl restart turborepo-cache
```

`systemctl restart` is the upgrade step after the new binary is in place. Rollback puts the previous binary back and restarts. The data directory is left as it is:

```sh
sudo install -m 0755 /usr/local/bin/turborepo-cache.prev /usr/local/bin/turborepo-cache
sudo systemctl restart turborepo-cache
```

The unit uses `DynamicUser=yes`, `StateDirectory=turborepo-cache`, `ProtectSystem=strict`, `NoNewPrivileges=yes`, `ProtectHome=yes`, `PrivateTmp=yes`, and a system-call filter. Logs go to the journal:

```sh
journalctl -u turborepo-cache -f
```

If the unit reaches `activating` and then fails with `EPERM` before it logs `listen`, drop `SystemCallFilter=@system-service` first. The rest of the sandbox is what the binary needs: a TCP listener and its state directory.

`GET /healthz` does not need a token.

## Client setup

Point Turbo at the server. Use the main token on the main branch and the shared token for pull requests and agents. Use one `TURBO_TEAM` and one `TURBO_REMOTE_CACHE_SIGNATURE_KEY` everywhere, or signature checks will miss.

`turbo.json`:

```json
{
  "tasks": {
    "build": {
      "outputs": ["dist/**"]
    }
  },
  "remoteCache": {
    "signature": true
  }
}
```

```sh
export TURBO_API=http://127.0.0.1:8585
export TURBO_TEAM=xyz
export TURBO_TOKEN=<main token, or the shared token for PRs and agents>
export TURBO_REMOTE_CACHE_SIGNATURE_KEY=<32 or more bytes, same on every client>
turbo run build --cache=local:rw,remote:rw
```

`--cache=local:rw,remote:rw` reads and writes both the local cache and this server. A clean local cache (remove `.turbo`) on the second run is a remote hit and prints `FULL TURBO`.

## Development

```sh
gofmt -l .
go vet ./...
go test -race ./...
```

CI runs those three, and a second job builds the static `linux/amd64` binary, checks that `file` reports it statically linked, and uploads it as the `turborepo-cache-linux-amd64` workflow artifact. Checkout and Go setup use `actions/checkout` and `actions/setup-go`. Publishing the binary uses `actions/upload-artifact`, which is also a GitHub-owned action. Every action is pinned to a full commit SHA. The workflow does not use `sudo`.
