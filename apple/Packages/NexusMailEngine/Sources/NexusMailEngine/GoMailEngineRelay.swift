import Foundation
import MailCore
import NexusCore

extension GoMailEngine {
    /// Starts the relay for the person's other devices, or replaces its key when it runs; returns the TCP port.
    public func startMailRelay(key: Data) throws -> Int {
        var port = 0
        var error: NSError?
        guard MobilebridgeStartMailRelay(key.base64EncodedString(), &port, &error) else { throw Self.map(error) }
        return port
    }

    public func stopMailRelay() {
        MobilebridgeStopMailRelay()
    }

    public func mailRelayStatus() -> MailRelayHostStatus {
        guard let status = MobilebridgeGetMailRelayStatus() else { return .stopped }
        return MailRelayHostStatus(
            isRunning: status.running, port: status.port, tunnels: status.tunnels,
            devices: status.devices.split(separator: "\n").map(String.init), refused: status.refused,
            lastActiveAt: status.lastActiveMs > 0 ? Date(timeIntervalSince1970: Double(status.lastActiveMs) / 1000) : nil
        )
    }

    /// Lets later mail connections fall back to the Mac at `route`, or removes the route with nil.
    public func setMailRelayRoute(_ route: MailRelayRoute?) throws {
        var error: NSError?
        let ok = if let route {
            MobilebridgeSetMailRelayRoute(route.addresses.joined(separator: "\n"), route.key.base64EncodedString(), route.deviceName, &error)
        } else {
            MobilebridgeSetMailRelayRoute("", "", "", &error)
        }
        guard ok else { throw Self.map(error) }
    }

    public func pingMailRelay(address: String, key: Data, deviceName: String) async throws {
        let encoded = key.base64EncodedString()
        let error = await Task.detached(priority: .utility) { () -> NSError? in
            var error: NSError?
            _ = MobilebridgePingMailRelay(address, encoded, deviceName, &error)
            return error
        }.value
        if let error { throw Self.map(error) }
    }

    public func mailRelayRouteStatus() -> MailRelayRouteStatus {
        guard let status = MobilebridgeGetMailRelayRouteStatus() else { return .none }
        return MailRelayRouteStatus(
            isConfigured: status.configured, tunnels: status.tunnels,
            lastUsedAt: status.lastUsedMs > 0 ? Date(timeIntervalSince1970: Double(status.lastUsedMs) / 1000) : nil,
            lastFailure: status.lastFailure
        )
    }

    /// The loopback SOCKS5 entry the app's own HTTPS requests use while the relay route may be needed. Ask before each
    /// use: an entry that stopped answering is replaced by a new one, on another port.
    public func startMailRelayLoopback() throws -> MailProxyConfiguration {
        var error: NSError?
        guard let entry = MobilebridgeStartMailRelayLoopback(&error) else { throw Self.map(error) }
        return MailProxyConfiguration(kind: .socks5, host: entry.host, port: entry.port, username: entry.username, password: entry.password)
    }
}
