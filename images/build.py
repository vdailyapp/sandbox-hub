#!/usr/bin/env python3
"""Build offline from a reviewed, per-architecture inputs.lock. Never mount images."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile

HERE = Path(__file__).resolve().parent
EPOCH = "1700000000"
PLATFORMS = {"firecracker": "x86_64", "vz": "arm64"}
AGENTS = (("claude", "claude-agent-acp"), ("codex", "codex-acp.mjs", "bwrap"), ("agy",))


def programs(src):
    names = ["opencode"]
    for group in AGENTS:
        found = [name for name in group if (src / name).is_file()]
        if found and len(found) != len(group):
            raise SystemExit(f"install the complete agent bundle: {' + '.join(group)}")
        names.extend(found)
    return names


def digest(path):
    with open(path, "rb") as src:
        result = hashlib.sha256()
        for block in iter(lambda: src.read(1 << 20), b""):
            result.update(block)
        return result.hexdigest()


def encode(data):
    return json.dumps(data, sort_keys=True, separators=(",", ":")) + "\n"


def inputs(src, backend):
    files = {"hub-init": HERE / "hub-init", "base": src / "base.tar",
             "mke2fs.conf": Path("/etc/mke2fs.conf"), "mke2fs": Path(shutil.which("mke2fs")),
             "debugfs": Path(shutil.which("debugfs"))}
    names = ["kernel", "kernel.config", "hub-guestd", *programs(src)]
    if backend == "firecracker":
        names.extend(["firecracker", "jailer"])
    files.update({name: src / name for name in names})
    return {name: digest(path) for name, path in files.items()}


def check_config(src, backend):
    required = ["VIRTIO_BLK", "VIRTIO_VSOCKETS", "EXT4_FS", "FUSE_FS", "DEVTMPFS",
                "UNIX98_PTYS", "TMPFS", "INET", "VIRTIO_MMIO" if backend == "firecracker" else "VIRTIO_PCI"]
    if "codex" in programs(src):
        required.extend(["USER_NS", "PID_NS", "NET_NS", "IPC_NS", "UTS_NS", "SECCOMP_FILTER"])
    config = set((src / "kernel.config").read_text().splitlines())
    for name in required:
        if f"CONFIG_{name}=y" not in config:
            raise SystemExit(f"guest needs CONFIG_{name}=y")
    expected = 62 if backend == "firecracker" else 183  # EM_X86_64 or EM_AARCH64
    for name in [*programs(src), "hub-guestd"]:
        with open(src / name, "rb") as exe:
            if name == "codex-acp.mjs":
                if exe.readline(64).rstrip() != b"#!/usr/bin/env node":
                    raise SystemExit("expected the bundled Node codex-acp entry point")
                continue
            header = exe.read(20)
        if not header.startswith(b"\x7fELF\x02\x01") or int.from_bytes(header[18:], "little") != expected:
            raise SystemExit(f"wrong ELF architecture for {name}")


def normalize(image):
    # mke2fs -d takes uid/gid and ctime from the staging filesystem.
    # Normalize by inode, never by interpolating a path into a debugfs command.
    directories = [2]
    seen = {2}
    changes = []
    while directories:
        inode = directories.pop()
        listing = subprocess.check_output(["debugfs", "-R", f"ls -p <{inode}>", image],
                                          stderr=subprocess.DEVNULL, text=True)
        for line in listing.splitlines():
            if not line:
                continue
            _, number, mode, *_ = line.split("/")
            number = int(number)
            if not number or number in seen:
                continue
            seen.add(number)
            if mode.startswith("04"):
                directories.append(number)
            for field in ["atime", "mtime", "ctime", "uid", "gid"]:
                value = "0" if field in ("uid", "gid") else "@" + EPOCH
                changes.append(f"set_inode_field <{number}> {field} {value}\n")
    proc = subprocess.run(["debugfs", "-w", "-f", "-", image], input="".join(changes),
                          stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True, check=True)
    if len(proc.stderr.splitlines()) > 1:
        raise SystemExit(proc.stderr)


def disk(image, source=None):
    root = source is not None
    uuid = "961c4e00-93c0-4fe8-8ce9-dd278796d0b" + ("1" if root else "2")
    params = ["mke2fs", "-t", "ext4", "-F", "-q", "-U", uuid, "-m", "0", "-b", "4096",
              "-E", "root_owner=0:0,lazy_itable_init=0,lazy_journal_init=0,"
                    "hash_seed=339fff00-82a1-402a-9613-8a7c56430513"]
    if root:
        params += ["-O", "^has_journal", "-d", source]
    size = 128
    if root:
        used = sum(p.stat().st_size for p in source.rglob("*") if not p.is_symlink() and p.is_file())
        size = max(768, ((used >> 20) // 256 + 2) * 256)
    subprocess.run([*params, image, f"{size}M"], check=True)
    if root:
        normalize(image)
    subprocess.run(["e2fsck", "-fn", image], check=True, stdout=subprocess.DEVNULL)


def assemble(src, out):
    lock = json.loads((src / "inputs.lock").read_text())
    backend = lock["backend"]
    if lock["arch"] != PLATFORMS[backend] or inputs(src, backend) != lock["inputs"]:
        raise SystemExit("inputs.lock mismatch")
    check_config(src, backend)
    out.mkdir()
    with tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp)
        with tarfile.open(src / "base.tar") as archive:
            archive.extractall(root, filter="data")
        root.chmod(0o755)
        targets = [(src / "hub-guestd", "sbin/hub-guestd"), (HERE / "hub-init", "sbin/hub-init")]
        targets.extend((src / name, "usr/local/bin/" + name) for name in programs(src))
        for name, dest in targets:
            target = root / dest
            if target.exists() or target.is_symlink() or not target.parent.resolve().is_relative_to(root):
                raise SystemExit(f"invalid staging path {dest}")
            shutil.copyfile(name, target)
            target.chmod(0o755)
        for name in ["bin/sh", "bin/bash", "usr/bin/node", "usr/bin/tmux", "usr/bin/rg",
                     "usr/bin/resize2fs", "usr/bin/tini", "sbin/hub-init"]:
            if not os.access(root / name, os.X_OK):
                raise SystemExit(f"missing guest program {name}")
        disk(out / "rootfs.ext4", root)
        disk(out / "home.ext4")
    for name in (["kernel", "firecracker", "jailer"] if backend == "firecracker" else ["kernel"]):
        shutil.copyfile(src / name, out / name)
    lock["files"] = {p.name: digest(p) for p in out.iterdir()}
    manifest = out / "manifest.json"
    manifest.write_text(encode(lock))
    print(digest(manifest))


def main():
    os.umask(0o022)
    os.environ.update(E2FSPROGS_FAKE_TIME=EPOCH, LC_ALL="C", TZ="UTC", MKE2FS_CONFIG="/etc/mke2fs.conf")
    cli = argparse.ArgumentParser(description=__doc__)
    sub = cli.add_subparsers(dest="command", required=True)
    pin = sub.add_parser("lock")
    pin.add_argument("src", type=Path)
    pin.add_argument("backend", choices=PLATFORMS)
    pin.add_argument("version")
    pin.add_argument("opencode")
    pin.add_argument("--firecracker", help="musl release version without v")
    build = sub.add_parser("build")
    build.add_argument("src", type=Path)
    build.add_argument("out", type=Path)
    args = cli.parse_args()
    if args.command == "lock":
        if bool(args.firecracker) != (args.backend == "firecracker"):
            cli.error("pass --firecracker only for Linux")
        check_config(args.src, args.backend)
        lock = dict(backend=args.backend, arch=PLATFORMS[args.backend], abi=1, guest=1,
                    version=args.version, opencode=args.opencode, firecracker=args.firecracker or "",
                    inputs=inputs(args.src, args.backend))
        with open(args.src / "inputs.lock", "x") as f:
            f.write(encode(lock))
    else:
        assemble(args.src, args.out)


if __name__ == "__main__":
    main()
