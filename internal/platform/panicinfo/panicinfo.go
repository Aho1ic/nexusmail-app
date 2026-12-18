// Package panicinfo describes a recovered panic for a log line without its
// value. A panic value is whatever the code at hand had: a message body, an
// address, a token. Logs never carry those (AGENTS.md), so a recovery logs the
// value's kind and the stack, which names the function and line.
package panicinfo

import (
	"fmt"
	"runtime"
)

// Kind is the recovered value's Go type, or, for a runtime error (nil map,
// index out of range, nil dereference), the runtime's own fixed message, which
// carries no data the program held.
func Kind(recovered any) string {
	if err, ok := recovered.(runtime.Error); ok {
		return err.Error()
	}
	return fmt.Sprintf("%T", recovered)
}
