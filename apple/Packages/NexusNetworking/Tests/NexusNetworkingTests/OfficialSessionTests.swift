import Foundation
import Security
import Testing
import NexusCore
@testable import NexusNetworking

private let official = URL(string: "https://gw.nexusmail.example")!
private let profile = ProfileID(rawValue: "gateway.official")
private let mailboxes = URLRequest(url: URL(string: "https://gw.nexusmail.example/api/gateway/v2/mailboxes")!)
private let events = URLRequest(url: URL(string: "wss://gw.nexusmail.example/api/gateway/v2/events")!)
/// "Now" in every test here; a token's expiry is given relative to it.
private let clock: Int64 = 1_900_000_000_000

private func session(_ name: String, expiresIn ms: Int64) -> AuthTokens {
    AuthTokens(accessToken: "access-\(name)", refreshToken: "refresh-\(name)", expiresAtMs: clock + ms, appAccountToken: "")
}

/// What the coordinator was asked with, and what it answered.
private final class Renewals: @unchecked Sendable {
    private let lock = NSLock()
    private var seen: [String] = []
    var used: [String] { lock.withLock { seen } }
    func note(_ token: String) { lock.withLock { seen.append(token) } }
}

private func coordinator(
    _ renewals: Renewals, elapsed: @escaping @Sendable () -> ContinuousClock.Instant = { ContinuousClock.now },
    answer: @escaping @Sendable (String) throws -> AuthTokens
) -> RefreshCoordinator {
    RefreshCoordinator(now: { clock }, elapsed: elapsed) { token in
        renewals.note(token)
        return try answer(token)
    }
}

private func client(
    _ credential: StoredGatewayCredential?, refresh: RefreshCoordinator? = nil, loader: StubLoader
) throws -> (APIClient, InMemoryCredentialStore) {
    let store = InMemoryCredentialStore()
    if let credential { try store.saveCredential(credential, for: profile) }
    let api = APIClient(
        session: ProfileSession(profileId: profile), credentialStore: store, refreshCoordinator: refresh, loader: loader,
        requiresSession: true
    )
    return (api, store)
}

private func stored(_ tokens: AuthTokens) -> StoredGatewayCredential {
    StoredGatewayCredential(origin: official, credential: .official(tokens))
}

private func bearers(_ loader: StubLoader) -> [String?] {
    loader.requests.map { $0.value(forHTTPHeaderField: "Authorization") }
}

@Suite("The official service without a session")
struct SignedOutTests {
    /// Nobody signed in, a credential of another kind, and a session that belongs to another origin: the gateway could
    /// only refuse, so nothing goes out, not even a look at which entry answers.
    @Test func nothingIsSentWithoutAnOfficialSession() async throws {
        let others: [StoredGatewayCredential?] = [
            nil,
            StoredGatewayCredential(origin: official, credential: .ownerToken(String(repeating: "t", count: 40))),
            StoredGatewayCredential(origin: URL(string: "https://old.example")!, credential: .official(session("1", expiresIn: 600_000))),
        ]
        for credential in others {
            let loader = StubLoader { _ in (200, "{}") }
            let (api, _) = try client(credential, loader: loader)
            await #expect { _ = try await api.send(mailboxes) } throws: { ($0 as? PlatformError)?.isSignedOut == true }
            await #expect { _ = try await api.authorizedWebSocketTask(for: events) } throws: {
                ($0 as? PlatformError)?.isSignedOut == true
            }
            #expect(loader.requests.isEmpty)
        }
    }

    /// A self-hosted node decides for itself what it answers without a credential.
    @Test func aSelfHostedNodeIsStillAsked() async throws {
        let loader = StubLoader { _ in (200, "{}") }
        let api = APIClient(session: ProfileSession(profileId: profile), credentialStore: InMemoryCredentialStore(), loader: loader)
        _ = try await api.send(mailboxes)
        #expect(bearers(loader) == [nil])
    }

    /// The device has not been unlocked since it started: that says nothing about the session.
    @Test func anUnreadableKeychainIsNotASignOut() async throws {
        struct Locked: CredentialStoreProtocol {
            func saveCredential(_ credential: StoredGatewayCredential, for profileId: ProfileID) throws {}
            func loadCredential(for profileId: ProfileID) throws -> StoredGatewayCredential? {
                throw PlatformError(code: .unknown, message: "Keychain read failed: -25308")
            }
            func deleteCredential(for profileId: ProfileID) throws {}
        }
        let loader = StubLoader { _ in (200, "{}") }
        let api = APIClient(
            session: ProfileSession(profileId: profile), credentialStore: Locked(), loader: loader, requiresSession: true
        )
        await #expect { _ = try await api.send(mailboxes) } throws: { ($0 as? PlatformError)?.isSignedOut == false }
        #expect(loader.requests.isEmpty)
    }
}

