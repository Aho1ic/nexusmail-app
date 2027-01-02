import CryptoKit
import Foundation
import Security
import NexusCore

/// One mailbox as it travels between the person's devices: where it is, and the secret it signs in with (an app
/// password / authorization code, or an OAuth refresh token).
///
/// Deleting a mailbox on a device adds that device to `removedBy`: it is not added there again by itself, but offered
/// (`PersonalSettingsSync.pendingAccounts`), and so is any other entry with its address. `removed` with no secret means
/// no device that syncs has it any more; a device that still has it writes it back, so the others keep getting it.
public struct SyncedAccount: Codable, Equatable, Sendable {
    public var key: String
    public var provider: String
    public var address: String
    /// `MailServerSettings.encoded` for a mailbox outside the presets; empty for a preset.
    public var serverSettings: String
    public var secret: String
    public var updatedAtMs: Int64
    public var removed: Bool
    /// The devices (`PersonalSettingsSync.deviceID`) that deleted it. Optional: copies written before it existed have
    /// none; a mark from then is `unknownRemover`, since which device deleted it was not kept.
    public var removedBy: [String]?
    /// `graph` for a mailbox read over Microsoft Graph (`MailReceiving`), `pop3` for one read over POP3; nil for IMAP,
    /// and in copies written before it existed. Another device adds the mailbox the same way, since its IMAP may well
    /// refuse it. A POP3 mailbox's server settings say so too, and are what the adding device goes by.
    public var receiving: String? = nil

    public static let unknownRemover = "unknown"

    /// Whether `deviceID` deleted it (or might have: a mark of unknown origin), so it is offered there rather than
    /// added.
    func wasRemoved(by deviceID: String) -> Bool {
        guard let removedBy else { return false }
        return removedBy.contains(deviceID) || removedBy.contains(Self.unknownRemover)
    }

    /// Whether both are kept by the same servers, so that the secret of one is for the other too. The key has the address
    /// alone: a mailbox that moved, removed on one device and added again with its new servers, has the same one while the
    /// other devices still have the servers from before, whose owner is not to get the new password. A preset's servers are
    /// the provider's.
    func isSamePlace(as other: SyncedAccount) -> Bool {
        guard provider == MailServerSettings.customProvider else { return provider == other.provider }
        guard let mine = MailServerSettings.decode(serverSettings), let others = MailServerSettings.decode(other.serverSettings) else { return false }
        return !mine.hosts.isDisjoint(with: others.hosts)
    }

    /// Written by a device that reads the mailbox over IMAP, where another way is on the list.
    mutating func keepWay(of synced: SyncedAccount) {
        guard receiving == nil, synced.receiving != nil, isSamePlace(as: synced) else { return }
        receiving = synced.receiving
        // With the servers it is for, when the entry has those.
        if let way = ReceivingWay(provider: synced.provider, receiving: synced.receiving ?? "", serverSettings: synced.serverSettings) {
            serverSettings = way.serverSettings
        }
    }
}

public struct SyncedAccounts: Codable, Equatable, Sendable {
    public var version = 1
    public var accounts: [SyncedAccount]
    /// As in `SyncedSettings`.
    public var generation: Int64? = nil

    var writtenAtMs: Int64 { accounts.map(\.updatedAtMs).max() ?? 0 }
}

/// How one device receives its mailboxes, by their keys: what another whose server refuses it can try (`mendReceiving`),
/// and the choices that go for all devices (`MailServerSettings.POP3Server.following`).
public struct DeviceReceiving: Codable, Equatable, Sendable {
    public struct Mailbox: Codable, Equatable, Sendable {
        /// As in `mail_accounts`.
        public var receiving: String
        public var serverSettings: String
        /// Whether mail comes in this way there.
        public var works: Bool
    }

    public var device: String
    public var updatedAtMs: Int64
    /// As in `SyncedSettings`.
    public var generation: Int64?
    public var mailboxes: [String: Mailbox]
}

/// Where the synced mailboxes live.
public protocol AccountSyncBackend: Sendable {
    func load() throws -> SyncedAccounts?
    func save(_ value: SyncedAccounts) throws
    /// Deletes the mailboxes and their secrets, for every device.
    func erase() throws
    /// Every device's, this one's included.
    func loadReceiving() throws -> [DeviceReceiving]
    func saveReceiving(_ value: DeviceReceiving) throws
    /// Deletes one device's, or with nil every device's.
    func eraseReceiving(device: String?) throws
}

extension AccountSyncBackend {
    public func loadReceiving() throws -> [DeviceReceiving] { [] }
    public func saveReceiving(_ value: DeviceReceiving) throws {}
    public func eraseReceiving(device: String?) throws {}
}

/// The mailboxes and their secrets as one item in iCloud Keychain, apart from the settings item: end-to-end
/// encrypted by Apple, shared by the devices of one Apple Account, and never sent to a NexusMail server — the secrets
/// are personal-mail credentials.
///
/// Which mailboxes are read over Microsoft Graph is also kept in an item of its own (`receivingAccount`): a device
/// with a version from before Graph reads and writes the list without `receiving`, and would otherwise drop it for
/// every device. That item is one such a version never touches; `load` puts its marks back on the list.
///
/// How each device receives them is one more item per device, which only that device writes (`DeviceReceiving`): whoever
/// writes the list writes all of it, and would put back what another device had just changed.
public final class KeychainAccountSyncBackend: AccountSyncBackend {
    private let service: String
    private static let account = "personal-accounts"
    private static let receivingAccount = "personal-accounts-receiving"
    private static let devicePrefix = "receiving|"

