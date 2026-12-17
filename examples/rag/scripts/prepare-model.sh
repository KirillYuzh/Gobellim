#!/bin/sh
# Downloads multilingual-e5-small tokenizer and int8 ONNX model.
set -eu
dest="${1:-$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)/models/e5}"
base="${E5_BASE:-https://huggingface.co/intfloat/multilingual-e5-small/resolve/main}"
mkdir -p "$dest/onnx"
if [ ! -f "$dest/tokenizer.json" ]; then
	curl -fsSL "$base/tokenizer.json" -o "$dest/tokenizer.json"
fi
if [ ! -f "$dest/onnx/model_int8.onnx" ] && [ ! -f "$dest/onnx/model.onnx" ]; then
	curl -fsSL "$base/onnx/model_qint8_avx512_vnni.onnx" -o "$dest/onnx/model_int8.onnx"
fi