@Suite("Renewing the official session")
struct RenewalTests {
    @Test func aTokenAboutToExpireIsRenewedBeforeItIsUsed() async throws {
        let renewals = Renewals()
        let renewed = session("2", expiresIn: 600_000)
        let loader = StubLoader { _ in (200, "{}") }
        let (api, store) = try client(
            stored(session("1", expiresIn: 30_000)), refresh: coordinator(renewals) { _ in renewed }, loader: loader
        )
        _ = try await api.send(mailboxes)
        _ = try await api.send(mailboxes)
        #expect(renewals.used == ["refresh-1"])
        #expect(bearers(loader) == ["Bearer access-2", "Bearer access-2"])
        #expect(try store.loadTokens(for: profile) == renewed)
    }

    @Test func aTokenWithTimeLeftIsUsedAsItIs() async throws {
        let renewals = Renewals()
        let loader = StubLoader { _ in (200, "{}") }
        let (api, _) = try client(
            stored(session("1", expiresIn: 90_000)), refresh: coordinator(renewals) { _ in session("2", expiresIn: 600_000) },
            loader: loader
        )
        _ = try await api.send(mailboxes)
        #expect(renewals.used.isEmpty)
        #expect(bearers(loader) == ["Bearer access-1"])
    }

    /// A refused upgrade looks like any lost connection, so the socket goes out with a token that will be accepted.
    @Test func theSocketCarriesTheRenewedToken() async throws {
        let renewals = Renewals()
        let (api, _) = try client(
            stored(session("1", expiresIn: 0)), refresh: coordinator(renewals) { _ in session("2", expiresIn: 600_000) },
            loader: StubLoader { _ in (200, "{}") }
        )
        let task = try await api.authorizedWebSocketTask(for: events)
        #expect(task.originalRequest?.value(forHTTPHeaderField: "Authorization") == "Bearer access-2")
        task.cancel()
    }

    /// The control plane is down while the token still has seconds left: the request goes out with it. When that is
    /// refused, the reason given is the renewal's, and the refresh token is not presented a second time.
    @Test(arguments: [200, 401])
    func aRenewalThatCannotBeMadeIsTriedOnce(status: Int) async throws {
        let renewals = Renewals()
        let loader = StubLoader { _ in (status, "{}") }
        let (api, store) = try client(
            stored(session("1", expiresIn: 5_000)),
            refresh: coordinator(renewals) { _ in throw PlatformError(code: .capacityUnavailable, message: "down", httpStatus: 503) },
            loader: loader
        )
        if status == 200 {
            _ = try await api.send(mailboxes)
        } else {
            await #expect { _ = try await api.send(mailboxes) } throws: { ($0 as? PlatformError)?.httpStatus == 503 }
        }
        #expect(renewals.used == ["refresh-1"])
        #expect(bearers(loader) == ["Bearer access-1"])
        #expect(try store.loadTokens(for: profile) == session("1", expiresIn: 5_000))
    }

    @Test func aRefusedRenewalEndsTheSessionWithoutSendingTheRequest() async throws {
        let renewals = Renewals()
        let loader = StubLoader { _ in (200, "{}") }
        let (api, store) = try client(
            stored(session("1", expiresIn: 0)),
            refresh: coordinator(renewals) { _ in throw PlatformError(code: .tokenExpired, message: "ended", httpStatus: 401) },
            loader: loader
        )
        await #expect { _ = try await api.send(mailboxes) } throws: { ($0 as? PlatformError)?.isSignedOut == true }
        #expect(loader.requests.isEmpty)
        #expect(try store.loadCredential(for: profile) == nil)
    }

    /// A clock an hour ahead makes every token look expired. It is renewed once, then left alone for a while, instead
    /// of rotating the session with every request.
    @Test func aClockThatIsAheadDoesNotRotateTheSessionWithEveryRequest() async throws {
        final class Elapsed: @unchecked Sendable { var now = ContinuousClock.now }
        let elapsed = Elapsed()
        let renewals = Renewals()
        let refresh = coordinator(renewals, elapsed: { elapsed.now }) { _ in session("2", expiresIn: -3_000_000) }
        let loader = StubLoader { _ in (200, "{}") }
        let (api, _) = try client(stored(session("1", expiresIn: -3_600_000)), refresh: refresh, loader: loader)
        for _ in 0..<3 { _ = try await api.send(mailboxes) }
        #expect(renewals.used == ["refresh-1"])
        elapsed.now += RefreshCoordinator.blindRenewalAge
        _ = try await api.send(mailboxes)
        #expect(renewals.used == ["refresh-1", "refresh-2"])
    }

