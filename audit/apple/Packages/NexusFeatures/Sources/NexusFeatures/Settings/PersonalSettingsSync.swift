import CryptoKit
import Foundation
import Observation
import Security
import NexusCore
#if os(macOS)
import NexusDesign
#endif

/// The settings one person expects to follow them from device to device: list and notification preferences, list
/// colours, mailbox colours, tags and groups, quiet hours, muted mailboxes, blocked senders, arrival rules and, on
/// the Mac, the theme.
///
/// Mailboxes are named by provider and address (`qq:me@qq.com`), never by the device's own account ids, which differ
/// on every device. A mailbox only one device has keeps its settings in the synced copy, so another device that does
/// not have it does not erase them.
public struct PersonalSettingsSnapshot: Codable, Equatable, Sendable {
    public struct Group: Codable, Equatable, Sendable {
        public var id: String
        public var name: String
        public var mailboxes: [String]
    }

    public var switches: [String: Bool] = [:]
    public var appearance = PersonalMailPreferences.AppearanceMode.system.rawValue
    public var unreadColor = PersonalMailPreferences.HighlightColor.blue.rawValue
    public var stackCountColor = PersonalMailPreferences.HighlightColor.orange.rawValue
    public var mailboxColors: [String: String] = [:]
    public var mailboxTags: [String: String] = [:]
    public var mailboxOrder: [String] = []
    public var groups: [Group] = []
    public var quietHours = PersonalMailRules.QuietHours()
    public var mutedMailboxes: [String] = []
    public var blockedSenders: [String] = []
    public var rules: [PersonalMailRules.Rule] = []
    /// The Mac's theme, as its own stored form. A phone keeps whatever a Mac last wrote.
    public var macTheme: Data?
    /// "模板". Optional: a copy written before templates existed has none, and must not clear this device's.
    public var templates: [PersonalMailTemplate]?
    /// The user's own folders and the mail in them (`PersonalSettingsSyncExtras`). Optional, as are the next two.
    public var collections: [SyncedCollection]?
    /// "经 Mac 收发": the Mac's "让 iPhone 经这台 Mac 收发" and the phone's "经同一 Wi-Fi 下的 Mac 收发邮件" as one switch.
    public var mailRelay: Bool?
    /// The mail proxy; one on the device's own address never travels.
    public var mailProxy: SyncedProxy?
    /// Each mailbox's aliases (`MailIdentity`), by mailbox key. Optional: a copy written before aliases existed has
    /// none, and must not clear this device's.
    public var identities: [String: [SyncedIdentity]]?
    /// The list's avatars and each mailbox's nickname and avatar (photos stay on their device). Optional: a copy
    /// written before these existed has none, and must not clear this device's.
    public var avatars: SyncedAvatars?

    public struct SyncedAvatars: Codable, Equatable, Sendable {
        public var listAvatar: String
        public var badge: String
        public var brandAvatars: Bool
        /// By mailbox key.
        public var nicknames: [String: String]
        /// By mailbox key, as `MailboxAvatar.stored`; never a photo.
        public var mailboxAvatars: [String: String]
    }

    /// A stable fingerprint: keys sorted, so the same settings always hash the same.
    var fingerprint: String {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        let data = (try? encoder.encode(self)) ?? Data()
        return SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
    }
}

/// One write of the synced settings: who wrote it and when, for last-writer-wins.
public struct SyncedSettings: Codable, Equatable, Sendable {
    public var version = 1
    public var updatedAtMs: Int64
    public var deviceID: String
    public var settings: PersonalSettingsSnapshot
}

/// Where the synced copy lives.
public protocol SettingsSyncBackend: Sendable {
    func load() throws -> SyncedSettings?
    func save(_ value: SyncedSettings) throws
}

/// The synced copy as one item in iCloud Keychain: end-to-end encrypted by Apple and shared by every device signed in
/// to the same Apple Account with iCloud Keychain on — the same Apple Account the official account signs in with. No
/// NexusMail server ever sees it: the settings include blocked senders and mailbox addresses, which are personal mail
/// data and stay off the official services. The iOS and Mac apps share a bundle identifier, so they share the item's
/// access group.
public final class KeychainSettingsSyncBackend: SettingsSyncBackend {
    private let service: String
    private static let account = "personal-settings"

    public init(service: String = "com.nexusmail.settings-sync.v1") { self.service = service }

