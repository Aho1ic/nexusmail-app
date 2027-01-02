import Foundation
import Security
import NexusCore

/// Personal-mail credentials never share the gateway or OTP credential namespace.
public struct PersonalAccountCredential: Codable, Sendable, CustomStringConvertible {
    public let username: String
    public let secret: String
    /// When the person signed in with the provider, for an OAuth credential: the provider replaces the refresh token by
    /// itself, and account sync hands on only what a sign-in brought. Nil for a password, and from before this was kept.
    public let signedInAtMs: Int64?

    public init(username: String, secret: String, signedInAtMs: Int64? = nil) {
        self.username = username
        self.secret = secret
        self.signedInAtMs = signedInAtMs
    }

    public var description: String { "PersonalAccountCredential(<redacted>)" }

    /// A provider that takes both a password and OAuth (Gmail) keeps an OAuth sign-in as this prefix and the refresh
    /// token, so the credential itself says how it logs in wherever it goes: account sync, the push extension, a
    /// re-sign-in. A provider that takes only OAuth (Outlook) keeps the bare refresh token, as it always has.
    public static let oauthGrantPrefix = "oauth2:"

    public var isOAuthGrant: Bool { secret.hasPrefix(Self.oauthGrantPrefix) }

    /// The refresh token of an OAuth credential, without the prefix.
    public var refreshToken: String { isOAuthGrant ? String(secret.dropFirst(Self.oauthGrantPrefix.count)) : secret }

    /// The same credential with another refresh token, marked as this one is; `signedInAtMs` when it is from a new sign-in.
    public func withRefreshToken(_ token: String, signedInAtMs: Int64? = nil) -> PersonalAccountCredential {
        PersonalAccountCredential(username: username, secret: isOAuthGrant ? Self.oauthGrantPrefix + token : token,
                                  signedInAtMs: signedInAtMs ?? self.signedInAtMs)
    }
}

public protocol PersonalAccountCredentialStore: Sendable {
    /// Stores the credential of a new account. Fails if the reference already holds one.
    func save(_ credential: PersonalAccountCredential, reference: String) throws
    /// Overwrites the credential an account already has (a new authorization code, a re-sign-in, a rotated refresh
    /// token), keeping its reference. Fails if the reference holds none.
    func replace(_ credential: PersonalAccountCredential, reference: String) throws
    func load(reference: String) throws -> PersonalAccountCredential?
    func delete(reference: String) throws
}

/// App-private, account-scoped and deliberately separate from the shared OTP group.
public final class PersonalKeychainCredentialStore: PersonalAccountCredentialStore, Sendable {
    private let service: String

    public init(service: String = "com.nexusmail.personal-mail.accounts.v1") {
        self.service = service
    }

    private func query(reference: String) -> [String: Any] {
        [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: reference,
            kSecAttrSynchronizable as String: false,
            kSecUseDataProtectionKeychain as String: true,
        ]
    }

    public func save(_ credential: PersonalAccountCredential, reference: String) throws {
        var item = query(reference: reference)
        item[kSecValueData as String] = try JSONEncoder().encode(credential)
        item[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        // References are new UUIDs. Never delete/replace another account's credential.
        guard SecItemAdd(item as CFDictionary, nil) == errSecSuccess else {
            throw PlatformError(code: .unknown, message: String(localized: "无法安全保存邮箱凭据，请解锁设备后重试。"), reason: PlatformErrorReason.keychainNotSaved)
        }
    }

    public func replace(_ credential: PersonalAccountCredential, reference: String) throws {
        let attributes: [String: Any] = [kSecValueData as String: try JSONEncoder().encode(credential)]
        // SecItemAdd on the same reference fails as a duplicate; an existing item can only be updated in place.
        guard SecItemUpdate(query(reference: reference) as CFDictionary, attributes as CFDictionary) == errSecSuccess else {
            throw PlatformError(code: .unknown, message: String(localized: "无法安全保存邮箱凭据，请解锁设备后重试。"), reason: PlatformErrorReason.keychainNotSaved)
        }
    }

    public func load(reference: String) throws -> PersonalAccountCredential? {
        var lookup = query(reference: reference)
        lookup[kSecReturnData as String] = true
        lookup[kSecMatchLimit as String] = kSecMatchLimitOne
        var result: AnyObject?
        let status = SecItemCopyMatching(lookup as CFDictionary, &result)
        if status == errSecItemNotFound { return nil }
        guard status == errSecSuccess, let data = result as? Data,
              let credential = try? JSONDecoder().decode(PersonalAccountCredential.self, from: data) else {
            throw PlatformError(code: .unknown, message: String(localized: "无法读取邮箱凭据，请解锁设备后重试。"), reason: PlatformErrorReason.keychainUnreadable)
        }
        return credential
    }

    public func delete(reference: String) throws {
        let status = SecItemDelete(query(reference: reference) as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else {
            throw PlatformError(code: .unknown, message: String(localized: "无法清理未保存账号的凭据，请解锁设备后重试。"))
        }
    }
}
