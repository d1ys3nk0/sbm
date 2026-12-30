#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
read -r tag checksum inputs < notifier.lock
case "$tag" in notifier-v[0-9]*) ;; *) echo 'Invalid notifier tag' >&2; exit 1 ;; esac
if [ "$(sh scripts/notifier-inputs.sh)" != "$inputs" ]; then
  echo 'Notifier inputs changed; build and pin a new helper release' >&2
  exit 1
fi
tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
curl --fail --location --silent --show-error \
  "https://github.com/d1ys3nk0/sbm/releases/download/$tag/notifier.zip" -o "$tmp"
printf '%s  %s\n' "$checksum" "$tmp" | shasum -a 256 -c -
test -s "$tmp"
cp "$tmp" internal/desktopnotify/assets/notifier.zip
