import Darwin
import Foundation
import Virtualization

let maxConcurrentStreams = 64
private let handshakeTimeoutSeconds = 5
private let bridgeThreadStackSize = 256 * 1024

private func makeIOQueue(name: String) -> OperationQueue {
    let queue = OperationQueue()
    queue.name = name
    queue.maxConcurrentOperationCount = 32
    queue.qualityOfService = .userInitiated
    return queue
}

private let hostIOQueue = makeIOQueue(name: "prison-vz.host-io")
private let brokerIOQueue = makeIOQueue(name: "prison-vz.broker-io")

// StreamGate bounds active vsock-to-Unix stream bridges without blocking the
// main queue or accept thread.
final class StreamGate {
    private let lock = NSLock()
    private let limit: Int
    private var active = 0

    init(limit: Int) {
        self.limit = limit
    }

    func tryAcquire() -> Bool {
        lock.lock()
        defer { lock.unlock() }
        guard active < limit else { return false }
        active += 1
        return true
    }

    func release() {
        lock.lock()
        if active > 0 {
            active -= 1
        }
        lock.unlock()
    }
}

private func spawnWorkerThread(_ body: @escaping () -> Void) {
    let thread = Thread(block: body)
    thread.stackSize = bridgeThreadStackSize
    thread.start()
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

// Bridges a Unix socket descriptor with a `VZVirtioSocketConnection` on
// dedicated worker threads so blocking reads never starve GCD workqueues.
// Caller must already hold one `StreamGate` permit, which this releases.
func bridgeUnixAndVsock(
    unixFD: Int32,
    vsockConnection: VZVirtioSocketConnection,
    gate: StreamGate
) {
    let vsockFD = vsockConnection.fileDescriptor
    if vsockFD < 0 {
        Darwin.close(unixFD)
        vsockConnection.close()
        gate.release()
        return
    }
    setNoSigPipe(unixFD)
    setNoSigPipe(vsockFD)
    // Clears handshake deadlines so idle interactive sessions remain open.
    setSocketTimeouts(unixFD, seconds: 0)

    let group = DispatchGroup()

    group.enter()
    spawnWorkerThread {
        copyHalfStream(from: unixFD, to: vsockFD)
        group.leave()
    }

    group.enter()
    spawnWorkerThread {
        copyHalfStream(from: vsockFD, to: unixFD)
        group.leave()
    }

    group.notify(queue: DispatchQueue.global(qos: .utility)) {
        withExtendedLifetime(vsockConnection) {
            vsockConnection.close()
        }
        Darwin.close(unixFD)
        gate.release()
    }
}

final class BrokerVsockDelegate: NSObject, VZVirtioSocketListenerDelegate {
    private let brokerSocketPath: String
    private let gate: StreamGate

    init(brokerSocketPath: String, gate: StreamGate) {
        self.brokerSocketPath = brokerSocketPath
        self.gate = gate
    }

    func listener(
        _ listener: VZVirtioSocketListener,
        shouldAcceptNewConnection connection: VZVirtioSocketConnection,
        from socketDevice: VZVirtioSocketDevice
    ) -> Bool {
        guard gate.tryAcquire() else {
            connection.close()
            return false
        }
        let socketPath = brokerSocketPath
        let streamGate = gate
        // Runs blocking `connectUnixSocket` off `DispatchQueue.main`.
        brokerIOQueue.addOperation {
            do {
                let unixFD = try connectUnixSocket(path: socketPath)
                bridgeUnixAndVsock(unixFD: unixFD, vsockConnection: connection, gate: streamGate)
            } catch {
                connection.close()
                streamGate.release()
            }
        }
        return true
    }
}

func startHostVsockServer(
    listenFD: Int32,
    socketDevice: VZVirtioSocketDevice,
    gate: StreamGate,
    isShuttingDown: @escaping () -> Bool,
    closeListenFD: @escaping () -> Void,
    onFatalError: @escaping () -> Void
) {
    spawnWorkerThread {
        while true {
            var clientAddr = sockaddr_un()
            var clientLen = socklen_t(MemoryLayout<sockaddr_un>.size)
            let clientFD = withUnsafeMutablePointer(to: &clientAddr) { ptr in
                ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                    Darwin.accept(listenFD, sa, &clientLen)
                }
            }
            if clientFD < 0 {
                let err = errno
                if err == EINTR || err == ECONNABORTED || err == EPROTO {
                    continue
                }
                if err == EAGAIN || err == EWOULDBLOCK || err == EMFILE || err == ENFILE || err == ENOBUFS || err == ENOMEM {
                    usleep(50_000)
                    continue
                }
                if isShuttingDown() {
                    break
                }
                let message = String(cString: strerror(err))
                FileHandle.standardError.write(
                    Data(("prison-vz: host vsock accept failed: \(message)\n").utf8)
                )
                closeListenFD()
                onFatalError()
                break
            }
            _ = fcntl(clientFD, F_SETFD, FD_CLOEXEC)
            setNoSigPipe(clientFD)
            setSocketTimeouts(clientFD, seconds: handshakeTimeoutSeconds)

            hostIOQueue.addOperation {
                handleHostVsockClient(clientFD: clientFD, socketDevice: socketDevice, gate: gate)
            }
        }
    }
}

private func handleHostVsockClient(
    clientFD: Int32,
    socketDevice: VZVirtioSocketDevice,
    gate: StreamGate
) {
    guard let line = readLine(fd: clientFD),
          line.hasPrefix("CONNECT "),
          let port = UInt32(line.dropFirst("CONNECT ".count).trimmingCharacters(in: .whitespaces)),
          port > 0
    else {
        _ = writeString(fd: clientFD, "ERR invalid CONNECT line\n")
        Darwin.close(clientFD)
        return
    }

    guard gate.tryAcquire() else {
        _ = writeString(fd: clientFD, "ERR too many active connections\n")
        Darwin.close(clientFD)
        return
    }

    DispatchQueue.main.async {
        socketDevice.connect(toPort: port) { result in
            // Writes the handshake reply off `DispatchQueue.main`.
            hostIOQueue.addOperation {
                switch result {
                case .failure(let error):
                    _ = writeString(fd: clientFD, "ERR \(error.localizedDescription)\n")
                    Darwin.close(clientFD)
                    gate.release()
                case .success(let connection):
                    if !writeString(fd: clientFD, "OK \(port)\n") {
                        connection.close()
                        Darwin.close(clientFD)
                        gate.release()
                        return
                    }
                    bridgeUnixAndVsock(unixFD: clientFD, vsockConnection: connection, gate: gate)
                }
            }
        }
    }
}
