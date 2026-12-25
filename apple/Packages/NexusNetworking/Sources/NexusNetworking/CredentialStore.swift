import Foundation
import Security
import NexusCore

public struct AuthTokens: Sendable, Equatable, CustomStringConvertible {
    public let accessToken: String
    public let refreshToken: String
    public let expiresAtMs: Int64
    public let appAccountToken: String

    public init(
        accessToken: String,
        refreshToken: String,
        expiresAtMs: Int64,
        appAccountToken: String
    ) {
        self.accessToken = accessToken
        self.refreshToken = refreshToken
        self.expiresAtMs = expiresAtMs
        self.appAccountToken = appAccountToken
    }

    /// Redacted string representation ensuring tokens are NEVER exposed to logs or diagnostics.
    public var description: String {
        "AuthTokens(accessToken: [REDACTED], refreshToken: [REDACTED], expiresAtMs: \(expiresAtMs))"
    }

    public func isExpired(at currentTimeMs: Int64 = Int64(Date().timeIntervalSince1970 * 1000)) -> Bool {
        return currentTimeMs >= expiresAtMs
    }
}

/// What a gateway profile authenticates with. Each kind is sent its own way, and only to its own origin.
public enum GatewayCredential: Sendable, Equatable, CustomStringConvertible {
    /// A self-hosted Gateway v2 node's owner token (`NEXUSMAIL_GATEWAY_OWNER_TOKEN`), sent as
    /// `Authorization: Bearer`. It does not expire and is not refreshed.
    case ownerToken(String)
    /// A legacy v1 node's instance master key, sent as `X-API-Key`. It grants the whole instance, which is
    /// why the setup screen labels this path as the full-access legacy protocol (§7.2 item 5).
    case legacyAPIKey(String)
    /// An official account session issued by the control plane: the access token is sent as
    /// `Authorization: Bearer` and rotated through `POST /auth/refresh` when the gateway answers 401.
    case official(AuthTokens)

    public var description: String {
        switch self {
        case .ownerToken: "GatewayCredential.ownerToken([REDACTED])"
        case .legacyAPIKey: "GatewayCredential.legacyAPIKey([REDACTED])"
        case .official(let tokens): "GatewayCredential.official(\(tokens))"
        }
    }
}

/// A credential and the origin it was issued for.
///
/// The origin is part of the record, not a lookup key: a token entered for one node must never be attached to a
/// request for another, including after the profile's address is edited or a redirect moves the conversation.
public struct StoredGatewayCredential: Sendable, Equatable, CustomStringConvertible {
    /// `scheme://host[:port]`, lowercased, with the scheme's default port omitted.
    public let origin: URL
    public let credential: GatewayCredential

    public init(origin: URL, credential: GatewayCredential) {
        self.origin = Self.normalized(origin) ?? origin
        self.credential = credential
    }

    /// Whether a request to `url` goes to the origin this credential belongs to.
    public func covers(_ url: URL) -> Bool {
        guard let candidate = Self.normalized(url) else { return false }
        return candidate == origin
    }

    public var description: String { "StoredGatewayCredential(origin: \(origin), \(credential))" }

    static func normalized(_ url: URL) -> URL? {
        guard let scheme = url.scheme?.lowercased(), scheme == "https" || scheme == "http",
              let host = url.host?.lowercased(), !host.isEmpty else { return nil }
        var components = URLComponents()
        components.scheme = scheme
        components.host = host
        if let port = url.port, port != (scheme == "https" ? 443 : 80) {
            components.port = port
        }
        return components.url
    }
}

public protocol CredentialStoreProtocol: Sendable {
    func saveCredential(_ credential: StoredGatewayCredential, for profileId: ProfileID) throws
    func loadCredential(for profileId: ProfileID) throws -> StoredGatewayCredential?
    func deleteCredential(for profileId: ProfileID) throws
}

extension CredentialStoreProtocol {
    /// The official session stored for a profile, if that is what it holds.
    public func loadTokens(for profileId: ProfileID) throws -> AuthTokens? {
        guard case .official(let tokens)? = try loadCredential(for: profileId)?.credential else { return nil }
        return tokens
    }
}

/// In-memory credential store for tests and isolated evaluation.
public final class InMemoryCredentialStore: CredentialStoreProtocol, @unchecked Sendable {
    private var storage: [ProfileID: StoredGatewayCredential] = [:]
    private let lock = NSLock()

    public init() {}

    public func saveCredential(_ credential: StoredGatewayCredential, for profileId: ProfileID) throws {
        lock.withLock { storage[profileId] = credential }
    }

    public func loadCredential(for profileId: ProfileID) throws -> StoredGatewayCredential? {
        lock.withLock { storage[profileId] }
    }

    public func deleteCredential(for profileId: ProfileID) throws {
        _ = lock.withLock { storage.removeValue(forKey: profileId) }
    }
}

