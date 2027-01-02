import Foundation
import MailCore
import NexusCore

/// Production MailEngine backed by the Go MailCore bridge (`mobilebridge`).
///
/// Every value returned here comes from the IMAP server. The engine does not
/// fabricate folders, headers, bodies or UIDVALIDITY. `startIdle` runs a real
/// IDLE watch on the bridge's second connection; a server that does not
/// advertise IDLE fails there explicitly, and the caller polls instead.
public final class GoMailEngine: MailEngineProtocol, @unchecked Sendable {
    public init() { Self.tellZone() }

    /// Before mail is read, and again at each connection: the device may have travelled.
    static func tellZone() { MobilebridgeSetDeviceOffset(TimeZone.current.secondsFromGMT()) }

    /// Whether a subject alone carries a verification code, by the same detector the parser uses. A notification
    /// built from headers checks this before putting the subject on the lock screen.
    public static func subjectCarriesCode(_ subject: String) -> Bool {
        !MobilebridgeDetectOTPIn(subject, "", "").isEmpty
    }

    /// Whether a subject and a preview, read together, give a verification code.
    public static func carriesCode(subject: String, preview: String) -> Bool {
        !MobilebridgeDetectOTPIn(subject, preview, "").isEmpty
    }

    /// The link that confirms an address or signs in, of a message the parser did not read. It reads the whole text: not for a view's body.
    public static func signInLink(from: String, subject: String, text: String, html: String) -> URL? {
        guard let url = URL(string: MobilebridgeSignInLinkIn(from, subject, text, html)), url.scheme == "https", url.host() != nil else { return nil }
        return url
    }

    /// The same for the link that sets a new password.
    public static func passwordLink(from: String, subject: String, text: String, html: String) -> URL? {
        guard let url = URL(string: MobilebridgePasswordLinkIn(from, subject, text, html)), url.scheme == "https", url.host() != nil else { return nil }
        return url
    }

    /// What the sender alone gives away, of a message whose body is not there yet: part of what `MessageDetailDTO.phishing` says then.
    public static func phishing(sender: String) -> [PhishingSignalDTO] {
        let json = MobilebridgeSenderPhishingJSON(sender)
        return json.isEmpty ? [] : (try? JSONDecoder().decode([PhishingSignalDTO].self, from: Data(json.utf8))) ?? []
    }

    /// The plain text the OTP pipeline extracts from: the subject, then the HTML flattened at block boundaries (or
    /// the text part when there is none), capped at the extractor's scan limit. The extractor reads plain text only;
    /// raw markup or the parser's glued fallback text gives it no code, or the wrong one.
    public static func otpScanText(_ detail: MessageDetailDTO) -> String {
        MobilebridgeOTPScanText(detail.subject, detail.textBody, detail.htmlBody)
    }

    /// The journeys and parcels of a message that was cached before they were looked for. `receivedMs`: its "tomorrow" is the day after that.
    public static func ways(in detail: MessageDetailDTO, receivedMs: Int64) -> [MailWayDTO] {
        tellZone()
        let json = MobilebridgeDetectWaysIn(detail.subject, detail.from, detail.textBody, detail.htmlBody, receivedMs)
        return (try? JSONDecoder().decode([MailWayDTO].self, from: Data(json.utf8))) ?? []
    }

    /// A message from its original, for whoever has one that no server gave.
    public static func detail(of original: Data, uid: UInt32) throws -> MessageDetailDTO {
        var error: NSError?
        let json = MobilebridgeParseReaderMIMEJSON(original, Int64(uid), &error)
        if let error { throw map(error) }
        return try MailCoreSession.parsedDetail(json)
    }

    /// The message with the domain that signed it, for whoever hands its code to AutoFill. The text of a mail does not wait
    /// for that check, which asks the DNS and may take its three seconds; this does.
    public static func signatureChecked(_ detail: MessageDetailDTO) async -> MessageDetailDTO {
        let check = detail.signatureCheck
        guard check != 0 else { return detail }
        return detail.signed(by: await withCheckedContinuation { answer in
            DispatchQueue.global(qos: .userInitiated).async { answer.resume(returning: MobilebridgeSignedBy(check)) }
        })
    }

    /// Header text with its RFC 2047 encoded words decoded; text without any comes back as it is.
    public static func decodedHeader(_ text: String) -> String { MobilebridgeDecodeHeaderText(text) }

    public func connect(config: MailAccountConfig) async throws -> any MailEngineSession {
        try await connect(config: config, interactive: false)
    }

    public func connectForSignIn(config: MailAccountConfig) async throws -> any MailEngineSession {
        try await connect(config: config, interactive: true)
    }

