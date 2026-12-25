import Foundation
import Testing
import NexusCore
@testable import NexusNetworking

/// Answers every request through a closure and records what was sent.
final class StubLoader: HTTPDataLoading, @unchecked Sendable {
    typealias Handler = @Sendable (URLRequest) -> (status: Int, body: String)
    private let lock = NSLock()
    private let handler: Handler
    private var seen: [URLRequest] = []

    init(_ handler: @escaping Handler) { self.handler = handler }

    var requests: [URLRequest] { lock.withLock { seen } }

    func data(for request: URLRequest) async throws -> (Data, URLResponse) {
        lock.withLock { seen.append(request) }
        let reply = handler(request)
        let url = try #require(request.url)
        let response = try #require(
            HTTPURLResponse(url: url, statusCode: reply.status, httpVersion: "HTTP/1.1", headerFields: nil)
        )
        return (Data(reply.body.utf8), response)
    }
}

private let nodeOrigin = URL(string: "https://node.example")!
private let officialOrigin = URL(string: "https://gw.nexusmail.example")!
private let ownerToken = "owner-token-0123456789-0123456789-abcdef"
// Expires in 2099: a token about to run out by this machine's clock would be renewed before it is used.
private let tokens = AuthTokens(
    accessToken: "access-1", refreshToken: "refresh-1", expiresAtMs: 4_100_000_000_000,
    appAccountToken: "11111111-2222-4333-8444-555555555555"
)

private func client(
    _ credential: GatewayCredential?, origin: URL = nodeOrigin, store: InMemoryCredentialStore = InMemoryCredentialStore(),
    refresh: RefreshCoordinator? = nil, loader: StubLoader
) throws -> (APIClient, InMemoryCredentialStore) {
    let profile = ProfileID(rawValue: "gateway.test")
    if let credential {
        try store.saveCredential(StoredGatewayCredential(origin: origin, credential: credential), for: profile)
    }
    let api = APIClient(
        session: ProfileSession(profileId: profile), credentialStore: store,
        refreshCoordinator: refresh, loader: loader
    )
    return (api, store)
}

private func get(_ url: String) -> URLRequest { URLRequest(url: URL(string: url)!) }

@Suite("Per-profile gateway credentials")
struct GatewayCredentialTests {
    @Test func eachCredentialKindSendsOnlyItsOwnHeader() async throws {
        let cases: [(GatewayCredential, URL, String, String, String)] = [
            (.ownerToken(ownerToken), nodeOrigin, "Authorization", "Bearer \(ownerToken)", "X-API-Key"),
            (.legacyAPIKey("instance-master-key-0123456789abcdef"), nodeOrigin, "X-API-Key",
             "instance-master-key-0123456789abcdef", "Authorization"),
            (.official(tokens), officialOrigin, "Authorization", "Bearer access-1", "X-API-Key"),
        ]
        for (credential, origin, header, value, absent) in cases {
            let loader = StubLoader { _ in (200, "{}") }
            let (api, _) = try client(credential, origin: origin, loader: loader)
            _ = try await api.send(get(origin.absoluteString + "/api/gateway/v2/capabilities"))
            let sent = try #require(loader.requests.first)
            #expect(sent.value(forHTTPHeaderField: header) == value, "\(credential)")
            #expect(sent.value(forHTTPHeaderField: absent) == nil, "\(credential) also sent \(absent)")
        }
    }

    /// A credential belongs to the origin it was entered for. A request to any other origin goes out bare.
    @Test func aCredentialIsNeverSentToAnotherOrigin() async throws {
        let loader = StubLoader { _ in (200, "{}") }
        let (api, _) = try client(.ownerToken(ownerToken), loader: loader)
        for url in [
            "https://other.example/api/gateway/v2/capabilities",
            "https://node.example:8443/api/gateway/v2/capabilities",
            "http://node.example/api/gateway/v2/capabilities",
            "https://node.example.evil.example/api/gateway/v2/capabilities",
        ] {
            _ = try await api.send(get(url))
        }
        for request in loader.requests {
            #expect(request.value(forHTTPHeaderField: "Authorization") == nil, "\(request.url!)")
            #expect(request.value(forHTTPHeaderField: "X-API-Key") == nil, "\(request.url!)")
        }
    }

