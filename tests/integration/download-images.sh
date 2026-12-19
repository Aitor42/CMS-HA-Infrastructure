#!/usr/bin/env bash
# ---------------------------------------------------------------------------
# tests/integration/download-images.sh — download and SHA256-verify Ubuntu
# 24.04 (Noble) media for the hosted KVM integration lab.
#
# Usage:
#   tests/integration/download-images.sh --iso
#   tests/integration/download-images.sh --cloud
#
# Environment:
#   VM_STORAGE_DIR  target directory for downloaded media (default: $HOME/vm_storage)
# ---------------------------------------------------------------------------
set -euo pipefail

VM_STORAGE_DIR="${VM_STORAGE_DIR:-$HOME/vm_storage}"
MODE=""

usage() {
  sed -n '2,12p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
}

while [ $# -gt 0 ]; do
  case "$1" in
    --iso)
      if [ -n "$MODE" ]; then
        echo "::error::specify only one mode (--iso or --cloud)" >&2
        exit 2
      fi
      MODE="iso"
      ;;
    --cloud)
      if [ -n "$MODE" ]; then
        echo "::error::specify only one mode (--iso or --cloud)" >&2
        exit 2
      fi
      MODE="cloud"
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
  shift
done

if [ -z "$MODE" ]; then
  echo "missing required option: --iso or --cloud" >&2
  usage >&2
  exit 2
fi

SUMS=""
TMP_FILE=""
cleanup() {
  [ -n "$SUMS" ] && rm -f "$SUMS"
  [ -n "$TMP_FILE" ] && rm -f "$TMP_FILE"
  return 0
}
trap cleanup EXIT

download_iso() {
  mkdir -p "$VM_STORAGE_DIR"
  local base="https://releases.ubuntu.com/24.04"

  # Do not hardcode a point release: the name changes with every LTS update and
  # old ones eventually disappear from the mirror.
  local iso_name
  iso_name="$(curl -fsSL --max-time 60 "$base/" \
    | grep -oE 'ubuntu-24\.04(\.[0-9]+)?-live-server-amd64\.iso' \
    | sort -u | sort -V | tail -n 1)"
  test -n "$iso_name"
  echo "Downloading $iso_name"

  # releases.ubuntu.com normally serves this 4 GB file in seconds, but one bad
  # edge took 2h22m on run 39765306172 and 40m on 39747321026. Try the official
  # host and three independent mirrors, and abort a transfer that stays below
  # 5 MiB/s for 30s instead of letting a bad mirror hold the whole job. The
  # mirror list is only a fallback: the normal case still downloads from the
  # official host.
  local iso_path="$VM_STORAGE_DIR/$iso_name"
  local ok=0
  local url
  for url in \
    "$base/$iso_name" \
    "https://mirrors.edge.kernel.org/ubuntu-releases/24.04/$iso_name" \
    "https://ftp.osuosl.org/pub/ubuntu-releases/24.04/$iso_name" \
    "https://mirror.leaseweb.com/ubuntu-releases/24.04/$iso_name"; do
    echo "Trying $url"
    rm -f "$iso_path"
    if curl -fL --connect-timeout 30 --max-time 1200 \
         --speed-limit 5242880 --speed-time 30 \
         -o "$iso_path" "$url"; then
      ok=1
      break
    fi
    echo "::warning::download failed or stayed below 5 MiB/s: $url"
  done
  if [ "$ok" -ne 1 ]; then
    echo "::error::could not download the 4 GB ISO at a usable speed"
    exit 1
  fi
  ls -lh "$iso_path"

  # A truncated download would fail much later, inside Cobbler. Always fetch
  # SHA256SUMS from the official releases host before handing the ISO to
  # libvirt/Cobbler.
  SUMS="$(mktemp)"
  curl -fsSL --max-time 60 "$base/SHA256SUMS" -o "$SUMS"
  local expected actual size
  expected="$(awk -v iso="$iso_name" '{ f=$2; sub(/^\*/, "", f); if (f == iso) { print $1; exit } }' "$SUMS")"
  if [ -z "$expected" ]; then
    echo "::error::no SHA256 entry for $iso_name in $base/SHA256SUMS"
    exit 1
  fi
  actual="$(sha256sum "$iso_path" | awk '{print $1}')"
  if [ "$expected" != "$actual" ]; then
    echo "::error::SHA256 mismatch for $iso_name: expected $expected, got $actual"
    exit 1
  fi
  echo "✔ SHA256 verified: $iso_name"
  size=$(stat -c %s "$iso_path")
  test "$size" -gt 1000000000
}

download_cloud() {
  local img="$VM_STORAGE_DIR/ubuntu-24.04-server-cloudimg-amd64.img"
  if [ -s "$img" ]; then
    echo "Cloud image already present: $img"
    return 0
  fi

  mkdir -p "$(dirname "$img")"
  local cloud_base="https://cloud-images.ubuntu.com/noble/current"
  local cloud_name="noble-server-cloudimg-amd64.img"
  TMP_FILE="$img.tmp"

  # Canonical publishes the Noble image under this name; the old
  # `ubuntu-24.04-server-cloudimg-amd64.img` URL is a 404.
  curl -fL --retry 3 --retry-delay 5 -o "$TMP_FILE" \
    "$cloud_base/$cloud_name"
  SUMS="$(mktemp)"
  curl -fsSL --max-time 60 "$cloud_base/SHA256SUMS" -o "$SUMS"
  local expected actual
  expected="$(awk -v img="$cloud_name" '{ f=$2; sub(/^\*/, "", f); if (f == img) { print $1; exit } }' "$SUMS")"
  if [ -z "$expected" ]; then
    echo "::error::no SHA256 entry for $cloud_name in $cloud_base/SHA256SUMS"
    exit 1
  fi
  actual="$(sha256sum "$TMP_FILE" | awk '{print $1}')"
  if [ "$expected" != "$actual" ]; then
    echo "::error::SHA256 mismatch for $cloud_name: expected $expected, got $actual"
    exit 1
  fi
  echo "✔ SHA256 verified: $cloud_name"
  mv "$TMP_FILE" "$img"
  TMP_FILE=""
}

case "$MODE" in
  iso)   download_iso ;;
  cloud) download_cloud ;;
esac
