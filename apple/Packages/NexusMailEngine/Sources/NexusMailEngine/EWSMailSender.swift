import Foundation
import MailCore
import NexusCore

/// Sends a message from an Exchange mailbox read over EWS, as Godwit's EWS sender does: CreateItem with
/// `SendAndSaveCopy`, the MIME document the bridge composes (without a Bcc header) in MimeContent, and the Bcc
/// addresses as BccRecipients, so they are never written into the copy anyone gets. Exchange files the sent copy in
/// Sent Items itself.
///
/// The verdict uses the SMTP result's terms, so the outbox treats it as any send. A refusal of the message is
/// permanent, Exchange's transient codes and a busy server are retried, an answer lost after the request went out is
/// unknown (Exchange may have sent it) and never retried by itself.
public struct EWSMailSender: Sendable {
    let url: URL
    let address: String
    let credential: EWSCredential
    let http: any EWSHTTP

    public init(url: URL, address: String, credential: EWSCredential, http: any EWSHTTP) {
        self.url = url
        self.address = address
        self.credential = credential
        self.http = http
    }

    public var server: String { "\(url.host ?? ""):\(url.port ?? 443)" }

    private struct Composed: Decodable {
        let mime: Data
        let bcc: [String]
    }

    public func submit(from sender: String, message: OutgoingMailDTO) async throws -> MailSubmissionResult {
        try Task.checkCancellation()
        let json = String(decoding: try JSONEncoder().encode(message), as: UTF8.self)
        let composed: Composed = try await Task.detached(priority: .userInitiated) {
            var error: NSError?
            let value = MobilebridgeComposeEWSMessage(sender, json, &error)
            if let error { throw GoMailEngine.map(error) }
            do {
                return try JSONDecoder().decode(Composed.self, from: Data(value.utf8))
            } catch {
                throw PlatformError(code: .unknown, message: "ews: no document composed")
            }
        }.value
        let bcc = composed.bcc.map { "<t:Mailbox><t:EmailAddress>\(EWSSOAP.escape($0))</t:EmailAddress></t:Mailbox>" }.joined()
        let operation = """
            <m:CreateItem MessageDisposition="SendAndSaveCopy"><m:SavedItemFolderId>\
            \(EWSSOAP.FolderRef.distinguished("sentitems").xml)</m:SavedItemFolderId><m:Items><t:Message>\
            <t:MimeContent CharacterSet="UTF-8">\(composed.mime.base64EncodedString())</t:MimeContent>\
            \(bcc.isEmpty ? "" : "<t:BccRecipients>\(bcc)</t:BccRecipients>")</t:Message></m:Items></m:CreateItem>
            """
        let answer: EWSAnswer
        do {
            answer = try await EWSCall.post(operation, to: url, address: address, timeout: 120) { request in
                try await http.send(request, credential: credential)
            }
        } catch let error as URLError {
            if GraphMailSender.notSent(error) { return result(message, .retryable, "ews-connect", 0) }
            return result(message, .unknown, "data-commit", 0)
        } catch let error as PlatformError {
            return verdict(error, message: message)
        }
        guard let verdict = answer.messages.first, answer.messages.count == 1 else {
            return result(message, .unknown, "data-commit", 0)
        }
        if verdict.succeeded { return result(message, .sent, "", 0) }
        return self.verdict(EWSError.response(verdict.code), message: message, code: verdict.code)
    }

    /// What a refusal means for the send: Exchange's code, when it gave one, else the HTTP status.
    private func verdict(_ error: PlatformError, message: OutgoingMailDTO, code: String? = nil) -> MailSubmissionResult {
        let code = code ?? error.message.split(separator: " ").first { $0.hasPrefix("code=") }.map { String($0.dropFirst(5)) }
        if let code {
            if EWSError.transient.contains(code) { return result(message, .retryable, "data", 451) }
            switch code {
            case "ErrorSendAsDenied": return result(message, .permanent, "mail-from", 550)
            case "ErrorAccessDenied": return result(message, .permanent, "ews-auth", 535)
            case "ErrorMessageSizeExceeded", "ErrorQuotaExceeded": return result(message, .permanent, "size", 552)
            default: return result(message, .permanent, "data", 554)
            }
        }
        switch error.code {
        case .authenticationRequired: return result(message, .permanent, "ews-auth", 535)
        case .messageTooLarge: return result(message, .permanent, "size", 552)
        case .rateLimited: return result(message, .retryable, "data", 451)
        // A server error or an unreadable answer: whether it went is not known.
        default: return result(message, .unknown, "data-commit", 0)
        }
    }

    private func result(_ message: OutgoingMailDTO, _ outcome: MailSubmissionOutcome, _ stage: String, _ code: Int) -> MailSubmissionResult {
        MailSubmissionResult(outcome: outcome, messageId: message.messageId, stage: stage, smtpCode: code, retryAfterSeconds: nil)
    }
}
