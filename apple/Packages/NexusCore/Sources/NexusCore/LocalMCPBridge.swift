import Foundation

/// What the two halves of NexusMail's MCP server on the Mac (6-3) agree on. An AI tool (Claude, Cursor) starts the
/// helper (`NexusMailOTPHost --mcp`, inside the app) and talks MCP to it over stdin and stdout, one JSON-RPC message
/// per line. The helper passes each line to the running app through a Unix socket in the shared App Group container,
/// and the app answers. When the app is not running, or its switch is off, the helper answers by itself from the
/// state file the app last wrote: the tools stay listed and every call says why it cannot run.
///
/// Nothing here reads mail. The helper never opens the mail database; every check (the switch, what the
/// AI tools may do, what each mailbox allows) is the app's, on each call.
public enum LocalMCPBridge {
    /// The helper's argument that starts the MCP relay instead of the Chrome host.
    public static let helperArgument = "--mcp"
    public static let socketName = "mcp.sock"
    public static let stateName = "mcp-state.json"
    /// The name an AI tool lists the server under, and the `mcpServers` key in its configuration.
    public static let serverName = "nexusmail"
    /// The longest line either side reads; a longer one ends the connection.
    public static let maximumLineBytes = 4 * 1024 * 1024
    /// The MCP revisions this server speaks, newest first. It uses only tools, which every revision has.
    public static let protocolVersions = ["2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"]

    /// The revision to answer `initialize` with: the client's when it is one of ours, otherwise the newest.
    public static func protocolVersion(requested: String?) -> String {
        requested.flatMap { protocolVersions.contains($0) ? $0 : nil } ?? protocolVersions[0]
    }

    /// The App Group container both processes can reach: the one `NexusOTPAppGroupIdentifier` names in the bundle's
    /// Info.plist. Nil when the group is not provisioned.
    public static func container(bundle: Bundle = .main, fileManager: FileManager = .default) -> URL? {
        guard let group = bundle.object(forInfoDictionaryKey: "NexusOTPAppGroupIdentifier") as? String,
              group.hasPrefix("group.") else { return nil }
        return fileManager.containerURL(forSecurityApplicationGroupIdentifier: group)
    }

    /// The socket's path in the container; nil when it does not fit in `sockaddr_un` (104 bytes with the terminator).
    public static func socketPath(in container: URL) -> String? {
        let path = container.appendingPathComponent(socketName, isDirectory: false).path
        return path.utf8.count < 104 ? path : nil
    }

