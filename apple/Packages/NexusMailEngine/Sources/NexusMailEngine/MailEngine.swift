import Foundation
import NexusCore

public struct MailAccountConfig: Sendable, Hashable {
    public let host: String
    public let port: Int
    public let tlsMode: String // "tls", "starttls", "none"
    public let username: String
    public let secret: String
    /// An extra trust anchor in PEM form, for a self-hosted node whose IMAP
    /// certificate is issued by a private CA. It is additive: the system roots
    /// still apply and the chain and hostname must still verify, so this cannot
    /// be used to accept an arbitrary certificate.
    public let rootCAPEM: String
    /// "oauth2" when `secret` is an OAuth access token (sent with SASL XOAUTH2), otherwise "password".
    public let authType: String
    /// For SMTP with an access token: send "AUTH XOAUTH2" alone and the response after the server's 334, rather than
    /// on the AUTH line (Outlook). A server that does not take that form gets the one-line form instead.
    public let twoStepXOAUTH2: Bool

    public init(
        host: String,
        port: Int = 993,
        tlsMode: String = "tls",
        username: String,
        secret: String,
        rootCAPEM: String = "",
        authType: String = "password",
        twoStepXOAUTH2: Bool = false
    ) {
        self.host = host
        self.port = port
        self.tlsMode = tlsMode
        self.username = username
        self.secret = secret
        self.rootCAPEM = rootCAPEM
        self.authType = authType
        self.twoStepXOAUTH2 = twoStepXOAUTH2
    }
}

public struct FolderDTO: Sendable, Hashable, Codable {
    public let name: String
    public let delimiter: String
    public let attributes: [String]
    /// On the inbox of a list known to leave folders out: a folder missing from it may still be on the server.
    public static let partialList = "partial-list"

    public init(name: String, delimiter: String = "/", attributes: [String] = []) {
        self.name = name
        self.delimiter = delimiter
        self.attributes = attributes
    }
}

public struct MessageHeaderDTO: Sendable, Hashable, Codable {
    public let uid: UInt32
    /// The RFC 5322 `Message-ID`, angle brackets included. It is optional
    /// because the header is not guaranteed to exist: a draft appended by a
    /// client that omits it, or a message from a broken sender, has none. An
    /// empty string would claim the server returned one, which is the same lie
    /// by omission this field used to tell.
    public let messageId: String?
    public let from: String
    public let subject: String
    public let dateMs: Int64
    public let flags: [String]
    public let sizeBytes: Int64
    /// A guess from the top-level Content-Type (multipart/mixed); the parsed body replaces it once fetched.
    public let hasAttachments: Bool
    /// The first `In-Reply-To` message ID, angle brackets included: what this message answers.
    public let inReplyTo: String?
    /// The recipients' addresses, lower case: enough to tell mail addressed to the reader from a copy.
    public let to: [String]
    public let cc: [String]
    /// Sent to a list or by a machine (List-Id, List-Unsubscribe, Precedence, Auto-Submitted).
    public let isBulk: Bool
    /// The inbox category the engine read from the header: "" for mail a person wrote, "subscription" or
    /// "notification". Nil when the engine did not say (a MailCore from before categories, Graph): the list then
    /// estimates it from `isBulk` and the sender.
    public let category: String?
    /// An automatic answer to a message, such as an out-of-office note, by the header. Nil when the engine does not say:
    /// the follow-ups then go by the subject.
    public let isAutoReply: Bool?

    public init(
        uid: UInt32,
        messageId: String? = nil,
        from: String,
        subject: String,
        dateMs: Int64,
        flags: [String] = [],
        sizeBytes: Int64 = 0,
        hasAttachments: Bool = false,
        inReplyTo: String? = nil,
        to: [String] = [],
        cc: [String] = [],
        isBulk: Bool = false,
        category: String? = nil,
        isAutoReply: Bool? = nil
    ) {
        self.uid = uid
        self.messageId = messageId
        self.from = from
        self.subject = subject
        self.dateMs = dateMs
        self.flags = flags
        self.sizeBytes = sizeBytes
        self.hasAttachments = hasAttachments
        self.inReplyTo = inReplyTo
        self.to = to
        self.cc = cc
        self.isBulk = isBulk
        self.category = category
        self.isAutoReply = isAutoReply
    }

    private enum CodingKeys: String, CodingKey {
        case uid, messageId, from, subject, dateMs, flags, sizeBytes, hasAttachments, inReplyTo, to, cc, isBulk, category,
             isAutoReply
    }

