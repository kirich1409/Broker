"""Private SDK cache policy tests. No network or Android SDK required."""
import json
import os
from pathlib import Path
import sys
import tempfile
import time
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "providers"))
from android_images import DAY, Images, image_key
from android_emulator import catalog


class ImagePolicy(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.images = Images(self.root, self.root / "sdk", "arm64-v8a", "missing", 30, 16384)
        self.parts = ("android-35", "google_apis", "arm64-v8a")
        self.target = self.images.base / image_key(self.parts)
        self.images.index.write_text(json.dumps(["system-images/" + "/".join(self.parts),
                                                "system-images/../../bad/arm64-v8a",
                                                "system-images/android-35/google_apis/x86_64"]))

    def installed(self):
        sdk = self.images.sdk
        tool = sdk / "cmdline-tools/latest/bin/avdmanager"
        tool.parent.mkdir(parents=True)
        tool.touch()
        source = sdk.joinpath("system-images", *self.parts)
        source.mkdir(parents=True)
        (source / "package.xml").touch()
        (source / "system.img").write_bytes(b"image")
        return source

    def test_adopt_template_and_expiry(self):
        source = self.installed()
        avds = self.root / "profiles"
        avds.mkdir()
        (avds / "test.ini").write_text("path=" + str(avds))
        (avds / "config.ini").write_text("hw.device.name=pixel_7\nimage.sysdir.1=system-images/" +
                                         "/".join(self.parts) + "/\n")
        variant = (*self.parts, "avd:test", "on-demand")
        inode = (source / "system.img").stat().st_ino
        self.images.adopt([self.parts], {self.parts})
        self.assertFalse(source.exists())
        sdk = self.images.ensure(self.parts, 0)
        self.assertEqual(sdk.joinpath("system-images", *self.parts, "system.img").stat().st_ino, inode)
        def options():
            return catalog(self.images.sdk, avds, self.parts[2], self.images, self.images.space)
        self.assertEqual(options()[(*variant, "local")], "pixel_7")
        old = time.time() - 31 * DAY
        os.utime(sdk / ".broker-image", (old, old))
        self.images.collect({})
        self.assertFalse(sdk.exists())
        self.assertEqual(options()[variant], "pixel_7")
        self.assertIn((*self.parts, "new", "on-demand", "mobile"), options())

    def test_adopt_validates_entire_batch(self):
        source = self.installed()
        with self.assertRaises(ValueError):
            self.images.adopt([self.parts, ("android-33", *self.parts[1:])], {self.parts})
        self.assertTrue(source.exists())
        self.assertFalse(self.target.exists())
        (source / "link").symlink_to(self.root)
        with self.assertRaises(ValueError):
            self.images.adopt([self.parts], {self.parts})
        self.assertTrue(source.exists())

    def test_expired_active_and_unowned(self):
        self.target.mkdir()
        marker = self.target / ".broker-image"
        marker.write_text(json.dumps(self.parts))
        old = time.time() - 31 * DAY
        os.utime(marker, (old, old))
        other = self.images.base / image_key(("android-33", *self.parts[1:]))
        other.mkdir()
        link = self.images.base / image_key(("android-34", *self.parts[1:]))
        link.symlink_to(self.target)
        self.images.collect({"vm-0": {"variant": [*self.parts, "new", "on-demand"]}})
        self.assertTrue(marker.exists())
        self.images.collect({})
        self.assertFalse(self.target.exists())
        self.assertTrue(other.is_dir())
        self.assertTrue(link.is_symlink())

    def test_download_reserve_and_catalog(self):
        self.assertEqual(self.images.available(), {self.parts})
        self.assertEqual(list(self.images.variants({}, self.images.space - 1)), [])
        self.assertEqual(list(self.images.variants({}, self.images.space)),
                         [(*self.parts, "new", "on-demand")])
        self.assertEqual(list(self.images.variants({(*self.parts, "new"): None},
                                                   self.images.space)), [])
        with self.assertRaises(ValueError):
            self.images.ensure(self.parts, self.images.space - 1)
        self.assertFalse(self.target.exists())


if __name__ == "__main__":
    unittest.main()