    public init(service: String = "com.nexusmail.account-sync.v1") { self.service = service }

    private func query(_ account: String) -> [String: Any] {
        [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
            kSecAttrSynchronizable as String: true,
            kSecUseDataProtectionKeychain as String: true,
        ]
    }

    private func read(_ account: String) throws -> Data? {
        var request = query(account)
        request[kSecReturnData as String] = true
        request[kSecMatchLimit as String] = kSecMatchLimitOne
        var result: CFTypeRef?
        let status = SecItemCopyMatching(request as CFDictionary, &result)
        if status == errSecItemNotFound { return nil }
        guard status == errSecSuccess, let data = result as? Data else {
            throw PlatformError(code: .unknown, message: String(localized: "无法读取同步的邮箱，请解锁设备后重试。"))
        }
        return data
    }

    private func write(_ data: Data, _ account: String) throws {
        var status = SecItemUpdate(query(account) as CFDictionary, [kSecValueData as String: data] as CFDictionary)
        if status == errSecItemNotFound {
            var item = query(account)
            item[kSecValueData as String] = data
            item[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlock
            status = SecItemAdd(item as CFDictionary, nil)
        }
        guard status == errSecSuccess else {
            throw PlatformError(code: .unknown, message: String(localized: "无法写入同步的邮箱，请确认已开启 iCloud 钥匙串。"))
        }
    }

    public func load() throws -> SyncedAccounts? {
        guard let data = try read(Self.account) else { return nil }
        let value = try JSONDecoder().decode(SyncedAccounts.self, from: data)
        let marks = (try? read(Self.receivingAccount)).flatMap { $0 }
            .flatMap { try? JSONDecoder().decode([String: String].self, from: $0) } ?? [:]
        return SyncedAccounts.merged(value, receiving: marks)
    }

    public func save(_ value: SyncedAccounts) throws {
        try write(try JSONEncoder().encode(value), Self.account)
        try write(try JSONEncoder().encode(value.receivingMarks), Self.receivingAccount)
    }

    public func erase() throws {
        let statuses = [Self.account, Self.receivingAccount].map { SecItemDelete(query($0) as CFDictionary) }
        guard statuses.allSatisfy({ $0 == errSecSuccess || $0 == errSecItemNotFound }) else {
            throw PlatformError(code: .unknown, message: String(localized: "无法删除同步的副本，请解锁设备后重试。"))
        }
    }

    private func deviceItems() throws -> [String] {
        var request = query("")
        request[kSecAttrAccount as String] = nil
        request[kSecReturnAttributes as String] = true
        request[kSecMatchLimit as String] = kSecMatchLimitAll
        var result: CFTypeRef?
        let status = SecItemCopyMatching(request as CFDictionary, &result)
        if status == errSecItemNotFound { return [] }
        guard status == errSecSuccess, let items = result as? [[String: Any]] else {
            throw PlatformError(code: .unknown, message: String(localized: "无法读取同步的邮箱，请解锁设备后重试。"))
        }
        return items.compactMap { $0[kSecAttrAccount as String] as? String }.filter { $0.hasPrefix(Self.devicePrefix) }
    }

    public func loadReceiving() throws -> [DeviceReceiving] {
        // One a later version wrote in a form this one cannot read is left alone.
        try deviceItems().compactMap { name in try read(name).flatMap { try? JSONDecoder().decode(DeviceReceiving.self, from: $0) } }
    }

    public func saveReceiving(_ value: DeviceReceiving) throws {
        try write(try JSONEncoder().encode(value), Self.devicePrefix + value.device)
    }

    public func eraseReceiving(device: String?) throws {
        let names = try deviceItems().filter { name in device.map { name == Self.devicePrefix + $0 } ?? true }
        let statuses = names.map { SecItemDelete(query($0) as CFDictionary) }
        guard statuses.allSatisfy({ $0 == errSecSuccess || $0 == errSecItemNotFound }) else {
            throw PlatformError(code: .unknown, message: String(localized: "无法删除同步的副本，请解锁设备后重试。"))
        }
    }
}

extension SyncedAccounts {
    /// The mailboxes read over Graph, by key: what the item of its own keeps.
    var receivingMarks: [String: String] {
        Dictionary(accounts.compactMap { entry in entry.receiving.map { (entry.key, $0) } }, uniquingKeysWith: { first, _ in first })
    }

    /// The list with the marks a version from before Graph left out put back (an entry that has its own keeps it).
    static func merged(_ value: SyncedAccounts, receiving marks: [String: String]) -> SyncedAccounts {
        var merged = value
        for index in merged.accounts.indices where merged.accounts[index].receiving == nil {
            merged.accounts[index].receiving = marks[merged.accounts[index].key]
        }
        return merged
    }
}

extension PersonalMailStore {
    /// A local mailbox with what another device needs to add it.
    struct SyncableAccount {
        let accountID: String
        let entry: SyncedAccount
        /// The secret is a sign-in's refresh token, which its provider may replace at every use.
        var renewsItself = false
        /// When the person last signed in here, as far as this device knows.
        var signedInAtMs: Int64 = 0
    }

    /// The local mailboxes as synced entries, and whether that is all of them.
    struct SyncableAccounts {
        var accounts: [SyncableAccount]
        /// The mailboxes whose login did not come along to this device (`SavedLogin`); the secret is no more than the mark of a
        /// sign-in on the provider's page.
        var missing: [SyncableAccount] = []
        /// False when the database could not be read or some mailbox's address or secret could not: the list is
        /// then not a statement of which mailboxes this device has, and nothing may be marked removed from it.
        var complete: Bool
    }

