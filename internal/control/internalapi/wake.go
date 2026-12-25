package internalapi

// The personal-mail wake: the official watcher saw new mail in a mailbox a user opted in to watching, and asks
// the control plane to notify that user's devices. The control plane holds the APNs key and the device tokens;
// the watcher holds neither, and sends nothing about the mail — only who and which opaque mailbox.

// WakePath is where the control plane mounts the wake. Declared here because both sides must agree on it.
const WakePath = "/internal/v1/personal-mail/wake"

// WatcherAudience is the audience of the watcher's credentials, distinct from the gateway's, so a gateway
// credential is not accepted for a wake and a watcher credential is accepted for nothing else.
const WatcherAudience = "control-watcher"

// WakeRequest names the account and the opaque mailbox reference the device chose.
type WakeRequest struct {
	UserID     string `json:"user_id"`
	AccountRef string `json:"account_ref"`
	// Reason is WakeArrival (also when empty, as watchers before the field send it) or WakeChanged.
	Reason string `json:"reason,omitempty"`
	// EventID names one new-mail wake (letters, digits and hyphens, at most 64). A retry of the same event is sent
	// only to the devices that have not accepted it yet, so a device that showed the notification is not alerted
	// again. Watchers before the field send none, and each of their calls is a new event. It names nothing about
	// the mail.
	EventID string `json:"event_id,omitempty"`
}

// Why the watcher woke the devices. Like the rest of the request, a reason says nothing about the mail itself.
const (
	// WakeArrival: new mail. The devices are shown a notification, which they fill in themselves.
	WakeArrival = "arrival"
	// WakeChanged: the mailbox changed, but not by unread new mail: a message was read, starred, moved or deleted in
	// another client. The devices are woken quietly to sync, and take back the notifications of mail read since.
	WakeChanged = "changed"
)

// WakeResponse reports what happened to the wake.
type WakeResponse struct {
	// Sent is how many devices APNs accepted the push for, on this call or an earlier call of the same event.
	Sent int `json:"sent"`
	// Pending is how many devices may accept it on a later try of the same event.
	Pending int `json:"pending"`
	// Outcome is WakeAccepted, WakePartial, WakeNoDevices or WakeUndeliverable.
	Outcome string `json:"outcome,omitempty"`
}

// Wake outcomes. "No device" is not "accepted": an account with no registered device was sent nothing.
const (
	// WakeAccepted: every device that can take the push took it.
	WakeAccepted = "accepted"
	// WakePartial: some devices took it and some may on a retry of the same event. Answered 200.
	WakePartial = "partial"
	// WakeNoDevices: the account has no device registered; nothing was sent and nothing will be.
	WakeNoDevices = "no_devices"
	// WakeUndeliverable: every device refused it for good (dead tokens). Nothing to retry.
	WakeUndeliverable = "undeliverable"
)

// WakePushFailedCode is the error code answered (502) when no device took the push and some may on a retry.
const WakePushFailedCode = "push_failed"

// WakeUserGoneCode is the error code answered when the account no longer exists or is not active; the watcher
// then deletes everything it holds for that account.
const WakeUserGoneCode = "user_gone"

// UsersGonePath is where the watcher asks which of the accounts it holds mailboxes for are no longer
// active (deleted, being deleted, or restricted). It asks on a schedule, so a deleted account's sealed
// logins are removed without waiting for that mailbox's next mail. Same audience and scope as the wake.
const UsersGonePath = "/internal/v1/personal-mail/users-gone"

// MaxUsersGoneBatch is how many accounts one request may name.
const MaxUsersGoneBatch = 500

// UsersGoneRequest names the accounts to check.
type UsersGoneRequest struct {
	UserIDs []string `json:"user_ids"`
}

// UsersGoneResponse lists those that are gone. An account the control plane could not read is in
// neither list; the watcher asks again next time.
type UsersGoneResponse struct {
	Gone []string `json:"gone"`
}