    private func connect(config: MailAccountConfig, interactive: Bool) async throws -> any MailEngineSession {
        Self.tellZone()
        guard !config.host.isEmpty, config.port > 0, !config.username.isEmpty else {
            throw PlatformError(code: .invalidRequest, message: "Invalid mail account configuration")
        }
        let bridgeConfig = MobilebridgeConnectConfig()
        bridgeConfig.host = config.host
        bridgeConfig.port = config.port
        bridgeConfig.username = config.username
        bridgeConfig.tlsMode = config.tlsMode == "starttls" ? "starttls" : "implicit"
        bridgeConfig.rootCAPEM = config.rootCAPEM
        bridgeConfig.authType = config.authType == "oauth2" ? "oauth2" : ""
        bridgeConfig.interactive = interactive
        guard let handle = MobilebridgeNewCancelHandle() else {
            throw PlatformError(code: .unknown, message: "Could not create a cancellation handle")
        }
        let boxedHandle = HandleBox(handle: handle)
        let boxedConfig = ConfigBox(config: bridgeConfig)
        // Dial blocks on the network; keep it off the caller's executor. A detached task does not inherit the
        // caller's cancellation, so the handle is what carries it to the Go side: it interrupts the TCP connect,
        // the TLS handshake and authentication instead of letting them run to their own timeouts.
        let outcome = await withTaskCancellationHandler {
            await Task.detached(priority: .userInitiated) {
                var error: NSError?
                let session = MobilebridgeDial(boxedConfig.config, config.secret, boxedHandle.handle, &error)
                return BridgeOutcome(session: session, error: error)
            }.value
        } onCancel: {
            boxedHandle.handle.cancel()
        }
        MailConnectionTrace.current?.note(json: handle.stepsJSON())
        guard let session = outcome.session else {
            if Task.isCancelled { throw CancellationError() }
            throw Self.map(outcome.error)
        }
        if Task.isCancelled {
            // Connected just as the caller gave up: nobody will own this session, so it is released here.
            let abandoned = SessionBox(session: session)
            DispatchQueue.global(qos: .utility).async { try? abandoned.session.close() }
            throw CancellationError()
        }
        return MailCoreSession(session: session)
    }

    /// Maps the bridge's "<code>: <message>" error into a stable PlatformError.
    static func map(_ error: NSError?) -> PlatformError {
        let text = error?.localizedDescription ?? "Mail connection failed"
        let code = text.split(separator: ":", maxSplits: 1).first.map { String($0).trimmingCharacters(in: .whitespaces) } ?? ""
        switch code {
        case "auth_failed": return PlatformError(code: .authenticationRequired, message: text)
        case "invalid_argument": return PlatformError(code: .invalidRequest, message: text)
        // "temporary" is POP3's mailbox lock, login spacing or passing server fault: retry later, never sign in again.
        case "canceled", "timeout", "network", "protocol", "temporary": return PlatformError(code: .capacityUnavailable, message: text)
        // A POP3 server without UIDL, TOP or STLS, or an IMAP server that refuses a search.
        case "unsupported": return PlatformError(code: .capabilityNotAllowed, message: text)
        // A POP3 message number that no longer names the message meant: nothing was read or deleted.
        case "mismatch": return PlatformError(code: .revisionConflict, message: text)
        case PlatformErrorReason.folderExists, PlatformErrorReason.folderName, PlatformErrorReason.folderRefused:
            return PlatformError(code: .invalidRequest, message: text, reason: code)
        // A message over the size the device parses (2026-12-01 R49): its own code, so a prefetch passes it by.
        case "too_large": return PlatformError(code: .messageTooLarge, message: text)
        // A message that arrived but cannot be parsed: not a connection fault, so nothing retries and a prefetch goes on.
        case "malformed": return PlatformError(code: .unknown, message: text, reason: PlatformErrorReason.messageUnreadable)
        default: return PlatformError(code: .unknown, message: text)
        }
    }
}

/// Carries the result of one Dial across the detached-task boundary. The
/// MobilebridgeSession it holds is created inside that task and handed to
/// exactly one owner (MailCoreSession), so it is never shared concurrently.
/// The Go bridge also serializes its own calls with a mutex.
private struct BridgeOutcome: @unchecked Sendable {
    let session: MobilebridgeSession?
    let error: NSError?
}

/// Lets one blocking bridge call run off the actor's executor.
///
/// gobind's generated `MobilebridgeSession` is not `Sendable`, which is honest:
/// it is an opaque pointer to a Go value whose methods are not safe to call
/// concurrently. Every call site here is inside `MailCoreSession`, an actor, so
/// calls are already serialized, and the Go side takes its own mutex as well.
/// The box is what lets a call leave the actor to a worker thread without
/// claiming the session is shareable — it is not.
private struct SessionBox: @unchecked Sendable {
    let session: MobilebridgeSession
}

/// The dial configuration is built on the caller's executor and read once by
/// the worker thread that dials; nothing mutates it after it is boxed.
private struct ConfigBox: @unchecked Sendable {
    let config: MobilebridgeConnectConfig
}