    /// Every local mailbox whose address and secret can be read, as synced entries.
    func syncableAccounts(nowMs: Int64) -> SyncableAccounts {
        guard let rows = try? openDatabase().query(sql: """
            SELECT a.id, a.provider, a.credential_ref, a.server_settings, a.receiving FROM mail_accounts a
            JOIN profiles p ON p.id = a.profile_id
            WHERE p.kind = ? AND p.is_active = 1 AND a.health != 'deleting_local' AND a.receiving != 'archive' ORDER BY a.id;
            """, bindings: [ProfileKind.localA.rawValue]) else { return SyncableAccounts(accounts: [], complete: false) }
        var complete = true
        var missing: [SyncableAccount] = []
        let accounts: [SyncableAccount] = rows.compactMap { row in
            guard let id = row["id"] as? String, let provider = row["provider"] as? String,
                  let reference = row["credential_ref"] as? String, let db = try? openDatabase(),
                  let saved = try? savedLogin(accountID: id, provider: provider, reference: reference, db: db) else {
                complete = false
                return nil
            }
            let credential = saved.credential
            let address = credential.username.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !address.isEmpty, saved.isMissing || !credential.secret.isEmpty else {
                complete = false
                return nil
            }
            let account = SyncableAccount(accountID: id, entry: SyncedAccount(
                key: "\(provider):\(address.lowercased())", provider: provider, address: address,
                serverSettings: provider == MailServerSettings.customProvider ? (row["server_settings"] as? String ?? "") : "",
                secret: credential.secret, updatedAtMs: nowMs, removed: false,
                receiving: [MailReceiving.graph, MailReceiving.pop3, MailReceiving.ews].contains(row["receiving"] as? String ?? "") ? row["receiving"] as? String : nil
            ), renewsItself: PersonalAccountLogin.isOAuth(provider, credential: credential), signedInAtMs: credential.signedInAtMs ?? 0)
            guard saved.isMissing else { return account }
            complete = false
            missing.append(account)
            return nil
        }
        return SyncableAccounts(accounts: accounts, missing: missing, complete: complete)
    }

    /// Adds a mailbox another device synced, without signing in first: it shows at once, and its first sync (started
    /// here) says whether this device can reach it, the way any mailbox's sync does. `way`: how a device receives it that
    /// gets its mail; without one, over the servers the entry has. A mailbox with the same address under any provider is
    /// refused, as in a manual add.
    func importSyncedAccount(_ entry: SyncedAccount, way: ReceivingWay? = nil) async throws {
        guard !isAddingAccount else { throw CancellationError() }
        guard entry.provider == MailServerSettings.customProvider || MailServerSettings.resolve(provider: entry.provider, stored: "") != nil else {
            throw PlatformError(code: .invalidRequest, message: "synced mailbox has an unknown provider")
        }
        guard let way = way ?? ReceivingWay(listed: entry) else {
            throw PlatformError(code: .invalidRequest, message: "synced mailbox has no usable servers")
        }
        let username = entry.address.trimmingCharacters(in: .whitespacesAndNewlines)
        let parts = username.split(separator: "@", omittingEmptySubsequences: false)
        guard parts.count == 2, parts.allSatisfy({ !$0.isEmpty }), !entry.secret.isEmpty else {
            throw PlatformError(code: .invalidRequest, message: "synced mailbox is incomplete")
        }
        let db = try openDatabase()
        let profileID = try db.query(
            sql: "SELECT id FROM profiles WHERE kind = ? AND is_active = 1 ORDER BY created_at_ms, id LIMIT 1;",
            bindings: [ProfileKind.localA.rawValue]
        ).first?["id"] as? String ?? UUID().uuidString.lowercased()
        for row in try db.query(sql: "SELECT id, provider, credential_ref FROM mail_accounts WHERE profile_id = ? AND receiving != 'archive';", bindings: [profileID]) {
            guard let id = row["id"] as? String, let provider = row["provider"] as? String, let reference = row["credential_ref"] as? String,
                  let credential = try savedLogin(accountID: id, provider: provider, reference: reference, db: db)?.credential else { continue }
            if credential.username.caseInsensitiveCompare(username) == .orderedSame {
                throw PlatformError(code: .activeMailboxExists, message: "mailbox already here")
            }
        }
        let accountID = AccountID()
        let reference = "\(profileID).\(accountID.rawValue)"
        try credentialStore.save(PersonalAccountCredential(username: username, secret: entry.secret), reference: reference)
        do {
            try db.transaction {
                try db.executeStatement(
                    sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, ?, ?, ?) ON CONFLICT(id) DO NOTHING;",
                    bindings: [profileID, "Personal", ProfileKind.localA.rawValue, Int64(Date().timeIntervalSince1970 * 1000)]
                )
                try db.executeStatement(
                    sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health, server_settings, receiving) VALUES (?, ?, ?, ?, ?, ?, ?);",
                    bindings: [accountID.rawValue, profileID, entry.provider, reference, "sync_pending", way.serverSettings, way.receiving]
                )
            }
        } catch {
            try? credentialStore.delete(reference: reference)
            throw error
        }
        await load()
        let id = accountID.rawValue
        Task { [weak self] in await self?.refresh(accountID: id) }
    }

    /// Takes a secret another device changed (a new authorization code, a re-sign-in) for a mailbox this device has, or the one
    /// from the copy for a mailbox that has none here.
    func replaceSyncedSecret(accountID: String, secret: String) async throws {
        let db = try openDatabase()
        guard let row = try db.query(sql: "SELECT provider, credential_ref FROM mail_accounts WHERE id = ?;", bindings: [accountID]).first,
              let provider = row["provider"] as? String, let reference = row["credential_ref"] as? String,
              let saved = try savedLogin(accountID: accountID, provider: provider, reference: reference, db: db) else { return }
        try keep(PersonalAccountCredential(username: saved.credential.username, secret: secret), insteadOf: saved, reference: reference, accountID: accountID)
        await OAuthTokenCache.shared.forget(reference: reference)
        await GraphTokenCache.shared.forget(reference: reference)
        loginChanged(accountID)
        onReceivingChanged?(accountID)
        let id = accountID
        Task { [weak self] in await self?.refresh(accountID: id) }
    }
}

