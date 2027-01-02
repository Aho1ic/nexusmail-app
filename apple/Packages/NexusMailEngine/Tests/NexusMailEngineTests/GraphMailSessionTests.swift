import Foundation
import Testing
import NexusCore
import NexusPersistence
@testable import NexusMailEngine

/// A small Graph mailbox: folders, messages with dates and flags, and the requests the session makes. Lists come in
/// pages (`@odata.nextLink`); a message is changed through the folder it is in, or answers 404.
final class FakeGraph: GraphHTTP, @unchecked Sendable {
    struct Message { var id: String; var folder: String; var ms: Int64; var read = false; var subject = "" }

    private let lock = NSLock()
    var messages: [Message] = []
    var requests: [(method: String, url: String, auth: String)] = []
    var refuseOnce = false
    var sendStatus = 202
    var sendError = ""
    /// The Retry-After header on sendMail's answer, if any.
    var sendRetryAfter: String?
    var sentBodies: [Data] = []
    /// Message ids whose next request in a batch is throttled (429, Retry-After 0).
    var throttled: Set<String> = []
    /// Whether `/me/mailFolders/{folder}/messages/{id}` finds the message in any folder, should Graph read the id
    /// alone and pay the folder in the path no heed.
    var ignoresFolderInPath = false
    /// Paths (or parts of them) answered 403, as Graph answers a folder it will not show.
    var refused: [String] = []
    /// The draft path: what was made, attached, uploaded and sent.
    var drafts: [Data] = []
    var draftPatches: [[String: Any]] = []
    var attached: [[String: Any]] = []
    var uploads: [(range: String, bytes: Int, auth: String?)] = []
    var draftsSent = 0
    var draftsDeleted = 0
    /// Message ids the next delta round reports changed; `deltaGone` answers delta as a link Graph no longer knows.
    var deltaChanges: [String] = []
    var deltaGone = false
    var deltaRounds = 0
    let wellKnown = ["inbox": "F-inbox", "archive": "F-archive", "sentitems": "F-sent", "deleteditems": "F-trash"]

