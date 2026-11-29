import Foundation
import NexusMailEngine
import Security
import NexusCore

/// What the Notification Service Extension needs to reach an account's mailbox: the provider and the keychain
/// reference of its credential. No address, folder or message data.
public struct PersonalPushDirectoryEntry: Codable, Sendable, Equatable {
    public let accountID: String
    public let provider: String
    public let credentialReference: String
    /// The profile the account belongs to, which names a code the extension stores. Absent in directories written
    /// before it existed; the extension then shows the mail but stores no code.
    public var profileID: String? = nil
    /// The servers of a mailbox that is not a preset; nil for a preset account and in older directories.
    public var server: MailServerSettings? = nil

    public init(
        accountID: String, provider: String, credentialReference: String, profileID: String? = nil,
        server: MailServerSettings? = nil
    ) {
        self.accountID = accountID; self.provider = provider; self.credentialReference = credentialReference
        self.profileID = profileID; self.server = server
    }
}

public protocol PersonalPushDirectoryStore: Sendable {
    func save(_ entries: [PersonalPushDirectoryEntry]) throws
    func load() throws -> [PersonalPushDirectoryEntry]
}

/// Kept in the app's own keychain group, beside the credentials it points at, which the extension also holds. The
/// extension therefore never opens the mail database and no App Group carries personal-mail data.
public final class PersonalKeychainPushDirectory: PersonalPushDirectoryStore, Sendable {
    private let service: String

    public init(service: String = "com.nexusmail.personal-mail.push-directory.v1") {
        self.service = service
    }

    private var query: [String: Any] {
        [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: "accounts",
            kSecAttrSynchronizable as String: false,
            kSecUseDataProtectionKeychain as String: true,
        ]
    }

    public func save(_ entries: [PersonalPushDirectoryEntry]) throws {
        let data = try JSONEncoder().encode(entries)
        let update = SecItemUpdate(query as CFDictionary, [kSecValueData as String: data] as CFDictionary)
        if update == errSecSuccess { return }
        guard update == errSecItemNotFound else {
            throw PlatformError(code: .unknown, message: String(localized: "无法更新通知所需的账号目录。"))
        }
        var item = query
        item[kSecValueData as String] = data
        // Readable by the extension while the phone is locked, after the first unlock since boot, like the credentials.
        item[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        guard SecItemAdd(item as CFDictionary, nil) == errSecSuccess else {
            throw PlatformError(code: .unknown, message: String(localized: "无法保存通知所需的账号目录。"))
        }
    }

    public func load() throws -> [PersonalPushDirectoryEntry] {
        var lookup = query
        lookup[kSecReturnData as String] = true
        lookup[kSecMatchLimit as String] = kSecMatchLimitOne
        var result: AnyObject?
        let status = SecItemCopyMatching(lookup as CFDictionary, &result)
        if status == errSecItemNotFound { return [] }
        guard status == errSecSuccess, let data = result as? Data else {
            throw PlatformError(code: .unknown, message: String(localized: "无法读取通知所需的账号目录。"))
        }
        return try JSONDecoder().decode([PersonalPushDirectoryEntry].self, from: data)
    }
}

/// The messages the Notification Service Extension already announced, per account, so the app does not announce the
/// same mail again when it catches up on returning to the front, and the extension does not announce one mail twice.
/// Kept in the app's keychain group like the directory: an account id and UIDs, never mail content, and no App Group
/// involved.
///
/// A message is identified exactly (mailbox epoch and UID), not by a high-water mark: when several mails arrive close
/// together, a mark at the newest one would have made every earlier, never-shown mail count as announced (D03).
public final class PersonalPushAnnouncements: Sendable {
    public struct Mark: Codable, Sendable, Equatable {
        public let uidValidity: UInt32
        /// The newest announced UID, kept for marks written before `recent` existed.
        public let uid: UInt32
        /// The UIDs announced in this epoch, newest last, at most `recentLimit`. nil in a mark from an older build.
        public var recent: [UInt32]?
        public init(uidValidity: UInt32, uid: UInt32, recent: [UInt32]? = nil) {
            self.uidValidity = uidValidity; self.uid = uid; self.recent = recent
        }
    }

    /// How many announced UIDs are remembered per account: far more than arrive within a code's lifetime.
    public static let recentLimit = 64

    private let service: String

    public init(service: String = "com.nexusmail.personal-mail.push-announced.v1") {
        self.service = service
    }

    private var query: [String: Any] {
        [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: "marks",
            kSecAttrSynchronizable as String: false,
            kSecUseDataProtectionKeychain as String: true,
        ]
    }

    public func marks() -> [String: Mark] {
        var lookup = query
        lookup[kSecReturnData as String] = true
        lookup[kSecMatchLimit as String] = kSecMatchLimitOne
        var result: AnyObject?
        guard SecItemCopyMatching(lookup as CFDictionary, &result) == errSecSuccess, let data = result as? Data else { return [:] }
        return (try? JSONDecoder().decode([String: Mark].self, from: data)) ?? [:]
    }

    /// Adds one announced message to the account's mark. A new epoch starts the list over.
    public func record(accountID: String, _ mark: Mark) {
        var all = marks()
        all[accountID] = Self.adding(mark, to: all[accountID])
        guard let data = try? JSONEncoder().encode(all) else { return }
        if SecItemUpdate(query as CFDictionary, [kSecValueData as String: data] as CFDictionary) == errSecItemNotFound {
            var item = query
            item[kSecValueData as String] = data
            item[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
            _ = SecItemAdd(item as CFDictionary, nil)
        }
    }

    /// The mark after announcing `mark.uid`.
    public static func adding(_ mark: Mark, to current: Mark?) -> Mark {
        guard let current, current.uidValidity == mark.uidValidity else {
            return Mark(uidValidity: mark.uidValidity, uid: mark.uid, recent: [mark.uid])
        }
        var recent = (current.recent ?? []).filter { $0 != mark.uid } + [mark.uid]
        if recent.count > recentLimit { recent.removeFirst(recent.count - recentLimit) }
        return Mark(uidValidity: mark.uidValidity, uid: max(current.uid, mark.uid), recent: recent)
    }

    /// Whether the extension already announced this message. A mark from an older build has only its high-water UID,
    /// which is read the old way.
    public static func announced(_ header: MessageHeaderDTO, uidValidity: UInt32, by mark: Mark?) -> Bool {
        guard let mark, mark.uidValidity == uidValidity else { return false }
        if let recent = mark.recent { return recent.contains(header.uid) }
        return header.uid <= mark.uid
    }
}