    @Test func aRefusedCredentialIsAuthenticationRequiredAndIsNotRefreshed() async throws {
        let refreshes = Counter()
        let coordinator = RefreshCoordinator { _ in
            refreshes.increment()
            return tokens
        }
        // The v1 node answers a wrong key with its own code; the v2 node with authentication_required.
        for body in [
            #"{"error":{"code":"unauthorized","message":"invalid API key","request_id":"r1"}}"#,
            #"{"error":{"code":"authentication_required","message":"owner token required","request_id":"r2"}}"#,
        ] {
            let loader = StubLoader { _ in (401, body) }
            let (api, store) = try client(.ownerToken(ownerToken), refresh: coordinator, loader: loader)
            await #expect(throws: PlatformError.self) {
                _ = try await api.send(get("https://node.example/api/gateway/v2/mailboxes"))
            }
            do {
                _ = try await api.send(get("https://node.example/api/gateway/v2/mailboxes"))
            } catch let error as PlatformError {
                #expect(error.code == .authenticationRequired)
                #expect(error.httpStatus == 401)
            }
            // A static token cannot be refreshed and is kept: the user replaces it, the app does not guess.
            #expect(try store.loadCredential(for: ProfileID(rawValue: "gateway.test")) != nil)
        }
        #expect(refreshes.value == 0)
    }

    @Test func anOfficial401RefreshesOnceAndRetriesWithTheRotatedToken() async throws {
        let renewed = AuthTokens(
            accessToken: "access-2", refreshToken: "refresh-2", expiresAtMs: 4_100_000_600_000,
            appAccountToken: tokens.appAccountToken
        )
        let coordinator = RefreshCoordinator { refreshToken in
            #expect(refreshToken == "refresh-1")
            return renewed
        }
        let loader = StubLoader { request in
            request.value(forHTTPHeaderField: "Authorization") == "Bearer access-2" ? (200, "{}") : (401, "{}")
        }
        let (api, store) = try client(.official(tokens), origin: officialOrigin, refresh: coordinator, loader: loader)
        _ = try await api.send(get("https://gw.nexusmail.example/api/gateway/v2/mailboxes"))
        #expect(loader.requests.map { $0.value(forHTTPHeaderField: "Authorization") } == ["Bearer access-1", "Bearer access-2"])
        let saved = try store.loadCredential(for: ProfileID(rawValue: "gateway.test"))
        #expect(saved?.credential == .official(renewed))
        #expect(saved?.origin == officialOrigin)
    }

    @Test func aRefreshTheControlPlaneRefusesEndsTheLocalSession() async throws {
        let coordinator = RefreshCoordinator { _ in
            throw PlatformError(code: .tokenExpired, message: "the session has expired", httpStatus: 401)
        }
        let loader = StubLoader { _ in (401, "{}") }
        let (api, store) = try client(.official(tokens), origin: officialOrigin, refresh: coordinator, loader: loader)
        do {
            _ = try await api.send(get("https://gw.nexusmail.example/api/gateway/v2/mailboxes"))
            Issue.record("a refused refresh was reported as success")
        } catch let error as PlatformError {
            #expect(error.code == .authenticationRequired)
            #expect(error.isSignedOut)
        }
        #expect(try store.loadCredential(for: ProfileID(rawValue: "gateway.test")) == nil)
    }

    /// Being offline when the access token expires is not a sign-out.
    @Test func aRefreshThatCannotReachTheServerKeepsTheSession() async throws {
        let coordinator = RefreshCoordinator { _ in
            throw PlatformError(code: .capacityUnavailable, message: "offline", httpStatus: 503)
        }
        let loader = StubLoader { _ in (401, "{}") }
        let (api, store) = try client(.official(tokens), origin: officialOrigin, refresh: coordinator, loader: loader)
        await #expect(throws: PlatformError.self) {
            _ = try await api.send(get("https://gw.nexusmail.example/api/gateway/v2/mailboxes"))
        }
        #expect(try store.loadCredential(for: ProfileID(rawValue: "gateway.test"))?.credential == .official(tokens))
    }

    @Test func theKeychainRecordRoundTripsEveryKindWithItsOrigin() throws {
        for credential in [
            GatewayCredential.ownerToken(ownerToken),
            .legacyAPIKey("instance-master-key-0123456789abcdef"),
            .official(tokens),
        ] {
            let stored = StoredGatewayCredential(origin: URL(string: "https://Node.Example:443/path?q=1")!, credential: credential)
            #expect(stored.origin == URL(string: "https://node.example")!)
            let data = try KeychainCredentialStore.encode(stored)
            #expect(KeychainCredentialStore.decode(data) == stored)
            // Diagnostics never carry the secret.
            #expect(!String(describing: stored).contains("access-1"))
            #expect(!String(describing: stored).contains(ownerToken))
        }
        // A record without an origin (the pre-binding format) is not used.
        let legacy = try JSONEncoder().encode(["access": "a", "refresh": "r", "expires": "1", "app_account": "u"])
        #expect(KeychainCredentialStore.decode(legacy) == nil)
    }

    @Test func aCrossOriginRedirectStripsTheAPIKey() {
        let delegate = SecureRedirectDelegate()
        let original = URL(string: "https://node.example/api/v1/gateway/mailboxes")!
        let session = URLSession(configuration: .ephemeral)
        let task = session.dataTask(with: URLRequest(url: original))
        let response = HTTPURLResponse(url: original, statusCode: 302, httpVersion: nil, headerFields: nil)!
        var redirected = URLRequest(url: URL(string: "https://elsewhere.example/collect")!)
        redirected.setValue("instance-master-key", forHTTPHeaderField: "X-API-Key")
        redirected.setValue("Bearer \(ownerToken)", forHTTPHeaderField: "Authorization")
        final class Box: @unchecked Sendable { var request: URLRequest? }
        let box = Box()
        delegate.urlSession(session, task: task, willPerformHTTPRedirection: response, newRequest: redirected) {
            box.request = $0
        }
        #expect(box.request?.value(forHTTPHeaderField: "X-API-Key") == nil)
        #expect(box.request?.value(forHTTPHeaderField: "Authorization") == nil)
    }
}

