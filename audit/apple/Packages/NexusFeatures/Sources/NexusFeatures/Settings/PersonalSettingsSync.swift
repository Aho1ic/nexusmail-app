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
        /// When the group was last made, renamed or refilled (`PersonalSettingsSyncGroups`). Optional: a copy written
        /// before groups merged has none.
        public var updatedAtMs: Int64? = nil
    }

    public var switches: [String: Bool] = [:]
    public var appearance = PersonalMailPreferences.AppearanceMode.system.rawValue
    public var unreadColor = PersonalMailPreferences.HighlightColor.blue.rawValue
    public var stackCountColor = PersonalMailPreferences.HighlightColor.orange.rawValue
    public var mailboxColors: [String: String] = [:]
    public var mailboxTags: [String: String] = [:]
    public var mailboxOrder: [String] = []
    public var groups: [Group] = []
    /// Group id to when it was deleted: a deletion wins only over a version of the group older than it. Optional, as
    /// in a copy written before groups merged.
    public var deletedGroups: [String: Int64]?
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
    /// "归类为" by hand: sender address to category (`PersonalMailRules.senderCategories`). Optional: a copy written
    /// before categories has none, and must not clear this device's.
    public var senderCategories: [String: String]?
    /// Nexus AI's "我的动作". Optional: a copy written before them has none, and must not clear this device's.
    public var aiActions: [PersonalAIAction]?
    /// Each mailbox's preference for AI, by mailbox key. Optional, as above.
    public var aiPreferences: [String: PersonalAIPreference]?
    /// "发往云端前遮住". Optional, as above: a copy without it leaves this device's switches as they are.
    public var egressMask: EgressMaskSettings?
    /// "也提醒这些文件夹" (`PersonalMailRules.notifiedFolders`), by mailbox key. Optional, as above.
    public var notifiedFolders: [String: [String]]?
    /// The filter bar, the toolbars, the sidebar and "在主界面显示临时邮箱". Nil until someone changes them: an update that
    /// only knows about them must not count as a change.
    public var inboxSegments: [String]?
    public var actionBars: [String: [String]]?
    public var sidebar: SidebarChoices?
    public var showsTempMail: Bool?
    /// "合并重复邮件", in the same way.
    public var mergesDuplicates: Bool?
    /// The settings of one value each that were chosen on some device, by name (`SyncChoice`). A name that is missing nobody has
    /// chosen; names of a later version go along.
    public var choices: [String: String]?
    /// "发件人名称与签名", by mailbox key. Nil until somebody wrote one.
    public var senders: [String: SyncedSender]?
    /// "我认识的发件人" and what was unsubscribed from. Nil until there is something.
    public var known: SyncedKnown?
    /// The mailboxes "AI 批注" leaves out, by mailbox key. Nil until somebody chose.
    public var unannotated: [String]?
    /// The order of loose mailboxes and groups among each other (`PersonalSettingsSyncGroups`). Optional, as above.
    public var arrangement: Arrangement?

    /// The top level of the mailbox list: `m:` with a mailbox key, `g:` with a group's id. It has a time of its own, so
    /// that another device's later change of some other setting does not put an older order back.
    public struct Arrangement: Codable, Equatable, Sendable {
        public var items: [String]
        public var updatedAtMs: Int64
    }

    public struct SyncedAvatars: Codable, Equatable, Sendable {
        public var listAvatar: String
        public var badge: String
        public var brandAvatars: Bool
        /// By mailbox key.
        public var nicknames: [String: String]
        /// By mailbox key, as `MailboxAvatar.stored`; never a photo.
        public var mailboxAvatars: [String: String]
    }

    /// A stable fingerprint: keys sorted, so the same settings always hash the same. The groups' and the order's times and
    /// the deletions are left out: they describe changes, and a copy differing only in them holds the same settings.
    var fingerprint: String {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        var content = self
        for index in content.groups.indices { content.groups[index].updatedAtMs = nil }
        content.deletedGroups = nil
        content.arrangement?.updatedAtMs = 0
        let data = (try? encoder.encode(content)) ?? Data()
        return SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
    }
}

/// One write of the synced settings: who wrote it and when, for last-writer-wins.
public struct SyncedSettings: Codable, Equatable, Sendable {
    public var version = 1
    public var updatedAtMs: Int64
    public var deviceID: String
    public var settings: PersonalSettingsSnapshot
    /// When the first of the copies this one goes back to was written; zero stands for before this was kept. Optional,
    /// as are the next two: a copy an older version wrote has none of them.
    public var beganAtMs: Int64? = nil
    /// The devices whose settings this copy takes account of, its writer's among them.
    public var devices: [String]? = nil
    /// The mailboxes the copy speaks for, each as a hash of its key: those something was chosen for, here or in a copy
    /// before. It says nothing about any other mailbox, even one its writer has.
    public var mailboxes: [String]? = nil
    /// The deletion of the copy its writer last knew of (`SyncErasure.generation`), zero for none.
    public var generation: Int64? = nil
    /// When each item was last changed, and where (`SyncItem`, by its raw name). One that is missing here nobody has chosen: what
    /// the settings hold of it says nothing. Nil in a copy of an older version, which speaks for all it knows.
    public var items: [String: SyncItemStamp]? = nil
    /// What kind of device each is, by its id: "iPhone", "iPad" or "Mac".
    public var labels: [String: String]? = nil
}

