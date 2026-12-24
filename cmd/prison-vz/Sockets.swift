import Darwin
import Foundation

func setNoSigPipe(_ fd: Int32) {
    var one: Int32 = 1
    _ = setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
}

func setSocketTimeouts(_ fd: Int32, seconds: Int) {
    var tv = timeval(tv_sec: seconds, tv_usec: 0)
    let size = socklen_t(MemoryLayout<timeval>.size)
    _ = setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, size)
    _ = setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &tv, size)
}

func makeUnixPathAddr(_ path: String) throws -> sockaddr_un {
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

func bindUnixListener(path: String) throws -> Int32 {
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

func connectUnixSocket(path: String) throws -> Int32 {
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

func writeAll(fd: Int32, bytes: UnsafeRawBufferPointer) -> Bool {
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

func writeString(fd: Int32, _ text: String) -> Bool {
    let utf8 = Array(text.utf8)
    return utf8.withUnsafeBytes { writeAll(fd: fd, bytes: $0) }
}

func readLine(fd: Int32, maxBytes: Int = 256) -> String? {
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
        if byte == 0x0A {
            if bytes.last == 0x0D {
                bytes.removeLast()
            }
            return String(bytes: bytes, encoding: .utf8)
        }
        bytes.append(byte)
    }
    return nil
}
