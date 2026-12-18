import CryptoKit
import Foundation
import Security
import NexusCore

/// One mailbox as it travels between the person's devices: where it is, and the secret it signs in with (an app
/// password / authorization code, or an OAuth refresh token).
///
/// Deleting a mailbox on a device adds that device to `removedBy`: it is not added there again by itself, but offered
/// (`PersonalSettingsSync.pendingAccounts`). `removed` with no secret means no device that syncs has it any more; a
/// device that still has it writes it back, so the others keep getting it.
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
    /// `graph` for a mailbox read over Microsoft Graph (`MailReceiving`); nil for IMAP, and in copies written before
    /// it existed. Another device adds the mailbox the same way, since its IMAP may well refuse it.
    public var receiving: String? = nil

    public static let unknownRemover = "unknown"

    /// Whether `deviceID` deleted it (or might have: a mark of unknown origin), so it is offered there rather than
    /// added.
    func wasRemoved(by deviceID: String) -> Bool {
        guard let removedBy else { return false }
        return removedBy.contains(deviceID) || removedBy.contains(Self.unknownRemover)
    }
}

public struct SyncedAccounts: Codable, Equatable, Sendable {
    public var version = 1
    public var accounts: [SyncedAccount]
}

/// Where the synced mailboxes live.
public protocol AccountSyncBackend: Sendable {
    func load() throws -> SyncedAccounts?
    func save(_ value: SyncedAccounts) throws
}