/// Where the synced copy lives.
public protocol SettingsSyncBackend: Sendable {
    func load() throws -> SyncedSettings?
    func save(_ value: SyncedSettings) throws
    /// Deletes the copy, for every device.
    func erase() throws
    /// The mark a deletion leaves (`SyncErasure`), kept apart from the copy.
    func loadErasure() throws -> SyncErasure?
    func saveErasure(_ value: SyncErasure) throws
}

/// The synced copy as one item in iCloud Keychain: end-to-end encrypted by Apple and shared by every device signed in
/// to the same Apple Account with iCloud Keychain on — the same Apple Account the official account signs in with. No
/// NexusMail server ever sees it: the settings include blocked senders and mailbox addresses, which are personal mail
/// data and stay off the official services. The iOS and Mac apps share a bundle identifier, so they share the item's
/// access group.
public final class KeychainSettingsSyncBackend: SettingsSyncBackend {
    private let service: String
    private static let account = "personal-settings"
    private static let erasureAccount = "personal-settings-erased"

    public init(service: String = "com.nexusmail.settings-sync.v1") { self.service = service }

    private func query(_ account: String) -> [String: Any] {
        [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
            kSecAttrSynchronizable as String: true,
            kSecUseDataProtectionKeychain as String: true,
        ]
    }

    public func load() throws -> SyncedSettings? {
        try read(Self.account).map { try JSONDecoder().decode(SyncedSettings.self, from: $0) }
    }

    public func save(_ value: SyncedSettings) throws { try write(try JSONEncoder().encode(value), Self.account) }