/// gobind's cancel handle is likewise not `Sendable`. It is used exactly like
/// the session: created and consumed inside this actor, never shared.
private struct HandleBox: @unchecked Sendable {
    let handle: MobilebridgeCancelHandle
}

/// gobind reports a `(bool, error)` pair through a `BOOL*` out-parameter, so the
/// answer has to be written from the worker thread the call runs on.
private final class BoolBox: @unchecked Sendable {
    var value: ObjCBool = false
}

/// One IMAP session over the Go bridge. The bridge serializes its own calls, so
/// this actor only orders Swift-side state (open/closed, idle).
///
/// Every bridge call is synchronous and blocks on the network, so it runs in a
/// detached task. Blocking the actor's own executor would stall the whole
/// session — including `stopIdle`, which is what a caller reaches for when a
/// fetch appears hung.
actor MailCoreSession: MailEngineSession {
    nonisolated let loginSummary: String
    private let session: MobilebridgeSession
    private var closed = false
    private var idleRunning = false
    private var idleFolder: String?
    /// Held for the life of the watch. Cancelling it is what reaches the
    /// monitoring connection's Go context, so it is cancelled on stop and on
    /// disconnect rather than left to deinit.
    private var idleHandle: MobilebridgeCancelHandle?

    init(session: MobilebridgeSession) {
        self.session = session
        self.loginSummary = session.loginSummary()
    }

    func listFolders() async throws -> [FolderDTO] {
        try ensureOpen()
        let json = try await bridge { session, error in session.listFoldersJSON(&error) }
        let rows = try decode([BridgeFolder].self, from: json)
        return rows.map { FolderDTO(name: $0.name, delimiter: $0.delimiter, attributes: $0.attributes) }
    }

    func isFolderMissing(name: String) async throws -> Bool? {
        try ensureOpen()
        return try await bridge { session, _ in
            var missing = ObjCBool(false)
            try session.mailboxMissing(name, ret0_: &missing)
            return missing.boolValue
        }
    }

    func setSeen(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        try ensureOpen()
        let json = "[" + uids.map(String.init).joined(separator: ",") + "]"
        try await bridge { session, _ in
            try session.setSeen(folder, uidValidity: Int64(uidvalidity), uidsJSON: json, handle: nil)
        }
    }

    func setReceiptSent(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        try ensureOpen()
        try await bridge { session, _ in
            try session.setReceiptSent(folder, uidValidity: Int64(uidvalidity), uid: Int64(uid), handle: nil)
        }
    }

    func archiveMessage(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        try ensureOpen()
        try await bridge { session, _ in
            try session.archiveMessage(folder, uidValidity: Int64(uidvalidity), uid: Int64(uid), handle: nil)
        }
    }

    func setFlagged(folder: String, uidvalidity: UInt32, uids: [UInt32], flagged: Bool) async throws {
        try ensureOpen()
        let json = "[" + uids.map(String.init).joined(separator: ",") + "]"
        try await bridge { session, _ in
            try session.setFlagged(folder, uidValidity: Int64(uidvalidity), uidsJSON: json, flagged: flagged, handle: nil)
        }
    }

    func moveToJunk(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        try ensureOpen()
        try await bridge { session, _ in
            try session.move(toJunk: folder, uidValidity: Int64(uidvalidity), uid: Int64(uid), handle: nil)
        }
    }

    func deleteMessage(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        try ensureOpen()
        try await bridge { session, _ in
            try session.deleteMessage(folder, uidValidity: Int64(uidvalidity), uid: Int64(uid), handle: nil)
        }
    }

    func clearSeen(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        try ensureOpen()
        let json = "[" + uids.map(String.init).joined(separator: ",") + "]"
        try await bridge { session, _ in
            try session.clearSeen(folder, uidValidity: Int64(uidvalidity), uidsJSON: json, handle: nil)
        }
    }

    func archiveMessages(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        try ensureOpen()
        let json = "[" + uids.map(String.init).joined(separator: ",") + "]"
        try await bridge { session, _ in
            try session.archiveMessages(folder, uidValidity: Int64(uidvalidity), uidsJSON: json, handle: nil)
        }
    }

    func deleteMessages(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        try ensureOpen()
        let json = "[" + uids.map(String.init).joined(separator: ",") + "]"
        try await bridge { session, _ in
            try session.deleteMessages(folder, uidValidity: Int64(uidvalidity), uidsJSON: json, handle: nil)
        }
    }

    func moveMessages(folder: String, uidvalidity: UInt32, uids: [UInt32], to destination: String) async throws {
        try ensureOpen()
        let json = "[" + uids.map(String.init).joined(separator: ",") + "]"
        try await bridge { session, _ in
            try session.moveMessages(folder, uidValidity: Int64(uidvalidity), uidsJSON: json, destination: destination, handle: nil)
        }
    }

    func createFolder(named: String, in parent: String?) async throws -> String {
        try ensureOpen()
        return try await bridge { session, error in session.createMailbox(parent ?? "", name: named, handle: nil, error: &error) }
    }

    func renameFolder(_ name: String, to named: String, in parent: String?) async throws -> [FolderRenamed] {
        try ensureOpen()
        let json = try await bridge { session, error in
            session.renameMailboxJSON(name, parent: parent ?? "", name: named, handle: nil, error: &error)
        }
        return try decode([FolderRenamed].self, from: json)
    }

    func appendMessage(_ copy: MailCopyDTO, to folder: String) async throws -> MailCopyEnd {
        try ensureOpen()
        let path = copy.file.standardizedFileURL.path, flags = String(decoding: try JSONEncoder().encode(copy.flags), as: UTF8.self)
        let received = max(0, copy.receivedAtMs)
        let end = try await bridge { session, error in
            session.appendMessage(folder, path: path, flagsJSON: flags, receivedMs: received, handle: nil, error: &error)
        }
        return MailCopyEnd(rawValue: end) ?? .refused
    }

    func selectFolder(name: String) async throws -> (uidvalidity: UInt32, uidnext: UInt32) {
        let state = try await folderState(name: name)
        return (state.uidvalidity, state.uidnext)
    }

    func folderState(name: String) async throws -> FolderStateDTO {
        try ensureOpen()
        let json = try await bridge { session, error in session.selectFolderJSON(name, error: &error) }
        let decoded = try decode(BridgeSelect.self, from: json)
        return FolderStateDTO(uidvalidity: decoded.uidvalidity, uidnext: decoded.uidnext, messages: decoded.messages)
    }

    func fetchBatch(folder: String, uids: [UInt32]) async throws -> [MessageHeaderDTO] {
        try ensureOpen()
        guard !uids.isEmpty else { return [] }
        let requested = "[" + uids.map(String.init).joined(separator: ",") + "]"
        let json = try await bridge { session, error in session.fetchHeadersJSON(folder, uidsJSON: requested, error: &error) }
        return try decode([BridgeMessage].self, from: json).map(\.dto)
    }

    func latestHeaders(folder: String, limit: Int) async throws -> [MessageHeaderDTO] {
        try ensureOpen()
        guard limit > 0 else { return [] }
        let json = try await bridge { session, error in session.listMessagesJSON(folder, limit: limit, error: &error) }
        return try decode([BridgeMessage].self, from: json).map(\.dto)
    }

    func headers(folder: String, uidvalidity: UInt32, before uid: UInt32, limit: Int) async throws -> [MessageHeaderDTO] {
        try ensureOpen()
        guard limit > 0, uid > 0, uidvalidity > 0 else { return [] }
        let json = try await bridge { session, error in
            session.listMessages(beforeJSON: folder, uidValidity: Int64(uidvalidity), beforeUID: Int64(uid), limit: limit, error: &error)
        }
        return try decode([BridgeMessage].self, from: json).map(\.dto)
    }

    func search(folder: String, uidvalidity: UInt32, for search: MailServerSearch, limit: Int) async throws -> [MessageHeaderDTO] {
        try ensureOpen()
        guard limit > 0, uidvalidity > 0 else { return [] }
        let request = try search.bridgeJSON
        let json = try await bridge { session, error in
            session.searchMessagesJSON(folder, uidValidity: Int64(uidvalidity), requestJSON: request, limit: limit, error: &error)
        }
        return try decode([BridgeMessage].self, from: json).map(\.dto).filter { !$0.isUnavailable }
    }

    func storage() async throws -> MailStorageDTO? {
        try ensureOpen()
        struct Answer: Decodable { let used: Int64?, limit: Int64? }
        let answer = try decode(Answer.self, from: try await bridge { session, error in session.quotaJSON(&error) })
        return answer.used.map { MailStorageDTO(used: $0, limit: answer.limit) }
    }

    func find(folder: String, uidvalidity: UInt32, messageID: String) async throws -> [MessageHeaderDTO] {
        try ensureOpen()
        let json = try await bridge { session, error in
            session.findMessageJSON(folder, uidValidity: Int64(uidvalidity), messageID: messageID, error: &error)
        }
        return try decode([BridgeMessage].self, from: json).map(\.dto)
    }

    func find(folder: String, uidvalidity: UInt32, messageIDs: [String]) async throws -> [MessageHeaderDTO]? {
        try ensureOpen()
        guard !messageIDs.isEmpty else { return [] }
        let request = String(decoding: try JSONEncoder().encode(messageIDs), as: UTF8.self)
        do {
            let json = try await bridge { session, error in
                session.findMessagesJSON(folder, uidValidity: Int64(uidvalidity), messageIDsJSON: request, error: &error)
            }
            return try decode([BridgeMessage].self, from: json).map(\.dto)
        } catch let error as PlatformError where error.code == .capabilityNotAllowed {
            // The server refused to search that way.
            return nil
        }
    }

    func flaggedHeaders(folder: String, uidvalidity: UInt32, limit: Int) async throws -> [MessageHeaderDTO] {
        try ensureOpen()
        guard limit > 0, uidvalidity > 0 else { return [] }
        let json = try await bridge { session, error in
            session.listFlaggedJSON(folder, uidValidity: Int64(uidvalidity), limit: limit, error: &error)
        }
        return try decode([BridgeMessage].self, from: json).map(\.dto).filter { !$0.isUnavailable }
    }

    func compareCache(folder: String, uidvalidity: UInt32, with cached: CachedMessagesDTO) async throws -> CacheDifferencesDTO? {
        try ensureOpen()
        guard !cached.uids.isEmpty else { return CacheDifferencesDTO() }
        let request = String(decoding: try JSONEncoder().encode(cached), as: UTF8.self)
        do {
            let json = try await bridge { session, error in
                session.compareCacheJSON(folder, uidValidity: Int64(uidvalidity), cachedJSON: request, error: &error)
            }
            return try decode(CacheDifferencesDTO.self, from: json)
        } catch let error as PlatformError where error.code == .capabilityNotAllowed {
            // The server refused to search by UID and flag.
            return nil
        }
    }

    func fetchMessage(folder: String, uid: UInt32) async throws -> MessageDetailDTO {
        try ensureOpen()
        guard uid > 0 else {
            throw PlatformError(code: .invalidRequest, message: "A message UID must be positive")
        }
        let json = try await bridge { session, error in session.fetchParseJSON(folder, uid: Int64(uid), error: &error) }
        return try parsedDetail(json)
    }

    func fetchMessage(folder: String, uid: UInt32, uidvalidity: UInt32) async throws -> MessageDetailDTO {
        try ensureOpen()
        guard uid > 0, uidvalidity > 0 else { throw PlatformError(code: .invalidRequest, message: "Invalid message identity") }
        let json = try await bridge { session, error in
            session.fetchReaderJSON(folder, uid: Int64(uid), uidvalidity: Int64(uidvalidity), error: &error)
        }
        return try parsedDetail(json)
    }

    func fetchSmallMessage(folder: String, uid: UInt32, uidvalidity: UInt32, atMost: Int) async throws -> MessageDetailDTO? {
        try ensureOpen()
        guard uid > 0, uidvalidity > 0, atMost > 0 else { throw PlatformError(code: .invalidRequest, message: "Invalid message identity") }
        do {
            let json = try await bridge { session, error in
                session.fetchSmallReaderJSON(folder, uid: Int64(uid), uidvalidity: Int64(uidvalidity), atMost: Int64(atMost), error: &error)
            }
            return try parsedDetail(json)
        } catch let error as PlatformError where error.code == .messageTooLarge {
            return nil
        }
    }

    func saveAttachment(folder: String, uid: UInt32, uidvalidity: UInt32, index: Int, to destination: URL) async throws -> AttachmentInfoDTO {
        try ensureOpen()
        guard uid > 0, uidvalidity > 0, index >= 0, destination.isFileURL else {
            throw PlatformError(code: .invalidRequest, message: "Invalid attachment request")
        }
        let path = destination.standardizedFileURL.path
        let json = try await bridge { session, error in
            session.saveAttachment(folder, uid: Int64(uid), uidvalidity: Int64(uidvalidity), index: Int64(index), destPath: path, error: &error)
        }
        return try decode(AttachmentInfoDTO.self, from: json)
    }

    func saveRawMessage(folder: String, uid: UInt32, uidvalidity: UInt32, to destination: URL) async throws -> Int64 {
        try ensureOpen()
        guard uid > 0, uidvalidity > 0, destination.isFileURL else {
            throw PlatformError(code: .invalidRequest, message: "Invalid message request")
        }
        let path = destination.standardizedFileURL.path
        return try await bridge { session, _ in
            var size: Int64 = 0
            try session.saveRawMessage(folder, uid: Int64(uid), uidvalidity: Int64(uidvalidity), destPath: path, ret0_: &size)
            return size
        }
    }

    private func parsedDetail(_ json: String) throws -> MessageDetailDTO { try Self.parsedDetail(json) }

    /// The bridge's parsed message (`ParsedMessage`) as a detail; `GraphMailSession` reads its bodies the same way.
    static func parsedDetail(_ json: String) throws -> MessageDetailDTO {
        let parsed: BridgeParsed
        do {
            parsed = try JSONDecoder().decode(BridgeParsed.self, from: Data(json.utf8))
        } catch {
            throw PlatformError(code: .unknown, message: "The mail bridge returned an unexpected payload")
        }
        let attachments = parsed.attachmentsJSON.flatMap { try? JSONDecoder().decode([AttachmentInfoDTO].self, from: Data($0.utf8)) } ?? []
        let inlineImages = parsed.inlineImagesJSON.flatMap { try? JSONDecoder().decode([InlineImageDTO].self, from: Data($0.utf8)) } ?? []
        let references = parsed.referencesJSON.flatMap { try? JSONDecoder().decode([String].self, from: Data($0.utf8)) } ?? []
        return MessageDetailDTO(
            uid: UInt32(clamping: parsed.uid),
            messageId: parsed.messageId.isEmpty ? nil : parsed.messageId,
            inReplyTo: parsed.inReplyTo,
            replyTo: parsed.replyTo ?? "",
            references: references,
            from: parsed.from,
            to: parsed.to,
            cc: parsed.cc,
            bcc: parsed.bcc ?? "",
            subject: parsed.subject,
            textBody: parsed.text,
            htmlBody: parsed.html,
            snippet: parsed.snippet,
            otpCode: parsed.hasOTP ? parsed.otpCode : nil,
            signatureCheck: parsed.signatureCheck ?? 0,
            attachmentCount: parsed.attachmentNo,
            attachments: attachments,
            remoteImagesHTML: parsed.remoteImagesHTML,
            inlineImages: inlineImages,
            unsubscribe: MailUnsubscribeDTO(
                https: parsed.unsubscribeHTTPS ?? "", mailto: parsed.unsubscribeMailto ?? "",
                oneClick: parsed.unsubscribeOneClick ?? false, listID: parsed.unsubscribeListID ?? ""
            ),
            signInLink: parsed.signInLink.flatMap { $0.isEmpty ? nil : URL(string: $0) },
            passwordLink: parsed.passwordLink.flatMap { $0.isEmpty ? nil : URL(string: $0) },
            maskCodes: parsed.maskCodesJSON.flatMap { $0.isEmpty ? nil : try? JSONDecoder().decode([String].self, from: Data($0.utf8)) },
            maskLinks: parsed.maskLinksJSON.flatMap { $0.isEmpty ? nil : try? JSONDecoder().decode([String].self, from: Data($0.utf8)) },
            phishing: parsed.phishingJSON.flatMap { $0.isEmpty ? nil : try? JSONDecoder().decode([PhishingSignalDTO].self, from: Data($0.utf8)) } ?? [],
            verifiedDomain: parsed.verifiedDomain,
            calendarICS: parsed.calendarICS,
            security: parsed.securityJSON.flatMap { try? JSONDecoder().decode(MailSecurityDTO.self, from: Data($0.utf8)) },
            receiptRequest: parsed.receiptRequestJSON.flatMap { try? JSONDecoder().decode(MailReceiptRequestDTO.self, from: Data($0.utf8)) },
            report: parsed.reportJSON.flatMap { try? JSONDecoder().decode(MailReportDTO.self, from: Data($0.utf8)) },
            isImportant: parsed.important ?? false,
            ways: parsed.waysJSON.flatMap { try? JSONDecoder().decode([MailWayDTO].self, from: Data($0.utf8)) }
        )
    }

    func startIdle(folder: String) async throws {
        try ensureOpen()
        guard !idleRunning else { return }
        let handle = MobilebridgeNewCancelHandle()
        guard let handle else {
            throw PlatformError(code: .unknown, message: "Could not create an IDLE cancellation handle")
        }
        // The handle is held for the life of the watch: it is what makes
        // stopIdle reach the monitoring connection's Go context, and cancelling
        // the caller's task while IDLE is being established reaches it too.
        let boxed = HandleBox(handle: handle)
        _ = try await bridge(onCancel: .cancel(boxed)) { session, _ in
            try session.startIdle(folder, handle: boxed.handle)
        }
        idleHandle = handle
        idleRunning = true
        idleFolder = folder
    }

    func waitForIdleUpdate(timeoutSeconds: Int) async throws -> Bool {
        try ensureOpen()
        guard idleRunning else {
            throw PlatformError(code: .invalidRequest, message: "IDLE is not running")
        }
        guard let handle = MobilebridgeNewCancelHandle() else {
            throw PlatformError(code: .unknown, message: "Could not create a cancellation handle")
        }
        // A handle per wait, so cancelling the waiting task ends this wait and
        // nothing else: the watch keeps running for the next one.
        let boxed = HandleBox(handle: handle)
        // gobind maps the Go (bool, error) pair onto an ObjC BOOL return plus a
        // BOOL* out-parameter, so the "did it change" answer arrives through
        // ret0_ rather than the Swift return value.
        let changed = BoolBox()
        do {
            _ = try await bridge(onCancel: .cancel(boxed)) { session, _ in
                try session.waitIdle(timeoutSeconds, handle: boxed.handle, ret0_: &changed.value)
            }
        } catch is CancellationError {
            throw CancellationError()
        } catch {
            // The bridge woke this wait because the watch ended on its own (the
            // connection dropped, or it was cancelled) and has already released
            // it. Forgetting it here is what lets the next startIdle build a new
            // watch instead of returning early on a dead one.
            idleRunning = false
            idleFolder = nil
            idleHandle?.cancel()
            idleHandle = nil
            throw error
        }
        return changed.value.boolValue
    }

    func stopIdle() async throws {
        guard !closed, idleRunning else { return }
        idleRunning = false
        idleFolder = nil
        idleHandle?.cancel()
        idleHandle = nil
        _ = try await bridge(onCancel: .none) { session, _ in try session.stopIdle() }
    }

    func disconnect() async throws {
        guard !closed else { return }
        closed = true
        // The watch is torn down before the connection so no callback is left
        // holding a socket the bridge is about to release. Close tears down the
        // IDLE connection itself and interrupts a command still in flight, so it
        // is called directly: a separate StopIdle would first wait behind that
        // command for the session lock.
        idleRunning = false
        idleHandle?.cancel()
        idleHandle = nil
        try await bridge(onCancel: .none) { session, _ in try session.close() }
    }

    private func ensureOpen() throws {
        if closed {
            throw PlatformError(code: .capacityUnavailable, message: "Session is disconnected")
        }
    }

    /// What cancelling the calling task does to a bridge call in flight.
    private enum Interruption: Sendable {
        /// Close the session. The command methods take no cancel handle, so this
        /// is the only way to stop one that is waiting on the server; the IMAP
        /// connection could not be reused after an interrupted command anyway.
        case closeSession
        /// Cancel the handle the call was given.
        case cancel(HandleBox)
        /// Nothing: the call is itself a teardown.
        case none
    }

    /// Wraps one bridge call, converting its NSError into a PlatformError. The
    /// session is captured explicitly so the closure never touches the actor.
    ///
    /// The bridge is synchronous and blocks on the network, so the call runs on
    /// a worker thread. Calling it directly from the actor would occupy a
    /// cooperative-pool thread for the whole round trip, and `stopIdle` — the
    /// call a user reaches for when a fetch looks hung — would queue behind the
    /// very fetch it is meant to interrupt. Cancelling the calling task reaches
    /// the Go side through `onCancel`; the call then returns promptly and is
    /// reported as a `CancellationError`.
    private func bridge<T: Sendable>(
        onCancel interruption: Interruption = .closeSession,
        _ body: @escaping @Sendable (MobilebridgeSession, inout NSError?) throws -> T
    ) async throws -> T {
        let box = SessionBox(session: session)
        // A task that was cancelled before the call starts no network work, and
        // does not take the session down with it.
        try Task.checkCancellation()
        do {
            return try await withTaskCancellationHandler {
                try await withCheckedThrowingContinuation { continuation in
                    DispatchQueue.global(qos: .userInitiated).async {
                        var error: NSError?
                        do {
                            let value = try body(box.session, &error)
                            if let error {
                                continuation.resume(throwing: GoMailEngine.map(error))
                            } else {
                                continuation.resume(returning: value)
                            }
                        } catch let error as PlatformError {
                            continuation.resume(throwing: error)
                        } catch is CancellationError {
                            continuation.resume(throwing: CancellationError())
                        } catch {
                            // gobind throws a Go error from a method that returns `error` (Universe.error), rather
                            // than filling the out-parameter: map it the same way, or callers see no stable code.
                            continuation.resume(throwing: GoMailEngine.map(error as NSError))
                        }
                    }
                }
            } onCancel: {
                switch interruption {
                case .closeSession:
                    // Close interrupts the in-flight command rather than waiting
                    // for it, but it is still a blocking call: off this thread.
                    DispatchQueue.global(qos: .userInitiated).async { try? box.session.close() }
                case .cancel(let handle):
                    handle.handle.cancel()
                case .none:
                    break
                }
            }
        } catch {
            guard Task.isCancelled else { throw error }
            if case .closeSession = interruption {
                closed = true
                idleRunning = false
                idleHandle?.cancel()
                idleHandle = nil
            }
            throw CancellationError()
        }
    }

    private func decode<T: Decodable>(_ type: T.Type, from json: String) throws -> T {
        do {
            return try JSONDecoder().decode(type, from: Data(json.utf8))
        } catch {
            throw PlatformError(code: .unknown, message: "The mail bridge returned an unexpected payload")
        }
    }
}

