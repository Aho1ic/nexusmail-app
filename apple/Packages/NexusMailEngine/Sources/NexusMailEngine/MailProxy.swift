import Foundation
import Network
import os
import NexusCore

/// A proxy every mail connection of the app goes through: IMAP (sync, reading, IDLE), SMTP sending, the server checks
/// when adding an account, and the HTTPS requests that belong to mail (OAuth token refresh, server discovery).
///
/// SOCKS5 hands the mail server's name to the proxy, which resolves it, so rules that route by domain (a Clash rule
/// for Gmail) apply. HTTP uses CONNECT tunnels. TLS still runs end to end with the mail server and verifies its
/// certificate; the proxy only carries the encrypted bytes.
public struct MailProxyConfiguration: Codable, Sendable, Hashable {
    public enum Kind: String, Codable, CaseIterable, Sendable {
        case socks5, http
    }

    public var kind: Kind
    public var host: String
    public var port: Int
    public var username: String
    public var password: String

    public init(kind: Kind = .socks5, host: String = "", port: Int = 0, username: String = "", password: String = "") {
        self.kind = kind
        self.host = host
        self.port = port
        self.username = username
        self.password = password
    }

    /// The host as typed, without spaces or the brackets of an IPv6 literal.
    public var trimmedHost: String {
        host.trimmingCharacters(in: .whitespacesAndNewlines).trimmingCharacters(in: CharacterSet(charactersIn: "[]"))
    }

    /// Whether the host and port can name a proxy at all.
    public var isComplete: Bool { url != nil }

    /// The URL the mail bridge takes (`socks5h://` or `http://`, with the user name and password percent-encoded), or
    /// nil when the host or port cannot be used.
    public var url: String? {
        let host = trimmedHost
        guard !host.isEmpty, (1...65_535).contains(port),
              host.unicodeScalars.allSatisfy({ !CharacterSet.whitespacesAndNewlines.contains($0) && !"/?#@".unicodeScalars.contains($0) })
        else { return nil }
        var components = URLComponents()
        components.scheme = kind == .socks5 ? "socks5h" : "http"
        if host.contains(":") {
            components.percentEncodedHost = "[\(host)]"
        } else {
            components.host = host
        }
        components.port = port
        let user = username.trimmingCharacters(in: .whitespacesAndNewlines)
        if !user.isEmpty {
            components.user = user
            if !password.isEmpty { components.password = password }
        }
        return components.string
    }

    /// The same proxy for `URLSession`.
    public var urlSessionProxy: ProxyConfiguration? {
        guard isComplete, let port = NWEndpoint.Port(rawValue: UInt16(port)) else { return nil }
        let endpoint = NWEndpoint.hostPort(host: NWEndpoint.Host(trimmedHost), port: port)
        let configuration = switch kind {
        case .socks5: ProxyConfiguration(socksv5Proxy: endpoint)
        case .http: ProxyConfiguration(httpCONNECTProxy: endpoint, tlsOptions: nil)
        }
        let user = username.trimmingCharacters(in: .whitespacesAndNewlines)
        if !user.isEmpty { configuration.applyCredential(username: user, password: password) }
        return configuration
    }
}

/// The proxy the app's mail-related HTTPS requests use, set with the mail connections' own (`PersonalMailStore`).
public enum MailProxyNetwork {
    private static let current = OSAllocatedUnfairLock<MailProxyConfiguration?>(initialState: nil)
    private static let loopback = OSAllocatedUnfairLock<(@Sendable () -> MailProxyConfiguration?)?>(initialState: nil)

    public static var configuration: MailProxyConfiguration? { current.withLock { $0 } }

    static func set(_ configuration: MailProxyConfiguration?) { current.withLock { $0 = configuration } }

    /// The relay's loopback entry (`startMailRelayLoopback`) while this device may fall back to the person's Mac. It
    /// takes the mail proxy's path itself and the Mac's when that fails, so it replaces the proxy here.
    /// Asked for again at every use: iOS closes the entry while the app is suspended, and the engine then opens another.
    public static var relayLoopback: MailProxyConfiguration? { loopback.withLock { $0 }?() }

    public static var hasRelayLoopback: Bool { loopback.withLock { $0 != nil } }

    public static func setRelayLoopback(_ entry: (@Sendable () -> MailProxyConfiguration?)?) { loopback.withLock { $0 = entry } }

    /// Sends `configuration`'s requests through the relay's loopback entry or the mail proxy, when either is set.
    public static func apply(to configuration: URLSessionConfiguration) {
        if let proxy = (relayLoopback ?? Self.configuration)?.urlSessionProxy {
            configuration.proxyConfigurations = [proxy]
        }
    }
}

extension MailEngineProtocol {
    /// Engines without a proxy (test doubles) connect directly whatever is set.
    public func setMailProxy(_ configuration: MailProxyConfiguration?) throws {
        MailProxyNetwork.set(configuration)
    }

    public func probeMailProxy(
        _ configuration: MailProxyConfiguration, host: String, port: Int, implicitTLS: Bool
    ) async throws -> Int {
        throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "此邮箱连接不支持代理。"))
    }
}
