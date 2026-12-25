import Foundation
import NexusCore

/// Sends one HTTPS request for an EWS account and returns what came back, signed in with `credential` when one is
/// given (NTLM or Basic, as the server asks; the transport answers the challenge, never over plain HTTP). It never
/// follows a redirect: a 3xx comes back as it is, and the caller decides whether its host may have the credentials.
public protocol EWSHTTP: Sendable {
    func send(_ request: URLRequest, credential: EWSCredential?) async throws -> (Data, HTTPURLResponse)
}

/// The login an Exchange server takes: a name of its own (`DOMAIN\user` or a UPN), apart from the address.
public struct EWSCredential: Sendable, Hashable {
    public let username: String
    public let password: String
    public init(username: String, password: String) {
        self.username = username
        self.password = password
    }
}

/// The thin SOAP layer over EWS, after Godwit's `backend/ews` (ADR 0037, Apache-2.0): requests written with fixed
/// prefixes, responses read by element name alone (`XMLParser` with namespaces processed), since servers spell the
/// prefixes differently. Exchange 2016 is the oldest server asked for.
enum EWSSOAP {
    static let types = "http://schemas.microsoft.com/exchange/services/2006/types"
    static let messages = "http://schemas.microsoft.com/exchange/services/2006/messages"
    static let envelopeNS = "http://schemas.xmlsoap.org/soap/envelope/"
    static let requestVersion = "Exchange2016"
    /// The largest answer read, as the bridge's own limit on a message.
    static let maxResponseBytes = 64 << 20

    /// `body`, one operation's element (`<m:FindItem …>`), in the envelope every request has.
    static func envelope(_ body: String) -> Data {
        Data(("""
            <?xml version="1.0" encoding="utf-8"?>
            <soap:Envelope xmlns:soap="\(envelopeNS)" xmlns:t="\(types)" xmlns:m="\(messages)">\
            <soap:Header><t:RequestServerVersion Version="\(requestVersion)"/></soap:Header>\
            <soap:Body>\(body)</soap:Body></soap:Envelope>
            """).utf8)
    }

    /// Text or an attribute value, escaped for XML.
    static func escape(_ value: String) -> String {
        var out = ""
        out.reserveCapacity(value.count)
        for scalar in value.unicodeScalars {
            switch scalar {
            case "&": out += "&amp;"
            case "<": out += "&lt;"
            case ">": out += "&gt;"
            case "\"": out += "&quot;"
            case "'": out += "&apos;"
            // XML 1.0 has no place for the other control characters: they are dropped.
            case "\t", "\n", "\r": out.unicodeScalars.append(scalar)
            default:
                if scalar.value >= 0x20 { out.unicodeScalars.append(scalar) }
            }
        }
        return out
    }

