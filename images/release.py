#!/usr/bin/env python3
"""Sign, verify and explicitly install a local image and a separately signed runtime."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import shutil
import subprocess
import tempfile

OPENSSL = os.environ.get("OPENSSL", "openssl")
PLATFORMS = {
    "firecracker": ("Linux", "x86_64", Path("/var/lib/hub-sandbox"), ["hub-sandbox", "hub-sandbox.service"]),
    "vz": ("Darwin", "arm64", Path("/Library/WorkspaceHubSandbox"), ["hub-vz"]),
}


def sha(path):
    with path.open("rb") as f:
        h = hashlib.sha256()
        for buf in iter(lambda: f.read(1 << 20), b""):
            h.update(buf)
        return h.hexdigest()


def files(backend):
    base = ["kernel", "home.ext4", "rootfs.ext4"]
    return base + (["firecracker", "jailer"] if backend == "firecracker" else [])


def signed(backend):
    return ["manifest.json", *PLATFORMS[backend][3]]


def signature(name):
    return "manifest.sig" if name == "manifest.json" else name + ".sig"


def sign(src, key, backend):
    for name in signed(backend):
        subprocess.run([OPENSSL, "pkeyutl", "-sign", "-rawin", "-inkey", key,
                        "-in", src / name, "-out", src / signature(name)], check=True)


def verify(src, key, backend):
    # Only names in this executable can become paths on the host.
    for name in signed(backend):
        subprocess.run([OPENSSL, "pkeyutl", "-verify", "-rawin", "-pubin", "-keyform", "DER",
                        "-inkey", key, "-in", src / name, "-sigfile", src / signature(name)], check=True)
    data = src / "manifest.json"
    m = json.loads(data.read_text())
    if (m["abi"], m["guest"], m["backend"], m["arch"]) != (1, 1, backend, PLATFORMS[backend][1]):
        raise SystemExit("unsupported image")
    if m["files"] != {name: sha(src / name) for name in files(backend)}:
        raise SystemExit("incorrect digest")
    if (src / "home.ext4").stat().st_size != 128 << 20:
        raise SystemExit("incorrect disk seed")
    return sha(data)


def install(src, key, backend):
    system, arch, root, helpers = PLATFORMS[backend]
    if (platform.system(), platform.machine()) != (system, arch) or os.geteuid() != 0:
        raise SystemExit(f"install as administrator on {system} {arch}")
    mode = 0o700 if backend == "firecracker" else 0o755
    root.mkdir(mode=mode, exist_ok=True)
    if root.is_symlink() or root.stat().st_uid != 0 or root.stat().st_mode & 0o022:
        raise SystemExit("untrusted installation root")
    root.chmod(mode)
    images = root / "images"
    images.mkdir(mode=mode, exist_ok=True)
    # Verify after copying to prevent source replacement during installation.
    with tempfile.TemporaryDirectory(dir=root) as staging:
        tmp = Path(staging)
        bundle = tmp / "image"
        bundle.mkdir(mode=mode)
        for name in [*files(backend), *signed(backend), *map(signature, signed(backend))]:
            shutil.copyfile(src / name, bundle / name)
            executable = name in ["hub-sandbox", "hub-vz", "jailer", "firecracker"]
            (bundle / name).chmod(0o555 if executable else 0o444)
        trusted = root / "trusted.der"
        shutil.copyfile(key, tmp / "trusted.der")
        (tmp / "trusted.der").chmod(0o444)
        if trusted.exists() and trusted.read_bytes() != (tmp / "trusted.der").read_bytes():
            raise SystemExit("trust anchor changed")
        identity = verify(bundle, tmp / "trusted.der", backend)
        if backend == "vz":
            subprocess.run(["/usr/bin/codesign", "--verify", "--strict", bundle / "hub-vz"], check=True)
        for name in helpers:
            (bundle / name).rename(tmp / name)
            (bundle / signature(name)).rename(tmp / signature(name))
        target = images / identity
        if not target.exists():
            bundle.rename(target)
        elif any(sha(target / p.name) != sha(p) for p in bundle.iterdir()):
            raise SystemExit("installed image has changed")
        for name in ["trusted.der", *helpers, *map(signature, helpers)]:
            (tmp / name).replace(root / name)
        (tmp / "active").write_text(identity + "\n")
        (tmp / "active").chmod(0o444)
        (tmp / "active").replace(root / "active")
    return identity


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["sign", "verify", "install"])
    parser.add_argument("backend", choices=PLATFORMS)
    parser.add_argument("bundle", type=Path)
    parser.add_argument("key", type=Path, help="private signing key or independent trusted public DER")
    args = parser.parse_args()
    operations = {"sign": sign, "verify": verify, "install": install}
    result = operations[args.action](args.bundle, args.key, args.backend)
    if result:
        print(result)
