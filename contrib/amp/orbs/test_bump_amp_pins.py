import importlib.util
import io
from pathlib import Path
import tarfile
import unittest

spec = importlib.util.spec_from_file_location("bump", Path(__file__).with_name("bump-amp-pins.py"))
bump = importlib.util.module_from_spec(spec)
spec.loader.exec_module(bump)

RUNTIME = "a" * 64
DESKTOP = "b" * 64


def image(steps):
    layers = [{"digest": f"sha256:{digest}"} for digest, _ in steps]
    history = [{"created_by": "ENV PATH=/x", "empty_layer": True}]
    history += [{"created_by": command} for _, command in steps]
    return {"layers": layers}, {"history": history}


def layer(files):
    data = io.BytesIO()
    with tarfile.open(fileobj=data, mode="w:gz") as archive:
        for name, content in files.items():
            info = tarfile.TarInfo(name)
            info.size = len(content)
            archive.addfile(info, io.BytesIO(content))
    return data.getvalue()


class FindLayersTests(unittest.TestCase):
    def test_finds_layers_by_build_step_not_position(self):
        manifest, config = image([
            ("1" * 64, "RUN apt-get install"),
            (DESKTOP, "COPY /opt/amp-wayland /opt/amp-wayland # buildkit"),
            (RUNTIME, "COPY ./rootfs / # buildkit"),
        ])
        self.assertEqual(bump.find_layers(manifest, config), {"runtime": RUNTIME, "desktop": DESKTOP})

    def test_rejects_a_missing_or_repeated_layer(self):
        missing = image([(DESKTOP, "COPY /opt/amp-wayland /opt/amp-wayland # buildkit")])
        repeated = image([
            (DESKTOP, "COPY /opt/amp-wayland /opt/amp-wayland # buildkit"),
            (RUNTIME, "COPY ./rootfs / # buildkit"),
            ("2" * 64, "COPY ./rootfs / # buildkit"),
        ])
        for manifest, config in (missing, repeated):
            with self.assertRaisesRegex(ValueError, "expected one runtime layer"):
                bump.find_layers(manifest, config)

    def test_rejects_history_that_does_not_match_the_layers(self):
        manifest, config = image([(RUNTIME, "COPY ./rootfs / # buildkit")])
        manifest["layers"].append({"digest": "sha256:" + DESKTOP})
        with self.assertRaisesRegex(ValueError, "2 layers but 1 build steps"):
            bump.find_layers(manifest, config)


class PinTests(unittest.TestCase):
    def test_rewrites_the_real_pins(self):
        installer = bump.RUNTIME_INSTALLER.read_text()
        prepare = bump.PREPARE_GUEST.read_text()
        installer = bump.replace_pin(installer, bump.RUNTIME_PIN, RUNTIME)
        prepare = bump.replace_pin(prepare, bump.DESKTOP_PIN, DESKTOP)
        prepare = bump.replace_pin(prepare, bump.DESKTOP_MANIFEST, "c" * 64)
        self.assertEqual(bump.current_pin(installer, bump.RUNTIME_PIN), RUNTIME)
        self.assertEqual(bump.current_pin(prepare, bump.DESKTOP_PIN), DESKTOP)
        self.assertIn(f"sha256:{'c' * 64}\n", prepare)

    def test_refuses_text_without_exactly_one_pin(self):
        with self.assertRaisesRegex(ValueError, "expected one pin"):
            bump.replace_pin("no pin here", bump.DESKTOP_PIN, DESKTOP)


class ChangedAssetsTests(unittest.TestCase):
    def test_reports_only_installed_files_that_differ(self):
        old = layer({"usr/local/bin/a": b"one", "usr/local/bin/b": b"same", "etc/other": b"x"})
        new = layer({"usr/local/bin/a": b"two", "usr/local/bin/b": b"same", "etc/other": b"y"})
        self.assertEqual(bump.changed_assets(old, new, ["usr/local/bin/a", "usr/local/bin/b"]), ["usr/local/bin/a"])

    def test_reports_an_installed_file_the_new_layer_dropped(self):
        old = layer({"usr/local/bin/a": b"one"})
        new = layer({})
        self.assertEqual(bump.changed_assets(old, new, ["usr/local/bin/a"]), ["usr/local/bin/a"])


if __name__ == "__main__":
    unittest.main()
