import Foundation
import MailCore
import NexusCore

/// The app's drafts in the Drafts folder of an Outlook mailbox read over Microsoft Graph: the same documents
/// `GoMailDraftTransport` appends over IMAP (composed and read by the same Go code), so a draft written on one device
/// opens the same on another, and Outlook's own apps show it in Drafts.
///
/// Graph names a copy by an id, not a UID. A copy's "UID" here is the time Graph last changed it, in milliseconds:
/// a newer save (a new copy) or an edit in another client both give a larger one, which is what the draft sync reads
/// from a UID. `mailbox` is "Drafts", its UIDVALIDITY the hash of the folder's id. The ids behind the UIDs come from
/// the last listing (`fetch` lists again when it has none).
///
/// Each save creates a new copy and removes the older copies of the same draft, as over IMAP; a copy is removed for
/// good (`permanentDelete`), not moved to Deleted Items, which every save would otherwise fill. `bcc` and the
/// attachments of a draft too large for one request are added to the copy afterwards, as `GraphMailSender` does.
/// The `imap` argument is not used: the transport is made for one account.
public struct GraphDraftTransport: MailDraftTransport {
    public static let mailbox = "Drafts"
    /// The newest copies one listing reads.
    static let listLimit = 500

    let http: any GraphHTTP
    let token: @Sendable (Bool) async throws -> String
    private let memo = Memo()

    public init(http: any GraphHTTP, token: @escaping @Sendable (Bool) async throws -> String) {
        self.http = http
        self.token = token
    }

    private final class Memo: @unchecked Sendable {
        private let lock = NSLock()
        private var ids: [Int64: String] = [:]
        private var folder: String?
        func remember(_ ids: [Int64: String]) { lock.withLock { self.ids = ids } }
        func id(_ uid: Int64) -> String? { lock.withLock { ids[uid] } }
        var draftsFolder: String? {
            get { lock.withLock { folder } }
            set { lock.withLock { folder = newValue } }
        }
    }

    // MARK: MailDraftTransport

    public func save(imap: MailAccountConfig, draft: OutgoingDraftDTO) async throws -> RemoteDraftLocation {
        try Task.checkCancellation()
        let json = String(decoding: try JSONEncoder().encode(draft), as: UTF8.self)
        let sender = draft.message.fromAddress
        let described: String = try await Task.detached(priority: .utility) {
            var error: NSError?
            let value = MobilebridgeComposeGraphSavedDraft(sender, json, &error)
            if let error { throw GoMailEngine.map(error) }
            return value
        }.value
        let composed = try Self.decode(Composed.self, Data(described.utf8))
        guard let validity = try await draftsValidity() else {
            throw PlatformError(code: .resourceNotFound, message: "graph: the mailbox has no drafts folder")
        }
        let unanswered = RemoteDraftLocation(mailbox: "", uidValidity: 0, uid: 0)
        let created: Copy
        do {
            created = try Self.decode(Copy.self, try await call("POST", "/me/messages",
                                                                body: composed.mime.base64EncodedData(), type: "text/plain"))
        } catch let error as URLError where !GraphMailSender.notSent(error) {
            return unanswered
        }
        let path = "/me/messages/" + GraphMailSession.escape(created.id)
        do {
            if !composed.bcc.isEmpty {
                let bcc = try JSONSerialization.data(withJSONObject: [
                    "bccRecipients": composed.bcc.map { ["emailAddress": ["address": $0]] },
                ])
                _ = try await call("PATCH", path, body: bcc, type: "application/json")
            }
            for attachment in composed.attachments {
                try await attach(attachment, to: path)
            }
        } catch {
            // A copy missing its Bcc or an attachment would read back as a different draft: it goes.
            try? await remove(created.id)
            throw error
        }
        do {
            // The time Graph gives the copy once it is complete: what a listing will show for it.
            let settled = try Self.decode(Copy.self, try await call("GET", path + "?$select=id,internetMessageId,lastModifiedDateTime"))
            // Older copies of this draft go; a newer one (another device saving at the same moment) stays, as over IMAP.
            for copy in try await copies(of: draft.message.messageId, in: "drafts") where copy.id != created.id {
                if copy.modifiedMs < settled.modifiedMs { try? await remove(copy.id) }
            }
            return RemoteDraftLocation(mailbox: Self.mailbox, uidValidity: validity, uid: settled.modifiedMs)
        } catch {
            return unanswered
        }
    }

