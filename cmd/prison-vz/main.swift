import Darwin
import Foundation
import Security
import Virtualization

struct DiskSpec: Decodable {
    let path: String
    let readOnly: Bool
}

struct ShareSpec: Decodable {
    let tag: String
    let path: String
    let readOnly: Bool
}

struct BrokerRelaySpec: Decodable {
    let vsockPort: UInt32
    let unixSocketPath: String
}

struct VMConfigSpec: Decodable {
    let cpus: Int
    let memoryMiB: UInt64
    let kernelPath: String
    let initrdPath: String?
    let commandLine: String
    let consoleLogPath: String?
    let disks: [DiskSpec]
    let shares: [ShareSpec]
    let vsockPath: String
    let brokerRelay: BrokerRelaySpec?
    let enableNAT: Bool
    let readyFile: String?
}

enum VZHelperError: LocalizedError {
    case invalidArguments(String)
    case unsupportedHost(String)
    case socketError(String)

    var errorDescription: String? {
        switch self {
        case .invalidArguments(let message),
             .unsupportedHost(let message),
             .socketError(let message):
            return message
        }
    }
}

private func fail(_ message: String, code: Int32 = 1) -> Never {
    FileHandle.standardError.write(Data(("prison-vz: " + message + "\n").utf8))
    Darwin.exit(code)
}

// MARK: - POSIX Unix Domain Socket Helpers

private func setNoSigPipe(_ fd: Int32) {
    var one: Int32 = 1
    _ = setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
}

private func makeUnixPathAddr(_ path: String) throws -> sockaddr_un {
    var addr = sockaddr_un()
    addr.sun_family = sa_family_t(AF_UNIX)
    let utf8 = Array(path.utf8CString)
    let capacity = MemoryLayout.size(ofValue: addr.sun_path)
    guard utf8.count <= capacity else {
        throw VZHelperError.socketError("unix socket path exceeds \(capacity - 1) bytes: \(path)")
    }
    addr.sun_len = UInt8(MemoryLayout<sockaddr_un>.size)
    withUnsafeMutablePointer(to: &addr.sun_path) { ptr in
        ptr.withMemoryRebound(to: CChar.self, capacity: capacity) { buf in
            for i in 0..<utf8.count {
                buf[i] = utf8[i]
            }
        }
    }
    return addr
}

private func bindUnixListener(path: String) throws -> Int32 {
    unlink(path)
    let fd = socket(AF_UNIX, SOCK_STREAM, 0)
    guard fd >= 0 else {
        throw VZHelperError.socketError("socket(AF_UNIX) failed: \(String(cString: strerror(errno)))")
    }
    _ = fcntl(fd, F_SETFD, FD_CLOEXEC)
    setNoSigPipe(fd)

    var addr = try makeUnixPathAddr(path)
    let bindResult = withUnsafePointer(to: &addr) { ptr in
        ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
            Darwin.bind(fd, sa, socklen_t(MemoryLayout<sockaddr_un>.size))
        }
    }
    if bindResult != 0 {
        let message = String(cString: strerror(errno))
        Darwin.close(fd)
        throw VZHelperError.socketError("bind(\(path)) failed: \(message)")
    }
    _ = chmod(path, S_IRUSR | S_IWUSR)
    if Darwin.listen(fd, 64) != 0 {
        let message = String(cString: strerror(errno))
        Darwin.close(fd)
        unlink(path)
        throw VZHelperError.socketError("listen(\(path)) failed: \(message)")
    }
    return fd
}

private func connectUnixSocket(path: String) throws -> Int32 {
    let fd = socket(AF_UNIX, SOCK_STREAM, 0)
    guard fd >= 0 else {
        throw VZHelperError.socketError("socket(AF_UNIX) failed: \(String(cString: strerror(errno)))")
    }
    _ = fcntl(fd, F_SETFD, FD_CLOEXEC)
    setNoSigPipe(fd)

    var addr = try makeUnixPathAddr(path)
    let connectResult = withUnsafePointer(to: &addr) { ptr in
        ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
            Darwin.connect(fd, sa, socklen_t(MemoryLayout<sockaddr_un>.size))
        }
    }
    if connectResult != 0 {
        let message = String(cString: strerror(errno))
        Darwin.close(fd)
        throw VZHelperError.socketError("connect(\(path)) failed: \(message)")
    }
    return fd
}

