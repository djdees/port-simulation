package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"

	"github.com/djdees/port-simulation/internal/client"
)

func TestClientQueryFollowsPagination(t *testing.T) {
	const total = 250
	var requestedLimits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		requestedLimits = append(requestedLimits, q.Get("limit"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		offset, _ := strconv.Atoi(q.Get("offset"))
		if limit <= 0 {
			limit = 20
		}
		end := min(offset+limit, total)
		items := make([]map[string]any, 0, max(0, end-offset))
		for i := offset; i < end; i++ {
			items = append(items, map[string]any{"id": fmt.Sprintf("event-%07d", i+1)})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items":  items,
			"total":  total,
			"limit":  limit,
			"offset": offset,
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	defer func() { _ = c.Close() }()

	items, err := c.Query(context.Background(), "/api/v1/events")
	if err != nil {
		t.Fatalf("Query failed: %v", err)
	}
	if len(items) != total {
		t.Fatalf("expected %d items across pages, got %d", total, len(items))
	}
	if len(requestedLimits) != 3 {
		t.Fatalf("expected 3 page requests (100,100,50), got %d: %v", len(requestedLimits), requestedLimits)
	}
	for _, lim := range requestedLimits {
		if lim != "100" {
			t.Errorf("expected limit=100, got %q", lim)
		}
	}
}

type memSink struct {
	mu      sync.Mutex
	snaps   []client.Snapshot
	polls   []client.Poll
	failErr error
	onPoll  func()
}

func (m *memSink) Write(snap client.Snapshot) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failErr != nil {
		return m.failErr
	}
	m.snaps = append(m.snaps, snap)
	return nil
}

func (m *memSink) WritePoll(p client.Poll) error {
	m.mu.Lock()
	m.polls = append(m.polls, p)
	cb := m.onPoll
	m.mu.Unlock()
	if cb != nil {
		cb()
	}
	return nil
}

func (m *memSink) Close() error { return nil }

func TestCollectorCursorDeduplicationAndErrorRetry(t *testing.T) {
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)

	var call int
	var seenFrom []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenFrom = append(seenFrom, r.URL.Query().Get("from"))
		call++
		var items []map[string]any
		switch call {
		case 1:
			// Initial poll: two events sharing exact timestamp t1.
			items = []map[string]any{
				{"id": "event-0000001", "event_type": "arrival", "occurred_at": t1.Format(time.RFC3339)},
				{"id": "event-0000002", "event_type": "arrival", "occurred_at": t1.Format(time.RFC3339)},
			}
		case 2:
			// Second poll (after write failure): server still returns t1 items.
			items = []map[string]any{
				{"id": "event-0000001", "event_type": "arrival", "occurred_at": t1.Format(time.RFC3339)},
				{"id": "event-0000002", "event_type": "arrival", "occurred_at": t1.Format(time.RFC3339)},
			}
		case 3:
			// Third poll: inclusive boundary returns duplicates plus one new at t1 and one at t2.
			items = []map[string]any{
				{"id": "event-0000001", "event_type": "arrival", "occurred_at": t1.Format(time.RFC3339)},
				{"id": "event-0000002", "event_type": "arrival", "occurred_at": t1.Format(time.RFC3339)},
				{"id": "event-0000003", "event_type": "arrival", "occurred_at": t1.Format(time.RFC3339)},
				{"id": "event-0000004", "event_type": "arrival", "occurred_at": t2.Format(time.RFC3339)},
			}
		default:
			// Empty incremental poll (only already-seen t2 item).
			items = []map[string]any{
				{"id": "event-0000004", "event_type": "arrival", "occurred_at": t2.Format(time.RFC3339)},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": items, "total": len(items), "limit": 100, "offset": 0,
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	defer func() { _ = c.Close() }()

	sink := &memSink{failErr: errors.New("disk full")}
	col := client.NewCollectorWithSink(c, sink, time.Minute, nil)

	runOne := func() {
		ctx, cancel := context.WithCancel(context.Background())
		sink.mu.Lock()
		sink.onPoll = cancel
		sink.mu.Unlock()
		col.Run(ctx)
	}

	// Poll 1: fails write -> cursor must NOT advance.
	runOne()

	if len(sink.polls) != 1 || sink.polls[0].Status != "error" {
		t.Fatalf("expected 1 error poll after write failure, got %+v", sink.polls)
	}
	if seenFrom[0] != "" {
		t.Fatalf("expected empty from on first poll, got %q", seenFrom[0])
	}

	// Re-run with working sink -> call 2 should still send empty from (cursor didn't advance).
	sink.failErr = nil
	runOne()
	if seenFrom[1] != "" {
		t.Fatalf("cursor advanced despite failed write! from=%q", seenFrom[1])
	}
	if len(sink.snaps) != 1 || len(sink.snaps[0].Items) != 2 {
		t.Fatalf("expected 2 stored items on retry, got %+v", sink.snaps)
	}

	// Call 3: should send from=t1, deduplicate event-1 & event-2, store event-3 & event-4.
	runOne()
	if seenFrom[2] != t1.Format(time.RFC3339) {
		t.Fatalf("expected from=%s, got %q", t1.Format(time.RFC3339), seenFrom[2])
	}
	if len(sink.snaps) != 2 || len(sink.snaps[1].Items) != 2 {
		t.Fatalf("expected 2 newly stored items on call 3, got %+v", sink.snaps[1])
	}
	if snap := col.GetSnapshot("arrivals"); snap == nil || len(snap.Items) != 2 {
		t.Fatalf("expected latest snapshot to hold only 2 new items, got %+v", snap)
	}

	// Call 4: should send from=t2, deduplicate event-4, record ok poll with new_items=0.
	runOne()
	if seenFrom[3] != t2.Format(time.RFC3339) {
		t.Fatalf("expected from=%s, got %q", t2.Format(time.RFC3339), seenFrom[3])
	}
	lastPoll := sink.polls[len(sink.polls)-1]
	if lastPoll.Status != "ok" || lastPoll.Items != 1 || lastPoll.NewItems != 0 {
		t.Fatalf("expected ok empty incremental poll, got %+v", lastPoll)
	}
}

func TestParquetSinkRotationPermissionsAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	sink := client.NewParquetSink(dir, time.Minute)

	w1 := time.Date(2026, 12, 25, 18, 0, 10, 0, time.UTC)
	w2 := time.Date(2026, 12, 25, 18, 1, 5, 0, time.UTC)

	// Window 1: events + cargo (with handling_requirements LIST and optional empty fields)
	if err := sink.Write(client.Snapshot{
		QueryID:     "events",
		CollectedAt: w1,
		Items: []any{
			map[string]any{
				"id":          "event-0000001",
				"event_type":  "arrival",
				"vessel_id":   "VSL-001",
				"facility_id": "FAC-001",
				"cargo_ids":   []string{"CGO-001", "CGO-004"},
				"occurred_at": w1.Format(time.RFC3339),
			},
		},
	}); err != nil {
		t.Fatalf("write events w1: %v", err)
	}

	if err := sink.Write(client.Snapshot{
		QueryID:     "cargo",
		CollectedAt: w1,
		Items: []any{
			map[string]any{
				"id":                    "CGO-099",
				"commodity":             "lng",
				"origin":                "Sabine Pass, LA",
				"destination":           "Rotterdam, NL",
				"vessel_id":             "VSL-002",
				"weight_mt":             55000.5,
				"handling_requirements": []string{"cryogenic", "hazmat"},
			},
		},
	}); err != nil {
		t.Fatalf("write cargo w1: %v", err)
	}

	// Window 2 triggers rotation of events window 1.
	if err := sink.Write(client.Snapshot{
		QueryID:     "events",
		CollectedAt: w2,
		Items: []any{
			map[string]any{
				"id":          "event-0000002",
				"event_type":  "departure",
				"vessel_id":   "VSL-001",
				"facility_id": "FAC-001",
				"occurred_at": w2.Format(time.RFC3339),
				"notes":       "clean exit",
			},
		},
	}); err != nil {
		t.Fatalf("write events w2: %v", err)
	}

	if err := sink.WritePoll(client.Poll{
		CollectedAt: w2,
		QueryID:     "events",
		Status:      "ok",
		Items:       1,
		NewItems:    1,
		DurationMS:  12,
	}); err != nil {
		t.Fatalf("write poll: %v", err)
	}

	// Verify window 1 events file rotated immediately before Close().
	ev1Path := filepath.Join(dir, "events", "events-20261225T180000Z.parquet")
	info, err := os.Stat(ev1Path)
	if err != nil {
		t.Fatalf("expected rotated file %s before Close: %v", ev1Path, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("expected 0600 permissions on %s, got %o", ev1Path, perm)
	}

	// Close flushes window 2 events, cargo, and polls.
	if err := sink.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Ensure no .tmp files remain anywhere.
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(p, ".tmp") {
			t.Errorf("leftover temp file: %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walkdir failed: %v", err)
	}

	// Round-trip read cargo Parquet file and verify LIST + DOUBLE + NULL optional.
	cargoPath := filepath.Join(dir, "cargo", "cargo-20261225T180000Z.parquet")
	type cargoRead struct {
		CollectedAt          time.Time `parquet:"collected_at,timestamp(microsecond:utc)"`
		ID                   string    `parquet:"id"`
		BargeID              *string   `parquet:"barge_id,optional"`
		WeightMT             float64   `parquet:"weight_mt"`
		HandlingRequirements []string  `parquet:"handling_requirements,list,optional"`
		Notes                *string   `parquet:"notes,optional"`
	}
	rows, err := parquet.ReadFile[cargoRead](cargoPath)
	if err != nil {
		t.Fatalf("reading cargo parquet: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 cargo row, got %d", len(rows))
	}
	if rows[0].ID != "CGO-099" || rows[0].WeightMT != 55000.5 {
		t.Fatalf("unexpected cargo row: %+v", rows[0])
	}
	if rows[0].BargeID != nil || rows[0].Notes != nil {
		t.Fatalf("expected nil optional strings, got barge=%v notes=%v", rows[0].BargeID, rows[0].Notes)
	}
	if len(rows[0].HandlingRequirements) != 2 || rows[0].HandlingRequirements[0] != "cryogenic" {
		t.Fatalf("unexpected handling_requirements list: %+v", rows[0].HandlingRequirements)
	}
	if !rows[0].CollectedAt.Equal(w1) {
		t.Fatalf("timestamp mismatch: got %s, want %s", rows[0].CollectedAt, w1)
	}
}
