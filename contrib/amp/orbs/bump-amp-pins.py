#!/usr/bin/python3
"""Point the Amp runtime and Desktop pins at the current official amd64 image."""
import argparse
import hashlib
import importlib.util
import io
import json
from pathlib import Path
import re
import tarfile
import urllib.request

REGISTRY = "https://us-central1-docker.pkg.dev/v2/amp-prod-0/amp-orb/amp-orb"
HERE = Path(__file__).resolve().parent
RUNTIME_INSTALLER = HERE / "install-runtime.py"
PREPARE_GUEST = HERE / "prepare-guest.sh"
INDEX_TYPES = "application/vnd.oci.image.index.v1+json,application/vnd.docker.distribution.manifest.list.v2+json"
MANIFEST_TYPES = "application/vnd.oci.image.manifest.v1+json,application/vnd.docker.distribution.manifest.v2+json"
# Each pinned layer is the one whose build step starts with this text.
LAYER_STEPS = {
    "runtime": "COPY ./rootfs / ",
    "desktop": "COPY /opt/amp-wayland /opt/amp-wayland ",
}
RUNTIME_PIN = re.compile(r'^(LAYER_SHA256 = ")([0-9a-f]{64})(")$', re.M)
DESKTOP_PIN = re.compile(r"^(desktop_sha=)([0-9a-f]{64})()$", re.M)
DESKTOP_MANIFEST = re.compile(r"^(# linux/amd64 manifest sha256:)([0-9a-f]{64})()$", re.M)


def find_layers(manifest, config):
    """Map each pinned layer name to its digest, using the image build history."""
    history = [step for step in config.get("history", []) if not step.get("empty_layer")]
    layers = manifest["layers"]
    if len(history) != len(layers):
        raise ValueError(f"image has {len(layers)} layers but {len(history)} build steps")
    found = {}
    for name, prefix in LAYER_STEPS.items():
        matches = [layer["digest"] for layer, step in zip(layers, history)
                   if step.get("created_by", "").startswith(prefix)]
        if len(matches) != 1:
            raise ValueError(f"expected one {name} layer ({prefix.strip()}), found {len(matches)}")
        found[name] = matches[0].removeprefix("sha256:")
    return found


def replace_pin(text, pattern, value):
    new, count = pattern.subn(lambda m: m.group(1) + value + m.group(3), text)
    if count != 1:
        raise ValueError(f"expected one pin matching {pattern.pattern}, found {count}")
    return new


def current_pin(text, pattern):
    return pattern.search(text).group(2)


def changed_assets(old_layer, new_layer, assets):
    """List the installed runtime files whose content differs between two layers."""
    def read(layer):
        with tarfile.open(fileobj=io.BytesIO(layer), mode="r:gz") as archive:
            contents = {}
            for name in assets:
                try:
                    contents[name] = archive.extractfile(archive.getmember(name)).read()
                except KeyError:
                    contents[name] = None
            return contents
    old, new = read(old_layer), read(new_layer)
    return sorted(name for name in assets if old[name] != new[name])


def fetch(path, accept="*/*"):
    request = urllib.request.Request(REGISTRY + path, headers={"Accept": accept})
    with urllib.request.urlopen(request, timeout=120) as response:
        return response.read()


def fetch_blob(digest):
    data = fetch(f"/blobs/sha256:{digest}")
    if hashlib.sha256(data).hexdigest() != digest:
        raise ValueError(f"blob {digest} failed its checksum")
    return data


def load_installer():
    spec = importlib.util.spec_from_file_location("install_runtime", RUNTIME_INSTALLER)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--tag", default="latest")
    parser.add_argument("--runtime-layer", type=Path, required=True,
                        help="where to save the new runtime layer for testing")
    parser.add_argument("--summary", type=Path, required=True,
                        help="where to write a Markdown summary of the change")
    args = parser.parse_args()

    index = json.loads(fetch(f"/manifests/{args.tag}", INDEX_TYPES))
    amd64 = [m["digest"] for m in index["manifests"]
             if m.get("platform", {}).get("os") == "linux" and m["platform"].get("architecture") == "amd64"]
    if len(amd64) != 1:
        raise ValueError(f"expected one linux/amd64 manifest under {args.tag}, found {len(amd64)}")
    manifest_digest = amd64[0].removeprefix("sha256:")
    manifest = json.loads(fetch(f"/manifests/sha256:{manifest_digest}", MANIFEST_TYPES))
    config = json.loads(fetch_blob(manifest["config"]["digest"].removeprefix("sha256:")))
    layers = find_layers(manifest, config)

    installer_text = RUNTIME_INSTALLER.read_text()
    prepare_text = PREPARE_GUEST.read_text()
    old_runtime = current_pin(installer_text, RUNTIME_PIN)
    old_desktop = current_pin(prepare_text, DESKTOP_PIN)

    new_runtime_layer = fetch_blob(layers["runtime"])
    args.runtime_layer.write_bytes(new_runtime_layer)
    fetch_blob(layers["desktop"])

    lines = [f"Source: `{REGISTRY.removeprefix('https://')}:{args.tag}`, linux/amd64 manifest `sha256:{manifest_digest}`.", ""]
    if layers["runtime"] != old_runtime:
        assets = sorted(load_installer().ASSETS)
        changed = changed_assets(fetch_blob(old_runtime), new_runtime_layer, assets)
        lines.append(f"- Runtime layer: `{old_runtime[:12]}` to `{layers['runtime'][:12]}`. "
                     + (f"Installed files that changed: {', '.join(f'`{n}`' for n in changed)}."
                        if changed else "No installed file changed; only files srv does not install differ."))
        installer_text = replace_pin(installer_text, RUNTIME_PIN, layers["runtime"])
    if layers["desktop"] != old_desktop:
        lines.append(f"- Desktop layer (`/opt/amp-wayland`): `{old_desktop[:12]}` to `{layers['desktop'][:12]}`.")
        prepare_text = replace_pin(prepare_text, DESKTOP_PIN, layers["desktop"])
        prepare_text = replace_pin(prepare_text, DESKTOP_MANIFEST, manifest_digest)

    RUNTIME_INSTALLER.write_text(installer_text)
    PREPARE_GUEST.write_text(prepare_text)
    args.summary.write_text("\n".join(lines) + "\n")
    print("\n".join(lines))


if __name__ == "__main__":
    main()
