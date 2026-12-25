package client

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"
)

// CSVSink appends collected rows and poll records to per-query CSV files
// (<dir>/<query>.csv and <dir>/polls.csv) using os.Root and 0600 permissions.
type CSVSink struct {
	mu        sync.Mutex
	outputDir string
}

// NewCSVSink creates a CSVSink writing under outputDir.
func NewCSVSink(outputDir string) *CSVSink {
	return &CSVSink{outputDir: outputDir}
}

// Write appends snapshot items to <outputDir>/<query_id>.csv.
func (s *CSVSink) Write(snap Snapshot) error {
	if len(snap.Items) == 0 {
		return nil
	}
	rows := make([][]string, 0, len(snap.Items))
	ts := snap.CollectedAt.UTC().Format(time.RFC3339)
	for _, item := range snap.Items {
		raw, err := json.Marshal(item)
		if err != nil {
			return fmt.Errorf("marshalling item: %w", err)
		}
		rows = append(rows, []string{ts, string(raw)})
	}
	return s.appendRows(snap.QueryID+".csv", rows)
}

// WritePoll appends a poll record to <outputDir>/polls.csv.
func (s *CSVSink) WritePoll(poll Poll) error {
	raw, err := json.Marshal(poll)
	if err != nil {
		return fmt.Errorf("marshalling poll: %w", err)
	}
	ts := poll.CollectedAt.UTC().Format(time.RFC3339)
	return s.appendRows("polls.csv", [][]string{{ts, string(raw)}})
}

// Close is a no-op for CSVSink because each Write flushes immediately.
func (s *CSVSink) Close() error {
	return nil
}

func (s *CSVSink) appendRows(name string, rows [][]string) (retErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(s.outputDir, 0o750); err != nil {
		return fmt.Errorf("creating output directory: %w", err)
	}
	root, err := os.OpenRoot(s.outputDir)
	if err != nil {
		return fmt.Errorf("opening output directory: %w", err)
	}
	defer func() {
		if err := root.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("closing output directory: %w", err)
		}
	}()

	f, err := root.OpenFile(name, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("opening CSV file %q: %w", name, err)
	}
	defer func() {
		if err := f.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("closing CSV file %q: %w", name, err)
		}
	}()

	w := csv.NewWriter(f)
	for _, row := range rows {
		if err := w.Write(row); err != nil {
			return fmt.Errorf("writing CSV row: %w", err)
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return fmt.Errorf("flushing CSV file %q: %w", name, err)
	}
	return nil
}
