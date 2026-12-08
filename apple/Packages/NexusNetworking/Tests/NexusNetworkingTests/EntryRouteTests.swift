import Foundation
import Testing
import NexusCore
@testable import NexusNetworking

/// Two entries of one service, each of which can be cut off.
private final class EntriesLoader: HTTPDataLoading, @unchecked Sendable {
    enum Reach { case up, refused, silent, broken }
    private let lock = NSLock()
    private var reach: [String: Reach]
    private var seen: [URLRequest] = []

    init(_ reach: [String: Reach]) { self.reach = reach }
    func set(_ host: String, _ value: Reach) { lock.withLock { reach[host] = value } }
    /// What was really asked of the service: the entry checks aside.
    var sent: [URLRequest] { lock.withLock { seen }.filter { $0.httpMethod != "HEAD" } }
    var checks: Int { lock.withLock { seen }.count { $0.httpMethod == "HEAD" } }

    func data(for request: URLRequest) async throws -> (Data, URLResponse) {
        let url = try #require(request.url)
        let state = lock.withLock { seen.append(request); return reach[url.host() ?? ""] ?? .refused }
        switch state {
        case .refused: throw URLError(.cannotConnectToHost)
        case .silent: try await Task.sleep(for: .seconds(60)); throw URLError(.timedOut)
        case .up, .broken:
            let status = state == .up ? 200 : 502
            return (Data("{}".utf8), try #require(HTTPURLResponse(url: url, statusCode: status, httpVersion: nil, headerFields: nil)))
        }
    }
}

@Suite("Official entry route")
struct EntryRouteTests {
    private let origin = URL(string: "https://a.example:8443")!
    private let alternate = URL(string: "https://b.example")!

    private func routed(_ entries: EntriesLoader) -> (EntryRoutingLoader, EntryRoute) {
        let route = EntryRoute(origin: origin, alternate: alternate, headStart: .milliseconds(50))
        return (EntryRoutingLoader(route: route, loader: entries), route)
    }

    private func post(_ path: String) -> URLRequest {
        var request = URLRequest(url: URL(string: "https://a.example:8443/\(path)?x=1")!)
        request.httpMethod = "POST"
        request.setValue("Bearer t", forHTTPHeaderField: "Authorization")
        return request
    }

    @Test func aReachableOwnEntryIsUsedAndCheckedOnce() async throws {
        let entries = EntriesLoader(["a.example": .up, "b.example": .up])
        let (loader, _) = routed(entries)
        for _ in 0..<3 { _ = try await loader.data(for: post("one")) }
        #expect(entries.sent.allSatisfy { $0.url?.host() == "a.example" })
        #expect(entries.checks == 1)
    }

    @Test(arguments: ["refused", "silent", "broken"])
    func aBlockedOwnEntrySendsTheRequestOnceToTheOther(_ kind: String) async throws {
        let blocked: EntriesLoader.Reach = kind == "refused" ? .refused : kind == "silent" ? .silent : .broken
        let entries = EntriesLoader(["a.example": blocked, "b.example": .up])
        let (loader, route) = routed(entries)
        _ = try await loader.data(for: post("refresh"))
        #expect(entries.sent.map { $0.url?.absoluteString } == ["https://b.example/refresh?x=1"])
        #expect(entries.sent.first?.value(forHTTPHeaderField: "Authorization") == "Bearer t")
        let socket = await route.addressed(URLRequest(url: URL(string: "wss://a.example:8443/events")!))
        #expect(socket.url?.absoluteString == "wss://b.example/events")
    }

    /// A refresh token presented twice ends the session, so a request that failed on the way is never sent again here;
    /// the next one looks for an entry afresh.
    @Test func aFailedRequestIsNotRepeated() async throws {
        let entries = EntriesLoader(["a.example": .up, "b.example": .up])
        let (loader, _) = routed(entries)
        _ = try await loader.data(for: post("one"))
        entries.set("a.example", .refused)
        await #expect(throws: URLError.self) { try await loader.data(for: post("refresh")) }
        #expect(entries.sent.count == 2)
        _ = try await loader.data(for: post("two"))
        #expect(entries.sent.last?.url?.host() == "b.example")
    }

    @Test func withNeitherEntryNothingIsSent() async {
        let entries = EntriesLoader([:])
        let (loader, _) = routed(entries)
        await #expect(throws: URLError.self) { try await loader.data(for: post("one")) }
        #expect(entries.sent.isEmpty)
    }

    @Test func otherHostsAreLeftAlone() async throws {
        let entries = EntriesLoader(["c.example": .up])
        let (loader, _) = routed(entries)
        _ = try await loader.data(for: URLRequest(url: URL(string: "https://c.example/x")!))
        #expect(entries.checks == 0)
        #expect(entries.sent.first?.url?.host() == "c.example")
    }
}
