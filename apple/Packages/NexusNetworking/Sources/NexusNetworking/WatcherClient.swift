import Foundation
import NexusCore

/// One mailbox the official watcher holds, as the watcher reports it. It carries no address and no secret.
public struct WatchedMailbox: Sendable, Equatable, Decodable {
    /// The app's local account id; the same opaque value the wake push carries as `nx.account`.
    public let accountRef: String
    public let provider: String
    /// `active`, or `auth_failed` after the provider refused the login three times in a row.
    public let state: String

    public init(accountRef: String, provider: String, state: String) {
        self.accountRef = accountRef
        self.provider = provider
        self.state = state
    }
}

/// The IMAP or POP3 server of a mailbox that is not a preset, which the watcher cannot look up itself. The watcher only
/// accepts a public address, on port 993 (IMAP) or 995 (POP3) with TLS, or 143 or 110 with STARTTLS.
public struct WatchedServer: Sendable, Equatable, Encodable {
    public let host: String
    public let port: Int
    /// "tls" (implicit) or "starttls".
    public let tls: String
    /// "pop3" for a mailbox read over POP3; nil (left out of the JSON) for IMAP, so an IMAP request is unchanged.
    public let `protocol`: String?

    public init(host: String, port: Int, tls: String, protocol: String? = nil) {
        self.host = host
        self.port = port
        self.tls = tls
        self.protocol = `protocol`
    }

    public var isPOP3: Bool { `protocol` == "pop3" }
}

