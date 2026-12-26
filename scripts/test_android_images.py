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