    /// Headers encoded before the attachment hint existed decode without one.
    public init(from decoder: any Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        uid = try c.decode(UInt32.self, forKey: .uid)
        messageId = try c.decodeIfPresent(String.self, forKey: .messageId)
        from = try c.decode(String.self, forKey: .from)
        subject = try c.decode(String.self, forKey: .subject)
        dateMs = try c.decode(Int64.self, forKey: .dateMs)
        flags = try c.decode([String].self, forKey: .flags)
        sizeBytes = try c.decode(Int64.self, forKey: .sizeBytes)
        hasAttachments = try c.decodeIfPresent(Bool.self, forKey: .hasAttachments) ?? false
        // Headers encoded before reply tracking decode without these.
        inReplyTo = try c.decodeIfPresent(String.self, forKey: .inReplyTo)
        to = try c.decodeIfPresent([String].self, forKey: .to) ?? []
        cc = try c.decodeIfPresent([String].self, forKey: .cc) ?? []
        isBulk = try c.decodeIfPresent(Bool.self, forKey: .isBulk) ?? false
        category = try c.decodeIfPresent(String.self, forKey: .category)
        isAutoReply = try c.decodeIfPresent(Bool.self, forKey: .isAutoReply)
    }

    /// Replied to (`\Answered`), here or in another client.
    public var isAnswered: Bool { flags.contains { $0.caseInsensitiveCompare("\\Answered") == .orderedSame } }

    /// Read (`\Seen`), here or in another client.
    public var isSeen: Bool { flags.contains { $0.caseInsensitiveCompare("\\Seen") == .orderedSame } }
}

/// One message's parsed body, as returned by the bridge's MIME parser.
///
/// Every field is the parser's own output; nothing is synthesised. The OTP code
/// is present only when the shared detector actually matched, so an empty
/// `otpCode` means "no code found", never "not looked for".
/// One attachment of a fetched message: what the reader lists. The bytes stay on the server until the user asks for
/// them through `MailEngineSession.saveAttachment`.
public struct AttachmentInfoDTO: Sendable, Hashable, Codable, Identifiable {
    /// The position `saveAttachment` takes; stable for a given message.
    public let index: Int
    public let filename: String
    public let contentType: String
    public let sizeBytes: Int64
    /// Set for a part referenced from the HTML by `cid:`; such a part is usually shown inline already.
    public let contentId: String

    public var id: Int { index }

    public init(index: Int, filename: String, contentType: String, sizeBytes: Int64, contentId: String = "") {
        self.index = index; self.filename = filename; self.contentType = contentType
        self.sizeBytes = sizeBytes; self.contentId = contentId
    }

    enum CodingKeys: String, CodingKey {
        case index = "Index", filename = "Filename", contentType = "ContentType", sizeBytes = "SizeBytes", contentId = "ContentID"
    }
}

public struct InlineImageDTO: Sendable, Hashable, Codable {
    public let contentId: String
    public let mimeType: String
    public let data: Data
    public init(contentId: String, mimeType: String, data: Data) {
        self.contentId = contentId; self.mimeType = mimeType; self.data = data
    }
}

public struct MessageDetailDTO: Sendable, Hashable, Codable {
    public let uid: UInt32
    public let messageId: String?
    public let inReplyTo: String
    public let replyTo: String
    public let references: [String]
    public let from: String
    public let to: String
    public let cc: String
    public let subject: String
    public let textBody: String
    public let htmlBody: String
    public let snippet: String
    public let otpCode: String?
    /// The domain whose DKIM signature verified on the device and vouches for `from`; checked only for a message
    /// with a code, nil when unchecked, unsigned or not verified (the bridge's `SignedBy`). Nil too while
    /// `signatureCheck` is not zero: `GoMailEngine.signatureChecked` waits for the answer.
    public private(set) var signedBy: String?
    /// The bridge's number for a check that was still running when the text was handed over; zero when there is none.
    /// It means nothing to another launch, so it is not encoded.
    public private(set) var signatureCheck: Int64 = 0
    public let attachmentCount: Int
    public let attachments: [AttachmentInfoDTO]
    public let remoteImagesHTML: String?
    public let inlineImages: [InlineImageDTO]
    /// What the message's List-Unsubscribe header offers. Nil for a body cached before it was read, which is not the
    /// same as a message that offers nothing (an empty `MailUnsubscribeDTO`).
    public let unsubscribe: MailUnsubscribeDTO?
    /// The message's one https sign-in or verification link ("magic link"), nil when it has none, more than one, or
    /// the body was cached before links were looked for.
    public let signInLink: URL?
    /// Reasons to doubt who sent the message (the bridge's `PhishingJSON`, `mail.DetectPhishing`), danger first. Empty
    /// when there are none, and for a body cached before they were looked for.
    public let phishing: [PhishingSignalDTO]
    /// The From domain when the receiving provider's own results confirm the message came from it (the bridge's
    /// `VerifiedDomain`); nil otherwise, and for a body cached before it was looked for.
    public let verifiedDomain: String?
    /// The message's first iCalendar object (an invitation's `text/calendar` part or its .ics attachment), at most
    /// 256 KB; nil when it has none, and for a body cached before calendars were read (the bridge's `CalendarICS`).
    public let calendarICS: String?
    /// The message's S/MIME signature and whether it is encrypted (the bridge's `SecurityJSON`). Nil for a body cached
    /// before either was looked at, which is not the same as an ordinary message (an empty `MailSecurityDTO`).
    public let security: MailSecurityDTO?