extension PersonalSettingsSync {
    static let accountsEnabledKey = "NexusMail.AccountSync.enabled"
    /// The mailboxes this device has exchanged with the synced copy, each with a digest of the secret it last had.
    static let knownAccountsKey = "NexusMail.AccountSync.known"
    static let deletedAccountsKey = "NexusMail.AccountSync.deleted"
    static let removedHereKey = "NexusMail.AccountSync.removedHere"
    static let formerAccountsKey = "NexusMail.AccountSync.former"
    static let secretTimesKey = "NexusMail.AccountSync.times"
    static let outdatedAccountsKey = "NexusMail.AccountSync.outdated"
    static let agedTokensKey = "NexusMail.AccountSync.agedTokens"
    /// How old the refresh token in the copy may get before a device writes the one it has: well within the 90 days
    /// Microsoft keeps one that is not used.
    static let renewalMs: Int64 = 14 * 86_400_000
    /// How long after finding it that old, and how long the device may have been away in between.
    static let renewalPauseMs: Int64 = 3_600_000
    static let renewalBreakMs: Int64 = 600_000

    static func digest(_ secret: String) -> String {
        SHA256.hash(data: Data(secret.utf8)).map { String(format: "%02x", $0) }.joined()
    }

    /// Whether a secret is a sign-in on a provider that also takes passwords (Gmail with Google sign-in). Which of the two a
    /// device uses is the person's choice there, and decides more than the login: mail of a Gmail signed in with Google goes to
    /// no AI service, and an app password is shown once.
    private static func isSignIn(_ secret: String) -> Bool { secret.hasPrefix(PersonalAccountCredential.oauthGrantPrefix) }

    /// The mailbox has other servers now: the copy gets them although its login is the same.
    func serversChanged(of account: PersonalMailStore.AccountRow) {
        if let key = Self.key(of: account) { knownAccounts[key] = nil }
        requestSync()
    }

    var knownAccounts: [String: String] {
        get { defaults.dictionary(forKey: Self.knownAccountsKey) as? [String: String] ?? [:] }
        set { defaults.set(newValue, forKey: Self.knownAccountsKey) }
    }

    /// Mailboxes deleted on this device that no pass has marked in the copy yet, as hashes (`deletedAccountHash`) of
    /// the key and of the address alone. One the copy does not name yet stays on the list: another device may still
    /// write it.
    var deletedAccounts: Set<String> {
        get { Set(defaults.stringArray(forKey: Self.deletedAccountsKey) ?? []) }
        set { defaults.set(newValue.isEmpty ? nil : newValue.sorted(), forKey: Self.deletedAccountsKey) }
    }

    /// Mailboxes deleted on this device whose mark is or was in the copy, as `deletedAccounts` has them. They are only
    /// offered here even when the mark went with the copy.
    private var removedHere: Set<String> {
        get { Set(defaults.stringArray(forKey: Self.removedHereKey) ?? []) }
        set { defaults.set(newValue.isEmpty ? nil : newValue.sorted(), forKey: Self.removedHereKey) }
    }

    /// `knownAccounts` as it was when the copy was deleted, for the mailboxes still here: a secret that is still the
    /// one last exchanged is no change made here when syncing starts again.
    private var formerAccounts: [String: String] {
        get { defaults.dictionary(forKey: Self.formerAccountsKey) as? [String: String] ?? [:] }
        set { defaults.set(newValue.isEmpty ? nil : newValue, forKey: Self.formerAccountsKey) }
    }

    /// When the secret of each exchanged mailbox was set, as its entry in the copy had it. After a deletion of the copy
    /// each device writes its mailboxes again, unchanged ones too: they keep that time, so that none passes for newer
    /// than a secret changed on another device since.
    private var secretTimes: [String: Int64] {
        get { (defaults.dictionary(forKey: Self.secretTimesKey) as? [String: NSNumber] ?? [:]).mapValues(\.int64Value) }
        set { defaults.set(newValue.isEmpty ? nil : newValue, forKey: Self.secretTimesKey) }
    }

    /// Mailboxes whose secret here is known to be older than one another device has, each with a digest of this older
    /// one: seen in a copy that was deleted. It is not written when syncing starts anew.
    private var outdatedAccounts: [String: String] {
        get { defaults.dictionary(forKey: Self.outdatedAccountsKey) as? [String: String] ?? [:] }
        set { defaults.set(newValue.isEmpty ? nil : newValue, forKey: Self.outdatedAccountsKey) }
    }

