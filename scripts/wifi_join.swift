// Joins or leaves a camera's WiFi through CoreWLAN.
//   wifi_join join <interface>     SSID and password on stdin, one per line
//   wifi_join leave <interface>
// On stdin because every user of the computer can read the arguments.
import CoreWLAN
import Foundation

func fail(_ message: String) -> Never {
    FileHandle.standardError.write(Data((message + "\n").utf8))
    exit(1)
}

let args = CommandLine.arguments
guard args.count == 3 else { fail("usage: wifi_join join|leave <interface>") }
guard let interface = CWWiFiClient.shared().interface(withName: args[2]) else {
    fail("interface \(args[2]) not found")
}

switch args[1] {
case "leave":
    interface.disassociate()
case "join":
    guard let ssid = readLine(), let password = readLine() else { fail("SSID and password expected on stdin") }
    // Without the location permission a result comes back with no name, so
    // what the search returns is taken without checking it.
    var found: CWNetwork?
    var lastError = "network not visible"
    for _ in 1...4 {
        do {
            found = try interface.scanForNetworks(withSSID: Data(ssid.utf8)).max { $0.rssiValue < $1.rssiValue }
        } catch {
            lastError = "scan: \(error.localizedDescription)"
        }
        if found != nil { break }
        Thread.sleep(forTimeInterval: 1)
    }
    guard let network = found else { fail(lastError) }
    do {
        try interface.associate(to: network, password: password)
    } catch {
        fail("associate: \((error as NSError).code) \(error.localizedDescription)")
    }
default:
    fail("unknown command \(args[1])")
}