    public init(
        uid: UInt32,
        messageId: String? = nil,
        inReplyTo: String = "",
        replyTo: String = "",
        references: [String] = [],
        from: String,
        to: String,
        cc: String = "",
        subject: String,
        textBody: String,
        htmlBody: String,
        snippet: String = "",
        otpCode: String? = nil,
        signedBy: String? = nil,
        signatureCheck: Int64 = 0,
        attachmentCount: Int = 0,
        attachments: [AttachmentInfoDTO] = [],
        remoteImagesHTML: String? = nil,
        inlineImages: [InlineImageDTO] = [],
        unsubscribe: MailUnsubscribeDTO? = nil,
        signInLink: URL? = nil,
        phishing: [PhishingSignalDTO] = [],
        verifiedDomain: String? = nil,
        calendarICS: String? = nil,
        security: MailSecurityDTO? = nil
    ) {
        self.uid = uid
        self.messageId = messageId
        self.inReplyTo = inReplyTo
        self.replyTo = replyTo
        self.references = references
        self.from = from
        self.to = to
        self.cc = cc
        self.subject = subject
        self.textBody = textBody
        self.htmlBody = htmlBody
        self.snippet = snippet
        self.otpCode = otpCode
        self.signedBy = signedBy
        self.signatureCheck = signatureCheck
        self.attachmentCount = attachmentCount
        self.attachments = attachments
        self.remoteImagesHTML = remoteImagesHTML
        self.inlineImages = inlineImages
        self.unsubscribe = unsubscribe
        self.signInLink = signInLink.flatMap { $0.scheme?.lowercased() == "https" && $0.host != nil ? $0 : nil }
        self.phishing = phishing
        self.verifiedDomain = verifiedDomain.flatMap { $0.isEmpty ? nil : $0 }
        self.calendarICS = calendarICS.flatMap { $0.isEmpty ? nil : $0 }
        self.security = security
    }

    private enum CodingKeys: String, CodingKey {
        case uid, messageId, inReplyTo, replyTo, references, from, to, cc, subject, textBody, htmlBody, snippet, otpCode, signedBy,
             attachmentCount, attachments, remoteImagesHTML, inlineImages, unsubscribe, signInLink, phishing, verifiedDomain,
             calendarICS, security
    }

    /// The same message once its signature check has answered.
    public func signed(by domain: String) -> MessageDetailDTO {
        var checked = self
        checked.signedBy = domain.isEmpty ? nil : domain
        checked.signatureCheck = 0
        return checked
    }

    public init(from decoder: any Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        uid = try c.decode(UInt32.self, forKey: .uid)
        messageId = try c.decodeIfPresent(String.self, forKey: .messageId)
        inReplyTo = try c.decode(String.self, forKey: .inReplyTo)
        replyTo = try c.decodeIfPresent(String.self, forKey: .replyTo) ?? ""
        references = try c.decodeIfPresent([String].self, forKey: .references) ?? []
        from = try c.decode(String.self, forKey: .from)
        to = try c.decode(String.self, forKey: .to)
        cc = try c.decode(String.self, forKey: .cc)
        subject = try c.decode(String.self, forKey: .subject)
        textBody = try c.decode(String.self, forKey: .textBody)
        htmlBody = try c.decode(String.self, forKey: .htmlBody)
        snippet = try c.decode(String.self, forKey: .snippet)
        otpCode = try c.decodeIfPresent(String.self, forKey: .otpCode)
        signedBy = try c.decodeIfPresent(String.self, forKey: .signedBy)
        attachmentCount = try c.decode(Int.self, forKey: .attachmentCount)
        // Bodies cached before attachments were listed decode with none; the next fetch fills them in.
        attachments = try c.decodeIfPresent([AttachmentInfoDTO].self, forKey: .attachments) ?? []
        remoteImagesHTML = try c.decodeIfPresent(String.self, forKey: .remoteImagesHTML)
        inlineImages = try c.decodeIfPresent([InlineImageDTO].self, forKey: .inlineImages) ?? []
        unsubscribe = try c.decodeIfPresent(MailUnsubscribeDTO.self, forKey: .unsubscribe)
        signInLink = try c.decodeIfPresent(URL.self, forKey: .signInLink)
            .flatMap { $0.scheme?.lowercased() == "https" && $0.host != nil ? $0 : nil }
        phishing = try c.decodeIfPresent([PhishingSignalDTO].self, forKey: .phishing) ?? []
        verifiedDomain = try c.decodeIfPresent(String.self, forKey: .verifiedDomain).flatMap { $0.isEmpty ? nil : $0 }
        calendarICS = try c.decodeIfPresent(String.self, forKey: .calendarICS).flatMap { $0.isEmpty ? nil : $0 }
        security = try c.decodeIfPresent(MailSecurityDTO.self, forKey: .security)
    }