    /// The refresh tokens in the copy found too old, by mailbox: the time of the entry, when it was found, and the last pass.
    private var agedTokens: [String: [Int64]] {
        get { (defaults.dictionary(forKey: Self.agedTokensKey) as? [String: [NSNumber]] ?? [:]).mapValues { $0.map(\.int64Value) } }
        set { if newValue != agedTokens { defaults.set(newValue.isEmpty ? nil : newValue, forKey: Self.agedTokensKey) } }
    }

    /// Whether this device's refresh token takes the place of an old one in the copy, so that a device added later still
    /// gets in with it. Only of one the provider has just given (`isNew`), which proves the sign-in alive. And not on the first
    /// sight of the old one, nor after a break: a device that slept for weeks sees the list as it was then, and whoever writes
    /// one entry writes them all, over the codes and mailboxes that came meanwhile.
    private func renewsToken(in synced: SyncedAccount, with secret: String, isNew: Bool, nowMs: Int64) -> Bool {
        guard nowMs - synced.updatedAtMs >= Self.renewalMs, Self.isSignIn(synced.secret) == Self.isSignIn(secret) else {
            agedTokens[synced.key] = nil
            return false
        }
        guard let found = agedTokens[synced.key], found.count == 3, found[0] == synced.updatedAtMs,
              nowMs - found[2] < Self.renewalBreakMs else {
            agedTokens[synced.key] = [synced.updatedAtMs, nowMs, nowMs]
            return false
        }
        agedTokens[synced.key] = [found[0], found[1], nowMs]
        return isNew && nowMs - found[1] >= Self.renewalPauseMs
    }

    private func hashes(ofKey key: String) -> [String] {
        [deletedAccountHash(key), deletedAccountHash(Self.address(ofKey: key))]
    }

    /// Takes from a copy that is about to go what only it knows: which of its mailboxes were deleted here, since when
    /// this device's secrets are what they are (an earlier version kept no times), and which of them another device has
    /// changed since.
    func remember(from copy: SyncedAccounts?) {
        guard let entries = copy?.accounts else { return }
        rememberRemovals(in: entries)
        let known = knownAccounts
        for entry in entries where secretTimes[entry.key] == nil && known[entry.key] == Self.digest(entry.secret) {
            secretTimes[entry.key] = entry.updatedAtMs
        }
        let former = formerAccounts
        for mailbox in store?.syncableAccounts(nowMs: 0).accounts ?? [] {
            let key = mailbox.entry.key, digest = Self.digest(mailbox.entry.secret)
            guard known[key] == digest || former[key] == digest, let time = secretTimes[key],
                  let entry = entries.first(where: { $0.key == key }), !entry.removed, !entry.secret.isEmpty,
                  entry.secret != mailbox.entry.secret, entry.updatedAtMs > time,
                  !Self.isSignIn(entry.secret) || Self.isSignIn(mailbox.entry.secret) else { continue }
            outdatedAccounts[key] = digest
        }
    }

    /// Notes which of the synced mailboxes were deleted here.
    func rememberRemovals(in entries: [SyncedAccount]) {
        let removed = entries.filter { $0.wasRemoved(by: deviceID) }.flatMap { hashes(ofKey: $0.key) }
        if !removed.isEmpty { removedHere.formUnion(removed) }
    }

    /// The copy the mailboxes were exchanged with is gone.
    func forgetKnownAccounts() {
        let known = knownAccounts
        guard !known.isEmpty else { return }
        agedTokens = [:]
        let snapshot = store?.syncableAccounts(nowMs: 0)
        let here = Set(snapshot?.accounts.map(\.entry.key) ?? [])
        for (key, digest) in known {
            if snapshot?.complete != true || here.contains(key) {
                // Since when is not known: it counts as set anew.
                if secretTimes[key] != nil { formerAccounts[key] = digest }
            } else {
                // Deleted here, and no pass came to mark it.
                removedHere.formUnion(hashes(ofKey: key))
            }
        }
        knownAccounts = [:]
    }

    func deletedAccountHash(_ key: String) -> String { Self.digest("\(deviceID)|\(key)") }

    /// The address in a mailbox's key, without the provider.
    nonisolated static func address(ofKey key: String) -> String { String(key.drop { $0 != ":" }.dropFirst()) }

    /// Forgets a mailbox removed from this device. With sync on, one that was exchanged stays for the next pass, which
    /// marks it removed in the copy by its key. Otherwise its address does not wait here for a pass that may never
    /// come: a hash is enough to know it by in the copy, so that turning sync on does not add it again.
    func forgetKnownAccount(_ key: String) {
        // The copy keeps the mail its folders named.
        let pending = pendingItems
        let left = pending.mapValues { $0.filter { $0.mailbox != key } }.filter { !$0.value.isEmpty }
        if left != pending { pendingItems = left }
        agedTokens[key] = nil
        if isEnabled, syncsAccounts, knownAccounts[key] != nil { return }
        knownAccounts[key] = nil
        formerAccounts[key] = nil
        secretTimes[key] = nil
        outdatedAccounts[key] = nil
        deletedAccounts.formUnion([deletedAccountHash(key), deletedAccountHash(Self.address(ofKey: key))])
    }