    func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        try lock.withLock { try handle(request) }
    }

    private func handle(_ request: URLRequest) throws -> (Data, HTTPURLResponse) {
        let url = request.url!
        requests.append((request.httpMethod ?? "GET", url.absoluteString, request.value(forHTTPHeaderField: "Authorization") ?? ""))
        if url.host == "outlook.office.com" {
            uploads.append((request.value(forHTTPHeaderField: "Content-Range") ?? "", request.httpBody?.count ?? 0,
                            request.value(forHTTPHeaderField: "Authorization")))
            return reply(200, [:], url)
        }
        if refuseOnce {
            refuseOnce = false
            return reply(401, ["error": ["code": "InvalidAuthenticationToken"]], url)
        }
        let path = String(url.path.dropFirst("/v1.0".count))
        if path == "/me/sendMail" {
            sentBodies.append(request.httpBody ?? Data())
            let (data, response) = reply(sendStatus, sendError.isEmpty ? [:] : ["error": ["code": sendError]], url)
            guard let sendRetryAfter else { return (data, response) }
            return (data, HTTPURLResponse(url: url, statusCode: sendStatus, httpVersion: nil, headerFields: ["Retry-After": sendRetryAfter])!)
        }
        if path == "/me/messages", request.httpMethod == "POST" {
            drafts.append(request.httpBody ?? Data())
            return reply(201, ["id": "draft/1"], url)
        }
        if path.hasPrefix("/me/messages/draft/1") {
            let rest = String(path.dropFirst("/me/messages/draft/1".count))
            switch (request.httpMethod ?? "GET", rest) {
            case ("PATCH", ""):
                draftPatches.append((try? JSONSerialization.jsonObject(with: request.httpBody ?? Data())) as? [String: Any] ?? [:])
                return reply(200, [:], url)
            case ("DELETE", ""):
                draftsDeleted += 1
                return reply(204, [:], url)
            case ("POST", "/attachments"):
                attached.append((try? JSONSerialization.jsonObject(with: request.httpBody ?? Data())) as? [String: Any] ?? [:])
                return reply(201, [:], url)
            case ("POST", "/attachments/createUploadSession"):
                return reply(201, ["uploadUrl": "https://outlook.office.com/api/upload/1?authtoken=session"], url)
            case ("POST", "/send"):
                draftsSent += 1
                return reply(sendStatus, [:], url)
            default:
                return reply(400, [:], url)
            }
        }
        if path == "/$batch" {
            let object = try JSONSerialization.jsonObject(with: request.httpBody ?? Data()) as! [String: Any]
            let responses = (object["requests"] as! [[String: Any]]).map { item -> [String: Any] in
                let inner = URL(string: "https://graph.microsoft.com/v1.0" + (item["url"] as! String))!
                if let id = throttled.first(where: { inner.path.removingPercentEncoding!.contains("/\($0)") }) {
                    throttled.remove(id)
                    return ["id": item["id"]!, "status": 429, "headers": ["Retry-After": "0"], "body": ["error": ["code": "TooManyRequests"]]]
                }
                let (status, body) = route(item["method"] as! String, inner, body: item["body"] as? [String: Any])
                return ["id": item["id"]!, "status": status, "body": body]
            }
            return reply(200, ["responses": responses], url)
        }
        if path.hasSuffix("/$value") {
            let id = String(path.split(separator: "/")[2]).removingPercentEncoding!
            let subject = messages.first { $0.id == id }?.subject ?? ""
            let mime = "From: a@example.test\r\nTo: me@example.test\r\nSubject: \(subject)\r\nMessage-ID: <\(id)@example.test>\r\n\r\nBody of \(id)\r\n"
            return (Data(mime.utf8), HTTPURLResponse(url: url, statusCode: 200, httpVersion: nil, headerFields: nil)!)
        }
        let (status, body) = route(request.httpMethod ?? "GET", url, body: nil)
        return reply(status, body, url)
    }

    private func reply(_ status: Int, _ body: [String: Any], _ url: URL) -> (Data, HTTPURLResponse) {
        (try! JSONSerialization.data(withJSONObject: body), HTTPURLResponse(url: url, statusCode: status, httpVersion: nil, headerFields: nil)!)
    }

    private func json(_ message: Message) -> [String: Any] {
        ["id": message.id, "parentFolderId": message.folder, "subject": message.subject, "isRead": message.read,
         "receivedDateTime": Date(timeIntervalSince1970: Double(message.ms) / 1000).formatted(.iso8601),
         "from": ["emailAddress": ["name": "Ann", "address": "a@example.test"]], "inferenceClassification": "other"]
    }

    private func change(_ index: Int, _ method: String, _ action: String?, body: [String: Any]?) -> (Int, [String: Any]) {
        switch (method, action) {
        case ("GET", nil): return (200, json(messages[index]))
        case ("PATCH", nil):
            if let read = body?["isRead"] as? Bool { messages[index].read = read }
            return (200, json(messages[index]))
        case ("POST", "move"):
            let destination = body?["destinationId"] as? String ?? ""
            messages[index].folder = wellKnown[destination] ?? destination
            return (201, json(messages[index]))
        default: return (400, [:])
        }
    }

    private func route(_ method: String, _ url: URL, body: [String: Any]?) -> (Int, [String: Any]) {
        let path = String(url.path.dropFirst("/v1.0".count)).removingPercentEncoding!
        if refused.contains(where: path.contains) { return (403, ["error": ["code": "ErrorAccessDenied"]]) }
        let parts = path.split(separator: "/").map(String.init)
        let query = Dictionary((URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems ?? []).map { ($0.name, $0.value ?? "") },
                               uniquingKeysWith: { first, _ in first })
        let notFound: (Int, [String: Any]) = (404, ["error": ["code": "ErrorItemNotFound"]])
        if parts.count == 5, parts[1] == "mailFolders", parts[3] == "messages", parts[4] == "delta" {
            if deltaGone { return (410, ["error": ["code": "SyncStateNotFound"]]) }
            deltaRounds += 1
            let items = deltaChanges.map { ["id": $0] }
            deltaChanges = []
            return (200, ["value": items,
                          "@odata.deltaLink": "https://graph.microsoft.com/v1.0/me/mailFolders/\(parts[2])/messages/delta?$deltatoken=\(deltaRounds)"])
        }
        if path == "/me/mailFolders" {
            return (200, ["value": [["id": "F-inbox", "displayName": "Inbox", "childFolderCount": 0],
                                    ["id": "F-archive", "displayName": "Archive", "childFolderCount": 1],
                                    ["id": "F-sent", "displayName": "Sent Items"], ["id": "F-trash", "displayName": "Deleted Items"]]])
        }
        if path == "/me/mailFolders/F-archive/childFolders" {
            return (200, ["value": [["id": "F-2025", "displayName": "2025", "parentFolderId": "F-archive"]]])
        }
        if parts.count == 3, parts[1] == "mailFolders" {
            let id = wellKnown[parts[2]] ?? parts[2]
            guard wellKnown.values.contains(id) || id == "F-2025" else { return (404, [:]) }
            return (200, ["id": id, "totalItemCount": messages.filter { $0.folder == id }.count])
        }
        if parts.count == 4, parts[1] == "mailFolders", parts[3] == "messages" {
            var list = messages.filter { $0.folder == parts[2] }.sorted { $0.ms != $1.ms ? $0.ms > $1.ms : $0.id > $1.id }
            if let filter = query["$filter"], let range = filter.range(of: "le ") {
                let limit = try! Date(String(filter[range.upperBound...]), strategy: .iso8601)
                list = list.filter { Double($0.ms) / 1000 <= limit.timeIntervalSince1970 }
            }
            if let filter = query["$filter"], let range = filter.range(of: "ge ") {
                let limit = try! Date(String(filter[range.upperBound...].prefix { $0 != " " }), strategy: .iso8601)
                list = list.filter { Double($0.ms) / 1000 >= limit.timeIntervalSince1970 }
            }
            if query["$filter"]?.hasSuffix("and isRead eq false") == true { list = list.filter { !$0.read } }
            if let words = query["$search"]?.trimmingCharacters(in: ["\""]) { list = list.filter { $0.subject.contains(words) } }
            let byMessageID = query["$filter"]?.hasPrefix("internetMessageId eq ") == true
            if byMessageID { list = list.filter { query["$filter"] == "internetMessageId eq '<\($0.id)@example.test>'" } }
            let top = Int(query["$top"] ?? "10") ?? 10
            let skip = Int(query["$skip"] ?? "0") ?? 0
            let values = list.dropFirst(skip).prefix(top).map { message -> [String: Any] in
                var value = json(message)
                if byMessageID { value["internetMessageId"] = "<\(message.id)@example.test>" }
                return value
            }
            var page: [String: Any] = ["value": values]
            if skip + top < list.count {
                var next = URLComponents(url: url, resolvingAgainstBaseURL: false)!
                next.queryItems = (next.queryItems ?? []).filter { $0.name != "$skip" } + [URLQueryItem(name: "$skip", value: String(skip + top))]
                page["@odata.nextLink"] = next.url!.absoluteString
            }
            return (200, page)
        }
        // Through the folder: /me/mailFolders/{folder}/messages/{id}[/move]
        if parts.count >= 5, parts[1] == "mailFolders", parts[3] == "messages" {
            guard let index = messages.firstIndex(where: { $0.id == parts[4] && (ignoresFolderInPath || $0.folder == parts[2]) }) else {
                return notFound
            }
            return change(index, method, parts.count > 5 ? parts[5] : nil, body: body)
        }
        if parts.count >= 3, parts[1] == "messages" {
            guard let index = messages.firstIndex(where: { $0.id == parts[2] }) else { return notFound }
            return change(index, method, parts.count > 3 ? parts[3] : nil, body: body)
        }
        return notFound
    }

    func add(_ id: String, minutes: Int64, folder: String = "F-inbox", subject: String = "") {
        lock.lock(); defer { lock.unlock() }
        messages.append(Message(id: id, folder: folder, ms: 1_700_000_000_000 + minutes * 60_000, subject: subject))
    }

    func remove(_ id: String) {
        lock.lock(); defer { lock.unlock() }
        messages.removeAll { $0.id == id }
    }

    func move(_ id: String, to folder: String) {
        lock.lock(); defer { lock.unlock() }
        if let index = messages.firstIndex(where: { $0.id == id }) { messages[index].folder = folder }
    }

    func message(_ id: String) -> Message? {
        lock.lock(); defer { lock.unlock() }
        return messages.first { $0.id == id }
    }

    var urls: [String] {
        lock.lock(); defer { lock.unlock() }
        return requests.map(\.url)
    }
}

private final class Tokens: @unchecked Sendable {
    private let lock = NSLock()
    private(set) var renewals = 0
    func token(_ renew: Bool) -> String {
        lock.lock(); defer { lock.unlock() }
        if renew { renewals += 1 }
        return "t\(renewals)"
    }
}

