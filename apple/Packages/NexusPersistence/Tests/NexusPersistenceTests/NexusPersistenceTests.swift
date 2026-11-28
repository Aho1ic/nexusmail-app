import Testing
@testable import NexusPersistence

@Test func nexuspersistenceModuleLoads() async throws {
    let _ = NexusPersistenceModule()
    #expect(NexusPersistenceModule.name == "NexusPersistence")
}
