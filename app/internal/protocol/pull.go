package protocol

import "encoding/json"

// # Pull transport
//
// The collector does not have to run all the time. Agents spool every sample
// to their own disk, and the collector fetches the backlog whenever it does
// run, by executing the agent over SSH:
//
//	ssh <host> j-mon-agent export [--follow]
//
// Pull rather than push because the collector is the end that comes and
// goes: typically a laptop, behind NAT, which a VPS cannot reach but which
// can always reach the VPS. SSH because it is already there — the operator's
// existing login is the authentication, no port is opened on either end,
// and the agent needs no network code at all.
//
// Each data frame carries an OTLP metrics request in OTLP/JSON, the same
// thing a POST to MetricsPath does, and goes through the same decoding,
// validation and storage.
//
// # The stream
//
// The agent writes one JSON PullFrame per line to stdout. The collector
// writes lines of the form
//
//	ack <cursor>
//
// to the agent's stdin once everything up to that cursor is stored, and the
// agent deletes the spooled samples the ack covers. Nothing is deleted on
// read, so a transfer cut off midway is simply sent again next time; the
// (host, timestamp) idempotency rule turns the repeats into duplicates.
//
// After the backlog the agent sends a frame with CaughtUp set. A one-shot
// pull acks and closes stdin there, which ends the session. A follow keeps
// reading frames as the agent samples, acking as it goes, until it closes
// stdin itself.

// PullFrame is one line of `j-mon-agent export` output.
type PullFrame struct {
	// Metrics is present on data frames: an OTLP ExportMetricsServiceRequest
	// in OTLP/JSON, for ParseRequest.
	Metrics json.RawMessage `json:"metrics,omitempty"`

	// Cursor is the agent's spool position for the newest sample in
	// Metrics: the value to ack once it is stored. It is a sequence
	// number, not a timestamp, so a clock stepped backwards cannot make an
	// ack cover samples the collector never received.
	Cursor uint64 `json:"cursor,omitempty"`

	// CaughtUp marks the end of the backlog.
	CaughtUp bool `json:"caught_up,omitempty"`
}