struct GraphMailSessionTests {
    private func fixture() throws -> (SQLiteDatabase, ProfileID, AccountID) {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID(), account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health, receiving) VALUES (?, ?, 'outlook', 'ref', 'healthy', 'graph');",
                                bindings: [account.rawValue, profile.rawValue])
        return (db, profile, account)
    }

    private func session(_ db: SQLiteDatabase, _ account: AccountID, _ graph: FakeGraph, _ tokens: Tokens = Tokens()) -> GraphMailSession {
        GraphMailSession(db: db, accountID: account.rawValue, http: graph, refusedReason: "oauth_reauth") { tokens.token($0) }
    }

    @Test func foldersAreNamedAsOverIMAP() async throws {
        let (db, _, account) = try fixture()
        let folders = try await session(db, account, FakeGraph()).listFolders()
        #expect(folders.map(\.name).sorted() == ["Archive", "Archive/2025", "Deleted Items", "INBOX", "Sent Items"])
        #expect(folders.first { $0.name == "Sent Items" }?.attributes == ["\\Sent"])
        #expect(folders.first { $0.name == "Archive" }?.attributes == ["\\Archive"])
        #expect(folders.first { $0.name == "INBOX" }?.attributes == [])
    }

    /// New mail gets UIDs above the folder's highest, an older page below its lowest; a message removed elsewhere
    /// leaves the cache at the next sync, and UIDNEXT moves only with new mail.
    @Test func aSyncOverGraphGivesStableUIDs() async throws {
        let (db, profile, account) = try fixture()
        let graph = FakeGraph()
        for minute in 1...3 { graph.add("m\(minute)", minutes: Int64(minute)) }
        let mail = session(db, account, graph)
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: mail)
        let first = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(first.messagesAdded == 3)
        func uid(_ id: String) throws -> Int64? {
            try db.query(sql: "SELECT uid FROM graph_messages WHERE graph_id = ?;", bindings: [id]).first?["uid"] as? Int64
        }
        let u1 = try #require(try uid("m1"))
        let u3 = try #require(try uid("m3"))
        #expect(u3 > u1)
        let before = try await mail.folderState(name: "INBOX")
        #expect(Int64(before.uidnext) == u3 + 1 && before.messages == 3)

        graph.add("m4", minutes: 4)
        graph.remove("m2")
        let state = try await mail.folderState(name: "INBOX")
        #expect(Int64(state.uidnext) == u3 + 2)
        let second = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(second.messagesAdded == 1 && second.messagesRemoved == 1)
        #expect(try uid("m4") == u3 + 1 && uid("m1") == u1)
        #expect(try db.query(sql: "SELECT uid FROM messages ORDER BY uid;").compactMap { $0["uid"] as? Int64 } == [u1, u3, u3 + 1])

        // An older page: mail the newest page did not reach gets UIDs below the lowest.
        graph.add("m0", minutes: 0)
        let older = try await mail.headers(folder: "INBOX", uidvalidity: state.uidvalidity, before: UInt32(u1), limit: 10)
        #expect(older.map(\.uid) == [UInt32(u1 - 1)])
        #expect(older.first?.from == "Ann <a@example.test>")
        await #expect(throws: PlatformError.self) {
            _ = try await mail.headers(folder: "INBOX", uidvalidity: state.uidvalidity &+ 1, before: UInt32(u1), limit: 10)
        }
    }

    /// Archived mail is found in Archive by its Message-ID, though 60 newer messages are there.
    @Test func aMovedMessageIsFoundByItsMessageID() async throws {
        let (db, profile, account) = try fixture()
        let graph = FakeGraph()
        graph.add("old", minutes: 1, subject: "Plan")
        for minute in 2...61 { graph.add("a\(minute)", minutes: Int64(minute), folder: "F-archive") }
        let mail = session(db, account, graph)
        let uid = try #require(try await mail.latestHeaders(folder: "INBOX", limit: 10).first?.uid)
        let inbox = try await mail.folderState(name: "INBOX")
        try await mail.archiveMessage(folder: "INBOX", uidvalidity: inbox.uidvalidity, uid: uid)
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: mail)
        try await coordinator.cacheMessage(folderName: "Archive", messageID: "<old@example.test>")
        let cached = try db.query(sql: "SELECT subject FROM messages WHERE header_message_id = '<old@example.test>';")
        #expect(cached.count == 1 && cached.first?["subject"] as? String == "Plan")
        let archive = try await mail.folderState(name: "Archive")
        #expect(try await mail.find(folder: "Archive", uidvalidity: archive.uidvalidity, messageID: "<it's@example.test>").isEmpty)
        #expect(graph.urls.last?.removingPercentEncoding?.contains("eq '<it''s@example.test>'") == true)
    }

    @Test func changesGoToTheMessagesGraphNames() async throws {
        let (db, _, account) = try fixture()
        let graph = FakeGraph()
        graph.add("m1", minutes: 1, subject: "Hello")
        graph.add("m2", minutes: 2)
        let mail = session(db, account, graph)
        let headers = try await mail.latestHeaders(folder: "INBOX", limit: 10)
        let state = try await mail.folderState(name: "INBOX")
        let first = try #require(headers.first { $0.messageId == nil && $0.subject == "Hello" })
        try await mail.setSeen(folder: "INBOX", uidvalidity: state.uidvalidity, uids: [first.uid])
        #expect(graph.message("m1")?.read == true)
        let detail = try await mail.fetchMessage(folder: "INBOX", uid: first.uid, uidvalidity: state.uidvalidity)
        #expect(detail.uid == first.uid && detail.subject == "Hello" && detail.textBody.contains("Body of m1"))
        try await mail.archiveMessage(folder: "INBOX", uidvalidity: state.uidvalidity, uid: first.uid)
        #expect(graph.message("m1")?.folder == "F-archive")
        // Gone from the folder: asked for by UID, it is not returned, and acting on it again fails.
        #expect(try await mail.fetchBatch(folder: "INBOX", uids: [first.uid]).isEmpty)
        await #expect(throws: PlatformError.self) {
            try await mail.setSeen(folder: "INBOX", uidvalidity: state.uidvalidity, uids: [first.uid])
        }
        let second = try #require(headers.first { $0.uid != first.uid })
        try await mail.deleteMessage(folder: "INBOX", uidvalidity: state.uidvalidity, uid: second.uid)
        #expect(graph.message("m2")?.folder == "F-trash")
        await #expect(throws: PlatformError.self) { try await mail.startIdle(folder: "INBOX") }
        #expect(mail.pollSeconds == 20)
    }

    @Test func allThatIsUnreadSinceADay() async throws {
        let (db, _, account) = try fixture()
        let graph = FakeGraph(), day: Int64 = 86_400_000, now: Int64 = 1_800_000_000_000
        graph.messages = [
            .init(id: "new", folder: "F-2025", ms: now), .init(id: "read", folder: "F-2025", ms: now - day, read: true),
            .init(id: "older", folder: "F-2025", ms: now - 9 * day), .init(id: "oldest", folder: "F-2025", ms: now - 60 * day),
        ]
        let mail = session(db, account, graph)
        let state = try await mail.folderState(name: "Archive/2025")
        let search = MailServerSearch(words: "", after: Date(timeIntervalSince1970: Double(now - 30 * day) / 1000), isUnread: true)
        let found = try await mail.search(folder: "Archive/2025", uidvalidity: state.uidvalidity, for: search, limit: 100)
        #expect(found.map(\.dateMs) == [now, now - 9 * day])
        // Unread mail without a day would be years of it: nothing is asked.
        let count = graph.requests.count
        #expect(try await mail.search(folder: "Archive/2025", uidvalidity: state.uidvalidity, for: .init(words: "", isUnread: true), limit: 100).isEmpty)
        #expect(graph.requests.count == count)
    }

    /// The foreground check is one delta request: the first starts the chain from a few minutes ago (one short page,
    /// not the whole folder) and cannot tell; each after says whether anything changed. A link Graph no longer knows
    /// cannot tell either, and the chain starts again.
    @Test func theInboxIsCheckedWithOneDeltaRequest() async throws {
        let (db, _, account) = try fixture()
        let graph = FakeGraph()
        let mail = session(db, account, graph)
        func last() -> String { graph.requests.last?.url ?? "" }
        #expect(await mail.changedSinceLastCheck(folder: "INBOX") == nil)
        #expect(last().contains("/messages/delta?$select=id&$filter=receivedDateTime%20ge%20"))
        #expect(await mail.changedSinceLastCheck(folder: "INBOX") == false)
        #expect(last().hasSuffix("$deltatoken=1"))
        graph.deltaChanges = ["m9"]
        #expect(await mail.changedSinceLastCheck(folder: "INBOX") == true)
        #expect(await mail.changedSinceLastCheck(folder: "INBOX") == false)
        graph.deltaGone = true
        #expect(await mail.changedSinceLastCheck(folder: "INBOX") == nil)
        graph.deltaGone = false
        #expect(await mail.changedSinceLastCheck(folder: "INBOX") == nil)
        #expect(last().contains("receivedDateTime"))
        #expect(await mail.changedSinceLastCheck(folder: "INBOX") == false)
        // Every delta request named the inbox, and nothing but ids was asked for.
        #expect(graph.requests.filter { $0.url.contains("/delta") }.allSatisfy { $0.url.contains("/mailFolders/F-inbox/messages/delta") })
    }

    /// A refused token is renewed once; the token goes to graph.microsoft.com only.
    @Test func aRefusedTokenIsRenewedOnce() async throws {
        let (db, _, account) = try fixture()
        let graph = FakeGraph()
        graph.refuseOnce = true
        let tokens = Tokens()
        _ = try await session(db, account, graph, tokens).listFolders()
        #expect(tokens.renewals == 1)
        #expect(graph.requests.first?.auth == "Bearer t0" && graph.requests.last?.auth == "Bearer t1")
        #expect(graph.urls.allSatisfy { $0.hasPrefix("https://graph.microsoft.com/v1.0/") })
        #expect(GraphMailSession.url("https://evil.example/v1.0/me") == nil)
        #expect(GraphMailSession.statusError(401, code: "x y", refusedReason: "r").reason == "r")
        #expect(GraphMailSession.statusError(429, code: "ApplicationThrottled", refusedReason: nil).message == "graph: status=429 code=ApplicationThrottled")
    }

    @Test func sendingGoesThroughSendMailWithTheBccRecipients() async throws {
        let graph = FakeGraph()
        let sender = GraphMailSender(http: graph) { _ in "t" }
        let message = OutgoingMailDTO(messageId: "<id@nexusmail.local>", to: "to@example.test", bcc: "hidden@example.test",
                                      subject: "Hi", text: "Body")
        let sent = try await sender.submit(from: "me@example.test", message: message)
        #expect(sent.outcome == .sent)
        let posted = try #require(graph.sentBodies.first)
        let decoded = try #require(Data(base64Encoded: posted))
        let document = String(decoding: decoded, as: UTF8.self)
        let bcc = document.components(separatedBy: "\r\n").first { $0.hasPrefix("Bcc:") }
        let from = document.components(separatedBy: "\r\n").first { $0.hasPrefix("From:") }
        #expect(bcc?.contains("hidden@example.test") == true && from?.contains("me@example.test") == true)

        graph.sendStatus = 403
        graph.sendError = "ErrorSendAsDenied"
        let denied = try await sender.submit(from: "me@example.test", message: message)
        #expect(denied.outcome == .permanent && denied.stage == "mail-from" && denied.smtpCode == 550)
        graph.sendStatus = 500
        graph.sendError = ""
        #expect(try await sender.submit(from: "me@example.test", message: message).outcome == .unknown)
        graph.sendStatus = 429
        #expect(try await sender.submit(from: "me@example.test", message: message).outcome == .retryable)
        // The wait Graph names goes with the result, for the outbox to keep to.
        graph.sendRetryAfter = "90"
        let throttled = try await sender.submit(from: "me@example.test", message: message)
        #expect(throttled.outcome == .retryable && throttled.retryAfterSeconds == 90)
        graph.sendRetryAfter = nil

        struct Offline: GraphHTTP {
            func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) { throw URLError(.notConnectedToInternet) }
        }
        let offline = try await GraphMailSender(http: Offline()) { _ in "t" }.submit(from: "me@example.test", message: message)
        #expect(offline.outcome == .retryable && offline.stage == "graph-connect")
    }

    // MARK: What the 2026-12-17 review reproduced

    /// R01: a subfolder or a standard folder Graph will not show does not keep the mailbox from opening.
    @Test func aFolderGraphWillNotShowDoesNotKeepTheMailboxShut() async throws {
        let (db, _, account) = try fixture()
        let graph = FakeGraph()
        graph.refused = ["/childFolders", "/mailFolders/archive"]
        let folders = try await session(db, account, graph).listFolders()
        #expect(folders.map(\.name).sorted() == ["Archive", "Deleted Items", "INBOX", "Sent Items"])
        #expect(folders.first { $0.name == "Archive" }?.attributes == [])
        // The list says that folders may be missing from it.
        #expect(folders.first { $0.name == "INBOX" }?.attributes == [FolderDTO.partialList])
    }

    private func uid(_ db: SQLiteDatabase, _ id: String) throws -> Int64? {
        try db.query(sql: "SELECT uid FROM graph_messages WHERE graph_id = ? AND gone = 0;", bindings: [id]).first?["uid"] as? Int64
    }

    private func cached(_ db: SQLiteDatabase) throws -> [String] {
        try db.query(sql: "SELECT subject FROM messages ORDER BY uid;").compactMap { $0["subject"] as? String }
    }

    /// R04: the newest message archived, then a new one: the new one gets a UID of its own, so the folder's UIDNEXT
    /// moves and nothing cached under the old UID (list row, body) is taken for it.
    @Test func aUIDIsNeverGivenToASecondMessage() async throws {
        let (db, profile, account) = try fixture()
        let graph = FakeGraph()
        graph.add("a", minutes: 1, subject: "A")
        let mail = session(db, account, graph)
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: mail)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        let a = try #require(try uid(db, "a"))
        let before = try await mail.folderState(name: "INBOX")
        try await mail.archiveMessage(folder: "INBOX", uidvalidity: before.uidvalidity, uid: UInt32(a))
        graph.add("b", minutes: 2, subject: "B")
        let after = try await mail.folderState(name: "INBOX")
        #expect(after.uidnext > before.uidnext)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        let b = try #require(try uid(db, "b"))
        #expect(b > a)
        #expect(try cached(db) == ["B"])
    }

    /// R04: a batch archive where one message had already left (404) and one moved: nothing fails, and the message
    /// that arrives next is listed as itself, never under the moved one's subject.
    @Test func aPartlyDoneMoveLeavesNoMessageUnderAnotherName() async throws {
        let (db, profile, account) = try fixture()
        let graph = FakeGraph()
        graph.add("a", minutes: 1, subject: "A")
        graph.add("b", minutes: 2, subject: "B")
        let mail = session(db, account, graph)
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: mail)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        let state = try await mail.folderState(name: "INBOX")
        graph.move("a", to: "F-trash")
        let uids = try [#require(try uid(db, "a")), #require(try uid(db, "b"))].map { UInt32($0) }
        try await mail.archiveMessages(folder: "INBOX", uidvalidity: state.uidvalidity, uids: uids)
        #expect(graph.message("a")?.folder == "F-trash" && graph.message("b")?.folder == "F-archive")
        graph.add("c", minutes: 3, subject: "C")
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try cached(db) == ["C"])
        #expect(try uid(db, "c").map { $0 > Int64(uids.max()!) } == true)
    }

    /// R18: a stale row acted on after another client filed the message elsewhere leaves it where it was filed, even
    /// should Graph pay the folder in the move's path no heed; one already in the destination counts as moved.
    @Test func aMoveLeavesAMessageFiledElsewhereWhereItIs() async throws {
        let (db, profile, account) = try fixture()
        let graph = FakeGraph()
        graph.ignoresFolderInPath = true
        graph.add("a", minutes: 1, subject: "A")
        graph.add("b", minutes: 2, subject: "B")
        graph.add("c", minutes: 3, subject: "C")
        let mail = session(db, account, graph)
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: mail)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        let state = try await mail.folderState(name: "INBOX")
        graph.move("a", to: "F-2025")
        graph.move("b", to: "F-archive")
        let uids = try ["a", "b", "c"].map { UInt32(try #require(try uid(db, $0))) }
        try await mail.deleteMessages(folder: "INBOX", uidvalidity: state.uidvalidity, uids: [uids[0]])
        try await mail.archiveMessages(folder: "INBOX", uidvalidity: state.uidvalidity, uids: [uids[1], uids[2]])
        #expect(graph.message("a")?.folder == "F-2025")
        #expect(graph.message("b")?.folder == "F-archive" && graph.message("c")?.folder == "F-archive")
        #expect(try uid(db, "a") == nil && uid(db, "b") == nil && uid(db, "c") == nil)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try cached(db).isEmpty)
    }

    /// A database a build with the first migration 21 already used: its UIDs seed the counters, so none is given again.
    @Test func mappingsFromBeforeTheCountersSeedThem() throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID(), account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health, receiving) VALUES (?, ?, 'outlook', 'ref', 'healthy', 'graph');",
                                bindings: [account.rawValue, profile.rawValue])
        try db.executeStatement(sql: "DELETE FROM graph_folders;")
        for (uid, ms) in [(1_000_000_000, 10), (1_000_000_004, 50), (999_999_998, 5)] {
            try db.executeStatement(sql: "INSERT INTO graph_messages (account_id, folder, uid, graph_id, received_ms) VALUES (?, 'F', ?, ?, ?);",
                                    bindings: [account.rawValue, Int64(uid), "id\(uid)", Int64(ms)])
        }
        let seed = try #require(MigrationRunner.allMigrations.first { $0.version == 22 }?.upSQL.last)
        try db.executeStatement(sql: seed)
        let row = try #require(try db.query(sql: "SELECT top_uid, bottom_uid, newest_ms FROM graph_folders WHERE folder = 'F';").first)
        #expect(row["top_uid"] as? Int64 == 1_000_000_004 && row["bottom_uid"] as? Int64 == 999_999_998 && row["newest_ms"] as? Int64 == 50)
    }

    /// R05: more new mail than a page came between two syncs: all of it is listed, none left in a gap.
    @Test func mailThatCameWhileAwayIsAllCaughtUp() async throws {
        let (db, profile, account) = try fixture()
        let graph = FakeGraph()
        for minute in 1...50 { graph.add("m\(minute)", minutes: Int64(minute), subject: "m\(minute)") }
        let mail = session(db, account, graph)
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: mail)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        for minute in 51...110 { graph.add("m\(minute)", minutes: Int64(minute), subject: "m\(minute)") }
        let state = try await mail.folderState(name: "INBOX")
        let second = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(second.messagesAdded == 60)
        #expect(try cached(db).count == 110)
        // UIDNEXT as read before the sync is where the sync left it: the next check sees no change.
        #expect(try await mail.folderState(name: "INBOX").uidnext == state.uidnext)
        let ordered = try db.query(sql: "SELECT m.subject FROM messages m ORDER BY m.uid DESC LIMIT 3;").compactMap { $0["subject"] as? String }
        #expect(ordered == ["m110", "m109", "m108"])
    }

    /// R06: the newest message leaves and the next older one moves up into the newest page: it is old mail, below
    /// every UID given, not new mail above them (rules and alerts act on UIDs above the last seen).
    @Test func olderMailMovingIntoViewIsNotNewMail() async throws {
        let (db, profile, account) = try fixture()
        let graph = FakeGraph()
        for minute in 1...51 { graph.add("m\(minute)", minutes: Int64(minute), subject: "m\(minute)") }
        let mail = session(db, account, graph)
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: mail)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try uid(db, "m1") == nil)
        let before = try await mail.folderState(name: "INBOX")
        graph.remove("m51")
        #expect(try await mail.folderState(name: "INBOX").uidnext == before.uidnext)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        let lowest = try db.query(sql: "SELECT MIN(uid) AS uid FROM graph_messages WHERE graph_id != 'm1';").first?["uid"] as? Int64
        let m1 = try #require(try uid(db, "m1"))
        #expect(m1 < lowest!)
    }

    /// A search found one of the mails that then move up into the newest page. It says nothing about the ones above it, which nobody has
    /// read yet: as new mail they would be announced.
    @Test func olderMailAboveAFoundOneIsNotNewMail() async throws {
        let (db, profile, account) = try fixture()
        let graph = FakeGraph()
        for minute in 1...60 { graph.add("m\(minute)", minutes: Int64(minute), subject: minute == 8 ? "Invoice" : "m\(minute)") }
        let mail = session(db, account, graph)
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: mail)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try await coordinator.searchServer(folderName: "INBOX", for: MailServerSearch(words: "Invoice"), limit: 10).count == 1)
        let before = try await mail.folderState(name: "INBOX")
        for id in ["m60", "m59", "m58"] { graph.remove(id) }
        #expect(try await mail.folderState(name: "INBOX").uidnext == before.uidnext)
        let summary = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(summary.headers.contains { $0.subject == "m9" } && summary.headers.allSatisfy { $0.uid < before.uidnext })
        // Read back past it, it stands among mail that was read, and mail moved in above it is new again.
        #expect(try await coordinator.syncOlder(folderName: "INBOX") == 7)
        graph.add("late", minutes: 57)
        #expect(try await mail.folderState(name: "INBOX").uidnext == before.uidnext + 1)
    }

    enum MovedMail: CaseIterable { case isHere, wasCountedByAnEarlierVersion, wasCountedAndIsGone }

    /// Mail moved in is numbered below all that was read, and stands at the end of the newest page. The folder is not read back to it:
    /// the next page would begin at its date and pass over everything here, and past two thousand of them came back empty, which says
    /// that the mailbox begins there. Where an earlier version left it so, it is put right, also once that mail has left again.
    @Test(arguments: MovedMail.allCases) func mailMovedInDoesNotEndTheMailbox(_ kind: MovedMail) async throws {
        let (db, profile, account) = try fixture()
        let graph = FakeGraph()
        for minute in 1...2300 { graph.add("m\(minute)", minutes: Int64(minute)) }
        let mail = session(db, account, graph)
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: mail)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        while try cached(db).count < 2100 { _ = try await coordinator.syncOlder(folderName: "INBOX", limit: 230) }
        let before = try place(db), count = try cached(db).count
        // The last of the fifty newest.
        graph.add("moved", minutes: 2251)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        let moved = try #require(try uid(db, "moved"))
        #expect(moved < before.pagedTo)
        #expect(try place(db) == before)
        if kind == .wasCountedAndIsGone {
            graph.remove("moved")
            _ = try await coordinator.syncFolder(folderName: "INBOX")
            #expect(try cached(db).count == count)
        }
        if kind != .isHere {
            try db.executeStatement(sql: "UPDATE folders SET paged_to_uid = ?, history_start = 1;", bindings: [moved])
            _ = try await coordinator.syncFolder(folderName: "INBOX")
            #expect(try !place(db).isWhole)
        }
        while try await coordinator.syncOlder(folderName: "INBOX", limit: 230) > 0 {}
        #expect(try cached(db).count == (kind == .wasCountedAndIsGone ? 2300 : 2301) && count < 2300)
        #expect(try place(db).isWhole)
        // Read to its beginning, it stays read.
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try place(db).isWhole)
    }

    private struct Place: Equatable { let pagedTo: Int64, isWhole: Bool }

    private func place(_ db: SQLiteDatabase) throws -> Place {
        let row = try #require(try db.query(sql: "SELECT paged_to_uid, history_start FROM folders;").first)
        return Place(pagedTo: try #require(row["paged_to_uid"] as? Int64), isWhole: row["history_start"] as? Int64 == 1)
    }

    /// Who archives everything has no mail left from the last page that was read. The place is put right all the same, and once: each time
    /// more the history of the mailbox would be fetched again.
    @Test func aPlaceIsPutRightOnceInAnEmptiedInbox() async throws {
        let (db, profile, account) = try fixture()
        let graph = FakeGraph()
        for minute in 1...60 { graph.add("m\(minute)", minutes: Int64(minute)) }
        let mail = session(db, account, graph)
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: mail)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try await coordinator.syncOlder(folderName: "INBOX") == 10)
        for minute in 1...60 { graph.remove("m\(minute)") }
        graph.add("moved", minutes: 40)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try cached(db).count == 1)
        let moved = try #require(try uid(db, "moved"))
        try db.executeStatement(sql: "UPDATE folders SET paged_to_uid = ?, history_start = 1;", bindings: [moved])
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        // The newest mail of the last page that was read, which is long gone.
        let last = try #require(try db.query(sql: "SELECT uid FROM graph_messages WHERE graph_id = 'm10';").first?["uid"] as? Int64)
        #expect(try place(db) == Place(pagedTo: last, isWhole: false))
        #expect(try await coordinator.syncOlder(folderName: "INBOX") == 0)
        let after = try place(db)
        #expect(after.isWhole)
        for _ in 1...2 {
            _ = try await coordinator.syncFolder(folderName: "INBOX")
            #expect(try place(db) == after)
        }
    }

    /// A folder nobody has opened is searched and nothing else: no newest page, and what is found stands below what is still to come.
    @Test func aFolderNeverOpenedIsSearchedByItself() async throws {
        let (db, profile, account) = try fixture()
        let graph = FakeGraph()
        for minute in 1...130 { graph.add("m\(minute)", minutes: Int64(minute), folder: "F-2025", subject: [30, 125].contains(minute) ? "Invoice" : "m\(minute)") }
        let mail = session(db, account, graph)
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: mail)
        #expect(try await coordinator.searchServer(folderName: "Archive/2025", for: MailServerSearch(words: "Invoice"), limit: 10).count == 2)
        #expect(try cached(db).count == 2)
        #expect(!graph.urls.contains { $0.contains("orderby") })
        // Opened later, it gets one page like any folder opened for the first time, and it is all above.
        let summary = try await coordinator.syncFolder(folderName: "Archive/2025")
        #expect(summary.headers.count == 50 && summary.messagesAdded == 49)
        #expect(try cached(db).count == 51)
        let found = try #require(try uid(db, "m125")), others = summary.headers.filter { $0.subject != "Invoice" }.map { Int64($0.uid) }
        #expect(others.allSatisfy { $0 >= GraphMailSession.firstUID } && found < GraphMailSession.firstUID)
        #expect(others == others.sorted(by: >))
        // And the pages back go on from there, with nothing between them left out.
        #expect(try await coordinator.syncOlder(folderName: "Archive/2025") == 50)
        // m30 is here already.
        #expect(try await coordinator.syncOlder(folderName: "Archive/2025") == 29)
        #expect(try await coordinator.syncOlder(folderName: "Archive/2025") == 0)
        #expect(try cached(db).count == 130)
    }

    /// A search found every mail of a folder. Opened after that it counts as read, and an old mail filed into it is old mail.
    @Test func aFolderFoundWholeIsReadOnceItIsOpened() async throws {
        let (db, profile, account) = try fixture()
        let graph = FakeGraph()
        for minute in 1...10 { graph.add("m\(minute)", minutes: Int64(minute), folder: "F-2025", subject: "Invoice") }
        let mail = session(db, account, graph)
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: mail)
        #expect(try await coordinator.searchServer(folderName: "Archive/2025", for: MailServerSearch(words: "Invoice"), limit: 20).count == 10)
        let before = try await coordinator.syncFolder(folderName: "Archive/2025")
        #expect(before.headers.count == 10 && before.messagesAdded == 0)
        let next = try await mail.folderState(name: "Archive/2025").uidnext
        graph.add("filed", minutes: -5, folder: "F-2025")
        #expect(try await mail.folderState(name: "Archive/2025").uidnext == next)
        _ = try await coordinator.syncFolder(folderName: "Archive/2025")
        #expect(try #require(try uid(db, "filed")) < GraphMailSession.firstUID)
        // Mail that is new still is.
        graph.add("new", minutes: 20, folder: "F-2025")
        #expect(try await mail.folderState(name: "Archive/2025").uidnext == next + 1)
    }

    @Test func aSearchIsWrittenInTheWordsOfEachServer() throws {
        let day = Date(timeIntervalSince1970: 1_762_000_200)  // 2025-11-01, 12:30 UTC
        let all = MailServerSearch(words: #" from:bo "a \ b" (x) "#, person: "ann@example.test", after: day, before: day.addingTimeInterval(86_400), isUnread: true)
        #expect(GraphMailSession.terms(of: all) == "from:bo a  b (x) participants:ann@example.test received>=2025-10-31 received<2025-11-04")
        #expect(EWSMailSession.terms(of: all) == #"from:bo "a \ b" (x) participants:"ann@example.test""#)
        #expect(GraphMailSession.terms(of: MailServerSearch(words: "合同")) == "合同" && EWSMailSession.terms(of: MailServerSearch(words: "合同")) == "合同")
        // An address that would end its value.
        #expect(GraphMailSession.terms(of: MailServerSearch(words: "", person: #"a@b.test" OR (x"#)) == "participants:a@b.testORx")
        #expect(EWSMailSession.terms(of: MailServerSearch(words: "", person: #"a@b.test" OR x"#)) == #"participants:"a@b.testORx""#)
        // Days or unread mail alone are nothing to ask for.
        #expect(GraphMailSession.terms(of: MailServerSearch(words: " ", after: day, isUnread: true)).isEmpty)
        let bridge = try #require(try JSONSerialization.jsonObject(with: Data(all.bridgeJSON.utf8)) as? [String: AnyHashable])
        #expect(bridge == ["words": #" from:bo "a \ b" (x) "#, "person": "ann@example.test", "after": "2025-11-01", "before": "2025-11-02", "unread": true, "larger": 0])
        #expect(try MailServerSearch(words: "x").bridgeJSON.contains("after") == false)
    }

    /// F-01: an older message moved in stands behind the newest page, where neither that page nor the one before the oldest read
    /// shows it. The folder then has more mail than numbers were given, and it is looked for; once.
    @Test(arguments: [false, true]) func olderMailMovedInIsFound(byHand: Bool) async throws {
        let (db, profile, account) = try fixture()
        let graph = FakeGraph()
        for minute in 1...160 { graph.add("m\(minute)", minutes: Int64(minute)) }
        graph.add("back", minutes: 90, folder: "F-trash")
        graph.add("ancient", minutes: -50, folder: "F-trash")
        let mail = session(db, account, graph)
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: mail)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try await coordinator.syncOlder(folderName: "INBOX") == 50)
        if byHand { try db.execute(sql: "UPDATE folders SET seen_messages = 1000;") }
        for id in ["back", "ancient"] { graph.move(id, to: "F-inbox") }
        let before = graph.urls.count
        if byHand {
            _ = try await coordinator.checkCachedMail(folderName: "INBOX")
        } else {
            let summary = try await coordinator.syncFolder(folderName: "INBOX")
            // Not among what is new.
            #expect(summary.headers.count == 50 && summary.messagesAdded == 0)
        }
        let row = try #require(try db.query(sql: """
            SELECT m.backfilled AS old FROM messages m JOIN graph_messages g ON g.uid = m.uid WHERE g.graph_id = 'back';
            """).first)
        #expect(row["old"] as? Int64 == 1)
        // What is older than all that was read comes with its page, as before.
        #expect(try uid(db, "ancient") == nil && cached(db).count == 101)
        #expect(graph.urls[before...].contains { $0.contains("ge%20") })
        let asked = graph.urls.count
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(!graph.urls[asked...].contains { $0.contains("ge%20") })
        #expect(try cached(db).count == 101)
    }

    /// R10: a page further back goes on past mail received in the same second, and past an anchor that left.
    @Test func pagingGoesOnPastSameSecondMailAndAMovedAnchor() async throws {
        let (db, profile, account) = try fixture()
        let graph = FakeGraph()
        for index in 0..<71 { graph.add(String(format: "s%02d", index), minutes: 0) }
        let mail = session(db, account, graph)
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: mail)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try await coordinator.syncOlder(folderName: "INBOX") == 21)
        #expect(try await coordinator.syncOlder(folderName: "INBOX") == 0)
        #expect(try cached(db).count == 71)

        let (db2, profile2, account2) = try fixture()
        let spread = FakeGraph()
        for minute in 1...150 { spread.add("m\(minute)", minutes: Int64(minute)) }
        let mail2 = session(db2, account2, spread)
        let coordinator2 = SyncCoordinator(db: db2, profileId: profile2, accountId: account2, session: mail2)
        _ = try await coordinator2.syncFolder(folderName: "INBOX")
        #expect(try await coordinator2.syncOlder(folderName: "INBOX") == 50)
        // The oldest message read (the paging anchor) is archived; the next page still comes.
        let state = try await mail2.folderState(name: "INBOX")
        let anchor = try #require(try uid(db2, "m51"))
        try await mail2.archiveMessage(folder: "INBOX", uidvalidity: state.uidvalidity, uid: UInt32(anchor))
        #expect(try await coordinator2.syncOlder(folderName: "INBOX") == 50)
    }

    /// R19: a folder emptied in another client is emptied here too, once the server counts nothing in it.
    @Test func aFolderEmptiedElsewhereLeavesNothingCached() async throws {
        let (db, profile, account) = try fixture()
        let graph = FakeGraph()
        for minute in 1...3 { graph.add("m\(minute)", minutes: Int64(minute)) }
        let coordinator = SyncCoordinator(db: db, profileId: profile, accountId: account, session: session(db, account, graph))
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        for minute in 1...3 { graph.remove("m\(minute)") }
        let emptied = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(emptied.messagesRemoved == 3)
        #expect(try cached(db).isEmpty)
    }

    /// R11: one request of a batch throttled is sent again after the wait Graph asked for; the others stand.
    @Test func aThrottledRequestInABatchIsSentAgain() async throws {
        let (db, _, account) = try fixture()
        let graph = FakeGraph()
        graph.add("qa", minutes: 1)
        graph.add("qb", minutes: 2)
        let mail = session(db, account, graph)
        let headers = try await mail.latestHeaders(folder: "INBOX", limit: 10)
        let state = try await mail.folderState(name: "INBOX")
        graph.throttled = ["qa"]
        try await mail.setSeen(folder: "INBOX", uidvalidity: state.uidvalidity, uids: headers.map(\.uid))
        #expect(graph.message("qa")?.read == true && graph.message("qb")?.read == true)
        #expect(graph.urls.filter { $0.hasSuffix("/$batch") }.count == 3)
    }

    /// R14: closing the session ends a request under way, and nothing after it is accepted.
    @Test func closingTheSessionEndsWhatIsUnderWay() async throws {
        struct Stalled: GraphHTTP {
            func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
                try await Task.sleep(for: .seconds(30))
                throw URLError(.timedOut)
            }
        }
        let (db, _, account) = try fixture()
        let mail = GraphMailSession(db: db, accountID: account.rawValue, http: Stalled()) { _ in "t" }
        let listing = Task { try await mail.listFolders() }
        try await Task.sleep(for: .milliseconds(50))
        let started = ContinuousClock.now
        try await mail.disconnect()
        do {
            _ = try await listing.value
            Issue.record("a closed session answered")
        } catch let error as PlatformError {
            #expect(error.message == "graph: the session was closed")
        }
        #expect(ContinuousClock.now - started < .seconds(5))
    }

    /// R12: what each way a send can end means for the outbox.
    @Test func aSendIsCalledSentOnlyWhenGraphAcceptedIt() async throws {
        let message = OutgoingMailDTO(messageId: "<id@nexusmail.local>", to: "to@example.test", subject: "Hi", text: "Body")
        let graph = FakeGraph()
        graph.sendStatus = 200
        #expect(try await GraphMailSender(http: graph) { _ in "t" }.submit(from: "me@example.test", message: message).outcome == .unknown)
        graph.sendStatus = 503
        #expect(try await GraphMailSender(http: graph) { _ in "t" }.submit(from: "me@example.test", message: message).outcome == .retryable)
        // No token for want of a network: nothing was sent, so it is retried.
        let noToken = try await GraphMailSender(http: graph) { _ in
            throw PlatformError(code: .capacityUnavailable, message: "The sign-in service could not be reached")
        }.submit(from: "me@example.test", message: message)
        #expect(noToken.outcome == .retryable && noToken.stage == "graph-connect")
        let refused = try await GraphMailSender(http: graph) { _ in
            throw PlatformError(code: .authenticationRequired, message: "Sign-in expired")
        }.submit(from: "me@example.test", message: message)
        #expect(refused.outcome == .permanent && refused.stage == "graph-auth")
        // Cancelled once the request was handed over: it may have gone, so it is not sent again by itself.
        struct Cancelled: GraphHTTP {
            func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) { throw CancellationError() }
        }
        #expect(try await GraphMailSender(http: Cancelled()) { _ in "t" }.submit(from: "me@example.test", message: message).outcome == .unknown)
    }

    /// R16: a message over sendMail's 4 MB goes as a draft without its attachments, a small attachment added in one
    /// request, a large one through an upload session (which never gets the Graph token), then the draft sent.
    @Test func aLargeMessageGoesAsADraftWithItsAttachmentsAdded() async throws {
        let folder = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: folder) }
        let large = folder.appendingPathComponent("photo.jpg")
        try Data(repeating: 7, count: 7 << 20).write(to: large)
        let small = folder.appendingPathComponent("note.txt")
        try Data("hello".utf8).write(to: small)
        let message = OutgoingMailDTO(
            messageId: "<big@nexusmail.local>", to: "to@example.test", bcc: "hidden@example.test", subject: "Photo", text: "See",
            attachments: [
                OutgoingAttachmentDTO(path: large.path, filename: "photo.jpg", contentType: "image/jpeg"),
                OutgoingAttachmentDTO(path: small.path, filename: "note.txt", contentType: "text/plain"),
            ]
        )
        let graph = FakeGraph()
        let sent = try await GraphMailSender(http: graph) { _ in "t" }.submit(from: "me@example.test", message: message)
        #expect(sent.outcome == .sent)
        #expect(graph.sentBodies.isEmpty && graph.drafts.count == 1 && graph.draftsSent == 1 && graph.draftsDeleted == 0)
        let document = String(decoding: try #require(Data(base64Encoded: graph.drafts[0])), as: UTF8.self)
        #expect(document.contains("hidden@example.test") && !document.contains("photo.jpg"))
        #expect((graph.draftPatches.first?["bccRecipients"] as? [[String: Any]])?.count == 1)
        #expect(graph.attached.map { $0["name"] as? String } == ["note.txt"])
        #expect(graph.uploads.map(\.range) == ["bytes 0-3145727/7340032", "bytes 3145728-6291455/7340032", "bytes 6291456-7340031/7340032"])
        #expect(graph.uploads.allSatisfy { $0.auth == nil })

        // Refused before the send: the draft is deleted, and the send is not taken for done.
        graph.sendStatus = 403
        let refused = try await GraphMailSender(http: graph) { _ in "t" }.submit(from: "me@example.test", message: message)
        #expect(refused.outcome == .permanent && graph.draftsDeleted == 1)
    }
}
