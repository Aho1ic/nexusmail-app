import Testing
@testable import NexusCore

@Test func nexuscoreModuleLoads() async throws {
    let _ = NexusCoreModule()
    #expect(NexusCoreModule.name == "NexusCore")
}