    private var query: [String: Any] {
        [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: Self.account,
            kSecAttrSynchronizable as String: true,
            kSecUseDataProtectionKeychain as String: true,
        ]
    }

    public func load() throws -> SyncedSettings? {
        var request = query
        request[kSecReturnData as String] = true
        request[kSecMatchLimit as String] = kSecMatchLimitOne
        var result: CFTypeRef?
        let status = SecItemCopyMatching(request as CFDictionary, &result)
        if status == errSecItemNotFound { return nil }
        guard status == errSecSuccess, let data = result as? Data else {
            throw PlatformError(code: .unknown, message: String(localized: "无法读取同步的设置，请解锁设备后重试。"))
        }
        return try JSONDecoder().decode(SyncedSettings.self, from: data)
    }

    public func save(_ value: SyncedSettings) throws {
        let data = try JSONEncoder().encode(value)
        var status = SecItemUpdate(query as CFDictionary, [kSecValueData as String: data] as CFDictionary)
        if status == errSecItemNotFound {
            var item = query
            item[kSecValueData as String] = data
            // Not "this device only": a synchronizable item must be able to leave the device.
            item[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlock
            status = SecItemAdd(item as CFDictionary, nil)
        }
        guard status == errSecSuccess else {
            throw PlatformError(code: .unknown, message: String(localized: "无法写入同步的设置，请确认已开启 iCloud 钥匙串。"))
        }
    }
}

/// Keeps this device's settings and the synced copy in step.
///
/// Every pass reads the synced copy. A copy this device has not seen yet (another write: its time and device differ
/// from the last one this device wrote or applied) replaces the local settings, unless this device changed its own
/// settings after that copy was written: then this device's settings win and are written. Clocks only decide such a
/// conflict; a copy is never skipped because another device's clock runs behind. A local change with nothing new to
/// apply is written. Changes are noticed as they happen
/// (observation of what the settings read) and pushed a second later; a pass also runs every half minute and when
/// the app comes to the front, since iCloud Keychain tells no one when an item arrives.
@MainActor
@Observable
public final class PersonalSettingsSync {
    public enum Status: Equatable {
        case idle
        case synced(Date)
        case unavailable(String)
    }

    public private(set) var status: Status = .idle
    public var isEnabled: Bool {
        didSet {
            defaults.set(isEnabled, forKey: Self.enabledKey)
            if isEnabled { requestSync(after: .zero) } else { status = .idle }
        }
    }
    /// Whether the mailboxes and their secrets sync too (`syncAccounts`). Off until the person turns it on, on each
    /// device: credentials leaving a device is a larger step than preferences doing so.
    public var syncsAccounts: Bool {
        didSet {
            defaults.set(syncsAccounts, forKey: Self.accountsEnabledKey)
            if syncsAccounts { requestSync(after: .zero) } else { accountStatus = nil }
        }
    }
    /// Why the last pass over the mailboxes failed; nil when it did not.
    public internal(set) var accountStatus: String?
    /// Mailboxes other devices still have that were deleted on this one: offered in the settings ("添加到这台设备")
    /// rather than added by themselves.
    public internal(set) var pendingAccounts: [SyncedAccount] = []

    @ObservationIgnored weak var store: PersonalMailStore?
    @ObservationIgnored private let backend: any SettingsSyncBackend
    @ObservationIgnored let accountBackend: any AccountSyncBackend
    @ObservationIgnored let defaults: UserDefaults
    @ObservationIgnored let now: () -> Date
    @ObservationIgnored let deviceID: String
    /// The last synced copy read; it carries the settings of mailboxes this device does not have.
    @ObservationIgnored private var lastRemote: SyncedSettings?
    @ObservationIgnored private var loop: Task<Void, Never>?
    @ObservationIgnored private var pending: Task<Void, Never>?
    /// When this device's settings first differed from what was last synced; decides a conflict.
    @ObservationIgnored private var changedSince: Date?
    @ObservationIgnored private var observing = false
    @ObservationIgnored private var syncing = false
    static let interval: Duration = .seconds(30)

    static let enabledKey = "NexusMail.SettingsSync.enabled"
    static let deviceKey = "NexusMail.SettingsSync.device"
    static let seenKey = "NexusMail.SettingsSync.seen"
    static let fingerprintKey = "NexusMail.SettingsSync.fingerprint"

