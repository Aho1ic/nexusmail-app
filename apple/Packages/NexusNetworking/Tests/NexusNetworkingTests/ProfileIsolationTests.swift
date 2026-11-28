import Testing
import Foundation
import NexusCore
@testable import NexusNetworking

@Suite("Profile Session & Redirect Security Tests")
struct ProfileSessionTests {
    @Test func sessionGenerationIncrementsAndInvalidatesOld() {
        let profileID = ProfileID()
        let session = ProfileSession(profileId: profileID, initialGeneration: 1)

        #expect(session.generation == 1)
        #expect(session.isCurrentGeneration(1) == true)
        #expect(session.isCurrentGeneration(2) == false)

        let nextGen = session.incrementGeneration()
        #expect(nextGen == 2)
        #expect(session.generation == 2)
        #expect(session.isCurrentGeneration(1) == false)
        #expect(session.isCurrentGeneration(2) == true)
    }

    @Test func crossOriginRedirectStripsAuthorizationHeader() {
        let delegate = SecureRedirectDelegate()

        let originalURL = URL(string: "https://api.nexusmail.invalid/api/gateway/v2/messages")!
        let crossOriginURL = URL(string: "https://external-cdn.invalid/blob")!
        let sameOriginURL = URL(string: "https://api.nexusmail.invalid/api/gateway/v2/messages/sub")!
        let downgradeURL = URL(string: "http://api.nexusmail.invalid/api/gateway/v2/messages")!

        let originalReq = URLRequest(url: originalURL)
        let dummyResponse = HTTPURLResponse(url: originalURL, statusCode: 302, httpVersion: nil, headerFields: nil)!

        // Create dummy URLSessionTask by dummy session
        let session = URLSession(configuration: .ephemeral)
        let task = session.dataTask(with: originalReq)
        final class RequestBox: @unchecked Sendable {
            var request: URLRequest?
        }

        // 1. Same-origin redirect: preserves Authorization
        var sameReq = URLRequest(url: sameOriginURL)
        sameReq.setValue("Bearer secret-token-123", forHTTPHeaderField: "Authorization")

        let box1 = RequestBox()
        delegate.urlSession(session, task: task, willPerformHTTPRedirection: dummyResponse, newRequest: sameReq) { req in
            box1.request = req
        }
        #expect(box1.request?.value(forHTTPHeaderField: "Authorization") == "Bearer secret-token-123")

        // 2. Cross-origin redirect: MUST strip Authorization and Cookie
        var crossReq = URLRequest(url: crossOriginURL)
        crossReq.setValue("Bearer secret-token-123", forHTTPHeaderField: "Authorization")
        crossReq.setValue("session=xyz", forHTTPHeaderField: "Cookie")

        let box2 = RequestBox()
        delegate.urlSession(session, task: task, willPerformHTTPRedirection: dummyResponse, newRequest: crossReq) { req in
            box2.request = req
        }
        #expect(box2.request?.value(forHTTPHeaderField: "Authorization") == nil)
        #expect(box2.request?.value(forHTTPHeaderField: "Cookie") == nil)

        // 3. HTTPS to HTTP downgrade: MUST block redirect (return nil)
        let downgradeReq = URLRequest(url: downgradeURL)
        let box3 = RequestBox()
        delegate.urlSession(session, task: task, willPerformHTTPRedirection: dummyResponse, newRequest: downgradeReq) { req in
            box3.request = req
        }
        #expect(box3.request == nil)
    }
}

@Suite("Credential Store & Redaction Tests")
struct CredentialStoreTests {
    @Test func tokensAreRedactedInDescription() {
        let tokens = AuthTokens(
            accessToken: "secret-access-token-999",
            refreshToken: "secret-refresh-token-888",
            expiresAtMs: 2000,
            appAccountToken: "uuid-123"
        )

        let desc = tokens.description
        #expect(!desc.contains("secret-access-token-999"))
        #expect(!desc.contains("secret-refresh-token-888"))
        #expect(desc.contains("[REDACTED]"))
    }

    @Test func inMemoryStoreIsolatesProfiles() throws {
        let store = InMemoryCredentialStore()
        let profileA = ProfileID()
        let profileB = ProfileID()

        let tokensA = AuthTokens(
            accessToken: "token_a",
            refreshToken: "refresh_a",
            expiresAtMs: 1000,
            appAccountToken: "app_a"
        )

        try store.saveCredential(
            StoredGatewayCredential(origin: URL(string: "https://gw.nexusmail.invalid")!, credential: .official(tokensA)),
            for: profileA
        )

        let loadedA = try store.loadTokens(for: profileA)
        #expect(loadedA?.accessToken == "token_a")

        let loadedB = try store.loadTokens(for: profileB)
        #expect(loadedB == nil)

        try store.deleteCredential(for: profileA)
        let deletedA = try store.loadTokens(for: profileA)
        #expect(deletedA == nil)
    }
}

@Suite("Single-Flight Refresh Coordinator Tests")
struct RefreshCoordinatorTests {
    @Test func concurrentRefreshCallsCoalesceIntoSingleRequest() async throws {
        final class Counter: @unchecked Sendable {
            var count = 0
            let lock = NSLock()
            func inc() -> Int {
                lock.lock()
                defer { lock.unlock() }
                count += 1
                return count
            }
        }

        let counter = Counter()
        let coordinator = RefreshCoordinator { oldToken in
            let c = counter.inc()
            try await Task.sleep(nanoseconds: 50_000_000) // 50ms delay
            return AuthTokens(
                accessToken: "new_access_\(c)",
                refreshToken: "new_refresh_\(c)",
                expiresAtMs: 5000,
                appAccountToken: "app_1"
            )
        }

        // 5 concurrent tasks simultaneously requesting refresh
        let results = try await withThrowingTaskGroup(of: AuthTokens.self) { group in
            for _ in 0..<5 {
                group.addTask {
                    try await coordinator.refreshToken(using: "old_refresh_token")
                }
            }

            var tokens: [AuthTokens] = []
            for try await token in group {
                tokens.append(token)
            }
            return tokens
        }

        #expect(results.count == 5)
        // All 5 callers must receive the exact same rotated token from the single invocation!
        let firstToken = results[0].accessToken
        for res in results {
            #expect(res.accessToken == firstToken)
        }
        #expect(counter.count == 1) // Handler was executed only ONCE!
    }
}
