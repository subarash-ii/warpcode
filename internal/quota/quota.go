// Package quota defines quota-exhaustion signals shared between the watcher and the rotator.
package quota

import "time"

// Reason identifies what triggered a quota signal.
type Reason string

const (
	// ReasonLogMatch indicates a matching line was found in OpenCode's log.
	ReasonLogMatch Reason = "log_match"
	// ReasonDBMatch indicates a matching row was found in OpenCode's SQLite DB.
	ReasonDBMatch Reason = "db_match"
	// ReasonHTTP429 indicates the proxy observed an HTTP 429 response.
	ReasonHTTP429 Reason = "http_429"
	// ReasonManual indicates an explicit rotation request (hop or SIGHUP).
	ReasonManual Reason = "manual"
	// ReasonTimer indicates a time-based rotation trigger.
	ReasonTimer Reason = "timer"
)

// Signal is a quota-exhaustion event shared by watchers, the proxy, and the
// rotator.
type Signal struct {
	Reason Reason
	Raw    string // Matched line or DB row snippet.
	At     time.Time
	Source string // "log" | "db" | "proxy" | "cli"
}
