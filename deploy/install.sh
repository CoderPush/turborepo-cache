#!/bin/sh
# Install or roll back turborepo-cache from a GitHub release.
#
# Usage:
#   install.sh <version>
#   install.sh --rollback
#
# TURBOCACHE_RELEASE_BASE_URL overrides the download base. The default is
# https://github.com/CoderPush/turborepo-cache/releases/download
# so a file is fetched from <base>/<version>/<name>.
#
# TURBOCACHE_HEALTH_URL overrides the health check URL. The default is
# http://<TURBOCACHE_ADDR>/healthz, using /etc/turborepo-cache.env when that
# file sets TURBOCACHE_ADDR, otherwise 127.0.0.1:8585.
#
# The systemd unit's EnvironmentFile is /etc/turborepo-cache.env. This script
# creates that file (mode 0600) only when it is missing. It does not print
# secret values.
#
# Download, verify, install, and service control use curl, sha256sum, install,
# and systemctl. mv renames the installed file into place on the same
# filesystem. Secrets are 32 bytes from /dev/urandom, printed as hex by od.

set -eu
LC_ALL=C
export LC_ALL

default_base=https://github.com/CoderPush/turborepo-cache/releases/download
bin_dir=/usr/local/bin
bin=$bin_dir/turborepo-cache
prev=$bin_dir/turborepo-cache.prev
unit_dest=/etc/systemd/system/turborepo-cache.service
env_file=/etc/turborepo-cache.env
service=turborepo-cache

die() {
  printf '%s\n' "install.sh: $1" >&2
  exit 1
}

require_tools() {
  for cmd in curl sha256sum install systemctl mv mktemp od tr uname id; do
    command -v "$cmd" >/dev/null 2>&1 || die "required command not found: $cmd"
  done
}

script_dir() {
  (
    unset CDPATH
    cd -- "$(dirname -- "$0")" || exit 1
    pwd
  )
}

asset_name() {
  mach=$(uname -m)
  case $mach in
    x86_64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) die "unsupported architecture: $mach" ;;
  esac
  printf '%s\n' "turborepo-cache-linux-${arch}"
}

strip_trailing_slashes() {
  b=$1
  while :; do
    case $b in
      */) b=${b%/} ;;
      *) break ;;
    esac
  done
  printf '%s\n' "$b"
}

# gen_hex writes 64 hex digits from 32 bytes of /dev/urandom.
gen_hex() {
  dest=$1
  od -An -N32 -tx1 /dev/urandom >"$dest" || die "reading /dev/urandom failed"
  hex=$(tr -d ' \n' <"$dest") || die "reading /dev/urandom failed"
  case $hex in
    *[!0-9a-f]*) die "reading /dev/urandom failed" ;;
  esac
  if [ "${#hex}" -ne 64 ]; then
    die "reading /dev/urandom failed"
  fi
  printf '%s\n' "$hex"
}

write_env() {
  work=$1
  if [ -f "$env_file" ]; then
    printf 'keeping existing %s\n' "$env_file"
    return 0
  fi
  main_token=$(gen_hex "$work/main.rnd")
  shared_token=$(gen_hex "$work/shared.rnd")
  tries=0
  while [ "$main_token" = "$shared_token" ]; do
    tries=$((tries + 1))
    if [ "$tries" -gt 5 ]; then
      die "failed to generate distinct tokens"
    fi
    shared_token=$(gen_hex "$work/shared.rnd")
  done
  sig=$(gen_hex "$work/sig.rnd")
  saved_umask=$(umask)
  umask 077
  printf '%s\n' \
    "TURBOCACHE_ADDR=127.0.0.1:8585" \
    "TURBOCACHE_DIR=/var/lib/turborepo-cache" \
    "TURBOCACHE_MAIN_TOKEN=${main_token}" \
    "TURBOCACHE_SHARED_TOKEN=${shared_token}" \
    "TURBO_REMOTE_CACHE_SIGNATURE_KEY=${sig}" \
    >"$work/env.new"
  umask "$saved_umask"
  install -m 0600 "$work/env.new" "$env_file"
  rm -f "$work/env.new" "$work/main.rnd" "$work/shared.rnd" "$work/sig.rnd"
  printf 'created %s (mode 0600)\n' "$env_file"
  printf 'names in that file: TURBOCACHE_MAIN_TOKEN, TURBOCACHE_SHARED_TOKEN, TURBO_REMOTE_CACHE_SIGNATURE_KEY\n'
}

listen_addr() {
  addr=127.0.0.1:8585
  if [ -f "$env_file" ]; then
    while IFS= read -r line || [ -n "$line" ]; do
      case $line in
        TURBOCACHE_ADDR=*)
          value=${line#TURBOCACHE_ADDR=}
          case $value in
            *[!0-9A-Za-z.:-]*) ;;
            *:*) addr=$value ;;
          esac
          ;;
      esac
    done <"$env_file"
  fi
  case $addr in
    0.0.0.0:*) addr=127.0.0.1:${addr#0.0.0.0:} ;;
  esac
  printf '%s\n' "$addr"
}

health_url() {
  if [ -n "${TURBOCACHE_HEALTH_URL:-}" ]; then
    printf '%s\n' "$TURBOCACHE_HEALTH_URL"
    return 0
  fi
  printf 'http://%s/healthz\n' "$(listen_addr)"
}

