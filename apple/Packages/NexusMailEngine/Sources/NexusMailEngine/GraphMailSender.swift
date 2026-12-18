import Foundation
import MailCore
import NexusCore

/// Sends a message from an Outlook mailbox read over Microsoft Graph (HTTPS, port 443), as Godwit does: the MIME
/// document the bridge composes for SMTP, with the Bcc header written, base64 in a text/plain body to sendMail. A
/// message whose document is over sendMail's 4 MB goes as Outlook sends one (Godwit's `sendLarge`): a draft of it
/// without its attachments, each attachment added to the draft (one request when small, an upload session when large),
/// then the draft sent. Graph files the sent copy in Sent Items itself.
///
/// The verdict uses the SMTP result's terms, so the outbox treats it as any send. Only 202 is sent. A refused From
/// (`ErrorSendAsDenied`) or another refusal is permanent; throttling, and a failure before the send went out (no
/// token, no connection, a draft that could not be made), is retried; once the send went out, a server error, a lost
/// connection or a cancellation is unknown (Graph may have sent it), never retried by itself.
public struct GraphMailSender: Sendable {
    /// sendMail's limit on the request body, which the base64 document must fit.
    public static let maxBody = 4 << 20
    /// An attachment up to this many bytes is added to a draft in one request (its base64 in JSON stays under 4 MB);
    /// a larger one through an upload session.
    static let attachMax = 2_900_000
    /// The bytes of one upload-session PUT (Graph asks for under 4 MB).
    static let uploadChunk = 3 << 20
    public static let server = "graph.microsoft.com:443"

    let http: any GraphHTTP
    let token: @Sendable (Bool) async throws -> String

    public init(http: any GraphHTTP, token: @escaping @Sendable (Bool) async throws -> String) {
        self.http = http
        self.token = token
    }

    public func submit(from sender: String, message: OutgoingMailDTO) async throws -> MailSubmissionResult {
        try Task.checkCancellation()
        let json = String(decoding: try JSONEncoder().encode(message), as: UTF8.self)
        let mime: Data = try await Task.detached(priority: .userInitiated) {
            var error: NSError?
            let value = MobilebridgeComposeGraphMIME(sender, json, &error)
            if let error { throw GoMailEngine.map(error) }
            guard let value, !value.isEmpty else { throw PlatformError(code: .unknown, message: "graph: no document composed") }
            return value
        }.value
        let body = mime.base64EncodedData()
        guard body.count <= Self.maxBody else {
            guard !message.attachments.isEmpty else { return result(message, .permanent, "size", 552) }
            return try await sendLarge(from: sender, json: json, message: message)
        }
        var renewed = false
        while true {
            let access: String
            switch try await accessToken(renewed) {
            case .token(let value): access = value
            case .failed(let failure): return result(message, failure.outcome, failure.stage, failure.code)
            }
            let response: Sent
            switch await send("POST", GraphMailSession.baseURL + "/me/sendMail", body: body, type: "text/plain", access: access) {
            case .answered(let answer): response = answer
            case .notSent: return result(message, .retryable, "graph-connect", 0)
            case .unknown: return result(message, .unknown, "data-commit", 0)
            }
            if response.status == 401, !renewed {
                renewed = true
                continue
            }
            return verdict(response, message: message)
        }
    }

    /// What a send's answer (sendMail, or a draft's send) means.
    private func verdict(_ response: Sent, message: OutgoingMailDTO) -> MailSubmissionResult {
        switch response.status {
        case 202:
            return result(message, .sent, "", 0)
        case 200..<300:
            // Not the answer Graph gives (202): something else between answered; whether it went is not known.
            return result(message, .unknown, "data-commit", 0)
        case 403 where response.code == "ErrorSendAsDenied":
            return result(message, .permanent, "mail-from", 550)
        case 401, 403:
            return result(message, .permanent, "graph-auth", 535)
        case 413:
            return result(message, .permanent, "size", 552)
        case 429, 503:
            return result(message, .retryable, "data", 451, retryAfter: response.retryAfter)
        case 500...599:
            return result(message, .unknown, "data-commit", 0)
        default:
            return result(message, .permanent, "data", 554)
        }
    }

    // MARK: Large messages

    private struct Draft: Decodable {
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

    /// A failure before a draft's send went out: the draft is deleted, and the send ends as `outcome`.
    private struct Unsent: Error {
        let outcome: MailSubmissionOutcome
        let stage: String
        let code: Int
        var retryAfter: Int?
    }