    public func erase() throws {
        let status = SecItemDelete(query(Self.account) as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else {
            throw PlatformError(code: .unknown, message: String(localized: "无法删除同步的副本，请解锁设备后重试。"))
        }
    }

    public func loadErasure() throws -> SyncErasure? {
        try read(Self.erasureAccount).map { try JSONDecoder().decode(SyncErasure.self, from: $0) }
    }

    public func saveErasure(_ value: SyncErasure) throws {
        try write(try JSONEncoder().encode(value), Self.erasureAccount)
    }

    private func read(_ account: String) throws -> Data? {
        var request = query(account)
        request[kSecReturnData as String] = true
        request[kSecMatchLimit as String] = kSecMatchLimitOne
        var result: CFTypeRef?
        let status = SecItemCopyMatching(request as CFDictionary, &result)
        if status == errSecItemNotFound { return nil }
        guard status == errSecSuccess, let data = result as? Data else {
            throw PlatformError(code: .unknown, message: String(localized: "无法读取同步的设置，请解锁设备后重试。"))
        }
        return data
    }

    private func write(_ data: Data, _ account: String) throws {
        var status = SecItemUpdate(query(account) as CFDictionary, [kSecValueData as String: data] as CFDictionary)
        if status == errSecItemNotFound {
            var item = query(account)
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
/// from the last one this device wrote or applied) is compared with this device's settings item by item (`SyncItem`): of
/// each the version changed later is taken, and where this device has it, the two together are written. Its own changes are
/// told from what it had at its last pass (`OwnSettings`), so what only the copy knows never looks like one. Clocks only
/// decide such a conflict; a copy is never skipped because another device's clock runs behind. A local change with nothing
/// new to apply is written. A mailbox added here first takes its settings from the copy (`adopt`), and one the copy never
/// heard of keeps what it has here.
/// A device new to the sync does not replace the others' settings (`goesFirst`): until the person has changed something
/// it writes nothing (`isUntouched`), and a copy written before it had seen any gives way to theirs.
/// Mailbox groups are the exception to replacing: they merge group by group either way
/// (`PersonalSettingsSyncGroups`), so a device that writes before it has seen another's groups does not erase them; the
/// order they and the loose mailboxes are in is taken from whichever copy changed it last.
/// Changes are noticed as they happen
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
            if isEnabled {
                resumeAfterErasure()
                requestSync(after: .zero)
            } else {
                status = .idle
            }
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
    /// Why the last pass over the POP3 accounts' marks failed (`syncPOP3State`); nil when it did not, or there are
    /// none.
    public internal(set) var pop3StateStatus: String?
    /// Whether the person's notes on mail sync too (`syncNotes`). Off until they turn it on, on each device: a note is what
    /// they told nobody. Turned off again, what this device wrote stays in iCloud until the copy is deleted (`eraseCopy`).
    public var syncsNotes: Bool {
        didSet {
            defaults.set(syncsNotes, forKey: Self.notesEnabledKey)
            if syncsNotes { requestSync(after: .zero) } else { (notesStatus, notesLeftOut) = (nil, 0) }
        }
    }
    /// Whether the person's own model service with its key syncs too (`syncAIService`). Off until they turn it on, on each device,
    /// after the page has said what that does (`setSyncs`); off everywhere while it is held back.
    public var syncsAIService: Bool { chosenAIService && !isHeldBack(.aiService) }
    var chosenAIService: Bool {
        didSet {
            defaults.set(chosenAIService, forKey: Self.aiServiceEnabledKey)
            if chosenAIService { requestSync(after: .zero) } else { aiServiceStatus = nil }
        }
    }
    /// Why the last pass over the service failed; nil when it did not.
    public internal(set) var aiServiceStatus: String?
    /// Why the last pass over the notes failed; nil when it did not.
    public internal(set) var notesStatus: String?
    /// How many of this device's notes the others are not told, the oldest: there was no room for more.
    public internal(set) var notesLeftOut = 0
    /// Whether the to-dos sync too (`syncTodos`), each device with a switch of its own. Off until the person turns it on for as
    /// long as it is held back (`heldBackItems`). Turned off again, what this device wrote stays in iCloud as the notes do.
    public var syncsTodos: Bool {
        didSet {
            defaults.set(syncsTodos, forKey: Self.todosEnabledKey)
            if syncsTodos { requestSync(after: .zero) } else { (todosStatus, todosLeftOut) = (nil, 0) }
        }
    }
    /// Why the last pass over the to-dos failed; nil when it did not.
    public internal(set) var todosStatus: String?
    /// How many of this device's to-dos the others are not told: finished ones first, then those changed longest ago.
    public internal(set) var todosLeftOut = 0
    /// Whether what the person said with "不用回" syncs too (`syncNoReplies`): with the to-dos, as long as they have not said
    /// otherwise.
    public var syncsNoReplies: Bool {
        get { chosenNoReplies ?? syncsTodos }
        set { chosenNoReplies = newValue }
    }
    /// What the person said of `syncsNoReplies`; nil while they have said nothing.
    var chosenNoReplies: Bool? {
        didSet {
            defaults.set(chosenNoReplies, forKey: Self.noRepliesEnabledKey)
            if syncsNoReplies { requestSync(after: .zero) } else { noRepliesStatus = nil }
        }
    }
    /// Why the last pass over them failed; nil when it did not.
    public internal(set) var noRepliesStatus: String?
    /// The items left out on this device (`setSyncs`), names of a later version among them. The choice stays on this device.
    public internal(set) var itemsOff: Set<String> {
        didSet { if itemsOff != oldValue { defaults.set(itemsOff.sorted(), forKey: Self.itemsOffKey) } }
    }
    /// The last changes that came from another device or went out from this one, the newest first.
    public internal(set) var changes: [SyncChange] = [] {
        didSet { if changes != oldValue { defaults.set(try? JSONEncoder().encode(changes), forKey: Self.changesKey) } }
    }
    /// The other devices this one's settings go together with, by kind ("iPhone", "iPad", "Mac"); empty before one was seen.
    public internal(set) var otherDevices: [String] = []

    /// What the public privacy policy does not allow to sync yet: each item named here is off on every device, whatever its own
    /// switch says, and the page does not show it. Empty since 2026-12-25: the owner decided that all of them sync, and the policy
    /// that says so is to be online before the build that has this is given to testers.
    public static let heldBackItems: Set<String> = []
    /// Mailboxes other devices still have that were deleted on this one: offered in the settings ("添加到这台设备")
    /// rather than added by themselves.
    public internal(set) var pendingAccounts: [SyncedAccount] = []

    /// Whether anything synced is in iCloud Keychain, as far as this device has looked (`refreshHasCopy`).
    public internal(set) var hasCopy = false
    /// Whether syncing stopped here because the copy was deleted on another device; until it is turned on again.
    public internal(set) var wasErasedElsewhere: Bool

    @ObservationIgnored weak var store: PersonalMailStore?
    @ObservationIgnored let backend: any SettingsSyncBackend
    @ObservationIgnored let accountBackend: any AccountSyncBackend
    @ObservationIgnored let pop3Backend: any POP3StateBackend
    @ObservationIgnored let notesBackend: any DeviceItemsBackend
    @ObservationIgnored let todosBackend: any DeviceItemsBackend
    @ObservationIgnored let noRepliesBackend: any DeviceItemsBackend
    @ObservationIgnored let heldBack: Set<String>
    @ObservationIgnored let aiServiceBackend: any AIServiceSyncBackend
    @ObservationIgnored let defaults: UserDefaults
    @ObservationIgnored let now: () -> Date
    @ObservationIgnored let deviceID: String
    /// Whether this is a Mac, for what goes only among Macs or only among iPhones and iPads. Tests, which run on the Mac, stand in
    /// for the iPhone here.
    @ObservationIgnored var isMac: Bool = {
        #if os(macOS)
        true
        #else
        false
        #endif
    }()
    /// The last synced copy read; it carries the settings of mailboxes this device does not have.
    @ObservationIgnored private(set) var lastRemote: SyncedSettings?
    /// The mailboxes spoken for in what is carried over from the synced copies, as `SyncedSettings.mailboxes` has them.
    @ObservationIgnored private var carriedNames: Set<String> = []
    @ObservationIgnored private var loop: Task<Void, Never>?
    @ObservationIgnored private var pending: Task<Void, Never>?
    @ObservationIgnored private var observing = false
    @ObservationIgnored var knownObserver: (any NSObjectProtocol)?
    @ObservationIgnored var lastKnown: [String] = []
    /// A pass, or a deletion of the copy, is under way.
    @ObservationIgnored var isPassing = false
    @ObservationIgnored var lastSweep: Date?
    /// How the other devices receive the mailboxes, and how the list says they are received, as of the last pass
    /// (`waysElsewhere`).
    @ObservationIgnored var receivingElsewhere: [DeviceReceiving] = []
    @ObservationIgnored var syncedWays: [String: ReceivingWay] = [:]
    static let interval: Duration = .seconds(30)

    static let enabledKey = "NexusMail.SettingsSync.enabled"
    static let deviceKey = "NexusMail.SettingsSync.device"
    static let seenKey = "NexusMail.SettingsSync.seen"
    static let fingerprintKey = "NexusMail.SettingsSync.fingerprint"
    static let beganKey = "NexusMail.SettingsSync.began"
    static let devicesKey = "NexusMail.SettingsSync.devices"
    static let describedKey = "NexusMail.SettingsSync.described"

    public init(
        store: PersonalMailStore, backend: any SettingsSyncBackend = KeychainSettingsSyncBackend(),
        accountBackend: any AccountSyncBackend = KeychainAccountSyncBackend(),
        pop3Backend: any POP3StateBackend = KeychainPOP3StateBackend(),
        notesBackend: any DeviceItemsBackend = KeychainDeviceItemsBackend.notes,
        todosBackend: any DeviceItemsBackend = KeychainDeviceItemsBackend.todos,
        noRepliesBackend: any DeviceItemsBackend = KeychainDeviceItemsBackend.noReplies,
        aiServiceBackend: any AIServiceSyncBackend = KeychainAIServiceSyncBackend(),
        defaults: UserDefaults = .standard, now: @escaping () -> Date = Date.init,
        heldBack: Set<String> = PersonalSettingsSync.heldBackItems
    ) {
        self.store = store
        self.heldBack = heldBack
        self.backend = backend
        self.accountBackend = accountBackend
        self.pop3Backend = pop3Backend
        self.notesBackend = notesBackend
        self.todosBackend = todosBackend
        self.noRepliesBackend = noRepliesBackend
        self.aiServiceBackend = aiServiceBackend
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
        syncsNotes = defaults.object(forKey: Self.notesEnabledKey) as? Bool ?? true
        syncsTodos = defaults.object(forKey: Self.todosEnabledKey) as? Bool ?? !heldBack.contains(Self.todosItemName)
        chosenNoReplies = defaults.object(forKey: Self.noRepliesEnabledKey) as? Bool
        chosenAIService = defaults.bool(forKey: Self.aiServiceEnabledKey)
        itemsOff = Set(defaults.stringArray(forKey: Self.itemsOffKey) ?? [])
        changes = defaults.data(forKey: Self.changesKey).flatMap { try? JSONDecoder().decode([SyncChange].self, from: $0) } ?? []
        wasErasedElsewhere = defaults.bool(forKey: Self.erasedElsewhereKey)
        if defaults.object(forKey: Self.joinedKey) == nil { defaults.set(Self.ms(now()), forKey: Self.joinedKey) }
    }

    /// Whether this device has exchanged settings or mailboxes with the copy.
    var hasTakenPart: Bool { seenCopy != nil || !knownAccounts.isEmpty }

    /// Forgets what this device exchanged with a copy that is gone: turned on again, syncing starts as on a new device,
    /// and folders, aliases and the proxy merge as on a first contact. What was changed here since the last pass stays
    /// known, and so do the times of the groups' changes and what became of the mailboxes (`forgetKnownAccounts`).
    func forgetExchange() {
        forgetKnownAccounts()
        for key in [
            Self.seenKey, Self.fingerprintKey, Self.beganKey, Self.devicesKey, Self.describedKey,
            Self.collectionsSeenKey, Self.proxySeenKey, Self.identitiesSeenKey, Self.itemStampsKey, Self.itemHashesKey,
            Self.reconcilingKey, Self.twinsKey,
        ] { defaults.removeObject(forKey: key) }
        lastRemote = nil
        carriedNames = []
    }

    /// The last synced copy this device wrote or applied, as "time|device".
    var seenCopy: String? {
        get { defaults.string(forKey: Self.seenKey) }
        set { defaults.set(newValue, forKey: Self.seenKey) }
    }

    private static func copyID(_ value: SyncedSettings) -> String { "\(value.updatedAtMs)|\(value.deviceID)" }

    private var syncedFingerprint: String? {
        get { defaults.string(forKey: Self.fingerprintKey) }
        set { defaults.set(newValue, forKey: Self.fingerprintKey) }
    }

    /// `SyncedSettings.beganAtMs` for this device's settings; nil before its first copy.
    var beganAtMs: Int64? {
        get { (defaults.object(forKey: Self.beganKey) as? NSNumber)?.int64Value ?? (seenCopy == nil ? nil : 0) }
        set { defaults.set(newValue, forKey: Self.beganKey) }
    }

    /// The devices whose settings this device's go back to. This one is among them only until it took settings that go
    /// back further: a copy that knows it from before then knows nothing of those.
    private var knownDevices: [String] {
        get {
            if let known = defaults.stringArray(forKey: Self.devicesKey) { return known }
            // Before this was kept: the copy last seen was this device's own, or one it had taken.
            guard let writer = seenCopy?.split(separator: "|").last, writer != deviceID else { return [deviceID] }
            return [deviceID, String(writer)]
        }
        set { defaults.set(newValue, forKey: Self.devicesKey) }
    }

    /// This device's settings now take account of the copy's.
    private func join(_ copy: SyncedSettings) {
        let theirs = (copy.devices ?? []).filter { $0 != copy.deviceID } + [copy.deviceID]
        if let began = copy.beganAtMs, began < beganAtMs ?? .max {
            knownDevices = theirs
            beganAtMs = began
        } else {
            let known = knownDevices
            knownDevices = known + theirs.filter { !known.contains($0) }
            beganAtMs = beganAtMs ?? 0
        }
    }

    /// The mailboxes of this device that its next copy speaks for besides those something is chosen for now; nil after an
    /// update, until the first pass. One whose last setting was cleared stays, or the other devices would put it back.
    private var describedMailboxes: Set<String>? {
        get { defaults.stringArray(forKey: Self.describedKey).map(Set.init) }
        set { defaults.set(newValue?.sorted(), forKey: Self.describedKey) }
    }

    /// Speaks for the mailboxes a copy just taken speaks for. One an older version wrote speaks for all of this
    /// device's, but those added since the last pass.
    private func describe(asIn copy: SyncedSettings, _ store: PersonalMailStore) {
        let before = carriedNames.union(describedMailboxes ?? [])
        let last = copy.mailboxes == nil ? ownSettings : nil
        var described: Set<String> = []
        for (key, id) in Self.idsByKey(store) {
            let name = Self.digest(key)
            if before.contains(name) || last?.hasMailbox(id) == true { described.insert(name) }
        }
        describedMailboxes = described
    }

    /// Whether this device's settings go before the copy's (true) or after them (false) whatever the clocks say: when
    /// neither takes account of the other, a device new to the sync wrote before it had seen the others' copy, and the
    /// settings that go back further go first. Nil when the later change wins, as it does otherwise.
    private func goesFirst(over copy: SyncedSettings) -> Bool? {
        guard let own = beganAtMs, let theirs = copy.beganAtMs, own != theirs,
              let devices = copy.devices, Set(devices).isDisjoint(with: knownDevices) else { return nil }
        return own < theirs
    }

    /// Starts passing every half minute, and on every local change; the first pass runs now.
    public func start() {
        observe()
        observeKnown()
        guard loop == nil else { return }
        loop = Task { [weak self] in
            while !Task.isCancelled {
                await self?.syncNow()
                self?.sweepLeftovers()
                try? await Task.sleep(for: Self.interval)
            }
        }
    }

    public func stop() {
        loop?.cancel()
        loop = nil
        pending?.cancel()
        pending = nil
        stopObservingKnown()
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
        guard isEnabled, !isPassing, let store else { return }
        isPassing = true
        defer { isPassing = false }
        // Until the database has been read no mailbox is known: a copy applied then would clear their settings.
        if store.lastLoadedAt == nil { await store.load() }
        guard store.lastLoadedAt != nil else { return }
        store.ai.readAgainIfNeeded()
        let remote: SyncedSettings?
        do {
            if try followErasure() { return }
            if ownSettings == nil, seenCopy != nil {
                noteOwnSettings(ofEarlierVersion: syncedFingerprint, copy: try currentCopy()?.settings, in: store)
            }
            takeOverEarlierVersion(copy: try currentCopy(), in: store)
            // Mailboxes first: one added here takes its colour, tag and group from the synced settings below.
            if syncsAccounts {
                readReceiving()
                await syncAccounts(store)
                shareReceiving(store)
            }
            // POP3 servers keep no marks: the devices sharing an account tell each other theirs.
            if !isOff(.pop3) { await syncPOP3State(store) }
            await syncRecords(store)
            syncAIService(store)
            noteChanges(store)
            if !isOff(.mailboxOrder) { stampGroups(store.preferences.mailboxLayout) }
            remote = try currentCopy()
        } catch {
            status = .unavailable(PersonalMailActionDiagnostics.record("settings.sync.read", error))
            return
        }
        var added: [PersonalMailStore.AccountRow] = []
        if let synced = ownSettings { added = store.accounts.filter { !synced.hasMailbox($0.id) } }
        if let remote, !added.isEmpty {
            do {
                try adopt(added, from: remote.settings, in: store)
            } catch {
                status = .unavailable(PersonalMailActionDiagnostics.record("settings.sync.adopt", error))
                return
            }
        }
        // Mail a synced folder named that has arrived since goes into the folder before anything is compared.
        if !isOff(.folders) { fillPendingCollections(store) }
        let local = export(from: store)
        if let remote, itemStamps == nil, Self.copyID(remote) == seenCopy { adoptStamps(of: remote, byEarlierVersion: true) }
        // An item just turned on takes what the copy has of it, also when the copy is no news. So does one this version is the
        // first to sync, or that is held back no longer: another device may have written it before.
        let turnedOn = !reconciling.isEmpty || remote.map { !newcomers(in: $0).isEmpty } ?? false
        let isNew = remote.map { Self.copyID($0) != seenCopy || turnedOn } ?? false
        let ownFirst = isNew ? remote.flatMap { goesFirst(over: $0) } : nil
        let before = lastRemote
        if let remote {
            lastRemote = remote
            // What a device new to the sync has for a mailbox missing here is passed on without speaking for it.
            if ownFirst != true {
                carriedNames = Set(remote.mailboxes ?? remote.settings.mailboxKeys.map { Self.digest($0) })
                if isNew || describedMailboxes == nil { describe(asIn: remote, store) }
            }
            // The first pass after an update: whose settings these are.
            if !isNew, defaults.object(forKey: Self.devicesKey) == nil { join(remote) }
            noteDevices(in: remote)
        }
        if let remote, isNew {
            if remote.settings.fingerprint == syncedFingerprint, !turnedOn {
                // Another write of what this device already has. One new to the sync is told that they are in step.
                join(remote)
                adoptStamps(of: remote)
                seenCopy = Self.copyID(remote)
                if ownFirst == true { syncedFingerprint = nil }
            } else if ownFirst == true {
                // This device's settings go first, but not over groups it has never seen. From a device new to the sync comes
                // only what it has for mailboxes nothing is known of here.
                let known = local.mailboxKeys.union(Self.idsByKey(store).keys)
                let own = local.taking(remote.settings.mailboxKeys.subtracting(known), from: remote.settings)
                let merge = Self.mergeGroups(
                    own, writtenAt: Self.ms(now()), with: remote.settings, writtenAt: remote.updatedAtMs
                )
                let merged = Self.replacingGroups(own, with: merge)
                if !isOff(.mailboxOrder), Self.merge(merge, differsFrom: local) {
                    applyGroups(merged, idForKey: Self.idsByKey(store), to: store.preferences)
                }
                lastRemote?.settings = merged
                lastRemote?.items = stamps(own: export(from: store, carrying: nil, itemLimit: .max), copy: before)
                // Written back even when nothing changed here.
                syncedFingerprint = nil
            } else {
                // Of each item the later version. This device's groups merge with the copy's, and mailboxes added here, or that
                // the copy never heard of, keep what they have.
                let own = export(from: store, carrying: nil, itemLimit: .max)
                let won = ownFirst == false ? [] : itemsWon(over: remote, own: own)
                let local = export(from: store)
                var copy = remote.settings
                let meetsSenders = !isOff(.senders) && (ownFirst == false || itemStamps?[SyncItem.senders.rawValue] == nil)
                    && mergeSenders(of: &copy, with: local)
                for item in won where item != .senders || !meetsSenders { copy.take(item, from: local) }
                if !isOff(.rules) { copy.keepRules(between: local, and: remote.settings) }
                if !isOff(.serverFolders) { copy.keepFolders(between: local, and: remote.settings, since: before?.settings) }
                if !isOff(.mergedFolders) {
                    // Each side may have made some before the two met.
                    let isFirst = ownFirst == false || itemStamps?[SyncItem.mergedFolders.rawValue] == nil
                    copy.keepMergedFolders(between: local, and: remote.settings, since: isFirst ? .init() : before?.settings)
                }
                // These only ever grow: what both have together, whoever added last.
                if !isOff(.known), copy.known != nil { copy.known = local.known }
                // An older version drops what it does not know, also inside an item it does.
                if remote.items == nil {
                    if copy.mergesDuplicates == nil, !isOff(.grouping) { copy.mergesDuplicates = local.mergesDuplicates }
                    if !isOff(.alerts) { copy.fillChoices(of: .alerts, from: local) }
                    if !isOff(.replies) { copy.fillChoices(of: .replies, from: local) }
                }
                var kept = Set(added.compactMap { Self.mailboxKey($0) })
                if let named = remote.mailboxes {
                    kept.formUnion(Self.idsByKey(store).keys.filter { !named.contains(Self.digest($0)) })
                }
                copy = copy.taking(kept, from: local)
                var keptGroups = false
                if !isOff(.mailboxOrder) {
                    let merge = Self.mergeGroups(copy, writtenAt: remote.updatedAtMs, with: local, writtenAt: Self.ms(now()))
                    keptGroups = Self.merge(merge, differsFrom: copy)
                    copy = Self.replacingGroups(copy, with: merge)
                }
                noteTaken(copy, from: remote, local: local)
                let keptExtras = apply(copy, to: store)
                let keptLocal = keptExtras || keptGroups || copy != remote.settings
                takeStamps(of: remote, but: won, in: store)
                join(remote)
                seenCopy = Self.copyID(remote)
                reconciling = []
                if !keptLocal {
                    ownSettings = readOwnSettings(store)
                    changedItems = [:]
                    syncedFingerprint = export(from: store).fingerprint
                    status = .synced(now())
                    return
                }
                // This device has something the copy lacks, or a later version of it: write the two together.
                syncedFingerprint = nil
            }
        }
        if remote == nil, seenCopy == nil, isUntouched(store) {
            // Another device's copy may still be on its way, and iCloud Keychain would keep this later, empty one.
            status = .synced(now())
            return
        }
        let current = export(from: store)
        // Nothing to write when the copy last seen says the same: a mailbox added back, say, that is as it was.
        if let remote, syncedFingerprint != nil, Self.copyID(remote) == seenCopy,
           remote.settings.fingerprint == current.fingerprint {
            syncedFingerprint = current.fingerprint
        }
        if remote == nil || current.fingerprint != syncedFingerprint {
            let nowMs = Self.ms(now())
            let alone = export(from: store, carrying: nil, itemLimit: .max)
            let own = Set(settingAside(alone, copy: nil).describedMailboxes.map { Self.digest($0) })
            let described = own.union(describedMailboxes ?? [])
            let names = described.union(carriedNames)
            let devices = knownDevices
            let written = SyncedSettings(
                updatedAtMs: nowMs, deviceID: deviceID, settings: current, beganAtMs: beganAtMs ?? nowMs,
                devices: devices.filter { $0 != deviceID } + [deviceID], mailboxes: names.sorted(),
                generation: generation, items: stamps(own: alone, copy: lastRemote),
                labels: (lastRemote?.labels ?? [:]).merging([deviceID: Self.deviceLabel]) { _, own in own }
            )
            do {
                try backend.save(written)
            } catch {
                status = .unavailable(PersonalMailActionDiagnostics.record("settings.sync.write", error))
                return
            }
            noteSent(written)
            lastRemote = written
            itemStamps = (written.items ?? [:]).filter { SyncItem(rawValue: $0.key).map { !isOff($0) } ?? false }
            itemHashes = Self.hashes(of: current)
            beganAtMs = written.beganAtMs
            knownDevices = devices
            describedMailboxes = described
            carriedNames = names
            seenCopy = Self.copyID(written)
            syncedFingerprint = current.fingerprint
        }
        ownSettings = readOwnSettings(store)
        changedItems = [:]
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
                // A pass notes them itself, and what it applies is none.
                guard !self.isPassing, let store = self.store else { return }
                self.noteChanges(store)
                if self.isEnabled { self.requestSync() }
            }
        }
    }

    // MARK: Mapping

    static func ms(_ date: Date) -> Int64 { Int64((date.timeIntervalSince1970 * 1000).rounded()) }

    /// A mailbox's name across devices; nil for one without a known address.
    ///
    /// Nil for one this device has without its login: a phone set up from a backup has older settings and records, and says nothing
    /// for a mailbox before the person has signed in to it again.
    nonisolated static func mailboxKey(_ account: PersonalMailStore.AccountRow) -> String? { account.lacksLogin ? nil : key(of: account) }

    nonisolated static func key(of account: PersonalMailStore.AccountRow) -> String? {
        guard let username = account.username?.trimmingCharacters(in: .whitespacesAndNewlines), !username.isEmpty else { return nil }
        return "\(account.provider):\(username.lowercased())"
    }

    /// What this device says in the copy: of the items left out here, what the copy has.
    func export(from store: PersonalMailStore) -> PersonalSettingsSnapshot {
        settingAside(export(from: store, carrying: lastRemote?.settings), copy: lastRemote?.settings)
    }

    /// This device's settings, with what `carried` has for mailboxes this device does not have, each where it was.
    func export(
        from store: PersonalMailStore, carrying carried: PersonalSettingsSnapshot?,
        itemLimit: Int = PersonalSettingsSync.maxSyncedItems
    ) -> PersonalSettingsSnapshot {
        let preferences = store.preferences
        var keyForID: [String: String] = [:]
        for account in store.accounts { if let key = Self.mailboxKey(account) { keyForID[account.id] = key } }
        let known = Set(keyForID.values)
        func unknown(_ key: String) -> Bool { !known.contains(key) }
        func placingUnknown(of theirs: [String], into own: [String]) -> [String] {
            Self.placing(theirs.filter { unknown($0) || own.contains($0) }, into: own)
        }

        var snapshot = PersonalSettingsSnapshot()
        snapshot.switches = [
            "autoLoadRemoteImages": preferences.autoLoadRemoteImages,
            "stackBySender": preferences.stackBySender,
            "stackConsecutive": preferences.stackConsecutive,
            "threadConversations": preferences.threadConversations,
            "pinStarred": preferences.pinStarred,
            "replyAllByDefault": preferences.replyAllByDefault,
            "plainTextByDefault": preferences.plainTextByDefault,
            "keyboardShortcuts": preferences.keyboardShortcuts,
            "desktopNotifications": preferences.desktopNotifications,
            "verificationCodeNotifications": preferences.verificationCodeNotifications,
            "autoCopyCodes": preferences.autoCopyCodes,
            "inboxCategories": preferences.inboxCategories,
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
        let loose = layout.ungrouped.compactMap { keyForID[$0] }
        snapshot.mailboxOrder = placingUnknown(of: carried?.mailboxOrder ?? [], into: loose)
        let stamps = groupStamps
        snapshot.groups = layout.groups.map { group in
            let theirs = carried?.groups.first { $0.id == group.id }?.mailboxes ?? []
            let members = placingUnknown(of: theirs, into: group.accountIDs.compactMap { keyForID[$0] })
            return .init(id: group.id, name: group.name, mailboxes: members, updatedAtMs: stamps[group.id]?.ms)
        }
        let deleted = deletedGroups
        snapshot.deletedGroups = deleted.isEmpty ? nil : deleted
        snapshot.arrangement = exportArrangement(of: layout, keyForID: keyForID, snapshot: snapshot, carried: carried)
        let ordered = Self.ordered(snapshot.groups, snapshot.mailboxOrder, by: snapshot.arrangement)
        snapshot.groups = ordered.groups
        snapshot.mailboxOrder = ordered.order

        let rules = preferences.rules
        snapshot.quietHours = rules.quietHours
        snapshot.mutedMailboxes = (rules.mutedAccounts.compactMap { keyForID[$0] }
            + (carried?.mutedMailboxes ?? []).filter(unknown)).sorted()
        snapshot.blockedSenders = rules.blockedSenders
        snapshot.rules = rules.rules
        snapshot.senderCategories = rules.senderCategories
        snapshot.templates = preferences.templates
        snapshot.choices = exportChoices(store, carried: carried?.choices)
        exportExtras(into: &snapshot, store: store, keyForID: keyForID, carried: carried, itemLimit: itemLimit)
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

        let leftOut = Set(SyncItem.inCopy.filter(isOff).flatMap(\.switches))
        func set(_ name: String, _ keyPath: ReferenceWritableKeyPath<PersonalMailPreferences, Bool>) {
            guard !leftOut.contains(name) else { return }
            if let value = snapshot.switches[name], preferences[keyPath: keyPath] != value { preferences[keyPath: keyPath] = value }
        }
        set("autoLoadRemoteImages", \.autoLoadRemoteImages)
        set("stackBySender", \.stackBySender)
        set("stackConsecutive", \.stackConsecutive)
        set("threadConversations", \.threadConversations)
        set("pinStarred", \.pinStarred)
        set("replyAllByDefault", \.replyAllByDefault)
        set("plainTextByDefault", \.plainTextByDefault)
        set("keyboardShortcuts", \.keyboardShortcuts)
        set("desktopNotifications", \.desktopNotifications)
        set("verificationCodeNotifications", \.verificationCodeNotifications)
        set("autoCopyCodes", \.autoCopyCodes)
        set("inboxCategories", \.inboxCategories)
        applyChoices(snapshot.choices, to: store)
        if !isOff(.appearance), let mode = PersonalMailPreferences.AppearanceMode(rawValue: snapshot.appearance),
           preferences.appearance != mode {
            preferences.appearance = mode
        }
        if !isOff(.listColors) {
            if let color = PersonalMailPreferences.HighlightColor(rawValue: snapshot.unreadColor), preferences.unreadColor != color {
                preferences.unreadColor = color
            }
            if let color = PersonalMailPreferences.HighlightColor(rawValue: snapshot.stackCountColor), preferences.stackCountColor != color {
                preferences.stackCountColor = color
            }
        }

        if !isOff(.mailboxLook) {
            var colors: [String: String] = [:]
            for (key, color) in snapshot.mailboxColors { if let id = idForKey[key] { colors[id] = color } }
            var tags: [String: String] = [:]
            for (key, tag) in snapshot.mailboxTags { if let id = idForKey[key] { tags[id] = tag } }
            preferences.replaceMailboxStyles(colors: colors, tags: tags)
        }
        if let avatars = snapshot.avatars, !isOff(.listAvatar) {
            if let mode = PersonalMailPreferences.ListAvatar(rawValue: avatars.listAvatar), preferences.listAvatar != mode {
                preferences.listAvatar = mode
            }
            if let badge = PersonalMailPreferences.AvatarBadge(rawValue: avatars.badge), preferences.avatarBadge != badge {
                preferences.avatarBadge = badge
            }
        }
        if let avatars = snapshot.avatars, !isOff(.senderPictures), preferences.brandAvatars != avatars.brandAvatars {
            preferences.brandAvatars = avatars.brandAvatars
        }
        if let avatars = snapshot.avatars, !isOff(.mailboxLook) {
            var nicknames: [String: String] = [:]
            for (key, name) in avatars.nicknames { if let id = idForKey[key] { nicknames[id] = name } }
            var mailboxAvatars: [String: MailboxAvatar] = [:]
            for (key, stored) in avatars.mailboxAvatars {
                if let id = idForKey[key], let avatar = MailboxAvatar(stored: stored) { mailboxAvatars[id] = avatar }
            }
            preferences.replaceMailboxIdentities(nicknames: nicknames, avatars: mailboxAvatars)
        }

        if !isOff(.mailboxOrder) { applyGroups(snapshot, idForKey: idForKey, to: preferences) }

        preferences.updateRules {
            if !isOff(.quietHours) { $0.quietHours = snapshot.quietHours }
            if !isOff(.alertMailboxes) { $0.mutedAccounts = Set(snapshot.mutedMailboxes.compactMap { idForKey[$0] }) }
            if !isOff(.rules) { ($0.blockedSenders, $0.rules) = (snapshot.blockedSenders, snapshot.rules) }
            if let categories = snapshot.senderCategories, !isOff(.categories) { $0.senderCategories = categories }
        }
        if let templates = snapshot.templates, !isOff(.templates) { preferences.updateTemplates { $0 = templates } }
        #if os(macOS)
        if let theme = snapshot.macTheme, !isOff(.macTheme) { MacThemeStore.shared.applySyncData(theme) }
        #endif
        return applyExtras(snapshot, to: store, idForKey: idForKey)
    }
}
