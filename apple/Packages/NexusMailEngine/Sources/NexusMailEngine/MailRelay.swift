import Foundation
import NexusCore

// The mail relay: a phone reaches mail servers through a Mac of the same person on the same Wi-Fi when its own path
// does not work. The Mac forwards bytes that are TLS end to end with the mail server; both ends prove one pairing key
// that only the person's devices receive (iCloud Keychain). Protocol and policy: mobilebridge/relay_protocol.go.

/// What the Mac's relay reports.
public struct MailRelayHostStatus: Sendable, Equatable {
    public var isRunning: Bool
    public var port: Int
    /// Connections being forwarded now.
    public var tunnels: Int
    /// The devices with a connection open now, as they name themselves.
    public var devices: [String]
    /// Connections turned away since the relay started (a wrong key, a target it does not forward).
    public var refused: Int
    public var lastActiveAt: Date?

    public init(isRunning: Bool, port: Int, tunnels: Int, devices: [String], refused: Int, lastActiveAt: Date?) {
        self.isRunning = isRunning
        self.port = port
        self.tunnels = tunnels
        self.devices = devices
        self.refused = refused
        self.lastActiveAt = lastActiveAt
    }

    public static let stopped = MailRelayHostStatus(isRunning: false, port: 0, tunnels: 0, devices: [], refused: 0, lastActiveAt: nil)
}

/// Where a phone finds its Mac's relay: the addresses Bonjour resolved, the pairing key, and how the phone names
/// itself on the Mac.
public struct MailRelayRoute: Sendable, Equatable {
    public var addresses: [String]
    public var key: Data
    public var deviceName: String

    public init(addresses: [String], key: Data, deviceName: String) {
        self.addresses = addresses
        self.key = key
        self.deviceName = deviceName
    }
}

/// What the phone's relay route reports.
public struct MailRelayRouteStatus: Sendable, Equatable {
    public var isConfigured: Bool
    /// Connections going through the Mac now.
    public var tunnels: Int
    public var lastUsedAt: Date?
    /// Why the last tunnel through the Mac did not open, for the diagnostics record; empty after one that did.
    public var lastFailure: String

    public init(isConfigured: Bool, tunnels: Int, lastUsedAt: Date?, lastFailure: String = "") {
        self.lastFailure = lastFailure
        self.isConfigured = isConfigured
        self.tunnels = tunnels
        self.lastUsedAt = lastUsedAt
    }

    public static let none = MailRelayRouteStatus(isConfigured: false, tunnels: 0, lastUsedAt: nil)
}

extension MailEngineProtocol {
    /// Engines without a relay (test doubles) cannot host one.
    public func startMailRelay(key: Data) throws -> Int {
        throw PlatformError(code: .capabilityNotAllowed, message: "This mail engine has no relay")
    }

    public func stopMailRelay() {}

    public func mailRelayStatus() -> MailRelayHostStatus { .stopped }

    public func setMailRelayRoute(_ route: MailRelayRoute?) throws {}

    public func pingMailRelay(address: String, key: Data, deviceName: String) async throws {
        throw PlatformError(code: .capabilityNotAllowed, message: "This mail engine has no relay")
    }

    public func mailRelayRouteStatus() -> MailRelayRouteStatus { .none }

    public func startMailRelayLoopback() throws -> MailProxyConfiguration {
        throw PlatformError(code: .capabilityNotAllowed, message: "This mail engine has no relay")
    }
}
