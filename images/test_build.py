"""Check the release inputs without an installed hypervisor or vendor binaries."""
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import TestCase

import build


class AgentBundleTests(TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.src = Path(scratch.name)

    def test_agents_need_complete_bundles(self):
        self.assertEqual(build.programs(self.src), ["opencode"])
        (self.src / "agy").touch()
        self.assertIn("agy", build.programs(self.src))
        for name in ["claude-agent-acp", "codex", "codex-acp.mjs"]:
            (self.src / name).touch()
            with self.assertRaisesRegex(SystemExit, "complete agent bundle"):
                build.programs(self.src)
            if name == "claude-agent-acp":
                (self.src / "claude").touch()
        (self.src / "bwrap").touch()
        self.assertEqual(set(build.programs(self.src)),
                         {"opencode", "agy", "claude", "claude-agent-acp", "codex", "codex-acp.mjs", "bwrap"})

    def test_codex_kernel_and_executables_for_both_backends(self):
        common = ["VIRTIO_BLK", "VIRTIO_VSOCKETS", "EXT4_FS", "FUSE_FS", "DEVTMPFS",
                  "UNIX98_PTYS", "TMPFS", "INET", "USER_NS", "PID_NS", "NET_NS",
                  "IPC_NS", "UTS_NS", "SECCOMP_FILTER"]
        for backend, machine, transport in [("firecracker", 62, "VIRTIO_MMIO"), ("vz", 183, "VIRTIO_PCI")]:
            with self.subTest(backend=backend):
                config = self.src / "kernel.config"
                config.write_text("".join(f"CONFIG_{key}=y\n" for key in [*common, transport]))
                elf = b"\x7fELF\x02\x01" + bytes(12) + machine.to_bytes(2, "little")
                for name in ["hub-guestd", "opencode", "codex", "bwrap"]:
                    (self.src / name).write_bytes(elf)
                adapter = self.src / "codex-acp.mjs"
                adapter.write_text("#!/usr/bin/env node\n// test bundle\n")
                build.check_config(self.src, backend)
                (self.src / "bwrap").write_bytes(b"#!/bin/sh\n")
                with self.assertRaisesRegex(SystemExit, "wrong ELF architecture for bwrap"):
                    build.check_config(self.src, backend)
                (self.src / "bwrap").write_bytes(elf)
                adapter.write_bytes(elf)
                with self.assertRaisesRegex(SystemExit, "bundled Node"):
                    build.check_config(self.src, backend)
                config.write_text(config.read_text().replace("CONFIG_USER_NS=y", ""))
                with self.assertRaisesRegex(SystemExit, "CONFIG_USER_NS"):
                    build.check_config(self.src, backend)
