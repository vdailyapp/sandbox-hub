"""Exercise the offline release tools with inert files and a throwaway trust root."""
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
from tempfile import TemporaryDirectory
from unittest import TestCase, skipUnless

import build
import release


@skipUnless(sys.platform == "linux" and all(shutil.which(t) for t in
            ["mke2fs", "e2fsck", "debugfs", "openssl"]), "Linux image tools required")
class ReleaseTests(TestCase):
    def test_repeatable_build_and_tamper_detection(self):
        with TemporaryDirectory() as tmp:
            src = Path(tmp)
            base = src / "base"
            for name in ["bin/sh", "bin/bash", "usr/bin/node", "usr/bin/tmux", "usr/bin/rg",
                         "usr/bin/resize2fs", "usr/bin/tini"]:
                path = base / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.touch(mode=0o755)
            for name in ["sbin", "usr/local/bin"]:
                (base / name).mkdir(parents=True)
            with tarfile.open(src / "base.tar", "w") as archive:
                archive.add(base, arcname=".")
            for name in ["hub-guestd", "opencode"]:
                (src / name).write_bytes(b"\x7fELF\x02\x01" + bytes(12) + b"\x3e\x00")
            for name in ["kernel", "firecracker", "jailer"]:
                (src / name).write_text("placeholder")
            config = ["VIRTIO_BLK", "VIRTIO_VSOCKETS", "EXT4_FS", "FUSE_FS", "DEVTMPFS",
                      "UNIX98_PTYS", "TMPFS", "INET", "VIRTIO_MMIO"]
            (src / "kernel.config").write_text("".join(f"CONFIG_{key}=y\n" for key in config))
            cli = [sys.executable, "-B", build.__file__]
            subprocess.run([*cli, "lock", src, "firecracker", "1", "1", "--firecracker", "1"], check=True)
            bundle = src / "bundle"
            repeat = src / "repeat"
            for path in [bundle, repeat]:
                subprocess.run([*cli, "build", src, path], check=True)
            self.assertEqual((bundle / "manifest.json").read_bytes(), (repeat / "manifest.json").read_bytes())
            for name in ["hub-sandbox", "hub-sandbox.service"]:
                (bundle / name).write_text("fixture")
            pem, der = src / "signing.pem", src / "trusted.der"
            subprocess.run(["openssl", "genpkey", "-algorithm", "ED25519", "-out", pem], check=True)
            subprocess.run(["openssl", "pkey", "-in", pem, "-pubout", "-outform", "DER", "-out", der], check=True)
            release.sign(bundle, pem, "firecracker")
            self.assertEqual(release.verify(bundle, der, "firecracker"), build.digest(bundle / "manifest.json"))
            (bundle / "kernel").write_bytes(b"changed")
            with self.assertRaisesRegex(SystemExit, "incorrect digest"):
                release.verify(bundle, der, "firecracker")
            (bundle / "kernel").write_bytes(b"placeholder")
            (bundle / "hub-sandbox.service").write_bytes(b"changed")
            with self.assertRaises(subprocess.CalledProcessError):
                release.verify(bundle, der, "firecracker")