    /// A body cached before signatures were read, of a message that is signed or encrypted: it lists the signature or
    /// the whole wrapped message as a file, and a signed message's own text may be missing. Worth fetching again.
    public var predatesSecurityCheck: Bool {
        security == nil && attachments.contains { attachment in
            ["application/pkcs7-signature", "application/x-pkcs7-signature", "application/pkcs7-mime",
             "application/x-pkcs7-mime", "application/pgp-encrypted"].contains(attachment.contentType.lowercased())
                || ["smime.p7s", "smime.p7m"].contains(attachment.filename.lowercased())
        }
    }
}

/// How a message as a whole is protected, as the engine read it on the device (`mail.MessageSecurity`).
public struct MailSecurityDTO: Sendable, Hashable, Codable {
    public enum Encryption: String, Sendable, Hashable, Codable { case smime, pgp }

    /// Set when the body is encrypted, which this app cannot undo.
    public let encrypted: Encryption?
    /// The S/MIME signature over the whole body.
    public let signature: MailSignatureDTO?

    public init(encrypted: Encryption? = nil, signature: MailSignatureDTO? = nil) {
        self.encrypted = encrypted; self.signature = signature
    }

    public init(from decoder: any Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        encrypted = try c.decodeIfPresent(String.self, forKey: .encrypted).flatMap(Encryption.init(rawValue:))
        signature = try c.decodeIfPresent(MailSignatureDTO.self, forKey: .signature)
    }
}

/// An S/MIME signature as the engine checked it (`mail.MessageSignature`): only that the body is what the certificate's
/// holder signed. `name`, `issuer` and `addresses` are the certificate's own words, which anybody can put in one; they
/// mean something once the system trusts `certificates` (DER, the signer's first).
public struct MailSignatureDTO: Sendable, Hashable, Codable {
    public enum Status: String, Sendable, Hashable, Codable { case intact, altered, unchecked }

    public let status: Status
    /// Why it was not checked, a stable machine code: `algorithm`, `signing-time`, `key-usage`, `malformed`, `too-large`.
    public let reason: String
    public let name: String
    public let addresses: [String]
    public let issuer: String
    /// The certificate's validity, Unix milliseconds; 0 when there is no certificate.
    public let notBefore: Int64
    public let notAfter: Int64
    /// The message has one From address, and the certificate is for it.
    public let fromMatches: Bool
    public let certificates: [Data]

    public init(
        status: Status, reason: String = "", name: String = "", addresses: [String] = [], issuer: String = "",
        notBefore: Int64 = 0, notAfter: Int64 = 0, fromMatches: Bool = false, certificates: [Data] = []
    ) {
        self.status = status; self.reason = reason; self.name = name; self.addresses = addresses; self.issuer = issuer
        self.notBefore = notBefore; self.notAfter = notAfter; self.fromMatches = fromMatches
        self.certificates = certificates
    }

    public init(from decoder: any Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        // A status this version does not know says nothing good about the message.
        status = Status(rawValue: try c.decode(String.self, forKey: .status)) ?? .unchecked
        reason = try c.decodeIfPresent(String.self, forKey: .reason) ?? ""
        name = try c.decodeIfPresent(String.self, forKey: .name) ?? ""
        addresses = try c.decodeIfPresent([String].self, forKey: .addresses) ?? []
        issuer = try c.decodeIfPresent(String.self, forKey: .issuer) ?? ""
        notBefore = try c.decodeIfPresent(Int64.self, forKey: .notBefore) ?? 0
        notAfter = try c.decodeIfPresent(Int64.self, forKey: .notAfter) ?? 0
        fromMatches = try c.decodeIfPresent(Bool.self, forKey: .fromMatches) ?? false
        certificates = try c.decodeIfPresent([Data].self, forKey: .certificates) ?? []
    }
}