private func writeAll(fd: Int32, bytes: UnsafeRawBufferPointer) -> Bool {
    guard let base = bytes.baseAddress else { return true }
    var offset = 0
    while offset < bytes.count {
        let written = Darwin.write(fd, base.advanced(by: offset), bytes.count - offset)
        if written < 0 {
            if errno == EINTR { continue }
            return false
        }
        if written == 0 {
            return false
        }
        offset += written
    }
    return true
}

private func writeString(fd: Int32, _ text: String) -> Bool {
    let utf8 = Array(text.utf8)
    return utf8.withUnsafeBytes { writeAll(fd: fd, bytes: $0) }
}

private func readLine(fd: Int32, maxBytes: Int = 256) -> String? {
    var bytes: [UInt8] = []
    bytes.reserveCapacity(32)
    var byte: UInt8 = 0
    while bytes.count < maxBytes {
        let n = Darwin.read(fd, &byte, 1)
        if n < 0 {
            if errno == EINTR { continue }
            return nil
        }
        if n == 0 {
            return nil
        }
        if byte == 0x0A { // '\n'
            if bytes.last == 0x0D {
                bytes.removeLast()
            }
            return String(bytes: bytes, encoding: .utf8)
        }
        bytes.append(byte)
    }
    return nil
}

private func copyHalfStream(from sourceFD: Int32, to destFD: Int32) {
    let bufferSize = 64 * 1024
    let buffer = UnsafeMutableRawPointer.allocate(byteCount: bufferSize, alignment: 8)
    defer { buffer.deallocate() }

    while true {
        let count = Darwin.read(sourceFD, buffer, bufferSize)
        if count < 0 {
            if errno == EINTR { continue }
            break
        }
        if count == 0 {
            break
        }
        let slice = UnsafeRawBufferPointer(start: buffer, count: count)
        if !writeAll(fd: destFD, bytes: slice) {
            break
        }
    }
    _ = Darwin.shutdown(destFD, SHUT_WR)
}

/// Bridges a POSIX Unix domain socket descriptor with a `VZVirtioSocketConnection`,
/// retaining `vsockConnection` until both copy threads finish so ARC never closes
/// `vsockConnection.fileDescriptor` underneath an active read or write.
private func bridgeUnixAndVsock(unixFD: Int32, vsockConnection: VZVirtioSocketConnection) {
    let vsockFD = vsockConnection.fileDescriptor
    if vsockFD < 0 {
        Darwin.close(unixFD)
        vsockConnection.close()
        return
    }
    setNoSigPipe(unixFD)
    setNoSigPipe(vsockFD)

    let group = DispatchGroup()

    group.enter()
    DispatchQueue.global(qos: .userInitiated).async {
        copyHalfStream(from: unixFD, to: vsockFD)
        group.leave()
    }

    group.enter()
    DispatchQueue.global(qos: .userInitiated).async {
        copyHalfStream(from: vsockFD, to: unixFD)
        group.leave()
    }

    group.notify(queue: DispatchQueue.global(qos: .utility)) {
        withExtendedLifetime(vsockConnection) {
            vsockConnection.close()
        }
        Darwin.close(unixFD)
    }
}

// MARK: - Vsock Listeners & Delegates

final class BrokerVsockDelegate: NSObject, VZVirtioSocketListenerDelegate {
    private let brokerSocketPath: String

    init(brokerSocketPath: String) {
        self.brokerSocketPath = brokerSocketPath
    }

