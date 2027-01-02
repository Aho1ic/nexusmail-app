import Foundation
import MailCore
import NexusCore
import NexusPersistence

/// Sends one HTTPS request to Microsoft Graph and returns what came back, without following redirects (the request
/// carries a bearer token). The app's proxy is the caller's business.
public protocol GraphHTTP: Sendable {
    func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse)
}

/// An Outlook mailbox read over Microsoft Graph's REST API, for a mailbox whose IMAP Microsoft refuses (or every new
/// Outlook mailbox, as Godwit does). It speaks the app's IMAP-shaped session: folders by name, messages by UID.
///
/// Graph names a message by an opaque id (an ImmutableId, which a move inside the mailbox keeps). `graph_messages`
/// gives each one seen in a folder a UID of its own, and `graph_folders` keeps the highest and lowest UID the folder
/// ever gave, so a UID never names a second message (a moved message's row stays, marked `gone`). New mail gets UIDs
/// above the highest, oldest first; older mail coming into view (a page further back, or the next message moving up
/// into the newest page when one leaves it) below the lowest, newest first. So "newest first", "the page before UID n"
/// and "a UID above the last one seen is new mail" mean what they mean over IMAP. A folder's UIDVALIDITY is a hash of
/// its Graph id. Bodies are the message's MIME (`$value`), parsed by the same Go code as IMAP's.
///
/// There is no IDLE: the foreground monitor checks every `pollSeconds`, each time with one delta request on the inbox
/// (`changedSinceLastCheck`), which comes back empty when nothing changed.
public actor GraphMailSession: MailEngineSession {
    public static let receiving = "graph"
    public static let baseURL = "https://graph.microsoft.com/v1.0"
    /// The UID the first message seen in a folder gets: room for a billion older below and three billion newer above.
    static let firstUID: Int64 = 1_000_000_000
    /// Graph's limit on the requests in one `$batch`.
    static let batchLimit = 20
    /// How much new mail one sync catches up with when more came than a page (the app was away a long time).
    static let catchUpLimit = 1000
    /// How many messages a page further back may read past ones already here before it stops.
    static let scanLimit = 2000
    /// How many of the newest messages are gone through for mail that is missing here.
    static let missingScanLimit = 5000
    /// The largest response read, as the bridge's own limit on a message (`maxFetchBytes`).
    public static let maxResponseBytes = 48 << 20
    static let select = "id,parentFolderId,internetMessageId,subject,from,replyTo,toRecipients,ccRecipients,receivedDateTime,"
        + "isRead,isDraft,flag,hasAttachments"

    public nonisolated let pollSeconds: Int? = 20
    /// How far back the first delta round of a folder reaches: a round from "now" alone, so it costs one short page
    /// rather than every message in the folder, with a few minutes' margin for Graph's clock against this one's.
    static let deltaMargin: TimeInterval = 5 * 60
    /// The pages one delta check follows before it gives up and says "changed" (a sync then looks for itself).
    static let deltaPages = 5
    public nonisolated let loginSummary = "graph"

    private let db: SQLiteDatabase
    private let accountID: String
    private let http: any GraphHTTP
    /// A current access token for Graph's mail scopes; `true` asks for a fresh one after Graph refused the last.
    private let token: @Sendable (Bool) async throws -> String
    /// The PlatformError reason that sends the user to sign in again (`OAuthTokenClient.reauthReason`).
    private let refusedReason: String?
    private var folderIndex: [String: GraphFolder] = [:]
    private var lastRaw: (id: String, data: Data)?
    /// Each folder's delta link: where the next delta round starts. Kept for the session only.
    private var deltaLinks: [String: String] = [:]
    private let now: @Sendable () -> Date
    private var closed = false
    /// Requests under way, cancelled when the session is closed so a late answer never lands after it.
    private var inflight: [UUID: Task<(Data, HTTPURLResponse), Error>] = [:]

    public init(
        db: SQLiteDatabase, accountID: String, http: any GraphHTTP, refusedReason: String? = nil,
        now: @escaping @Sendable () -> Date = Date.init,
        token: @escaping @Sendable (Bool) async throws -> String
    ) {
        self.now = now
        self.db = db
        self.accountID = accountID
        self.http = http
        self.refusedReason = refusedReason
        self.token = token
    }

    // MARK: Folders

    struct GraphFolder: Sendable, Hashable {
        let id: String
        let name: String
        let role: String
    }

    private static let roles: [(wellKnown: String, role: String)] = [
        ("inbox", "inbox"), ("sentitems", "\\Sent"), ("drafts", "\\Drafts"), ("deleteditems", "\\Trash"),
        ("junkemail", "\\Junk"), ("archive", "\\Archive"),
    ]

    private struct Folder: Decodable { let id: String; let displayName: String?; let parentFolderId: String?; let childFolderCount: Int? }
    private static let folderSelect = "$select=id,displayName,parentFolderId,childFolderCount"

    /// Every folder, by its path. Only the inbox has to be there: a subfolder Graph will not list, or a standard
    /// folder it will not name (refused, throttled), is left out rather than keeping the mailbox from opening; the
    /// list then says it is partial.
    public func listFolders() async throws -> [FolderDTO] {
        var raw: [Folder] = []
        var pending: [(path: String, top: Bool)] = [("/me/mailFolders?$top=250&\(Self.folderSelect)", true)]
        var seen = Set<String>()
        var partial = false
        while !pending.isEmpty, raw.count < 1000 {
            let (path, top) = pending.removeFirst()
            var next: String? = path
            do {
                while let page = next {
                    let decoded: Page<Folder> = try decode(try await call("GET", page))
                    for folder in decoded.value where seen.insert(folder.id).inserted {
                        raw.append(folder)
                        if (folder.childFolderCount ?? 0) > 0 {
                            pending.append(("/me/mailFolders/\(Self.escape(folder.id))/childFolders?$top=250&\(Self.folderSelect)", false))
                        }
                    }
                    next = decoded.nextLink
                }
            } catch where !top && !closed && error is PlatformError {
                partial = true
                continue
            }
        }
        if !pending.isEmpty { partial = true }
        // The standard folders by their well-known names, in one batch; a mailbox without one answers 404. A batch
        // Graph refuses or throttles as a whole only costs the roles: the inbox is asked for on its own below.
        let answers: [Answer]
        do {
            answers = try await batch(Self.roles.map { (method: "GET", url: "/me/mailFolders/\($0.wellKnown)?$select=id", body: nil) })
        } catch where !closed && error is PlatformError {
            answers = []
        }
        var roleByID: [String: String] = [:]
        for (index, answer) in answers.enumerated() where answer.status == 200 {
            if let id = answer.body?["id"] as? String { roleByID[id] = Self.roles[index].role }
        }
        if !roleByID.values.contains("inbox") {
            // The inbox alone is asked for again; without it there is no mailbox to open.
            let inbox: Folder = try decode(try await call("GET", "/me/mailFolders/inbox?\(Self.folderSelect)"))
            roleByID[inbox.id] = "inbox"
            if seen.insert(inbox.id).inserted { raw.append(inbox) }
        }
        let byID = Dictionary(raw.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        func name(_ folder: Folder) -> String {
            var parts: [String] = []
            var current: Folder? = folder
            var depth = 0
            while let node = current, depth < 20 {
                parts.insert(roleByID[node.id] == "inbox" ? "INBOX" : (node.displayName ?? node.id), at: 0)
                current = node.parentFolderId.flatMap { byID[$0] }
                depth += 1
            }
            return parts.joined(separator: "/")
        }
        var index: [String: GraphFolder] = [:]
        var folders: [FolderDTO] = []
        // The inbox first, so a folder of the same name never takes "INBOX" from it.
        for folder in raw.sorted(by: { (roleByID[$0.id] == "inbox" ? 0 : 1) < (roleByID[$1.id] == "inbox" ? 0 : 1) }) {
            let path = name(folder)
            let role = roleByID[folder.id] ?? ""
            // Two folders of one name: the first keeps it, as a name is how the app finds a folder.
            guard index[path] == nil else { continue }
            index[path] = GraphFolder(id: folder.id, name: path, role: role)
            let mark = role == "inbox" && partial ? [FolderDTO.partialList] : []
            folders.append(FolderDTO(name: path, delimiter: "/", attributes: role.hasPrefix("\\") ? [role] : mark))
        }
        folderIndex = index
        return folders
    }

    private func folder(_ name: String) async throws -> GraphFolder {
        if folderIndex.isEmpty { _ = try await listFolders() }
        if let found = folderIndex[name] ?? (name.caseInsensitiveCompare("INBOX") == .orderedSame ? folderIndex["INBOX"] : nil) {
            return found
        }
        _ = try await listFolders()
        guard let found = folderIndex[name] else {
            throw PlatformError(code: .resourceNotFound, message: "graph: the mailbox has no such folder")
        }
        return found
    }

    /// A folder's UIDVALIDITY: FNV-1a of its Graph id, never 0.
    public nonisolated static func uidValidity(_ folderID: String) -> UInt32 {
        var hash: UInt32 = 2_166_136_261
        for byte in folderID.utf8 {
            hash ^= UInt32(byte)
            hash = hash &* 16_777_619
        }
        return hash == 0 ? 1 : hash
    }

    private func checked(_ name: String, _ uidvalidity: UInt32) async throws -> GraphFolder {
        let folder = try await folder(name)
        guard Self.uidValidity(folder.id) == uidvalidity else {
            throw PlatformError(code: .revisionConflict, message: "graph: the folder changed")
        }
        return folder
    }

    public func selectFolder(name: String) async throws -> (uidvalidity: UInt32, uidnext: UInt32) {
        let state = try await folderState(name: name)
        return (state.uidvalidity, state.uidnext)
    }

    /// Without a look at its mail.
    public func uidValidity(folder name: String) async throws -> UInt32 { Self.uidValidity(try await folder(name).id) }

    /// The folder's count and its UIDNEXT: the folder's highest UID plus one for each new message in the newest
    /// page(s), the UIDs `latestHeaders` is about to give them. So UIDNEXT moves when mail arrives, as over IMAP, and
    /// stays put once the sync has caught up: the foreground monitor and the sync's removal check both read it.
    /// Nothing is assigned here.
    public func folderState(name: String) async throws -> FolderStateDTO {
        let folder = try await folder(name)
        struct Count: Decodable { let totalItemCount: Int? }
        let count: Count = try decode(try await call("GET", "/me/mailFolders/\(Self.escape(folder.id))?$select=totalItemCount"))
        let window = try await newestWindow(folder, top: 50, select: "id,receivedDateTime")
        let known = try mapped(ids: window.map(\.id), folder: folder.id)
        let current = try counters(folder.id)
        let below = Self.olderTail(window, known: Set(known.keys), newestMs: current?.newestMs, readBackMs: try dates(folder.id).readBackMs())
        let fresh = Set(window.map(\.id)).subtracting(known.keys).subtracting(below).count
        let next = (current?.top ?? Self.firstUID - 1) + 1 + Int64(fresh)
        return FolderStateDTO(
            uidvalidity: Self.uidValidity(folder.id), uidnext: UInt32(clamping: next),
            messages: count.totalItemCount.map { UInt32(clamping: $0) }
        )
    }

    // MARK: Headers

    /// The newest `limit` messages, and when every one of them is new mail, the pages after until they reach mail
    /// seen before: mail that came while the app was away is never left in a gap between the newest page and the
    /// cache (up to `catchUpLimit`).
    public func latestHeaders(folder name: String, limit: Int) async throws -> [MessageHeaderDTO] {
        guard limit > 0 else { return [] }
        let folder = try await folder(name)
        let window = try await newestWindow(folder, top: min(limit, 250), select: Self.select)
        return try headers(window, folder: folder.id, placement: .window)
    }

    /// The newest page, then the next while the whole page is new mail (unknown and no older than the newest seen).
    /// A folder never read before gets its first page only.
    private func newestWindow(_ folder: GraphFolder, top: Int, select: String) async throws -> [GraphMessage] {
        let current = try counters(folder.id)
        var window: [GraphMessage] = []
        var next: String? = "/me/mailFolders/\(Self.escape(folder.id))/messages?$orderby=receivedDateTime%20desc&$top=\(top)&$select=\(select)"
        while let path = next {
            let page: Page<GraphMessage> = try decode(try await call("GET", path))
            window += page.value
            guard let current, current.isRead, window.count < Self.catchUpLimit, !page.value.isEmpty else { break }
            let known = try mapped(ids: page.value.map(\.id), folder: folder.id)
            guard page.value.allSatisfy({ known[$0.id] == nil && $0.receivedMs >= current.newestMs }) else { break }
            next = page.nextLink
        }
        return window
    }

    /// Of a newest-first window, the unknown messages at its old end that are older than the newest mail the folder
    /// has given a UID: older mail coming into view (one above it left the folder), not new mail.
    ///
    /// The first known message ends them, unless it is from before the folder was read back to (`readBackMs`): then a search found
    /// it, it says nothing about what stands above it, and the walk goes on.
    nonisolated static func olderTail(_ window: [GraphMessage], known: Set<String>, newestMs: Int64?, readBackMs: Int64? = nil) -> Set<String> {
        guard let newestMs else { return [] }
        var tail = Set<String>()
        for message in window.reversed() {
            if known.contains(message.id) {
                guard let readBackMs, message.receivedMs < readBackMs else { break }
                continue
            }
            guard message.receivedMs < newestMs else { break }
            tail.insert(message.id)
        }
        return tail
    }

    /// The page before `uid`: messages received no later than it (to the whole second, so one received in the same
    /// second is not skipped), leaving out those already here at or above it, following Graph's pages until `limit`
    /// are found or the folder ends. The anchor's time is kept after it leaves the folder, so moving the oldest
    /// message read away does not end the paging.
    public func headers(folder name: String, uidvalidity: UInt32, before uid: UInt32, limit: Int) async throws -> [MessageHeaderDTO] {
        guard limit > 0 else { return [] }
        let folder = try await checked(name, uidvalidity)
        guard let received = try dates(folder.id).date(of: Int64(uid)) else { return [] }
        let ceiling = (received + 999) / 1000 * 1000
        let filter = "receivedDateTime le \(Self.isoDate(ceiling))"
        var next: String? = "/me/mailFolders/\(Self.escape(folder.id))/messages?$filter=\(Self.escapeQuery(filter))"
            + "&$orderby=receivedDateTime%20desc&$top=\(min(limit + 20, 250))&$select=\(Self.select)"
        var picked: [GraphMessage] = []
        var scanned = 0
        while let path = next {
            let page: Page<GraphMessage> = try decode(try await call("GET", path))
            scanned += page.value.count
            let known = try mapped(ids: page.value.map(\.id), folder: folder.id)
            picked += page.value.filter { known[$0.id].map { $0 < uid } ?? true }
            guard picked.count < limit, scanned < Self.scanLimit else { break }
            next = page.nextLink
        }
        return Array(try headers(picked, folder: folder.id, placement: .older).filter { $0.uid < uid }.prefix(limit))
    }

    /// Mail moved in from another folder keeps its date, so it stands in the middle of the folder, behind mail read long ago.
    public func missingHeaders(folder name: String, uidvalidity: UInt32, sinceMs: Int64, cached: Set<UInt32>) async throws -> [MessageHeaderDTO]? {
        let folder = try await checked(name, uidvalidity)
        let filter = "receivedDateTime ge \(Self.isoDate(sinceMs / 1000 * 1000))"
        var next: String? = "/me/mailFolders/\(Self.escape(folder.id))/messages?$filter=\(Self.escapeQuery(filter))"
            + "&$orderby=receivedDateTime%20desc&$top=250&$select=\(Self.select)"
        var missing: [GraphMessage] = []
        var scanned = 0
        while let path = next, scanned < Self.missingScanLimit {
            let page: Page<GraphMessage> = try decode(try await call("GET", path))
            scanned += page.value.count
            let known = try mapped(ids: page.value.map(\.id), folder: folder.id)
            missing += page.value.filter { known[$0.id].map { !cached.contains($0) } ?? true }
            next = page.nextLink
        }
        return try headers(missing, folder: folder.id, placement: .found)
    }

    private func dates(_ folder: String) -> ReceivedDates { ReceivedDates(table: .graph, folder: folder, accountID: accountID, db: db) }

    /// Graph's `$search` in its query language (KQL). Read and unread it cannot tell, so the caller looks at that itself.
    public func search(folder name: String, uidvalidity: UInt32, for search: MailServerSearch, limit: Int) async throws -> [MessageHeaderDTO] {
        if limit > 0, let day = search.unreadSince {
            let folder = try await checked(name, uidvalidity)
            // The property it is sorted by has to come first.
            let filter = "receivedDateTime ge \(MailServerSearch.day(day, shiftedBy: -1))T00:00:00Z and isRead eq false"
            let found = try await collect(
                "/me/mailFolders/\(Self.escape(folder.id))/messages?$filter=\(Self.escapeQuery(filter))&$orderby=receivedDateTime%20desc"
                    + "&$top=\(min(limit, 250))&$select=\(Self.select)",
                limit: limit
            )
            return try headers(found, folder: folder.id, placement: .found)
        }
        let terms = Self.terms(of: search)
        guard limit > 0, !terms.isEmpty else { return [] }
        let folder = try await checked(name, uidvalidity)
        let found = try await collect(
            "/me/mailFolders/\(Self.escape(folder.id))/messages?$search=\(Self.escapeQuery("\"\(terms)\""))&$top=\(min(limit, 250))&$select=\(Self.select)",
            limit: limit
        )
        return try headers(found, folder: folder.id, placement: .found)
    }

    /// The words, `participants:` for a person, and the days. The words are the person's own and may hold KQL already; quotation marks and
    /// backslashes would end the value they are sent in. The days are a day wider on each side, as for IMAP: which time zone Exchange
    /// counts them in is not said, and the caller looks at the time. Empty without words and without a person.
    nonisolated static func terms(of search: MailServerSearch) -> String {
        func plain(_ text: String) -> String {
            text.filter { $0 != "\"" && $0 != "\\" && !$0.isNewline }.trimmingCharacters(in: .whitespacesAndNewlines)
        }
        var terms = [plain(search.words)].filter { !$0.isEmpty }
        // In KQL a blank or a bracket would end the value, and an address has none.
        if let person = search.person.map({ plain($0).filter { !$0.isWhitespace && !"()".contains($0) } }), !person.isEmpty {
            terms.append("participants:\(person)")
        }
        guard !terms.isEmpty else { return "" }
        if let after = search.after { terms.append("received>=\(MailServerSearch.day(after, shiftedBy: -1))") }
        if let before = search.before { terms.append("received<\(MailServerSearch.day(before, shiftedBy: 2))") }
        return terms.joined(separator: " ")
    }

    public func find(folder name: String, uidvalidity: UInt32, messageID: String) async throws -> [MessageHeaderDTO] {
        guard !messageID.isEmpty else { return [] }
        let folder = try await checked(name, uidvalidity)
        let filter = "internetMessageId eq '\(messageID.replacingOccurrences(of: "'", with: "''"))'"
        let found = try await collect(
            "/me/mailFolders/\(Self.escape(folder.id))/messages?$filter=\(Self.escapeQuery(filter))"
                + "&$top=10&$select=\(Self.select)",
            limit: 10
        )
        return try headers(found, folder: folder.id, placement: .found)
    }

    /// Which of these Message-IDs the mailbox has, in whatever folder.
    public func known(messageIDs: [String]) async throws -> Set<String> {
        let answers = try await batch(messageIDs.map { id in
            let filter = Self.escapeQuery("internetMessageId eq '\(id.replacingOccurrences(of: "'", with: "''"))'")
            return (method: "GET", url: "/me/messages?$filter=\(filter)&$top=1&$select=id", body: nil)
        })
        var known = Set<String>()
        for (id, answer) in zip(messageIDs, answers) {
            guard answer.status == 200 else { throw PlatformError(code: .capacityUnavailable, message: "graph: status=\(answer.status) looking for mail") }
            if let found = answer.body?["value"] as? [Any], !found.isEmpty { known.insert(id) }
        }
        return known
    }

    public func flaggedHeaders(folder name: String, uidvalidity: UInt32, limit: Int) async throws -> [MessageHeaderDTO] {
        guard limit > 0 else { return [] }
        let folder = try await checked(name, uidvalidity)
        let found = try await collect(
            "/me/mailFolders/\(Self.escape(folder.id))/messages?$filter=\(Self.escapeQuery("flag/flagStatus eq 'flagged'"))"
                + "&$top=\(min(limit, 250))&$select=\(Self.select)",
            limit: limit
        )
        return try headers(found, folder: folder.id, placement: .found)
    }

    /// A query's messages, following Graph's pages, at most `limit`.
    private func collect(_ path: String, limit: Int) async throws -> [GraphMessage] {
        var found: [GraphMessage] = []
        var next: String? = path
        while let page = next, found.count < limit {
            let decoded: Page<GraphMessage> = try decode(try await call("GET", page))
            found += decoded.value
            next = decoded.nextLink
        }
        return Array(found.prefix(limit))
    }

    /// The headers of exactly these UIDs that are still in the folder. A message Graph no longer has (404), or now
    /// has in another of the mailbox's folders, is left out and its UID retired; any other answer fails the call, so
    /// nothing is taken for gone by mistake. A parent folder this session does not know (not one of the mailbox's
    /// folders as listed) is not taken as a move: the message stays.
    public func fetchBatch(folder name: String, uids: [UInt32]) async throws -> [MessageHeaderDTO] {
        let folder = try await folder(name)
        let ids = try graphIDs(uids: uids, folder: folder.id)
        guard !ids.isEmpty else { return [] }
        let order = Array(ids.keys)
        let known = Set(folderIndex.values.map(\.id))
        var found: [GraphMessage] = []
        var gone: [UInt32] = []
        let answers = try await batch(order.map { (method: "GET", url: "/me/messages/\(Self.escape(ids[$0]!))?$select=\(Self.select)", body: nil) })
        for (uid, answer) in zip(order, answers) {
            switch answer.status {
            case 200:
                guard let body = answer.body, let message = try? Self.decodeObject(GraphMessage.self, body) else {
                    throw PlatformError(code: .unknown, message: "graph: unexpected message payload")
                }
                if let parent = message.parentFolderId, parent != folder.id, known.contains(parent) {
                    gone.append(uid)
                } else {
                    found.append(message)
                }
            case 404: gone.append(uid)
            default: throw answer.error(refusedReason)
            }
        }
        try retire(gone, folder: folder.id)
        return try headers(found, folder: folder.id, placement: .found)
    }

    private func headers(_ messages: [GraphMessage], folder: String, placement: Placement) throws -> [MessageHeaderDTO] {
        let uids = try assign(messages, folder: folder, placement: placement)
        return messages.compactMap { message in uids[message.id].map { message.header(uid: $0) } }
    }

    // MARK: Bodies

    public func fetchMessage(folder: String, uid: UInt32) async throws -> MessageDetailDTO {
        let found = try await self.folder(folder)
        return try await body(folder: found, uid: uid)
    }

    public func fetchMessage(folder: String, uid: UInt32, uidvalidity: UInt32) async throws -> MessageDetailDTO {
        try await body(folder: try await checked(folder, uidvalidity), uid: uid)
    }

    private func body(folder: GraphFolder, uid: UInt32) async throws -> MessageDetailDTO {
        let raw = try await mime(folder: folder, uid: uid)
        let box = RawBox(data: raw)
        let json: String = try await Task.detached(priority: .userInitiated) {
            var error: NSError?
            let value = MobilebridgeParseReaderMIMEJSON(box.data, Int64(uid), &error)
            if let error { throw GoMailEngine.map(error) }
            return value
        }.value
        return try MailCoreSession.parsedDetail(json)
    }

    public func saveAttachment(folder: String, uid: UInt32, uidvalidity: UInt32, index: Int, to destination: URL) async throws -> AttachmentInfoDTO {
        guard index >= 0, destination.isFileURL else { throw PlatformError(code: .invalidRequest, message: "Invalid attachment request") }
        let raw = try await mime(folder: try await checked(folder, uidvalidity), uid: uid)
        // Closed while downloading (the account is being removed): nothing is written.
        guard !closed else { throw Self.closedError }
        let box = RawBox(data: raw)
        let path = destination.standardizedFileURL.path
        let json: String = try await Task.detached(priority: .userInitiated) {
            var error: NSError?
            let value = MobilebridgeSaveAttachmentFromMIME(box.data, Int64(index), path, &error)
            if let error { throw GoMailEngine.map(error) }
            return value
        }.value
        do {
            return try JSONDecoder().decode(AttachmentInfoDTO.self, from: Data(json.utf8))
        } catch {
            throw PlatformError(code: .unknown, message: "The mail bridge returned an unexpected payload")
        }
    }

    public func saveRawMessage(folder: String, uid: UInt32, uidvalidity: UInt32, to destination: URL) async throws -> Int64 {
        guard destination.isFileURL else { throw PlatformError(code: .invalidRequest, message: "Invalid message request") }
        let raw = try await mime(folder: try await checked(folder, uidvalidity), uid: uid)
        guard !closed else { throw Self.closedError }
        try MailRawFile.write(raw, to: destination)
        return Int64(raw.count)
    }

    /// The message's MIME document; the last one read is kept, since opening a message and then its attachment
    /// would otherwise download it twice.
    private func mime(folder: GraphFolder, uid: UInt32) async throws -> Data {
        guard uid > 0, let id = try graphIDs(uids: [uid], folder: folder.id)[uid] else {
            throw PlatformError(code: .invalidRequest, message: "graph: no such message in the folder")
        }
        if let lastRaw, lastRaw.id == id { return lastRaw.data }
        let data = try await call("GET", "/me/messages/\(Self.escape(id))/$value", accept: "*/*")
        guard data.count <= Self.maxResponseBytes else {
            throw PlatformError(code: .messageTooLarge, message: "graph: the message is too large")
        }
        lastRaw = (id, data)
        return data
    }

    // MARK: Changes

    public func setSeen(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        try await patch(folder, uidvalidity, uids, ["isRead": true])
    }

    public func clearSeen(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        try await patch(folder, uidvalidity, uids, ["isRead": false])
    }

    public func setFlagged(folder: String, uidvalidity: UInt32, uids: [UInt32], flagged: Bool) async throws {
        try await patch(folder, uidvalidity, uids, ["flag": ["flagStatus": flagged ? "flagged" : "notFlagged"]])
    }

    public func archiveMessage(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        try await move(folder, uidvalidity, [uid], to: "archive")
    }

    public func archiveMessages(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        try await move(folder, uidvalidity, uids, to: "archive")
    }

    public func moveToJunk(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        try await move(folder, uidvalidity, [uid], to: "junkemail")
    }

    public func deleteMessage(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        try await deleteMessages(folder: folder, uidvalidity: uidvalidity, uids: [uid])
    }

    /// To Deleted Items, never erased: a message already there is refused, as over IMAP.
    public func deleteMessages(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        let source = try await checked(folder, uidvalidity)
        guard source.role != "\\Trash" else {
            throw PlatformError(code: .invalidRequest, message: "graph: the message is already in Deleted Items")
        }
        try await move(folder, uidvalidity, uids, to: "deleteditems")
    }

    public func moveMessages(folder: String, uidvalidity: UInt32, uids: [UInt32], to destination: String) async throws {
        let target = try await self.folder(destination)
        try await move(folder, uidvalidity, uids, to: target.id)
    }

    // MARK: Folders of the person's own

    /// Names are joined with "/" here, so none may have one in it.
    static func folderName(_ name: String) throws -> Data {
        guard !name.isEmpty, name.utf8.count <= 200, !name.contains("/") else {
            throw PlatformError(code: .invalidRequest, message: "graph: the name cannot be used", reason: PlatformErrorReason.folderName)
        }
        return try JSONSerialization.data(withJSONObject: ["displayName": name])
    }

    /// Graph's own words for a name that is taken, and any other no.
    static func folderRefusal(_ error: any Error) -> any Error {
        guard let error = error as? PlatformError, [.revisionConflict, .invalidRequest, .unknown].contains(error.code) else { return error }
        let exists = error.code == .revisionConflict || error.message.contains("ErrorFolderExists")
        return PlatformError(code: .invalidRequest, message: error.message, reason: exists ? PlatformErrorReason.folderExists : PlatformErrorReason.folderRefused)
    }

    private func path(of id: String) async throws -> String {
        _ = try await listFolders()
        guard let found = folderIndex.values.first(where: { $0.id == id }) else {
            throw PlatformError(code: .resourceNotFound, message: "graph: the folder is not listed")
        }
        return found.name
    }

    public func createFolder(named: String, in parent: String?) async throws -> String {
        let body = try Self.folderName(named)
        let place: String = if let parent { "/me/mailFolders/\(Self.escape(try await folder(parent).id))/childFolders" } else { "/me/mailFolders" }
        let made: Folder
        do { made = try decode(try await call("POST", place, body: body)) } catch { throw Self.folderRefusal(error) }
        return try await path(of: made.id)
    }

    public func renameFolder(_ name: String, to named: String, in parent: String?) async throws -> [FolderRenamed] {
        let body = try Self.folderName(named)
        _ = try await listFolders()
        let source = try await folder(name), before = Dictionary(folderIndex.values.map { ($0.id, $0.name) }, uniquingKeysWith: { first, _ in first })
        guard source.role.isEmpty, parent != name, parent?.hasPrefix(name + "/") != true else {
            throw PlatformError(code: .invalidRequest, message: "graph: this folder stays where it is", reason: PlatformErrorReason.folderRefused)
        }
        let own = String(name.split(separator: "/").last ?? ""), above = name.split(separator: "/").dropLast().joined(separator: "/")
        var id = source.id
        do {
            if (parent ?? "") != above {
                let target = if let parent { try await folder(parent).id } else { "msgfolderroot" }
                let moved: Folder = try decode(try await call(
                    "POST", "/me/mailFolders/\(Self.escape(id))/move", body: JSONSerialization.data(withJSONObject: ["destinationId": target])
                ))
                id = moved.id
            }
            if own != named { _ = try await call("PATCH", "/me/mailFolders/\(Self.escape(id))", body: body) }
        } catch { throw Self.folderRefusal(error) }
        _ = try await listFolders()
        var after = Dictionary(folderIndex.values.map { ($0.id, $0.name) }, uniquingKeysWith: { first, _ in first })
        // Should the move have given it another id: it is still the same folder.
        if id != source.id { after[source.id] = after[id] }
        return FolderRenamed.changes(before, after)
    }

    /// Read and star changes, addressed through the folder (`/me/mailFolders/{folder}/messages/{id}`), so a message
    /// moved elsewhere in the meantime is not changed. One that is no longer there (404) is done with.
    private func patch(_ name: String, _ uidvalidity: UInt32, _ uids: [UInt32], _ change: [String: Any]) async throws {
        let folder = try await checked(name, uidvalidity)
        let ids = try existing(uids, folder: folder.id)
        let body = try JSONSerialization.data(withJSONObject: change)
        let answers = try await batch(ids.map { (method: "PATCH", url: Self.messagePath(folder.id, $0.value), body: body) })
        var gone: [UInt32] = []
        var failure: PlatformError?
        for (item, answer) in zip(ids, answers) {
            if answer.status == 404 { gone.append(item.key) } else if !(200..<300).contains(answer.status), failure == nil {
                failure = answer.error(refusedReason)
            }
        }
        try retire(gone, folder: folder.id)
        if let failure { throw failure }
    }

    /// Moves the messages to `destination` (a folder id or a well-known name). Each one's folder is asked first, as
    /// Godwit does: one another client already moved (to the destination or anywhere else among the mailbox's
    /// folders) or deleted is left where it is and only leaves this folder's UIDs, so a stale row never moves a
    /// message out of the folder it was filed into since. The move itself also goes through the folder it is read
    /// from (`/me/mailFolders/{folder}/messages/{id}/move`), and its 404 counts as moved out too. A parent folder this
    /// session does not know is not taken for a move elsewhere, as in `fetchBatch`. Graph moves one message per
    /// request, so unlike IMAP's MOVE a failure can leave some moved: those leave this folder's UIDs at once, and the
    /// next sync takes them out of the list.
    private func move(_ name: String, _ uidvalidity: UInt32, _ uids: [UInt32], to destination: String) async throws {
        let folder = try await checked(name, uidvalidity)
        let ids = try existing(uids, folder: folder.id)
        let known = Set(folderIndex.values.map(\.id))
        let places = try await batch(ids.map { (method: "GET", url: "/me/messages/\(Self.escape($0.value))?$select=id,parentFolderId", body: nil) })
        var moved: [UInt32] = []
        var here: [(key: UInt32, value: String)] = []
        var failure: PlatformError?
        for (item, answer) in zip(ids, places) {
            switch answer.status {
            case 200:
                if let parent = answer.body?["parentFolderId"] as? String, parent != folder.id, known.contains(parent) {
                    moved.append(item.key)
                } else {
                    here.append(item)
                }
            case 404: moved.append(item.key)
            default: if failure == nil { failure = answer.error(refusedReason) }
            }
        }
        if !here.isEmpty {
            let body = try JSONSerialization.data(withJSONObject: ["destinationId": destination])
            let answers = try await batch(here.map { (method: "POST", url: Self.messagePath(folder.id, $0.value) + "/move", body: body) })
            for (item, answer) in zip(here, answers) {
                if (200..<300).contains(answer.status) || answer.status == 404 { moved.append(item.key) } else if failure == nil {
                    failure = answer.error(refusedReason)
                }
            }
        }
        try retire(moved, folder: folder.id)
        lastRaw = nil
        if let failure { throw failure }
    }

    nonisolated static func messagePath(_ folder: String, _ id: String) -> String {
        "/me/mailFolders/\(escape(folder))/messages/\(escape(id))"
    }

    /// The Graph ids of these UIDs. UIDs whose message already left the folder are skipped, as IMAP skips a UID that
    /// is gone; none left at all is an error.
    private func existing(_ uids: [UInt32], folder: String) throws -> [(key: UInt32, value: String)] {
        let ids = try graphIDs(uids: uids, folder: folder)
        guard !uids.isEmpty, !ids.isEmpty else {
            throw PlatformError(code: .invalidRequest, message: "graph: no such message in the folder")
        }
        return ids.sorted { $0.key < $1.key }
    }

    // MARK: No IDLE

    private struct DeltaPage: Decodable {
        struct Item: Decodable { let id: String? }
        let value: [Item]
        let nextLink: String?
        let deltaLink: String?
        enum CodingKeys: String, CodingKey {
            case value
            case nextLink = "@odata.nextLink"
            case deltaLink = "@odata.deltaLink"
        }
    }

    /// One delta round on the folder: true when Graph reports any message added, changed (read, flagged) or removed
    /// since the last round. The first round only starts the chain (from a few minutes ago, so it is one short page)
    /// and says nil, as does any failure, after which the chain starts again: the caller then reads the folder's state
    /// as it did before delta. A replayed change only costs one sync more.
    public func changedSinceLastCheck(folder name: String) async -> Bool? {
        guard !closed, let folder = try? await folder(name) else { return nil }
        let start = deltaLinks[folder.id]
        var next = start ?? "/me/mailFolders/\(Self.escape(folder.id))/messages/delta?$select=id&$filter="
            + Self.escapeQuery("receivedDateTime ge \(Self.isoDate(Int64((now().timeIntervalSince1970 - Self.deltaMargin) * 1000)))")
        var changed = false
        deltaLinks[folder.id] = nil
        do {
            for _ in 0..<Self.deltaPages {
                let page: DeltaPage = try decode(try await call("GET", next))
                changed = changed || !page.value.isEmpty
                if let link = page.deltaLink {
                    deltaLinks[folder.id] = link
                    return start == nil ? nil : changed
                }
                guard let more = page.nextLink else { return nil }
                next = more
            }
            // More changed than a few pages hold: plainly changed; the next check starts a new chain.
            return start == nil ? nil : true
        } catch {
            return nil
        }
    }

    public func startIdle(folder: String) async throws {
        throw PlatformError(code: .capabilityNotAllowed, message: "graph: no IDLE; checked every \(pollSeconds ?? 60) seconds")
    }

    public func waitForIdleUpdate(timeoutSeconds: Int) async throws -> Bool {
        throw PlatformError(code: .capabilityNotAllowed, message: "graph: no IDLE")
    }

    public func stopIdle() async throws {}

    /// Ends the session: requests under way are cancelled, and every call after fails.
    public func disconnect() async throws {
        closed = true
        lastRaw = nil
        for task in inflight.values { task.cancel() }
        inflight.removeAll()
    }

    static let closedError = PlatformError(code: .capacityUnavailable, message: "graph: the session was closed")

    // MARK: UIDs

    /// Where messages not seen in the folder before get their UIDs.
    enum Placement {
        /// The newest page(s), newest first: new mail above, older mail coming into view at its old end below.
        case window
        /// A page further back: below.
        case older
        /// Search, starred, a fetch by UID: above when newer than the newest mail seen, else below. All of it below in a folder whose
        /// newest page was never read: that is still to come, and stands above.
        case found
    }

    struct Counters: Equatable {
        var top: Int64
        var bottom: Int64
        var newestMs: Int64
        /// Whether the newest page was ever read. A search alone leaves the newest mail unknown.
        var isRead: Bool { newestMs > 0 }
    }

    private func counters(_ folder: String) throws -> Counters? {
        guard let row = try db.query(sql: """
            SELECT top_uid, bottom_uid, newest_ms FROM graph_folders WHERE account_id = ? AND folder = ?;
            """, bindings: [accountID, folder]).first,
              let top = row["top_uid"] as? Int64, let bottom = row["bottom_uid"] as? Int64 else { return nil }
        return Counters(top: top, bottom: bottom, newestMs: row["newest_ms"] as? Int64 ?? 0)
    }

    /// The UIDs of these messages, giving the ones not seen in the folder before a UID of their own (`Placement`).
    /// One transaction, so two sessions of the account never hand out one UID twice; the folder's counters only ever
    /// grow apart, so no UID is handed out twice ever.
    func assign(_ messages: [GraphMessage], folder: String, placement: Placement) throws -> [String: UInt32] {
        guard !messages.isEmpty else { return [:] }
        return try db.transaction {
            var uids = try mapped(ids: messages.map(\.id), folder: folder)
            var unknown: [GraphMessage] = []
            var ids = Set<String>()
            for message in messages where uids[message.id] == nil && ids.insert(message.id).inserted { unknown.append(message) }
            let current = try counters(folder)
            var newest = current?.newestMs ?? 0
            // Also when a search found all of it before: the folder counts as read now, and mail filed into it later is not taken for new.
            if placement == .window { newest = messages.map(\.receivedMs).reduce(newest, max) }
            guard !unknown.isEmpty || newest != current?.newestMs else { return uids }
            let below: Set<String>
            switch placement {
            case .window:
                below = Self.olderTail(messages, known: Set(uids.keys), newestMs: current?.newestMs, readBackMs: try dates(folder).readBackMs())
            case .older: below = ids
            case .found:
                let newest = current.flatMap { $0.isRead ? $0.newestMs : nil }
                below = Set(unknown.filter { message in newest.map { message.receivedMs <= $0 } ?? true }.map(\.id))
            }
            var top = current?.top ?? Self.firstUID - 1
            var bottom = current?.bottom ?? Self.firstUID
            for message in unknown.filter({ !below.contains($0.id) }).sorted(by: { $0.receivedMs < $1.receivedMs }) {
                top += 1
                guard top < Int64(UInt32.max) else { throw PlatformError(code: .unknown, message: "graph: the folder ran out of UIDs") }
                try put(message, uid: top, folder: folder)
                uids[message.id] = UInt32(top)
                newest = max(newest, message.receivedMs)
            }
            for message in unknown.filter({ below.contains($0.id) }).sorted(by: { $0.receivedMs > $1.receivedMs }) {
                bottom -= 1
                guard bottom > 0 else { throw PlatformError(code: .unknown, message: "graph: the folder ran out of UIDs") }
                try put(message, uid: bottom, folder: folder)
                uids[message.id] = UInt32(bottom)
            }
            try db.executeStatement(sql: """
                INSERT INTO graph_folders (account_id, folder, top_uid, bottom_uid, newest_ms) VALUES (?, ?, ?, ?, ?)
                ON CONFLICT(account_id, folder) DO UPDATE SET top_uid = excluded.top_uid, bottom_uid = excluded.bottom_uid,
                    newest_ms = excluded.newest_ms;
                """, bindings: [accountID, folder, top, bottom, newest])
            return uids
        }
    }

    /// Records a message's UID; one that left the folder and is back gets the new UID.
    private func put(_ message: GraphMessage, uid: Int64, folder: String) throws {
        try db.executeStatement(sql: """
            INSERT INTO graph_messages (account_id, folder, uid, graph_id, received_ms, gone) VALUES (?, ?, ?, ?, ?, 0)
            ON CONFLICT(account_id, folder, graph_id) DO UPDATE SET uid = excluded.uid, received_ms = excluded.received_ms, gone = 0;
            """, bindings: [accountID, folder, uid, message.id, message.receivedMs])
    }

    private func mapped(ids: [String], folder: String) throws -> [String: UInt32] {
        var result: [String: UInt32] = [:]
        for start in stride(from: 0, to: ids.count, by: 400) {
            let chunk = Array(ids[start..<min(start + 400, ids.count)])
            let marks = Array(repeating: "?", count: chunk.count).joined(separator: ",")
            for row in try db.query(sql: """
                SELECT graph_id, uid FROM graph_messages WHERE account_id = ? AND folder = ? AND gone = 0 AND graph_id IN (\(marks));
                """, bindings: [accountID, folder] + chunk) {
                if let id = row["graph_id"] as? String, let uid = (row["uid"] as? Int64).flatMap({ UInt32(exactly: $0) }) { result[id] = uid }
            }
        }
        return result
    }

    private func graphIDs(uids: [UInt32], folder: String) throws -> [UInt32: String] {
        var result: [UInt32: String] = [:]
        let unique = Array(Set(uids))
        for start in stride(from: 0, to: unique.count, by: 400) {
            let chunk = unique[start..<min(start + 400, unique.count)].map { Int64($0) }
            let marks = Array(repeating: "?", count: chunk.count).joined(separator: ",")
            for row in try db.query(sql: """
                SELECT graph_id, uid FROM graph_messages WHERE account_id = ? AND folder = ? AND gone = 0 AND uid IN (\(marks));
                """, bindings: [accountID, folder] + chunk) {
                if let id = row["graph_id"] as? String, let uid = (row["uid"] as? Int64).flatMap({ UInt32(exactly: $0) }) { result[uid] = id }
            }
        }
        return result
    }

    /// Marks UIDs whose message left the folder. The row stays: its UID is never given again, and its time still
    /// anchors the page before it.
    private func retire(_ uids: [UInt32], folder: String) throws {
        guard !uids.isEmpty else { return }
        try db.transaction {
            for uid in uids {
                try db.executeStatement(sql: "UPDATE graph_messages SET gone = 1 WHERE account_id = ? AND folder = ? AND uid = ?;",
                                        bindings: [accountID, folder, Int64(uid)])
            }
        }
    }

    // MARK: HTTP

    struct Page<Value: Decodable>: Decodable {
        let value: [Value]
        let nextLink: String?
        enum CodingKeys: String, CodingKey {
            case value
            case nextLink = "@odata.nextLink"
        }
    }

    struct Answer {
        let status: Int
        let body: [String: Any]?
        var retryAfter: Int? = nil

        func error(_ refusedReason: String?) -> PlatformError {
            GraphMailSession.statusError(status, code: (body?["error"] as? [String: Any])?["code"] as? String,
                                         refusedReason: refusedReason, retryAfter: retryAfter)
        }
    }

    /// One Graph request. A refused token is renewed once (`renew` asks for a fresh one from the start); throttling
    /// (429, 503) is waited out twice when Graph asks for a short wait, once for a second when it names none. `path` is
    /// under /v1.0, or a nextLink Graph returned.
    private func call(_ method: String, _ path: String, body: Data? = nil, accept: String = "application/json",
                      renew: Bool = false) async throws -> Data {
        guard let url = Self.url(path) else { throw PlatformError(code: .invalidRequest, message: "graph: bad request path") }
        var renewNext = renew
        var renewed = renew
        var throttled = 0
        while true {
            guard !closed else { throw Self.closedError }
            let access = try await token(renewNext)
            renewNext = false
            var request = URLRequest(url: url)
            request.httpMethod = method
            request.timeoutInterval = 30
            request.setValue("Bearer \(access)", forHTTPHeaderField: "Authorization")
            request.setValue(accept, forHTTPHeaderField: "Accept")
            request.setValue(#"IdType="ImmutableId""#, forHTTPHeaderField: "Prefer")
            if let body {
                request.httpBody = body
                request.setValue("application/json", forHTTPHeaderField: "Content-Type")
            }
            let (data, response) = try await send(request)
            if response.statusCode == 401, !renewed {
                renewed = true
                renewNext = true
                continue
            }
            let wait = Self.retryAfter(response.value(forHTTPHeaderField: "Retry-After"))
            if [429, 503].contains(response.statusCode), throttled < (wait == nil ? 1 : 2), (wait ?? 1) <= 5 {
                throttled += 1
                try await Task.sleep(for: .seconds(wait ?? 1))
                continue
            }
            guard (200..<300).contains(response.statusCode) else {
                let object = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any]
                throw Self.statusError(response.statusCode, code: (object?["error"] as? [String: Any])?["code"] as? String,
                                       refusedReason: refusedReason, retryAfter: wait)
            }
            return data
        }
    }

    /// Sends one request as a task the session can cancel when it is closed.
    private func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        let http = self.http
        let task = Task { try await http.send(request) }
        let key = UUID()
        inflight[key] = task
        defer { inflight[key] = nil }
        do {
            let result = try await withTaskCancellationHandler { try await task.value } onCancel: { task.cancel() }
            guard !closed else { throw Self.closedError }
            return result
        } catch {
            if closed { throw Self.closedError }
            if let error = error as? URLError {
                if error.code == .cancelled { throw CancellationError() }
                throw PlatformError(code: .capacityUnavailable, message: "network: graph \(error.code.rawValue)")
            }
            throw error
        }
    }

    typealias BatchRequest = (method: String, url: String, body: Data?)

    /// Graph's JSON batching, `batchLimit` requests at a time; the answers in the order of `requests`. Each answer
    /// stands for itself: one refused for its token is sent again with a fresh token (once), one throttled (429, 503,
    /// 504) after the wait Graph asks for (twice, at most 10 seconds); the others keep their answers.
    private func batch(_ requests: [BatchRequest]) async throws -> [Answer] {
        var answers: [Answer] = []
        for start in stride(from: 0, to: requests.count, by: Self.batchLimit) {
            let chunk = Array(requests[start..<min(start + Self.batchLimit, requests.count)])
            var results = [Answer?](repeating: nil, count: chunk.count)
            var pending = Array(chunk.indices)
            var renew = false
            var renewed = false
            for round in 0..<3 where !pending.isEmpty {
                let got = try await sendBatch(pending.map { chunk[$0] }, renew: renew)
                renew = false
                var again: [Int] = []
                var wait = 0
                for (index, answer) in zip(pending, got) {
                    results[index] = answer
                    guard round < 2 else { continue }
                    if answer.status == 401, !renewed {
                        renew = true
                        again.append(index)
                    } else if [429, 503, 504].contains(answer.status) {
                        again.append(index)
                        wait = max(wait, answer.retryAfter ?? 1)
                    }
                }
                if renew { renewed = true }
                pending = again
                if !again.isEmpty, wait > 0 { try await Task.sleep(for: .seconds(min(wait, 10))) }
            }
            answers += results.map { $0 ?? Answer(status: 0, body: nil) }
        }
        return answers
    }

    private func sendBatch(_ chunk: [BatchRequest], renew: Bool) async throws -> [Answer] {
        var items: [[String: Any]] = []
        for (offset, request) in chunk.enumerated() {
            var item: [String: Any] = ["id": String(offset), "method": request.method, "url": request.url,
                                       "headers": ["Prefer": #"IdType="ImmutableId""#]]
            if let body = request.body, let object = try? JSONSerialization.jsonObject(with: body) {
                item["body"] = object
                item["headers"] = ["Prefer": #"IdType="ImmutableId""#, "Content-Type": "application/json"]
            }
            items.append(item)
        }
        let data = try await call("POST", "/$batch", body: try JSONSerialization.data(withJSONObject: ["requests": items]), renew: renew)
        guard let object = try JSONSerialization.jsonObject(with: data) as? [String: Any],
              let responses = object["responses"] as? [[String: Any]] else {
            throw PlatformError(code: .unknown, message: "graph: unexpected batch payload")
        }
        var byID: [String: Answer] = [:]
        for response in responses {
            guard let id = response["id"] as? String else { continue }
            let headers = response["headers"] as? [String: Any] ?? [:]
            let retry = headers.first { $0.key.caseInsensitiveCompare("Retry-After") == .orderedSame }?.value
            byID[id] = Answer(status: response["status"] as? Int ?? 0, body: response["body"] as? [String: Any],
                              retryAfter: Self.retryAfter(retry.map { "\($0)" }))
        }
        return try chunk.indices.map { offset in
            guard let answer = byID[String(offset)] else {
                throw PlatformError(code: .unknown, message: "graph: a batch answer is missing")
            }
            return answer
        }
    }

    /// Only Graph's own host gets the token: a nextLink elsewhere is refused.
    nonisolated static func url(_ path: String) -> URL? {
        let full = path.hasPrefix("https://") ? path : baseURL + path
        guard let url = URL(string: full), url.scheme == "https", url.host == "graph.microsoft.com" else { return nil }
        return url
    }

    /// A Retry-After header's seconds, when it gives a number (0 to a day).
    nonisolated static func retryAfter(_ value: String?) -> Int? {
        guard let value, let seconds = Int(value.trimmingCharacters(in: .whitespaces)), (0...86_400).contains(seconds) else { return nil }
        return seconds
    }

    /// The wait a Graph error asked for (`retry_after=` in its message), for the monitor's backoff.
    public nonisolated static func retryAfter(of error: any Error) -> Int? {
        guard let error = error as? PlatformError, error.message.hasPrefix("graph:"),
              let field = error.message.split(separator: " ").first(where: { $0.hasPrefix("retry_after=") }) else { return nil }
        return Int(field.dropFirst("retry_after=".count))
    }

    nonisolated static func statusError(_ status: Int, code: String?, refusedReason: String?, retryAfter: Int? = nil) -> PlatformError {
        let message = "graph: status=\(status)" + (stableCode(code).map { " code=\($0)" } ?? "") + (retryAfter.map { " retry_after=\($0)" } ?? "")
        switch status {
        case 401, 403: return PlatformError(code: .authenticationRequired, message: message, reason: refusedReason)
        case 404: return PlatformError(code: .resourceNotFound, message: message)
        case 413: return PlatformError(code: .messageTooLarge, message: message)
        case 429: return PlatformError(code: .rateLimited, message: message)
        case 500...599: return PlatformError(code: .capacityUnavailable, message: message)
        default: return PlatformError(code: .unknown, message: message)
        }
    }

    /// Graph's error codes are words (`ErrorItemNotFound`); anything else is not kept.
    nonisolated static func stableCode(_ code: String?) -> String? {
        guard let code else { return nil }
        let allowed = CharacterSet.alphanumerics.union(CharacterSet(charactersIn: "_."))
        guard !code.isEmpty, code.count <= 60, code.unicodeScalars.allSatisfy({ $0.isASCII && allowed.contains($0) }) else { return nil }
        return code
    }

    /// A Graph id as one path segment (ids carry `+`, `/`, `=`, `-`, `_`).
    nonisolated static func escape(_ id: String) -> String {
        id.addingPercentEncoding(withAllowedCharacters: .alphanumerics.union(CharacterSet(charactersIn: "-_.~"))) ?? id
    }

    nonisolated static func escapeQuery(_ value: String) -> String {
        value.addingPercentEncoding(withAllowedCharacters: .alphanumerics.union(CharacterSet(charactersIn: "-_.~'/"))) ?? value
    }

    nonisolated static func isoDate(_ ms: Int64) -> String {
        Date(timeIntervalSince1970: Double(ms) / 1000).formatted(.iso8601)
    }

    private func decode<T: Decodable>(_ data: Data) throws -> T {
        do {
            return try JSONDecoder().decode(T.self, from: data)
        } catch {
            throw PlatformError(code: .unknown, message: "graph: unexpected payload")
        }
    }

    nonisolated static func decodeObject<T: Decodable>(_ type: T.Type, _ object: [String: Any]) throws -> T {
        try JSONDecoder().decode(type, from: try JSONSerialization.data(withJSONObject: object))
    }
}

private struct RawBox: @unchecked Sendable { let data: Data }

/// The fields of a Graph message the list needs (`GraphMailSession.select`).
struct GraphMessage: Decodable, Sendable {
    struct Recipient: Decodable, Sendable {
        struct Address: Decodable, Sendable { let name: String?; let address: String? }
        let emailAddress: Address?
    }
    struct Flag: Decodable, Sendable { let flagStatus: String? }

    let id: String
    var parentFolderId: String? = nil
    var internetMessageId: String? = nil
    var subject: String? = nil
    var from: Recipient? = nil
    var replyTo: [Recipient]? = nil
    var toRecipients: [Recipient]? = nil
    var ccRecipients: [Recipient]? = nil
    var receivedDateTime: String? = nil
    var isRead: Bool? = nil
    var isDraft: Bool? = nil
    var flag: Flag? = nil
    var hasAttachments: Bool? = nil

    var receivedMs: Int64 {
        guard let text = receivedDateTime else { return 0 }
        let date = (try? Date(text, strategy: .iso8601))
            ?? (try? Date(text, strategy: Date.ISO8601FormatStyle(includingFractionalSeconds: true)))
        return date.map { Int64($0.timeIntervalSince1970 * 1000) } ?? 0
    }

    /// As the bridge gives an IMAP header. Graph's list has no In-Reply-To or List-Id, so nothing is called bulk
    /// here (the Focused Inbox's "Other" is about relevance, not mailing lists); reading the body fills in the reply.
    func header(uid: UInt32) -> MessageHeaderDTO {
        MessageHeaderDTO(
            uid: uid,
            messageId: internetMessageId.flatMap { $0.isEmpty ? nil : $0 },
            from: Self.display(from),
            subject: subject ?? "",
            dateMs: receivedMs,
            flags: (isRead == true ? ["\\Seen"] : []) + (flag?.flagStatus?.lowercased() == "flagged" ? ["\\Flagged"] : [])
                + (isDraft == true ? ["\\Draft"] : []),
            sizeBytes: 0,
            hasAttachments: hasAttachments == true,
            to: (toRecipients ?? []).compactMap { $0.emailAddress?.address?.lowercased() },
            cc: (ccRecipients ?? []).compactMap { $0.emailAddress?.address?.lowercased() },
            isBulk: false,
            replyTo: answers
        )
    }

    /// Graph gives an address here for every mail that has the line, the sender's own as well.
    private var answers: [String] {
        let addresses = (replyTo ?? []).compactMap { $0.emailAddress?.address?.lowercased() }.filter { !$0.isEmpty }
        return addresses == [from?.emailAddress?.address?.lowercased() ?? ""] ? [] : addresses
    }

    /// `Name <address>`, quoted where the name has specials, as the bridge's `addressList` writes it.
    static func display(_ recipient: Recipient?) -> String {
        let address = recipient?.emailAddress?.address ?? ""
        let name = (recipient?.emailAddress?.name ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        guard !name.isEmpty, name.caseInsensitiveCompare(address) != .orderedSame else { return address }
        guard !address.isEmpty else { return name }
        if name.contains(where: { #"!"(),:;<>@[\]"#.contains($0) }) {
            let escaped = name.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"")
            return "\"\(escaped)\" <\(address)>"
        }
        return "\(name) <\(address)>"
    }
}
