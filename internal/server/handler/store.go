package handler

import "github.com/djdees/port-simulation/internal/domain"

// EventSource returns the current traffic events slice in read-only snapshot form.
type EventSource func() []domain.TrafficEvent

// Store is an in-memory view of the port dataset.
// Reference collections are populated at startup from the embedded port.json.
// Traffic events come from eventsFn (either static embedded events or a live simulator).
type Store struct {
	data     *domain.PortData
	eventsFn EventSource
}

// NewStore creates a Store backed by validated static port data.
func NewStore(d *domain.PortData) *Store {
	return NewStoreWithEvents(d, nil)
}

// NewStoreWithEvents creates a Store backed by validated reference data and a
// caller-supplied event source. If eventsFn is nil, d.Events is used.
func NewStoreWithEvents(d *domain.PortData, eventsFn EventSource) *Store {
	return &Store{data: d, eventsFn: eventsFn}
}

func (s *Store) events() []domain.TrafficEvent {
	if s.eventsFn != nil {
		return s.eventsFn()
	}
	return s.data.Events
}
