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

/// The inbox mail this phone already announced, per account, in the Notification Service Extension or in the app: the
/// app does not announce it again when it catches up on returning to the front, nor the extension on a later wake. Kept
/// in the app's keychain group like the directory: an account id, UIDs and digests of Message-IDs, never mail content,
/// and no App Group involved. Both processes read, change and write the one item. When they do at the same moment a
/// record is lost, which costs one alert too many, never one too few.
///
/// A message is identified exactly, by mailbox epoch and UID or by its Message-ID, not by a high-water mark: when
/// several mails arrive close together, a mark at the newest one would have made every earlier, never-shown mail count
/// as announced (D03). The Message-ID holds when the server gives a message another UID, as Exchange does with one it
/// revises, or numbers the whole mailbox anew.
public final class PersonalPushAnnouncements: Sendable {
    public struct Mark: Codable, Sendable, Equatable {
        public let uidValidity: UInt32
        /// The highest UID a wake or an alert stood for: the extension's for all the inbox held then ("另有 N 封新邮件"), the
        /// app's for its own mail alone. Marks written before `recent` existed have nothing else.
        public let uid: UInt32
        /// The UIDs announced in this epoch, newest last, at most `recentLimit`. nil in a mark from an older build.
        public var recent: [UInt32]?
        /// The announced messages' Message-IDs, as `idDigest`, newest last, at most `recentLimit`. A POP3 mailbox needs
        /// them: the extension numbers its messages by position, and the app gives them UIDs of its own. The extension puts
        /// the UIDL of a POP3 message without a Message-ID here (`PersonalPushContent.Window.id(of:)`).
        public var ids: [String]?
        /// The same digests of mail this phone knows without an alert of its own: what stood in the inbox at a wake, which
        /// counted it or passed it by, and what the app has dealt with. They tell it under a new number for as long as days, so
        /// there is room for more, newest last, at most `passedLimit`. Asked only for mail past its first minutes
        /// (`PersonalPushContent.pick`): a second wake within minutes is about the next of several.
        public var passed: [String]?
        /// The highest UID the app itself has dealt with in this epoch, in front or in a background refresh: everything
        /// up to it was announced, silenced or on the screen. nil when it has not, and for a POP3 mailbox.
        public var handled: UInt32?
        public init(
            uidValidity: UInt32, uid: UInt32, recent: [UInt32]? = nil, ids: [String]? = nil, passed: [String]? = nil, handled: UInt32? = nil
        ) {
            self.uidValidity = uidValidity; self.uid = uid; self.recent = recent; self.ids = ids
            self.passed = passed; self.handled = handled
        }

        /// One message's alert.
        public init(of header: MessageHeaderDTO, uidValidity: UInt32) {
            self.init(uidValidity: uidValidity, uid: header.uid, recent: [header.uid],
                      ids: PersonalPushAnnouncements.idDigest(of: header).map { [$0] })
        }
    }

    /// Why a message is no news to this phone.
    public enum Known: String, Sendable {
        /// Read, on the server.
        case read
        /// Announced before: under this UID, or under any by its Message-ID.
        case uid, messageID = "message-id"
        /// At or below the UID the app has dealt with.
        case handled
        /// Known without an alert of its own, by its number or its digest (`Mark.passed`).
        case counted
        /// Come long before mail that stands below it (`PersonalMailNotificationPolicy.oldMail`).
        case old
    }

    /// How many announced UIDs are remembered per account: far more than arrive within a code's lifetime.
    public static let recentLimit = 64
    /// How many messages are remembered that had no alert: more than most people get in the day after which mail under a new
    /// number is told by its date.
    public static let passedLimit = 500

    private let service: String
    /// Tests count the readings: each keeps the main thread for about a millisecond.
    private let onRead: (@Sendable () -> Void)?

    public init(service: String = "com.nexusmail.personal-mail.push-announced.v1", onRead: (@Sendable () -> Void)? = nil) {
        self.service = service
        self.onRead = onRead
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
        onRead?()
        var lookup = query
        lookup[kSecReturnData as String] = true
        lookup[kSecMatchLimit as String] = kSecMatchLimitOne
        var result: AnyObject?
        guard SecItemCopyMatching(lookup as CFDictionary, &result) == errSecSuccess, let data = result as? Data else { return [:] }
        return (try? JSONDecoder().decode([String: Mark].self, from: data)) ?? [:]
    }

    /// Adds one announced message, or what a wake without new mail saw, to the account's mark.
    public func record(accountID: String, _ mark: Mark) {
        change(accountID) { Self.adding(mark, to: $0) }
    }