private struct BridgeFolder: Decodable {
    let name: String
    let delimiter: String
    let attributes: [String]
}

private struct BridgeSelect: Decodable {
    let uidvalidity: UInt32
    let uidnext: UInt32
    /// Absent from a framework built before the count was added.
    let messages: UInt32?
}

/// A header as the bridge writes it (`mobilebridge.MessageInfo`), for IMAP and POP3 alike.
struct BridgeMessage: Decodable {
    let uid: Int64
    let messageId: String
    let subject: String
    let from: String
    let dateMs: Int64
    /// Absent over IMAP, where `dateMs` is the time of arrival, and from a MailCore built before it.
    let arrivedMs: Int64?
    let sizeBytes: Int64
    let isRead: Bool?
    let isStarred: Bool?
    let hasAttachments: Bool?
    let isAnswered: Bool?
    let isBulk: Bool?
    /// Absent (nil) from a MailCore built before categories; "" is primary.
    let category: String?
    /// Absent (nil) from a MailCore built before it.
    let isAutoReply: Bool?
    /// Absent (nil) from a MailCore built before them, and the first also for a header nobody read.
    let asksReceipt: [String]?
    let report: String?
    let isReceiptSent: Bool?
    let isCopied: Bool?
    let inReplyTo: String?
    /// Absent where the mail names no other address than its sender's, and from a MailCore built before it.
    let replyTo: [String]?
    let to: [String]?
    let cc: [String]?
    /// Absent unless the server has the message and does not hand it over.
    let unavailable: Bool?

