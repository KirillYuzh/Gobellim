#!/bin/sh
# Downloads the Rust Reference docs linked from src/SUMMARY.md.
set -eu
dest="${1:-$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)/data/rust-reference}"
base="${RUST_REF_BASE:-https://raw.githubusercontent.com/rust-lang/reference/master/src}"
mkdir -p "$dest/src"
curl -fsSL "$base/SUMMARY.md" -o "$dest/src/SUMMARY.md"
sed -n 's/.*](\([^)]*\.md\)).*/\1/p' "$dest/src/SUMMARY.md" | sort -u | while IFS= read -r rel; do
	mkdir -p "$dest/src/$(dirname "$rel")"
	curl -fsSL "$base/$rel" -o "$dest/src/$rel"
done
