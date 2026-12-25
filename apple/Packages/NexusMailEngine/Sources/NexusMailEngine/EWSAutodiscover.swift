import Foundation
import NexusCore

/// Finds an Exchange mailbox's EWS URL, after Godwit's `Discover` (ADR 0037): POX Autodiscover at
/// `https://<domain>` and `https://autodiscover.<domain>`, then the usual addresses of an Exchange server under the
/// domain, each tried with one GetFolder. Godwit's plain-HTTP redirect lookup is left out: App Transport Security
/// refuses plain HTTP, and the app makes no exception for it. The password only goes over HTTPS, and only to a host under the address's domain or one the
/// user confirmed: any other comes back as `.confirm` naming it, for the add screen to ask about. A mailbox Exchange
/// Online serves comes back as `.microsoft365`: EWS is being turned off there, and the app reads it over Graph.
public struct EWSAutodiscover: Sendable {
    public enum Outcome: Sendable, Equatable {
        case found(URL)
        /// The next step would send the password to this host, outside the address's domain.
        case confirm(host: String)
        case microsoft365
        /// Nothing answered with an EWS URL; `refused` when a server under the domain turned the password down.
        case notFound(refused: Bool)
    }

    static let poxPath = "/autodiscover/autodiscover.xml"
    /// Where an on-premises Exchange usually answers, under the address's domain.
    static let guessedHosts = ["mail", "exchange", "owa", "outlook", "webmail", "ews"]
    static let microsoftHosts = ["outlook.office365.com", "outlook.office.com", "autodiscover-s.outlook.com", "outlook.com"]

    let http: any EWSHTTP
    let timeout: TimeInterval

    public init(http: any EWSHTTP, timeout: TimeInterval = 15) {
        self.http = http
        self.timeout = timeout
    }

    /// `guesses: false` asks Autodiscover alone, for a quick look (the other-mailbox form's check).
    public func discover(address: String, credential: EWSCredential, confirmed: Set<String> = [], guesses: Bool = true) async -> Outcome {
        guard let domain = Self.domain(of: address) else { return .notFound(refused: false) }
        var refused = false
        var email = address
        for _ in 0..<2 {
            switch await autodiscover(email: email, domain: domain, credential: credential, confirmed: confirmed, refused: &refused) {
            case .done(let outcome): return outcome
            case .readdress(let next): email = next
            case .none: return guesses ? await guess(domain: domain, address: address, credential: credential, refused: refused) : .notFound(refused: refused)
            }
        }
        return guesses ? await guess(domain: domain, address: address, credential: credential, refused: refused) : .notFound(refused: refused)
    }

    private enum Hop {
        case done(Outcome)
        /// Autodiscover named another address of the mailbox (`redirectAddr`): look that one up instead.
        case readdress(String)
        case none
    }

    private func autodiscover(email: String, domain: String, credential: EWSCredential, confirmed: Set<String>, refused: inout Bool) async -> Hop {
        let targets = ["https://\(domain)\(Self.poxPath)", "https://autodiscover.\(domain)\(Self.poxPath)"].compactMap(URL.init(string:))
        for target in targets {
            var url = target
            for _ in 0..<5 {
                guard let host = url.host?.lowercased(), url.scheme == "https" else { break }
                if Self.microsoftHosts.contains(where: { host == $0 || host.hasSuffix("." + $0) }) { return .done(.microsoft365) }
                guard Self.trusted(host, domain: domain, confirmed: confirmed) else { return .done(.confirm(host: host)) }
                guard let reply = try? await http.send(poxRequest(email: email, to: url), credential: credential) else { break }
                let (data, response) = reply
                switch response.statusCode {
                case 200:
                    switch Self.read(data) {
                    case .ews(let found):
                        guard let foundHost = found.host?.lowercased(), found.scheme == "https" else { break }
                        if Self.microsoftHosts.contains(where: { foundHost == $0 || foundHost.hasSuffix("." + $0) }) { return .done(.microsoft365) }
                        guard Self.trusted(foundHost, domain: domain, confirmed: confirmed) else { return .done(.confirm(host: foundHost)) }
                        return .done(.found(found))
                    case .redirectURL(let next):
                        url = next
                        continue
                    case .redirectAddress(let next) where next.caseInsensitiveCompare(email) != .orderedSame:
                        return .readdress(next)
                    default:
                        break
                    }
                case 301, 302, 307, 308:
                    if let location = response.value(forHTTPHeaderField: "Location"), let next = URL(string: location, relativeTo: url)?.absoluteURL {
                        url = next
                        continue
                    }
                case 401, 403:
                    refused = true
                default:
                    break
                }
                break
            }
        }
        return .none
    }

