/// The change count of this process's latest sensitive pasteboard write: a verification code put there by the copy
/// buttons, a notification or a widget.
///
/// macOS has no expiry for a pasteboard item, so a code is cleared by a timer in the app; quitting the app before it
/// fires used to leave the code behind (2026-12-01 R27). Each sensitive writer records its change count here, and the
/// Mac app clears the pasteboard as it quits if the count is still the same, which means nothing was copied since and
/// the item is still the code. A force-quit or a crash still skips this; the item is concealed and transient, so
/// clipboard managers that honour those marks do not keep it.
@MainActor
public enum SensitivePasteboardMark {
    public private(set) static var changeCount: Int?

    public static func wrote(changeCount count: Int) { changeCount = count }

    /// Whether the pasteboard, now at `current`, still holds the latest sensitive write.
    public static func isStillOurs(current: Int) -> Bool { changeCount == current }

    public static func forget() { changeCount = nil }
}
