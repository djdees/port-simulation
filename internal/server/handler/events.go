package handler

import (
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/djdees/port-simulation/internal/domain"
)

func makeAllEventsHandler(store *Store, _ *slog.Logger) http.HandlerFunc {
	return makeEventHandler(store, "", true)
}

func makeArrivalsHandler(store *Store, _ *slog.Logger) http.HandlerFunc {
	return makeEventHandler(store, domain.EventTypeArrival, false)
}

func makeDeparturesHandler(store *Store, _ *slog.Logger) http.HandlerFunc {
	return makeEventHandler(store, domain.EventTypeDeparture, false)
}

func makeEventHandler(store *Store, fixedType domain.EventType, allowKindParam bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := parsePagination(r)
		if err != nil {
			writeProblem(w, http.StatusBadRequest, err.Error())
			return
		}

		q := r.URL.Query()
		facilityID := q.Get("facility_id")
		subjectID := q.Get("subject_id")

		eventType := fixedType
		if allowKindParam {
			if rawKind := q.Get("kind"); rawKind != "" {
				k := domain.EventType(rawKind)
				if !k.IsValid() {
					writeProblem(w, http.StatusBadRequest, "invalid kind value")
					return
				}
				eventType = k
			}
		}

		// Accept from/to (canonical) and since/until (legacy aliases).
		fromRaw := q.Get("from")
		if fromRaw == "" {
			fromRaw = q.Get("since")
		}
		toRaw := q.Get("to")
		if toRaw == "" {
			toRaw = q.Get("until")
		}

		var from, to time.Time
		if fromRaw != "" {
			from, err = time.Parse(time.RFC3339, fromRaw)
			if err != nil {
				writeProblem(w, http.StatusBadRequest, "from/since must be RFC3339 format")
				return
			}
		}
		if toRaw != "" {
			to, err = time.Parse(time.RFC3339, toRaw)
			if err != nil {
				writeProblem(w, http.StatusBadRequest, "to/until must be RFC3339 format")
				return
			}
		}

		src := store.events()
		events := make([]domain.TrafficEvent, 0)
		for _, e := range src {
			if eventType != "" && e.EventType != eventType {
				continue
			}
			if facilityID != "" && e.FacilityID != facilityID {
				continue
			}
			if subjectID != "" && e.VesselID != subjectID && e.BargeID != subjectID && e.TowID != subjectID {
				continue
			}
			if !from.IsZero() && e.OccurredAt.Before(from) {
				continue
			}
			if !to.IsZero() && e.OccurredAt.After(to) {
				continue
			}
			events = append(events, e)
		}

		// Deterministic order: ascending occurred_at, then ID
		sort.Slice(events, func(i, j int) bool {
			if events[i].OccurredAt.Equal(events[j].OccurredAt) {
				return events[i].ID < events[j].ID
			}
			return events[i].OccurredAt.Before(events[j].OccurredAt)
		})

		page := paginate(events, p)
		writeJSON(w, http.StatusOK, collectionResponse[domain.TrafficEvent]{
			Items:  page,
			Total:  len(events),
			Limit:  p.limit,
			Offset: p.offset,
		})
	}
}
