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

Logs are JSON on stdout. Startup logs `version`, and the `listen` line includes it. `turborepo-cache --version` prints `turborepo-cache` and that same version, without reading configuration. Each lookup logs `result` `hit` or `miss` with `role`, `area`, and `hash`. A shared read that misses `shared/` and hits `main/` logs both lines. Writes log `result=write` and the area.

## Storage

`storage.Store` is the backend interface (`Put`, `Get`, `Stat`, `Evict`, `Ready`). `internal/storage/disk` is the local-disk implementation. An S3-compatible backend (AWS S3 or Cloudflare R2) can implement the same interface later with SigV4 signed by `crypto/hmac` and `net/http`, without an SDK. That backend is not built.

Each artifact is one file, `<dir>/<area>/<hash>`:

```
"TRB1" | duration u64be | bodyLen u64be | tagLen u16be | shaLen u16be | dirtyLen u16be | tag | sha | dirtyHash | body
```

## Install, upgrade, and rollback

The process uses the VM's existing disk. `StateDirectory=turborepo-cache` is `/var/lib/turborepo-cache` on the root filesystem. There is no extra volume.

Releases come from tags. Pushing a tag that matches `v*` runs `.github/workflows/release.yml`, which publishes a GitHub Release for that tag. The release contains static `linux/amd64` and `linux/arm64` binaries and a `SHA256SUMS` file. The tag is the binary version (`--version` and the startup log).

Install a pinned version from a checkout of this repo on the host. The script installs `deploy/turborepo-cache.service` from its own directory. Pin `v1.0.0` (use the tag you pushed):

```sh
sudo deploy/install.sh v1.0.0
```

Upgrade by running the script again with the new pinned tag:

```sh
sudo deploy/install.sh v1.1.0
```

The script downloads `turborepo-cache-linux-<arch>` and `SHA256SUMS` for that tag, verifies the checksum with `sha256sum`, and only then changes the host. `TURBOCACHE_RELEASE_BASE_URL` overrides the default base `https://github.com/CoderPush/turborepo-cache/releases/download`. A checksum mismatch exits before the installed binary, the env file, or the systemd unit is replaced.

On success it copies `/usr/local/bin/turborepo-cache` to `/usr/local/bin/turborepo-cache.prev` when that binary exists and its contents differ, then installs the new file onto `/usr/local/bin/turborepo-cache` by writing a temporary file in that directory and renaming it into place. It installs or updates `/etc/systemd/system/turborepo-cache.service`. It creates `/etc/turborepo-cache.env` with mode `0600` only when that file is missing. That path is the unit's `EnvironmentFile`. The file holds `TURBOCACHE_ADDR`, `TURBOCACHE_DIR`, `TURBOCACHE_MAIN_TOKEN`, `TURBOCACHE_SHARED_TOKEN`, and `TURBO_REMOTE_CACHE_SIGNATURE_KEY`. The three secrets are generated from `/dev/urandom`. The script prints the file path and those names, not the values. A later run leaves the file alone.

It then runs `systemctl daemon-reload`, `systemctl enable turborepo-cache`, and `systemctl restart turborepo-cache`, and checks `GET /healthz`.

Running the same version again is safe: the secrets file is kept, and `.prev` is not replaced when the installed binary already matches the download.

Rollback swaps `/usr/local/bin/turborepo-cache` with `/usr/local/bin/turborepo-cache.prev`, restarts the service, and checks `/healthz`. The data directory and `/etc/turborepo-cache.env` stay as they are. A second rollback swaps them back:

```sh
sudo deploy/install.sh --rollback
```

`/etc/turborepo-cache.env` after the first install:

```sh
TURBOCACHE_ADDR=127.0.0.1:8585
TURBOCACHE_DIR=/var/lib/turborepo-cache
TURBOCACHE_MAIN_TOKEN=<generated>
TURBOCACHE_SHARED_TOKEN=<generated>
TURBO_REMOTE_CACHE_SIGNATURE_KEY=<generated>
```

The unit uses `DynamicUser=yes`, `StateDirectory=turborepo-cache`, `ProtectSystem=strict`, `NoNewPrivileges=yes`, `ProtectHome=yes`, `PrivateTmp=yes`, and a system-call filter. Logs go to the journal:

```sh
journalctl -u turborepo-cache -f
```

If the unit reaches `activating` and then fails with `EPERM` before it logs `listen`, drop `SystemCallFilter=@system-service` first. The rest of the sandbox is what the binary needs: a TCP listener and its state directory.

`GET /healthz` does not need a token.

## Client setup

Point Turbo at the server. Use the main token on the main branch and the shared token for pull requests and agents. Use one `TURBO_TEAM` and one `TURBO_REMOTE_CACHE_SIGNATURE_KEY` everywhere, or signature checks will miss. The install script writes a generated signature key to `/etc/turborepo-cache.env` when it creates that file. Copy that value to every client. The server does not read it.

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

A local static build, with the version string the release workflow injects:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w -X main.version=v1.0.0' -o turborepo-cache ./cmd/turborepo-cache
```

CI runs `gofmt`, `go vet`, and `go test -race`, and a second job builds a static `linux/amd64` binary whose version stays `dev`, checks that `file` reports it statically linked, and uploads it as the `turborepo-cache-linux-amd64` workflow artifact. That artifact is a branch build, not the install path. Versioned releases come from tags: `.github/workflows/release.yml` builds `linux/amd64` and `linux/arm64` with `CGO_ENABLED=0`, `-trimpath`, and `-ldflags` that set `main.version` to the tag, writes `SHA256SUMS`, and publishes a GitHub Release with the runner's `gh release create`. Checkout and Go setup use `actions/checkout` and `actions/setup-go`. The branch workflow also uses `actions/upload-artifact`. Every action is a GitHub-owned action pinned to a full commit SHA. The workflows do not use `sudo`.
