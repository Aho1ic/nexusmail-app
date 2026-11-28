import Testing
@testable import NexusSync

@Test func nexussyncModuleLoads() async throws {
    let _ = NexusSyncModule()
    #expect(NexusSyncModule.name == "NexusSync")
}