    public init(
        store: PersonalMailStore, backend: any SettingsSyncBackend = KeychainSettingsSyncBackend(),
        accountBackend: any AccountSyncBackend = KeychainAccountSyncBackend(),
        defaults: UserDefaults = .standard, now: @escaping () -> Date = Date.init
    ) {
        self.store = store
        self.backend = backend
        self.accountBackend = accountBackend
        self.defaults = defaults
        self.now = now
        if let id = defaults.string(forKey: Self.deviceKey) {
            deviceID = id
        } else {
            deviceID = UUID().uuidString
            defaults.set(deviceID, forKey: Self.deviceKey)
        }
        isEnabled = defaults.object(forKey: Self.enabledKey) as? Bool ?? true
        syncsAccounts = defaults.object(forKey: Self.accountsEnabledKey) as? Bool ?? false
    }

    /// The last synced copy this device wrote or applied, as "time|device".
    private var seenCopy: String? {
        get { defaults.string(forKey: Self.seenKey) }
        set { defaults.set(newValue, forKey: Self.seenKey) }
    }

    private static func copyID(_ value: SyncedSettings) -> String { "\(value.updatedAtMs)|\(value.deviceID)" }

    private var syncedFingerprint: String? {
        get { defaults.string(forKey: Self.fingerprintKey) }
        set { defaults.set(newValue, forKey: Self.fingerprintKey) }
    }

    /// Starts passing every half minute, and on every local change; the first pass runs now.
    public func start() {
        observe()
        guard loop == nil else { return }
        loop = Task { [weak self] in
            while !Task.isCancelled {
                await self?.syncNow()
                try? await Task.sleep(for: Self.interval)
            }
        }
    }

    public func stop() {
        loop?.cancel()
        loop = nil
        pending?.cancel()
        pending = nil
    }

    /// A pass shortly, folding a burst of changes (a slider, typing a tag) into one write.
    public func requestSync(after delay: Duration = .seconds(1)) {
        pending?.cancel()
        pending = Task { [weak self] in
            try? await Task.sleep(for: delay)
            guard !Task.isCancelled else { return }
            await self?.syncNow()
        }
    }

    /// One pass: read the synced copy, then apply it or write this device's settings.
    public func syncNow() async {
        guard isEnabled, !syncing, let store else { return }
        syncing = true
        defer { syncing = false }
        // Mailboxes first: one added here takes its colour, tag and group from the synced settings below.
        let imported = syncsAccounts ? await syncAccounts(store) : false
        // Mail a synced folder named that has arrived since goes into the folder before anything is compared.
        fillPendingCollections(store)
        let local = export(from: store)
        if let synced = syncedFingerprint, local.fingerprint != synced, changedSince == nil { changedSince = now() }
        let remote: SyncedSettings?
        do {
            remote = try backend.load()
        } catch {
            status = .unavailable(PersonalMailActionDiagnostics.record("settings.sync.read", error))
            return
        }
        if let remote { lastRemote = remote }
        if let remote, Self.copyID(remote) != seenCopy || imported {
            if remote.settings.fingerprint == syncedFingerprint, !imported {
                // Another write of what this device already has.
                seenCopy = Self.copyID(remote)
            } else {
                let localIsNewer = changedSince.map { Self.ms($0) > remote.updatedAtMs } ?? false
                if !localIsNewer {
                    let keptLocal = apply(remote.settings, to: store)
                    seenCopy = Self.copyID(remote)
                    changedSince = nil
                    if !keptLocal {
                        syncedFingerprint = export(from: store).fingerprint
                        status = .synced(now())
                        return
                    }
                    // This device kept folders or a proxy of its own the copy lacked: write the merged settings.
                    syncedFingerprint = nil
                }
            }
        }
        let current = export(from: store)
        if remote == nil || current.fingerprint != syncedFingerprint {
            let written = SyncedSettings(updatedAtMs: Self.ms(now()), deviceID: deviceID, settings: current)
            do {
                try backend.save(written)
            } catch {
                status = .unavailable(PersonalMailActionDiagnostics.record("settings.sync.write", error))
                return
            }
            lastRemote = written
            seenCopy = Self.copyID(written)
            syncedFingerprint = current.fingerprint
        }
        changedSince = nil
        status = .synced(now())
    }

