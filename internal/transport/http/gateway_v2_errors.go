package http

import (
	"errors"
	"time"
)

// errNoAuthenticatedRequest is the sentinel the embedded principal source returns when
// a gateway v2 route is reached without authentication. The v2 middleware turns any
// error into 401, so the detail stays server-side.
var errNoAuthenticatedRequest = errors.New("no authenticated request")

// nowUnixMilli is the clock the gateway v2 principal snapshot is built at. Kept as a
// named function so a test can reason about which clock a response reflects.
func nowUnixMilli() int64 { return time.Now().UnixMilli() }