/// One reason to doubt who sent a message, as the engine found it on the device (`mail.PhishingSignal`). `kind` and
/// `level` are stable machine codes the app words itself; `shown` is what the message shows (a display name, a link's
/// text), `actual` what is really there (the sender's domain, the link's host), `href` the link for the link kinds.
public struct PhishingSignalDTO: Sendable, Hashable, Codable {
    public let kind: String
    public let level: String
    public let brand: String
    public let shown: String
    public let actual: String
    public let href: String

    public init(kind: String, level: String, brand: String = "", shown: String = "", actual: String = "", href: String = "") {
        self.kind = kind; self.level = level; self.brand = brand; self.shown = shown; self.actual = actual; self.href = href
    }

    public init(from decoder: any Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        kind = try c.decode(String.self, forKey: .kind)
        level = try c.decode(String.self, forKey: .level)
        brand = try c.decodeIfPresent(String.self, forKey: .brand) ?? ""
        shown = try c.decodeIfPresent(String.self, forKey: .shown) ?? ""
        actual = try c.decodeIfPresent(String.self, forKey: .actual) ?? ""
        href = try c.decodeIfPresent(String.self, forKey: .href) ?? ""
    }
}

/// A message's List-Unsubscribe header (RFC 2369) with RFC 8058's one-click flag, as the bridge read it. Only https and
/// mailto addresses are kept; `oneClick` needs the https one.
public struct MailUnsubscribeDTO: Sendable, Hashable, Codable {
    public let https: URL?
    public let mailto: URL?
    public let oneClick: Bool
    /// The list's List-Id identifier, lower case; nil when the message names none, and for a body cached before it
    /// was read. The reader remembers an unsubscribe by it.
    public let listID: String?

    public init(https: URL? = nil, mailto: URL? = nil, oneClick: Bool = false, listID: String? = nil) {
        self.https = https
        self.mailto = mailto
        self.oneClick = oneClick && https != nil
        self.listID = listID.flatMap { $0.isEmpty ? nil : $0.lowercased() }
    }

    /// From the bridge's strings: an address that does not parse, or has another scheme, is dropped.
    public init(https: String, mailto: String, oneClick: Bool, listID: String = "") {
        let web = URL(string: https).flatMap { $0.scheme?.lowercased() == "https" ? $0 : nil }
        let mail = URL(string: mailto).flatMap { $0.scheme?.lowercased() == "mailto" ? $0 : nil }
        self.init(https: web, mailto: mail, oneClick: oneClick, listID: listID)
    }

    public var isEmpty: Bool { https == nil && mailto == nil }
}

/// Where a folder stands on the server, as SELECT reports it.
public struct FolderStateDTO: Sendable, Hashable {
    public let uidvalidity: UInt32
    public let uidnext: UInt32
    /// The EXISTS count. Nil when the session cannot tell; then a removal made elsewhere is found only inside the
    /// newest page.
    public let messages: UInt32?

    public init(uidvalidity: UInt32, uidnext: UInt32, messages: UInt32?) {
        self.uidvalidity = uidvalidity
        self.uidnext = uidnext
        self.messages = messages
    }
}

/// What this device has cached of one folder, to compare with the server (`MailEngineSession.compareCache`): the UIDs,
/// and which of those it shows as unread, starred and answered.
public struct CachedMessagesDTO: Sendable, Hashable, Codable {
    public var uids: [UInt32]
    public var unread: [UInt32]
    public var starred: [UInt32]
    public var answered: [UInt32]

    public init(uids: [UInt32], unread: [UInt32] = [], starred: [UInt32] = [], answered: [UInt32] = []) {
        self.uids = uids
        self.unread = unread
        self.starred = starred
        self.answered = answered
    }
}

/// Where the server differs from what was cached. Mail that is as it was cached is not named.
public struct CacheDifferencesDTO: Sendable, Hashable, Codable {
    /// Not in the server's list of the folder. A list that leaves a message out is no proof that it is gone.
    public var missing: [UInt32]
    public var read: [UInt32]
    public var unread: [UInt32]
    public var starred: [UInt32]
    public var unstarred: [UInt32]
    /// Answered in another client. The reverse is not told: a reply sent from here marks the message in the app alone.
    public var answered: [UInt32]

    public init(
        missing: [UInt32] = [], read: [UInt32] = [], unread: [UInt32] = [], starred: [UInt32] = [], unstarred: [UInt32] = [],
        answered: [UInt32] = []
    ) {
        self.missing = missing
        self.read = read
        self.unread = unread
        self.starred = starred
        self.unstarred = unstarred
        self.answered = answered
    }
}

