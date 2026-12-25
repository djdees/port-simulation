package client

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sync"
	"time"

	"github.com/parquet-go/parquet-go"
)

const parquetWindowFmt = "20060102T150405Z"

// --- Typed Parquet row schemas ---
// Timestamps are UTC microsecond TIMESTAMP columns.
// Optional strings are pointers so empty values encode as Parquet NULL.
// Measurements are DOUBLE (float64).
// List fields use native Parquet LIST logical type.

type eventParquetRow struct {
	CollectedAt time.Time `parquet:"collected_at,timestamp(microsecond:utc)"`
	ID          string    `parquet:"id"`
	EventType   string    `parquet:"event_type"`
	VesselID    *string   `parquet:"vessel_id,optional"`
	BargeID     *string   `parquet:"barge_id,optional"`
	TowID       *string   `parquet:"tow_id,optional"`
	FacilityID  *string   `parquet:"facility_id,optional"`
	BerthID     *string   `parquet:"berth_id,optional"`
	CargoIDs    []string  `parquet:"cargo_ids,list,optional"`
	OccurredAt  time.Time `parquet:"occurred_at,timestamp(microsecond:utc)"`
	Notes       *string   `parquet:"notes,optional"`
}

type vesselParquetRow struct {
	CollectedAt time.Time `parquet:"collected_at,timestamp(microsecond:utc)"`
	ID          string    `parquet:"id"`
	Name        string    `parquet:"name"`
	IMO         string    `parquet:"imo"`
	MMSI        string    `parquet:"mmsi"`
	CallSign    string    `parquet:"call_sign"`
	FlagCountry string    `parquet:"flag_country"`
	Kind        string    `parquet:"kind"`
	Owner       string    `parquet:"owner"`
	LengthM     float64   `parquet:"length_m"`
	DraftM      float64   `parquet:"draft_m"`
}

type cargoParquetRow struct {
	CollectedAt          time.Time `parquet:"collected_at,timestamp(microsecond:utc)"`
	ID                   string    `parquet:"id"`
	Commodity            string    `parquet:"commodity"`
	Origin               string    `parquet:"origin"`
	Destination          string    `parquet:"destination"`
	VesselID             *string   `parquet:"vessel_id,optional"`
	BargeID              *string   `parquet:"barge_id,optional"`
	WeightMT             float64   `parquet:"weight_mt"`
	HandlingRequirements []string  `parquet:"handling_requirements,list,optional"`
	Notes                *string   `parquet:"notes,optional"`
}

type berthParquetRow struct {
	CollectedAt time.Time `parquet:"collected_at,timestamp(microsecond:utc)"`
	ID          string    `parquet:"id"`
	Name        string    `parquet:"name"`
	TerminalID  string    `parquet:"terminal_id"`
	MaxDraftM   float64   `parquet:"max_draft_m"`
	MaxLengthM  float64   `parquet:"max_length_m"`
}

type pollParquetRow struct {
	CollectedAt time.Time `parquet:"collected_at,timestamp(microsecond:utc)"`
	QueryID     string    `parquet:"query_id"`
	Status      string    `parquet:"status"`
	Items       int64     `parquet:"items"`
	NewItems    int64     `parquet:"new_items"`
	DurationMS  int64     `parquet:"duration_ms"`
	Error       *string   `parquet:"error,optional"`
}

type genericParquetRow struct {
	CollectedAt time.Time `parquet:"collected_at,timestamp(microsecond:utc)"`
	Payload     string    `parquet:"payload"`
}

type parquetBuffer struct {
	query       string
	windowStart time.Time
	hasWindow   bool
	events      []eventParquetRow
	vessels     []vesselParquetRow
	cargo       []cargoParquetRow
	berths      []berthParquetRow
	polls       []pollParquetRow
	generic     []genericParquetRow
}

func (b *parquetBuffer) len() int {
	return len(b.events) + len(b.vessels) + len(b.cargo) + len(b.berths) + len(b.polls) + len(b.generic)
}

