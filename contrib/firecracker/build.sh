#!/usr/bin/env bash
set -euo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.."
revision=$(<contrib/firecracker/revision)
arch=$(uname -m)
case "$arch" in
	x86_64|aarch64) ;;
	*) echo "unsupported Firecracker architecture: $arch" >&2; exit 1 ;;
esac
target="${arch}-unknown-linux-musl"
out="$PWD/build/firecracker/${revision}-${arch}"
src=$(mktemp -d)
trap 'rm -rf -- "$src"' EXIT

git -C "$src" init -q
git -C "$src" fetch --depth=1 https://github.com/firecracker-microvm/firecracker.git "$revision"
git -C "$src" checkout -q --detach FETCH_HEAD
[[ $(git -C "$src" rev-parse HEAD) == "$revision" ]]
(
	cd "$src"
	cargo build --locked --release --target "$target" --target-dir target -p firecracker -p jailer
)
mkdir -p "$out"
for binary in firecracker jailer; do
	install -m 0755 "$src/target/$target/release/$binary" "$out/$binary"
done
cp "$src/LICENSE" "$src/NOTICE" "$out/"
(cd "$out" && sha256sum firecracker jailer > SHA256SUMS)
echo "Built Firecracker and jailer in $out"