/// Keychain-backed credential store for the production runtime.
///
/// Items are `AfterFirstUnlockThisDeviceOnly` and not synchronizable: a gateway credential (and above all a
/// legacy instance master key) stays on the device that entered it. The default access group is used, which
/// is the app's private one; the shared OTP group must never hold these.
///
/// A saved credential replaces the stored one in place. Deleting it first and adding the new one left nothing stored
/// when the app was ended, or the write refused, between the two: for a session just rotated, a sign-out.
public final class KeychainCredentialStore: CredentialStoreProtocol, @unchecked Sendable {
    /// The Keychain calls that write, so a test can refuse one.
    struct Writing: Sendable {
        var update: @Sendable (_ query: [String: Any], _ changes: [String: Any]) -> OSStatus = {
            SecItemUpdate($0 as CFDictionary, $1 as CFDictionary)
        }
        var add: @Sendable (_ item: [String: Any]) -> OSStatus = { SecItemAdd($0 as CFDictionary, nil) }
    }

    private let servicePrefix: String
    private let accessGroup: String?
    private let writing: Writing
    private static let account = "gateway-credential"

    public convenience init(servicePrefix: String = "com.nexusmail.credentials", accessGroup: String? = nil) {
        self.init(servicePrefix: servicePrefix, accessGroup: accessGroup, writing: Writing())
    }

    init(servicePrefix: String, accessGroup: String?, writing: Writing) {
        self.servicePrefix = servicePrefix
        self.accessGroup = accessGroup
        self.writing = writing
    }

    private func query(for profileId: ProfileID) -> [String: Any] {
        var query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: "\(servicePrefix).\(profileId.rawValue)",
            kSecAttrAccount as String: Self.account,
        ]
        if let accessGroup {
            query[kSecAttrAccessGroup as String] = accessGroup
        }
        return query
    }

    public func saveCredential(_ credential: StoredGatewayCredential, for profileId: ProfileID) throws {
        // Only the value changes; what the item may be read with was settled when it was added.
        let value = [kSecValueData as String: try Self.encode(credential)]
        var status = writing.update(query(for: profileId), value)
        if status == errSecItemNotFound {
            var item = query(for: profileId).merging(value) { $1 }
            item[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
            status = writing.add(item)
        }
        guard status == errSecSuccess else {
            throw PlatformError(code: .unknown, message: "Keychain write failed: \(status)")
        }
    }

    public func loadCredential(for profileId: ProfileID) throws -> StoredGatewayCredential? {
        var lookup = query(for: profileId)
        lookup[kSecReturnData as String] = true
        lookup[kSecMatchLimit as String] = kSecMatchLimitOne
        var result: AnyObject?
        let status = SecItemCopyMatching(lookup as CFDictionary, &result)
        if status == errSecItemNotFound {
            return nil
        }
        guard status == errSecSuccess, let data = result as? Data else {
            throw PlatformError(code: .unknown, message: "Keychain read failed: \(status)")
        }
        return Self.decode(data)
    }

    public func deleteCredential(for profileId: ProfileID) throws {
        let status = SecItemDelete(query(for: profileId) as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else {
            throw PlatformError(code: .unknown, message: "Keychain delete failed: \(status)")
        }
    }

    private struct Record: Codable {
        var version = 1
        var origin: String
        var kind: String
        var secret: String?
        var access: String?
        var refresh: String?
        var expiresAtMs: Int64?
        var appAccountToken: String?
    }

    static func encode(_ stored: StoredGatewayCredential) throws -> Data {
        var record = Record(origin: stored.origin.absoluteString, kind: "")
        switch stored.credential {
        case .ownerToken(let token):
            record.kind = "owner_token"
            record.secret = token
        case .legacyAPIKey(let key):
            record.kind = "api_key"
            record.secret = key
        case .official(let tokens):
            record.kind = "official"
            record.access = tokens.accessToken
            record.refresh = tokens.refreshToken
            record.expiresAtMs = tokens.expiresAtMs
            record.appAccountToken = tokens.appAccountToken
        }
        do {
            return try JSONEncoder().encode(record)
        } catch {
            throw PlatformError(code: .unknown, message: "Credential serialization failed")
        }
    }

    /// nil for anything that is not a complete, origin-bound record of a known kind.
    static func decode(_ data: Data) -> StoredGatewayCredential? {
        guard let record = try? JSONDecoder().decode(Record.self, from: data), record.version == 1,
              let origin = URL(string: record.origin), StoredGatewayCredential.normalized(origin) == origin else {
            return nil
        }
        let credential: GatewayCredential
        switch record.kind {
        case "owner_token":
            guard let secret = record.secret, !secret.isEmpty else { return nil }
            credential = .ownerToken(secret)
        case "api_key":
            guard let secret = record.secret, !secret.isEmpty else { return nil }
            credential = .legacyAPIKey(secret)
        case "official":
            guard let access = record.access, let refresh = record.refresh, let expires = record.expiresAtMs,
                  let account = record.appAccountToken else { return nil }
            credential = .official(AuthTokens(
                accessToken: access, refreshToken: refresh, expiresAtMs: expires, appAccountToken: account
            ))
        default:
            return nil
        }
        return StoredGatewayCredential(origin: origin, credential: credential)
    }
}
