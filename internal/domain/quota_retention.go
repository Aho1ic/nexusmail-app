package domain

import "time"

// QuotaRecordRetentionMs is how long a day's usage counters are kept: §16.4's 90 days for minimal quota
// records, and the period the privacy policy states. Only the current UTC day decides whether a create is
// allowed, and a re-registration is held to the day's allowance by Control's tombstone rather than by these
// rows, so older days are plain accounting with an owner id on them.
const QuotaRecordRetentionMs int64 = 90 * 24 * 60 * 60 * 1000

// QuotaRetentionCutoffDay is the oldest UTC day whose usage counters are still kept at nowMs; every earlier
// day is deleted by the purge sweep. Days are "2006-01-02" strings, so they compare in date order.
func QuotaRetentionCutoffDay(nowMs int64) string {
	return time.UnixMilli(nowMs - QuotaRecordRetentionMs).UTC().Format("2006-01-02")
}
