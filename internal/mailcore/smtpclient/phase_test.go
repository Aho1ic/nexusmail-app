package smtpclient

import (
	"testing"
	"time"
)

func TestPhaseDeadlineCannotBeClearedOrExtendedByProtocolLibrary(t *testing.T) {
	underlying := &recordingConn{}
	bound := time.Now().Add(time.Second)
	conn := &phaseConn{Conn: underlying, deadline: bound}
	for _, requested := range []time.Time{time.Time{}, time.Now().Add(5 * time.Minute)} {
		if err := conn.SetDeadline(requested); err != nil {
			t.Fatal(err)
		}
		if got := underlying.deadlines[len(underlying.deadlines)-1]; !got.Equal(bound) {
			t.Fatal("protocol library replaced phase deadline")
		}
	}
	earlier := time.Now().Add(100 * time.Millisecond)
	if err := conn.SetDeadline(earlier); err != nil {
		t.Fatal(err)
	}
	if got := underlying.deadlines[len(underlying.deadlines)-1]; !got.Equal(earlier) {
		t.Fatal("shorter library deadline was extended")
	}
}
