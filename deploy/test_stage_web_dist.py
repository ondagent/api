import hashlib
import io
import tarfile
import tempfile
import unittest
from pathlib import Path

from stage_web_dist import stage


class StageWebDistTest(unittest.TestCase):
    def test_verified_bundle_and_rejected_entries(self):
        for kind, name in [
            (None, None),
            (tarfile.REGTYPE, "../outside"),
            (tarfile.REGTYPE, "/dist/outside"),
            (tarfile.REGTYPE, "dist/../outside"),
            (tarfile.REGTYPE, "dist/assets/app.js"),
            (tarfile.SYMTYPE, "dist/link"),
            (tarfile.LNKTYPE, "dist/link"),
        ]:
            with self.subTest(kind=kind, name=name), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                archive = root / "onda-web-dist.tar.gz"
                with tarfile.open(archive, "w:gz") as tar:
                    for path in ("dist/index.html", "dist/assets/app.js"):
                        entry = tarfile.TarInfo(path)
                        entry.size = 2
                        tar.addfile(entry, io.BytesIO(b"ok"))
                    if name:
                        entry = tarfile.TarInfo(name)
                        entry.type = kind
                        entry.linkname = "../outside"
                        tar.addfile(entry)
                digest = hashlib.sha256(archive.read_bytes()).hexdigest()
                with self.assertRaisesRegex(ValueError, "SHA-256"):
                    stage(archive, "0" * 64, root / "bad-digest")
                self.assertFalse((root / "bad-digest").exists())
                if name:
                    with self.assertRaisesRegex(ValueError, "invalid Web tar entry"):
                        stage(archive, digest, root / "web-dist")
                    self.assertFalse((root / "outside").exists())
                else:
                    stage(archive, digest, root / "web-dist")
                    self.assertEqual((root / "web-dist/assets/app.js").read_bytes(), b"ok")