    static func field(_ uri: String) -> String { #"<t:FieldURI FieldURI="\#(uri)"/>"# }

    /// A folder in a request: a distinguished one by its name, or one by its id.
    enum FolderRef: Sendable, Hashable {
        case distinguished(String)
        case id(String)

        var xml: String {
            switch self {
            case .distinguished(let name): #"<t:DistinguishedFolderId Id="\#(EWSSOAP.escape(name))"/>"#
            case .id(let id): #"<t:FolderId Id="\#(EWSSOAP.escape(id))"/>"#
            }
        }
    }

    static func itemID(_ id: String) -> String { #"<t:ItemId Id="\#(escape(id))"/>"# }

    /// A Date as EWS writes one: UTC, to the second.
    static func date(_ ms: Int64) -> String {
        Date(timeIntervalSince1970: Double(ms) / 1000).formatted(.iso8601)
    }

    static func parseDate(_ text: String?) -> Int64 {
        guard let text, !text.isEmpty else { return 0 }
        let date = (try? Date(text, strategy: .iso8601))
            ?? (try? Date(text, strategy: Date.ISO8601FormatStyle(includingFractionalSeconds: true)))
        return date.map { Int64($0.timeIntervalSince1970 * 1000) } ?? 0
    }
}

/// An element of an answer: its local name, attributes, children and text. Enough of a tree for the few answers
/// EWS gives, read whole (they are bounded by `EWSSOAP.maxResponseBytes`).
struct EWSNode: Sendable {
    var name: String
    var attributes: [String: String] = [:]
    var children: [EWSNode] = []
    var text = ""

    func child(_ name: String) -> EWSNode? { children.first { $0.name == name } }
    func all(_ name: String) -> [EWSNode] { children.filter { $0.name == name } }
    /// The element at the end of `names`, each a child of the one before.
    func at(_ names: String...) -> EWSNode? {
        var node: EWSNode? = self
        for name in names { node = node?.child(name) }
        return node
    }
    /// The first element of this name anywhere below.
    func find(_ name: String) -> EWSNode? {
        for child in children {
            if child.name == name { return child }
            if let found = child.find(name) { return found }
        }
        return nil
    }
    func value(_ names: String...) -> String? {
        var node: EWSNode? = self
        for name in names { node = node?.child(name) }
        return node?.text
    }

    /// Parses an answer; nil for one that is not XML. No external entity or DTD is read.
    static func parse(_ data: Data) -> EWSNode? {
        let builder = Builder()
        let parser = XMLParser(data: data)
        parser.shouldProcessNamespaces = true
        parser.shouldResolveExternalEntities = false
        parser.delegate = builder
        guard parser.parse(), let root = builder.root else { return nil }
        return root
    }

    private final class Builder: NSObject, XMLParserDelegate {
        var stack: [EWSNode] = []
        var root: EWSNode?

        func parser(_ parser: XMLParser, didStartElement elementName: String, namespaceURI: String?,
                    qualifiedName qName: String?, attributes attributeDict: [String: String] = [:]) {
            // Deeper than any EWS answer: a document built to exhaust the stack is refused.
            guard stack.count < 64 else { parser.abortParsing(); return }
            var attributes: [String: String] = [:]
            for (key, value) in attributeDict { attributes[key.split(separator: ":").last.map(String.init) ?? key] = value }
            stack.append(EWSNode(name: elementName, attributes: attributes))
        }

        // No answer declares entities; one within another is how a few bytes become gigabytes.
        func parser(_ parser: XMLParser, foundInternalEntityDeclarationWithName name: String, value: String?) { parser.abortParsing() }

        func parser(_ parser: XMLParser, foundCharacters string: String) {
            guard !stack.isEmpty else { return }
            stack[stack.count - 1].text += string
        }

        func parser(_ parser: XMLParser, didEndElement elementName: String, namespaceURI: String?, qualifiedName qName: String?) {
            guard var node = stack.popLast() else { return }
            node.text = node.text.trimmingCharacters(in: .whitespacesAndNewlines)
            if stack.isEmpty { root = node } else { stack[stack.count - 1].children.append(node) }
        }

        func parser(_ parser: XMLParser, foundIgnorableWhitespace whitespaceString: String) {}
    }
}

/// One item's verdict in an answer (`…ResponseMessage`): its class and code, and the element itself.
struct EWSResponseMessage: Sendable {
    let node: EWSNode
    var responseClass: String { node.attributes["ResponseClass"] ?? "" }
    var code: String { node.value("ResponseCode") ?? "" }
    var succeeded: Bool { responseClass == "Success" || responseClass == "Warning" }

    /// The message's refusal as an error, nil when it succeeded.
    var error: PlatformError? {
        succeeded ? nil : EWSError.response(code)
    }
}

/// How an EWS failure reads to the rest of the app. Messages carry the operation and Exchange's code, never a body.
enum EWSError {
    /// Exchange's codes worth trying again later: the request was not carried out (Godwit's `transient`).
    static let transient: Set<String> = [
        "ErrorServerBusy", "ErrorInternalServerTransientError", "ErrorInsufficientResources",
        "ErrorMailboxStoreUnavailable", "ErrorMailboxMoveInProgress", "ErrorTimeoutExpired",
    ]

    static func response(_ code: String) -> PlatformError {
        let stable = stableCode(code) ?? "unknown"
        let message = "ews: code=\(stable)"
        switch code {
        case "ErrorItemNotFound", "ErrorFolderNotFound": return PlatformError(code: .resourceNotFound, message: message)
        case "ErrorAccessDenied", "ErrorSendAsDenied": return PlatformError(code: .authenticationRequired, message: message)
        case "ErrorMessageSizeExceeded", "ErrorQuotaExceeded": return PlatformError(code: .messageTooLarge, message: message)
        default:
            return PlatformError(code: transient.contains(code) ? .capacityUnavailable : .unknown, message: message)
        }
    }

    static func status(_ status: Int) -> PlatformError {
        let message = "ews: status=\(status)"
        switch status {
        case 401, 403: return PlatformError(code: .authenticationRequired, message: message)
        case 404: return PlatformError(code: .resourceNotFound, message: message)
        case 413: return PlatformError(code: .messageTooLarge, message: message)
        case 429: return PlatformError(code: .rateLimited, message: message)
        case 500...599: return PlatformError(code: .capacityUnavailable, message: message)
        default: return PlatformError(code: .unknown, message: message)
        }
    }

    static let unreadable = PlatformError(code: .unknown, message: "ews: unexpected payload")

    /// Exchange's codes are words (`ErrorItemNotFound`); anything else is not kept.
    static func stableCode(_ code: String?) -> String? {
        guard let code, !code.isEmpty, code.count <= 80,
              code.unicodeScalars.allSatisfy({ $0.isASCII && (CharacterSet.alphanumerics.contains($0) || $0 == "_" || $0 == ".") }) else {
            return nil
        }
        return code
    }
}

/// What one call came back with: the operation's response element, and its messages.
struct EWSAnswer: Sendable {
    let response: EWSNode
    var messages: [EWSResponseMessage] {
        (response.child("ResponseMessages")?.children ?? []).map(EWSResponseMessage.init)
    }

    /// Reads an answer: a SOAP fault is an error, as is anything that is not an envelope with one operation's response.
    /// `backOff` is the wait Exchange asked for when it was busy (`ErrorServerBusy`), in milliseconds.
    static func read(_ data: Data) throws -> EWSAnswer {
        guard let envelope = EWSNode.parse(data), envelope.name == "Envelope", let body = envelope.child("Body") else {
            throw EWSError.unreadable
        }
        if let fault = body.child("Fault") {
            let code = fault.find("ResponseCode")?.text
                ?? fault.value("faultcode").map { String($0.split(separator: ":").last ?? "") }
            throw EWSError.response(code ?? "SOAPFault")
        }
        guard let response = body.children.first else { throw EWSError.unreadable }
        return EWSAnswer(response: response)
    }

    /// The milliseconds a busy server asked to wait, from a fault's or a message's `BackOffMilliseconds`.
    static func backOff(_ data: Data) -> Int? {
        guard let envelope = EWSNode.parse(data) else { return nil }
        var found: Int?
        func walk(_ node: EWSNode) {
            if node.name == "Value", node.attributes["Name"] == "BackOffMilliseconds" { found = Int(node.text) }
            node.children.forEach(walk)
        }
        walk(envelope)
        return found
    }
}
