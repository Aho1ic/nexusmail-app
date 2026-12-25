import Foundation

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
}
