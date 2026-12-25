//go:build !race

package mail

import "time"

// tooSlow is what a hostile message may take at most to parse or clean.
const tooSlow = time.Second