public struct FolderSyncResultDTO: Sendable, Hashable, Codable {
    public let folder: String
    public let uidvalidity: UInt32
    public let uidnext: UInt32
    public let messages: [MessageHeaderDTO]

    public init(folder: String, uidvalidity: UInt32, uidnext: UInt32, messages: [MessageHeaderDTO]) {
        self.folder = folder
        self.uidvalidity = uidvalidity
        self.uidnext = uidnext
        self.messages = messages
    }
}

/// Abstract boundary protocol decoupling the Swift client from the Go MailCore runtime.
public protocol MailEngineProtocol: Sendable {
    func connect(config: MailAccountConfig) async throws -> any MailEngineSession
    func connectForSignIn(config: MailAccountConfig) async throws -> any MailEngineSession
    /// Logs in to an SMTP submission server and quits without sending, to check settings before they are saved.
    func probeSubmission(config: MailAccountConfig) async throws
    /// Routes every later mail connection through a proxy, or directly with nil (`MailProxyConfiguration`).
    func setMailProxy(_ configuration: MailProxyConfiguration?) throws
    /// Reaches host:port through a proxy without changing the one in use; returns the milliseconds it took.
    func probeMailProxy(_ configuration: MailProxyConfiguration, host: String, port: Int, implicitTLS: Bool) async throws -> Int
    /// Starts forwarding for the person's other devices (`MailRelay.swift`), or replaces the key; returns the port.
    func startMailRelay(key: Data) throws -> Int
    func stopMailRelay()
    func mailRelayStatus() -> MailRelayHostStatus
    /// Lets later mail connections fall back to the person's Mac, or removes that with nil.
    func setMailRelayRoute(_ route: MailRelayRoute?) throws
    /// Checks in with the relay at `address`: both ends prove the key and the Mac shows this device as connected.
    /// A Mac with another key fails with `authenticationRequired`.
    func pingMailRelay(address: String, key: Data, deviceName: String) async throws
    func mailRelayRouteStatus() -> MailRelayRouteStatus
    /// The loopback SOCKS5 entry that carries the app's own HTTPS requests on the same path, relay included.
    func startMailRelayLoopback() throws -> MailProxyConfiguration
}

extension MailEngineProtocol {
    public func connectForSignIn(config: MailAccountConfig) async throws -> any MailEngineSession {
        try await connect(config: config)
    }
}