    private func sendLarge(from sender: String, json: String, message: OutgoingMailDTO) async throws -> MailSubmissionResult {
        let described: String = try await Task.detached(priority: .userInitiated) {
            var error: NSError?
            let value = MobilebridgeComposeGraphDraft(sender, json, &error)
            if let error { throw GoMailEngine.map(error) }
            return value
        }.value
        let draft = try JSONDecoder().decode(Draft.self, from: Data(described.utf8))
        let slim = draft.mime.base64EncodedData()
        guard slim.count <= Self.maxBody else { return result(message, .permanent, "size", 552) }
        var renewed = false
        var draftURL: String?
        do {
            var access = try await requireToken(false)
            // A request of the draft's making, its token renewed once when Graph refuses it.
            func step(_ method: String, _ url: String, _ body: Data?, _ type: String) async throws -> Sent {
                while true {
                    let answer: Sent
                    switch await send(method, url, body: body, type: type, access: access) {
                    case .answered(let value): answer = value
                    case .notSent, .unknown: throw Unsent(outcome: .retryable, stage: "graph-connect", code: 0)
                    }
                    if answer.status == 401, !renewed {
                        renewed = true
                        access = try await requireToken(true)
                        continue
                    }
                    guard (200..<300).contains(answer.status) else { throw Self.refusal(answer) }
                    return answer
                }
            }
            let created = try await step("POST", GraphMailSession.baseURL + "/me/messages", slim, "text/plain")
            guard let id = ((try? JSONSerialization.jsonObject(with: created.data)) as? [String: Any])?["id"] as? String, !id.isEmpty else {
                throw Unsent(outcome: .retryable, stage: "data", code: 451)
            }
            let url = GraphMailSession.baseURL + "/me/messages/" + GraphMailSession.escape(id)
            draftURL = url
            if !draft.bcc.isEmpty {
                let bcc = try JSONSerialization.data(withJSONObject: [
                    "bccRecipients": draft.bcc.map { ["emailAddress": ["address": $0]] },
                ])
                _ = try await step("PATCH", url, bcc, "application/json")
            }
            for attachment in draft.attachments {
                let data: Data
                do {
                    data = try Data(contentsOf: URL(fileURLWithPath: attachment.path))
                } catch {
                    throw Unsent(outcome: .permanent, stage: "data", code: 554)
                }
                guard Int64(data.count) == attachment.size else { throw Unsent(outcome: .permanent, stage: "data", code: 554) }
                var item: [String: Any] = ["name": attachment.filename, "contentType": attachment.contentType]
                if let contentID = attachment.contentId, !contentID.isEmpty {
                    item["contentId"] = contentID
                    item["isInline"] = true
                }
                if data.count > Self.attachMax {
                    var session = item
                    session["attachmentType"] = "file"
                    session["size"] = data.count
                    let opened = try await step(
                        "POST", url + "/attachments/createUploadSession",
                        try JSONSerialization.data(withJSONObject: ["AttachmentItem": session]), "application/json"
                    )
                    guard let upload = ((try? JSONSerialization.jsonObject(with: opened.data)) as? [String: Any])?["uploadUrl"] as? String,
                          let target = URL(string: upload), target.scheme == "https", target.host != nil else {
                        throw Unsent(outcome: .retryable, stage: "data", code: 451)
                    }
                    try await uploadChunks(data, to: target)
                } else {
                    item["@odata.type"] = "#microsoft.graph.fileAttachment"
                    item["contentBytes"] = data.base64EncodedString()
                    _ = try await step("POST", url + "/attachments", try JSONSerialization.data(withJSONObject: item), "application/json")
                }
            }
            // The send itself: from here on, an answer that never came may mean sent.
            let sent: Sent
            switch await send("POST", url + "/send", body: Data(), type: "application/json", access: access) {
            case .answered(let answer): sent = answer
            case .notSent: throw Unsent(outcome: .retryable, stage: "graph-connect", code: 0)
            case .unknown: return result(message, .unknown, "data-commit", 0)
            }
            let decided = verdict(sent, message: message)
            if decided.outcome != .sent, decided.outcome != .unknown { await discard(url, access: access) }
            return decided
        } catch let unsent as Unsent {
            if let draftURL { await discard(draftURL, access: try? await token(false)) }
            return result(message, unsent.outcome, unsent.stage, unsent.code, retryAfter: unsent.retryAfter)
        } catch {
            if let draftURL { await discard(draftURL, access: try? await token(false)) }
            throw error
        }
    }