    /// The usual EWS addresses under the domain, each tried with GetFolder of the inbox.
    private func guess(domain: String, address: String, credential: EWSCredential, refused: Bool) async -> Outcome {
        var refused = refused
        for host in Self.guessedHosts.map({ "\($0).\(domain)" }) + [domain] {
            guard let url = URL(string: "https://\(host)/EWS/Exchange.asmx") else { continue }
            switch await verify(url: url, address: address, credential: credential) {
            case .success: return .found(url)
            case .failure(let error) where error.code == .authenticationRequired: refused = true
            case .failure: continue
            }
        }
        return .notFound(refused: refused)
    }

    /// Whether `url` is an EWS endpoint this login opens: GetFolder of the inbox.
    public func verify(url: URL, address: String, credential: EWSCredential) async -> Result<Void, PlatformError> {
        guard url.scheme == "https" else { return .failure(PlatformError(code: .invalidRequest, message: "ews: not https")) }
        do {
            let answer = try await EWSCall.post(
                EWSMailSession.getFolders([.distinguished("inbox")], properties: []), to: url, address: address, timeout: timeout
            ) { request in try await http.send(request, credential: credential) }
            guard let message = answer.messages.first else { return .failure(EWSError.unreadable) }
            if let error = message.error { return .failure(error) }
            return .success(())
        } catch let error as PlatformError {
            return .failure(error)
        } catch let error as URLError {
            return .failure(PlatformError(code: .capacityUnavailable, message: "network: ews \(error.code.rawValue)"))
        } catch {
            return .failure(PlatformError(code: .unknown, message: "ews: check failed"))
        }
    }

    private func poxRequest(email: String, to url: URL) -> URLRequest {
        var request = URLRequest(url: url)
        request.httpMethod = "POST"
        request.timeoutInterval = timeout
        request.setValue("text/xml; charset=utf-8", forHTTPHeaderField: "Content-Type")
        request.httpBody = Data("""
            <?xml version="1.0" encoding="utf-8"?>
            <Autodiscover xmlns="http://schemas.microsoft.com/exchange/autodiscover/outlook/requestschema/2006"><Request>\
            <EMailAddress>\(EWSSOAP.escape(email))</EMailAddress><AcceptableResponseSchema>\
            http://schemas.microsoft.com/exchange/autodiscover/outlook/responseschema/2006a</AcceptableResponseSchema>\
            </Request></Autodiscover>
            """.utf8)
        return request
    }

    enum Answer: Equatable {
        case ews(URL)
        case redirectURL(URL)
        case redirectAddress(String)
        case nothing
    }

    /// A POX answer: the EWS URL (the external one, EXPR, before the internal, EXCH), or where to go on.
    static func read(_ data: Data) -> Answer {
        guard let root = EWSNode.parse(data), root.name == "Autodiscover", let account = root.find("Account") else { return .nothing }
        switch account.value("Action") {
        case "redirectUrl":
            if let next = account.value("RedirectUrl").flatMap(URL.init(string:)), next.scheme == "https" { return .redirectURL(next) }
            return .nothing
        case "redirectAddr":
            if let next = account.value("RedirectAddr"), domain(of: next) != nil { return .redirectAddress(next) }
            return .nothing
        default:
            let protocols = account.all("Protocol")
            for type in ["EXPR", "EXCH"] {
                if let url = protocols.first(where: { $0.value("Type") == type })?.value("EwsUrl").flatMap(URL.init(string:)) {
                    return .ews(url)
                }
            }
            return .nothing
        }
    }

    static func domain(of address: String) -> String? {
        let parts = address.trimmingCharacters(in: .whitespacesAndNewlines).lowercased().split(separator: "@")
        guard parts.count == 2, parts[1].contains("."), !parts[1].hasPrefix("."), !parts[1].hasSuffix(".") else { return nil }
        return String(parts[1])
    }

    /// Under the address's domain, or confirmed by the user.
    static func trusted(_ host: String, domain: String, confirmed: Set<String>) -> Bool {
        host == domain || host.hasSuffix("." + domain) || confirmed.contains(host)
    }
}
