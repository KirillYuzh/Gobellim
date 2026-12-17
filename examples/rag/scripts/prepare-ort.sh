#!/bin/sh
# Downloads ONNX Runtime C headers and shared library for the current OS/arch.
set -eu
dest="${1:-$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)/third_party/onnxruntime}"
version="${ORT_VERSION:-1.31.0}"
case "$(uname -s)" in
Darwin) os=osx ;;
Linux) os=linux ;;
*)
	echo "unsupported OS: $(uname -s)" >&2
	exit 1
	;;
esac
case "$(uname -m)" in
x86_64 | amd64) arch=x64 ;;
arm64 | aarch64) arch=arm64 ;;
*)
	echo "unsupported arch: $(uname -m)" >&2
	exit 1
	;;
esac
if [ "$os" = linux ]; then
	case "$arch" in
	arm64) arch=aarch64 ;;
	esac
fi
name="onnxruntime-${os}-${arch}-${version}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
curl -fsSL "https://github.com/microsoft/onnxruntime/releases/download/v${version}/${name}.tgz" -o "$tmp/ort.tgz"
tar -xzf "$tmp/ort.tgz" -C "$tmp"
rm -rf "$dest"
mkdir -p "$dest"
cp -a "$tmp/$name/include" "$tmp/$name/lib" "$dest/"
