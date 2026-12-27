import Foundation

let helperVersion = "prison-vz 1"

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

private let knownConfigKeys: Set<String> = [
    "cpus",
    "memoryMiB",
    "kernelPath",
    "initrdPath",
    "commandLine",
    "consoleLogPath",
    "disks",
    "shares",
    "vsockPath",
    "brokerRelay",
    "enableNAT",
]

private let knownDiskKeys: Set<String> = [
    "path",
    "readOnly",
]

private let knownShareKeys: Set<String> = [
    "tag",
    "path",
    "readOnly",
]

private let knownBrokerRelayKeys: Set<String> = [
    "vsockPort",
    "unixSocketPath",
]

private func validateKnownKeys(
    _ object: [String: Any],
    allowed: Set<String>,
    context: String
) throws {
    let unknown = Set(object.keys).subtracting(allowed).sorted()
    if !unknown.isEmpty {
        throw VZHelperError.invalidArguments(
            "unknown \(context) keys: \(unknown.joined(separator: ", "))"
        )
    }
}

func memoryBytes(fromMiB memoryMiB: UInt64) throws -> UInt64 {
    let bytesPerMiB: UInt64 = 1024 * 1024
    let (bytes, overflow) = memoryMiB.multipliedReportingOverflow(by: bytesPerMiB)
    if overflow {
        throw VZHelperError.invalidArguments("memoryMiB overflows byte size: \(memoryMiB)")
    }
    return bytes
}

func loadVMConfig(path: String, rejectUnknownKeys: Bool = false) throws -> VMConfigSpec {
    let data = try Data(contentsOf: URL(fileURLWithPath: path))
    if rejectUnknownKeys {
        guard let object = try JSONSerialization.jsonObject(with: data) as? [String: Any] else {
            throw VZHelperError.invalidArguments("configuration must be a JSON object")
        }
        try validateKnownKeys(object, allowed: knownConfigKeys, context: "configuration")
        if let disks = object["disks"] as? [[String: Any]] {
            for (index, disk) in disks.enumerated() {
                try validateKnownKeys(disk, allowed: knownDiskKeys, context: "disks[\(index)]")
            }
        }
        if let shares = object["shares"] as? [[String: Any]] {
            for (index, share) in shares.enumerated() {
                try validateKnownKeys(share, allowed: knownShareKeys, context: "shares[\(index)]")
            }
        }
        if let relay = object["brokerRelay"] as? [String: Any] {
            try validateKnownKeys(relay, allowed: knownBrokerRelayKeys, context: "brokerRelay")
        }
    }
    let spec = try JSONDecoder().decode(VMConfigSpec.self, from: data)
    try validateVMConfigSpec(spec)
    return spec
}

func validateVMConfigSpec(_ spec: VMConfigSpec) throws {
    guard spec.cpus > 0 else {
        throw VZHelperError.invalidArguments("cpus must be positive")
    }
    guard spec.memoryMiB > 0 else {
        throw VZHelperError.invalidArguments("memoryMiB must be positive")
    }
    _ = try memoryBytes(fromMiB: spec.memoryMiB)
    guard !spec.kernelPath.isEmpty else {
        throw VZHelperError.invalidArguments("kernelPath must not be empty")
    }
    guard !spec.vsockPath.isEmpty else {
        throw VZHelperError.invalidArguments("vsockPath must not be empty")
    }
    if let relay = spec.brokerRelay {
        guard relay.vsockPort > 0 else {
            throw VZHelperError.invalidArguments("brokerRelay.vsockPort must be positive")
        }
        guard !relay.unixSocketPath.isEmpty else {
            throw VZHelperError.invalidArguments("brokerRelay.unixSocketPath must not be empty")
        }
    }
}