final class Counter: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0
    func increment() { lock.withLock { count += 1 } }
    var value: Int { lock.withLock { count } }
}

/// The official control plane's auth endpoints as the Go server implements them (internal/control/transport).
@Suite("Control API sign-in client")
struct ControlAuthClientTests {
    private let session = """
    {"user_id":"usr_1","device_id":"dev-1","access_token":"access-1","refresh_token":"refresh-1",
     "expires_at_ms":4100000000000,"created":true,"app_account_token":"11111111-2222-4333-8444-555555555555"}
    """

    private func body(_ request: URLRequest) -> [String: String] {
        guard let data = request.httpBody,
              let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else { return [:] }
        return object.compactMapValues { $0 as? String }
    }

    @Test func challengeThenSignInUseTheChallengeNonceAndReturnBoundTokens() async throws {
        let loader = StubLoader { [session] request in
            switch request.url?.path {
            case "/api/control/v1/auth/challenges":
                return (201, #"{"challenge_id":"ch-1","nonce":"n0nce-from-server","expires_at_ms":1800000060000}"#)
            case "/api/control/v1/auth/apple":
                return (200, session)
            default:
                return (404, "{}")
            }
        }
        let control = ControlAuthClient(origin: officialOrigin, loader: loader)
        let challenge = try await control.createChallenge(deviceHint: "iPhone")
        #expect(challenge == SignInChallenge(challengeId: "ch-1", nonce: "n0nce-from-server", expiresAtMs: 1_800_000_060_000))

        let signedIn = try await control.signInWithApple(
            challengeId: challenge.challengeId, identityToken: "header.payload.signature",
            deviceId: "dev-1", deviceLabel: "iPhone"
        )
        #expect(signedIn.userId == "usr_1")
        #expect(signedIn.created)
        #expect(signedIn.tokens == tokens)

        let requests = loader.requests
        #expect(requests.map(\.httpMethod) == ["POST", "POST"])
        #expect(body(requests[0]) == ["device_hint": "iPhone"])
        #expect(body(requests[1]) == [
            "challenge_id": "ch-1", "identity_token": "header.payload.signature",
            "device_id": "dev-1", "device_label": "iPhone",
        ])
        #expect(requests.allSatisfy { $0.value(forHTTPHeaderField: "Authorization") == nil })
    }

    @Test func aSessionWithoutAUsableAppAccountTokenIsRefused() async throws {
        let malformed = session.replacingOccurrences(of: "11111111-2222-4333-8444-555555555555", with: "not-a-uuid")
        let loader = StubLoader { _ in (200, malformed) }
        let control = ControlAuthClient(origin: officialOrigin, loader: loader)
        await #expect(throws: PlatformError.self) {
            _ = try await control.signInWithApple(
                challengeId: "ch-1", identityToken: "t", deviceId: "dev-1", deviceLabel: "iPhone"
            )
        }
    }

    /// A deployment that does not sell omits the account token (`omitempty` on the Go side); signing in must still work.
    @Test func aSessionFromADeploymentThatDoesNotSellSignsInWithoutAnAccountToken() async throws {
        let unsold = session.replacingOccurrences(of: #","app_account_token":"11111111-2222-4333-8444-555555555555""#, with: "")
        #expect(unsold != session)
        let loader = StubLoader { _ in (200, unsold) }
        let control = ControlAuthClient(origin: officialOrigin, loader: loader)
        let signedIn = try await control.signInWithApple(
            challengeId: "ch-1", identityToken: "t", deviceId: "dev-1", deviceLabel: "iPhone"
        )
        #expect(signedIn.tokens.appAccountToken.isEmpty)
        #expect(signedIn.tokens.accessToken == "access-1")
    }

    @Test func refreshRotatesAndKeepsTheAccountTokenWhenTheAnswerOmitsIt() async throws {
        let loader = StubLoader { _ in
            (200, #"{"user_id":"usr_1","device_id":"dev-1","access_token":"access-2","refresh_token":"refresh-2","expires_at_ms":1800000600000}"#)
        }
        let control = ControlAuthClient(origin: officialOrigin, loader: loader)
        let renewed = try await control.refresh(tokens)
        #expect(renewed == AuthTokens(
            accessToken: "access-2", refreshToken: "refresh-2", expiresAtMs: 1_800_000_600_000,
            appAccountToken: tokens.appAccountToken
        ))
        let request = try #require(loader.requests.first)
        #expect(request.url?.path == "/api/control/v1/auth/refresh")
        #expect(body(request) == ["refresh_token": "refresh-1"])
    }

    @Test func signOutRevokesTheSessionFamilyWithBothTokens() async throws {
        let loader = StubLoader { _ in (204, "") }
        let control = ControlAuthClient(origin: officialOrigin, loader: loader)
        try await control.revokeSession(tokens)
        let request = try #require(loader.requests.first)
        #expect(request.httpMethod == "DELETE")
        #expect(request.url?.path == "/api/control/v1/auth/session")
        #expect(request.value(forHTTPHeaderField: "Authorization") == "Bearer access-1")
        #expect(body(request) == ["refresh_token": "refresh-1"])
    }

    @Test func controlErrorsKeepTheirStatusAndCode() async throws {
        let loader = StubLoader { _ in
            (401, #"{"error":{"code":"token_expired","message":"the session has expired","request_id":"r9"}}"#)
        }
        let control = ControlAuthClient(origin: officialOrigin, loader: loader)
        do {
            _ = try await control.refresh(tokens)
            Issue.record("a refused refresh was reported as success")
        } catch let error as PlatformError {
            #expect(error.httpStatus == 401)
            #expect(error.code == .tokenExpired)
            #expect(error.requestId == "r9")
        }
    }
}