    /// One pass over the mailboxes. The settings of one added here (colour, tag, group) follow in the same pass
    /// (`adopt`).
    ///
    /// - A mailbox this device had and no longer has was removed here: it is marked removed, so devices that do not
    ///   have it are not handed it. Devices that do have it keep it; a removal never deletes mail elsewhere. Removing
    ///   it means its address: an entry with the same one under another provider is left as it is, but only offered
    ///   here.
    /// - A mailbox new on this device (added here, or here before syncing began) is written, over any removal mark.
    /// - A secret changed here is written; a secret changed on another device replaces this device's. A sign-in's refresh
    ///   token is another matter: the provider replaces it at every use while the one before stays good. It is written after
    ///   a new sign-in here, and now and then so that the copy's stays good for a new device (`renewsToken`); one from
    ///   elsewhere is taken once this device's own sign-in has ended, and then always. Handed on like a password, each made the
    ///   other device drop a good sign-in, log in anew and get another one, without end.
    /// - On a provider that takes both (`isSignIn`), a sign-in never replaces an app password: not the one in the copy, unless the
    ///   person changed from it on this device, and not the one a device has.
    /// - A mailbox in the synced copy that this device never had is added.
    /// - A mailbox that came to this device without its login (a new iPhone, set up from the backup of the old one) takes the one
    ///   in the copy. An app password does not take the place of a sign-in here either.
    /// - Of two secrets the one set later counts. After a deletion of the copy (`generation`), one missing from it is written
    ///   again.
    func syncAccounts(_ store: PersonalMailStore) async {
        let nowMs = Self.ms(now())
        let remote: SyncedAccounts?
        // Whether this pass has something to write. No list may only mean that iCloud Keychain has not delivered it yet,
        // and an empty one written now, being later, would replace it on every device. A list from before the last
        // deletion of the copy is always covered.
        var changed: Bool
        do {
            remote = try currentAccounts()
            changed = try remote == nil && accountBackend.load() != nil
        } catch {
            accountStatus = PersonalMailActionDiagnostics.record("accounts.sync.read", error)
            return
        }
        var entries: [String: SyncedAccount] = [:]
        for entry in remote?.accounts ?? [] { entries[entry.key] = entry }
        syncedWays = entries.filter { !$0.value.removed }.compactMapValues { ReceivingWay($0) }
        var known = knownAccounts
        let former = formerAccounts
        var times = secretTimes
        var notTaken: Set<String> = []
        let snapshot = store.syncableAccounts(nowMs: nowMs)
        let local = Dictionary(snapshot.accounts.map { ($0.entry.key, $0) }, uniquingKeysWith: { first, _ in first })

        // A mailbox is marked removed only when this device read all of its own and that one is not among them. A
        // database or keychain read that failed says nothing about what the person deleted.
        // The secret leaves the copy with it; a device that still has the mailbox writes it back in its own pass
        // below, so a mailbox no device has any more keeps no credential in iCloud.
        let deleted = deletedAccounts
        let deletedHere = entries.keys.filter { deleted.contains(deletedAccountHash($0)) }
        for key in Set(known.keys).union(deletedHere) where snapshot.complete && local[key] == nil {
            if var entry = entries[key] {
                let by = Set(entry.removedBy ?? []).union([deviceID]).sorted()
                if !entry.removed || entry.removedBy != by {
                    entry.removed = true
                    entry.secret = ""
                    entry.removedBy = by
                    entry.updatedAtMs = nowMs
                    entries[key] = entry
                    changed = true
                }
            } else {
                // Nothing to mark: only this device can know.
                removedHere.formUnion(hashes(ofKey: key))
            }
            known[key] = nil
        }
        let startsAnew = generation > 0
        let outdated = outdatedAccounts

        for (key, mailbox) in local {
            let digest = Self.digest(mailbox.entry.secret)
            let synced = entries[key]
            // Of no use to anybody: an empty place in the copy is for a device whose own sign-in is good.
            if mailbox.renewsItself, synced?.secret.isEmpty ?? true, store.signInHasEnded(mailbox.accountID) { continue }
            func take(_ secret: String) async {
                do {
                    try await store.replaceSyncedSecret(accountID: mailbox.accountID, secret: secret)
                    known[key] = Self.digest(secret)
                } catch {
                    PersonalMailActionDiagnostics.record("accounts.sync.secret", error)
                    notTaken.insert(key)
                }
            }
            var isHandedOn = false
            if mailbox.renewsItself, let synced, !synced.removed, !synced.secret.isEmpty, synced.secret != mailbox.entry.secret {
                guard !store.signInHasEnded(mailbox.accountID) else {
                    // Its own is of no use to any device, so it is never written over another, whichever is the later. An app
                    // password does not take its place here: the mail kept on this device came through Google, was promised to
                    // reach no AI service, and nothing else tells it from mail an app password fetched.
                    if Self.isSignIn(synced.secret) == Self.isSignIn(mailbox.entry.secret) { await take(synced.secret) } else { notTaken.insert(key) }
                    continue
                }
                let isOwnChange = known[key] == Self.digest(synced.secret)
                isHandedOn = mailbox.signedInAtMs > synced.updatedAtMs
                        && (isOwnChange || Self.isSignIn(synced.secret) == Self.isSignIn(mailbox.entry.secret))
                    || renewsToken(in: synced, with: mailbox.entry.secret, isNew: known[key].map { $0 != digest } ?? false, nowMs: nowMs)
                known[key] = isHandedOn ? nil : digest
            }
            let isUnchanged = !isHandedOn && (known[key] == digest || known[key] == nil && former[key] == digest)
            if isUnchanged, let synced, !synced.removed, !synced.secret.isEmpty { known[key] = digest }
            // Left to the device that has the newer one.
            if synced == nil, isUnchanged, outdated[key] == digest { continue }
            if known[key] == nil || known[key] != digest || startsAnew && synced == nil {
                // New here (added here, or added back), missing from a copy begun anew, or its secret changed here.
                // Added back here, this device is no longer one that deleted it.
                var entry = mailbox.entry
                let next = max(nowMs, (synced?.updatedAtMs ?? 0) + 1, (times[key] ?? 0) + 1)
                if let synced, !synced.removed, synced.secret == entry.secret {
                    entry.updatedAtMs = max(synced.updatedAtMs, times[key] ?? 0)
                } else {
                    entry.updatedAtMs = isUnchanged ? times[key] ?? next : next
                }
                entry.removedBy = Self.removers(synced?.removedBy, without: deviceID)
                // A device reading the mailbox over IMAP does not take Graph away from the others: their IMAP may
                // well refuse it. The servers go with the way they are for.
                if let synced, !synced.removed { entry.keepWay(of: synced) }
                if synced == nil || synced?.removed == true || synced?.secret != entry.secret || synced?.removedBy != entry.removedBy
                    || synced?.receiving != entry.receiving || synced?.serverSettings != entry.serverSettings {
                    entries[key] = entry
                    changed = true
                }
                known[key] = digest
            } else if let synced, synced.removed {
                // Deleted on another device and still here: written back, so new devices still get it. A mark from
                // before `removedBy` existed names no device, and is kept as one of unknown origin.
                var entry = mailbox.entry
                entry.updatedAtMs = times[key] ?? synced.updatedAtMs + 1
                entry.removedBy = synced.removedBy ?? [SyncedAccount.unknownRemover]
                entry.keepWay(of: synced)
                entries[key] = entry
                changed = true
            } else if let synced, !synced.secret.isEmpty, synced.secret != mailbox.entry.secret, !mailbox.renewsItself {
                // Set before the one here: written again by a device that had not got this one. Of two set at the same
                // time all devices take the same, once the times count. Another version's times are when it last wrote.
                if let time = times[key], synced.updatedAtMs < time || startsAnew && remote?.generation != nil
                    && synced.updatedAtMs == time && Self.digest(synced.secret) < digest {
                    // With the servers it is for.
                    var entry = synced
                    if !synced.isSamePlace(as: mailbox.entry) { (entry.serverSettings, entry.receiving) = (mailbox.entry.serverSettings, mailbox.entry.receiving) }
                    entry.secret = mailbox.entry.secret
                    entry.updatedAtMs = time
                    entries[key] = entry
                    changed = true
                    continue
                }
                // Another device's sign-in, handed on by a version from before `isSignIn` or in place of its own password.
                // The copy keeps it: this password may be a dead one, and that sign-in is good. It keeps the password of a
                // mailbox that is somewhere else by now, too.
                if Self.isSignIn(synced.secret) || !synced.isSamePlace(as: mailbox.entry) {
                    notTaken.insert(key)
                    continue
                }
                await take(synced.secret)
            }
        }
        let here = Set(local.keys.map { Self.address(ofKey: $0) })
        var regained: [String: Int64] = [:]
        for mailbox in snapshot.missing where !here.contains(Self.address(ofKey: mailbox.entry.key)) {
            guard let synced = entries[mailbox.entry.key], !synced.removed, !synced.secret.isEmpty, synced.isSamePlace(as: mailbox.entry),
                  Self.isSignIn(synced.secret) || !Self.isSignIn(mailbox.entry.secret) else { continue }
            do {
                try await store.replaceSyncedSecret(accountID: mailbox.accountID, secret: synced.secret)
                known[synced.key] = Self.digest(synced.secret)
                regained[synced.key] = synced.updatedAtMs
            } catch {
                PersonalMailActionDiagnostics.record("accounts.sync.regain", error)
            }
        }
        // As the copy has them now; a secret that could not be taken is still the older one here.
        let before = times
        times = regained
        for key in local.keys {
            if notTaken.contains(key) {
                times[key] = before[key]
            } else if let entry = entries[key], !entry.removed {
                // Written again elsewhere with an earlier time, the same secret is still as new as it was.
                let isSame = known[key] == Self.digest(entry.secret) && local[key]?.entry.secret == entry.secret
                times[key] = isSame ? max(before[key] ?? 0, entry.updatedAtMs) : entry.updatedAtMs
            } else {
                times[key] = before[key]
            }
        }

        let marked = entries.values.filter { $0.removedBy?.contains(deviceID) == true }
        let markedHere = Set(marked.map { Self.address(ofKey: $0.key) })
        rememberRemovals(in: entries.values.filter { local[$0.key] == nil })
        let removed = removedHere
        var pending: [SyncedAccount] = []
        for entry in entries.values.sorted(by: { $0.key < $1.key })
        where !entry.removed && local[entry.key] == nil && known[entry.key] == nil {
            // Deleted here once: offered, not added behind the person's back.
            let address = Self.address(ofKey: entry.key)
            if entry.wasRemoved(by: deviceID) || markedHere.contains(address)
                || !removed.isDisjoint(with: hashes(ofKey: entry.key))
                || deleted.contains(deletedAccountHash(entry.key)) || deleted.contains(deletedAccountHash(address)) {
                let isOffered = pending.contains { Self.address(ofKey: $0.key) == address }
                if !entry.secret.isEmpty, !here.contains(address), !isOffered { pending.append(entry) }
                continue
            }
            do {
                try await store.importSyncedAccount(entry, way: waysElsewhere(entry.key).first(where: \.works)?.way)
                known[entry.key] = Self.digest(entry.secret)
                times[entry.key] = entry.updatedAtMs
            } catch let error as PlatformError where error.code == .activeMailboxExists {
                // The same address under another provider is here already; leave it, and do not count it as
                // exchanged: a key in `known` that this device does not have reads, next pass, as a mailbox deleted
                // here, which would mark it removed and clear its secret for every device.
            } catch {
                PersonalMailActionDiagnostics.record("accounts.sync.import", error)
            }
        }

        if changed {
            do {
                try accountBackend.save(SyncedAccounts(
                    accounts: entries.values.sorted { $0.key < $1.key }, generation: generation
                ))
            } catch {
                accountStatus = PersonalMailActionDiagnostics.record("accounts.sync.write", error)
                return
            }
        }
        knownAccounts = known
        secretTimes = times
        formerAccounts = former.filter { known[$0.key] == nil }
        if !outdated.isEmpty {
            outdatedAccounts = outdated.filter { key, digest in
                entries[key] == nil && local[key].map { Self.digest($0.entry.secret) == digest } == true
            }
        }
        // Here again: the person added it.
        let added = local.keys.flatMap { hashes(ofKey: $0) }
        if !removed.isDisjoint(with: added) { removedHere.subtract(added) }
        // Marked in the copy now, or here again because the person added it.
        if snapshot.complete, !deleted.isEmpty {
            let settled = Set(entries.keys).union(here).union(markedHere)
            deletedAccounts.subtract(deleted.intersection(settled.map { deletedAccountHash($0) }))
        }
        pendingAccounts = pending
        accountStatus = nil
    }

