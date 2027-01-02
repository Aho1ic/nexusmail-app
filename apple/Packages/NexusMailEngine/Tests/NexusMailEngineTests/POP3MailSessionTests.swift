import Foundation
import Testing
import NexusCore
import NexusPersistence
@testable import NexusMailEngine

/// A POP3 maildrop: messages in arrival order, deletions that take effect only at QUIT, and every command recorded.
final class FakePOP3: POP3Connector, @unchecked Sendable {
    struct Message { var uidl: String; var raw: String }

    private let lock = NSLock()
    private var _messages: [Message] = []
    private var _commands: [String] = []
    var capabilities = POP3Capabilities()
    var failConnect = false
    var failQuit = false
    /// What the server will not give the header of, will not give at all, and will not delete.
    var headerless: Set<String> = [], unreadable: Set<String> = [], undeletable: Set<String> = []

    var messages: [Message] {
        get { lock.withLock { _messages } }
        set { lock.withLock { _messages = newValue } }
    }
    var commands: [String] { lock.withLock { _commands } }

    func record(_ command: String) { lock.withLock { _commands.append(command) } }
    func clearCommands() { lock.withLock { _commands.removeAll() } }

    func add(_ uidl: String, subject: String? = nil, body: String = "hello") {
        let subject = subject ?? "Subject \(uidl)"
        let raw = "From: Ann <ann@example.test>\r\nTo: me@example.test\r\nSubject: \(subject)\r\nMessage-ID: <\(uidl)@example.test>\r\nDate: Mon, 14 Dec 2026 08:00:00 +0000\r\n\r\n\(body)\r\n"
        messages.append(Message(uidl: uidl, raw: raw))
    }

    func connect() async throws -> any POP3Connection {
        record("CONNECT")
        if failConnect { throw PlatformError(code: .capacityUnavailable, message: "temporary: POP3 pass: temporary [IN-USE]") }
        return FakePOP3Connection(server: self, snapshot: messages, capabilities: capabilities)
    }

    func commit(deleting uidls: Set<String>) {
        lock.withLock { _messages.removeAll { uidls.contains($0.uidl) } }
    }
}

actor FakePOP3Connection: POP3Connection {
    nonisolated let capabilities: POP3Capabilities
    private let server: FakePOP3
    private let snapshot: [FakePOP3.Message]
    private var marked: Set<String> = []

    init(server: FakePOP3, snapshot: [FakePOP3.Message], capabilities: POP3Capabilities) {
        self.server = server
        self.snapshot = snapshot
        self.capabilities = capabilities
    }

    private func number(of uidl: String) -> Int? {
        snapshot.firstIndex(where: { $0.uidl == uidl }).map { $0 + 1 }
    }

    func list() async throws -> [POP3Listing] {
        server.record("LIST")
        return snapshot.enumerated().compactMap { index, message in
            marked.contains(message.uidl) ? nil : POP3Listing(n: index + 1, uidl: message.uidl, size: Int64(message.raw.utf8.count))
        }
    }

    func headers(_ requests: [POP3HeaderRequest]) async throws -> [MessageHeaderDTO] {
        requests.compactMap { request in
            server.record("TOP \(request.n)")
            guard number(of: request.uidl) == request.n else { return nil }
            if server.headerless.contains(request.uidl) {
                return MessageHeaderDTO(uid: request.uid, from: "", subject: "", dateMs: 0, sizeBytes: request.size)
            }
            let lines = snapshot[request.n - 1].raw.components(separatedBy: "\r\n")
            let subject = lines.first { $0.hasPrefix("Subject: ") }.map { String($0.dropFirst(9)) } ?? ""
            let messageID = lines.first { $0.hasPrefix("Message-ID: ") }.map { String($0.dropFirst(12)) }
            let dateMs: Int64 = lines.contains { $0.hasPrefix("Date: ") } ? 1_797_235_200_000 : 0
            return MessageHeaderDTO(uid: request.uid, messageId: messageID, from: "Ann <ann@example.test>",
                                    subject: subject, dateMs: dateMs, sizeBytes: request.size, to: ["me@example.test"])
        }
    }

    func retrieve(n: Int, uidl: String, to destination: URL) async throws -> Int64 {
        server.record("RETR \(n)")
        guard number(of: uidl) == n, !marked.contains(uidl) else {
            throw PlatformError(code: .revisionConflict, message: "mismatch: POP3 uidl: mismatch")
        }
        if server.unreadable.contains(uidl) { throw PlatformError(code: .unknown, message: "refused: POP3 retr: refused") }
        let data = Data(snapshot[n - 1].raw.utf8)
        try data.write(to: destination)
        return Int64(data.count)
    }

    func delete(_ items: [(n: Int, uidl: String)]) async throws -> (marked: [String], missing: [String]) {
        var done: [String] = [], missing: [String] = []
        for item in items {
            if server.undeletable.contains(item.uidl) {
                server.record("DELE \(item.n)")
            } else if number(of: item.uidl) == item.n, !marked.contains(item.uidl) {
                server.record("DELE \(item.n)")
                marked.insert(item.uidl)
                done.append(item.uidl)
            } else {
                missing.append(item.uidl)
            }
        }
        return (done, missing)
    }

    func quit() async throws {
        server.record("QUIT")
        if server.failQuit { throw PlatformError(code: .capacityUnavailable, message: "temporary: POP3 quit: temporary") }
        server.commit(deleting: marked)
    }

    func close() async {
        server.record("CLOSE")
    }
}

