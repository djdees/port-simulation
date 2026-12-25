// Package client - periodic collector writing API snapshots through a Sink.
package client

import (
	"context"
	"log/slog"
	"net/url"
	"sync"
	"time"
)

// preset describes one collection query.
type preset struct {
	id          string
	path        string
	incremental bool
}

// All six presets in collection order.
var presets = []preset{
	{id: "arrivals", path: "/api/v1/arrivals", incremental: true},
	{id: "departures", path: "/api/v1/departures", incremental: true},
	{id: "events", path: "/api/v1/events", incremental: true},
	{id: "vessels", path: "/api/v1/vessels", incremental: false},
	{id: "cargo", path: "/api/v1/cargo", incremental: false},
	{id: "berths", path: "/api/v1/berths", incremental: false},
}

// Snapshot is the latest successful poll result for a preset.
// For incremental presets (arrivals, departures, events), Items contains only
// the newly stored events from the latest poll.
type Snapshot struct {
	QueryID     string    `json:"query_id"`
	CollectedAt time.Time `json:"collected_at"`
	Items       []any     `json:"items"`
}

// eventCursor tracks the inclusive high-water mark for incremental event presets.
type eventCursor struct {
	set    bool
	newest time.Time
	seen   map[string]struct{} // IDs already stored at exact newest timestamp
}

func (cur *eventCursor) filterAndAdvance(items []any) ([]any, eventCursor) {
	next := eventCursor{
		set:    cur.set,
		newest: cur.newest,
		seen:   make(map[string]struct{}, len(cur.seen)),
	}
	for id := range cur.seen {
		next.seen[id] = struct{}{}
	}

	accepted := make([]any, 0, len(items))
	for _, raw := range items {
		m, ok := raw.(map[string]any)
		if !ok {
			accepted = append(accepted, raw)
			continue
		}
		id, _ := m["id"].(string)
		tsStr, _ := m["occurred_at"].(string)
		ts, err := time.Parse(time.RFC3339, tsStr)
		if err != nil {
			// Cannot compare timestamp; accept unless already seen at current boundary.
			if id != "" && cur.set {
				if _, dup := cur.seen[id]; dup {
					continue
				}
			}
			accepted = append(accepted, raw)
			continue
		}
		ts = ts.UTC()

		if cur.set {
			if ts.Before(cur.newest) {
				continue
			}
			if ts.Equal(cur.newest) && id != "" {
				if _, dup := cur.seen[id]; dup {
					continue
				}
			}
		}

		accepted = append(accepted, raw)

		if !next.set || ts.After(next.newest) {
			next.set = true
			next.newest = ts
			next.seen = make(map[string]struct{})
			if id != "" {
				next.seen[id] = struct{}{}
			}
		} else if ts.Equal(next.newest) && id != "" {
			next.seen[id] = struct{}{}
		}
	}

	return accepted, next
}

// Collector runs the periodic preset collection loop and maintains snapshots
// and incremental cursors.
type Collector struct {
	client   *Client
	sink     Sink
	interval time.Duration
	logger   *slog.Logger

	mu        sync.RWMutex
	snapshots map[string]*Snapshot
	cursors   map[string]eventCursor
}

// NewCollector creates a Collector backed by a CSVSink under outputDir.
func NewCollector(c *Client, outputDir string, interval time.Duration, logger *slog.Logger) *Collector {
	return NewCollectorWithSink(c, NewCSVSink(outputDir), interval, logger)
}

// NewCollectorWithSink creates a Collector writing through sink.
func NewCollectorWithSink(c *Client, sink Sink, interval time.Duration, logger *slog.Logger) *Collector {
	if logger == nil {
		logger = slog.Default()
	}
	return &Collector{
		client:    c,
		sink:      sink,
		interval:  interval,
		logger:    logger,
		snapshots: make(map[string]*Snapshot),
		cursors:   make(map[string]eventCursor),
	}
}

// GetSnapshot returns the latest snapshot for query, or nil if none yet.
func (col *Collector) GetSnapshot(query string) *Snapshot {
	col.mu.RLock()
	defer col.mu.RUnlock()
	return col.snapshots[query]
}

// Run starts the collection loop. It blocks until ctx is cancelled.
// It collects one preset per tick (interval), cycling through all six presets.
// Each preset repeats every interval*6 seconds.
func (col *Collector) Run(ctx context.Context) {
	col.logger.Info("collector starting", "interval", col.interval, "presets", len(presets))

	// Collect the first preset immediately.
	idx := 0
	col.collect(ctx, presets[idx])
	idx = (idx + 1) % len(presets)

	ticker := time.NewTicker(col.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			col.logger.Info("collector stopped")
			return
		case <-ticker.C:
			col.collect(ctx, presets[idx])
			idx = (idx + 1) % len(presets)
		}
	}
}

func (col *Collector) collect(ctx context.Context, p preset) {
	start := time.Now().UTC()
	col.logger.Info("collecting preset", "preset", p.id)

	reqPath := p.path
	var cur eventCursor
	if p.incremental {
		cur = col.cursors[p.id]
		if cur.set {
			q := url.Values{}
			q.Set("from", cur.newest.UTC().Format(time.RFC3339Nano))
			reqPath += "?" + q.Encode()
		}
	}

	items, err := col.client.Query(ctx, reqPath)
	durMS := time.Since(start).Milliseconds()
	if err != nil {
		col.logger.Error("collection failed", "preset", p.id, "err", err)
		col.recordPoll(Poll{
			CollectedAt: start,
			QueryID:     p.id,
			Status:      "error",
			DurationMS:  durMS,
			Error:       err.Error(),
		})
		return
	}

	newItems := items
	nextCur := cur
	if p.incremental {
		newItems, nextCur = cur.filterAndAdvance(items)
	}

	snap := &Snapshot{
		QueryID:     p.id,
		CollectedAt: start,
		Items:       newItems,
	}

	if len(newItems) > 0 && col.sink != nil {
		if err := col.sink.Write(*snap); err != nil {
			col.logger.Error("sink write failed", "preset", p.id, "err", err)
			col.recordPoll(Poll{
				CollectedAt: start,
				QueryID:     p.id,
				Status:      "error",
				Items:       len(items),
				NewItems:    0,
				DurationMS:  durMS,
				Error:       err.Error(),
			})
			return
		}
	}

	// Advance cursor only after a successful write.
	if p.incremental {
		col.cursors[p.id] = nextCur
	}

	col.mu.Lock()
	col.snapshots[p.id] = snap
	col.mu.Unlock()

	col.recordPoll(Poll{
		CollectedAt: start,
		QueryID:     p.id,
		Status:      "ok",
		Items:       len(items),
		NewItems:    len(newItems),
		DurationMS:  durMS,
	})
}

func (col *Collector) recordPoll(poll Poll) {
	if col.sink == nil {
		return
	}
	if err := col.sink.WritePoll(poll); err != nil {
		col.logger.Error("poll write failed", "preset", poll.QueryID, "err", err)
	}
}
