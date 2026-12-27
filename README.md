# Sandbox Hub

Sandbox Hub runs an interactive shell or coding agent inside a Linux microVM. The host application selects a project, controls write access and owns the model credentials. A Linux guest sees the project at `/workspace` over FUSE and vsock. No host network interface is attached to the guest.

**Experimental.** Use a disposable project first. Read-only access prevents project writes. It still lets an agent send readable source to the configured model. With write access, edits and deletions affect the host immediately. Destroying a VM cannot undo them.

| Host | Launcher | Guest |
| --- | --- | --- |
| Linux x86_64 | Firecracker, jailer, KVM, systemd and cgroup v2 | Linux amd64 |
| macOS 13+ on Apple Silicon | Virtualization.framework and a signed `hub-vz` helper | Linux arm64 |

The Rust SDK, platform helpers, Go guest and offline image tools build independently of any application. Shell uses a PTY. OpenCode, Claude Code, Codex and Antigravity CLI (agy) support both PTY and Agent Client Protocol (ACP) streams when present in the signed image. Clients provide UI, authentication, session records and approval policy.

## Use the Rust SDK

Add the dependency with Cargo. Replace `COMMIT` with the full Git revision you reviewed.

```sh
cargo add --git https://github.com/vdailyapp/sandbox-hub.git --rev COMMIT sandbox-hub
```