    /// An attachment's bytes to its upload session, in `uploadChunk` PUTs. The session's URL carries its own
    /// authorization (on Outlook's host), so the Graph token never goes with it.
    private func uploadChunks(_ data: Data, to target: URL) async throws {
        var offset = 0
        while offset < data.count {
            let end = min(offset + Self.uploadChunk, data.count)
            var request = URLRequest(url: target)
            request.httpMethod = "PUT"
            request.timeoutInterval = 120
            request.httpBody = data.subdata(in: offset..<end)
            request.setValue("application/octet-stream", forHTTPHeaderField: "Content-Type")
            request.setValue("bytes \(offset)-\(end - 1)/\(data.count)", forHTTPHeaderField: "Content-Range")
            let response: HTTPURLResponse
            do {
                (_, response) = try await http.send(request)
            } catch is CancellationError {
                throw CancellationError()
            } catch {
                throw Unsent(outcome: .retryable, stage: "graph-connect", code: 0)
            }
            guard (200..<300).contains(response.statusCode) else {
                throw Self.refusal(Sent(status: response.statusCode, code: nil, data: Data()))
            }
            offset = end
        }
    }

    /// Deletes a draft that will not be sent, as far as it can: one left over is the user's to delete.
    private func discard(_ url: String, access: String?) async {
        guard let access else { return }
        _ = await send("DELETE", url, body: nil, type: nil, access: access)
    }

    /// A refused request before the send went out.
    private static func refusal(_ answer: Sent) -> Unsent {
        switch answer.status {
        case 401, 403: return Unsent(outcome: .permanent, stage: "graph-auth", code: 535)
        case 413: return Unsent(outcome: .permanent, stage: "size", code: 552)
        case 429, 500...599: return Unsent(outcome: .retryable, stage: "data", code: 451, retryAfter: answer.retryAfter)
        default: return Unsent(outcome: .permanent, stage: "data", code: 554)
        }
    }

    // MARK: Requests

    struct Sent {
        let status: Int
        let code: String?
        let data: Data
        /// The Retry-After header's seconds, when Graph sent one.
        var retryAfter: Int? = nil
    }

    enum Posted {
        case answered(Sent)
        /// Failed before the request could have reached Graph.
        case notSent
        /// Failed after it may have: Graph may have acted on it.
        case unknown
    }

    private enum TokenAnswer {
        case token(String)
        case failed(Unsent)
    }

    /// A token, or what its failure means for the send: a refused sign-in is permanent, anything else (no network
    /// to the sign-in service) is retried, as nothing was sent.
    private func accessToken(_ renew: Bool) async throws -> TokenAnswer {
        do {
            return .token(try await token(renew))
        } catch is CancellationError {
            throw CancellationError()
        } catch let error as PlatformError where error.code == .authenticationRequired {
            return .failed(Unsent(outcome: .permanent, stage: "graph-auth", code: 535))
        } catch {
            return .failed(Unsent(outcome: .retryable, stage: "graph-connect", code: 0))
        }
    }

    private func requireToken(_ renew: Bool) async throws -> String {
        switch try await accessToken(renew) {
        case .token(let value): return value
        case .failed(let failure): throw failure
        }
    }

    /// One request to Graph. Once it is handed to the network, a failure other than one that never connected is
    /// `unknown`, a cancellation included: the request may already have been acted on.
    private func send(_ method: String, _ url: String, body: Data?, type: String?, access: String) async -> Posted {
        guard let target = GraphMailSession.url(url) else { return .notSent }
        var request = URLRequest(url: target)
        request.httpMethod = method
        request.timeoutInterval = 120
        request.httpBody = body
        request.setValue("Bearer \(access)", forHTTPHeaderField: "Authorization")
        if let type { request.setValue(type, forHTTPHeaderField: "Content-Type") }
        request.setValue(#"IdType="ImmutableId""#, forHTTPHeaderField: "Prefer")
        do {
            let (data, response) = try await http.send(request)
            let code = ((try? JSONSerialization.jsonObject(with: data)) as? [String: Any])
                .flatMap { $0["error"] as? [String: Any] }?["code"] as? String
            return .answered(Sent(status: response.statusCode, code: code, data: data,
                                  retryAfter: GraphMailSession.retryAfter(response.value(forHTTPHeaderField: "Retry-After"))))
        } catch let error as URLError where Self.notSent(error) {
            return .notSent
        } catch {
            return .unknown
        }
    }

    private func result(_ message: OutgoingMailDTO, _ outcome: MailSubmissionOutcome, _ stage: String, _ code: Int,
                        retryAfter: Int? = nil) -> MailSubmissionResult {
        MailSubmissionResult(outcome: outcome, messageId: message.messageId, stage: stage, smtpCode: code, retryAfterSeconds: retryAfter)
    }

    /// A failure that left before anything was sent: no route, no host, no connection, no TLS.
    static func notSent(_ error: URLError) -> Bool {
        [.notConnectedToInternet, .cannotFindHost, .cannotConnectToHost, .dnsLookupFailed, .secureConnectionFailed,
         .serverCertificateUntrusted, .serverCertificateHasBadDate, .serverCertificateNotYetValid, .clientCertificateRejected,
         .internationalRoamingOff, .dataNotAllowed, .appTransportSecurityRequiresSecureConnection].contains(error.code)
    }
}
