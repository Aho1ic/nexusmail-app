import Foundation
import MailCore
import NexusCore
import NexusPersistence

/// A mailbox on an on-premises Exchange server (2016 and later) read over Exchange Web Services, after Godwit's EWS
/// backend (ADR 0037). Experimental: Exchange Online is turning EWS off, and its mailboxes are read over Graph.
///
/// It speaks the app's IMAP-shaped session as `GraphMailSession` does, and keeps its UIDs the same way:
/// `ews_messages` gives each item seen in a folder a UID of its own, `ews_folders` the folder's highest and lowest UID
/// ever given, so a UID never names a second message. New mail gets UIDs above the highest, oldest first; older
/// mail coming into view below the lowest. An EWS item id names an item where it is ("location only" in Godwit's
/// terms): a move gives it a new id, so a moved message's row is retired and the message arrives anew where it went.
/// A folder's UIDVALIDITY is a hash of its EWS id. Bodies are the item's MIME (`IncludeMimeContent`), parsed by the
/// same Go code as IMAP's.
///
/// There is no IDLE: the foreground monitor checks every `pollSeconds`, each time with the folder's counts and its
/// newest item (`changedSinceLastCheck`). Streaming notifications are not used.
public actor EWSMailSession: MailEngineSession {
    public static let receiving = "ews"
    /// The UID the first message seen in a folder gets: room for a billion older below and three billion newer above.
    static let firstUID: Int64 = 1_000_000_000
    /// How much new mail one sync catches up with when more came than a page.
    static let catchUpLimit = 1000
    /// How many messages a page further back may read past ones already here before it stops.
    static let scanLimit = 2000
    /// How many of the newest messages are gone through for mail that is missing here.
    static let missingScanLimit = 5000
    /// The most items one FindItem page asks for.
    static let pageLimit = 250
    /// The most ids one GetItem, UpdateItem or MoveItem names.
    static let batchLimit = 50
    /// The largest MIME document read, as the bridge's own limit on a message (`maxFetchBytes`).
    public static let maxMessageBytes = 48 << 20

    /// The properties a list row needs (FindItem and GetItem alike).
    static let itemProperties = [
        "item:Subject", "item:DateTimeReceived", "item:HasAttachments", "item:Size", "item:ItemClass", "item:Flag",
        "item:ParentFolderId", "item:IsDraft", "message:From", "message:IsRead", "message:InternetMessageId",
    ]

    public nonisolated let pollSeconds: Int? = 30
    public nonisolated let loginSummary = "ews"

    private let db: SQLiteDatabase
    private let accountID: String
    private let url: URL
    private let address: String
    private let credential: EWSCredential
    private let http: any EWSHTTP
    private var folderIndex: [String: EWSFolder] = [:]
    private var lastRaw: (id: String, data: Data)?
    /// What the last check saw of each folder: its counts and newest item.
    private var fingerprints: [String: String] = [:]
    private var closed = false
    private var inflight: [UUID: Task<(Data, HTTPURLResponse), Error>] = [:]

    public init(db: SQLiteDatabase, accountID: String, url: URL, address: String, credential: EWSCredential, http: any EWSHTTP) {
        self.db = db
        self.accountID = accountID
        self.url = url
        self.address = address
        self.credential = credential
        self.http = http
    }

    // MARK: Folders

    struct EWSFolder: Sendable, Hashable {
        let id: String
        let name: String
        let role: String
    }

    /// The standard folders, by their distinguished names. The outbox is asked for only to be left out.
    private static let roles: [(distinguished: String, role: String)] = [
        ("inbox", "inbox"), ("sentitems", "\\Sent"), ("drafts", "\\Drafts"), ("deleteditems", "\\Trash"),
        ("junkemail", "\\Junk"),
    ]

    /// Every mail folder, by its path under the mailbox's root. Calendars, contacts, tasks and search folders are
    /// left out, and so is the outbox. Only the inbox has to be there.
    public func listFolders() async throws -> [FolderDTO] {
        let standard = ["msgfolderroot", "outbox"] + Self.roles.map(\.distinguished)
        let answer = try await call(Self.getFolders(standard.map { .distinguished($0) }, properties: []))
        var roleByID: [String: String] = [:]
        var root: String?
        var outbox: String?
        for (name, message) in zip(standard, answer.messages) where message.succeeded {
            guard let id = message.node.find("FolderId")?.attributes["Id"] else { continue }
            switch name {
            case "msgfolderroot": root = id
            case "outbox": outbox = id
            default: roleByID[id] = Self.roles.first { $0.distinguished == name }?.role
            }
        }
        guard let root, roleByID.values.contains("inbox") else {
            throw PlatformError(code: .resourceNotFound, message: "ews: the mailbox has no inbox")
        }
        // The Archive folder is asked for apart: an older server that does not know the name refuses the whole request.
        if let archive = try? await call(Self.getFolders([.distinguished("archive")], properties: [])).messages.first,
           archive.succeeded, let id = archive.node.find("FolderId")?.attributes["Id"] {
            roleByID[id] = "\\Archive"
        }
        var raw: [(id: String, parent: String?, name: String)] = []
        var offset = 0
        var partial = true
        // Folders of other kinds count too: a server that goes on naming them ends somewhere.
        while raw.count < 1000, offset < 10_000 {
            let page = try await call(Self.findFolders(under: root, offset: offset))
            guard let message = page.messages.first else { throw EWSError.unreadable }
            if let error = message.error { throw error }
            let rootFolder = message.node.child("RootFolder")
            let found = rootFolder?.child("Folders")?.children ?? []
            for folder in found where folder.name == "Folder" {
                let kind = folder.value("FolderClass") ?? ""
                guard kind.isEmpty || kind.hasPrefix("IPF.Note"), let id = folder.child("FolderId")?.attributes["Id"], id != outbox else { continue }
                raw.append((id, folder.child("ParentFolderId")?.attributes["Id"], folder.value("DisplayName") ?? id))
            }
            offset += found.count
            if found.isEmpty || rootFolder?.attributes["IncludesLastItemInRange"] != "false" {
                partial = false
                break
            }
        }
        let byID = Dictionary(raw.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        func path(_ folder: (id: String, parent: String?, name: String)) -> String {
            var parts: [String] = []
            var current: (id: String, parent: String?, name: String)? = folder
            var depth = 0
            while let node = current, depth < 20 {
                parts.insert(roleByID[node.id] == "inbox" ? "INBOX" : node.name, at: 0)
                current = node.parent.flatMap { $0 == root ? nil : byID[$0] }
                depth += 1
            }
            return parts.joined(separator: "/")
        }
        var index: [String: EWSFolder] = [:]
        var folders: [FolderDTO] = []
        for folder in raw.sorted(by: { (roleByID[$0.id] == "inbox" ? 0 : 1) < (roleByID[$1.id] == "inbox" ? 0 : 1) }) {
            let name = path(folder)
            let role = roleByID[folder.id] ?? ""
            guard index[name] == nil else { continue }
            index[name] = EWSFolder(id: folder.id, name: name, role: role)
            let mark = role == "inbox" && partial ? [FolderDTO.partialList] : []
            folders.append(FolderDTO(name: name, delimiter: "/", attributes: role.hasPrefix("\\") ? [role] : mark))
        }
        guard index["INBOX"] != nil else {
            throw PlatformError(code: .resourceNotFound, message: "ews: the mailbox has no inbox")
        }
        folderIndex = index
        return folders
    }

    private func folder(_ name: String) async throws -> EWSFolder {
        if folderIndex.isEmpty { _ = try await listFolders() }
        if let found = folderIndex[name] ?? (name.caseInsensitiveCompare("INBOX") == .orderedSame ? folderIndex["INBOX"] : nil) {
            return found
        }
        _ = try await listFolders()
        guard let found = folderIndex[name] else {
            throw PlatformError(code: .resourceNotFound, message: "ews: the mailbox has no such folder")
        }
        return found
    }

    /// A folder's UIDVALIDITY: FNV-1a of its EWS id, never 0.
    public nonisolated static func uidValidity(_ folderID: String) -> UInt32 {
        GraphMailSession.uidValidity(folderID)
    }

    private func checked(_ name: String, _ uidvalidity: UInt32) async throws -> EWSFolder {
        let folder = try await folder(name)
        guard Self.uidValidity(folder.id) == uidvalidity else {
            throw PlatformError(code: .revisionConflict, message: "ews: the folder changed")
        }
        return folder
    }

    public func selectFolder(name: String) async throws -> (uidvalidity: UInt32, uidnext: UInt32) {
        let state = try await folderState(name: name)
        return (state.uidvalidity, state.uidnext)
    }

    /// Without a look at its mail.
    public func uidValidity(folder name: String) async throws -> UInt32 { Self.uidValidity(try await folder(name).id) }

    /// The folder's count and its UIDNEXT, as `GraphMailSession.folderState` gives them: the highest UID plus one for
    /// each new message in the newest page(s). Nothing is assigned here.
    public func folderState(name: String) async throws -> FolderStateDTO {
        let folder = try await folder(name)
        let counts = try await folderCounts(folder.id)
        let window = try await newestWindow(folder, top: 50)
        let known = try mapped(ids: window.map(\.id), folder: folder.id)
        let current = try counters(folder.id)
        let below = Self.olderTail(window, known: Set(known.keys), newestMs: current?.newestMs, readBackMs: try dates(folder.id).readBackMs())
        let fresh = Set(window.map(\.id)).subtracting(known.keys).subtracting(below).count
        let next = (current?.top ?? Self.firstUID - 1) + 1 + Int64(fresh)
        return FolderStateDTO(uidvalidity: Self.uidValidity(folder.id), uidnext: UInt32(clamping: next), messages: counts.total.map { UInt32(clamping: $0) })
    }

    private func folderCounts(_ id: String) async throws -> (total: Int?, unread: Int?) {
        let answer = try await call(Self.getFolders([.id(id)], properties: ["folder:TotalCount", "folder:UnreadCount"]))
        guard let message = answer.messages.first else { throw EWSError.unreadable }
        if let error = message.error { throw error }
        let folder = message.node.child("Folders")?.children.first
        return (folder?.value("TotalCount").flatMap { Int($0) }, folder?.value("UnreadCount").flatMap { Int($0) })
    }

    // MARK: Headers

    public func latestHeaders(folder name: String, limit: Int) async throws -> [MessageHeaderDTO] {
        guard limit > 0 else { return [] }
        let folder = try await folder(name)
        let window = try await newestWindow(folder, top: min(limit, Self.pageLimit))
        return try headers(window, folder: folder.id, placement: .window)
    }

    /// The newest page, then the next while the whole page is new mail; a folder never read before gets its first
    /// page only (`GraphMailSession.newestWindow`).
    private func newestWindow(_ folder: EWSFolder, top: Int) async throws -> [EWSItem] {
        let current = try counters(folder.id)
        var window: [EWSItem] = []
        var offset = 0
        while true {
            let page = try await findItems(in: folder.id, offset: offset, max: top)
            window += page.items
            offset += page.items.count
            guard let current, current.isRead, window.count < Self.catchUpLimit, !page.items.isEmpty, !page.last else { break }
            let known = try mapped(ids: page.items.map(\.id), folder: folder.id)
            guard page.items.allSatisfy({ known[$0.id] == nil && $0.receivedMs >= current.newestMs }) else { break }
        }
        return window
    }

    /// The older mail that came into view at the end of a window, past what a search found there (`GraphMailSession.olderTail`).
    nonisolated static func olderTail(_ window: [EWSItem], known: Set<String>, newestMs: Int64?, readBackMs: Int64? = nil) -> Set<String> {
        guard let newestMs else { return [] }
        var tail = Set<String>()
        for item in window.reversed() {
            if known.contains(item.id) {
                guard let readBackMs, item.receivedMs < readBackMs else { break }
                continue
            }
            guard item.receivedMs < newestMs else { break }
            tail.insert(item.id)
        }
        return tail
    }

    /// The page before `uid`: messages received no later than it (to the whole second), leaving out those already
    /// here at or above it, until `limit` are found or the folder ends.
    public func headers(folder name: String, uidvalidity: UInt32, before uid: UInt32, limit: Int) async throws -> [MessageHeaderDTO] {
        guard limit > 0 else { return [] }
        let folder = try await checked(name, uidvalidity)
        guard let received = try dates(folder.id).date(of: Int64(uid)) else { return [] }
        let ceiling = (received + 999) / 1000 * 1000
        let restriction = """
            <m:Restriction><t:IsLessThanOrEqualTo>\(EWSSOAP.field("item:DateTimeReceived"))\
            <t:FieldURIOrConstant><t:Constant Value="\(EWSSOAP.date(ceiling))"/></t:FieldURIOrConstant>\
            </t:IsLessThanOrEqualTo></m:Restriction>
            """
        var picked: [EWSItem] = []
        var offset = 0
        while true {
            let page = try await findItems(in: folder.id, offset: offset, max: min(limit + 20, Self.pageLimit), restriction: restriction)
            offset += page.items.count
            let known = try mapped(ids: page.items.map(\.id), folder: folder.id)
            picked += page.items.filter { known[$0.id].map { $0 < uid } ?? true }
            guard picked.count < limit, offset < Self.scanLimit, !page.items.isEmpty, !page.last else { break }
        }
        return Array(try headers(picked, folder: folder.id, placement: .older).filter { $0.uid < uid }.prefix(limit))
    }

    /// Mail moved in from another folder keeps its date, so it stands in the middle of the folder (`GraphMailSession`).
    public func missingHeaders(folder name: String, uidvalidity: UInt32, sinceMs: Int64, cached: Set<UInt32>) async throws -> [MessageHeaderDTO]? {
        let folder = try await checked(name, uidvalidity)
        let restriction = """
            <m:Restriction><t:IsGreaterThanOrEqualTo>\(EWSSOAP.field("item:DateTimeReceived"))\
            <t:FieldURIOrConstant><t:Constant Value="\(EWSSOAP.date(sinceMs / 1000 * 1000))"/></t:FieldURIOrConstant>\
            </t:IsGreaterThanOrEqualTo></m:Restriction>
            """
        var missing: [EWSItem] = []
        var offset = 0
        while offset < Self.missingScanLimit {
            let page = try await findItems(in: folder.id, offset: offset, max: Self.pageLimit, restriction: restriction)
            offset += page.items.count
            let known = try mapped(ids: page.items.map(\.id), folder: folder.id)
            missing += page.items.filter { known[$0.id].map { !cached.contains($0) } ?? true }
            guard !page.items.isEmpty, !page.last else { break }
        }
        return try headers(missing, folder: folder.id, placement: .found)
    }

    private func dates(_ folder: String) -> ReceivedDates { ReceivedDates(table: .exchange, folder: folder, accountID: accountID, db: db) }

    /// Exchange's own search (AQS, `QueryString`), newest first: the words, and `participants:` for a person. The way it writes days
    /// differs from server to server, so those, and unread mail, are the caller's to look at.
    public func search(folder name: String, uidvalidity: UInt32, for search: MailServerSearch, limit: Int) async throws -> [MessageHeaderDTO] {
        if limit > 0, let day = search.unreadSince {
            let folder = try await checked(name, uidvalidity), since = Int64(day.timeIntervalSince1970) - 86_400
            let restriction = """
                <m:Restriction><t:And><t:IsEqualTo>\(EWSSOAP.field("message:IsRead"))\
                <t:FieldURIOrConstant><t:Constant Value="false"/></t:FieldURIOrConstant></t:IsEqualTo>\
                <t:IsGreaterThanOrEqualTo>\(EWSSOAP.field("item:DateTimeReceived"))\
                <t:FieldURIOrConstant><t:Constant Value="\(EWSSOAP.date(since * 1000))"/></t:FieldURIOrConstant>\
                </t:IsGreaterThanOrEqualTo></t:And></m:Restriction>
                """
            let page = try await findItems(in: folder.id, offset: 0, max: min(limit, Self.pageLimit), restriction: restriction)
            return try headers(Array(page.items.prefix(limit)), folder: folder.id, placement: .found)
        }
        let terms = Self.terms(of: search)
        guard limit > 0, !terms.isEmpty, terms.count <= 256 else { return [] }
        let folder = try await checked(name, uidvalidity)
        let page = try await findItems(in: folder.id, offset: 0, max: min(limit, Self.pageLimit),
                                       query: "<m:QueryString>\(EWSSOAP.escape(terms))</m:QueryString>")
        return try headers(Array(page.items.prefix(limit)), folder: folder.id, placement: .found)
    }

    nonisolated static func terms(of search: MailServerSearch) -> String {
        let person = (search.person ?? "").filter { $0 != "\"" && !$0.isWhitespace }
        return [search.words.trimmingCharacters(in: .whitespacesAndNewlines), person.isEmpty ? "" : "participants:\"\(person)\""]
            .filter { !$0.isEmpty }.joined(separator: " ")
    }

    public func find(folder name: String, uidvalidity: UInt32, messageID: String) async throws -> [MessageHeaderDTO] {
        guard !messageID.isEmpty else { return [] }
        let folder = try await checked(name, uidvalidity)
        let restriction = """
            <m:Restriction><t:IsEqualTo>\(EWSSOAP.field("message:InternetMessageId"))\
            <t:FieldURIOrConstant><t:Constant Value="\(EWSSOAP.escape(messageID))"/></t:FieldURIOrConstant>\
            </t:IsEqualTo></m:Restriction>
            """
        let page = try await findItems(in: folder.id, offset: 0, max: 10, restriction: restriction)
        return try headers(page.items, folder: folder.id, placement: .found)
    }

    /// Flagged mail: PR_FLAG_STATUS (0x1090) is 2.
    public func flaggedHeaders(folder name: String, uidvalidity: UInt32, limit: Int) async throws -> [MessageHeaderDTO] {
        guard limit > 0 else { return [] }
        let folder = try await checked(name, uidvalidity)
        let restriction = """
            <m:Restriction><t:IsEqualTo><t:ExtendedFieldURI PropertyTag="0x1090" PropertyType="Integer"/>\
            <t:FieldURIOrConstant><t:Constant Value="2"/></t:FieldURIOrConstant></t:IsEqualTo></m:Restriction>
            """
        let page = try await findItems(in: folder.id, offset: 0, max: min(limit, Self.pageLimit), restriction: restriction)
        return try headers(Array(page.items.prefix(limit)), folder: folder.id, placement: .found)
    }

    /// The headers of exactly these UIDs that are still in the folder. One Exchange no longer has, or now has in
    /// another of the mailbox's folders, is left out and its UID retired; any other refusal fails the call.
    public func fetchBatch(folder name: String, uids: [UInt32]) async throws -> [MessageHeaderDTO] {
        let folder = try await folder(name)
        let ids = try ewsIDs(uids: uids, folder: folder.id)
        guard !ids.isEmpty else { return [] }
        let known = Set(folderIndex.values.map(\.id))
        var found: [EWSItem] = []
        var gone: [UInt32] = []
        for (uid, result) in try await getItems(Array(ids)) {
            switch result {
            case .success(let item):
                if let parent = item.parentFolderID, parent != folder.id, known.contains(parent) { gone.append(uid) } else { found.append(item) }
            case .failure(let error) where error.code == .resourceNotFound:
                gone.append(uid)
            case .failure(let error):
                throw error
            }
        }
        try retire(gone, folder: folder.id)
        return try headers(found, folder: folder.id, placement: .found)
    }

    private func headers(_ items: [EWSItem], folder: String, placement: Placement) throws -> [MessageHeaderDTO] {
        let uids = try assign(items, folder: folder, placement: placement)
        return items.compactMap { item in uids[item.id].map { item.header(uid: $0) } }
    }

    /// One FindItem page of a folder, newest received first.
    private func findItems(in folder: String, offset: Int, max: Int, restriction: String = "", query: String = "") async throws -> (items: [EWSItem], last: Bool) {
        let body = """
            <m:FindItem Traversal="Shallow"><m:ItemShape><t:BaseShape>IdOnly</t:BaseShape><t:AdditionalProperties>\
            \(Self.itemProperties.map(EWSSOAP.field).joined())</t:AdditionalProperties></m:ItemShape>\
            <m:IndexedPageItemView MaxEntriesReturned="\(max)" Offset="\(offset)" BasePoint="Beginning"/>\(restriction)\
            <m:SortOrder><t:FieldOrder Order="Descending">\(EWSSOAP.field("item:DateTimeReceived"))</t:FieldOrder></m:SortOrder>\
            <m:ParentFolderIds>\(EWSSOAP.FolderRef.id(folder).xml)</m:ParentFolderIds>\(query)</m:FindItem>
            """
        let answer = try await call(body)
        guard let message = answer.messages.first else { throw EWSError.unreadable }
        if let error = message.error { throw error }
        let root = message.node.child("RootFolder")
        let items = (root?.child("Items")?.children ?? []).compactMap(EWSItem.init)
        return (items, root?.attributes["IncludesLastItemInRange"] != "false")
    }

    /// GetItem of these ids, a batch at a time: each one's item or its refusal.
    private func getItems(_ ids: [(key: UInt32, value: String)]) async throws -> [(UInt32, Result<EWSItem, PlatformError>)] {
        var results: [(UInt32, Result<EWSItem, PlatformError>)] = []
        for start in stride(from: 0, to: ids.count, by: Self.batchLimit) {
            let chunk = Array(ids[start..<min(start + Self.batchLimit, ids.count)])
            let body = """
                <m:GetItem><m:ItemShape><t:BaseShape>IdOnly</t:BaseShape><t:AdditionalProperties>\
                \(Self.itemProperties.map(EWSSOAP.field).joined())</t:AdditionalProperties></m:ItemShape>\
                <m:ItemIds>\(chunk.map { EWSSOAP.itemID($0.value) }.joined())</m:ItemIds></m:GetItem>
                """
            let messages = try await call(body).messages
            guard messages.count == chunk.count else { throw EWSError.unreadable }
            for (entry, message) in zip(chunk, messages) {
                if let error = message.error {
                    results.append((entry.key, .failure(error)))
                } else if let node = message.node.child("Items")?.children.first, let item = EWSItem(node) {
                    results.append((entry.key, .success(item)))
                } else {
                    throw EWSError.unreadable
                }
            }
        }
        return results
    }

    // MARK: Bodies

    public func fetchMessage(folder: String, uid: UInt32) async throws -> MessageDetailDTO {
        try await body(folder: try await self.folder(folder), uid: uid)
    }

    public func fetchMessage(folder: String, uid: UInt32, uidvalidity: UInt32) async throws -> MessageDetailDTO {
        try await body(folder: try await checked(folder, uidvalidity), uid: uid)
    }

    private func body(folder: EWSFolder, uid: UInt32) async throws -> MessageDetailDTO {
        let box = EWSRawBox(data: try await mime(folder: folder, uid: uid))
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
        let box = EWSRawBox(data: try await mime(folder: try await checked(folder, uidvalidity), uid: uid))
        guard !closed else { throw Self.closedError }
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

    /// The item's MIME document; the last one read is kept, since opening a message and then its attachment would
    /// otherwise download it twice.
    private func mime(folder: EWSFolder, uid: UInt32) async throws -> Data {
        guard uid > 0, let id = try ewsIDs(uids: [uid], folder: folder.id)[uid] else {
            throw PlatformError(code: .invalidRequest, message: "ews: no such message in the folder")
        }
        if let lastRaw, lastRaw.id == id { return lastRaw.data }
        let body = """
            <m:GetItem><m:ItemShape><t:BaseShape>IdOnly</t:BaseShape><t:IncludeMimeContent>true</t:IncludeMimeContent>\
            </m:ItemShape><m:ItemIds>\(EWSSOAP.itemID(id))</m:ItemIds></m:GetItem>
            """
        guard let message = try await call(body).messages.first else { throw EWSError.unreadable }
        if let error = message.error {
            if error.code == .resourceNotFound { try retire([uid], folder: folder.id) }
            throw error
        }
        guard let text = message.node.child("Items")?.children.first?.value("MimeContent"),
              let data = Data(base64Encoded: text, options: .ignoreUnknownCharacters), !data.isEmpty else {
            throw EWSError.unreadable
        }
        guard data.count <= Self.maxMessageBytes else {
            throw PlatformError(code: .messageTooLarge, message: "ews: the message is too large")
        }
        lastRaw = (id, data)
        return data
    }

    // MARK: Changes

    public func setSeen(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        try await update(folder, uidvalidity, uids, field: "message:IsRead", value: "<t:IsRead>true</t:IsRead>")
    }

    public func clearSeen(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        try await update(folder, uidvalidity, uids, field: "message:IsRead", value: "<t:IsRead>false</t:IsRead>")
    }

    public func setFlagged(folder: String, uidvalidity: UInt32, uids: [UInt32], flagged: Bool) async throws {
        try await update(folder, uidvalidity, uids, field: "item:Flag",
                         value: "<t:Flag><t:FlagStatus>\(flagged ? "Flagged" : "NotFlagged")</t:FlagStatus></t:Flag>")
    }

    public func archiveMessage(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        try await archiveMessages(folder: folder, uidvalidity: uidvalidity, uids: [uid])
    }

    public func archiveMessages(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        if folderIndex.isEmpty { _ = try await listFolders() }
        guard let archive = folderIndex.values.first(where: { $0.role == "\\Archive" }) else {
            throw PlatformError(code: .capabilityNotAllowed, message: "ews: the mailbox has no Archive folder")
        }
        try await move(folder, uidvalidity, uids, to: .id(archive.id))
    }

    public func moveToJunk(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        try await move(folder, uidvalidity, [uid], to: .distinguished("junkemail"))
    }

    public func deleteMessage(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        try await deleteMessages(folder: folder, uidvalidity: uidvalidity, uids: [uid])
    }

    /// To Deleted Items, never erased: a message already there is refused, as over IMAP.
    public func deleteMessages(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        let source = try await checked(folder, uidvalidity)
        guard source.role != "\\Trash" else {
            throw PlatformError(code: .invalidRequest, message: "ews: the message is already in Deleted Items")
        }
        try await move(folder, uidvalidity, uids, to: .distinguished("deleteditems"))
    }

    public func moveMessages(folder: String, uidvalidity: UInt32, uids: [UInt32], to destination: String) async throws {
        let target = try await self.folder(destination)
        try await move(folder, uidvalidity, uids, to: .id(target.id))
    }

    // MARK: Folders of the person's own

    /// Names are joined with "/" here, so none may have one in it.
    private static func checkedName(_ name: String) throws -> String {
        guard !name.isEmpty, name.utf8.count <= 200, !name.contains("/") else {
            throw PlatformError(code: .invalidRequest, message: "ews: the name cannot be used", reason: PlatformErrorReason.folderName)
        }
        return EWSSOAP.escape(name)
    }

    /// The one answer of a request about a folder.
    private func folderAnswer(_ operation: String) async throws -> EWSResponseMessage {
        guard let message = try await call(operation).messages.first else { throw EWSError.unreadable }
        if message.succeeded { return message }
        let reason = message.code == "ErrorFolderExists" ? PlatformErrorReason.folderExists : PlatformErrorReason.folderRefused
        throw PlatformError(code: .invalidRequest, message: "ews: code=\(message.code)", reason: reason)
    }

    public func createFolder(named: String, in parent: String?) async throws -> String {
        let name = try Self.checkedName(named)
        let place: EWSSOAP.FolderRef = if let parent { .id(try await folder(parent).id) } else { .distinguished("msgfolderroot") }
        let answer = try await folderAnswer("""
            <m:CreateFolder><m:ParentFolderId>\(place.xml)</m:ParentFolderId><m:Folders><t:Folder><t:FolderClass>IPF.Note</t:FolderClass>\
            <t:DisplayName>\(name)</t:DisplayName></t:Folder></m:Folders></m:CreateFolder>
            """)
        guard let id = answer.node.find("FolderId")?.attributes["Id"] else { throw EWSError.unreadable }
        _ = try await listFolders()
        guard let made = folderIndex.values.first(where: { $0.id == id }) else {
            throw PlatformError(code: .resourceNotFound, message: "ews: the folder is not listed")
        }
        return made.name
    }

    public func renameFolder(_ name: String, to named: String, in parent: String?) async throws -> [FolderRenamed] {
        let title = try Self.checkedName(named)
        _ = try await listFolders()
        let source = try await folder(name), before = Dictionary(folderIndex.values.map { ($0.id, $0.name) }, uniquingKeysWith: { first, _ in first })
        guard source.role.isEmpty, parent != name, parent?.hasPrefix(name + "/") != true else {
            throw PlatformError(code: .invalidRequest, message: "ews: this folder stays where it is", reason: PlatformErrorReason.folderRefused)
        }
        let own = String(name.split(separator: "/").last ?? ""), above = name.split(separator: "/").dropLast().joined(separator: "/")
        var id = source.id
        if (parent ?? "") != above {
            let target: EWSSOAP.FolderRef = if let parent { .id(try await folder(parent).id) } else { .distinguished("msgfolderroot") }
            let moved = try await folderAnswer(
                "<m:MoveFolder><m:ToFolderId>\(target.xml)</m:ToFolderId><m:FolderIds>\(EWSSOAP.FolderRef.id(id).xml)</m:FolderIds></m:MoveFolder>"
            )
            id = moved.node.find("FolderId")?.attributes["Id"] ?? id
        }
        if own != named {
            // Exchange changes a folder only for one who names the version it knows.
            let known = try await folderAnswer(Self.getFolders([.id(id)], properties: []))
            guard let key = known.node.find("FolderId")?.attributes["ChangeKey"] else { throw EWSError.unreadable }
            _ = try await folderAnswer("""
                <m:UpdateFolder><m:FolderChanges><t:FolderChange><t:FolderId Id="\(EWSSOAP.escape(id))" ChangeKey="\(EWSSOAP.escape(key))"/><t:Updates>\
                <t:SetFolderField>\(EWSSOAP.field("folder:DisplayName"))<t:Folder><t:DisplayName>\(title)</t:DisplayName></t:Folder></t:SetFolderField>\
                </t:Updates></t:FolderChange></m:FolderChanges></m:UpdateFolder>
                """)
        }
        _ = try await listFolders()
        var after = Dictionary(folderIndex.values.map { ($0.id, $0.name) }, uniquingKeysWith: { first, _ in first })
        if id != source.id { after[source.id] = after[id] }
        return FolderRenamed.changes(before, after)
    }

    /// Read and star changes. One that is no longer there is done with.
    private func update(_ name: String, _ uidvalidity: UInt32, _ uids: [UInt32], field: String, value: String) async throws {
        let folder = try await checked(name, uidvalidity)
        let ids = try existing(uids, folder: folder.id)
        var gone: [UInt32] = []
        var failure: PlatformError?
        for start in stride(from: 0, to: ids.count, by: Self.batchLimit) {
            let chunk = Array(ids[start..<min(start + Self.batchLimit, ids.count)])
            let changes = chunk.map { entry in
                "<t:ItemChange>\(EWSSOAP.itemID(entry.value))<t:Updates><t:SetItemField>\(EWSSOAP.field(field))"
                    + "<t:Message>\(value)</t:Message></t:SetItemField></t:Updates></t:ItemChange>"
            }.joined()
            let body = """
                <m:UpdateItem MessageDisposition="SaveOnly" ConflictResolution="AlwaysOverwrite" SuppressReadReceipts="true">\
                <m:ItemChanges>\(changes)</m:ItemChanges></m:UpdateItem>
                """
            let messages = try await call(body).messages
            guard messages.count == chunk.count else { throw EWSError.unreadable }
            for (entry, message) in zip(chunk, messages) {
                guard let error = message.error else { continue }
                if error.code == .resourceNotFound { gone.append(entry.key) } else if failure == nil { failure = error }
            }
        }
        try retire(gone, folder: folder.id)
        if let failure { throw failure }
    }

    /// Moves the messages to `destination`. Each one's folder is asked first, as Godwit and the Graph session do: one
    /// another client already moved or deleted is left where it is and only leaves this folder's UIDs. A move gives
    /// the item a new id, so every moved UID is retired here; the next sync of the destination finds it.
    private func move(_ name: String, _ uidvalidity: UInt32, _ uids: [UInt32], to destination: EWSSOAP.FolderRef) async throws {
        let folder = try await checked(name, uidvalidity)
        let ids = try existing(uids, folder: folder.id)
        let known = Set(folderIndex.values.map(\.id))
        var moved: [UInt32] = []
        var here: [(key: UInt32, value: String)] = []
        var failure: PlatformError?
        for (uid, result) in try await getItems(ids) {
            switch result {
            case .success(let item):
                if let parent = item.parentFolderID, parent != folder.id, known.contains(parent) {
                    moved.append(uid)
                } else if let id = ids.first(where: { $0.key == uid }) {
                    here.append(id)
                }
            case .failure(let error) where error.code == .resourceNotFound: moved.append(uid)
            case .failure(let error): if failure == nil { failure = error }
            }
        }
        for start in stride(from: 0, to: here.count, by: Self.batchLimit) {
            let chunk = Array(here[start..<min(start + Self.batchLimit, here.count)])
            let body = """
                <m:MoveItem><m:ToFolderId>\(destination.xml)</m:ToFolderId>\
                <m:ItemIds>\(chunk.map { EWSSOAP.itemID($0.value) }.joined())</m:ItemIds></m:MoveItem>
                """
            let messages: [EWSResponseMessage]
            do {
                messages = try await call(body).messages
            } catch let error as PlatformError {
                if failure == nil { failure = error }
                break
            }
            guard messages.count == chunk.count else { throw EWSError.unreadable }
            for (entry, message) in zip(chunk, messages) {
                if message.error == nil || message.error?.code == .resourceNotFound { moved.append(entry.key) } else if failure == nil {
                    failure = message.error
                }
            }
        }
        try retire(moved, folder: folder.id)
        lastRaw = nil
        if let failure { throw failure }
    }

    private func existing(_ uids: [UInt32], folder: String) throws -> [(key: UInt32, value: String)] {
        let ids = try ewsIDs(uids: uids, folder: folder)
        guard !uids.isEmpty, !ids.isEmpty else {
            throw PlatformError(code: .invalidRequest, message: "ews: no such message in the folder")
        }
        return ids.sorted { $0.key < $1.key }
    }

    // MARK: No IDLE

    /// True when the folder's counts or its newest item changed since the last check: new mail, mail removed, a read
    /// mark set elsewhere. The first check of a folder only remembers what it saw and says nil, as does a failure; a
    /// star set elsewhere is noticed at the next full sync.
    public func changedSinceLastCheck(folder name: String) async -> Bool? {
        guard !closed, let folder = try? await folder(name),
              let counts = try? await folderCounts(folder.id),
              let newest = try? await findItems(in: folder.id, offset: 0, max: 1) else { return nil }
        let seen = "\(counts.total ?? -1)|\(counts.unread ?? -1)|\(newest.items.first?.id ?? "")"
        defer { fingerprints[folder.id] = seen }
        guard let before = fingerprints[folder.id] else { return nil }
        return before != seen
    }

    public func startIdle(folder: String) async throws {
        throw PlatformError(code: .capabilityNotAllowed, message: "ews: no IDLE; checked every \(pollSeconds ?? 60) seconds")
    }

    public func waitForIdleUpdate(timeoutSeconds: Int) async throws -> Bool {
        throw PlatformError(code: .capabilityNotAllowed, message: "ews: no IDLE")
    }

    public func stopIdle() async throws {}

    public func disconnect() async throws {
        closed = true
        lastRaw = nil
        for task in inflight.values { task.cancel() }
        inflight.removeAll()
    }

    static let closedError = PlatformError(code: .capacityUnavailable, message: "ews: the session was closed")

    // MARK: UIDs

    enum Placement { case window, older, found }

    struct Counters: Equatable {
        var top: Int64
        var bottom: Int64
        var newestMs: Int64
        /// Whether the newest page was ever read (`GraphMailSession.Counters`).
        var isRead: Bool { newestMs > 0 }
    }

    private func counters(_ folder: String) throws -> Counters? {
        guard let row = try db.query(sql: "SELECT top_uid, bottom_uid, newest_ms FROM ews_folders WHERE account_id = ? AND folder = ?;",
                                     bindings: [accountID, folder]).first,
              let top = row["top_uid"] as? Int64, let bottom = row["bottom_uid"] as? Int64 else { return nil }
        return Counters(top: top, bottom: bottom, newestMs: row["newest_ms"] as? Int64 ?? 0)
    }

    /// The UIDs of these items, giving the ones not seen in the folder before a UID of their own, in one transaction
    /// (`GraphMailSession.assign`).
    func assign(_ items: [EWSItem], folder: String, placement: Placement) throws -> [String: UInt32] {
        guard !items.isEmpty else { return [:] }
        return try db.transaction {
            var uids = try mapped(ids: items.map(\.id), folder: folder)
            var unknown: [EWSItem] = []
            var ids = Set<String>()
            for item in items where uids[item.id] == nil && ids.insert(item.id).inserted { unknown.append(item) }
            let current = try counters(folder)
            var newest = current?.newestMs ?? 0
            if placement == .window { newest = items.map(\.receivedMs).reduce(newest, max) }
            guard !unknown.isEmpty || newest != current?.newestMs else { return uids }
            let below: Set<String>
            switch placement {
            case .window: below = Self.olderTail(items, known: Set(uids.keys), newestMs: current?.newestMs, readBackMs: try dates(folder).readBackMs())
            case .older: below = ids
            case .found:
                let newest = current.flatMap { $0.isRead ? $0.newestMs : nil }
                below = Set(unknown.filter { item in newest.map { item.receivedMs <= $0 } ?? true }.map(\.id))
            }
            var top = current?.top ?? Self.firstUID - 1
            var bottom = current?.bottom ?? Self.firstUID
            for item in unknown.filter({ !below.contains($0.id) }).sorted(by: { $0.receivedMs < $1.receivedMs }) {
                top += 1
                guard top < Int64(UInt32.max) else { throw PlatformError(code: .unknown, message: "ews: the folder ran out of UIDs") }
                try put(item, uid: top, folder: folder)
                uids[item.id] = UInt32(top)
                newest = max(newest, item.receivedMs)
            }
            for item in unknown.filter({ below.contains($0.id) }).sorted(by: { $0.receivedMs > $1.receivedMs }) {
                bottom -= 1
                guard bottom > 0 else { throw PlatformError(code: .unknown, message: "ews: the folder ran out of UIDs") }
                try put(item, uid: bottom, folder: folder)
                uids[item.id] = UInt32(bottom)
            }
            try db.executeStatement(sql: """
                INSERT INTO ews_folders (account_id, folder, top_uid, bottom_uid, newest_ms) VALUES (?, ?, ?, ?, ?)
                ON CONFLICT(account_id, folder) DO UPDATE SET top_uid = excluded.top_uid, bottom_uid = excluded.bottom_uid,
                    newest_ms = excluded.newest_ms;
                """, bindings: [accountID, folder, top, bottom, newest])
            return uids
        }
    }

    private func put(_ item: EWSItem, uid: Int64, folder: String) throws {
        try db.executeStatement(sql: """
            INSERT INTO ews_messages (account_id, folder, uid, ews_id, received_ms, gone) VALUES (?, ?, ?, ?, ?, 0)
            ON CONFLICT(account_id, folder, ews_id) DO UPDATE SET uid = excluded.uid, received_ms = excluded.received_ms, gone = 0;
            """, bindings: [accountID, folder, uid, item.id, item.receivedMs])
    }

    private func mapped(ids: [String], folder: String) throws -> [String: UInt32] {
        var result: [String: UInt32] = [:]
        for start in stride(from: 0, to: ids.count, by: 400) {
            let chunk = Array(ids[start..<min(start + 400, ids.count)])
            let marks = Array(repeating: "?", count: chunk.count).joined(separator: ",")
            for row in try db.query(sql: """
                SELECT ews_id, uid FROM ews_messages WHERE account_id = ? AND folder = ? AND gone = 0 AND ews_id IN (\(marks));
                """, bindings: [accountID, folder] + chunk) {
                if let id = row["ews_id"] as? String, let uid = (row["uid"] as? Int64).flatMap({ UInt32(exactly: $0) }) { result[id] = uid }
            }
        }
        return result
    }

    private func ewsIDs(uids: [UInt32], folder: String) throws -> [UInt32: String] {
        var result: [UInt32: String] = [:]
        let unique = Array(Set(uids))
        for start in stride(from: 0, to: unique.count, by: 400) {
            let chunk = unique[start..<min(start + 400, unique.count)].map { Int64($0) }
            let marks = Array(repeating: "?", count: chunk.count).joined(separator: ",")
            for row in try db.query(sql: """
                SELECT ews_id, uid FROM ews_messages WHERE account_id = ? AND folder = ? AND gone = 0 AND uid IN (\(marks));
                """, bindings: [accountID, folder] + chunk) {
                if let id = row["ews_id"] as? String, let uid = (row["uid"] as? Int64).flatMap({ UInt32(exactly: $0) }) { result[uid] = id }
            }
        }
        return result
    }

    private func retire(_ uids: [UInt32], folder: String) throws {
        guard !uids.isEmpty else { return }
        try db.transaction {
            for uid in uids {
                try db.executeStatement(sql: "UPDATE ews_messages SET gone = 1 WHERE account_id = ? AND folder = ? AND uid = ?;",
                                        bindings: [accountID, folder, Int64(uid)])
            }
        }
    }

    // MARK: SOAP

    nonisolated static func getFolders(_ folders: [EWSSOAP.FolderRef], properties: [String]) -> String {
        let extra = properties.isEmpty ? "" : "<t:AdditionalProperties>\(properties.map(EWSSOAP.field).joined())</t:AdditionalProperties>"
        return "<m:GetFolder><m:FolderShape><t:BaseShape>IdOnly</t:BaseShape>\(extra)</m:FolderShape>"
            + "<m:FolderIds>\(folders.map(\.xml).joined())</m:FolderIds></m:GetFolder>"
    }

    nonisolated static func findFolders(under root: String, offset: Int) -> String {
        """
        <m:FindFolder Traversal="Deep"><m:FolderShape><t:BaseShape>IdOnly</t:BaseShape><t:AdditionalProperties>\
        \(["folder:DisplayName", "folder:ParentFolderId", "folder:FolderClass"].map(EWSSOAP.field).joined())\
        </t:AdditionalProperties></m:FolderShape><m:IndexedPageFolderView MaxEntriesReturned="500" Offset="\(offset)" BasePoint="Beginning"/>\
        <m:ParentFolderIds>\(EWSSOAP.FolderRef.id(root).xml)</m:ParentFolderIds></m:FindFolder>
        """
    }

    private func call(_ operation: String) async throws -> EWSAnswer {
        var target = url
        var busy = 0
        var redirects = 0
        while true {
            let (data, response) = try await send(EWSCall.request(operation, to: target, address: address))
            switch try EWSCall.step(data, response, target: target) {
            case .answer(let answer):
                return answer
            case .redirect(let next):
                guard redirects < 2 else { throw PlatformError(code: .unknown, message: "ews: redirected elsewhere") }
                redirects += 1
                target = next
            case .busy(let wait):
                guard busy < 2 else { throw EWSError.response("ErrorServerBusy") }
                busy += 1
                try await Task.sleep(for: .milliseconds(max(wait, 100)))
            }
        }
    }

    private func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        let http = self.http
        let credential = self.credential
        let task = Task { try await http.send(request, credential: credential) }
        let key = UUID()
        inflight[key] = task
        defer { inflight[key] = nil }
        guard !closed else { throw Self.closedError }
        do {
            let result = try await withTaskCancellationHandler { try await task.value } onCancel: { task.cancel() }
            guard !closed else { throw Self.closedError }
            return result
        } catch {
            if closed { throw Self.closedError }
            if let error = error as? URLError {
                if error.code == .cancelled { throw CancellationError() }
                throw PlatformError(code: .capacityUnavailable, message: "network: ews \(error.code.rawValue)")
            }
            throw error
        }
    }
}

/// One EWS request, as the session and the sender make it: a POST of the envelope, a busy server waited out (twice,
/// up to 5 seconds each), and a redirect followed only to the same host over HTTPS, where the credentials may go.
enum EWSCall {
    enum Step {
        case answer(EWSAnswer)
        case redirect(URL)
        /// Exchange is busy and asked to wait this many milliseconds.
        case busy(Int)
    }

    static func request(_ operation: String, to url: URL, address: String, timeout: TimeInterval = 60) -> URLRequest {
        var request = URLRequest(url: url)
        request.httpMethod = "POST"
        request.timeoutInterval = timeout
        request.httpBody = EWSSOAP.envelope(operation)
        request.setValue("text/xml; charset=utf-8", forHTTPHeaderField: "Content-Type")
        request.setValue("text/xml", forHTTPHeaderField: "Accept")
        if !address.isEmpty { request.setValue(address, forHTTPHeaderField: "X-AnchorMailbox") }
        return request
    }

    /// What an answer to a request for `target` means. A SOAP fault is the server's verdict and is thrown as such;
    /// any other failure is its HTTP status.
    static func step(_ data: Data, _ response: HTTPURLResponse, target: URL) throws -> Step {
        switch response.statusCode {
        case 200:
            return .answer(try EWSAnswer.read(data))
        case 301, 302, 307, 308:
            guard let location = response.value(forHTTPHeaderField: "Location"),
                  let next = URL(string: location, relativeTo: target)?.absoluteURL,
                  next.scheme == "https", next.host?.lowercased() == target.host?.lowercased() else {
                throw PlatformError(code: .unknown, message: "ews: redirected elsewhere")
            }
            return .redirect(next)
        case 500, 503:
            if let wait = EWSAnswer.backOff(data), wait <= 5000 { return .busy(wait) }
            if EWSNode.parse(data)?.child("Body")?.child("Fault") != nil { _ = try EWSAnswer.read(data) }
            throw EWSError.status(response.statusCode)
        default:
            throw EWSError.status(response.statusCode)
        }
    }

    /// The whole exchange for one operation through `send`.
    static func post(
        _ operation: String, to url: URL, address: String, timeout: TimeInterval = 60,
        send: (URLRequest) async throws -> (Data, HTTPURLResponse)
    ) async throws -> EWSAnswer {
        var target = url
        var busy = 0
        var redirects = 0
        while true {
            let (data, response) = try await send(request(operation, to: target, address: address, timeout: timeout))
            switch try step(data, response, target: target) {
            case .answer(let answer):
                return answer
            case .redirect(let next):
                guard redirects < 2 else { throw PlatformError(code: .unknown, message: "ews: redirected elsewhere") }
                redirects += 1
                target = next
            case .busy(let wait):
                guard busy < 2 else { throw EWSError.response("ErrorServerBusy") }
                busy += 1
                try await Task.sleep(for: .milliseconds(max(wait, 100)))
            }
        }
    }
}

private struct EWSRawBox: @unchecked Sendable { let data: Data }

/// The fields of an item the list needs (`EWSMailSession.itemProperties`).
struct EWSItem: Sendable {
    let id: String
    var parentFolderID: String?
    var internetMessageID: String?
    var subject = ""
    var from = ""
    var receivedMs: Int64 = 0
    var isRead = false
    var flagged = false
    var isDraft = false
    var hasAttachments = false
    var size: Int64 = 0
    /// Exchange files an out-of-office note, or a rule's reply, under a message class of its own.
    var isAutoReply = false
    /// The same for a read receipt, and for a report that a mail did not arrive; nil says nothing of the rest, which can still turn out to
    /// be one once it is read.
    var report: String?

    /// Any item a mail folder holds (Message, MeetingRequest, PostItem…) that has an id.
    init?(_ node: EWSNode) {
        guard let id = node.child("ItemId")?.attributes["Id"], !id.isEmpty else { return nil }
        self.id = id
        parentFolderID = node.child("ParentFolderId")?.attributes["Id"]
        internetMessageID = node.value("InternetMessageId").flatMap { $0.isEmpty ? nil : $0 }
        subject = node.value("Subject") ?? ""
        from = Self.display(node.at("From", "Mailbox"))
        receivedMs = EWSSOAP.parseDate(node.value("DateTimeReceived"))
        isRead = node.value("IsRead") == "true"
        flagged = node.value("Flag", "FlagStatus") == "Flagged"
        isDraft = node.value("IsDraft") == "true"
        hasAttachments = node.value("HasAttachments") == "true"
        size = node.value("Size").flatMap { Int64($0) } ?? 0
        let itemClass = (node.value("ItemClass") ?? "").lowercased()
        isAutoReply = itemClass.hasPrefix("ipm.note.rules.")
            && (itemClass.contains("ooftemplate") || itemClass.contains("replytemplate"))
        report = Self.report(itemClass)
    }

    /// "REPORT.IPM.Note.IPNRN": read, "…IPNNRN": deleted unread, "…NDR", "…DR" and "….Delayed": what became of a delivery.
    static func report(_ itemClass: String) -> String? {
        guard itemClass.hasPrefix("report."), let last = itemClass.split(separator: ".").last else { return nil }
        switch last {
        case "ipnrn", "ipnnrn": return MailReportDTO.Kind.receipt.rawValue
        case "ndr", "dr", "delayed", "relayed", "expanded": return MailReportDTO.Kind.delivery.rawValue
        default: return nil
        }
    }

    /// `Name <address>`. A sender inside the organisation may come with an Exchange (X.500) address instead of an
    /// SMTP one (RoutingType EX): then the name alone, until the body is read.
    static func display(_ mailbox: EWSNode?) -> String {
        guard let mailbox else { return "" }
        let smtp = mailbox.value("RoutingType").map { $0.uppercased() != "EX" } ?? true
        let address = smtp ? (mailbox.value("EmailAddress") ?? "") : ""
        let name = mailbox.value("Name") ?? ""
        return GraphMessage.display(.init(emailAddress: .init(name: name, address: address)))
    }

    func header(uid: UInt32) -> MessageHeaderDTO {
        MessageHeaderDTO(
            uid: uid, messageId: internetMessageID, from: from, subject: subject, dateMs: receivedMs,
            flags: (isRead ? ["\\Seen"] : []) + (flagged ? ["\\Flagged"] : []) + (isDraft ? ["\\Draft"] : []),
            sizeBytes: size, hasAttachments: hasAttachments, isBulk: false,
            // Another system's automatic reply is an ordinary item here: nothing is said of the rest.
            isAutoReply: isAutoReply ? true : nil, report: report
        )
    }
}
