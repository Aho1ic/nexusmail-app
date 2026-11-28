import Testing
@testable import NexusMailEngine

@Test func nexusmailengineModuleLoads() async throws {
    let _ = NexusMailEngineModule()
    #expect(NexusMailEngineModule.name == "NexusMailEngine")
}
