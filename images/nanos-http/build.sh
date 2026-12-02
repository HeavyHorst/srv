#!/usr/bin/env bash
set -euo pipefail

if [[ $# -lt 1 || $# -gt 4 || $(uname -sm) != 'Linux x86_64' ]]; then
	echo "Usage on x86_64 Linux: $0 NEW_OUTPUT_DIRECTORY [STATIC_LINUX_AMD64_BINARY [OPS_CONFIG [DATA_BYTES]]]" >&2
	exit 2
fi

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
output=$1
nanos_version=0.1.56
ops_version=0.1.47
if [[ -e "$output" || -L "$output" ]]; then
	echo "Output path already exists: $output" >&2
	exit 2
fi

# Use an isolated OPS home so neither the stock kernel nor an existing app
# image in the operator's cache is modified. Stage beside the output directory.
work=$(mktemp -d -- "$(dirname -- "$output")/.nanos-http.XXXXXX")
trap 'rm -rf -- "$work"' EXIT
mkdir -- "$work/home" "$work/image"
ops_home=$(realpath -- "$work/home")
version=$(HOME="$ops_home" ops version)
if [[ ${version%%$'\n'*} != "Ops version: $ops_version" ]]; then
	printf 'Expected OPS %s, got: %s\n' "$ops_version" "$version" >&2
	exit 2
fi
if [[ $# -ge 2 ]]; then
	install -m 0700 -- "$2" "$work/nanos-http"
else
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$work/nanos-http" "$script_dir/main.go"
fi
if [[ $# -ge 3 ]]; then
	config=$(realpath -- "$3")
	program=$(realpath -- "$work/nanos-http")
	# OPS 0.1.47 resolves image files from the build's working directory.
	(cd -- "$(dirname -- "$config")" && HOME="$ops_home" ops build --nanos-version "$nanos_version" --config "$config" "$program")
else
	HOME="$ops_home" ops build --nanos-version "$nanos_version" "$work/nanos-http"
fi

if [[ $# == 4 ]]; then
	[[ $4 =~ ^[0-9]+$ ]] || { echo 'invalid data volume size' >&2; exit 2; }
	HOME="$ops_home" ops volume create srvdata --nanos-version "$nanos_version" --size "$4"
	volumes=("$ops_home"/.ops/volumes/srvdata:*.raw)
	[[ ${#volumes[@]} == 1 && -s ${volumes[0]} ]]
	mv -- "${volumes[0]}" "$work/image/data.img"
fi

# Firecracker 1.17 chooses PVH when it sees Xen's physical entry note, but
# the stock Nanos 0.1.56 kernel crashed in that mode. Hide only the standalone
# Xen note segment (PT_NOTE -> PT_NULL) to select Firecracker's Linux boot path.
python3 - "$work/home/.ops/$nanos_version/kernel.img" "$work/image/kernel.img" <<'PY'
import struct
import sys
from pathlib import Path

kernel = bytearray(Path(sys.argv[1]).read_bytes())
if (len(kernel) < 64 or kernel[:7] != b"\x7fELF\x02\x01\x01"
        or struct.unpack_from("<H", kernel, 18)[0] != 62):
    sys.exit("expected a little-endian x86_64 ELF kernel")

phoff, = struct.unpack_from("<Q", kernel, 32)
phsize, phnum = struct.unpack_from("<HH", kernel, 54)
if phsize != 56 or phoff < 64 or phoff + phsize * phnum > len(kernel):
    sys.exit("unexpected ELF program header table")

xen_entry_note = struct.pack("<III4s", 4, 4, 18, b"Xen\0")
matches = []
for header in range(phoff, phoff + phsize * phnum, phsize):
    kind, _, offset, _, _, size, _, _ = struct.unpack_from("<IIQQQQQQ", kernel, header)
    if (kind == 4 and size == 20 and offset + size <= len(kernel)
            and kernel[offset:offset + 16] == xen_entry_note):
        matches.append(header)
if len(matches) != 1:
    sys.exit("expected exactly one standalone Xen PVH entry note; recheck the Nanos boot workaround")

struct.pack_into("<I", kernel, matches[0], 0)
Path(sys.argv[2]).write_bytes(kernel)
PY

disk="$work/home/.ops/images/nanos-http"
test -s "$disk"
mv -- "$disk" "$work/image/rootfs.img"
mv -T -- "$work/image" "$output"
printf 'Built %s/kernel.img and %s/rootfs.img\n' "$output" "$output"
