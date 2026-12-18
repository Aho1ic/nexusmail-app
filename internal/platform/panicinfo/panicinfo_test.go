package panicinfo

import (
	"strings"
	"testing"
)

func TestKindNamesTheValueNotItsText(t *testing.T) {
	if got := Kind("body: secret-marker"); got != "string" || strings.Contains(got, "secret-marker") {
		t.Fatalf("a string panic is described as %q", got)
	}
	if got := Kind(struct{ Body string }{"secret-marker"}); strings.Contains(got, "secret-marker") {
		t.Fatalf("a struct panic is described as %q", got)
	}
	var runtimeErr any
	func() {
		defer func() { runtimeErr = recover() }()
		var m map[string]int
		m["x"] = 1
	}()
	if got := Kind(runtimeErr); !strings.Contains(got, "nil map") {
		t.Fatalf("a runtime error is described as %q", got)
	}
}
