import Foundation
import Testing
import NexusCore
import NexusPersistence
@testable import NexusMailEngine

/// Two devices with the same POP3 account, reading one maildrop.
struct POP3SharedStateTests {
    private struct Device {
        let db: SQLiteDatabase
        let account: String
        let raw: URL
        let mail: POP3MailSession
    }

    private func device(_ server: FakePOP3, clock: TestClock, keepOnServer: Bool = false, expires: Bool = true) throws -> Device {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID(), account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health, receiving) VALUES (?, ?, 'imap', 'ref', 'healthy', 'pop3');",
                                bindings: [account.rawValue, profile.rawValue])
        let raw = FileManager.default.temporaryDirectory.appendingPathComponent("pop3-shared-\(UUID().uuidString)", isDirectory: true)
        let mail = POP3MailSession(db: db, accountID: account.rawValue, connector: server, rawDirectory: raw,
                                   keepOnServer: keepOnServer, expires: expires, now: { clock.now })
        return Device(db: db, account: account.rawValue, raw: raw, mail: mail)
    }

    private func export(_ device: Device, _ name: String, _ clock: TestClock) throws -> POP3DeviceState {
        try POP3SharedState.export(db: device.db, accountID: device.account, device: name, now: clock.now)
    }

    private func apply(_ states: [POP3DeviceState], to device: Device, _ clock: TestClock, keepOnServer: Bool = false) throws -> Bool {
        try POP3SharedState.apply(states, db: device.db, accountID: device.account, rawDirectory: device.raw,
                                  keepOnServer: keepOnServer, now: clock.now)
    }

    private func uid(_ device: Device, _ subject: String, in folder: String = "INBOX") async throws -> UInt32 {
        try #require(try await device.mail.latestHeaders(folder: folder, limit: 50).first { $0.subject == subject }?.uid)
    }

    @Test func readAndStarFollowTheLatestChange() async throws {
        let server = FakePOP3(), clock = TestClock()
        server.add("a")
        let phone = try device(server, clock: clock), mac = try device(server, clock: clock)
        let validity = try await phone.mail.folderState(name: "INBOX").uidvalidity
        let macValidity = try await mac.mail.folderState(name: "INBOX").uidvalidity
        // Nothing changed yet: nothing to tell.
        #expect(try export(phone, "phone", clock).messages.isEmpty)

        try await phone.mail.setSeen(folder: "INBOX", uidvalidity: validity, uids: [try await uid(phone, "Subject a")])
        clock.advance(5)
        try await phone.mail.setFlagged(folder: "INBOX", uidvalidity: validity, uids: [try await uid(phone, "Subject a")], flagged: true)
        let told = try export(phone, "phone", clock)
        #expect(told.messages.count == 1)
        #expect(told.messages[POP3SharedState.digest("a")]?.r?.v == true)
        #expect(try apply([told], to: mac, clock))
        let flags = try #require(try await mac.mail.fetchBatch(folder: "INBOX", uids: [try await uid(mac, "Subject a")]).first).flags
        #expect(flags.contains("\\Seen") && flags.contains("\\Flagged"))
        // Applied again, nothing changes.
        #expect(try !apply([told], to: mac, clock))

        // A later change on the Mac wins over the phone's older one, both ways.
        clock.advance(5)
        try await mac.mail.clearSeen(folder: "INBOX", uidvalidity: macValidity, uids: [try await uid(mac, "Subject a")])
        #expect(try !apply([told], to: mac, clock))
        #expect(try apply([export(mac, "mac", clock)], to: phone, clock))
        let phoneFlags = try #require(try await phone.mail.fetchBatch(folder: "INBOX", uids: [try await uid(phone, "Subject a")]).first).flags
        #expect(!phoneFlags.contains("\\Seen") && phoneFlags.contains("\\Flagged"))
    }

    @Test func aReplyFromOneDeviceMarksTheMessageAnsweredOnTheOthers() async throws {
        let server = FakePOP3(), clock = TestClock()
        server.add("a")
        let phone = try device(server, clock: clock), mac = try device(server, clock: clock)
        _ = try await phone.mail.folderState(name: "INBOX")
        _ = try await mac.mail.folderState(name: "INBOX")
        // What the app does when a reply is accepted (`PersonalMailSending.markAnswered`).
        try phone.db.executeStatement(sql: "UPDATE pop3_messages SET is_answered = 1, answered_ms = ? WHERE uidl = 'a';",
                                      bindings: [Int64(clock.now.timeIntervalSince1970 * 1000)])
        let told = try export(phone, "phone", clock)
        #expect(told.messages[POP3SharedState.digest("a")]?.a?.v == true)
        clock.advance(60)
        #expect(try apply([told], to: mac, clock))
        let flags = try #require(try await mac.mail.fetchBatch(folder: "INBOX", uids: [try await uid(mac, "Subject a")]).first).flags
        #expect(flags.contains("\\Answered"))
        #expect(try !apply([told], to: mac, clock))
        // Both now tell the same time, so neither has anything new to write for it.
        #expect(try export(mac, "mac", clock).messages[POP3SharedState.digest("a")]?.a == told.messages[POP3SharedState.digest("a")]?.a)
        // A version that never heard of the mark reads the item all the same.
        struct OldMarks: Decodable { let r: POP3DeviceState.Mark<Bool>? }
        struct OldState: Decodable { let messages: [String: OldMarks] }
        #expect(try JSONDecoder().decode(OldState.self, from: JSONEncoder().encode(told)).messages.count == 1)
    }

    @Test func aMoveOrDeleteElsewhereHappensHereAndOnTheServer() async throws {
        let server = FakePOP3(), clock = TestClock()
        server.add("a")
        server.add("b")
        server.add("c")
        let phone = try device(server, clock: clock), mac = try device(server, clock: clock)
        let validity = try await phone.mail.folderState(name: "INBOX").uidvalidity
        _ = try await mac.mail.folderState(name: "INBOX")
        server.failConnect = true // the phone cannot send its DELE
        try await phone.mail.archiveMessages(folder: "INBOX", uidvalidity: validity, uids: [try await uid(phone, "Subject a")])
        try await phone.mail.deleteMessages(folder: "INBOX", uidvalidity: validity, uids: [try await uid(phone, "Subject b")])
        server.failConnect = false
        #expect(try apply([export(phone, "phone", clock)], to: mac, clock))
        #expect(try await mac.mail.latestHeaders(folder: "Archive", limit: 10).map(\.subject) == ["Subject a"])
        #expect(try await mac.mail.latestHeaders(folder: "Trash", limit: 10).map(\.subject) == ["Subject b"])
        // The Mac deletes it on the server at its next check.
        clock.advance(60)
        _ = try await mac.mail.folderState(name: "INBOX")
        #expect(server.messages.map(\.uidl) == ["a", "c"])

        // Removed for good on the phone: gone from the Mac too.
        let phoneTrash = try await uid(phone, "Subject b", in: "Trash")
        try await phone.mail.deleteMessages(folder: "Trash", uidvalidity: validity, uids: [phoneTrash])
        let removal = try export(phone, "phone", clock)
        #expect(removal.messages[POP3SharedState.digest("b")]?.f?.v == "D")
        #expect(try apply([removal], to: mac, clock))
        #expect(try await mac.mail.latestHeaders(folder: "Trash", limit: 10).isEmpty)
    }

    @Test func puttingBackFromTrashElsewhereKeepsTheServerCopy() async throws {
        let server = FakePOP3(), clock = TestClock()
        server.add("a")
        let phone = try device(server, clock: clock), mac = try device(server, clock: clock)
        let validity = try await phone.mail.folderState(name: "INBOX").uidvalidity
        _ = try await mac.mail.folderState(name: "INBOX")
        server.failConnect = true
        try await phone.mail.deleteMessages(folder: "INBOX", uidvalidity: validity, uids: [try await uid(phone, "Subject a")])
        #expect(try apply([export(phone, "phone", clock)], to: mac, clock))
        clock.advance(5)
        try await phone.mail.moveMessages(folder: "Trash", uidvalidity: validity, uids: [try await uid(phone, "Subject a", in: "Trash")], to: "INBOX")
        #expect(try apply([export(phone, "phone", clock)], to: mac, clock))
        #expect(try mac.db.query(sql: "SELECT uidl FROM pop3_pending_deletes;").isEmpty)
        server.failConnect = false
        clock.advance(60)
        _ = try await mac.mail.folderState(name: "INBOX")
        #expect(server.messages.count == 1)
    }

    /// F-03: a device that was away for a month empties its trash of what the person put back on the other meanwhile. What they
    /// did last stands there; and one that has not heard the others yet empties nothing.
    @Test(arguments: ["Trash", "Junk"]) func whatWasPutBackElsewhereOutlivesTheMonth(folder: String) async throws {
        let server = FakePOP3(), clock = TestClock()
        server.add("a", body: "wanted")
        let phone = try device(server, clock: clock, keepOnServer: true), mac = try device(server, clock: clock, keepOnServer: true)
        let waiting = try device(server, clock: clock, keepOnServer: true, expires: false)
        let validity = try await phone.mail.folderState(name: "INBOX").uidvalidity, macValidity = try await mac.mail.folderState(name: "INBOX").uidvalidity
        _ = try await waiting.mail.folderState(name: "INBOX")
        try await phone.mail.moveMessages(folder: "INBOX", uidvalidity: validity, uids: [try await uid(phone, "Subject a")], to: folder)
        for other in [mac, waiting] { #expect(try apply([export(phone, "phone", clock)], to: other, clock, keepOnServer: true)) }
        clock.advance(86_400)
        try await mac.mail.moveMessages(folder: folder, uidvalidity: macValidity, uids: [try await uid(mac, "Subject a", in: folder)], to: "INBOX")

        clock.advance(31 * 86_400)
        for device in [phone, waiting] { _ = try await device.mail.folderState(name: "INBOX") }
        #expect(try await phone.mail.latestHeaders(folder: folder, limit: 5).isEmpty)
        #expect(try await waiting.mail.latestHeaders(folder: folder, limit: 5).count == 1)
        #expect(try !apply([export(phone, "phone", clock)], to: mac, clock, keepOnServer: true))
        #expect(try apply([export(phone, "phone", clock), export(mac, "mac", clock)], to: waiting, clock, keepOnServer: true))
        for device in [mac, waiting] {
            #expect(try await device.mail.latestHeaders(folder: "INBOX", limit: 5).map(\.subject) == ["Subject a"])
        }
        // One nobody put back goes everywhere, each by its own calendar.
        #expect(try export(phone, "phone", clock).messages.values.first?.f?.v == "D")
    }

    @Test func keepingMailOnTheServerSendsNoDeleteForAnotherDevicesTrash() async throws {
        let server = FakePOP3(), clock = TestClock()
        server.add("a")
        let phone = try device(server, clock: clock, keepOnServer: true), mac = try device(server, clock: clock, keepOnServer: true)
        let validity = try await phone.mail.folderState(name: "INBOX").uidvalidity
        _ = try await mac.mail.folderState(name: "INBOX")
        try await phone.mail.deleteMessages(folder: "INBOX", uidvalidity: validity, uids: [try await uid(phone, "Subject a")])
        #expect(try apply([export(phone, "phone", clock)], to: mac, clock, keepOnServer: true))
        #expect(try mac.db.query(sql: "SELECT uidl FROM pop3_pending_deletes;").isEmpty)
    }

    @Test func marksForMailNotHereYetWaitForIt() async throws {
        let server = FakePOP3(), clock = TestClock()
        server.add("a")
        let phone = try device(server, clock: clock), mac = try device(server, clock: clock)
        let validity = try await phone.mail.folderState(name: "INBOX").uidvalidity
        try await phone.mail.setSeen(folder: "INBOX", uidvalidity: validity, uids: [try await uid(phone, "Subject a")])
        let told = try export(phone, "phone", clock)
        #expect(try !apply([told], to: mac, clock))
        _ = try await mac.mail.folderState(name: "INBOX")
        #expect(try apply([told], to: mac, clock))
    }

    @Test func mailAnotherDeviceSentGoesToSent() async throws {
        let server = FakePOP3(), clock = TestClock()
        server.add("a")
        let phone = try device(server, clock: clock), mac = try device(server, clock: clock)
        _ = try await phone.mail.folderState(name: "INBOX")
        _ = try await mac.mail.folderState(name: "INBOX")
        // The phone sends and files its copy; the Bcc copy reaches the maildrop.
        try FileManager.default.createDirectory(at: phone.raw, withIntermediateDirectories: true)
        let copy = phone.raw.appendingPathComponent(".sent-1.eml")
        try Data("From: me@example.test\r\nSubject: Out\r\nMessage-ID: <out1@example.test>\r\n\r\nx\r\n".utf8).write(to: copy)
        try POP3MailSession.fileSent(db: phone.db, accountID: phone.account, copy: copy, rawDirectory: phone.raw, comesBack: true, now: clock.now)
        server.messages.append(.init(uidl: "bcc", raw: "From: me@example.test\r\nSubject: Out\r\nMessage-ID: <out1@example.test>\r\n\r\nx\r\n"))
        clock.advance(60)
        #expect(try await mac.mail.latestHeaders(folder: "INBOX", limit: 10).count == 2)
        let told = try export(phone, "phone", clock)
        #expect(told.sent[POP3SharedState.digest("<out1@example.test>")] != nil)
        #expect(told.messages.isEmpty)
        #expect(try apply([told], to: mac, clock))
        #expect(try await mac.mail.latestHeaders(folder: "Sent", limit: 10).map(\.subject) == ["Out"])
        #expect(try await mac.mail.latestHeaders(folder: "INBOX", limit: 10).map(\.subject) == ["Subject a"])
    }

    @Test func theItemStaysWithinItsLimits() throws {
        let db = try SQLiteDatabase(path: ":memory:")
        try MigrationRunner.apply(db: db)
        let profile = ProfileID(), account = AccountID()
        try db.executeStatement(sql: "INSERT INTO profiles (id, name, kind, created_at_ms) VALUES (?, 'test', 'local_a', 1);", bindings: [profile.rawValue])
        try db.executeStatement(sql: "INSERT INTO mail_accounts (id, profile_id, provider, credential_ref, health, receiving) VALUES (?, ?, 'imap', 'ref', 'healthy', 'pop3');",
                                bindings: [account.rawValue, profile.rawValue])
        let now = Date(timeIntervalSince1970: 1_797_235_200)
        try db.transaction {
            for index in 0..<4000 {
                let ms = Int64(now.timeIntervalSince1970 * 1000) - Int64(index) * 1000
                try db.executeStatement(sql: """
                    INSERT INTO pop3_messages (account_id, uidl, uid, folder, size, first_seen_ms, moved_ms, is_read, read_ms, is_starred, starred_ms, folder_ms)
                    VALUES (?, ?, ?, 'Archive', 1, 1, ?, 1, ?, 1, ?, ?);
                    """, bindings: [account.rawValue, "uidl-\(index)", Int64(index + 1), ms, ms, ms, ms])
            }
        }
        let state = try POP3SharedState.export(db: db, accountID: account.rawValue, device: "d", now: now)
        #expect(state.messages.count <= POP3SharedState.maxMessages)
        #expect(try JSONEncoder().encode(state).count <= POP3SharedState.maxBytes)
        // The newest are the ones kept.
        #expect(state.messages[POP3SharedState.digest("uidl-0")] != nil)
        #expect(state.messages[POP3SharedState.digest("uidl-3999")] == nil)
    }
}
