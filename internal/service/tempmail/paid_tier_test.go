package tempmail

import (
	"testing"
)

// TestPaidTierFitsTheDocumentedCapacityCeiling pins the arithmetic DEC-32 was chosen against.
//
// §9.1 documents a 2 GiB active-content ceiling and a 50-receiving-mailbox bound, and the paid
// tier reserves four times the free tier's budget. Those two facts constrain each other: if a
// per-mailbox reservation grows past 2 GiB / 50, then the documented bound can no longer be
// honoured, and either the global ceiling or the concurrent-mailbox allowance has to change —
// which is a commercial decision, not a tuning one. This test makes that constraint explicit so
// a future "let us just raise the paid reservation" change fails here instead of silently
// making the documented ceilings unreachable.
func TestPaidTierFitsTheDocumentedCapacityCeiling(t *testing.T) {
	const (
		documentedActiveBytes = int64(2) << 30
		documentedConcurrent  = int64(50)
	)
	perMailboxCeiling := documentedActiveBytes / documentedConcurrent

	if PaidTierV1.ReservedBytes > perMailboxCeiling {
		t.Fatalf("paid reservation %d exceeds the per-mailbox ceiling %d implied by 2 GiB / 50 mailboxes; "+
			"the documented global bounds cannot be honoured with this reservation",
			PaidTierV1.ReservedBytes, perMailboxCeiling)
	}
	if PaidTierV1.ReservedBytes <= OfficialFreeReservedBytes {
		t.Errorf("paid reservation %d is not larger than the free reservation %d, so DEC-27's widening is not expressed",
			PaidTierV1.ReservedBytes, OfficialFreeReservedBytes)
	}
	// The approved figure, asserted exactly. It is worth being precise about what the ratio is:
	// the *per-message* ceiling is 4x free (8 MiB against 2 MiB), but the reservation is 2x free
	// (32 MiB against 16 MiB). A 4x reservation would be 64 MiB, which is above the 40.96 MiB
	// per-mailbox ceiling above — so reading "4x" as applying to the reservation would silently
	// make the documented 50-mailbox bound unreachable. The ceiling check above is what makes that
	// distinction enforced rather than merely documented.
	if want := OfficialFreeReservedBytes * 2; PaidTierV1.ReservedBytes != want {
		t.Errorf("paid reservation = %d, want %d (DEC-32's approved 32 MiB)", PaidTierV1.ReservedBytes, want)
	}
}

// TestPaidTierKeepsTheApprovedLifecycle guards the fields DEC-24/DEC-29 fixed.
//
// The paid tier buys *more creations*, not a longer life or a higher concurrency: DEC-24 says
// "只增加次数,不提供更长时效或多箱并发". A change to any of these would be granting an
// unapproved benefit, which is the same class of mistake as the extend bug this task fixed.
func TestPaidTierKeepsTheApprovedLifecycle(t *testing.T) {
	if PaidTierV1.AcceptWindowMs != freeLifetimeMs {
		t.Errorf("paid accept window = %d, want the free %d (DEC-24 keeps 30 minutes)", PaidTierV1.AcceptWindowMs, freeLifetimeMs)
	}
	if PaidTierV1.MessagesPerMailbox != freeMaxMessages {
		t.Errorf("paid messages per mailbox = %d, want the free %d", PaidTierV1.MessagesPerMailbox, freeMaxMessages)
	}
	if PaidTierV1.ConcurrentMailboxes != 1 {
		t.Errorf("paid concurrent mailboxes = %d, want 1 (DEC-24: no more concurrent mailboxes)", PaidTierV1.ConcurrentMailboxes)
	}
	if PaidTierV1.AllowExtension {
		t.Error("paid tier permits extension, which DEC-24 explicitly excludes")
	}
	if PaidTierV1.DailyCredits != 10 {
		t.Errorf("paid daily credits = %d, want 10 (DEC-24)", PaidTierV1.DailyCredits)
	}
	// The byte ceilings are the reason DEC-27 approved a paid tier at all, and they were the part that
	// was unimplemented: the tier promised more bytes while a global parser constant capped every
	// recipient identically. Asserting them here means a change to the constants cannot quietly
	// collapse the paid tier back onto the free one.
	if PaidTierV1.MaxMessageBytes != 4*DefaultMaxMessageBytes {
		t.Errorf("paid max message = %d, want 4x the free %d (DEC-32)", PaidTierV1.MaxMessageBytes, DefaultMaxMessageBytes)
	}
	if PaidTierV1.MaxAttachmentBytes != 4*DefaultMaxAttachmentBytes {
		t.Errorf("paid max attachment = %d, want 4x the free %d (DEC-32)", PaidTierV1.MaxAttachmentBytes, DefaultMaxAttachmentBytes)
	}
	// A part ceiling above the message ceiling would be unreachable, and one equal to it would let a
	// single attachment consume the whole message budget.
	if PaidTierV1.MaxAttachmentBytes >= PaidTierV1.MaxMessageBytes {
		t.Errorf("paid attachment ceiling %d is not below its message ceiling %d",
			PaidTierV1.MaxAttachmentBytes, PaidTierV1.MaxMessageBytes)
	}
}