/// A clock the test moves.
final class TestClock: @unchecked Sendable {
    private let lock = NSLock()
    private var current = Date(timeIntervalSince1970: 1_797_235_200)
    var now: Date { lock.withLock { current } }
    func advance(_ seconds: TimeInterval) { lock.withLock { current = current.addingTimeInterval(seconds) } }
}

struct POP3MailSessionTests {
    private struct Fixture {
        let db: SQLiteDatabase
        let account: AccountID
        let server: FakePOP3
        let raw: URL
        let clock: TestClock
    }

    private func fixture() throws -> Fixture {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID(), account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health, receiving) VALUES (?, ?, 'imap', 'ref', 'healthy', 'pop3');",
                                bindings: [account.rawValue, profile.rawValue])
        let raw = FileManager.default.temporaryDirectory.appendingPathComponent("pop3-\(UUID().uuidString)", isDirectory: true)
        return Fixture(db: db, account: account, server: FakePOP3(), raw: raw, clock: TestClock())
    }

    private func session(_ f: Fixture, keepOnServer: Bool = false) -> POP3MailSession {
        let clock = f.clock
        return POP3MailSession(db: f.db, accountID: f.account.rawValue, connector: f.server, rawDirectory: f.raw,
                               keepOnServer: keepOnServer, now: { clock.now })
    }

    private func pending(_ f: Fixture) throws -> [String] {
        try f.db.query(sql: "SELECT uidl FROM pop3_pending_deletes;").compactMap { $0["uidl"] as? String }
    }

    @Test func firstCheckBringsInTheNewestHeadersOnly() async throws {
        let f = try fixture()
        for index in 1...60 { f.server.add("u\(index)") }
        let mail = session(f)
        let state = try await mail.folderState(name: "INBOX")
        let headers = try await mail.latestHeaders(folder: "INBOX", limit: 100)
        #expect(headers.count == 50)
        #expect(headers.first?.subject == "Subject u60")
        #expect(headers.last?.subject == "Subject u11")
        // Newest first, the newest with the highest UID; UIDNEXT is past it.
        #expect(headers.first!.uid > headers.last!.uid)
        #expect(state.uidnext == headers.first!.uid + 1)
        #expect(state.messages == 50)
        // The first check downloads no bodies, and logs out.
        #expect(!f.server.commands.contains { $0.hasPrefix("RETR") })
        #expect(f.server.commands.last == "QUIT")
    }

    @Test func newMailGetsHigherUIDsAndIsDownloadedWhole() async throws {
        let f = try fixture()
        f.server.add("a")
        let mail = session(f)
        _ = try await mail.folderState(name: "INBOX")
        let before = try await mail.latestHeaders(folder: "INBOX", limit: 10)
        f.server.add("b")
        f.clock.advance(60)
        let changed = await mail.changedSinceLastCheck(folder: "INBOX")
        #expect(changed == true)
        let after = try await mail.latestHeaders(folder: "INBOX", limit: 10)
        #expect(after.count == 2)
        #expect(after[0].subject == "Subject b" && after[0].uid > before[0].uid)
        #expect(FileManager.default.fileExists(atPath: f.raw.appendingPathComponent("\(after[0].uid).eml").path))
        // Nothing new: unchanged, and the same UIDs.
        f.clock.advance(60)
        #expect(await mail.changedSinceLastCheck(folder: "INBOX") == false)
        #expect(try await mail.latestHeaders(folder: "INBOX", limit: 10).map(\.uid) == after.map(\.uid))
    }

    /// Beside the time the sender's clock gave a mail stands the one at which it came, as the Go engine reads it and in what is kept.
    @Test func theTimeOfArrivalIsKept() async throws {
        let f = try fixture()
        f.server.add("a")
        // Read from the original, since the server does not give the header by itself.
        f.server.headerless = ["a"]
        f.server.messages[0].raw = "Received: from mx by pop; Mon, 14 Dec 2026 07:55:00 +0000\r\n" + f.server.messages[0].raw
        let mail = session(f)
        _ = try await mail.folderState(name: "INBOX")
        let header = try #require(try await mail.latestHeaders(folder: "INBOX", limit: 10).first)
        #expect(header.dateMs == 1_797_235_200_000 && header.arrivedMs == 1_797_234_900_000 && header.arrivalMs == 1_797_234_900_000)
    }

    /// What a header says of receipts goes with it into what is kept, whether the server gave it or it was read from the original.
    @Test func whatAHeaderSaysOfReceiptsIsKept() async throws {
        let f = try fixture()
        f.server.add("asks")
        f.server.add("report")
        f.server.headerless = ["asks", "report"]
        f.server.messages[0].raw = "Disposition-Notification-To: Ann <Ann@example.test>\r\n" + f.server.messages[0].raw
        f.server.messages[1].raw = "Content-Type: multipart/report; report-type=disposition-notification; boundary=b\r\n" + f.server.messages[1].raw
        let mail = session(f)
        _ = try await mail.folderState(name: "INBOX")
        let headers = try await mail.latestHeaders(folder: "INBOX", limit: 10).sorted { $0.uid < $1.uid }
        #expect(headers.map(\.asksReceipt) == [["ann@example.test"], []] && headers.map(\.report) == ["", "receipt"])
        #expect(headers.map(\.category) == ["", "notification"])
    }

    /// An earlier version kept a header it could not read. It is read once more, and then not again, whatever it says.
    @Test func aGarbledHeaderIsReadOnceMore() async throws {
        let f = try fixture()
        f.server.add("a", subject: "账单")
        f.server.add("b", subject: "\u{FFFD}")
        let mail = session(f)
        _ = try await mail.folderState(name: "INBOX")
        try f.db.execute(sql: """
            UPDATE pop3_messages SET header_json = '{"uid":' || uid || ',"from":"","subject":"' || char(65533) || '","dateMs":1,"flags":[],"sizeBytes":1}';
            """)
        #expect(try await mail.latestHeaders(folder: "INBOX", limit: 10).allSatisfy { $0.from.isEmpty })
        for asked in [2, 0] {
            f.clock.advance(120)
            f.server.clearCommands()
            _ = try await mail.folderState(name: "INBOX")
            #expect(f.server.commands.filter { $0.hasPrefix("TOP") }.count == asked)
        }
        let headers = try await mail.latestHeaders(folder: "INBOX", limit: 10)
        #expect(Set(headers.map(\.subject)) == ["账单", "\u{FFFD}"] && headers.allSatisfy { $0.from == "Ann <ann@example.test>" })
    }

    /// The server refuses the second read for a moment: "（读不到这封邮件的标题）" stood in place of what could be read of the header, and
    /// for good.
    @Test func aGarbledHeaderStaysUntilThereIsABetterOne() async throws {
        let f = try fixture()
        f.server.add("a", subject: "账单 1234")
        let mail = session(f)
        _ = try await mail.folderState(name: "INBOX")
        try f.db.execute(sql: """
            UPDATE pop3_messages SET header_json = '{"uid":' || uid || ',"messageId":"<a@example.test>","from":"","subject":"' || char(65533, 65533)
                || ' 1234","dateMs":1,"flags":[],"sizeBytes":1}';
            """)
        (f.server.headerless, f.server.unreadable) = (["a"], ["a"])
        func check() async throws -> MessageHeaderDTO? {
            f.clock.advance(120)
            f.server.clearCommands()
            _ = try await mail.folderState(name: "INBOX")
            return try await mail.latestHeaders(folder: "INBOX", limit: 10).first
        }
        let stored = try f.db.query(sql: "SELECT header_json FROM pop3_messages;").first?["header_json"] as? String ?? ""
        for time in 1...POP3MailSession.keptTries + 2 {
            let header = try await check()
            #expect(header?.subject == "\u{FFFD}\u{FFFD} 1234" && header?.messageId == "<a@example.test>")
            #expect(f.server.commands.filter { $0.hasPrefix("TOP") }.count == (time <= POP3MailSession.keptTries ? 1 : 0))
            #expect(!f.server.commands.contains { $0.hasPrefix("RETR") })
        }
        #expect(try f.db.query(sql: "SELECT message_id FROM pop3_messages;").first?["message_id"] as? String == "<a@example.test>")
        try f.db.executeStatement(sql: "UPDATE pop3_messages SET header_json = ?;", bindings: [stored])
        _ = try await check()
        (f.server.headerless, f.server.unreadable) = ([], [])
        #expect(try await check()?.subject == "账单 1234")
        _ = try await check()
        #expect(!f.server.commands.contains { $0.hasPrefix("TOP") })
        // Nor does it take the place of anything in the list, and any title takes its own.
        #expect(!SyncCoordinator.isBetter(POP3MailSession.unreadTitle, than: "\u{FFFD}") && !SyncCoordinator.isBetter(POP3MailSession.unreadTitle, than: ""))
        #expect(SyncCoordinator.isBetter("账单", than: POP3MailSession.unreadTitle))
    }

    /// The monitor asks whether anything changed and, when that cannot be told, where the inbox stands. A server that
    /// refused the first login is not sent a second one for that; the next check, or a forced one, logs in again.
    @Test func aRefusedLoginIsNotRepeatedForTheSameCheck() async throws {
        let f = try fixture()
        f.server.add("a")
        let mail = session(f)
        _ = try await mail.folderState(name: "INBOX")
        f.clock.advance(120)
        f.server.clearCommands()
        f.server.failConnect = true
        #expect(await mail.changedSinceLastCheck(folder: "INBOX") == nil)
        await #expect(throws: PlatformError.self) { try await mail.folderState(name: "INBOX") }
        #expect(f.server.commands == ["CONNECT"])
        #expect(await mail.changedSinceLastCheck(folder: "INBOX") == nil)
        #expect(f.server.commands == ["CONNECT", "CONNECT"])
        f.clock.advance(120)
        f.server.failConnect = false
        #expect(try await mail.folderState(name: "INBOX").messages == 1)
    }

    /// All mail that came since the last check is listed, over the one login of the check; only the newest is downloaded.
    @Test(arguments: [120, 700]) func allThatCameWhileAwayIsListed(count: Int) async throws {
        let f = try fixture()
        for index in 1...55 { f.server.add("old\(index)") }
        let profile = try #require(f.db.query(sql: "SELECT id FROM profiles;").first?["id"] as? String)
        func sync() async throws -> SyncSummary {
            f.clock.advance(60)
            return try await SyncCoordinator(db: f.db, profileId: ProfileID(rawValue: profile), accountId: f.account, session: session(f))
                .syncFolder(folderName: "INBOX")
        }
        _ = try await sync()
        for index in 1...count { f.server.add("new\(index)") }
        f.server.clearCommands()
        let summary = try await sync()
        #expect(summary.messagesAdded == count)
        #expect(Set(summary.headers.map(\.subject)).isSuperset(of: (1...count).map { "Subject new\($0)" }))
        #expect(f.server.commands.filter { $0 == "CONNECT" }.count == 1)
        #expect(f.server.commands.filter { $0.hasPrefix("RETR") }.count == min(count, POP3MailSession.catchUpLimit))
        #expect(try await sync().messagesAdded == 0)
        #expect(try f.db.query(sql: "SELECT COUNT(*) AS n FROM messages;").first?["n"] as? Int64 == Int64(50 + count))
    }

    @Test func mailThatLeftTheServerStaysAndOpensFromThisDevice() async throws {
        let f = try fixture()
        f.server.add("a")
        let mail = session(f)
        _ = try await mail.folderState(name: "INBOX")
        f.server.add("b", body: "kept here")
        f.clock.advance(60)
        _ = try await mail.folderState(name: "INBOX")
        let b = try #require(try await mail.latestHeaders(folder: "INBOX", limit: 10).first)
        // Another client took both and deleted them.
        f.server.messages = []
        f.clock.advance(60)
        let state = try await mail.folderState(name: "INBOX")
        #expect(state.messages == 2)
        let detail = try await mail.fetchMessage(folder: "INBOX", uid: b.uid, uidvalidity: state.uidvalidity)
        #expect(detail.textBody.contains("kept here"))
        // "a" came in with the first check, headers only: its body is gone with the server's copy.
        let a = try #require(try await mail.latestHeaders(folder: "INBOX", limit: 10).last)
        await #expect(throws: PlatformError.self) { try await mail.fetchMessage(folder: "INBOX", uid: a.uid, uidvalidity: state.uidvalidity) }
    }

    @Test func flagsChangeOnThisDeviceOnly() async throws {
        let f = try fixture()
        f.server.add("a")
        let mail = session(f)
        let state = try await mail.folderState(name: "INBOX")
        let a = try #require(try await mail.latestHeaders(folder: "INBOX", limit: 1).first)
        f.server.clearCommands()
        try await mail.setSeen(folder: "INBOX", uidvalidity: state.uidvalidity, uids: [a.uid])
        try await mail.setFlagged(folder: "INBOX", uidvalidity: state.uidvalidity, uids: [a.uid], flagged: true)
        #expect(f.server.commands.isEmpty)
        let flags = try #require(try await mail.fetchBatch(folder: "INBOX", uids: [a.uid]).first).flags
        #expect(flags.contains("\\Seen") && flags.contains("\\Flagged"))
        await #expect(throws: PlatformError.self) { try await mail.setSeen(folder: "INBOX", uidvalidity: state.uidvalidity, uids: [a.uid, 7]) }
    }

    @Test func deleteMovesToTrashAndDeletesOnTheServer() async throws {
        let f = try fixture()
        f.server.add("a", body: "first")
        f.server.add("b")
        let mail = session(f)
        let state = try await mail.folderState(name: "INBOX")
        let a = try #require(try await mail.latestHeaders(folder: "INBOX", limit: 10).last)
        f.server.clearCommands()
        try await mail.deleteMessages(folder: "INBOX", uidvalidity: state.uidvalidity, uids: [a.uid])
        // Downloaded before the DELE (small, not here yet), then deleted and committed.
        let commands = f.server.commands
        #expect(commands.firstIndex(of: "RETR 1")! < commands.firstIndex(of: "DELE 1")!)
        #expect(commands.last == "QUIT")
        #expect(f.server.messages.map(\.uidl) == ["b"])
        #expect(try pending(f).isEmpty)
        #expect(try await mail.latestHeaders(folder: "INBOX", limit: 10).map(\.subject) == ["Subject b"])
        let trash = try await mail.latestHeaders(folder: "Trash", limit: 10)
        #expect(trash.map(\.uid) == [a.uid])
        // Trash still opens it.
        #expect(try await mail.fetchMessage(folder: "Trash", uid: a.uid, uidvalidity: state.uidvalidity).textBody.contains("first"))
        // Deleting in Trash removes it from the device for good.
        try await mail.deleteMessages(folder: "Trash", uidvalidity: state.uidvalidity, uids: [a.uid])
        #expect(try await mail.latestHeaders(folder: "Trash", limit: 10).isEmpty)
        #expect(!FileManager.default.fileExists(atPath: f.raw.appendingPathComponent("\(a.uid).eml").path))
    }

    @Test func aDeleteThatCannotReachTheServerIsSentByTheNextCheck() async throws {
        let f = try fixture()
        f.server.add("a")
        let mail = session(f)
        let state = try await mail.folderState(name: "INBOX")
        let a = try #require(try await mail.latestHeaders(folder: "INBOX", limit: 1).first)
        f.server.failQuit = true
        try await mail.deleteMessages(folder: "INBOX", uidvalidity: state.uidvalidity, uids: [a.uid])
        // QUIT failed: the server kept it, and the DELE waits.
        #expect(f.server.messages.count == 1)
        #expect(try pending(f) == ["a"])
        f.server.failQuit = false
        f.clock.advance(60)
        _ = try await mail.folderState(name: "INBOX")
        #expect(f.server.messages.isEmpty)
        #expect(try pending(f).isEmpty)
        // It is not brought back as new mail.
        #expect(try await mail.latestHeaders(folder: "INBOX", limit: 10).isEmpty)
    }

    /// F-02: one message the server will not show or not delete used to end every check of the mailbox.
    @Test func aRefusedMessageDoesNotStopTheMailbox() async throws {
        let f = try fixture()
        for uidl in ["a", "b", "c"] { f.server.add(uidl) }
        (f.server.headerless, f.server.unreadable, f.server.undeletable) = (["a", "b"], ["b"], ["c"])
        let mail = session(f)
        let state = try await mail.folderState(name: "INBOX")
        let headers = try await mail.latestHeaders(folder: "INBOX", limit: 10)
        #expect(headers.count == 3 && headers[0].subject == "Subject c")
        // Of one it gives the message all the same; of the other nothing, and that is said. Neither is asked for again.
        #expect(headers[1].subject == String(localized: "（读不到这封邮件的标题）") && headers[2].subject == "Subject a")
        try await mail.deleteMessages(folder: "INBOX", uidvalidity: state.uidvalidity, uids: [headers[0].uid])
        f.server.clearCommands()
        f.server.add("d")
        f.clock.advance(60)
        #expect(await mail.changedSinceLastCheck(folder: "INBOX") == true)
        #expect(try await mail.latestHeaders(folder: "INBOX", limit: 10).map(\.subject).first == "Subject d")
        #expect(f.server.commands.filter { $0.hasPrefix("TOP") } == ["TOP 4"] && f.server.commands.last == "QUIT")
        // The deletion waits, and goes out once the server takes it.
        #expect(try pending(f) == ["c"])
        f.server.undeletable = []
        f.clock.advance(60)
        _ = try await mail.folderState(name: "INBOX")
        #expect(try pending(f).isEmpty && f.server.messages.map(\.uidl) == ["a", "b", "d"])
        // "Download all old mail" comes to its end without it.
        #expect(try await mail.downloadOlder().isComplete)
    }

    @Test func puttingBackFromTrashBeforeTheDeleteKeepsTheServerCopy() async throws {
        let f = try fixture()
        f.server.add("a")
        let mail = session(f)
        let state = try await mail.folderState(name: "INBOX")
        let a = try #require(try await mail.latestHeaders(folder: "INBOX", limit: 1).first)
        f.server.failConnect = true
        try await mail.deleteMessages(folder: "INBOX", uidvalidity: state.uidvalidity, uids: [a.uid])
        #expect(try pending(f) == ["a"])
        try await mail.moveMessages(folder: "Trash", uidvalidity: state.uidvalidity, uids: [a.uid], to: "INBOX")
        #expect(try pending(f).isEmpty)
        f.server.failConnect = false
        f.clock.advance(60)
        _ = try await mail.folderState(name: "INBOX")
        #expect(f.server.messages.count == 1)
        #expect(!f.server.commands.contains { $0.hasPrefix("DELE") })
    }

    @Test func keepingMailOnTheServerSendsNoDelete() async throws {
        let f = try fixture()
        f.server.add("a")
        let mail = session(f, keepOnServer: true)
        let state = try await mail.folderState(name: "INBOX")
        let a = try #require(try await mail.latestHeaders(folder: "INBOX", limit: 1).first)
        try await mail.deleteMessages(folder: "INBOX", uidvalidity: state.uidvalidity, uids: [a.uid])
        f.clock.advance(60)
        _ = try await mail.folderState(name: "INBOX")
        #expect(!f.server.commands.contains { $0.hasPrefix("DELE") })
        #expect(f.server.messages.count == 1)
        // Still on the server, still not brought back.
        #expect(try await mail.latestHeaders(folder: "INBOX", limit: 10).isEmpty)
    }

    @Test func archiveAndJunkAreThisDevicesFolders() async throws {
        let f = try fixture()
        f.server.add("a")
        f.server.add("b")
        let mail = session(f)
        let state = try await mail.folderState(name: "INBOX")
        let headers = try await mail.latestHeaders(folder: "INBOX", limit: 10)
        f.server.clearCommands()
        try await mail.archiveMessages(folder: "INBOX", uidvalidity: state.uidvalidity, uids: [headers[0].uid])
        try await mail.moveToJunk(folder: "INBOX", uidvalidity: state.uidvalidity, uid: headers[1].uid)
        #expect(f.server.commands.isEmpty)
        #expect(try await mail.latestHeaders(folder: "Archive", limit: 10).map(\.uid) == [headers[0].uid])
        #expect(try await mail.latestHeaders(folder: "Junk", limit: 10).map(\.uid) == [headers[1].uid])
        // Looked up by its Message-ID it is where it went, under the UID it had.
        let moved = try #require(headers[0].messageId)
        #expect(try await mail.find(folder: "Archive", uidvalidity: state.uidvalidity, messageID: moved).map(\.uid) == [headers[0].uid])
        #expect(try await mail.find(folder: "INBOX", uidvalidity: state.uidvalidity, messageID: moved).isEmpty)
        // 30 days on, Junk's message is deleted, on the server too; Archive keeps its own.
        f.clock.advance(31 * 24 * 3600)
        _ = try await mail.folderState(name: "INBOX")
        #expect(try await mail.latestHeaders(folder: "Junk", limit: 10).isEmpty)
        #expect(f.server.messages.map(\.uidl) == ["b"])
        #expect(!f.server.commands.contains { $0.hasPrefix("RETR") })
        #expect(try await mail.latestHeaders(folder: "Archive", limit: 10).count == 1)
    }

    /// F-01: an older message put back from Trash keeps its number, below the newest page.
    @Test func olderMailPutBackIsInTheInboxAgain() async throws {
        let f = try fixture()
        for index in 1...50 { f.server.add("old\(index)") }
        let profile = try #require(f.db.query(sql: "SELECT id FROM profiles;").first?["id"] as? String)
        let mail = session(f, keepOnServer: true)
        let coordinator = SyncCoordinator(db: f.db, profileId: ProfileID(rawValue: profile), accountId: f.account, session: mail)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        for index in 1...60 { f.server.add("new\(index)") }
        f.clock.advance(60)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        func subjects() throws -> Set<String> { Set(try f.db.query(sql: "SELECT subject FROM messages;").compactMap { $0["subject"] as? String }) }
        let state = try await mail.folderState(name: "INBOX")
        let old = try #require(try await mail.latestHeaders(folder: "INBOX", limit: 200).first { $0.subject == "Subject old30" })
        try await mail.deleteMessages(folder: "INBOX", uidvalidity: state.uidvalidity, uids: [old.uid])
        f.clock.advance(60)
        // The app takes it out of its list with the move, and counts it out (`dropMoved`).
        try f.db.execute(sql: "DELETE FROM messages WHERE subject = 'Subject old30'; UPDATE folders SET seen_messages = seen_messages - 1;")
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try !subjects().contains("Subject old30"))
        try await mail.moveMessages(folder: "Trash", uidvalidity: state.uidvalidity, uids: [old.uid], to: "INBOX")
        f.clock.advance(60)
        _ = try await coordinator.syncFolder(folderName: "INBOX")
        #expect(try subjects().contains("Subject old30") && subjects().count == 110)
    }

    @Test func olderPagesComeFromTheServerBelowTheLowestUID() async throws {
        let f = try fixture()
        for index in 1...55 { f.server.add("u\(index)") }
        let mail = session(f)
        let state = try await mail.folderState(name: "INBOX")
        let first = try await mail.latestHeaders(folder: "INBOX", limit: 50)
        let lowest = try #require(first.last?.uid)
        let older = try await mail.headers(folder: "INBOX", uidvalidity: state.uidvalidity, before: lowest, limit: 10)
        #expect(older.map(\.subject) == ["Subject u5", "Subject u4", "Subject u3", "Subject u2", "Subject u1"])
        #expect(older.allSatisfy { $0.uid < lowest })
        // Asked again, the same UIDs: nothing is given a second one.
        let again = try await mail.headers(folder: "INBOX", uidvalidity: state.uidvalidity, before: lowest, limit: 10)
        #expect(again.map(\.uid) == older.map(\.uid))
    }

    @Test func downloadingAllOldMailBringsEveryMessageInByBatches() async throws {
        let f = try fixture()
        for index in 1...70 { f.server.add("u\(index)") }
        let mail = session(f)
        _ = try await mail.folderState(name: "INBOX")
        #expect(try POP3MailSession.downloadProgress(db: f.db, accountID: f.account.rawValue) == nil)
        // One of the first 50 is deleted here before the download: it is not counted, nor downloaded again.
        let doomed = try #require(try await mail.latestHeaders(folder: "INBOX", limit: 1).first)
        f.server.failConnect = true
        try? await mail.deleteMessage(folder: "INBOX", uidvalidity: POP3MailSession.uidValidity(accountID: f.account.rawValue), uid: doomed.uid)
        f.server.failConnect = false
        try POP3MailSession.setDownloadWanted(db: f.db, accountID: f.account.rawValue, true)
        f.server.clearCommands()

        var progress = try await mail.downloadOlder(maxCount: 30)
        #expect(progress == POP3DownloadProgress(wanted: true, stored: 30, total: 69, tooLarge: 0))
        // One login per batch, so another device's check gets the maildrop in between.
        #expect(f.server.commands.filter { $0 == "QUIT" }.count == 1)
        #expect(try POP3MailSession.downloadProgress(db: f.db, accountID: f.account.rawValue) == progress)
        while progress.wanted { progress = try await mail.downloadOlder(maxCount: 30) }
        #expect(progress == POP3DownloadProgress(wanted: false, stored: 69, total: 69, tooLarge: 0))
        #expect(f.server.commands.filter { $0.hasPrefix("RETR") }.count == 69)
        // The 20 never brought in before are in the inbox now, below the others, with their headers.
        let all = try await mail.latestHeaders(folder: "INBOX", limit: 100)
        #expect(all.count == 69)
        #expect(all.last?.subject == "Subject u1")
        #expect(all.allSatisfy { !$0.subject.isEmpty })
        let stored = try f.db.query(sql: "SELECT COUNT(*) AS n FROM pop3_messages WHERE raw_stored = 1 AND folder = 'INBOX';").first?["n"] as? Int64
        #expect(stored == 69)
        #expect(try POP3MailSession.downloadProgress(db: f.db, accountID: f.account.rawValue)?.wanted == false)
    }

    @Test func aStopDuringABatchStands() async throws {
        let f = try fixture()
        for index in 1...3 { f.server.add("u\(index)") }
        let mail = session(f)
        _ = try await mail.folderState(name: "INBOX")
        try POP3MailSession.setDownloadWanted(db: f.db, accountID: f.account.rawValue, true)
        try POP3MailSession.setDownloadWanted(db: f.db, accountID: f.account.rawValue, false)
        let progress = try await mail.downloadOlder(maxCount: 1)
        #expect(progress.wanted)
        #expect(try POP3MailSession.downloadProgress(db: f.db, accountID: f.account.rawValue)?.wanted == false)
    }

    @Test func aServerWithoutUIDLIsRefused() async throws {
        let f = try fixture()
        f.server.capabilities = POP3Capabilities(uidl: false)
        f.server.add("a")
        await #expect(throws: PlatformError.self) { try await session(f).folderState(name: "INBOX") }
        #expect(f.server.commands.last == "CLOSE")
    }

    @Test func foldersAndUIDValidity() async throws {
        let f = try fixture()
        let mail = session(f)
        let folders = try await mail.listFolders()
        #expect(folders.map(\.name) == ["INBOX", "Archive", "Junk", "Trash", "Sent"])
        #expect(folders.first { $0.name == "Trash" }?.attributes == ["\\Trash"])
        f.server.add("a")
        let state = try await mail.folderState(name: "INBOX")
        let a = try #require(try await mail.latestHeaders(folder: "INBOX", limit: 1).first)
        await #expect(throws: PlatformError.self) {
            try await mail.setSeen(folder: "INBOX", uidvalidity: state.uidvalidity &+ 1, uids: [a.uid])
        }
        #expect(mail.pollSeconds == 120)
    }

    private func sentCopy(_ f: Fixture, messageID: String, subject: String = "Sent from here") throws -> URL {
        let raw = "From: Me <me@example.test>\r\nTo: Bo <bo@example.test>\r\nSubject: \(subject)\r\nMessage-ID: \(messageID)\r\nDate: Mon, 14 Dec 2026 09:00:00 +0000\r\n\r\nmine\r\n"
        try FileManager.default.createDirectory(at: f.raw, withIntermediateDirectories: true)
        let copy = f.raw.appendingPathComponent(".sent-\(UUID().uuidString).eml")
        try Data(raw.utf8).write(to: copy)
        return copy
    }

    @Test func aSentCopyIsFiledInSentAndItsBccCopyIsHidden() async throws {
        let f = try fixture()
        f.server.add("a")
        let mail = session(f)
        let state = try await mail.folderState(name: "INBOX")
        let inboxUID = try #require(try await mail.latestHeaders(folder: "INBOX", limit: 1).first?.uid)
        let copy = try sentCopy(f, messageID: "<s1@example.test>")
        try POP3MailSession.fileSent(db: f.db, accountID: f.account.rawValue, copy: copy, rawDirectory: f.raw, comesBack: true)
        #expect(!FileManager.default.fileExists(atPath: copy.path))
        let sent = try #require(try await mail.latestHeaders(folder: "Sent", limit: 10).first)
        #expect(sent.subject == "Sent from here" && sent.uid > inboxUID && sent.flags.contains("\\Seen"))
        #expect(try await mail.fetchMessage(folder: "Sent", uid: sent.uid, uidvalidity: state.uidvalidity).textBody.contains("mine"))
        // Filed again (a retried filing), nothing doubles.
        try POP3MailSession.fileSent(db: f.db, accountID: f.account.rawValue, copy: try sentCopy(f, messageID: "<s1@example.test>"), rawDirectory: f.raw, comesBack: true)
        #expect(try await mail.latestHeaders(folder: "Sent", limit: 10).count == 1)

        // The Bcc copy comes back: not listed, not downloaded.
        f.server.messages.append(.init(uidl: "bcc1", raw: "From: Me <me@example.test>\r\nSubject: Sent from here\r\nMessage-ID: <s1@example.test>\r\n\r\nmine\r\n"))
        f.server.clearCommands()
        f.clock.advance(60)
        _ = try await mail.folderState(name: "INBOX")
        #expect(try await mail.latestHeaders(folder: "INBOX", limit: 10).map(\.uid) == [inboxUID])
        #expect(!f.server.commands.contains { $0.hasPrefix("RETR") })
        // A new mail still gets a UID above the filed copy.
        f.server.add("b")
        f.clock.advance(60)
        let b = try #require(try await mail.latestHeaders(folder: "INBOX", limit: 10).first)
        #expect(b.subject == "Subject b" && b.uid > sent.uid)

        // Deleting the one in Sent deletes the Bcc copy on the server.
        try await mail.deleteMessages(folder: "Sent", uidvalidity: state.uidvalidity, uids: [sent.uid])
        #expect(f.server.messages.map(\.uidl) == ["a", "b"])
    }

    /// Sent without a copy to oneself: what comes in under the Message-ID is a mailing list's, with what it adds. It is in the inbox,
    /// can be read, and stays on the server when the one in Sent is deleted.
    @Test func whatAListSendsBackIsMailOfItsOwn() async throws {
        let f = try fixture()
        f.server.add("a")
        let mail = session(f)
        let state = try await mail.folderState(name: "INBOX")
        try POP3MailSession.fileSent(db: f.db, accountID: f.account.rawValue, copy: try sentCopy(f, messageID: "<s1@example.test>"), rawDirectory: f.raw, comesBack: false)
        try POP3MailSession.fileSent(db: f.db, accountID: f.account.rawValue, copy: try sentCopy(f, messageID: "<s1@example.test>"), rawDirectory: f.raw, comesBack: true)
        let sent = try await mail.latestHeaders(folder: "Sent", limit: 10)
        #expect(sent.count == 1)
        // The other devices are not told of it as one of the copies they file.
        #expect(try POP3SharedState.export(db: f.db, accountID: f.account.rawValue, device: "d", now: f.clock.now).sent.isEmpty)
        f.server.messages.append(.init(uidl: "list", raw: "From: Me <me@example.test>\r\nSubject: [list] Sent from here\r\nMessage-ID: <s1@example.test>\r\n\r\nmine\r\n-- \r\nfooter\r\n"))
        f.clock.advance(60)
        #expect(try await mail.latestHeaders(folder: "INBOX", limit: 10).map(\.subject) == ["[list] Sent from here", "Subject a"])
        try await mail.deleteMessages(folder: "Sent", uidvalidity: state.uidvalidity, uids: [try #require(sent.first).uid])
        #expect(f.server.messages.map(\.uidl) == ["a", "list"])
        #expect(try await mail.latestHeaders(folder: "INBOX", limit: 10).count == 2)
    }

    /// With a copy to oneself one of them is that copy: the first to come. The list's stays, also when it comes later, and on the
    /// server when the one in Sent goes.
    @Test func ofTwoThatComeBackOneIsHidden() async throws {
        let f = try fixture()
        let mail = session(f)
        let state = try await mail.folderState(name: "INBOX")
        try POP3MailSession.fileSent(db: f.db, accountID: f.account.rawValue, copy: try sentCopy(f, messageID: "<s1@example.test>"), rawDirectory: f.raw, comesBack: true)
        for (uidl, subject) in [("bcc1", "Sent from here"), ("list", "[list] Sent from here")] {
            f.server.messages.append(.init(uidl: uidl, raw: "From: Me <me@example.test>\r\nSubject: \(subject)\r\nMessage-ID: <s1@example.test>\r\n\r\nmine\r\n"))
        }
        f.clock.advance(60)
        #expect(try await mail.latestHeaders(folder: "INBOX", limit: 10).map(\.subject) == ["[list] Sent from here"])
        // The one in the inbox goes by itself.
        let listed = try #require(try await mail.latestHeaders(folder: "INBOX", limit: 1).first)
        let sent = try #require(try await mail.latestHeaders(folder: "Sent", limit: 1).first)
        try await mail.deleteMessages(folder: "Sent", uidvalidity: state.uidvalidity, uids: [sent.uid])
        #expect(f.server.messages.map(\.uidl) == ["list"])
        try await mail.deleteMessages(folder: "INBOX", uidvalidity: state.uidvalidity, uids: [listed.uid])
        #expect(f.server.messages.isEmpty)
    }

    /// gobind throws the Go error itself from RETR and QUIT. Whoever asks for its code gets a `PlatformError` like that of every other
    /// call, or a message the server refuses ends the whole check, and a lost connection has no name.
    @Test func whatTheBridgeThrowsHasACode() async throws {
        func thrown(_ text: String) async -> PlatformError? {
            do {
                try await GoPOP3Call.run { _ in throw NSError(domain: "go", code: 1, userInfo: [NSLocalizedDescriptionKey: text]) }
            } catch { return error as? PlatformError }
            return nil
        }
        let refused = try #require(await thrown("refused: POP3 retr: refused"))
        #expect(POP3MailSession.isRefused(refused) && !refused.isTransient)
        #expect(await thrown("timeout: POP3 retr: timed out")?.isTransient == true)
        #expect(await thrown("mismatch: POP3 retr: another message")?.code == .revisionConflict)
        // One that is already named, and a cancellation, stay what they are.
        await #expect(throws: PlatformError(code: .messageTooLarge, message: "x")) {
            try await GoPOP3Call.run { _ in throw PlatformError(code: .messageTooLarge, message: "x") }
        }
        await #expect(throws: CancellationError.self) { try await GoPOP3Call.run { _ in throw CancellationError() } }
    }

    /// A message with no date to go by takes the time this device first saw it, so it is new mail at the top of the list
    /// and not the last of it, in 1970. Rows cached before that are put right by the next check.
    @Test func mailWithoutADateIsFiledUnderTheTimeItCameIn() async throws {
        let f = try fixture()
        let profile = try #require(try f.db.query(sql: "SELECT id FROM profiles;").first?["id"] as? String)
        func sync() async throws -> [MessageHeaderDTO] {
            let coordinator = SyncCoordinator(db: f.db, profileId: ProfileID(rawValue: profile), accountId: f.account, session: session(f))
            return try await coordinator.syncFolder(folderName: "INBOX").headers
        }
        func listed() throws -> [(subject: String?, ms: Int64?)] {
            try f.db.query(sql: "SELECT subject, received_at_ms FROM messages ORDER BY received_at_ms DESC;")
                .map { ($0["subject"] as? String, $0["received_at_ms"] as? Int64) }
        }
        f.server.add("dated")
        _ = try await sync()
        f.clock.advance(3600)
        let cameIn = Int64(f.clock.now.timeIntervalSince1970 * 1000)
        f.server.messages.append(.init(uidl: "scan", raw: "From: Printer <p@example.test>\r\nSubject: Scan\r\nMessage-ID: <scan@example.test>\r\n\r\nx\r\n"))
        #expect(try await sync().first { $0.subject == "Scan" }?.dateMs == cameIn)
        #expect(try listed().map(\.subject) == ["Scan", "Subject dated"])

        try f.db.executeStatement(sql: "UPDATE messages SET received_at_ms = 0 WHERE subject = 'Scan';")
        f.clock.advance(3600)
        _ = try await sync()
        #expect(try listed().map(\.ms) == [cameIn, 1_797_235_200_000])
    }

    /// Not the code of a lost connection: the bridge read the message and could not make sense of it.
    @Test func aMessageThatCannotBeParsedIsNotAConnectionFault() async throws {
        do {
            _ = try await POP3MailSession.parseDetail(Data([0, 0]) + Data(" not a message".utf8), uid: 1)
            Issue.record("expected the parse to fail")
        } catch let error as PlatformError {
            #expect(error.code == .unknown && !error.isTransient)
        }
    }

    @Test func aBccCopyThatArrivesFirstIsHiddenWhenTheCopyIsFiled() async throws {
        let f = try fixture()
        f.server.add("a")
        let mail = session(f)
        _ = try await mail.folderState(name: "INBOX")
        f.server.messages.append(.init(uidl: "bcc1", raw: "From: Me <me@example.test>\r\nSubject: Early\r\nMessage-ID: <s2@example.test>\r\n\r\nx\r\n"))
        f.clock.advance(60)
        #expect(try await mail.latestHeaders(folder: "INBOX", limit: 10).count == 2)
        try POP3MailSession.fileSent(db: f.db, accountID: f.account.rawValue, copy: try sentCopy(f, messageID: "<s2@example.test>", subject: "Early"), rawDirectory: f.raw, comesBack: true)
        #expect(try await mail.latestHeaders(folder: "INBOX", limit: 10).map(\.subject) == ["Subject a"])
        #expect(try await mail.latestHeaders(folder: "Sent", limit: 10).map(\.subject) == ["Early"])
    }
}
