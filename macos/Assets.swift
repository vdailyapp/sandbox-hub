import CryptoKit
import Foundation

enum Failure: String, Error {
    case image, missing, disk, busy, config, entitlement, unsupported
}

func hex(_ text: String, _ length: Int) -> Bool {
    text.utf8.count == length && text.utf8.allSatisfy { (48...57).contains($0) || (97...102).contains($0) }
}

private func digest(_ data: Data) -> String {
    SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
}

private struct Manifest: Decodable {
    let abi, guest: Int
    let arch, backend, version: String
    let files, inputs: [String: String]
}

// Installed once by the administrator. No URL or asset path comes from the Hub.
struct Image {
    static let root = URL(fileURLWithPath: "/Library/WorkspaceHubSandbox")
    let id: String
    let agents: [String]
    let dir: URL

    init(_ requested: String? = nil) throws {
        let base = Self.root
        let name = try requested ?? String(contentsOf: base.appendingPathComponent("active"),
                                            encoding: .utf8).trimmingCharacters(in: .whitespacesAndNewlines)
        guard hex(name, 64) else { throw Failure.image }
        let path = base.appendingPathComponent("images/\(name)")
        let data = try Data(contentsOf: path.appendingPathComponent("manifest.json"))
        let signature = try Data(contentsOf: path.appendingPathComponent("manifest.sig"))
        let der = try Data(contentsOf: base.appendingPathComponent("trusted.der"))
        let prefix: [UInt8] = [0x30,0x2a,0x30,0x05,0x06,0x03,0x2b,0x65,0x70,0x03,0x21,0]
        guard der.count == 44, der.starts(with: prefix) else { throw Failure.image }
        let key = try Curve25519.Signing.PublicKey(rawRepresentation: der.suffix(32))
        guard key.isValidSignature(signature, for: data), digest(data) == name else { throw Failure.image }
        let m = try JSONDecoder().decode(Manifest.self, from: data)
        guard m.abi == 1, m.guest == 1, m.backend == "vz", m.arch == "arm64", !m.version.isEmpty else {
            throw Failure.image
        }
        for input in ["opencode", "hub-guestd", "base", "kernel.config", "hub-init"] {
            guard hex(m.inputs[input] ?? "", 64) else { throw Failure.image }
        }
        for file in ["kernel", "rootfs.ext4", "home.ext4"] {
            let url = path.appendingPathComponent(file)
            let bytes = try Data(contentsOf: url, options: .alwaysMapped)
            guard digest(bytes) == m.files[file] else { throw Failure.image }
        }
        id = name
        dir = path
        let bundles = [["opencode"], ["claude", "claude-agent-acp"], ["codex", "codex-acp.mjs", "bwrap"], ["agy"]]
        agents = bundles.filter { bundle in
            bundle.allSatisfy { hex(m.inputs[$0] ?? "", 64) }
        }.map { $0[0] }
    }
}

// An open, exclusively locked directory identifies a live helper. Recover
// and destroy must acquire that same lock, even after a Hub restart.
final class Disk {
    let dir: URL
    let lock: Int32
    var file: URL { dir.appendingPathComponent("home.ext4") }

    init(_ workspace: String, _ id: String) throws {
        let fm = FileManager.default
        let base = fm.homeDirectoryForCurrentUser.appendingPathComponent("Library/Application Support")
        var path = base
        for component in ["WorkspaceHubSandbox", workspace, id] {
            path.appendPathComponent(component)
            guard mkdir(path.path, 0o700) == 0 || errno == EEXIST else { throw Failure.disk }
            var info = stat()
            guard lstat(path.path, &info) == 0, info.st_uid == getuid(), info.st_mode & S_IFMT == S_IFDIR,
                  info.st_mode & 0o077 == 0 else { throw Failure.disk }
        }
        let fd = open(path.path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW)
        guard fd >= 0 else { throw Failure.disk }
        guard flock(fd, LOCK_EX | LOCK_NB) == 0 else {
            close(fd)
            throw Failure.busy
        }
        dir = path
        lock = fd
    }

    deinit { close(lock) }

    func prepare(_ image: Image, first: Bool) throws {
        let size: Int64 = 8 << 30
        if first {
            var fs = statfs()
            guard statfs(dir.path, &fs) == 0, UInt64(fs.f_bsize) * fs.f_bavail > UInt64(size + (1 << 30)) else {
                throw Failure.disk
            }
            let tmp = dir.appendingPathComponent("home.new")
            let fd = openat(lock, "home.new", O_RDWR | O_CREAT | O_EXCL | O_NOFOLLOW, 0o600)
            guard fd >= 0 else { throw Failure.disk }
            defer { close(fd); unlinkat(lock, "home.new", 0) }
            let seed = try Data(contentsOf: image.dir.appendingPathComponent("home.ext4"), options: .alwaysMapped)
            guard seed.count == 128 << 20 else { throw Failure.disk }
            let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: false)
            try handle.write(contentsOf: seed)
            try handle.truncate(atOffset: UInt64(size))
            try handle.synchronize()
            guard link(tmp.path, file.path) == 0 else { throw Failure.disk }
        }
        var s = stat()
        guard lstat(file.path, &s) == 0, s.st_mode & S_IFMT == S_IFREG, s.st_nlink == 1,
              s.st_uid == getuid(), s.st_size == size else { throw Failure.disk }
    }

    func recover(destroy: Bool) throws {
        for name in destroy ? ["home.new", "home.ext4"] : ["home.new"] {
            guard unlinkat(lock, name, 0) == 0 || errno == ENOENT else { throw Failure.disk }
        }
        if destroy && rmdir(dir.path) != 0 { throw Failure.disk }
    }
}
