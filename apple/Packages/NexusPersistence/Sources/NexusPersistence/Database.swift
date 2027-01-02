import Foundation
import SQLite3
import NexusCore

public final class SQLiteDatabase: @unchecked Sendable {
    private var db: OpaquePointer?
    /// Recursive, and held for a whole transaction: another thread's statement waits until COMMIT instead of landing
    /// inside someone else's transaction, while the statements of the transaction itself (same thread) pass.
    private let lock = NSRecursiveLock()
    public let path: String

    public init(path: String = ":memory:") throws {
        self.path = path
        var handle: OpaquePointer?
        let flags = SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE | SQLITE_OPEN_FULLMUTEX
        if sqlite3_open_v2(path, &handle, flags, nil) != SQLITE_OK {
            let msg = handle != nil ? String(cString: sqlite3_errmsg(handle)) : "Unknown error"
            sqlite3_close(handle)
            throw PlatformError(code: .unknown, message: "Failed to open database at \(path): \(msg)")
        }
        self.db = handle

        // Apply standard robust SQLite pragmas
        // Several connections open the same file (sync, actions, the list). Without a busy timeout a writer that
        // meets another's write lock fails at once with "database is locked" (an iCloud sync on 2026-11-19); with
        // it, the writer waits up to this long for the other transaction to commit.
        try execute(sql: "PRAGMA busy_timeout = 5000;")
        try execute(sql: "PRAGMA foreign_keys = ON;")
        if path != ":memory:" {
            try execute(sql: "PRAGMA journal_mode = WAL;")
            try execute(sql: "PRAGMA synchronous = NORMAL;")
        }
    }

    deinit {
        close()
    }

    public func close() {
        lock.lock()
        defer { lock.unlock() }
        if let handle = db {
            sqlite3_close_v2(handle)
            db = nil
        }
    }

    /// Ends the statement at work here, which then fails or gives what it has. From any thread, and so without the lock that
    /// statement holds: whoever calls it still uses the connection, which closes with its last user.
    public func interrupt() {
        if let handle = db { sqlite3_interrupt(handle) }
    }

    public func execute(sql: String) throws {
        lock.lock()
        defer { lock.unlock() }
        guard let handle = db else {
            throw PlatformError(code: .unknown, message: "Database is closed")
        }

        var err: UnsafeMutablePointer<CChar>?
        if sqlite3_exec(handle, sql, nil, nil, &err) != SQLITE_OK {
            let msg = err != nil ? String(cString: err!) : "Unknown error"
            sqlite3_free(err)
            throw PlatformError(code: .unknown, message: "SQL execution error: \(msg) in: \(sql)")
        }
    }

    /// `immediate`: takes the right to write at once, in every file this connection has open. Without it only the file that is
    /// written is taken, with the first write.
    public func transaction<T>(immediate: Bool = true, _ block: () throws -> T) throws -> T {
        lock.lock()
        defer { lock.unlock() }
        try execute(sql: immediate ? "BEGIN IMMEDIATE TRANSACTION;" : "BEGIN;")
        do {
            let result = try block()
            try execute(sql: "COMMIT;")
            return result
        } catch {
            try? execute(sql: "ROLLBACK;")
            throw error
        }
    }

    public func executeStatement(sql: String, bindings: [Any] = []) throws {
        lock.lock()
        defer { lock.unlock() }
        guard let handle = db else {
            throw PlatformError(code: .unknown, message: "Database is closed")
        }

        var stmt: OpaquePointer?
        if sqlite3_prepare_v2(handle, sql, -1, &stmt, nil) != SQLITE_OK {
            let msg = String(cString: sqlite3_errmsg(handle))
            throw PlatformError(code: .unknown, message: "Prepare failed: \(msg) in \(sql)")
        }
        defer { sqlite3_finalize(stmt) }

        for (index, val) in bindings.enumerated() {
            let idx = Int32(index + 1)
            if let str = val as? String {
                sqlite3_bind_text(stmt, idx, (str as NSString).utf8String, -1, nil)
            } else if let num = val as? Int64 {
                sqlite3_bind_int64(stmt, idx, num)
            } else if let num = val as? Int {
                sqlite3_bind_int64(stmt, idx, Int64(num))
            } else if let b = val as? Bool {
                sqlite3_bind_int(stmt, idx, b ? 1 : 0)
            } else if let data = val as? Data {
                _ = data.withUnsafeBytes { ptr in
                    sqlite3_bind_blob(stmt, idx, ptr.baseAddress, Int32(data.count), nil)
                }
            } else {
                sqlite3_bind_null(stmt, idx)
            }
        }

        if sqlite3_step(stmt) != SQLITE_DONE {
            let msg = String(cString: sqlite3_errmsg(handle))
            throw PlatformError(code: .unknown, message: "Step failed: \(msg)")
        }
    }

    /// `complete`: throws when the statement stops on an error before its last row. The rows read until then otherwise
    /// come back as if they were all there is.
    public func query(sql: String, bindings: [Any] = [], complete: Bool = false) throws -> [[String: Any]] {
        lock.lock()
        defer { lock.unlock() }
        guard let handle = db else {
            throw PlatformError(code: .unknown, message: "Database is closed")
        }

        var stmt: OpaquePointer?
        if sqlite3_prepare_v2(handle, sql, -1, &stmt, nil) != SQLITE_OK {
            let msg = String(cString: sqlite3_errmsg(handle))
            throw PlatformError(code: .unknown, message: "Prepare failed: \(msg) in \(sql)")
        }
        defer { sqlite3_finalize(stmt) }

        for (index, val) in bindings.enumerated() {
            let idx = Int32(index + 1)
            if let str = val as? String {
                sqlite3_bind_text(stmt, idx, (str as NSString).utf8String, -1, nil)
            } else if let num = val as? Int64 {
                sqlite3_bind_int64(stmt, idx, num)
            } else if let num = val as? Int {
                sqlite3_bind_int64(stmt, idx, Int64(num))
            } else if let b = val as? Bool {
                sqlite3_bind_int(stmt, idx, b ? 1 : 0)
            }
        }

        var rows: [[String: Any]] = []
        let colCount = sqlite3_column_count(stmt)
        // Once for the statement: a read of thousands of rows spent more on the names than on the values.
        let names = (0..<colCount).map { String(cString: sqlite3_column_name(stmt, $0)) }

        var status = sqlite3_step(stmt)
        while status == SQLITE_ROW {
            var row: [String: Any] = [:]
            for col in 0..<colCount {
                let name = names[Int(col)]
                let type = sqlite3_column_type(stmt, col)
                switch type {
                case SQLITE_INTEGER:
                    row[name] = sqlite3_column_int64(stmt, col)
                case SQLITE_FLOAT:
                    row[name] = sqlite3_column_double(stmt, col)
                case SQLITE_TEXT:
                    if let text = sqlite3_column_text(stmt, col) {
                        row[name] = String(cString: text)
                    }
                case SQLITE_BLOB:
                    if let bytes = sqlite3_column_blob(stmt, col) {
                        let size = sqlite3_column_bytes(stmt, col)
                        row[name] = Data(bytes: bytes, count: Int(size))
                    }
                case SQLITE_NULL:
                    break
                default:
                    break
                }
            }
            rows.append(row)
            status = sqlite3_step(stmt)
        }
        if complete, status != SQLITE_DONE {
            throw PlatformError(code: .unknown, message: "Query stopped early: \(String(cString: sqlite3_errmsg(handle)))")
        }
        return rows
    }
}
