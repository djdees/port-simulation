package handler_test

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/djdees/port-simulation/internal/domain"
	"github.com/djdees/port-simulation/internal/server/data"
	"github.com/djdees/port-simulation/internal/server/handler"
)

func TestEventsEndpointFiltersAndLiveSource(t *testing.T) {
	d, err := data.Load()
	if err != nil {
		t.Fatalf("loading data: %v", err)
	}

	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	t2 := t0.Add(2 * time.Hour)

	var step atomic.Int32
	step.Store(1)
	live := func() []domain.TrafficEvent {
		ev := []domain.TrafficEvent{
			{ID: "event-0000001", EventType: domain.EventTypeArrival, VesselID: "VSL-001", FacilityID: "FAC-001", OccurredAt: t0},
			{ID: "event-0000002", EventType: domain.EventTypeDelay, VesselID: "VSL-002", FacilityID: "FAC-002", OccurredAt: t1},
		}
		if step.Load() >= 2 {
			ev = append(ev, domain.TrafficEvent{
				ID: "event-0000003", EventType: domain.EventTypeDeparture, VesselID: "VSL-001", FacilityID: "FAC-001", OccurredAt: t2,
			})
		}
		return ev
	}

	store := handler.NewStoreWithEvents(d, live)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	h := handler.New(store, logger, nil)

	// Invalid kind -> 400 problem+json
	r := httptest.NewRequest(http.MethodGet, "/api/v1/events?kind=teleport", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad kind: expected 400, got %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("expected problem+json, got %q", ct)
	}

	// Filter by kind
	r = httptest.NewRequest(http.MethodGet, "/api/v1/events?kind=delay", nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("kind=delay: expected 200, got %d", w.Code)
	}
	var resp struct {
		Items []domain.TrafficEvent `json:"items"`
		Total int                   `json:"total"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Total != 1 || resp.Items[0].ID != "event-0000002" {
		t.Fatalf("unexpected delay filter result: %+v", resp)
	}

	// Filter by inclusive from=t1
	r = httptest.NewRequest(http.MethodGet, "/api/v1/events?from="+t1.Format(time.RFC3339), nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("from=t1: expected 200, got %d", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Total != 1 || resp.Items[0].ID != "event-0000002" {
		t.Fatalf("expected inclusive from=t1 to return event-0000002, got %+v", resp)
	}

	// Advance live source and re-query with subject_id=VSL-001
	step.Store(2)
	r = httptest.NewRequest(http.MethodGet, "/api/v1/events?subject_id=VSL-001", nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("subject_id=VSL-001: expected 200, got %d", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Total != 2 || resp.Items[1].ID != "event-0000003" {
		t.Fatalf("expected live source update to appear, got %+v", resp)
	}
}