    func listener(
        _ listener: VZVirtioSocketListener,
        shouldAcceptNewConnection connection: VZVirtioSocketConnection,
        from socketDevice: VZVirtioSocketDevice
    ) -> Bool {
        let unixFD: Int32
        do {
            unixFD = try connectUnixSocket(path: brokerSocketPath)
        } catch {
            connection.close()
            return false
        }
        bridgeUnixAndVsock(unixFD: unixFD, vsockConnection: connection)
        return true
    }
}

final class VMDelegate: NSObject, VZVirtualMachineDelegate {
    private let cleanup: () -> Void

    init(cleanup: @escaping () -> Void) {
        self.cleanup = cleanup
    }

    func guestDidStop(_ virtualMachine: VZVirtualMachine) {
        cleanup()
        Darwin.exit(0)
    }

    func virtualMachine(_ virtualMachine: VZVirtualMachine, didStopWithError error: Error) {
        FileHandle.standardError.write(Data(("prison-vz: guest stopped with error: \(error.localizedDescription)\n").utf8))
        cleanup()
        Darwin.exit(1)
    }
}

// MARK: - Host Vsock Unix Server (`CONNECT <port>\n` -> `OK <port>\n`)

private func startHostVsockServer(
    listenFD: Int32,
    socketDevice: VZVirtioSocketDevice
) {
    DispatchQueue.global(qos: .userInitiated).async {
        while true {
            var clientAddr = sockaddr_un()
            var clientLen = socklen_t(MemoryLayout<sockaddr_un>.size)
            let clientFD = withUnsafeMutablePointer(to: &clientAddr) { ptr in
                ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                    Darwin.accept(listenFD, sa, &clientLen)
                }
            }
            if clientFD < 0 {
                if errno == EINTR { continue }
                break
            }
            _ = fcntl(clientFD, F_SETFD, FD_CLOEXEC)
            setNoSigPipe(clientFD)

            DispatchQueue.global(qos: .userInitiated).async {
                handleHostVsockClient(clientFD: clientFD, socketDevice: socketDevice)
            }
        }
    }
}

private func handleHostVsockClient(clientFD: Int32, socketDevice: VZVirtioSocketDevice) {
    guard let line = readLine(fd: clientFD),
          line.hasPrefix("CONNECT "),
          let port = UInt32(line.dropFirst("CONNECT ".count).trimmingCharacters(in: .whitespaces)),
          port > 0
    else {
        _ = writeString(fd: clientFD, "ERR invalid CONNECT line\n")
        Darwin.close(clientFD)
        return
    }

    DispatchQueue.main.async {
        socketDevice.connect(toPort: port) { result in
            switch result {
            case .failure(let error):
                _ = writeString(fd: clientFD, "ERR \(error.localizedDescription)\n")
                Darwin.close(clientFD)
            case .success(let connection):
                if !writeString(fd: clientFD, "OK \(port)\n") {
                    connection.close()
                    Darwin.close(clientFD)
                    return
                }
                bridgeUnixAndVsock(unixFD: clientFD, vsockConnection: connection)
            }
        }
    }
}

// MARK: - VM Configuration & Boot