    var dto: MessageHeaderDTO {
        MessageHeaderDTO(
            uid: UInt32(clamping: uid),
            messageId: messageId.isEmpty ? nil : messageId,
            from: from,
            subject: subject,
            dateMs: dateMs,
            arrivedMs: arrivedMs,
            flags: (isRead == true ? ["\\Seen"] : []) + (isStarred == true ? ["\\Flagged"] : [])
                + (isAnswered == true ? ["\\Answered"] : []) + (isReceiptSent == true ? [MessageHeaderDTO.receiptSentFlag] : []),
            sizeBytes: sizeBytes,
            hasAttachments: hasAttachments == true,
            inReplyTo: inReplyTo.flatMap { $0.isEmpty ? nil : $0 },
            to: to ?? [], cc: cc ?? [], isBulk: isBulk == true,
            category: category,
            isAutoReply: isAutoReply,
            asksReceipt: asksReceipt, report: report,
            isUnavailable: unavailable == true, isCopied: isCopied == true, replyTo: replyTo ?? []
        )
    }
}

private struct BridgeParsed: Decodable {
    let uid: Int64
    let subject: String
    let from: String
    let to: String
    let cc: String
    let bcc: String?
    let messageId: String
    let inReplyTo: String
    let replyTo: String?
    let referencesJSON: String?
    let text: String
    let html: String
    let snippet: String
    let otpCode: String
    let hasOTP: Bool
    let signatureCheck: Int64?
    let attachmentNo: Int
    let attachmentsJSON: String?
    let remoteImagesHTML: String?
    let inlineImagesJSON: String?
    let unsubscribeHTTPS: String?
    let unsubscribeMailto: String?
    let unsubscribeOneClick: Bool?
    let unsubscribeListID: String?
    let signInLink: String?
    let passwordLink: String?
    let maskCodesJSON: String?
    let maskLinksJSON: String?
    let phishingJSON: String?
    let verifiedDomain: String?
    let calendarICS: String?
    let securityJSON: String?
    let receiptRequestJSON: String?
    let reportJSON: String?
    let important: Bool?
    let waysJSON: String?

