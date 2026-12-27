import Foundation
import Security
@preconcurrency import Virtualization

private func reply(_ value: String) {
    FileHandle.standardOutput.write(Data((value + "\n").utf8))
}

private func fail(_ failure: Failure) -> Never {
    reply("ERR \(failure.rawValue)")
    exit(1)
}

private func checkHost() throws {
    guard let task = SecTaskCreateFromSelf(nil),
          SecTaskCopyValueForEntitlement(task, "com.apple.security.virtualization" as CFString, nil)
            as? Bool == true else { throw Failure.entitlement }
    guard VZVirtualMachine.isSupported else { throw Failure.unsupported }
}

private func config(_ image: Image, _ home: URL, probe: Bool = false) throws -> VZVirtualMachineConfiguration {
    let result = VZVirtualMachineConfiguration()
    result.cpuCount = 2
    result.memorySize = 2 << 30
    let loader = VZLinuxBootLoader(kernelURL: image.dir.appendingPathComponent("kernel"))
    loader.commandLine = "reboot=k panic=1 root=/dev/vda rootwait ro init=/sbin/hub-init"
    result.bootLoader = loader
    let root = try VZDiskImageStorageDeviceAttachment(url: image.dir.appendingPathComponent("rootfs.ext4"),
                                                       readOnly: true)
    let disk = try VZDiskImageStorageDeviceAttachment(url: home, readOnly: probe)
    result.storageDevices = [
        VZVirtioBlockDeviceConfiguration(attachment: root),
        VZVirtioBlockDeviceConfiguration(attachment: disk)
    ]
    result.entropyDevices = [VZVirtioEntropyDeviceConfiguration()]
    result.socketDevices = [VZVirtioSocketDeviceConfiguration()]
    result.networkDevices = []
    try result.validate()
    return result
}

private final class Guest: NSObject, VZVirtualMachineDelegate {
    let disk: Disk
    let vm: VZVirtualMachine
    private var connections = [Int32: VZVirtioSocketConnection]()
    private var pending = 0

    init(_ disk: Disk, _ image: Image) throws {
        self.disk = disk
        let configuration = try config(image, disk.file)
        vm = VZVirtualMachine(configuration: configuration)
        super.init()
        vm.delegate = self
    }

    func guestDidStop(_ virtualMachine: VZVirtualMachine) { exit(0) }
    func virtualMachine(_ virtualMachine: VZVirtualMachine, didStopWithError error: Error) { exit(1) }

    func run() -> Never {
        vm.start { [self] result in
            guard case .success = result else { fail(.config) }
            reply("OK")
            DispatchQueue.global().async { [self] in
                while true {
                    var stream: Int32 = -1
                    let port = receive_channel(&stream)
                    guard port >= 0 else { break }
                    let fd = stream
                    DispatchQueue.main.async { self.connect(fd, UInt32(port)) }
                }
                // EOF on Hub crash must revoke the VM even during blocked guest I/O.
                DispatchQueue.global().asyncAfter(deadline: .now() + 4) { exit(1) }
                DispatchQueue.main.async {
                    guard self.vm.canStop else { exit(0) }
                    self.vm.stop { error in exit(error == nil ? 0 : 1) }
                }
            }
        }
        dispatchMain()
    }

    private func connect(_ fd: Int32, _ port: UInt32) {
        guard let socket = vm.socketDevices.first as? VZVirtioSocketDevice,
              connections.count + pending < 16 else { close(fd); return }
        pending += 1
        socket.connect(toPort: port) { [self] result in
            pending -= 1
            guard case .success(let connection) = result, connection.fileDescriptor >= 0,
                  "OK\n".withCString({ write(fd, $0, 3) }) == 3 else { close(fd); return }
            connections[fd] = connection
            let guest = connection.fileDescriptor
            let relays = DispatchGroup()
            DispatchQueue.global().async(group: relays) { relay_channel(fd, guest) }
            DispatchQueue.global().async(group: relays) { relay_channel(guest, fd) }
            relays.notify(queue: .main) {
                close(fd)
                self.connections.removeValue(forKey: fd)
            }
        }
    }
}

private func main() throws {
    signal(SIGPIPE, SIG_IGN)
    umask(0o077)
    guard CommandLine.arguments.count == 2 else { throw Failure.config }
    let fields = CommandLine.arguments[1].components(separatedBy: " ")
    guard fields.first == "HUB1" else { throw Failure.config }
    if fields == ["HUB1", "PROBE"] || fields == ["HUB1", "CATALOG"] {
        try checkHost()
        let image = try Image()
        do { _ = try config(image, image.dir.appendingPathComponent("home.ext4"), probe: true) }
        catch { throw Failure.config }
        let catalog = fields[1] == "CATALOG" ? " " + image.agents.joined(separator: ",") : ""
        reply("OK " + image.id + catalog)
        return
    }
    guard fields.count >= 4, hex(fields[2],64), hex(fields[3],32) else { throw Failure.config }
    let disk = try Disk(fields[2], fields[3])
    if fields.count == 4 && (fields[1] == "RECOVER" || fields[1] == "DESTROY") {
        try disk.recover(destroy: fields[1] == "DESTROY")
        reply("OK")
        return
    }
    guard fields.count == 6, fields[1] == "START", let generation = UInt64(fields[4]),
          generation > 0 else { throw Failure.config }
    try checkHost()
    let image = try Image(fields[5])
    do { try disk.prepare(image, first: generation == 1) }
    catch { throw Failure.disk }
    do { try Guest(disk, image).run() }
    catch { throw Failure.config }
}

do { try main() }
catch let failure as Failure { fail(failure) }
catch let error as CocoaError where error.code == .fileReadNoSuchFile { fail(.missing) }
catch { fail(.image) }
