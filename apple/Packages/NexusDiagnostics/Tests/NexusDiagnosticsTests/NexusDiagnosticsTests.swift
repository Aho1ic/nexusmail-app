import Testing
@testable import NexusDiagnostics

@Test func nexusdiagnosticsModuleLoads() async throws {
    let _ = NexusDiagnosticsModule()
    #expect(NexusDiagnosticsModule.name == "NexusDiagnostics")
}
