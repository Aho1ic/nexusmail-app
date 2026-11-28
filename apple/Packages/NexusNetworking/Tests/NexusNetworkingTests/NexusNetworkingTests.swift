import Testing
@testable import NexusNetworking

@Test func nexusnetworkingModuleLoads() async throws {
    let _ = NexusNetworkingModule()
    #expect(NexusNetworkingModule.name == "NexusNetworking")
}