    /// Notes that the app has dealt with the account's inbox up to the newest of `headers`. Not for a POP3 mailbox: the
    /// extension does not know its messages by the app's UIDs. Mail in `open` it has not dealt with, and a push may still ring for it:
    /// the position stays below that mail, and what stands above is known by its digest.
    public func recordHandled(accountID: String, uidValidity: UInt32, headers: [MessageHeaderDTO], open: Set<UInt32> = []) {
        let headers = headers.filter { !open.contains($0.uid) }.sorted { $0.uid < $1.uid }
        guard !headers.isEmpty else { return }
        let end = open.min() ?? .max
        let newest = headers.last { $0.uid < end }?.uid ?? 0
        let passed = headers.compactMap(Self.idDigest(of:))
        change(accountID) { Self.handling(newest, uidValidity: uidValidity, passed: passed, by: $0) }
    }

    private func change(_ accountID: String, _ change: (Mark?) -> Mark) {
        var all = marks()
        let mark = change(all[accountID])
        guard mark != all[accountID] else { return }
        all[accountID] = mark
        guard let data = try? JSONEncoder().encode(all) else { return }
        if SecItemUpdate(query as CFDictionary, [kSecValueData as String: data] as CFDictionary) == errSecItemNotFound {
            var item = query
            item[kSecValueData as String] = data
            item[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
            _ = SecItemAdd(item as CFDictionary, nil)
        }
    }

    /// Drops the mark of a mailbox removed from this device.
    public func forget(accountID: String) {
        var all = marks()
        guard all.removeValue(forKey: accountID) != nil, let data = try? JSONEncoder().encode(all) else { return }
        _ = SecItemUpdate(query as CFDictionary, [kSecValueData as String: data] as CFDictionary)
    }

    /// The mark after announcing `mark.recent` (its UID alone when that is nil) and the Message-IDs in `mark.ids`, with
    /// `mark.passed` beside them. A new epoch starts the UIDs over; the Message-IDs hold in any.
    public static func adding(_ mark: Mark, to current: Mark?) -> Mark {
        let same = current.flatMap { $0.uidValidity == mark.uidValidity ? $0 : nil }
        return Mark(
            uidValidity: mark.uidValidity, uid: max(same?.uid ?? 0, mark.uid),
            recent: appending(mark.recent ?? [mark.uid], to: same?.recent, limit: recentLimit) ?? [],
            ids: appending(mark.ids, to: current?.ids, limit: recentLimit),
            passed: appending(mark.passed, to: current?.passed, limit: passedLimit), handled: same?.handled
        )
    }

    /// The mark once the app has dealt with the inbox up to `uid`, the messages with the digests `passed` in it.
    static func handling(_ uid: UInt32, uidValidity: UInt32, passed: [String] = [], by current: Mark?) -> Mark {
        var mark = current.flatMap { $0.uidValidity == uidValidity ? $0 : nil }
            ?? Mark(uidValidity: uidValidity, uid: 0, recent: [], ids: current?.ids, passed: current?.passed)
        mark.handled = max(uid, mark.handled ?? 0)
        mark.passed = appending(passed, to: mark.passed, limit: passedLimit)
        return mark
    }

    /// nil for none at all, as in a mark that never had any.
    private static func appending<Value: Hashable>(_ added: [Value]?, to list: [Value]?, limit: Int) -> [Value]? {
        let new = Set(added ?? [])
        let all = (list ?? []).filter { !new.contains($0) } + (added ?? [])
        return all.isEmpty ? nil : Array(all.suffix(limit))
    }

    /// What a mark keeps of a Message-ID: the same short digest the POP3 devices share (`POP3SharedState.digest`).
    public static func idDigest(_ messageID: String) -> String { POP3SharedState.digest(messageID) }

    /// The digest of the message's Message-ID; nil when it has none.
    public static func idDigest(of header: MessageHeaderDTO) -> String? {
        header.messageId.flatMap { $0.isEmpty ? nil : idDigest($0) }
    }

    /// Whether this phone already announced this message: by its Message-ID where the mark has them (so it counts
    /// whichever number it is read under), else by UID. A mark from an older build has only its high-water UID, which is
    /// read the old way.
    public static func announced(_ header: MessageHeaderDTO, uidValidity: UInt32, by mark: Mark?) -> Bool {
        known(header, id: idDigest(of: header), uidValidity: uidValidity, by: mark).contains { $0 == .messageID || $0 == .uid }
    }

    /// Everything that makes this message no news, however fresh it is. Empty for mail nobody has read or was told of, and
    /// for all this phone cannot place: without a mark, or without an `id` (its digest) under another number, mail counts as
    /// new.
    static func known(_ header: MessageHeaderDTO, id: String?, uidValidity: UInt32, by mark: Mark?) -> [Known] {
        var reasons: [Known] = header.isSeen ? [.read] : []
        guard let mark else { return reasons }
        if let ids = mark.ids, let id, ids.contains(id) { reasons.append(.messageID) }
        guard mark.uidValidity == uidValidity else { return reasons }
        if mark.recent?.contains(header.uid) ?? (header.uid <= mark.uid) { reasons.append(.uid) }
        if let handled = mark.handled, header.uid <= handled { reasons.append(.handled) }
        return reasons
    }
}
