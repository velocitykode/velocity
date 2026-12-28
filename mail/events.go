package mail

import (
	"time"

	"go.vel.build/velocity/internal/probe"
)

// Sending is the before event of a Send that passed its checks. A
// listener's error stops it and comes back from Send, so a staging app can
// refuse every domain but its own.
type Sending struct {
	// Domains are the recipients' domains, lower case, sorted, each once.
	Domains []string
	// Recipients counts To, Cc and Bcc.
	Recipients int
	// Bytes is the built message's size.
	Bytes int
}

// Sent is the after event of a send the store took.
type Sent struct {
	// Driver names the store's driver.
	Driver string
	// Recipients counts To, Cc and Bcc.
	Recipients int
	// Bytes is the message's size.
	Bytes int
	// Duration is how long the send took.
	Duration time.Duration
}

// Failed is the after event of a send that failed after its checks.
type Failed struct {
	// Driver names the store's driver.
	Driver string
	// Stage is where it failed: connect, tls, auth, mail, rcpt or data, or
	// send for a store that does not say.
	Stage string
	// Code is the SMTP reply code; 0 when there was none.
	Code int
	// Kind is how it failed: error, timeout or canceled, never the message.
	Kind string
	// Duration is how long the send took.
	Duration time.Duration
}

// The mail event points.
var (
	sending = probe.NewBefore[Sending]()
	sent    = probe.NewAfter[Sent](nil)
	failed  = probe.NewAfter[Failed](nil)
)
