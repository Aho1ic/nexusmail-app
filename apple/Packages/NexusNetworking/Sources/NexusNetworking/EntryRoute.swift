import Foundation

/// Which of one service's entries requests go to.
///
/// The official service answers at two addresses, and a network can block either one: the mainland entry listens on
/// port 8443, which many proxy apps do not carry, so turning a proxy on left temporary mail unreachable while the
/// other entry worked (2026-12-07). Requests are written for `origin`, the entry the session is bound to, and are sent
/// to the entry that answers. The credential stays bound to `origin`: it is attached before the request gets here, and
/// `alternate` is the same service, named by the build and never by a server's answer.
///
/// An entry that has not answered for a while is asked first, with a request that means nothing, and the other entry
/// is asked beside it when it is slow. The real request is then sent once. Sending it again elsewhere after a failure
/// would not be safe for all of them: a refresh token presented twice ends the session.
public actor EntryRoute {
    private let origin: URL
    private let alternate: URL
    private let trust: TimeInterval
    private let headStart: Duration
    private let now: @Sendable () -> Date
    private var current: URL
    private var answeredAt = Date.distantPast
    private var choice: Task<URL, Error>?

    public init(
        origin: URL, alternate: URL, trust: TimeInterval = 60, headStart: Duration = .seconds(2),
        now: @escaping @Sendable () -> Date = { Date() }
    ) {
        self.origin = origin
        self.alternate = alternate
        self.trust = trust
        self.headStart = headStart
        self.now = now
        current = origin
    }

    /// The request addressed to the entry that answers. Throws when neither does.
    func routed(_ request: URLRequest, over loader: HTTPDataLoading) async throws -> URLRequest {
        guard let url = request.url, Self.sameOrigin(url, origin) else { return request }
        if now().timeIntervalSince(answeredAt) > trust { current = try await choose(over: loader) }
        return addressed(request)
    }

    /// The request addressed to the entry that last answered, for the event socket.
    func addressed(_ request: URLRequest) -> URLRequest {
        guard let url = request.url, Self.sameOrigin(url, origin), current != origin,
              var parts = URLComponents(url: url, resolvingAgainstBaseURL: false) else { return request }
        parts.host = current.host
        parts.port = current.port
        var moved = request
        moved.url = parts.url ?? url
        return moved
    }

    func answered() { answeredAt = now() }
    /// The next request asks both entries again.
    func failed() { answeredAt = .distantPast }

    /// One round of asking at a time; requests that arrive meanwhile wait for its result.
    private func choose(over loader: HTTPDataLoading) async throws -> URL {
        if let choice { return try await choice.value }
        let first = current
        let second = current == origin ? alternate : origin
        let headStart = headStart
        let task = Task { try await Self.firstToAnswer(first, second, headStart: headStart, over: loader) }
        choice = task
        defer { choice = nil }
        let entry = try await task.value
        answeredAt = now()
        return entry
    }

    private static func firstToAnswer(
        _ first: URL, _ second: URL, headStart: Duration, over loader: HTTPDataLoading
    ) async throws -> URL {
        try await withThrowingTaskGroup(of: Result<URL, Error>.self) { group in
            let (hurry, hurryNow) = AsyncStream<Void>.makeStream()
            group.addTask {
                do { return .success(try await ask(first, over: loader)) } catch {
                    hurryNow.finish()
                    return .failure(error)
                }
            }
            group.addTask {
                // Asked after the head start, or as soon as the first entry failed.
                await withTaskGroup(of: Void.self) { wait in
                    wait.addTask { try? await Task.sleep(for: headStart) }
                    wait.addTask { for await _ in hurry {} }
                    await wait.next()
                    wait.cancelAll()
                }
                do {
                    try Task.checkCancellation()
                    return .success(try await ask(second, over: loader))
                } catch { return .failure(error) }
            }
            defer { group.cancelAll() }
            var failure: Error = URLError(.cannotConnectToHost)
            while let result = try await group.next() {
                switch result {
                case .success(let entry): return entry
                case .failure(let error): failure = error
                }
            }
            throw failure
        }
    }

    /// Any answer below 500 will do; a 5xx is an entry that cannot reach the service behind it.
    private static func ask(_ entry: URL, over loader: HTTPDataLoading) async throws -> URL {
        var request = URLRequest(url: entry.appendingPathComponent("/"))
        request.httpMethod = "HEAD"
        request.timeoutInterval = 12
        let (_, response) = try await loader.data(for: request)
        guard let status = (response as? HTTPURLResponse)?.statusCode, status < 500 else {
            throw URLError(.badServerResponse)
        }
        return entry
    }

    /// Scheme aside (`wss` is `https` to the same place): the same host and port.
    private static func sameOrigin(_ a: URL, _ b: URL) -> Bool {
        a.host?.lowercased() == b.host?.lowercased() && (a.port ?? 443) == (b.port ?? 443)
            && ["https", "wss"].contains(a.scheme?.lowercased() ?? "")
    }
}

/// Sends each request to the entry `route` chose.
public struct EntryRoutingLoader: HTTPDataLoading {
    private let route: EntryRoute
    private let loader: HTTPDataLoading

    public init(route: EntryRoute, loader: HTTPDataLoading) {
        self.route = route
        self.loader = loader
    }

    public func data(for request: URLRequest) async throws -> (Data, URLResponse) {
        let routed = try await route.routed(request, over: loader)
        do {
            let answer = try await loader.data(for: routed)
            await route.answered()
            return answer
        } catch {
            if !Task.isCancelled { await route.failed() }
            throw error
        }
    }
}
