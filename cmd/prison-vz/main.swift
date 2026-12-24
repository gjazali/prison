import Darwin
import Foundation

func fail(_ message: String, code: Int32 = 1) -> Never {
    FileHandle.standardError.write(Data(("prison-vz: " + message + "\n").utf8))
    Darwin.exit(code)
}

let args = Array(CommandLine.arguments.dropFirst())
guard let subcommand = args.first else {
    fail("usage: prison-vz <check | version | validate-config --config <vm.json> | run --config <vm.json>>", code: 2)
}

switch subcommand {
case "version":
    print(helperVersion)
case "check":
    runCheck()
case "validate-config":
    guard args.count == 3, args[1] == "--config" else {
        fail("usage: prison-vz validate-config --config <vm.json>", code: 2)
    }
    do {
        _ = try loadVMConfig(path: args[2], rejectUnknownKeys: true)
    } catch {
        fail(error.localizedDescription)
    }
case "run":
    guard args.count == 3, args[1] == "--config" else {
        fail("usage: prison-vz run --config <vm.json>", code: 2)
    }
    runVM(configPath: args[2])
default:
    fail("unknown subcommand \(subcommand)", code: 2)
}