func (b *parquetBuffer) clear() {
	b.events = nil
	b.vessels = nil
	b.cargo = nil
	b.berths = nil
	b.polls = nil
	b.generic = nil
	b.hasWindow = false
	b.windowStart = time.Time{}
}

// ParquetSink buffers rows per query and writes one ZSTD-compressed Parquet
// file per query per rotation window to:
//
//	<dir>/<query>/<query>-<windowStartUTC YYYYMMDDTHHMMSSZ>.parquet
//
// Files are written via a .tmp name and atomically renamed with 0600 mode
// inside an os.Root. If a flush fails, buffered rows are retained for retry.
type ParquetSink struct {
	mu        sync.Mutex
	outputDir string
	rotate    time.Duration
	buffers   map[string]*parquetBuffer
}

// NewParquetSink creates a ParquetSink writing under outputDir and rotating
// files every rotate duration.
func NewParquetSink(outputDir string, rotate time.Duration) *ParquetSink {
	if rotate <= 0 {
		rotate = 15 * time.Minute
	}
	return &ParquetSink{
		outputDir: outputDir,
		rotate:    rotate,
		buffers:   make(map[string]*parquetBuffer),
	}
}

func (s *ParquetSink) windowFor(ts time.Time) time.Time {
	return ts.UTC().Truncate(s.rotate)
}

func (s *ParquetSink) getBuffer(query string) *parquetBuffer {
	b, ok := s.buffers[query]
	if !ok {
		b = &parquetBuffer{query: query}
		s.buffers[query] = b
	}
	return b
}

// Write buffers snapshot items under snap.QueryID, flushing first if the
// snapshot belongs to a new rotation window.
func (s *ParquetSink) Write(snap Snapshot) error {
	if len(snap.Items) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	ts := snap.CollectedAt.UTC()
	ws := s.windowFor(ts)
	buf := s.getBuffer(snap.QueryID)

	// Check rotation before buffering so every row lands in its arrival window.
	if buf.hasWindow && !buf.windowStart.Equal(ws) && buf.len() > 0 {
		if err := s.flushBufferLocked(buf); err != nil {
			return err
		}
	}
	if !buf.hasWindow {
		buf.windowStart = ws
		buf.hasWindow = true
	}

	switch snap.QueryID {
	case "arrivals", "departures", "events":
		rows, err := toEventRows(ts, snap.Items)
		if err != nil {
			return err
		}
		buf.events = append(buf.events, rows...)
	case "vessels":
		rows, err := toVesselRows(ts, snap.Items)
		if err != nil {
			return err
		}
		buf.vessels = append(buf.vessels, rows...)
	case "cargo":
		rows, err := toCargoRows(ts, snap.Items)
		if err != nil {
			return err
		}
		buf.cargo = append(buf.cargo, rows...)
	case "berths":
		rows, err := toBerthRows(ts, snap.Items)
		if err != nil {
			return err
		}
		buf.berths = append(buf.berths, rows...)
	default:
		for _, item := range snap.Items {
			raw, err := json.Marshal(item)
			if err != nil {
				return fmt.Errorf("marshalling generic item: %w", err)
			}
			buf.generic = append(buf.generic, genericParquetRow{
				CollectedAt: ts,
				Payload:     string(raw),
			})
		}
	}
	return nil
}

// WritePoll buffers a poll record, flushing first if it falls into a new
// rotation window.
func (s *ParquetSink) WritePoll(poll Poll) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	ts := poll.CollectedAt.UTC()
	ws := s.windowFor(ts)
	buf := s.getBuffer("polls")

	if buf.hasWindow && !buf.windowStart.Equal(ws) && buf.len() > 0 {
		if err := s.flushBufferLocked(buf); err != nil {
			return err
		}
	}
	if !buf.hasWindow {
		buf.windowStart = ws
		buf.hasWindow = true
	}

	buf.polls = append(buf.polls, pollParquetRow{
		CollectedAt: ts,
		QueryID:     poll.QueryID,
		Status:      poll.Status,
		Items:       int64(poll.Items),
		NewItems:    int64(poll.NewItems),
		DurationMS:  poll.DurationMS,
		Error:       optString(poll.Error),
	})
	return nil
}

