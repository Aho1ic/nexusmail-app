import Foundation
import Testing
@testable import NexusCore

@Suite("MCP bridge between the helper and the app")
struct LocalMCPBridgeTests {
    private func object(_ data: Data?) throws -> [String: Any] {
        let data = try #require(data)
        return try #require(try JSONSerialization.jsonObject(with: data) as? [String: Any])
    }

    private func line(_ method: String, id: Int? = 1, params: [String: Any] = [:]) -> Data {
        var message: [String: Any] = ["jsonrpc": "2.0", "method": method, "params": params]
        if let id { message["id"] = id }
        return try! JSONSerialization.data(withJSONObject: message)
    }

    @Test("the client's revision is kept when known, the newest otherwise")
    func revisions() {
        #expect(LocalMCPBridge.protocolVersion(requested: "2024-11-05") == "2024-11-05")
        #expect(LocalMCPBridge.protocolVersion(requested: "2099-01-01") == LocalMCPBridge.protocolVersions[0])
        #expect(LocalMCPBridge.protocolVersion(requested: nil) == LocalMCPBridge.protocolVersions[0])
    }

    @Test("without the app, the helper says hello and lists the tools the app last offered")
    func helloAndTools() throws {
        let tool = try JSONSerialization.data(withJSONObject: ["name": "read_message", "inputSchema": ["type": "object"]])
        let state = LocalMCPBridge.State(enabled: true, tools: [tool])
        let hello = try object(LocalMCPBridge.fallbackReply(
            to: line("initialize", params: ["protocolVersion": "2025-06-18"]), state: state, version: "1.2"
        ))
        #expect(hello["id"] as? Int == 1)
        let result = try #require(hello["result"] as? [String: Any])
        #expect(result["protocolVersion"] as? String == "2025-06-18")
        #expect((result["serverInfo"] as? [String: Any])?["name"] as? String == "nexusmail")
        #expect((result["serverInfo"] as? [String: Any])?["version"] as? String == "1.2")

        let list = try object(LocalMCPBridge.fallbackReply(to: line("tools/list", id: 2), state: state, version: "1"))
        let tools = try #require((list["result"] as? [String: Any])?["tools"] as? [[String: Any]])
        #expect(tools.map { $0["name"] as? String } == ["read_message"])
    }

    @Test("every call says why it cannot run: not running, or switched off")
    func callsSayWhy() throws {
        let running = try object(LocalMCPBridge.fallbackReply(
            to: line("tools/call", params: ["name": "read_message"]), state: .init(enabled: true, tools: []), version: "1"
        ))
        let result = try #require(running["result"] as? [String: Any])
        #expect(result["isError"] as? Bool == true)
        #expect(((result["content"] as? [[String: Any]])?.first?["text"] as? String) == LocalMCPBridge.notRunning)

        // A missing state file reads as off, and off lists no tools.
        let off = try object(LocalMCPBridge.fallbackReply(to: line("tools/call", params: ["name": "x"]), state: nil, version: "1"))
        #expect((((off["result"] as? [String: Any])?["content"] as? [[String: Any]])?.first?["text"] as? String) == LocalMCPBridge.switchedOff)
        let list = try object(LocalMCPBridge.fallbackReply(
            to: line("tools/list"), state: .init(enabled: false, tools: [Data("{\"name\":\"a\"}".utf8)]), version: "1"
        ))
        #expect(((list["result"] as? [String: Any])?["tools"] as? [Any])?.isEmpty == true)
    }

    @Test("a request the app left when it closed the connection: the app quit, or its switch was turned off")
    func leftUnanswered() throws {
        func text(_ state: LocalMCPBridge.State?) throws -> String? {
            let reply = try object(LocalMCPBridge.unansweredReply(id: "a", method: "tools/call", state: state))
            #expect(reply["id"] as? String == "a")
            let result = try #require(reply["result"] as? [String: Any])
            #expect(result["isError"] as? Bool == true)
            return (result["content"] as? [[String: Any]])?.first?["text"] as? String
        }
        #expect(try text(.init(enabled: true, tools: [])) == LocalMCPBridge.notRunning)
        #expect(try text(.init(enabled: false, tools: [])) == LocalMCPBridge.switchedOff)
        let list = try object(LocalMCPBridge.unansweredReply(id: 2, method: "tools/list", state: .init(enabled: false, tools: [])))
        #expect((list["error"] as? [String: Any])?["message"] as? String == LocalMCPBridge.switchedOff)
    }

    @Test("a request's id is one key in the request, its answer and its cancelling; 1 and \"1\" are two")
    func keys() throws {
        let sent = try object(line("tools/call", id: 1))
        let cancelled = try object(Data(#"{"params":{"requestId":1}}"#.utf8))
        let requestID = try #require((cancelled["params"] as? [String: Any])?["requestId"])
        #expect(LocalMCPBridge.key(try #require(sent["id"])) == LocalMCPBridge.key(requestID))
        #expect(LocalMCPBridge.key(1) != LocalMCPBridge.key("1"))
    }

    @Test("notifications get no answer; unknown methods and broken lines get errors")
    func errors() throws {
        #expect(LocalMCPBridge.fallbackReply(to: line("notifications/initialized", id: nil), state: nil, version: "1") == nil)
        let unknown = try object(LocalMCPBridge.fallbackReply(to: line("resources/list"), state: nil, version: "1"))
        #expect((unknown["error"] as? [String: Any])?["code"] as? Int == -32601)
        let broken = try object(LocalMCPBridge.fallbackReply(to: Data("{not json".utf8), state: nil, version: "1"))
        #expect((broken["error"] as? [String: Any])?["code"] as? Int == -32700)
        #expect(broken["id"] is NSNull)
    }

    @Test("the state file reads back as written")
    func stateRoundTrip() throws {
        let tool = try JSONSerialization.data(withJSONObject: ["name": "list_mailboxes"], options: [.sortedKeys])
        let state = LocalMCPBridge.State(enabled: true, tools: [tool])
        #expect(LocalMCPBridge.State(state.encoded()) == state)
        #expect(LocalMCPBridge.State(Data("[]".utf8)) == nil)
    }

    @Test("lines split on newlines; the unfinished end waits; an endless line is refused")
    func lines() {
        var buffer = Data("{\"a\":1}\r\n\n{\"b\":2}\n{\"c\"".utf8)
        let lines = LocalMCPBridge.takeLines(from: &buffer)
        #expect(lines?.map { String(decoding: $0, as: UTF8.self) } == ["{\"a\":1}", "{\"b\":2}"])
        #expect(String(decoding: buffer, as: UTF8.self) == "{\"c\"")

        var endless = Data(repeating: 0x41, count: LocalMCPBridge.maximumLineBytes + 1)
        #expect(LocalMCPBridge.takeLines(from: &endless) == nil)
    }

    @Test("a socket path too long for sockaddr_un is refused")
    func socketPath() {
        let short = URL(fileURLWithPath: "/tmp/group")
        #expect(LocalMCPBridge.socketPath(in: short) == "/tmp/group/mcp.sock")
        let long = URL(fileURLWithPath: "/tmp/" + String(repeating: "x", count: 120))
        #expect(LocalMCPBridge.socketPath(in: long) == nil)
        #expect(LocalMCPBridge.withAddress(String(repeating: "y", count: 200)) { _, _ in 0 } == nil)
    }
}
