#!/bin/sh
# Prepares all local assets for examples/rag (docs, e5 model, ONNX Runtime).
set -eu
root="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
sh "$root/scripts/prepare-docs.sh" "$root/data/rust-reference"
sh "$root/scripts/prepare-model.sh" "$root/models/e5"
sh "$root/scripts/prepare-ort.sh" "$root/third_party/onnxruntime"
