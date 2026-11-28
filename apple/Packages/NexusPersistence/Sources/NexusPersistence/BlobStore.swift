import Foundation
import CryptoKit
import NexusCore

public enum BlobDurability: String, Sendable, Codable {
    /// Never evicted by LRU; used for drafts, unsent attachments, and unknown dispatch results.
    case durable
    /// May be evicted when cache size limits are reached.
    case lruCache
}

public struct BlobMetadata: Sendable, Hashable {
    public let key: String
    public let sha256Hex: String
    public let sizeBytes: Int64
    public let durability: BlobDurability
    public let lastAccessedMs: Int64
}

public final class BlobStore: @unchecked Sendable {
    private let rootURL: URL
    private let durableURL: URL
    private let cacheURL: URL
    private let fileManager = FileManager.default
    private let lock = NSLock()
    public let maxCacheBytes: Int64

    public init(rootDirectory: URL, maxCacheBytes: Int64 = 100 * 1024 * 1024) throws {
        self.rootURL = rootDirectory
        self.durableURL = rootDirectory.appendingPathComponent("durable", isDirectory: true)
        self.cacheURL = rootDirectory.appendingPathComponent("cache", isDirectory: true)
        self.maxCacheBytes = maxCacheBytes

        try fileManager.createDirectory(at: durableURL, withIntermediateDirectories: true)
        try fileManager.createDirectory(at: cacheURL, withIntermediateDirectories: true)
    }

    public func store(data: Data, key: String, durability: BlobDurability) throws -> String {
        lock.lock()
        defer { lock.unlock() }

        let hash = SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
        let targetDir = durability == .durable ? durableURL : cacheURL
        let fileURL = targetDir.appendingPathComponent(key)

        try data.write(to: fileURL, options: .atomic)
        return hash
    }

    public func retrieve(key: String, durability: BlobDurability) -> Data? {
        lock.lock()
        defer { lock.unlock() }

        let targetDir = durability == .durable ? durableURL : cacheURL
        let fileURL = targetDir.appendingPathComponent(key)

        guard fileManager.fileExists(atPath: fileURL.path) else { return nil }

        // Touch access time for LRU tracking
        if durability == .lruCache {
            try? fileManager.setAttributes([.modificationDate: Date()], ofItemAtPath: fileURL.path)
        }

        return try? Data(contentsOf: fileURL)
    }

    /// Evicts items from LRU cache only until total cache size is under targetBytes.
    /// Invariant: Durable items are NEVER inspected or evicted.
    @discardableResult
    public func evictCacheToTarget(targetBytes: Int64) throws -> Int64 {
        lock.lock()
        defer { lock.unlock() }

        let resourceKeys: [URLResourceKey] = [.fileSizeKey, .contentModificationDateKey]
        guard let enumerator = fileManager.enumerator(
            at: cacheURL,
            includingPropertiesForKeys: resourceKeys,
            options: [.skipsHiddenFiles, .skipsSubdirectoryDescendants]
        ) else {
            return 0
        }

        var files: [(url: URL, size: Int64, date: Date)] = []
        var totalBytes: Int64 = 0

        for case let url as URL in enumerator {
            guard let values = try? url.resourceValues(forKeys: Set(resourceKeys)),
                  let size = values.fileSize,
                  let date = values.contentModificationDate else {
                continue
            }
            files.append((url: url, size: Int64(size), date: date))
            totalBytes += Int64(size)
        }

        guard totalBytes > targetBytes else { return 0 }

        // Sort oldest access first
        files.sort { $0.date < $1.date }

        var freedBytes: Int64 = 0
        for file in files {
            if totalBytes - freedBytes <= targetBytes {
                break
            }
            do {
                try fileManager.removeItem(at: file.url)
                freedBytes += file.size
            } catch {
                // Ignore single file deletion failures during eviction
            }
        }
        return freedBytes
    }

    public func delete(key: String, durability: BlobDurability) throws {
        lock.lock()
        defer { lock.unlock() }

        let targetDir = durability == .durable ? durableURL : cacheURL
        let fileURL = targetDir.appendingPathComponent(key)
        if fileManager.fileExists(atPath: fileURL.path) {
            try fileManager.removeItem(at: fileURL)
        }
    }
}