private func buildVMConfiguration(_ spec: VMConfigSpec) throws -> (VZVirtualMachineConfiguration, FileHandle?) {
    guard VZVirtualMachine.isSupported else {
        throw VZHelperError.unsupportedHost("Virtualization.framework is not supported on this Mac")
    }

    let config = VZVirtualMachineConfiguration()
    let minCPUs = VZVirtualMachineConfiguration.minimumAllowedCPUCount
    let maxCPUs = VZVirtualMachineConfiguration.maximumAllowedCPUCount
    config.cpuCount = min(max(spec.cpus, minCPUs), maxCPUs)

    let requestedBytes = spec.memoryMiB * 1024 * 1024
    let minBytes = VZVirtualMachineConfiguration.minimumAllowedMemorySize
    let maxBytes = VZVirtualMachineConfiguration.maximumAllowedMemorySize
    config.memorySize = min(max(requestedBytes, minBytes), maxBytes)

    config.platform = VZGenericPlatformConfiguration()
    config.entropyDevices = [VZVirtioEntropyDeviceConfiguration()]

    let bootLoader = VZLinuxBootLoader(kernelURL: URL(fileURLWithPath: spec.kernelPath))
    bootLoader.commandLine = spec.commandLine
    if let initrdPath = spec.initrdPath, !initrdPath.isEmpty {
        bootLoader.initialRamdiskURL = URL(fileURLWithPath: initrdPath)
    }
    config.bootLoader = bootLoader

    var logHandle: FileHandle? = nil
    let writeHandle: FileHandle
    if let logPath = spec.consoleLogPath, !logPath.isEmpty {
        let logFD = Darwin.open(logPath, O_CREAT | O_WRONLY | O_APPEND, S_IRUSR | S_IWUSR)
        if logFD < 0 {
            throw VZHelperError.invalidArguments("cannot open console log \(logPath): \(String(cString: strerror(errno)))")
        }
        let fh = FileHandle(fileDescriptor: logFD, closeOnDealloc: true)
        logHandle = fh
        writeHandle = fh
    } else {
        writeHandle = FileHandle.standardOutput
    }
    let serialPort = VZVirtioConsoleDeviceSerialPortConfiguration()
    serialPort.attachment = VZFileHandleSerialPortAttachment(
        fileHandleForReading: nil,
        fileHandleForWriting: writeHandle
    )
    config.serialPorts = [serialPort]

    var blockDevices: [VZStorageDeviceConfiguration] = []
    for disk in spec.disks {
        let attachment = try VZDiskImageStorageDeviceAttachment(
            url: URL(fileURLWithPath: disk.path),
            readOnly: disk.readOnly
        )
        blockDevices.append(VZVirtioBlockDeviceConfiguration(attachment: attachment))
    }
    config.storageDevices = blockDevices

    var fsDevices: [VZDirectorySharingDeviceConfiguration] = []
    for share in spec.shares {
        let sharedDir = VZSharedDirectory(
            url: URL(fileURLWithPath: share.path, isDirectory: true),
            readOnly: share.readOnly
        )
        let fsConfig = VZVirtioFileSystemDeviceConfiguration(tag: share.tag)
        fsConfig.share = VZSingleDirectoryShare(directory: sharedDir)
        fsDevices.append(fsConfig)
    }
    config.directorySharingDevices = fsDevices

    config.socketDevices = [VZVirtioSocketDeviceConfiguration()]

    if spec.enableNAT {
        let netDevice = VZVirtioNetworkDeviceConfiguration()
        netDevice.attachment = VZNATNetworkDeviceAttachment()
        config.networkDevices = [netDevice]
    }

    try config.validate()
    return (config, logHandle)
}

private func hasVirtualizationEntitlement() -> Bool {
    guard let task = SecTaskCreateFromSelf(nil) else {
        return false
    }
    let value = SecTaskCopyValueForEntitlement(
        task,
        "com.apple.security.virtualization" as CFString,
        nil
    )
    return (value as? Bool) == true
}

private func runCheck() {
    guard VZVirtualMachine.isSupported else {
        fail("Virtualization.framework is not supported on this host")
    }
    guard hasVirtualizationEntitlement() else {
        fail("missing com.apple.security.virtualization entitlement (re-sign prison-vz with codesign --entitlements)")
    }
    _ = VZGenericMachineIdentifier()
    print("prison-vz ok (cpus \(VZVirtualMachineConfiguration.minimumAllowedCPUCount)-\(VZVirtualMachineConfiguration.maximumAllowedCPUCount))")
}

private func writeReadyFile(_ path: String?) throws {
    guard let path = path, !path.isEmpty else { return }
    try Data("ready\n".utf8).write(to: URL(fileURLWithPath: path), options: .atomic)
}