    /// ParsedMessage carries no JSON tags, so the wire keys are Go's exported
    /// field names. Mapping them here keeps the rest of the engine in Swift
    /// naming and makes a rename on the Go side a compile error rather than a
    /// silently empty string.
    enum CodingKeys: String, CodingKey {
        case uid = "UID"
        case subject = "Subject"
        case from = "From"
        case to = "To"
        case cc = "Cc"
        case bcc = "Bcc"
        case messageId = "MessageID"
        case inReplyTo = "InReplyTo"
        case replyTo = "ReplyTo"
        case referencesJSON = "ReferencesJSON"
        case text = "Text"
        case html = "HTML"
        case snippet = "Snippet"
        case otpCode = "OTPCode"
        case hasOTP = "HasOTP"
        case signatureCheck = "SignatureCheck"
        case attachmentNo = "AttachmentNo"
        case attachmentsJSON = "AttachmentsJSON"
        case remoteImagesHTML = "RemoteImagesHTML"
        case inlineImagesJSON = "InlineImagesJSON"
        case unsubscribeHTTPS = "UnsubscribeHTTPS"
        case unsubscribeMailto = "UnsubscribeMailto"
        case unsubscribeOneClick = "UnsubscribeOneClick"
        case unsubscribeListID = "UnsubscribeListID"
        case signInLink = "SignInLink"
        case passwordLink = "PasswordLink"
        case maskCodesJSON = "MaskCodesJSON"
        case maskLinksJSON = "MaskLinksJSON"
        case phishingJSON = "PhishingJSON"
        case verifiedDomain = "VerifiedDomain"
        case calendarICS = "CalendarICS"
        case securityJSON = "SecurityJSON"
        case receiptRequestJSON = "ReceiptRequestJSON"
        case reportJSON = "ReportJSON"
        case important = "Important", waysJSON = "WaysJSON"
    }
}