// Close flushes all non-empty per-query buffers. If any flush fails, buffered
// rows remain intact so the caller may retry Close.
func (s *ParquetSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var firstErr error
	for _, buf := range s.buffers {
		if buf.len() == 0 {
			continue
		}
		if err := s.flushBufferLocked(buf); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *ParquetSink) flushBufferLocked(buf *parquetBuffer) error {
	if buf.len() == 0 {
		return nil
	}
	subDir := filepath.Join(s.outputDir, buf.query)
	if err := os.MkdirAll(subDir, 0o750); err != nil {
		return fmt.Errorf("creating parquet directory %q: %w", subDir, err)
	}
	root, err := os.OpenRoot(s.outputDir)
	if err != nil {
		return fmt.Errorf("opening output directory %q: %w", s.outputDir, err)
	}
	defer func() { _ = root.Close() }()

	fileName := fmt.Sprintf("%s-%s.parquet", buf.query, buf.windowStart.UTC().Format(parquetWindowFmt))
	finalRel := path.Join(buf.query, fileName)
	tmpRel := finalRel + ".tmp"

	switch buf.query {
	case "arrivals", "departures", "events":
		err = writeParquetFile(root, tmpRel, finalRel, buf.events)
	case "vessels":
		err = writeParquetFile(root, tmpRel, finalRel, buf.vessels)
	case "cargo":
		err = writeParquetFile(root, tmpRel, finalRel, buf.cargo)
	case "berths":
		err = writeParquetFile(root, tmpRel, finalRel, buf.berths)
	case "polls":
		err = writeParquetFile(root, tmpRel, finalRel, buf.polls)
	default:
		err = writeParquetFile(root, tmpRel, finalRel, buf.generic)
	}
	if err != nil {
		return err
	}

	buf.clear()
	return nil
}

func writeParquetFile[T any](root *os.Root, tmpRel, finalRel string, rows []T) (retErr error) {
	f, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("creating temp parquet file %q: %w", tmpRel, err)
	}

	pw := parquet.NewGenericWriter[T](f, parquet.Compression(&parquet.Zstd))
	if _, err := pw.Write(rows); err != nil {
		_ = f.Close()
		_ = root.Remove(tmpRel)
		return fmt.Errorf("writing parquet rows to %q: %w", tmpRel, err)
	}
	if err := pw.Close(); err != nil {
		_ = f.Close()
		_ = root.Remove(tmpRel)
		return fmt.Errorf("closing parquet writer for %q: %w", tmpRel, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = root.Remove(tmpRel)
		return fmt.Errorf("syncing parquet file %q: %w", tmpRel, err)
	}
	if err := f.Close(); err != nil {
		_ = root.Remove(tmpRel)
		return fmt.Errorf("closing parquet file %q: %w", tmpRel, err)
	}
	if err := root.Rename(tmpRel, finalRel); err != nil {
		_ = root.Remove(tmpRel)
		return fmt.Errorf("renaming %q to %q: %w", tmpRel, finalRel, err)
	}
	return nil
}

func optString(s string) *string {
	if s == "" {
		return nil
	}
	v := s
	return &v
}

func remarshal[T any](items []any) ([]T, error) {
	raw, err := json.Marshal(items)
	if err != nil {
		return nil, fmt.Errorf("encoding items: %w", err)
	}
	var out []T
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decoding typed items: %w", err)
	}
	return out, nil
}