    /// The devices that deleted a mailbox, without `deviceID`; nil when none is left.
    static func removers(_ removedBy: [String]?, without deviceID: String) -> [String]? {
        let left = (removedBy ?? []).filter { $0 != deviceID }
        return left.isEmpty ? nil : left
    }

    /// "添加": adds a mailbox other devices still have that was deleted here. The next pass sees it as new here and takes this
    /// device off its `removedBy`. Returns why it could not be added; it stays offered then.
    @discardableResult
    public func addPendingAccount(_ key: String) async -> String? {
        guard let store, let entry = pendingAccounts.first(where: { $0.key == key }) else { return nil }
        var problem: String?
        do {
            try await store.importSyncedAccount(entry, way: waysElsewhere(entry.key).first(where: \.works)?.way)
        } catch let error as PlatformError where error.code == .activeMailboxExists {
        } catch {
            problem = PersonalMailActionDiagnostics.record("accounts.sync.import", error)
        }
        pendingAccounts.removeAll { $0.key == key }
        await syncNow()
        return problem
    }

    func addPendingAccounts() async {
        for entry in pendingAccounts { await addPendingAccount(entry.key) }
    }

    /// The "Device sync" section of the diagnostics report. Masked addresses, providers and flags only: never a
    /// secret, and another device is named only as "another device".
    func diagnosticsLines() -> [String] {
        let iso = ISO8601DateFormatter()
        let last: String = switch status {
        case .idle: "waiting"
        case .synced(let date): "synced \(iso.string(from: date))"
        case .unavailable: "failed (see the failure record)"
        }
        var lines = ["settings sync: \(isEnabled ? "on  last: \(last)" : "off")"]
        lines.append("account sync: \(syncsAccounts ? "on" : "off")\(accountStatus == nil ? "" : "  last pass failed (see the failure record)")")
        if pop3StateStatus != nil { lines.append("pop3 marks: last pass failed (see the failure record)") }
        if syncsNotes { lines.append("mail notes: on\(notesStatus == nil ? "" : "  last pass failed (see the failure record)")") }
        if noRepliesStatus != nil { lines.append("no reply needed: last pass failed (see the failure record)") }
        if syncsTodos { lines.append("to-dos: on\(todosStatus == nil ? "" : "  last pass failed (see the failure record)")") }
        if syncsAIService { lines.append("own ai service: on\(aiServiceStatus == nil ? "" : "  last pass failed (see the failure record)")") }
        if wasErasedElsewhere { lines.append("stopped: the synced copy was deleted on another device") }
        guard isEnabled, syncsAccounts, let store else { return lines }
        let here = Set(store.syncableAccounts(nowMs: 0).accounts.map(\.entry.key))
        let known = knownAccounts
        let copy: SyncedAccounts?
        do {
            copy = try accountBackend.load()
        } catch {
            lines.append("synced mailboxes: could not be read")
            return lines
        }
        guard let copy else {
            lines.append("synced mailboxes: none yet")
            return lines
        }
        lines.append("synced mailboxes (\(copy.accounts.count)), \(pendingAccounts.count) offered here:")
        for entry in copy.accounts.sorted(by: { $0.key < $1.key }) {
            var parts = ["- \(PersonalDiagnosticsReport.mask(entry.address))", entry.provider]
            if let receiving = entry.receiving { parts.append("receiving: \(receiving)") }
            if entry.removed { parts.append("removed") }
            if let removers = entry.removedBy {
                let names = removers.map { $0 == deviceID ? "this device" : ($0 == SyncedAccount.unknownRemover ? "unknown" : "another device") }
                parts.append("removed-by: \(names.joined(separator: ","))")
            }
            parts.append("here: \(here.contains(entry.key) ? "yes" : "no")")
            if known[entry.key] != nil { parts.append("exchanged") }
            let elsewhere = waysElsewhere(entry.key).dropLast(syncedWays[entry.key] == nil ? 0 : 1)
            if !elsewhere.isEmpty {
                parts.append("other devices: " + elsewhere.map { "\($0.way.label) \($0.works ? "ok" : "not known to work")" }.joined(separator: ", "))
            }
            lines.append(parts.joined(separator: "  "))
        }
        return lines
    }
}
