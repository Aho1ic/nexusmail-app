package ports

import (
	"errors"
	"fmt"
)

// The sentinels below are the vocabulary the transport layer uses to turn a
// failure into an HTTP status. A service or provider states the class of its own
// failure by returning one of the constructors underneath; nothing upstream
// inspects error text.
//
// The transport used to classify by substring — an error containing "invalid" or
// "required" became 400, "offline" became 503, and only the 500 branch redacted
// the message. Any internal failure whose text happened to contain one of those
// words was therefore reported verbatim to the client, and any intentional
// 400 whose wording drifted silently became a redacted 500. Both directions were
// invisible in review because the coupling lived in a string.
var (
	ErrNotFound     = errors.New("not found")
	ErrConflict     = errors.New("conflict")
	ErrInvalidInput = errors.New("invalid input")
	ErrUnavailable  = errors.New("unavailable")
	ErrExhausted    = errors.New("exhausted")
	ErrUnauthorized = errors.New("unauthorized")
	ErrGone         = errors.New("gone")
	ErrTooLarge     = errors.New("too large")
)

// ErrDraftIncomplete is a conflict with its own machine code: the draft was imported
// from the provider's Drafts folder without everything its copy there holds
// (attachments, or a body too large to fetch inline), so saving or sending it from
// here would replace or send a version with content missing (2026-12-01 R02). Raise
// it through Conflictf with %w so it is a 409.
var ErrDraftIncomplete = errors.New("draft incomplete")

// ErrActiveMailboxExists is a conflict with its own machine code: the account already holds as
// many receiving mailboxes as it may (§9.1). Raise it through Conflictf with %w so it is a 409.
var ErrActiveMailboxExists = errors.New("active mailbox exists")

// ErrAccountExists is a conflict with its own machine code: the address is already connected with this
// provider. Its credential is replaced on the existing account, so nothing stored for it is lost. Raise it
// through Conflictf with %w so it is a 409.
var ErrAccountExists = errors.New("account exists")

// classified pairs a caller-facing message with the sentinel that decides its
// status. The message is exactly what the constructor was given, so classifying
// an error never changes what the client reads.
type classified struct {
	kind  error
	cause error
}

// Error returns the formatted message, not the sentinel's name.
func (e *classified) Error() string { return e.cause.Error() }

// Is answers for the sentinel this error was classified as. Unwrap keeps the
// original cause reachable, so errors.Is against a lower-level sentinel (a
// driver's or the provider library's) still works through a classification.
func (e *classified) Is(target error) bool { return target == e.kind }
func (e *classified) Unwrap() error        { return e.cause }

// classify renders the message with fmt.Errorf, so %w behaves as usual and the
// wrapped cause stays in the chain.
func classify(kind error, format string, args ...any) error {
	return &classified{kind: kind, cause: fmt.Errorf(format, args...)}
}

// Invalidf marks a failure caused by the caller's input: 400.
func Invalidf(format string, args ...any) error { return classify(ErrInvalidInput, format, args...) }

// Conflictf marks a failure caused by the resource's current state, including a
// lost optimistic-lock race: 409.
func Conflictf(format string, args ...any) error { return classify(ErrConflict, format, args...) }

// NotFoundf marks a resource that does not exist: 404.
func NotFoundf(format string, args ...any) error { return classify(ErrNotFound, format, args...) }

// Unavailablef marks a dependency that is temporarily unusable — an offline
// account, a mailbox the provider will not create: 503.
func Unavailablef(format string, args ...any) error { return classify(ErrUnavailable, format, args...) }

// Exhaustedf marks a spent quota or grant balance: a daily free limit reached or
// no remaining manual-grant units. The transport maps it to 429.
func Exhaustedf(format string, args ...any) error { return classify(ErrExhausted, format, args...) }

// TooLargef marks a payload over a size bound that retrying cannot change — a message
// larger than the recipient mailbox accepts: 413. It is distinct from ErrInvalidInput
// because a sender treats the two differently: a 413 is a final answer about this
// message's size, and it must not be mistaken for a malformed request worth fixing.
func TooLargef(format string, args ...any) error { return classify(ErrTooLarge, format, args...) }

// Unauthorizedf marks a request whose caller identity or request signature could
// not be established: 401. It is distinct from ErrForbidden-shaped denials, where
// the caller is known but not permitted, and distinct from ErrInvalidInput, since
// a malformed signature is an authentication failure rather than bad syntax.
func Unauthorizedf(format string, args ...any) error {
	return classify(ErrUnauthorized, format, args...)
}

// Gonef marks a resource that existed but is past its deadline — an expired mailbox
// or a closed read window. The transport maps it to 410 so the client clears its
// cache, rather than to 404, which would be indistinguishable from a resource that
// never existed and invites a retry with different credentials.
func Gonef(format string, args ...any) error { return classify(ErrGone, format, args...) }