/// The official watchers, served on the control plane's origin: the one in Tokyo (`/api/watcher/v1`) for most
/// providers, and the one in Shanghai (`/api/watcher-cn/v1`) for `mainlandProviders`.
///
/// `watch` is the one call in the app that sends a personal (A) mailbox's login to an official service, and it is
/// only made after the user turned the per-account switch on and accepted the explanation. The watcher seals the
/// login under a KMS key, keeps an IMAP IDLE on INBOX (a POP3 mailbox it logs in to every few minutes, for the list of
/// message ids), and never reads a header or a body; the wake push it causes carries only `accountRef`. Every call presents the control plane's access token.
public actor WatcherClient {
    /// Providers watched from Shanghai. QQ leaves logins from Tokyo unanswered (2026-12-13), and its users' codes
    /// then stay in mainland China. Every other provider, and every mailbox opted in before, is watched in Tokyo.
    public static let mainlandProviders: Set<String> = ["qq"]

    private let base: URL
    private let mainland: URL
    private let loader: HTTPDataLoading
    private let decoder: JSONDecoder

    public init(origin: URL, loader: HTTPDataLoading) {
        var root = origin.absoluteString
        while root.hasSuffix("/") { root.removeLast() }
        self.base = URL(string: root + "/api/watcher/v1") ?? origin
        self.mainland = URL(string: root + "/api/watcher-cn/v1") ?? origin
        self.loader = loader
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        self.decoder = decoder
    }

    /// `GET /accounts` on both watchers, merged. A mailbox is held by one of them.
    public func list(_ tokens: AuthTokens) async throws -> [WatchedMailbox] {
        let tokyo = try await list(tokens, at: base)
        let shanghai = try await tolerating404 { try await self.list(tokens, at: self.mainland) } ?? []
        return tokyo + shanghai.filter { held in !tokyo.contains { $0.accountRef == held.accountRef } }
    }

    private func list(_ tokens: AuthTokens, at root: URL) async throws -> [WatchedMailbox] {
        struct Reply: Decodable { let accounts: [WatchedMailbox] }
        let data = try await raw("GET", "/accounts", body: nil, bearer: tokens.accessToken, at: root)
        guard let reply = try? decoder.decode(Reply.self, from: data) else {
            throw PlatformError(code: .unknown, message: "The watcher answered outside its contract", httpStatus: 502)
        }
        return reply.accounts
    }

    /// A 404 from the Shanghai path means no watcher answers there (an entry not yet routing it), so it holds nothing.
    private func tolerating404<T>(_ call: () async throws -> T) async throws -> T? {
        do {
            return try await call()
        } catch let error as PlatformError where error.httpStatus == 404 {
            return nil
        }
    }

    /// `PUT /accounts/{ref}` with the provider preset name and the app password, plus the IMAP server for a mailbox
    /// that is not a preset. The watcher logs in once before storing anything, so a wrong password fails here (422
    /// `auth_failed`).
    public func watch(
        _ tokens: AuthTokens, accountRef: String, provider: String, username: String, secret: String,
        server: WatchedServer? = nil, auth: String? = nil
    ) async throws -> WatchedMailbox {
        // Nil fields are left out of the JSON: a password preset's request is the same as before. `auth` is
        // "oauth2" when `secret` is the refresh token of an OAuth mailbox.
        struct Body: Encodable {
            let provider: String; let username: String; let secret: String; let server: WatchedServer?; let auth: String?
        }
        let body = try JSONEncoder().encode(Body(provider: provider, username: username, secret: secret, server: server, auth: auth))
        let root = Self.mainlandProviders.contains(provider) ? mainland : base
        let data = try await raw(
            "PUT", "/accounts/\(try Self.path(accountRef))", body: body, bearer: tokens.accessToken, at: root,
            timeout: Self.watchTimeout
        )
        guard let reply = try? decoder.decode(WatchedMailbox.self, from: data) else {
            throw PlatformError(code: .unknown, message: "The watcher answered outside its contract", httpStatus: 502)
        }
        return reply
    }

    /// `DELETE /accounts/{ref}` on both watchers: stops watching and deletes the sealed login wherever it is held.
    /// Succeeds when it was not watched.
    public func unwatch(_ tokens: AuthTokens, accountRef: String) async throws {
        let ref = try Self.path(accountRef)
        _ = try await raw("DELETE", "/accounts/\(ref)", body: nil, bearer: tokens.accessToken, at: base)
        _ = try await tolerating404 { try await self.raw("DELETE", "/accounts/\(ref)", body: nil, bearer: tokens.accessToken, at: self.mainland) }
    }

    /// `DELETE /accounts` on both watchers: every mailbox of the signed-in account.
    public func unwatchAll(_ tokens: AuthTokens) async throws {
        _ = try await raw("DELETE", "/accounts", body: nil, bearer: tokens.accessToken, at: base)
        _ = try await tolerating404 { try await self.raw("DELETE", "/accounts", body: nil, bearer: tokens.accessToken, at: self.mainland) }
    }

    /// The ref goes into the path, so it is held to the watcher's own rule rather than percent-encoded.
    private static func path(_ ref: String) throws -> String {
        let allowed = CharacterSet(charactersIn: "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-")
        guard !ref.isEmpty, ref.count <= 64, ref.unicodeScalars.allSatisfy(allowed.contains) else {
            throw PlatformError(code: .invalidRequest, message: "Invalid account reference")
        }
        return ref
    }

    /// How long an opt-in may take: the watcher's test login waits up to 45 s for a slow provider (QQ) before it
    /// answers, longer than the session's 30 s default.
    static let watchTimeout: TimeInterval = 70

    private func raw(
        _ method: String, _ path: String, body: Data?, bearer: String, at root: URL, timeout: TimeInterval? = nil
    ) async throws -> Data {
        guard let url = URL(string: root.absoluteString + path) else {
            throw PlatformError(code: .invalidRequest, message: "Invalid watcher URL")
        }
        var request = URLRequest(url: url)
        if let timeout { request.timeoutInterval = timeout }
        request.httpMethod = method
        request.setValue("Bearer \(bearer)", forHTTPHeaderField: "Authorization")
        if let body {
            request.httpBody = body
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }
        let (data, response): (Data, URLResponse)
        do {
            (data, response) = try await loader.data(for: request)
        } catch {
            if Task.isCancelled { throw CancellationError() }
            throw PlatformError(code: .capacityUnavailable, message: "Network request failed", httpStatus: 503)
        }
        guard let http = response as? HTTPURLResponse else {
            throw PlatformError(code: .unknown, message: "Invalid non-HTTP response")
        }
        guard (200..<300).contains(http.statusCode) else {
            throw APIClient.platformError(data: data, statusCode: http.statusCode)
        }
        return data
    }
}