    public func list(imap: MailAccountConfig) async throws -> RemoteDraftListing {
        guard let validity = try await draftsValidity() else { return RemoteDraftListing(mailbox: "", uidValidity: 0, drafts: []) }
        var next: String? = "/me/mailFolders/drafts/messages?$select=id,internetMessageId,lastModifiedDateTime"
            + "&$orderby=lastModifiedDateTime%20desc&$top=100"
        var read: [Copy] = []
        while let page = next, read.count < Self.listLimit {
            let decoded = try Self.decode(Page.self, try await call("GET", page))
            read += decoded.value
            next = decoded.nextLink
        }
        let complete = next == nil
        read = Array(read.prefix(Self.listLimit))
        let own = read.filter { Self.isAppDraftID($0.internetMessageId) }
        memo.remember(Dictionary(own.map { ($0.modifiedMs, $0.id) }, uniquingKeysWith: { first, _ in first }))
        return RemoteDraftListing(
            mailbox: Self.mailbox, uidValidity: validity,
            drafts: own.map { .init(uid: $0.modifiedMs, messageId: $0.internetMessageId ?? "", dateMs: $0.modifiedMs) },
            complete: complete, oldestUid: complete ? 0 : (read.map(\.modifiedMs).min() ?? 0)
        )
    }

    public func fetch(imap: MailAccountConfig, at location: RemoteDraftLocation, attachmentsInto directory: URL) async throws -> RemoteDraftContent {
        guard location.mailbox == Self.mailbox, let validity = try await draftsValidity(), validity == location.uidValidity else {
            throw PlatformError(code: .resourceNotFound, message: "graph: the drafts folder changed; refresh the drafts")
        }
        if memo.id(location.uid) == nil { _ = try await list(imap: imap) }
        guard let id = memo.id(location.uid) else { throw PlatformError(code: .resourceNotFound, message: "graph: draft not found") }
        let raw = try await call("GET", "/me/messages/\(GraphMailSession.escape(id))/$value", accept: "message/rfc822")
        let path = directory.standardizedFileURL.path
        let value: String = try await Task.detached(priority: .utility) {
            var error: NSError?
            let value = MobilebridgeReadGraphDraftJSON(raw, path, &error)
            if let error { throw GoMailEngine.map(error) }
            return value
        }.value
        return try Self.decode(RemoteDraftContent.self, Data(value.utf8))
    }

    public func delete(imap: MailAccountConfig, messageId: String, upTo uid: Int64?) async throws {
        for copy in try await copies(of: messageId, in: "drafts") where copy.modifiedMs <= uid ?? .max { try await remove(copy.id) }
    }

    public func trashSentCopy(imap: MailAccountConfig, messageId: String) async throws -> Int {
        let sent = try await copies(of: messageId, in: "sentitems")
        for copy in sent {
            let body = try JSONSerialization.data(withJSONObject: ["destinationId": "deleteditems"])
            _ = try await call("POST", "/me/messages/\(GraphMailSession.escape(copy.id))/move", body: body, type: "application/json")
        }
        return sent.count
    }

    // MARK: Parts

    private struct Composed: Decodable {
        struct Attachment: Decodable {
            let path: String
            let filename: String
            let contentType: String
            let contentId: String?
            let size: Int64
        }
        let mime: Data
        let bcc: [String]
        let attachments: [Attachment]
    }

    struct Copy: Decodable {
        let id: String
        let internetMessageId: String?
        let lastModifiedDateTime: String?
        var modifiedMs: Int64 { lastModifiedDateTime.flatMap(GraphDraftTransport.milliseconds) ?? 0 }
    }

    private struct Page: Decodable {
        let value: [Copy]
        let nextLink: String?
        enum CodingKeys: String, CodingKey {
            case value
            case nextLink = "@odata.nextLink"
        }
    }

    /// The Drafts folder's UIDVALIDITY, nil when the mailbox has none.
    private func draftsValidity() async throws -> Int64? {
        if let folder = memo.draftsFolder { return Int64(GraphMailSession.uidValidity(folder)) }
        struct Folder: Decodable { let id: String }
        do {
            let folder = try Self.decode(Folder.self, try await call("GET", "/me/mailFolders/drafts?$select=id"))
            memo.draftsFolder = folder.id
            return Int64(GraphMailSession.uidValidity(folder.id))
        } catch let error as PlatformError where error.message.contains("status=404") {
            return nil
        }
    }

    /// Every copy of one message (by Message-ID) in a well-known folder.
    private func copies(of messageID: String, in folder: String) async throws -> [Copy] {
        guard Self.isAppDraftID(messageID) || folder == "sentitems", !messageID.contains("'") else { return [] }
        let filter = GraphMailSession.escapeQuery("internetMessageId eq '\(messageID)'")
        let page = try Self.decode(Page.self, try await call(
            "GET", "/me/mailFolders/\(folder)/messages?$filter=\(filter)&$select=id,internetMessageId,lastModifiedDateTime&$top=50"
        ))
        return page.value.filter { ($0.internetMessageId ?? "").caseInsensitiveCompare(messageID) == .orderedSame }
    }

    /// Removes a copy for good; where Graph does not offer that, to Deleted Items. Gone already counts as removed.
    private func remove(_ id: String) async throws {
        let path = "/me/messages/\(GraphMailSession.escape(id))"
        do {
            _ = try await call("POST", path + "/permanentDelete", body: Data(), type: "application/json")
        } catch let error as PlatformError where error.message.contains("status=404") {
        } catch let error as PlatformError where error.message.contains("status=400") || error.message.contains("status=405") {
            do { _ = try await call("DELETE", path) } catch let error as PlatformError where error.message.contains("status=404") {}
        }
    }

