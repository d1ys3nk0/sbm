#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
git ls-files app scripts/build-app.sh | while IFS= read -r file; do
  shasum -a 256 "$file"
done | shasum -a 256 | cut -d ' ' -f 1
