//go:build race

package mail

import "time"

// tooSlow under the race detector, which makes this code ten times as slow and more on a shared runner. What it is there to
// catch takes minutes.
const tooSlow = 30 * time.Second