/// A connected, stateful mail session managing dual connections and folders.
public protocol MailEngineSession: Sendable {
    /// Fixed protocol fields from the login exchange, for local diagnostics.
    var loginSummary: String { get }
    func setSeen(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws
    func archiveMessage(folder: String, uidvalidity: UInt32, uid: UInt32) async throws
    /// Sets or clears the star (IMAP `\Flagged`) on these UIDs; a changed UIDVALIDITY or a missing UID fails.
    func setFlagged(folder: String, uidvalidity: UInt32, uids: [UInt32], flagged: Bool) async throws
    /// Moves one message to the provider's junk mailbox, which must already exist.
    func moveToJunk(folder: String, uidvalidity: UInt32, uid: UInt32) async throws
    /// Moves one message to the provider's trash mailbox. Never erases: no trash mailbox, or a message already in
    /// it, is an error.
    func deleteMessage(folder: String, uidvalidity: UInt32, uid: UInt32) async throws
    /// Removes `\Seen` (mark as unread) on these UIDs; a changed UIDVALIDITY or a missing UID fails.
    func clearSeen(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws
    /// Archives exactly these UIDs in one command; if any of them is gone, nothing moves.
    func archiveMessages(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws
    /// Moves exactly these UIDs to the trash in one command, under the rules of `deleteMessage`.
    func deleteMessages(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws
    /// Moves exactly these UIDs to `destination`, a mailbox the server lists under exactly that name. Nothing is
    /// created.
    func moveMessages(folder: String, uidvalidity: UInt32, uids: [UInt32], to destination: String) async throws
    func listFolders() async throws -> [FolderDTO]
    func selectFolder(name: String) async throws -> (uidvalidity: UInt32, uidnext: UInt32)
    /// `selectFolder` with the folder's message count, when the session can report it.
    func folderState(name: String) async throws -> FolderStateDTO
    /// Where the folder stood a moment ago, when this session was just asked that; otherwise it asks. For a sync that
    /// starts because of the answer: mail that comes between the two is found by whoever looks next.
    func recentFolderState(name: String) async throws -> FolderStateDTO
    func fetchBatch(folder: String, uids: [UInt32]) async throws -> [MessageHeaderDTO]
    /// The newest `limit` headers, newest first. Used for a first screen only;
    /// anything that must return a specific message uses `fetchBatch`.
    func latestHeaders(folder: String, limit: Int) async throws -> [MessageHeaderDTO]
    /// Up to `limit` headers with UIDs below `uid`, in a mailbox whose UIDVALIDITY must still be `uidvalidity`: the
    /// next page back. Empty means nothing is older.
    func headers(folder: String, uidvalidity: UInt32, before uid: UInt32, limit: Int) async throws -> [MessageHeaderDTO]
    /// The newest `limit` headers the server finds for `query` in headers or body (IMAP SEARCH TEXT), in a mailbox
    /// whose UIDVALIDITY must still be `uidvalidity`.
    func search(folder: String, uidvalidity: UInt32, query: String, limit: Int) async throws -> [MessageHeaderDTO]
    /// The headers of the messages in a mailbox whose Message-ID is exactly `messageID`, however old; empty when there
    /// is none. The mailbox's UIDVALIDITY must still be `uidvalidity`. A session that cannot look one up refuses with
    /// `capabilityNotAllowed`.
    func find(folder: String, uidvalidity: UInt32, messageID: String) async throws -> [MessageHeaderDTO]
    /// The headers of the mail received since `sinceMs` that is not among `cached`, in a mailbox whose UIDVALIDITY must still be
    /// `uidvalidity`: for a session that lists by date and gives its own numbers, where no question by number finds a message
    /// this device has not seen. nil from any other, which is asked by UID (`fetchBatch`).
    func missingHeaders(folder: String, uidvalidity: UInt32, sinceMs: Int64, cached: Set<UInt32>) async throws -> [MessageHeaderDTO]?
    /// The newest `limit` headers of mail starred on the server (IMAP SEARCH FLAGGED), in a mailbox whose UIDVALIDITY
    /// must still be `uidvalidity`.
    func flaggedHeaders(folder: String, uidvalidity: UInt32, limit: Int) async throws -> [MessageHeaderDTO]
    /// Where the server differs from what this device has cached of a folder, told by UID without reading a header: at
    /// most 10,000 messages at a time, in a mailbox whose UIDVALIDITY must still be `uidvalidity`. nil when the session
    /// has no such question to ask, or its server refuses to answer it: the caller then reads the headers (`fetchBatch`).
    func compareCache(folder: String, uidvalidity: UInt32, with cached: CachedMessagesDTO) async throws -> CacheDifferencesDTO?
    /// One message's parsed body by UID. Throws `.invalidRequest` when the UID
    /// is not in the mailbox, rather than returning an empty body that would
    /// render as a blank message.
    func fetchMessage(folder: String, uid: UInt32) async throws -> MessageDetailDTO
    func fetchMessage(folder: String, uid: UInt32, uidvalidity: UInt32) async throws -> MessageDetailDTO
    /// The same for a message shorter than `atMost` bytes, and nil for any other, once that much of it came. For a
    /// connection that has other work to do, which a large attachment must not hold. A session whose requests do not wait
    /// for each other reads any message.
    func fetchSmallMessage(folder: String, uid: UInt32, uidvalidity: UInt32, atMost: Int) async throws -> MessageDetailDTO?
    /// Writes one attachment of a message to `destination` (a file URL in the app's container) and returns what it
    /// wrote. A changed UIDVALIDITY or a missing attachment fails; the bytes never pass through memory twice.
    func saveAttachment(folder: String, uid: UInt32, uidvalidity: UInt32, index: Int, to destination: URL) async throws -> AttachmentInfoDTO
    /// Writes the message's original as the provider keeps it (its .eml) to `destination`, a file URL, and returns
    /// its size. The message stays unread. A changed UIDVALIDITY fails.
    func saveRawMessage(folder: String, uid: UInt32, uidvalidity: UInt32, to destination: URL) async throws -> Int64
    /// Starts IDLE on the session's monitoring connection. Throws when the
    /// server does not advertise the capability, which the caller is expected to
    /// treat as "poll instead" rather than as a failure.
    func startIdle(folder: String) async throws
    /// Blocks until the watched folder changes or the timeout elapses, and
    /// reports whether a change was seen. `timeoutSeconds == 0` waits forever.
    func waitForIdleUpdate(timeoutSeconds: Int) async throws -> Bool
    func stopIdle() async throws
    func disconnect() async throws
    /// How often to look for new mail on a session with no IDLE to wait on (Microsoft Graph's: `GraphMailSession`);
    /// nil for an IMAP session, which tries IDLE first.
    var pollSeconds: Int? { get }
    /// On a polled session, whether the folder changed since the last time this was asked (new mail, a message read,
    /// removed or moved elsewhere), in one cheap request. nil when the session cannot tell (no IDLE-less check of its
    /// own, the first call, or the check failed): the caller then looks at the folder's state as before.
    func changedSinceLastCheck(folder: String) async -> Bool?
}

extension MailEngineSession {
    public var loginSummary: String { "" }
    public var pollSeconds: Int? { nil }
    public func changedSinceLastCheck(folder: String) async -> Bool? { nil }
    public func compareCache(folder: String, uidvalidity: UInt32, with cached: CachedMessagesDTO) async throws -> CacheDifferencesDTO? { nil }
    public func missingHeaders(folder: String, uidvalidity: UInt32, sinceMs: Int64, cached: Set<UInt32>) async throws -> [MessageHeaderDTO]? { nil }
    public func folderState(name: String) async throws -> FolderStateDTO {
        let selected = try await selectFolder(name: name)
        return FolderStateDTO(uidvalidity: selected.uidvalidity, uidnext: selected.uidnext, messages: nil)
    }
    public func recentFolderState(name: String) async throws -> FolderStateDTO { try await folderState(name: name) }
    public func fetchSmallMessage(folder: String, uid: UInt32, uidvalidity: UInt32, atMost: Int) async throws -> MessageDetailDTO? {
        try await fetchMessage(folder: folder, uid: uid, uidvalidity: uidvalidity)
    }
    public func setSeen(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "此邮箱连接不支持标记已读。"))
    }
    public func archiveMessage(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "此邮箱连接不支持归档。"))
    }
    public func setFlagged(folder: String, uidvalidity: UInt32, uids: [UInt32], flagged: Bool) async throws {
        throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "此邮箱连接不支持收藏。"))
    }
    public func moveToJunk(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "此邮箱连接不支持移到垃圾邮件。"))
    }
    public func deleteMessage(folder: String, uidvalidity: UInt32, uid: UInt32) async throws {
        throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "此邮箱连接不支持删除。"))
    }
    public func saveAttachment(folder: String, uid: UInt32, uidvalidity: UInt32, index: Int, to destination: URL) async throws -> AttachmentInfoDTO {
        throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "此邮箱连接不支持下载附件。"))
    }
    public func saveRawMessage(folder: String, uid: UInt32, uidvalidity: UInt32, to destination: URL) async throws -> Int64 {
        throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "此邮箱连接不支持导出原件。"))
    }
    public func headers(folder: String, uidvalidity: UInt32, before uid: UInt32, limit: Int) async throws -> [MessageHeaderDTO] {
        throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "此邮箱连接不支持加载更早的邮件。"))
    }
    public func clearSeen(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "此邮箱连接不支持标记未读。"))
    }
    public func search(folder: String, uidvalidity: UInt32, query: String, limit: Int) async throws -> [MessageHeaderDTO] {
        throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "此邮箱连接不支持服务器搜索。"))
    }
    public func find(folder: String, uidvalidity: UInt32, messageID: String) async throws -> [MessageHeaderDTO] {
        throw PlatformError(code: .capabilityNotAllowed, message: "the session has no lookup by Message-ID")
    }
    public func flaggedHeaders(folder: String, uidvalidity: UInt32, limit: Int) async throws -> [MessageHeaderDTO] {
        throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "此邮箱连接不支持加载更早的邮件。"))
    }
    /// A session without a batch command archives one UID at a time.
    public func archiveMessages(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        for uid in uids { try await archiveMessage(folder: folder, uidvalidity: uidvalidity, uid: uid) }
    }
    public func deleteMessages(folder: String, uidvalidity: UInt32, uids: [UInt32]) async throws {
        for uid in uids { try await deleteMessage(folder: folder, uidvalidity: uidvalidity, uid: uid) }
    }
    public func moveMessages(folder: String, uidvalidity: UInt32, uids: [UInt32], to destination: String) async throws {
        throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "此邮箱连接不支持移动邮件。"))
    }
    public func fetchMessage(folder: String, uid: UInt32, uidvalidity: UInt32) async throws -> MessageDetailDTO {
        let selected = try await selectFolder(name: folder)
        guard uidvalidity > 0, selected.uidvalidity == uidvalidity else {
            throw PlatformError(
                code: .revisionConflict, message: String(localized: "邮箱已更新，请刷新邮件列表后重试。"),
                reason: PlatformErrorReason.mailboxEpochChanged
            )
        }
        return try await fetchMessage(folder: folder, uid: uid)
    }
}
