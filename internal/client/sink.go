package client

import "time"

// Poll records metadata for a single collector poll attempt, including errors
// and empty incremental polls.
type Poll struct {
	CollectedAt time.Time `json:"collected_at"`
	QueryID     string    `json:"query_id"`
	Status      string    `json:"status"` // "ok" or "error"
	Items       int       `json:"items"`
	NewItems    int       `json:"new_items"`
	DurationMS  int64     `json:"duration_ms"`
	Error       string    `json:"error,omitempty"`
}

// Sink persists collected snapshots and poll records.
type Sink interface {
	Write(snap Snapshot) error
	WritePoll(poll Poll) error
	Close() error
}