After [installing the platform helper and signed image](#install), run the example from this checkout under your normal account.

```sh
cargo run --locked --example smoke
cargo run --locked --example smoke -- /absolute/path/to/disposable-project
```

The first command probes the signed catalog. The second boots a read-only shell, checks its PTY and removes the temporary disk after shutdown. See [the runnable example](examples/smoke.rs) and [the two-transport test](tests/session.rs).

1. Create a `Backend` with a stable, private state directory. Its canonical path identifies the disk namespace. Check `probe()` and pin the returned image ID. An older helper that only supports `PROBE` reports Shell and OpenCode.
2. Use `Project::open(workspace_root, private_data, global_data, relative_directory)`. The two private roots are excluded. Retain `identity()` and recheck it on resume. Hidden paths, links, special files, known credential names and project agent config are blocked. Root `node_modules` and `target` live in the guest. Review source files separately for embedded secrets.
3. Construct a `Launch` with a random 32-character lowercase hex disk ID, a nonzero generation, the pinned image, transport, access and model. Use `agent: "shell"` and `model: None` for offline use. Create a new `Session` per launch. Serialize operations per disk. Never recover a running session.
4. Await `Session::run` on a multi-thread Tokio runtime. The `Events::ready` hook receives a connected Unix stream for ACP. For Terminal, call `session.terminal(false)` for the writer or `terminal(true)` for a viewer. One writer and seven viewers can attach. Hand the stream off promptly so startup stays within 30 seconds.
5. Call `stop()` and await the run future through cleanup. Keep the slot reserved if `Outcome::unreaped` is true. Use `Backend::recover` after a crash, then resume with a higher generation or explicitly `destroy` the stopped disk after confirming with the user.

## Agent inputs

Model configuration is held by the **host**. Deserialize `model::Input` from a trusted local request with `endpoint`, `model`, `apiKey` and optional `allowPrivate`. Call `update(agent, previous)`. Use `model::view` for a redacted response. Serializing the returned `Config` includes the key, so keep it out of logs and use private storage. Replacing the endpoint or changing network scope requires a new credential. Allow private destinations only for reviewed gateways.

| Agent ID | HTTPS API base | Files to supply for the guest |
| --- | --- | --- |
| `opencode` | Chat Completions gateway ending in `/v1` | `opencode` (required base input) |
| `claude` | `https://api.anthropic.com/v1` | `claude`, `claude-agent-acp` |
| `codex` | `https://api.openai.com/v1` | `codex`, matching `bwrap`, bundled `codex-acp.mjs` |
| `agy` | `https://generativelanguage.googleapis.com/v1beta` | `agy` with ACP support |

The broker pins each request to the selected model and provider. The guest receives a loopback placeholder. Codex sees empty read-only masks for `.git`, `.agents`, `.aws` and `.codex` at the mount root. Other files are filtered by the host broker. The SDK's `test-support` feature exposes test fixtures. Enable it only in dev-dependencies.

## Build and releases

Run these checks from the repository root with current stable Rust, Go matching [guest/go.mod](guest/go.mod), Python 3.12+ and OpenSSL 3. The release test additionally needs Linux with e2fsprogs. It builds two ext4 images using inert test inputs, compares their manifests, verifies signatures and rejects altered kernel and service files.

```sh
cargo fmt --check
cargo clippy --locked --all-targets --all-features -- -D warnings
cargo test --locked --all-targets --all-features
python3 -B -m unittest discover -s images
# Linux only
(cd guest && go vet ./... && go test -race ./...)
(cd linux && go vet ./... && go test -race ./...)
# Optional with /dev/fuse and fusermount3
cargo test --locked mounted_project -- --ignored
```

Run `scripts/package.sh` on the matching host. The [build workflow](.github/workflows/build.yml) builds each platform on pull requests, pushes to main and manual runs. Pushing a stable version tag such as `v0.1.0` also publishes both archives and `SHA256SUMS` to [GitHub Releases](https://github.com/vdailyapp/sandbox-hub/releases) after the checks pass. CI compiles the macOS helper and applies an ad-hoc signature. Hardware boot and a deployment identity require separate verification.

The archives contain the helper, Linux guest binary, image scripts and notices. Supply an approved kernel, base filesystem, agent CLI, Firecracker and jailer separately. Never put model credentials in an image or release archive. A release checksum verifies the downloaded file against the published checksum. The image trust anchor must come from an independent channel.

## Prepare the image

Use a clean Linux builder matching the guest architecture. Set `INPUT` to a new absolute directory and `BUNDLE` to an unused absolute path. Use `BACKEND=firecracker` or `BACKEND=vz`. Copy the matching archive's `hub-guestd` to `$INPUT`. Run the image commands from the archive directory or the project root.

- Provide `kernel`, `kernel.config` and the Linux CLI files from the table. Use ELF vmlinux with VirtIO MMIO on x86_64, or arm64 Image with VirtIO PCI for VZ. The builder checks built-in drivers and architecture. Codex also requires user namespaces and seccomp. Use the matching Bubblewrap resource and the bundled JavaScript entry point of `@agentclientprotocol/codex-acp`.
- For Firecracker, add matching musl `firecracker` and `jailer` binaries. Record the exact versions with the lock command.
- Use Debian/Ubuntu glibc tools, BusyBox, Bash, tmux supporting -D and -N, Node 22, Git, ripgrep, tini, e2fsprogs, terminfo and C.utf8. Only run `prepare-base.sh` on trusted binaries. Review licenses and provenance of every input.

```bash
extra=()
for binary in claude claude-agent-acp codex bwrap agy; do
  if [[ -f "$INPUT/$binary" ]]; then extra+=("$INPUT/$binary"); fi
done
images/prepare-base.sh "$INPUT/opencode" "$INPUT/base.tar" "${extra[@]}"
if [[ $BACKEND == firecracker ]]; then
  images/build.py lock "$INPUT" firecracker "$IMAGE_VERSION" "$OPENCODE_VERSION" --firecracker "$FIRECRACKER_VERSION"
else
  images/build.py lock "$INPUT" vz "$IMAGE_VERSION" "$OPENCODE_VERSION"
fi
images/build.py build "$INPUT" "$BUNDLE"
images/build.py build "$INPUT" "$BUNDLE.repeat"
cmp "$BUNDLE/manifest.json" "$BUNDLE.repeat/manifest.json"
```

On Linux copy `hub-sandbox` and `hub-sandbox.service` from the archive into the bundle or run `linux/build.sh "$BUNDLE"` from source. For VZ move the arm64 bundle to a Mac. Build and sign with `macos/build.sh "$BUNDLE" "$SIGNING_IDENTITY"` from source or re-sign the archived helper with [its entitlement](macos/entitlements.plist) and your deployment identity. Verify the signature before signing the bundle.

### Missing FUSE support

The guest mounts its project before launching the agent. If the builder reports `guest needs CONFIG_FUSE_FS=y`, check the configuration that actually produced the kernel. A loadable module is insufficient for this image. For an x86_64 guest, start from a reviewed Linux source tree with a compatible Firecracker configuration saved as `.config`.

```sh
scripts/config -e FUSE_FS -e VIRTIO_MMIO_CMDLINE_DEVICES
make olddefconfig
make -j"$(nproc)" vmlinux
install -m 0644 vmlinux "$INPUT/kernel"
install -m 0644 .config "$INPUT/kernel.config"
```

Use a fresh input directory for an updated lock. Preserve the old image and input lock for existing disks.

## Install

Use an Ed25519 private signing key outside the project and an independently distributed public key in DER format. For a local evaluation only, generate a fresh pair in a private directory. Keep the same trust anchor on upgrades.

```sh
KEYS=$(mktemp -d "$HOME/.sandbox-keys.XXXXXXXX")
PRIVATE="$KEYS/signing.pem"
TRUSTED="$KEYS/trusted.der"
(umask 077 && "${OPENSSL:-openssl}" genpkey -algorithm ED25519 -out "$PRIVATE")
"${OPENSSL:-openssl}" pkey -in "$PRIVATE" -pubout -outform DER -out "$TRUSTED"
```

Run signing on a trusted build host. Verify and install on the target from a trusted copy of the scripts. Set `OPENSSL` to an absolute OpenSSL 3 executable on macOS.

```sh
python3 images/release.py sign "$BACKEND" "$BUNDLE" "$PRIVATE"
python3 images/release.py verify "$BACKEND" "$BUNDLE" "$TRUSTED"
sudo env OPENSSL="${OPENSSL:-/usr/bin/openssl}" python3 images/release.py install "$BACKEND" "$BUNDLE" "$TRUSTED"
```

macOS installs under `/Library/WorkspaceHubSandbox`. Private disks live in `~/Library/Application Support/WorkspaceHubSandbox`. These paths preserve the original ABI.

Linux requires KVM, systemd, cgroup v2 with cpu/memory/pids, clone3 with cgroup FD, and storage supporting fallocate and hardlinks. Create two dedicated non-login system accounts with distinct nonzero IDs, each UID equal to its GID. Set `HUB_UID`, `VM_UID_1` and `VM_UID_2` as numeric assignments in `/etc/hub-sandbox.conf`, one per line. The first is the normal account running the SDK client. All IDs must be distinct and may not be 65534. Stop all guests before upgrading.

```sh
sudo install -m 0644 /var/lib/hub-sandbox/hub-sandbox.service /etc/systemd/system/hub-sandbox.service
sudo systemctl daemon-reload
sudo systemctl enable hub-sandbox.service
sudo systemctl restart hub-sandbox.service
systemctl status hub-sandbox.service
```

Each VM uses 2 vCPUs, 2 GiB RAM and an 8 GiB private disk. The Linux service admits up to two VMs across clients for its configured UID. Preserve old images for disks that still refer to them. File operations are synchronous across the VM boundary and large trees of small files can be slow. Inotify cannot reliably report host-side changes inside the guest.

## License

[MIT](LICENSE) covers this project's code. Dependencies and external image inputs retain their respective licenses. See the generated `THIRD-PARTY.txt` in each runtime archive.