func toEventRows(collectedAt time.Time, items []any) ([]eventParquetRow, error) {
	type wireEvent struct {
		ID         string    `json:"id"`
		EventType  string    `json:"event_type"`
		VesselID   string    `json:"vessel_id"`
		BargeID    string    `json:"barge_id"`
		TowID      string    `json:"tow_id"`
		FacilityID string    `json:"facility_id"`
		BerthID    string    `json:"berth_id"`
		CargoIDs   []string  `json:"cargo_ids"`
		OccurredAt time.Time `json:"occurred_at"`
		Notes      string    `json:"notes"`
	}
	decoded, err := remarshal[wireEvent](items)
	if err != nil {
		return nil, err
	}
	rows := make([]eventParquetRow, len(decoded))
	for i, e := range decoded {
		rows[i] = eventParquetRow{
			CollectedAt: collectedAt,
			ID:          e.ID,
			EventType:   e.EventType,
			VesselID:    optString(e.VesselID),
			BargeID:     optString(e.BargeID),
			TowID:       optString(e.TowID),
			FacilityID:  optString(e.FacilityID),
			BerthID:     optString(e.BerthID),
			CargoIDs:    e.CargoIDs,
			OccurredAt:  e.OccurredAt.UTC(),
			Notes:       optString(e.Notes),
		}
	}
	return rows, nil
}

func toVesselRows(collectedAt time.Time, items []any) ([]vesselParquetRow, error) {
	type wireVessel struct {
		ID          string  `json:"id"`
		Name        string  `json:"name"`
		IMO         string  `json:"imo"`
		MMSI        string  `json:"mmsi"`
		CallSign    string  `json:"call_sign"`
		FlagCountry string  `json:"flag_country"`
		Kind        string  `json:"kind"`
		Owner       string  `json:"owner"`
		LengthM     float64 `json:"length_m"`
		DraftM      float64 `json:"draft_m"`
	}
	decoded, err := remarshal[wireVessel](items)
	if err != nil {
		return nil, err
	}
	rows := make([]vesselParquetRow, len(decoded))
	for i, v := range decoded {
		rows[i] = vesselParquetRow{
			CollectedAt: collectedAt,
			ID:          v.ID,
			Name:        v.Name,
			IMO:         v.IMO,
			MMSI:        v.MMSI,
			CallSign:    v.CallSign,
			FlagCountry: v.FlagCountry,
			Kind:        v.Kind,
			Owner:       v.Owner,
			LengthM:     v.LengthM,
			DraftM:      v.DraftM,
		}
	}
	return rows, nil
}

func toCargoRows(collectedAt time.Time, items []any) ([]cargoParquetRow, error) {
	type wireCargo struct {
		ID                   string   `json:"id"`
		Commodity            string   `json:"commodity"`
		Origin               string   `json:"origin"`
		Destination          string   `json:"destination"`
		VesselID             string   `json:"vessel_id"`
		BargeID              string   `json:"barge_id"`
		WeightMT             float64  `json:"weight_mt"`
		HandlingRequirements []string `json:"handling_requirements"`
		Notes                string   `json:"notes"`
	}
	decoded, err := remarshal[wireCargo](items)
	if err != nil {
		return nil, err
	}
	rows := make([]cargoParquetRow, len(decoded))
	for i, c := range decoded {
		rows[i] = cargoParquetRow{
			CollectedAt:          collectedAt,
			ID:                   c.ID,
			Commodity:            c.Commodity,
			Origin:               c.Origin,
			Destination:          c.Destination,
			VesselID:             optString(c.VesselID),
			BargeID:              optString(c.BargeID),
			WeightMT:             c.WeightMT,
			HandlingRequirements: c.HandlingRequirements,
			Notes:                optString(c.Notes),
		}
	}
	return rows, nil
}

func toBerthRows(collectedAt time.Time, items []any) ([]berthParquetRow, error) {
	type wireBerth struct {
		ID         string  `json:"id"`
		Name       string  `json:"name"`
		TerminalID string  `json:"terminal_id"`
		MaxDraftM  float64 `json:"max_draft_m"`
		MaxLengthM float64 `json:"max_length_m"`
	}
	decoded, err := remarshal[wireBerth](items)
	if err != nil {
		return nil, err
	}
	rows := make([]berthParquetRow, len(decoded))
	for i, b := range decoded {
		rows[i] = berthParquetRow{
			CollectedAt: collectedAt,
			ID:          b.ID,
			Name:        b.Name,
			TerminalID:  b.TerminalID,
			MaxDraftM:   b.MaxDraftM,
			MaxLengthM:  b.MaxLengthM,
		}
	}
	return rows, nil
}