private func runVM(configPath: String) {
    signal(SIGPIPE, SIG_IGN)

    let specData: Data
    let spec: VMConfigSpec
    do {
        specData = try Data(contentsOf: URL(fileURLWithPath: configPath))
        spec = try JSONDecoder().decode(VMConfigSpec.self, from: specData)
    } catch {
        fail("cannot read configuration \(configPath): \(error.localizedDescription)")
    }

    let vmConfiguration: VZVirtualMachineConfiguration
    let consoleHandle: FileHandle?
    let listenFD: Int32
    do {
        (vmConfiguration, consoleHandle) = try buildVMConfiguration(spec)
        listenFD = try bindUnixListener(path: spec.vsockPath)
    } catch {
        fail(error.localizedDescription)
    }

    let cleanup: () -> Void = {
        Darwin.close(listenFD)
        unlink(spec.vsockPath)
        if let readyFile = spec.readyFile, !readyFile.isEmpty {
            unlink(readyFile)
        }
        try? consoleHandle?.synchronize()
    }

    let vm = VZVirtualMachine(configuration: vmConfiguration, queue: .main)
    let vmDelegate = VMDelegate(cleanup: cleanup)
    vm.delegate = vmDelegate

    guard let socketDevice = vm.socketDevices.first as? VZVirtioSocketDevice else {
        cleanup()
        fail("virtual machine has no VZVirtioSocketDevice")
    }

    var brokerDelegateRef: BrokerVsockDelegate? = nil
    var brokerListenerRef: VZVirtioSocketListener? = nil
    if let relay = spec.brokerRelay, relay.vsockPort > 0, !relay.unixSocketPath.isEmpty {
        let listener = VZVirtioSocketListener()
        let delegate = BrokerVsockDelegate(brokerSocketPath: relay.unixSocketPath)
        listener.delegate = delegate
        socketDevice.setSocketListener(listener, forPort: relay.vsockPort)
        brokerDelegateRef = delegate
        brokerListenerRef = listener
    }

    var stopping = false
    let forceStop: () -> Void = {
        if vm.canStop {
            vm.stop { _ in
                cleanup()
                Darwin.exit(0)
            }
        } else {
            cleanup()
            Darwin.exit(0)
        }
    }
    var sigSources: [DispatchSourceSignal] = []
    for sig in [SIGTERM, SIGINT] {
        signal(sig, SIG_IGN)
        let source = DispatchSource.makeSignalSource(signal: sig, queue: .main)
        source.setEventHandler {
            if stopping {
                forceStop()
                return
            }
            stopping = true
            // Give the guest a short window to power down cleanly before forcing stop.
            if vm.canRequestStop, (try? vm.requestStop()) != nil {
                DispatchQueue.main.asyncAfter(deadline: .now() + .seconds(2)) {
                    forceStop()
                }
                return
            }
            forceStop()
        }
        source.resume()
        sigSources.append(source)
    }

    vm.start { result in
        switch result {
        case .failure(let error):
            cleanup()
            fail("cannot start virtual machine: \(error.localizedDescription)")
        case .success:
            startHostVsockServer(listenFD: listenFD, socketDevice: socketDevice)
            do {
                try writeReadyFile(spec.readyFile)
            } catch {
                cleanup()
                fail("cannot write ready file: \(error.localizedDescription)")
            }
        }
    }

    withExtendedLifetime((vm, vmDelegate, consoleHandle, brokerDelegateRef, brokerListenerRef, sigSources)) {
        dispatchMain()
    }
}

// MARK: - Entrypoint

let args = Array(CommandLine.arguments.dropFirst())
guard let subcommand = args.first else {
    fail("usage: prison-vz <check | version | run --config <vm.json>>", code: 2)
}

switch subcommand {
case "version":
    print("prison-vz 1")
case "check":
    runCheck()
case "run":
    guard args.count == 3, args[1] == "--config" else {
        fail("usage: prison-vz run --config <vm.json>", code: 2)
    }
    runVM(configPath: args[2])
default:
    fail("unknown subcommand \(subcommand)", code: 2)
}