    /// One attachment added to a copy: in one request when small, through an upload session (whose URL carries its
    /// own authorization, so the Graph token never goes with it) when large.
    private func attach(_ attachment: Composed.Attachment, to path: String) async throws {
        let data = try Data(contentsOf: URL(fileURLWithPath: attachment.path))
        guard Int64(data.count) == attachment.size else {
            throw PlatformError(code: .invalidRequest, message: "graph: an attachment changed while the draft was saved")
        }
        var item: [String: Any] = ["name": attachment.filename, "contentType": attachment.contentType]
        if let contentID = attachment.contentId, !contentID.isEmpty {
            item["contentId"] = contentID
            item["isInline"] = true
        }
        guard data.count > GraphMailSender.attachMax else {
            item["@odata.type"] = "#microsoft.graph.fileAttachment"
            item["contentBytes"] = data.base64EncodedString()
            _ = try await call("POST", path + "/attachments", body: try JSONSerialization.data(withJSONObject: item), type: "application/json")
            return
        }
        item["attachmentType"] = "file"
        item["size"] = data.count
        let opened = try await call("POST", path + "/attachments/createUploadSession",
                                    body: try JSONSerialization.data(withJSONObject: ["AttachmentItem": item]), type: "application/json")
        guard let upload = ((try? JSONSerialization.jsonObject(with: opened)) as? [String: Any])?["uploadUrl"] as? String,
              let target = URL(string: upload), target.scheme == "https", target.host != nil else {
            throw PlatformError(code: .unknown, message: "graph: no upload session")
        }
        var offset = 0
        while offset < data.count {
            let end = min(offset + GraphMailSender.uploadChunk, data.count)
            var request = URLRequest(url: target)
            request.httpMethod = "PUT"
            request.timeoutInterval = 120
            request.httpBody = data.subdata(in: offset..<end)
            request.setValue("application/octet-stream", forHTTPHeaderField: "Content-Type")
            request.setValue("bytes \(offset)-\(end - 1)/\(data.count)", forHTTPHeaderField: "Content-Range")
            let (_, response) = try await http.send(request)
            guard (200..<300).contains(response.statusCode) else {
                throw GraphMailSession.statusError(response.statusCode, code: nil, refusedReason: nil)
            }
            offset = end
        }
    }

    /// One Graph request: a refused token renewed once, a short throttle waited out once.
    private func call(_ method: String, _ path: String, body: Data? = nil, type: String? = nil,
                      accept: String = "application/json") async throws -> Data {
        guard let url = GraphMailSession.url(path) else { throw PlatformError(code: .invalidRequest, message: "graph: bad request path") }
        var renewed = false
        var throttled = false
        while true {
            try Task.checkCancellation()
            var request = URLRequest(url: url)
            request.httpMethod = method
            request.timeoutInterval = 60
            request.httpBody = body
            request.setValue("Bearer \(try await token(renewed))", forHTTPHeaderField: "Authorization")
            request.setValue(accept, forHTTPHeaderField: "Accept")
            request.setValue(#"IdType="ImmutableId""#, forHTTPHeaderField: "Prefer")
            if let type { request.setValue(type, forHTTPHeaderField: "Content-Type") }
            let (data, response) = try await http.send(request)
            if response.statusCode == 401, !renewed {
                renewed = true
                continue
            }
            let wait = GraphMailSession.retryAfter(response.value(forHTTPHeaderField: "Retry-After"))
            if [429, 503].contains(response.statusCode), !throttled, (wait ?? 1) <= 5 {
                throttled = true
                try await Task.sleep(for: .seconds(wait ?? 1))
                continue
            }
            guard (200..<300).contains(response.statusCode) else {
                let object = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any]
                throw GraphMailSession.statusError(response.statusCode, code: (object?["error"] as? [String: Any])?["code"] as? String,
                                                   refusedReason: nil, retryAfter: wait)
            }
            guard data.count <= GraphMailSession.maxResponseBytes else {
                throw PlatformError(code: .unknown, message: "graph: response too large")
            }
            return data
        }
    }

    /// The app's own drafts: "<id@nexusmail.local>", as the Go side admits them.
    static func isAppDraftID(_ id: String?) -> Bool {
        guard let id else { return false }
        return id.hasPrefix("<") && id.lowercased().hasSuffix("@nexusmail.local>") && id.count <= 998
    }

    static func milliseconds(_ text: String) -> Int64? {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if let date = formatter.date(from: text) { return Int64((date.timeIntervalSince1970 * 1000).rounded()) }
        formatter.formatOptions = [.withInternetDateTime]
        return formatter.date(from: text).map { Int64($0.timeIntervalSince1970 * 1000) }
    }

    private static func decode<T: Decodable>(_ type: T.Type, _ data: Data) throws -> T {
        do {
            return try JSONDecoder().decode(type, from: data)
        } catch {
            throw PlatformError(code: .unknown, message: "graph: unexpected payload")
        }
    }
}