    /// Calls `body` with the socket's address, for `bind` in the app and `connect` in the helper; nil when the path
    /// does not fit.
    public static func withAddress<Value>(_ path: String, _ body: (UnsafePointer<sockaddr>, socklen_t) -> Value) -> Value? {
        let bytes = Array(path.utf8)
        var address = sockaddr_un()
        guard bytes.count < MemoryLayout.size(ofValue: address.sun_path) else { return nil }
        address.sun_family = sa_family_t(AF_UNIX)
        address.sun_len = UInt8(MemoryLayout<sockaddr_un>.size)
        withUnsafeMutableBytes(of: &address.sun_path) { $0.copyBytes(from: bytes) }
        return withUnsafePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { body($0, socklen_t(MemoryLayout<sockaddr_un>.size)) }
        }
    }

    /// Writes all of `line` and a newline to `descriptor`; false when it could not.
    public static func writeLine(_ line: Data, to descriptor: Int32) -> Bool {
        var bytes = [UInt8](line)
        bytes.append(0x0A)
        var offset = 0
        while offset < bytes.count {
            let written = bytes.withUnsafeBytes { Darwin.write(descriptor, $0.baseAddress! + offset, bytes.count - offset) }
            if written < 0 {
                if errno == EINTR { continue }
                return false
            }
            offset += written
        }
        return true
    }

    /// Splits what arrived into whole lines, keeping the unfinished end in `buffer`. A trailing carriage return is
    /// dropped and so are empty lines. Nil when the unfinished end is longer than `maximumLineBytes`.
    public static func takeLines(from buffer: inout Data) -> [Data]? {
        var lines: [Data] = []
        while let newline = buffer.firstIndex(of: 0x0A) {
            var line = Data(buffer[buffer.startIndex..<newline])
            buffer = Data(buffer[buffer.index(after: newline)...])
            if line.last == 0x0D { line.removeLast() }
            if !line.isEmpty { lines.append(line) }
        }
        return buffer.count > maximumLineBytes ? nil : lines
    }

    /// What the helper says when the app cannot answer. The app writes it to `stateName` whenever the switch or the
    /// tools change; a missing or unreadable file reads as off.
    public struct State: Sendable, Equatable {
        public var enabled: Bool
        /// The tools as `tools/list` gives them, encoded JSON objects.
        public var tools: [Data]

        public init(enabled: Bool, tools: [Data]) {
            self.enabled = enabled
            self.tools = tools
        }

        public func encoded() -> Data {
            let objects = tools.compactMap { try? JSONSerialization.jsonObject(with: $0) }
            let value: [String: Any] = ["enabled": enabled, "tools": objects]
            return (try? JSONSerialization.data(withJSONObject: value, options: [.sortedKeys, .withoutEscapingSlashes])) ?? Data("{}".utf8)
        }

        public init?(_ data: Data) {
            guard let object = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any] else { return nil }
            enabled = object["enabled"] as? Bool ?? false
            tools = (object["tools"] as? [Any] ?? []).compactMap {
                guard $0 is [String: Any] else { return nil }
                return try? JSONSerialization.data(withJSONObject: $0, options: [.sortedKeys, .withoutEscapingSlashes])
            }
        }
    }

    /// Said for every call while the app is not running. The model passes it on, in the person's language.
    public static let notRunning = "NexusMail is not running on this Mac. Ask the person to open NexusMail, then try again."
    /// Said for every call while the switch is off.
    public static let switchedOff = "NexusMail's AI tools are turned off. The person can turn them on in NexusMail › Settings › MCP."

    /// The helper's own answer to one line from the AI tool, for when the app does not answer; nil for a notification
    /// or a response, which need none.
    public static func fallbackReply(to line: Data, state: State?, version: String) -> Data? {
        guard let message = (try? JSONSerialization.jsonObject(with: line)) as? [String: Any] else {
            return reply(id: NSNull(), error: (-32700, "Parse error"))
        }
        guard let id = message["id"], !(id is NSNull) else { return nil }
        guard let method = message["method"] as? String else { return nil }
        let enabled = state?.enabled ?? false
        switch method {
        case "initialize":
            let params = message["params"] as? [String: Any]
            return reply(id: id, result: initializeResult(requested: params?["protocolVersion"] as? String, version: version, instructions: nil))
        case "ping":
            return reply(id: id, result: [:])
        case "tools/list":
            let tools = enabled ? (state?.tools ?? []).compactMap { try? JSONSerialization.jsonObject(with: $0) } : []
            return reply(id: id, result: ["tools": tools])
        case "tools/call":
            return refusal(id: id, state: state)
        default:
            return reply(id: id, error: (-32601, "Method not found"))
        }
    }

    /// What the helper answers a request it had passed on when the app closes the connection first: the app quit, or its
    /// switch was turned off.
    public static func unansweredReply(id: Any, method: String, state: State?) -> Data? {
        method == "tools/call" ? refusal(id: id, state: state) : reply(id: id, error: (-32603, reason(state)))
    }

    private static func refusal(id: Any, state: State?) -> Data? {
        reply(id: id, result: ["content": [["type": "text", "text": reason(state)]], "isError": true])
    }

    private static func reason(_ state: State?) -> String { state?.enabled == true ? notRunning : switchedOff }

    /// A request's id as JSON, the same in the request, its answer and its cancelling.
    public static func key(_ id: Any) -> String? {
        guard JSONSerialization.isValidJSONObject([id]),
              let data = try? JSONSerialization.data(withJSONObject: [id], options: [.sortedKeys]) else { return nil }
        return String(decoding: data, as: UTF8.self)
    }

    /// The answer to `initialize`, the same from the helper and from the app.
    public static func initializeResult(requested: String?, version: String, instructions: String?) -> [String: Any] {
        var result: [String: Any] = [
            "protocolVersion": protocolVersion(requested: requested),
            "capabilities": ["tools": ["listChanged": true]],
            "serverInfo": ["name": serverName, "title": "NexusMail", "version": version],
        ]
        if let instructions { result["instructions"] = instructions }
        return result
    }

    /// `notifications/tools/list_changed`: the tool list is different now (the app started, quit, or changed what it
    /// allows), and the client should ask again.
    public static let toolsChanged = Data(#"{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}"#.utf8)

    public static func reply(id: Any, result: [String: Any]) -> Data? {
        encode(["jsonrpc": "2.0", "id": id, "result": result])
    }

    public static func reply(id: Any, error: (code: Int, message: String)) -> Data? {
        encode(["jsonrpc": "2.0", "id": id, "error": ["code": error.code, "message": error.message]])
    }

    /// One line's worth of JSON: compact, so it holds no newline.
    public static func encode(_ object: [String: Any]) -> Data? {
        try? JSONSerialization.data(withJSONObject: object, options: [.sortedKeys, .withoutEscapingSlashes])
    }
}