/// The mailboxes and their secrets as one item in iCloud Keychain, apart from the settings item: end-to-end
/// encrypted by Apple, shared by the devices of one Apple Account, and never sent to a NexusMail server — the secrets
/// are personal-mail credentials.
///
/// Which mailboxes are read over Microsoft Graph is also kept in an item of its own (`receivingAccount`): a device
/// with a version from before Graph reads and writes the list without `receiving`, and would otherwise drop it for
/// every device. That item is one such a version never touches; `load` puts its marks back on the list.
public final class KeychainAccountSyncBackend: AccountSyncBackend {
    private let service: String
    private static let account = "personal-accounts"
    private static let receivingAccount = "personal-accounts-receiving"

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
    }

    /// The local mailboxes as synced entries, and whether that is all of them.
    struct SyncableAccounts {
        var accounts: [SyncableAccount]
        /// False when the database could not be read or some mailbox's address or secret could not: the list is
        /// then not a statement of which mailboxes this device has, and nothing may be marked removed from it.
        var complete: Bool
    }

    /// Every local mailbox whose address and secret can be read, as synced entries.
    func syncableAccounts(nowMs: Int64) -> SyncableAccounts {
        guard let rows = try? openDatabase().query(sql: """
            SELECT a.id, a.provider, a.credential_ref, a.server_settings, a.receiving FROM mail_accounts a
            JOIN profiles p ON p.id = a.profile_id
            WHERE p.kind = ? AND p.is_active = 1 AND a.health != 'deleting_local' ORDER BY a.id;
            """, bindings: [ProfileKind.localA.rawValue]) else { return SyncableAccounts(accounts: [], complete: false) }
        var complete = true
        let accounts: [SyncableAccount] = rows.compactMap { row in
            guard let id = row["id"] as? String, let provider = row["provider"] as? String,
                  let reference = row["credential_ref"] as? String,
                  let credential = try? credentialStore.load(reference: reference) else {
                complete = false
                return nil
            }
            let address = credential.username.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !address.isEmpty, !credential.secret.isEmpty else {
                complete = false
                return nil
            }
            return SyncableAccount(accountID: id, entry: SyncedAccount(
                key: "\(provider):\(address.lowercased())", provider: provider, address: address,
                serverSettings: provider == MailServerSettings.customProvider ? (row["server_settings"] as? String ?? "") : "",
                secret: credential.secret, updatedAtMs: nowMs, removed: false,
                receiving: row["receiving"] as? String == MailReceiving.graph ? MailReceiving.graph : nil
            ))
        }
        return SyncableAccounts(accounts: accounts, complete: complete)
    }

    /// Adds a mailbox another device synced, without signing in first: it shows at once, and its first sync (started
    /// here) says whether this device can reach it, the way any mailbox's sync does. A mailbox with the same address
    /// under any provider is refused, as in a manual add.
    func importSyncedAccount(_ entry: SyncedAccount) async throws {
        guard !isAddingAccount else { throw CancellationError() }
        let settings: MailServerSettings
        if entry.provider == MailServerSettings.customProvider {
            guard let custom = MailServerSettings.decode(entry.serverSettings), custom.isUsable else {
                throw PlatformError(code: .invalidRequest, message: "synced mailbox has no usable servers")
            }
            settings = custom
        } else {
            guard let preset = MailServerSettings.resolve(provider: entry.provider, stored: "") else {
                throw PlatformError(code: .invalidRequest, message: "synced mailbox has an unknown provider")
            }
            settings = preset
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
        for row in try db.query(sql: "SELECT credential_ref FROM mail_accounts WHERE profile_id = ?;", bindings: [profileID]) {
            guard let reference = row["credential_ref"] as? String,
                  let credential = try credentialStore.load(reference: reference) else { continue }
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
                    bindings: [accountID.rawValue, profileID, entry.provider, reference, "sync_pending",
                               entry.provider == MailServerSettings.customProvider ? settings.encoded : "",
                               entry.provider == MailProvider.outlook.rawValue && entry.receiving == MailReceiving.graph ? MailReceiving.graph : ""]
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

    /// Takes a secret another device changed (a new authorization code, a re-sign-in) for a mailbox this device has.
    func replaceSyncedSecret(accountID: String, secret: String) async throws {
        let db = try openDatabase()
        guard let reference = try db.query(sql: "SELECT credential_ref FROM mail_accounts WHERE id = ?;", bindings: [accountID])
            .first?["credential_ref"] as? String,
              let current = try credentialStore.load(reference: reference) else { return }
        try credentialStore.replace(PersonalAccountCredential(username: current.username, secret: secret), reference: reference)
        await OAuthTokenCache.shared.forget(reference: reference)
        await GraphTokenCache.shared.forget(reference: reference)
        let id = accountID
        Task { [weak self] in await self?.refresh(accountID: id) }
    }
}

extension PersonalSettingsSync {
    static let accountsEnabledKey = "NexusMail.AccountSync.enabled"
    /// The mailboxes this device has exchanged with the synced copy, each with a digest of the secret it last had.
    static let knownAccountsKey = "NexusMail.AccountSync.known"

    static func digest(_ secret: String) -> String {
        SHA256.hash(data: Data(secret.utf8)).map { String(format: "%02x", $0) }.joined()
    }

    var knownAccounts: [String: String] {
        get { defaults.dictionary(forKey: Self.knownAccountsKey) as? [String: String] ?? [:] }
        set { defaults.set(newValue, forKey: Self.knownAccountsKey) }
    }

    /// One pass over the mailboxes. Returns whether any was added here, so the settings that belong to it (colour,
    /// tag, group) are applied in the same pass.
    ///
    /// - A mailbox this device had and no longer has was removed here: it is marked removed, so devices that do not
    ///   have it are not handed it. Devices that do have it keep it; a removal never deletes mail elsewhere.
    /// - A mailbox new on this device (added here, or here before syncing began) is written, over any removal mark.
    /// - A secret changed here is written; a secret changed on another device replaces this device's.
    /// - A mailbox in the synced copy that this device never had is added.
    func syncAccounts(_ store: PersonalMailStore) async -> Bool {
        let nowMs = Self.ms(now())
        let remote: SyncedAccounts?
        do {
            remote = try accountBackend.load()
        } catch {
            accountStatus = PersonalMailActionDiagnostics.record("accounts.sync.read", error)
            return false
        }
        var entries: [String: SyncedAccount] = [:]
        for entry in remote?.accounts ?? [] { entries[entry.key] = entry }
        var known = knownAccounts
        let snapshot = store.syncableAccounts(nowMs: nowMs)
        let local = Dictionary(snapshot.accounts.map { ($0.entry.key, $0) }, uniquingKeysWith: { first, _ in first })
        var changed = remote == nil

        // A mailbox is marked removed only when this device read all of its own and that one is not among them. A
        // database or keychain read that failed says nothing about what the person deleted.
        // The secret leaves the copy with it; a device that still has the mailbox writes it back in its own pass
        // below, so a mailbox no device has any more keeps no credential in iCloud.
        for key in known.keys where snapshot.complete && local[key] == nil {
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
            }
            known[key] = nil
        }

        for (key, mailbox) in local {
            let digest = Self.digest(mailbox.entry.secret)
            let synced = entries[key]
            if known[key] == nil || known[key] != digest {
                // New here (added here, or added back), or its secret changed here. Added back here, this device
                // is no longer one that deleted it.
                var entry = mailbox.entry
                entry.removedBy = Self.removers(synced?.removedBy, without: deviceID)
                // A device reading the mailbox over IMAP does not take Graph away from the others: their IMAP may
                // well refuse it.
                if entry.receiving == nil, synced?.removed == false { entry.receiving = synced?.receiving }
                if synced == nil || synced?.removed == true || synced?.secret != entry.secret || synced?.removedBy != entry.removedBy
                    || synced?.receiving != entry.receiving {
                    entries[key] = entry
                    changed = true
                }
                known[key] = digest
            } else if let synced, synced.removed {
                // Deleted on another device and still here: written back, so new devices still get it. A mark from
                // before `removedBy` existed names no device, and is kept as one of unknown origin.
                var entry = mailbox.entry
                entry.removedBy = synced.removedBy ?? [SyncedAccount.unknownRemover]
                if entry.receiving == nil { entry.receiving = synced.receiving }
                entries[key] = entry
                changed = true
            } else if let synced, !synced.removed, !synced.secret.isEmpty, synced.secret != mailbox.entry.secret {
                do {
                    try await store.replaceSyncedSecret(accountID: mailbox.accountID, secret: synced.secret)
                    known[key] = Self.digest(synced.secret)
                } catch {
                    PersonalMailActionDiagnostics.record("accounts.sync.secret", error)
                }
            }
        }

        var imported = false
        var pending: [SyncedAccount] = []
        for entry in entries.values.sorted(by: { $0.key < $1.key })
        where !entry.removed && local[entry.key] == nil && known[entry.key] == nil {
            // Deleted here once: offered, not added behind the person's back.
            if entry.wasRemoved(by: deviceID) {
                if !entry.secret.isEmpty { pending.append(entry) }
                continue
            }
            do {
                try await store.importSyncedAccount(entry)
                known[entry.key] = Self.digest(entry.secret)
                imported = true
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
                try accountBackend.save(SyncedAccounts(accounts: entries.values.sorted { $0.key < $1.key }))
            } catch {
                accountStatus = PersonalMailActionDiagnostics.record("accounts.sync.write", error)
                return imported
            }
        }
        knownAccounts = known
        pendingAccounts = pending
        accountStatus = nil
        return imported
    }

    /// The devices that deleted a mailbox, without `deviceID`; nil when none is left.
    static func removers(_ removedBy: [String]?, without deviceID: String) -> [String]? {
        let left = (removedBy ?? []).filter { $0 != deviceID }
        return left.isEmpty ? nil : left
    }

    /// "添加到这台设备": adds the mailboxes other devices still have that were deleted here. The next pass sees them as
    /// new here and takes this device off their `removedBy`.
    public func addPendingAccounts() async {
        guard let store else { return }
        for entry in pendingAccounts {
            do {
                try await store.importSyncedAccount(entry)
            } catch let error as PlatformError where error.code == .activeMailboxExists {
            } catch {
                accountStatus = PersonalMailActionDiagnostics.record("accounts.sync.import", error)
            }
        }
        pendingAccounts = []
        await syncNow()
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
            lines.append(parts.joined(separator: "  "))
        }
        return lines
    }
}