    /// However far ahead the clock is, the session is not rotated more often than every five minutes. A little under ten
    /// minutes was the worst: each new token looked good on arrival and was due again seconds later.
    @Test(arguments: [0, 240, 300, 480, 510, 530, 539, 545, 3_600])
    func aClockThatIsAheadDoesNotSetThePace(secondsAhead: Int64) async throws {
        final class Passed: @unchecked Sendable { var seconds: Int64 = 0 }
        let passed = Passed()
        let renewals = Renewals()
        let start = ContinuousClock.now
        /// What the control plane issues: ten minutes, by its own clock.
        @Sendable func issued() -> AuthTokens {
            AuthTokens(
                accessToken: "access-\(passed.seconds)", refreshToken: "refresh-\(passed.seconds)",
                expiresAtMs: clock + (passed.seconds + 600) * 1000, appAccountToken: ""
            )
        }
        let refresh = RefreshCoordinator(
            now: { clock + (passed.seconds + secondsAhead) * 1000 }, elapsed: { start + .seconds(passed.seconds) }
        ) { token in
            renewals.note(token)
            return issued()
        }
        var held = issued()
        for second in stride(from: Int64(0), to: 3_600, by: 5) {
            passed.seconds = second
            if await refresh.isDue(held) { held = try await refresh.refreshToken(using: held.refreshToken) }
            #expect(held.expiresAtMs > clock + second * 1000)
        }
        #expect((6...12).contains(renewals.used.count), "\(renewals.used.count) an hour")
    }

    /// Going by a session's age is for that session: another one, signed in to since or still in a Keychain that refused
    /// the write, has its own expiry.
    @Test func onlyTheRenewedSessionIsJudgedByItsAge() async throws {
        let refresh = coordinator(Renewals()) { _ in session("2", expiresIn: 30_000) }
        let renewed = try await refresh.refreshToken(using: "refresh-1")
        #expect(await !refresh.isDue(renewed))
        #expect(await refresh.isDue(session("1", expiresIn: 0)))
    }

    /// Someone signs in while an older session is being renewed: the two never share an answer.
    @Test func twoSessionsDoNotShareARenewal() async throws {
        let refresh = RefreshCoordinator(now: { clock }) { token in
            try await Task.sleep(for: .milliseconds(30))
            return AuthTokens(accessToken: "for-\(token)", refreshToken: "next", expiresAtMs: clock + 600_000, appAccountToken: "")
        }
        async let first = refresh.refreshToken(using: "a")
        async let second = refresh.refreshToken(using: "b")
        #expect(try await [first, second].map(\.accessToken) == ["for-a", "for-b"])
    }
}

@Suite("Storing a credential in the Keychain")
struct KeychainWriteTests {
    private final class Calls: @unchecked Sendable {
        var made: [String] = []
        var added: [String: Any] = [:]
    }

    private func store(_ calls: Calls, update: OSStatus, add: OSStatus = errSecSuccess) -> KeychainCredentialStore {
        KeychainCredentialStore(servicePrefix: "test", accessGroup: nil, writing: .init(
            update: { _, changes in
                calls.made.append("update \(changes.keys.sorted())")
                return update
            },
            add: { item in
                calls.made.append("add")
                calls.added = item
                return add
            }
        ))
    }

    /// Deleting first left nothing stored when the write that followed did not happen.
    @Test func aStoredCredentialIsReplacedInPlace() throws {
        let calls = Calls()
        try store(calls, update: errSecSuccess).saveCredential(stored(session("1", expiresIn: 0)), for: profile)
        #expect(calls.made == ["update \([kSecValueData as String])"])
    }

    @Test func theFirstCredentialIsAdded() throws {
        let calls = Calls()
        try store(calls, update: errSecItemNotFound).saveCredential(stored(session("1", expiresIn: 0)), for: profile)
        #expect(calls.made.last == "add")
        #expect(calls.added[kSecAttrAccessible as String] as? String == kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly as String)
    }

    @Test func aRefusedWriteIsAnError() {
        let locked = store(Calls(), update: errSecInteractionNotAllowed)
        #expect(throws: PlatformError.self) { try locked.saveCredential(stored(session("1", expiresIn: 0)), for: profile) }
    }
}