    /// Re-arms after every change of anything the export reads, so a local change asks for a pass.
    private func observe() {
        guard !observing, let store else { return }
        observing = true
        withObservationTracking {
            _ = export(from: store)
        } onChange: { [weak self] in
            Task { @MainActor [weak self] in
                guard let self else { return }
                self.observing = false
                self.observe()
                if self.isEnabled, !self.syncing { self.requestSync() }
            }
        }
    }

    // MARK: Mapping

    static func ms(_ date: Date) -> Int64 { Int64((date.timeIntervalSince1970 * 1000).rounded()) }

    /// A mailbox's name across devices; nil for one without a known address.
    static func mailboxKey(_ account: PersonalMailStore.AccountRow) -> String? {
        guard let username = account.username?.trimmingCharacters(in: .whitespacesAndNewlines), !username.isEmpty else { return nil }
        return "\(account.provider):\(username.lowercased())"
    }

    func export(from store: PersonalMailStore) -> PersonalSettingsSnapshot {
        let preferences = store.preferences
        var keyForID: [String: String] = [:]
        for account in store.accounts { if let key = Self.mailboxKey(account) { keyForID[account.id] = key } }
        let known = Set(keyForID.values)
        let carried = lastRemote?.settings
        func unknown(_ key: String) -> Bool { !known.contains(key) }

        var snapshot = PersonalSettingsSnapshot()
        snapshot.switches = [
            "autoLoadRemoteImages": preferences.autoLoadRemoteImages,
            "stackBySender": preferences.stackBySender,
            "stackConsecutive": preferences.stackConsecutive,
            "threadConversations": preferences.threadConversations,
            "pinStarred": preferences.pinStarred,
            "replyAllByDefault": preferences.replyAllByDefault,
            "keyboardShortcuts": preferences.keyboardShortcuts,
            "desktopNotifications": preferences.desktopNotifications,
            "verificationCodeNotifications": preferences.verificationCodeNotifications,
            "autoCopyCodes": preferences.autoCopyCodes,
        ]
        snapshot.appearance = preferences.appearance.rawValue
        snapshot.unreadColor = preferences.unreadColor.rawValue
        snapshot.stackCountColor = preferences.stackCountColor.rawValue

        snapshot.mailboxColors = (carried?.mailboxColors ?? [:]).filter { unknown($0.key) }
        for (id, color) in preferences.accountColors { if let key = keyForID[id] { snapshot.mailboxColors[key] = color } }
        snapshot.mailboxTags = (carried?.mailboxTags ?? [:]).filter { unknown($0.key) }
        for (id, tag) in preferences.accountTags { if let key = keyForID[id] { snapshot.mailboxTags[key] = tag } }
        var nicknames = (carried?.avatars?.nicknames ?? [:]).filter { unknown($0.key) }
        for (id, name) in preferences.accountNicknames { if let key = keyForID[id] { nicknames[key] = name } }
        var mailboxAvatars = (carried?.avatars?.mailboxAvatars ?? [:]).filter { unknown($0.key) }
        for (id, avatar) in preferences.accountAvatars where avatar != .photo {
            if let key = keyForID[id] { mailboxAvatars[key] = avatar.stored }
        }
        snapshot.avatars = .init(
            listAvatar: preferences.listAvatar.rawValue, badge: preferences.avatarBadge.rawValue,
            brandAvatars: preferences.brandAvatars, nicknames: nicknames, mailboxAvatars: mailboxAvatars
        )

        let layout = preferences.mailboxLayout
        snapshot.mailboxOrder = layout.ungrouped.compactMap { keyForID[$0] }
            + (carried?.mailboxOrder ?? []).filter(unknown)
        snapshot.groups = layout.groups.map { group in
            let carriedMembers = carried?.groups.first { $0.id == group.id }?.mailboxes.filter(unknown) ?? []
            return .init(id: group.id, name: group.name, mailboxes: group.accountIDs.compactMap { keyForID[$0] } + carriedMembers)
        }

        let rules = preferences.rules
        snapshot.quietHours = rules.quietHours
        snapshot.mutedMailboxes = (rules.mutedAccounts.compactMap { keyForID[$0] }
            + (carried?.mutedMailboxes ?? []).filter(unknown)).sorted()
        snapshot.blockedSenders = rules.blockedSenders
        snapshot.rules = rules.rules
        snapshot.templates = preferences.templates
        exportExtras(into: &snapshot, store: store, keyForID: keyForID, carried: carried)
        #if os(macOS)
        snapshot.macTheme = MacThemeStore.shared.syncData()
        #else
        snapshot.macTheme = carried?.macTheme
        #endif
        return snapshot
    }