wait_health() {
  url=$(health_url)
  i=0
  while [ "$i" -lt 20 ]; do
    if curl -fsS --max-time 2 "$url" >/dev/null 2>&1; then
      printf 'healthz ok %s\n' "$url"
      return 0
    fi
    i=$((i + 1))
    sleep 1
  done
  curl -fsS --max-time 2 "$url" >/dev/null || true
  printf 'healthz check failed for %s\n' "$url" >&2
  if [ -f "$prev" ]; then
    printf 'roll back with: install.sh --rollback\n' >&2
  fi
  return 1
}

verify_checksums() {
  sums=$1
  asset=$2
  work=$3
  found=0
  while IFS= read -r line || [ -n "$line" ]; do
    cr=$(printf '\r')
    line=${line%"$cr"}
    case $line in
      "" | "#"*) continue ;;
    esac
    sumhex=${line%% *}
    name=${line#* }
    case $name in
      " "*) name=${name# } ;;
    esac
    case $name in
      "*"*) name=${name#\*} ;;
    esac
    if [ "$name" = "$asset" ]; then
      case $sumhex in
        *[!0-9A-Fa-f]*) die "SHA256SUMS has a non-hex checksum for $asset" ;;
      esac
      if [ "${#sumhex}" -ne 64 ]; then
        die "SHA256SUMS has a checksum of the wrong length for $asset"
      fi
      # Rewrite one text-mode line so the check covers this basename only.
      printf '%s  %s\n' "$sumhex" "$asset" >"$work/check.sums"
      found=1
      break
    fi
  done <"$sums"
  if [ "$found" -ne 1 ]; then
    die "SHA256SUMS has no entry for $asset"
  fi
  if ! (
    cd "$work" || exit 1
    sha256sum -c check.sums
  ); then
    die "checksum verification failed for $asset; not installing"
  fi
}

download_release() {
  version=$1
  work=$2
  case $version in
    v[0-9A-Za-z]*) ;;
    *) die "version must be a release tag such as v1.2.3" ;;
  esac
  safe=$(printf '%s' "$version" | tr -cd '0-9A-Za-z._-')
  if [ "$safe" != "$version" ]; then
    die "version contains characters that are not allowed in a release tag"
  fi
  case $version in
    *..*) die "version must not contain .." ;;
  esac
  asset=$(asset_name)
  base=${TURBOCACHE_RELEASE_BASE_URL:-$default_base}
  base=$(strip_trailing_slashes "$base")
  url_base=$base/$version
  printf 'downloading %s from %s\n' "$asset" "$url_base"
  if ! curl -fsSL --max-time 120 -o "$work/$asset" "$url_base/$asset"; then
    die "download failed: $url_base/$asset"
  fi
  if ! curl -fsSL --max-time 120 -o "$work/SHA256SUMS" "$url_base/SHA256SUMS"; then
    die "download failed: $url_base/SHA256SUMS"
  fi
  verify_checksums "$work/SHA256SUMS" "$asset" "$work"
}

install_binary() {
  work=$1
  asset=$2
  if [ -f "$bin" ]; then
    old=$(sha256sum "$bin")
    new=$(sha256sum "$work/$asset")
    old=${old%% *}
    new=${new%% *}
    if [ "$old" != "$new" ]; then
      install -m 0755 "$bin" "$prev"
      printf 'saved previous binary as %s\n' "$prev"
    else
      printf 'installed binary already matches this release\n'
    fi
  fi
  partial=$bin_dir/turborepo-cache.new
  rm -f "$partial"
  install -m 0755 "$work/$asset" "$partial"
  # Same directory, so mv is an atomic rename onto the installed path.
  mv -f "$partial" "$bin"
  printf 'installed %s\n' "$bin"
}

install_unit() {
  src=$1
  if [ ! -f "$src" ]; then
    die "systemd unit not found: $src"
  fi
  install -m 0644 "$src" "$unit_dest"
  printf 'installed %s\n' "$unit_dest"
}

reload_enable_restart() {
  systemctl daemon-reload
  systemctl enable "$service"
  systemctl restart "$service"
  wait_health
}

rollback() {
  if [ ! -f "$prev" ]; then
    die "no previous binary at $prev"
  fi
  if [ ! -f "$bin" ]; then
    die "no installed binary at $bin"
  fi
  swap=$bin_dir/turborepo-cache.swap
  rm -f "$swap"
  install -m 0755 "$bin" "$swap"
  mv -f "$prev" "$bin"
  mv -f "$swap" "$prev"
  printf 'rolled back; swapped %s and %s\n' "$bin" "$prev"
  systemctl daemon-reload
  systemctl restart "$service"
  wait_health
}

install_version() {
  version=$1
  unit_src="$(script_dir)/turborepo-cache.service"
  if [ ! -f "$unit_src" ]; then
    die "systemd unit not found next to install.sh: $unit_src"
  fi
  if [ ! -d "$bin_dir" ]; then
    die "missing directory $bin_dir"
  fi
  work=$(mktemp -d)
  trap 'rm -rf "$work"' EXIT
  # download_release sets $asset to the host binary name after verification.
  download_release "$version" "$work"
  install_binary "$work" "$asset"
  install_unit "$unit_src"
  write_env "$work"
  reload_enable_restart
}

main() {
  if [ "$#" -eq 1 ] && [ "$1" = "--help" ]; then
    printf '%s\n' "usage: install.sh <version>"
    printf '%s\n' "       install.sh --rollback"
    return 0
  fi
  if [ "$#" -ne 1 ]; then
    die "usage: install.sh <version> | install.sh --rollback"
  fi
  require_tools
  if [ "$(id -u)" -ne 0 ]; then
    die "must run as root"
  fi
  case $1 in
    --rollback) rollback ;;
    --*) die "unknown flag: $1" ;;
    *) install_version "$1" ;;
  esac
}

main "$@"
