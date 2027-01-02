import Foundation
import MailCore
import NexusCore

/// Writing a message's original to a file, for the sessions that hold it in memory (Graph, POP3); the IMAP bridge
/// writes its own. Written whole to a temporary file beside the destination and moved over it, readable by this user
/// only, so an interrupted export never leaves half a message under the real name.
public enum MailRawFile {
    public static func write(_ raw: Data, to destination: URL) throws {
        let directory = destination.deletingLastPathComponent()
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let temporary = directory.appendingPathComponent(".part-\(UUID().uuidString)", isDirectory: false)
        defer { try? FileManager.default.removeItem(at: temporary) }
        try raw.write(to: temporary, options: .atomic)
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: temporary.path)
        if FileManager.default.fileExists(atPath: destination.path) { try FileManager.default.removeItem(at: destination) }
        try FileManager.default.moveItem(at: temporary, to: destination)
    }

    /// Takes one attachment out of an original written by `saveRawMessage`, at the index the message lists it under.
    public static func saveAttachment(at index: Int, of original: URL, to destination: URL) async throws {
        guard index >= 0, original.isFileURL, destination.isFileURL else {
            throw PlatformError(code: .invalidRequest, message: "Invalid attachment request")
        }
        try await Task.detached(priority: .userInitiated) {
            let raw = try Data(contentsOf: original, options: .mappedIfSafe)
            var error: NSError?
            _ = MobilebridgeSaveAttachmentFromMIME(raw, Int64(index), destination.standardizedFileURL.path, &error)
            if let error { throw GoMailEngine.map(error) }
        }.value
    }
}