    /// True when this device kept settings of its own that the copy lacked (`applyExtras`): the pass writes them back.
    @discardableResult
    func apply(_ snapshot: PersonalSettingsSnapshot, to store: PersonalMailStore) -> Bool {
        let preferences = store.preferences
        var idForKey: [String: String] = [:]
        for account in store.accounts { if let key = Self.mailboxKey(account) { idForKey[key] = account.id } }

        func set(_ name: String, _ keyPath: ReferenceWritableKeyPath<PersonalMailPreferences, Bool>) {
            if let value = snapshot.switches[name], preferences[keyPath: keyPath] != value { preferences[keyPath: keyPath] = value }
        }
        set("autoLoadRemoteImages", \.autoLoadRemoteImages)
        set("stackBySender", \.stackBySender)
        set("stackConsecutive", \.stackConsecutive)
        set("threadConversations", \.threadConversations)
        set("pinStarred", \.pinStarred)
        set("replyAllByDefault", \.replyAllByDefault)
        set("keyboardShortcuts", \.keyboardShortcuts)
        set("desktopNotifications", \.desktopNotifications)
        set("verificationCodeNotifications", \.verificationCodeNotifications)
        set("autoCopyCodes", \.autoCopyCodes)
        if let mode = PersonalMailPreferences.AppearanceMode(rawValue: snapshot.appearance), preferences.appearance != mode {
            preferences.appearance = mode
        }
        if let color = PersonalMailPreferences.HighlightColor(rawValue: snapshot.unreadColor), preferences.unreadColor != color {
            preferences.unreadColor = color
        }
        if let color = PersonalMailPreferences.HighlightColor(rawValue: snapshot.stackCountColor), preferences.stackCountColor != color {
            preferences.stackCountColor = color
        }

        var colors: [String: String] = [:]
        for (key, color) in snapshot.mailboxColors { if let id = idForKey[key] { colors[id] = color } }
        var tags: [String: String] = [:]
        for (key, tag) in snapshot.mailboxTags { if let id = idForKey[key] { tags[id] = tag } }
        preferences.replaceMailboxStyles(colors: colors, tags: tags)
        if let avatars = snapshot.avatars {
            if let mode = PersonalMailPreferences.ListAvatar(rawValue: avatars.listAvatar), preferences.listAvatar != mode {
                preferences.listAvatar = mode
            }
            if let badge = PersonalMailPreferences.AvatarBadge(rawValue: avatars.badge), preferences.avatarBadge != badge {
                preferences.avatarBadge = badge
            }
            if preferences.brandAvatars != avatars.brandAvatars { preferences.brandAvatars = avatars.brandAvatars }
            var nicknames: [String: String] = [:]
            for (key, name) in avatars.nicknames { if let id = idForKey[key] { nicknames[id] = name } }
            var mailboxAvatars: [String: MailboxAvatar] = [:]
            for (key, stored) in avatars.mailboxAvatars {
                if let id = idForKey[key], let avatar = MailboxAvatar(stored: stored) { mailboxAvatars[id] = avatar }
            }
            preferences.replaceMailboxIdentities(nicknames: nicknames, avatars: mailboxAvatars)
        }

        let layout = MailboxLayout(
            ungrouped: snapshot.mailboxOrder.compactMap { idForKey[$0] },
            groups: snapshot.groups.map { MailboxGroup(id: $0.id, name: $0.name, accountIDs: $0.mailboxes.compactMap { idForKey[$0] }) }
        )
        preferences.updateLayout { $0 = layout }

        preferences.updateRules {
            $0.quietHours = snapshot.quietHours
            $0.mutedAccounts = Set(snapshot.mutedMailboxes.compactMap { idForKey[$0] })
            $0.blockedSenders = snapshot.blockedSenders
            $0.rules = snapshot.rules
        }
        if let templates = snapshot.templates { preferences.updateTemplates { $0 = templates } }
        #if os(macOS)
        if let theme = snapshot.macTheme { MacThemeStore.shared.applySyncData(theme) }
        #endif
        return applyExtras(snapshot, to: store, idForKey: idForKey)
    }
}
