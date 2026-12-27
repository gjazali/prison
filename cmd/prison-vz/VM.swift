import Darwin
import Foundation
import Security
import Virtualization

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

func buildVMConfiguration(_ spec: VMConfigSpec) throws -> (VZVirtualMachineConfiguration, FileHandle?) {
    guard VZVirtualMachine.isSupported else {
        throw VZHelperError.unsupportedHost("Virtualization.framework is not supported on this Mac")
    }

    let config = VZVirtualMachineConfiguration()
    let minCPUs = VZVirtualMachineConfiguration.minimumAllowedCPUCount
    let maxCPUs = VZVirtualMachineConfiguration.maximumAllowedCPUCount
    config.cpuCount = min(max(spec.cpus, minCPUs), maxCPUs)

    let requestedBytes = try memoryBytes(fromMiB: spec.memoryMiB)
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
    var logFDToDup: Int32 = -1
    let writeHandle: FileHandle
    if let logPath = spec.consoleLogPath, !logPath.isEmpty {
        let logFD = Darwin.open(
            logPath,
            O_CREAT | O_WRONLY | O_APPEND | O_CLOEXEC,
            S_IRUSR | S_IWUSR
        )
        if logFD < 0 {
            throw VZHelperError.invalidArguments("cannot open console log \(logPath): \(String(cString: strerror(errno)))")
        }
        let fh = FileHandle(fileDescriptor: logFD, closeOnDealloc: true)
        logHandle = fh
        logFDToDup = logFD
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
    if logFDToDup >= 0 {
        // Shares the single `O_APPEND` descriptor with stderr after validation
        // so helper logs never overwrite guest serial output.
        _ = Darwin.dup2(logFDToDup, STDERR_FILENO)
    }
    return (config, logHandle)
}

func hasVirtualizationEntitlement() -> Bool {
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

func runCheck() {
    guard VZVirtualMachine.isSupported else {
        fail("Virtualization.framework is not supported on this host")
    }
    guard hasVirtualizationEntitlement() else {
        fail("missing com.apple.security.virtualization entitlement (re-sign prison-vz with codesign --entitlements)")
    }
    _ = VZGenericMachineIdentifier()
    print("prison-vz ok (cpus \(VZVirtualMachineConfiguration.minimumAllowedCPUCount)-\(VZVirtualMachineConfiguration.maximumAllowedCPUCount))")
}

func runVM(configPath: String) {
    signal(SIGPIPE, SIG_IGN)

    let spec: VMConfigSpec
    do {
        spec = try loadVMConfig(path: configPath)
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

    let cleanupLock = NSLock()
    var cleanedUp = false
    var listenFDClosed = false
    let isShuttingDown: () -> Bool = {
        cleanupLock.lock()
        defer { cleanupLock.unlock() }
        return cleanedUp
    }
    let closeListenFD: () -> Void = {
        cleanupLock.lock()
        let shouldClose = !listenFDClosed
        listenFDClosed = true
        cleanupLock.unlock()
        if shouldClose {
            Darwin.close(listenFD)
        }
    }
    let cleanup: () -> Void = {
        cleanupLock.lock()
        if cleanedUp {
            cleanupLock.unlock()
            return
        }
        cleanedUp = true
        let shouldClose = !listenFDClosed
        listenFDClosed = true
        cleanupLock.unlock()
        if shouldClose {
            Darwin.close(listenFD)
        }
        unlink(spec.vsockPath)
        try? consoleHandle?.synchronize()
    }

    let vm = VZVirtualMachine(configuration: vmConfiguration, queue: .main)
    let vmDelegate = VMDelegate(cleanup: cleanup)
    vm.delegate = vmDelegate

    guard let socketDevice = vm.socketDevices.first as? VZVirtioSocketDevice else {
        cleanup()
        fail("virtual machine has no VZVirtioSocketDevice")
    }

    // Separate gates keep guest broker connections from starving host control.
    let hostStreamGate = StreamGate(limit: maxConcurrentStreams)
    let brokerStreamGate = StreamGate(limit: maxConcurrentStreams)
    var brokerDelegateRef: BrokerVsockDelegate? = nil
    var brokerListenerRef: VZVirtioSocketListener? = nil
    if let relay = spec.brokerRelay {
        let listener = VZVirtioSocketListener()
        let delegate = BrokerVsockDelegate(
            brokerSocketPath: relay.unixSocketPath,
            gate: brokerStreamGate
        )
        listener.delegate = delegate
        socketDevice.setSocketListener(listener, forPort: relay.vsockPort)
        brokerDelegateRef = delegate
        brokerListenerRef = listener
    }

    var stopping = false
    var forceStopping = false
    var stopTimer: DispatchWorkItem? = nil
    let forceStop: (Int32) -> Void = { exitCode in
        if forceStopping {
            return
        }
        forceStopping = true
        stopTimer?.cancel()
        stopTimer = nil
        if vm.canStop {
            vm.stop { _ in
                cleanup()
                Darwin.exit(exitCode)
            }
        } else {
            cleanup()
            Darwin.exit(exitCode)
        }
    }
    var sigSources: [DispatchSourceSignal] = []
    for sig in [SIGTERM, SIGINT] {
        signal(sig, SIG_IGN)
        let source = DispatchSource.makeSignalSource(signal: sig, queue: .main)
        source.setEventHandler {
            if stopping {
                forceStop(0)
                return
            }
            stopping = true
            // Give the guest a short window to power down cleanly before forcing stop.
            if vm.canRequestStop, (try? vm.requestStop()) != nil {
                let timer = DispatchWorkItem { forceStop(0) }
                stopTimer = timer
                DispatchQueue.main.asyncAfter(deadline: .now() + .seconds(2), execute: timer)
                return
            }
            forceStop(0)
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
            startHostVsockServer(
                listenFD: listenFD,
                socketDevice: socketDevice,
                gate: hostStreamGate,
                isShuttingDown: isShuttingDown,
                closeListenFD: closeListenFD,
                onFatalError: {
                    DispatchQueue.main.async {
                        stopping = true
                        forceStop(1)
                    }
                }
            )
        }
    }

    withExtendedLifetime((
        vm,
        vmDelegate,
        consoleHandle,
        brokerDelegateRef,
        brokerListenerRef,
        sigSources,
        hostStreamGate,
        brokerStreamGate
    )) {
        dispatchMain()
    }
}
