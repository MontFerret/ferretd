// Package debugwire defines shared client and server limits for debug RPCs.
package debugwire

import "time"

// Limits apply only to the debugger control stream.
const (
	RequestBytes  = 4 << 20
	ResponseBytes = 8 << 20
	SourceBytes   = 4 << 20
	Operations    = 8
	Events        = 8
	SettleTimeout = 5 * time.Second
)
