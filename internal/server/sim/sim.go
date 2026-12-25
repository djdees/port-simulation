// Package sim implements a deterministic, seeded discrete-event simulator for
// fictional port traffic events.
//
// Event history depends strictly on (Seed, SimStart) and the reference dataset,
// never on request timing or polling frequency. All generated events use only
// existing reference IDs and existing domain event types.
package sim

import (
	"container/heap"
	"fmt"
	"math"
	// #nosec G404 -- deterministic seeded PRNG for fictional port traffic simulation, not cryptographic use
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/djdees/port-simulation/internal/domain"
)

const (
	// streamMix provides stream separation when constructing PCG from a single seed.
	streamMix = 0x9e3779b97f4a7c15
)

// Config configures a Simulator.
type Config struct {
	Seed      uint64
	SimStart  time.Time
	TimeScale float64          // simulated seconds per real second
	Now       func() time.Time // optional clock injection for tests
}

// actionKind identifies a scheduled simulator step.
type actionKind int

const (
	actionCommercialArrive actionKind = iota
	actionCommercialUnloadStart
	actionCommercialUnloadComplete
	actionCommercialLoadStart
	actionCommercialLoadComplete
	actionCommercialDepart
	actionCommercialWeatherDelay
	actionTowArrive
	actionTowUnloadStart
	actionTowUnloadComplete
	actionTowLoadStart
	actionTowLoadComplete
	actionTowDepart
	actionServiceArrive
	actionServiceWork
	actionServiceDepart
)

type action struct {
	at       time.Time
	seq      uint64
	kind     actionKind
	entityID string // vesselID or towID
	berthID  string
	cargoIdx int
	note     string
	cargoID  string
	bargeID  string
	facID    string
}

type actionQueue []action

func (q actionQueue) Len() int { return len(q) }

func (q actionQueue) Less(i, j int) bool {
	if q[i].at.Equal(q[j].at) {
		return q[i].seq < q[j].seq
	}
	return q[i].at.Before(q[j].at)
}

func (q actionQueue) Swap(i, j int) { q[i], q[j] = q[j], q[i] }

func (q *actionQueue) Push(x any) { *q = append(*q, x.(action)) }

func (q *actionQueue) Pop() any {
	old := *q
	n := len(old)
	item := old[n-1]
	*q = old[:n-1]
	return item
}

type waitingVessel struct {
	vesselID string
	needsLNG bool
}

var weatherReasons = []string{
	"heavy Gulf squall",
	"river fog advisory",
	"high crosswind hold",
	"lightning safety stand-down",
}

var serviceNotes = []string{
	"Routine fuel bunkering and stores resupply",
	"Scheduled crew change and deck maintenance",
	"Potable water and offshore supply staging",
	"Routine propulsion inspection and provisioning",
}

// Simulator generates fictional TrafficEvent records lazily up to the current
// simulated time. All methods are safe for concurrent use.
type Simulator struct {
	mu sync.Mutex

	seed      uint64
	simStart  time.Time
	timeScale float64
	nowFunc   func() time.Time
	rng       *rand.Rand

	pq            actionQueue
	nextActionSeq uint64
	nextEventSeq  uint64
	events        []domain.TrafficEvent

	// Reference lookups (immutable after construction).
	vessels             map[string]domain.Vessel
	cargoByVessel       map[string][]domain.Cargo
	cargoByBarge        map[string][]domain.Cargo
	towsByID            map[string]domain.Tow
	berthByID           map[string]domain.Berth
	terminalByID        map[string]domain.Terminal
	lngTerminals        map[string]bool
	commercialBerths    []domain.Berth
	serviceBerths       []domain.Berth
	anchorageFacilityID string
	serviceFacilityID   string

	// Mutable simulation state.
	berthOwner map[string]string // berthID -> vesselID
	waitQueue  []waitingVessel
}

// New constructs a Simulator backed by the given validated reference dataset.
func New(d *domain.PortData, cfg Config) *Simulator {
	simStart := cfg.SimStart.UTC()
	if simStart.IsZero() {
		simStart = time.Now().UTC().Truncate(time.Minute)
	}
	timeScale := cfg.TimeScale
	if timeScale <= 0 {
		timeScale = 60
	}
	nowFunc := cfg.Now
	if nowFunc == nil {
		nowFunc = time.Now
	}

	s := &Simulator{
		seed:          cfg.Seed,
		simStart:      simStart,
		timeScale:     timeScale,
		nowFunc:       nowFunc,
		rng:           rand.New(rand.NewPCG(cfg.Seed, cfg.Seed^streamMix)), // #nosec G404 -- deterministic seeded PRNG for fictional simulation
		vessels:       make(map[string]domain.Vessel, len(d.Vessels)),
		cargoByVessel: make(map[string][]domain.Cargo),
		cargoByBarge:  make(map[string][]domain.Cargo),
		towsByID:      make(map[string]domain.Tow, len(d.Tows)),
		berthByID:     make(map[string]domain.Berth, len(d.Berths)),
		terminalByID:  make(map[string]domain.Terminal, len(d.Terminals)),
		lngTerminals:  make(map[string]bool),
		berthOwner:    make(map[string]string),
	}

	// Build facility lookups (prefer anchorage for anchorageFacilityID, service for serviceFacilityID).
	facilities := slices.Clone(d.Facilities)
	sort.Slice(facilities, func(i, j int) bool { return facilities[i].ID < facilities[j].ID })
	facKind := make(map[string]domain.FacilityKind, len(facilities))
	for _, f := range facilities {
		facKind[f.ID] = f.Kind
		if s.anchorageFacilityID == "" && f.Kind == domain.FacilityKindAnchorage {
			s.anchorageFacilityID = f.ID
		}
		if s.serviceFacilityID == "" && f.Kind == domain.FacilityKindService {
			s.serviceFacilityID = f.ID
		}
	}
	if s.serviceFacilityID == "" && len(facilities) > 0 {
		s.serviceFacilityID = facilities[0].ID
	}
	if s.anchorageFacilityID == "" {
		if s.serviceFacilityID != "" {
			s.anchorageFacilityID = s.serviceFacilityID
		} else if len(facilities) > 0 {
			s.anchorageFacilityID = facilities[0].ID
		}
	}

	for _, term := range d.Terminals {
		s.terminalByID[term.ID] = term
		if strings.Contains(strings.ToUpper(term.Name), "LNG") {
			s.lngTerminals[term.ID] = true
		}
	}

	berths := slices.Clone(d.Berths)
	sort.Slice(berths, func(i, j int) bool { return berths[i].ID < berths[j].ID })
	for _, b := range berths {
		s.berthByID[b.ID] = b
		term := s.terminalByID[b.TerminalID]
		kind := facKind[term.FacilityID]
		switch kind {
		case domain.FacilityKindCommercial, domain.FacilityKindIndustrial:
			s.commercialBerths = append(s.commercialBerths, b)
		case domain.FacilityKindService:
			s.serviceBerths = append(s.serviceBerths, b)
		}
	}

	for _, c := range d.Cargo {
		if c.VesselID != "" {
			s.cargoByVessel[c.VesselID] = append(s.cargoByVessel[c.VesselID], c)
		}
		if c.BargeID != "" {
			s.cargoByBarge[c.BargeID] = append(s.cargoByBarge[c.BargeID], c)
		}
	}
	for k := range s.cargoByVessel {
		sort.Slice(s.cargoByVessel[k], func(i, j int) bool { return s.cargoByVessel[k][i].ID < s.cargoByVessel[k][j].ID })
	}
	for k := range s.cargoByBarge {
		sort.Slice(s.cargoByBarge[k], func(i, j int) bool { return s.cargoByBarge[k][i].ID < s.cargoByBarge[k][j].ID })
	}

	towboatsInTow := make(map[string]bool)
	tows := slices.Clone(d.Tows)
	sort.Slice(tows, func(i, j int) bool { return tows[i].ID < tows[j].ID })
	for _, t := range tows {
		s.towsByID[t.ID] = t
		towboatsInTow[t.TowboatID] = true
	}

	vessels := slices.Clone(d.Vessels)
	sort.Slice(vessels, func(i, j int) bool { return vessels[i].ID < vessels[j].ID })
	for _, v := range vessels {
		s.vessels[v.ID] = v
	}

	heap.Init(&s.pq)

	// Schedule initial arrivals staggered randomly over the first simulated day.
	for _, v := range vessels {
		offset := s.randDuration(0, 24*time.Hour)
		at := s.simStart.Add(offset)
		switch v.Kind {
		case domain.VesselKindFreighter, domain.VesselKindTanker, domain.VesselKindBulker:
			s.schedule(action{at: at, kind: actionCommercialArrive, entityID: v.ID})
		case domain.VesselKindOSV:
			s.schedule(action{at: at, kind: actionServiceArrive, entityID: v.ID})
		case domain.VesselKindTowboat:
			if !towboatsInTow[v.ID] {
				s.schedule(action{at: at, kind: actionServiceArrive, entityID: v.ID})
			}
		}
	}
	for _, t := range tows {
		offset := s.randDuration(0, 24*time.Hour)
		s.schedule(action{at: s.simStart.Add(offset), kind: actionTowArrive, entityID: t.ID})
	}

	return s
}

// Events advances the simulation to the current simulated time and returns a
// snapshot copy of all generated events in non-decreasing occurred_at order.
func (s *Simulator) Events() []domain.TrafficEvent {
	s.mu.Lock()
	defer s.mu.Unlock()

	elapsed := s.nowFunc().UTC().Sub(s.simStart)
	if elapsed < 0 {
		elapsed = 0
	}
	scaled := float64(elapsed) * s.timeScale
	var simElapsed time.Duration
	if scaled >= float64(math.MaxInt64) {
		simElapsed = math.MaxInt64
	} else {
		simElapsed = time.Duration(scaled)
	}
	s.advanceToLocked(s.simStart.Add(simElapsed))
	return slices.Clone(s.events)
}

// AdvanceTo advances the simulation to an explicit simulated timestamp and
// returns a snapshot copy of all generated events up to and including target.
func (s *Simulator) AdvanceTo(target time.Time) []domain.TrafficEvent {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.advanceToLocked(target.UTC())
	return slices.Clone(s.events)
}

func (s *Simulator) advanceToLocked(target time.Time) {
	for len(s.pq) > 0 && !s.pq[0].at.After(target) {
		a := heap.Pop(&s.pq).(action)
		s.process(a)
	}
}

func (s *Simulator) schedule(a action) {
	s.nextActionSeq++
	a.seq = s.nextActionSeq
	heap.Push(&s.pq, a)
}

func (s *Simulator) emit(e domain.TrafficEvent) {
	s.nextEventSeq++
	e.ID = fmt.Sprintf("event-%07d", s.nextEventSeq)
	e.OccurredAt = e.OccurredAt.UTC()
	s.events = append(s.events, e)
}

func (s *Simulator) randDuration(minD, maxD time.Duration) time.Duration {
	if maxD <= minD {
		return minD.Truncate(time.Second)
	}
	d := minD + time.Duration(s.rng.Int64N(int64(maxD-minD)+1))
	return d.Truncate(time.Second)
}

func (s *Simulator) vesselNeedsLNG(vesselID string) bool {
	for _, c := range s.cargoByVessel[vesselID] {
		if c.Commodity == domain.CommodityLNG {
			return true
		}
		for _, req := range c.HandlingRequirements {
			if strings.EqualFold(req, "cryogenic") {
				return true
			}
		}
	}
	return false
}

func (s *Simulator) vesselCargoIDs(vesselID string) []string {
	cargo := s.cargoByVessel[vesselID]
	if len(cargo) == 0 {
		return nil
	}
	ids := make([]string, len(cargo))
	for i, c := range cargo {
		ids[i] = c.ID
	}
	return ids
}

func (s *Simulator) towCargo(towID string) []domain.Cargo {
	tow := s.towsByID[towID]
	var out []domain.Cargo
	bargeIDs := slices.Clone(tow.BargeIDs)
	sort.Strings(bargeIDs)
	for _, bid := range bargeIDs {
		out = append(out, s.cargoByBarge[bid]...)
	}
	return out
}

func (s *Simulator) berthFitsCommercial(b domain.Berth, v domain.Vessel, needsLNG bool) bool {
	if s.lngTerminals[b.TerminalID] != needsLNG {
		return false
	}
	return b.MaxLengthM >= v.LengthM && b.MaxDraftM >= v.DraftM
}

func (s *Simulator) pickFreeCommercialBerth(v domain.Vessel, needsLNG bool) (domain.Berth, bool) {
	var free []domain.Berth
	for _, b := range s.commercialBerths {
		if _, occupied := s.berthOwner[b.ID]; occupied {
			continue
		}
		if s.berthFitsCommercial(b, v, needsLNG) {
			free = append(free, b)
		}
	}
	if len(free) == 0 {
		return domain.Berth{}, false
	}
	return free[s.rng.IntN(len(free))], true
}

func (s *Simulator) pickFreeServiceBerth(v domain.Vessel) (domain.Berth, bool) {
	var free []domain.Berth
	for _, b := range s.serviceBerths {
		if _, occupied := s.berthOwner[b.ID]; occupied {
			continue
		}
		if b.MaxLengthM >= v.LengthM && b.MaxDraftM >= v.DraftM {
			free = append(free, b)
		}
	}
	if len(free) == 0 {
		return domain.Berth{}, false
	}
	return free[s.rng.IntN(len(free))], true
}

func (s *Simulator) facilityForBerth(berthID string) string {
	b, ok := s.berthByID[berthID]
	if !ok {
		return s.anchorageFacilityID
	}
	t, ok := s.terminalByID[b.TerminalID]
	if !ok {
		return s.anchorageFacilityID
	}
	return t.FacilityID
}

func (s *Simulator) process(a action) {
	switch a.kind {
	case actionCommercialArrive:
		s.handleCommercialArrive(a)
	case actionCommercialUnloadStart:
		s.handleCommercialUnloadStart(a)
	case actionCommercialUnloadComplete:
		s.handleCommercialUnloadComplete(a)
	case actionCommercialLoadStart:
		s.handleCommercialLoadStart(a)
	case actionCommercialLoadComplete:
		s.handleCommercialLoadComplete(a)
	case actionCommercialWeatherDelay:
		s.emit(domain.TrafficEvent{
			EventType:  domain.EventTypeDelay,
			VesselID:   a.entityID,
			FacilityID: a.facID,
			BerthID:    a.berthID,
			CargoIDs:   singleID(a.cargoID),
			OccurredAt: a.at,
			Notes:      a.note,
		})
	case actionCommercialDepart:
		s.handleCommercialDepart(a)
	case actionTowArrive:
		s.handleTowArrive(a)
	case actionTowUnloadStart:
		s.handleTowUnloadStart(a)
	case actionTowUnloadComplete:
		s.handleTowUnloadComplete(a)
	case actionTowLoadStart:
		s.handleTowLoadStart(a)
	case actionTowLoadComplete:
		s.handleTowLoadComplete(a)
	case actionTowDepart:
		s.handleTowDepart(a)
	case actionServiceArrive:
		s.handleServiceArrive(a)
	case actionServiceWork:
		s.handleServiceWork(a)
	case actionServiceDepart:
		s.handleServiceDepart(a)
	}
}

func (s *Simulator) handleCommercialArrive(a action) {
	v := s.vessels[a.entityID]
	needsLNG := s.vesselNeedsLNG(v.ID)

	if berth, ok := s.pickFreeCommercialBerth(v, needsLNG); ok {
		facID := s.facilityForBerth(berth.ID)
		s.berthOwner[berth.ID] = v.ID
		s.emit(domain.TrafficEvent{
			EventType:  domain.EventTypeArrival,
			VesselID:   v.ID,
			FacilityID: facID,
			BerthID:    berth.ID,
			OccurredAt: a.at,
			Notes:      fmt.Sprintf("%s arrived at %s", v.Name, berth.Name),
		})
		s.emit(domain.TrafficEvent{
			EventType:  domain.EventTypeBerthAssign,
			VesselID:   v.ID,
			FacilityID: facID,
			BerthID:    berth.ID,
			CargoIDs:   s.vesselCargoIDs(v.ID),
			OccurredAt: a.at,
			Notes:      fmt.Sprintf("Assigned to %s", berth.Name),
		})
		s.schedule(action{
			at:       a.at.Add(s.randDuration(15*time.Minute, 60*time.Minute)),
			kind:     actionCommercialUnloadStart,
			entityID: v.ID,
			berthID:  berth.ID,
			cargoIdx: 0,
		})
		return
	}

	// No compatible berth free: wait at anchorage.
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeArrival,
		VesselID:   v.ID,
		FacilityID: s.anchorageFacilityID,
		OccurredAt: a.at,
		Notes:      fmt.Sprintf("%s arrived at anchorage", v.Name),
	})
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeAnchor,
		VesselID:   v.ID,
		FacilityID: s.anchorageFacilityID,
		OccurredAt: a.at,
		Notes:      fmt.Sprintf("%s anchored awaiting berth", v.Name),
	})
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeDelay,
		VesselID:   v.ID,
		FacilityID: s.anchorageFacilityID,
		OccurredAt: a.at,
		Notes:      fmt.Sprintf("Awaiting berth for %s", v.Name),
	})
	s.waitQueue = append(s.waitQueue, waitingVessel{vesselID: v.ID, needsLNG: needsLNG})
}

func (s *Simulator) handleCommercialUnloadStart(a action) {
	cargo := s.cargoByVessel[a.entityID]
	if a.cargoIdx >= len(cargo) {
		s.schedule(action{
			at:       a.at.Add(s.randDuration(15*time.Minute, 45*time.Minute)),
			kind:     actionCommercialLoadStart,
			entityID: a.entityID,
			berthID:  a.berthID,
			cargoIdx: 0,
		})
		return
	}
	c := cargo[a.cargoIdx]
	facID := s.facilityForBerth(a.berthID)
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeUnloadStart,
		VesselID:   a.entityID,
		FacilityID: facID,
		BerthID:    a.berthID,
		CargoIDs:   []string{c.ID},
		OccurredAt: a.at,
		Notes:      fmt.Sprintf("Unloading %s", c.Commodity),
	})
	dur := s.randDuration(2*time.Hour, 6*time.Hour)
	if s.rng.IntN(4) == 0 {
		delayDur := s.randDuration(1*time.Hour, 4*time.Hour)
		reason := weatherReasons[s.rng.IntN(len(weatherReasons))]
		s.schedule(action{
			at:       a.at.Add(dur / 2),
			kind:     actionCommercialWeatherDelay,
			entityID: a.entityID,
			berthID:  a.berthID,
			facID:    facID,
			cargoID:  c.ID,
			note:     fmt.Sprintf("Weather delay during unloading: %s", reason),
		})
		dur += delayDur
	}
	s.schedule(action{
		at:       a.at.Add(dur),
		kind:     actionCommercialUnloadComplete,
		entityID: a.entityID,
		berthID:  a.berthID,
		cargoIdx: a.cargoIdx,
	})
}

func (s *Simulator) handleCommercialUnloadComplete(a action) {
	cargo := s.cargoByVessel[a.entityID]
	c := cargo[a.cargoIdx]
	facID := s.facilityForBerth(a.berthID)
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeUnloadComplete,
		VesselID:   a.entityID,
		FacilityID: facID,
		BerthID:    a.berthID,
		CargoIDs:   []string{c.ID},
		OccurredAt: a.at,
		Notes:      fmt.Sprintf("Completed unloading %s", c.Commodity),
	})
	if a.cargoIdx+1 < len(cargo) {
		s.schedule(action{
			at:       a.at.Add(s.randDuration(15*time.Minute, 45*time.Minute)),
			kind:     actionCommercialUnloadStart,
			entityID: a.entityID,
			berthID:  a.berthID,
			cargoIdx: a.cargoIdx + 1,
		})
		return
	}
	s.schedule(action{
		at:       a.at.Add(s.randDuration(30*time.Minute, 90*time.Minute)),
		kind:     actionCommercialLoadStart,
		entityID: a.entityID,
		berthID:  a.berthID,
		cargoIdx: 0,
	})
}

func (s *Simulator) handleCommercialLoadStart(a action) {
	cargo := s.cargoByVessel[a.entityID]
	if a.cargoIdx >= len(cargo) {
		s.schedule(action{
			at:       a.at.Add(s.randDuration(30*time.Minute, 90*time.Minute)),
			kind:     actionCommercialDepart,
			entityID: a.entityID,
			berthID:  a.berthID,
		})
		return
	}
	c := cargo[a.cargoIdx]
	facID := s.facilityForBerth(a.berthID)
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeLoadStart,
		VesselID:   a.entityID,
		FacilityID: facID,
		BerthID:    a.berthID,
		CargoIDs:   []string{c.ID},
		OccurredAt: a.at,
		Notes:      fmt.Sprintf("Loading %s", c.Commodity),
	})
	dur := s.randDuration(2*time.Hour, 6*time.Hour)
	if s.rng.IntN(4) == 0 {
		delayDur := s.randDuration(1*time.Hour, 4*time.Hour)
		reason := weatherReasons[s.rng.IntN(len(weatherReasons))]
		s.schedule(action{
			at:       a.at.Add(dur / 2),
			kind:     actionCommercialWeatherDelay,
			entityID: a.entityID,
			berthID:  a.berthID,
			facID:    facID,
			cargoID:  c.ID,
			note:     fmt.Sprintf("Weather delay during loading: %s", reason),
		})
		dur += delayDur
	}
	s.schedule(action{
		at:       a.at.Add(dur),
		kind:     actionCommercialLoadComplete,
		entityID: a.entityID,
		berthID:  a.berthID,
		cargoIdx: a.cargoIdx,
	})
}

func (s *Simulator) handleCommercialLoadComplete(a action) {
	cargo := s.cargoByVessel[a.entityID]
	c := cargo[a.cargoIdx]
	facID := s.facilityForBerth(a.berthID)
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeLoadComplete,
		VesselID:   a.entityID,
		FacilityID: facID,
		BerthID:    a.berthID,
		CargoIDs:   []string{c.ID},
		OccurredAt: a.at,
		Notes:      fmt.Sprintf("Completed loading %s", c.Commodity),
	})
	if a.cargoIdx+1 < len(cargo) {
		s.schedule(action{
			at:       a.at.Add(s.randDuration(15*time.Minute, 45*time.Minute)),
			kind:     actionCommercialLoadStart,
			entityID: a.entityID,
			berthID:  a.berthID,
			cargoIdx: a.cargoIdx + 1,
		})
		return
	}
	s.schedule(action{
		at:       a.at.Add(s.randDuration(30*time.Minute, 90*time.Minute)),
		kind:     actionCommercialDepart,
		entityID: a.entityID,
		berthID:  a.berthID,
	})
}

func (s *Simulator) handleCommercialDepart(a action) {
	facID := s.facilityForBerth(a.berthID)
	v := s.vessels[a.entityID]
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeDeparture,
		VesselID:   a.entityID,
		FacilityID: facID,
		BerthID:    a.berthID,
		CargoIDs:   s.vesselCargoIDs(a.entityID),
		OccurredAt: a.at,
		Notes:      fmt.Sprintf("%s departed for sea voyage", v.Name),
	})
	delete(s.berthOwner, a.berthID)

	// Dispatch the first compatible queued vessel to the newly freed berth.
	berth := s.berthByID[a.berthID]
	for i, w := range s.waitQueue {
		wv := s.vessels[w.vesselID]
		if s.berthFitsCommercial(berth, wv, w.needsLNG) {
			s.waitQueue = append(s.waitQueue[:i], s.waitQueue[i+1:]...)
			s.berthOwner[berth.ID] = wv.ID
			s.emit(domain.TrafficEvent{
				EventType:  domain.EventTypeBerthAssign,
				VesselID:   wv.ID,
				FacilityID: facID,
				BerthID:    berth.ID,
				CargoIDs:   s.vesselCargoIDs(wv.ID),
				OccurredAt: a.at,
				Notes:      fmt.Sprintf("Assigned from anchorage to %s", berth.Name),
			})
			s.schedule(action{
				at:       a.at.Add(s.randDuration(15*time.Minute, 45*time.Minute)),
				kind:     actionCommercialUnloadStart,
				entityID: wv.ID,
				berthID:  berth.ID,
				cargoIdx: 0,
			})
			break
		}
	}

	// Return after 1.5-5 simulated days at sea.
	seaTime := s.randDuration(36*time.Hour, 120*time.Hour)
	s.schedule(action{
		at:       a.at.Add(seaTime),
		kind:     actionCommercialArrive,
		entityID: a.entityID,
	})
}

func (s *Simulator) handleTowArrive(a action) {
	tow := s.towsByID[a.entityID]
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeArrival,
		TowID:      tow.ID,
		VesselID:   tow.TowboatID,
		FacilityID: s.anchorageFacilityID,
		OccurredAt: a.at,
		Notes:      fmt.Sprintf("%s arrived at anchorage", tow.Name),
	})
	s.schedule(action{
		at:       a.at.Add(s.randDuration(15*time.Minute, 45*time.Minute)),
		kind:     actionTowUnloadStart,
		entityID: tow.ID,
		cargoIdx: 0,
	})
}

func (s *Simulator) handleTowUnloadStart(a action) {
	cargo := s.towCargo(a.entityID)
	if a.cargoIdx >= len(cargo) {
		s.schedule(action{
			at:       a.at.Add(s.randDuration(15*time.Minute, 45*time.Minute)),
			kind:     actionTowLoadStart,
			entityID: a.entityID,
			cargoIdx: 0,
		})
		return
	}
	tow := s.towsByID[a.entityID]
	c := cargo[a.cargoIdx]
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeUnloadStart,
		TowID:      tow.ID,
		VesselID:   tow.TowboatID,
		BargeID:    c.BargeID,
		FacilityID: s.anchorageFacilityID,
		CargoIDs:   []string{c.ID},
		OccurredAt: a.at,
		Notes:      fmt.Sprintf("Unloading barge %s (%s)", c.BargeID, c.Commodity),
	})
	s.schedule(action{
		at:       a.at.Add(s.randDuration(1*time.Hour, 4*time.Hour)),
		kind:     actionTowUnloadComplete,
		entityID: tow.ID,
		cargoIdx: a.cargoIdx,
	})
}

func (s *Simulator) handleTowUnloadComplete(a action) {
	tow := s.towsByID[a.entityID]
	cargo := s.towCargo(a.entityID)
	c := cargo[a.cargoIdx]
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeUnloadComplete,
		TowID:      tow.ID,
		VesselID:   tow.TowboatID,
		BargeID:    c.BargeID,
		FacilityID: s.anchorageFacilityID,
		CargoIDs:   []string{c.ID},
		OccurredAt: a.at,
		Notes:      fmt.Sprintf("Completed unloading barge %s (%s)", c.BargeID, c.Commodity),
	})
	if a.cargoIdx+1 < len(cargo) {
		s.schedule(action{
			at:       a.at.Add(s.randDuration(15*time.Minute, 45*time.Minute)),
			kind:     actionTowUnloadStart,
			entityID: tow.ID,
			cargoIdx: a.cargoIdx + 1,
		})
		return
	}
	s.schedule(action{
		at:       a.at.Add(s.randDuration(30*time.Minute, 60*time.Minute)),
		kind:     actionTowLoadStart,
		entityID: tow.ID,
		cargoIdx: 0,
	})
}

func (s *Simulator) handleTowLoadStart(a action) {
	cargo := s.towCargo(a.entityID)
	if a.cargoIdx >= len(cargo) {
		s.schedule(action{
			at:       a.at.Add(s.randDuration(30*time.Minute, 60*time.Minute)),
			kind:     actionTowDepart,
			entityID: a.entityID,
		})
		return
	}
	tow := s.towsByID[a.entityID]
	c := cargo[a.cargoIdx]
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeLoadStart,
		TowID:      tow.ID,
		VesselID:   tow.TowboatID,
		BargeID:    c.BargeID,
		FacilityID: s.anchorageFacilityID,
		CargoIDs:   []string{c.ID},
		OccurredAt: a.at,
		Notes:      fmt.Sprintf("Loading barge %s (%s)", c.BargeID, c.Commodity),
	})
	s.schedule(action{
		at:       a.at.Add(s.randDuration(1*time.Hour, 4*time.Hour)),
		kind:     actionTowLoadComplete,
		entityID: tow.ID,
		cargoIdx: a.cargoIdx,
	})
}

func (s *Simulator) handleTowLoadComplete(a action) {
	tow := s.towsByID[a.entityID]
	cargo := s.towCargo(a.entityID)
	c := cargo[a.cargoIdx]
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeLoadComplete,
		TowID:      tow.ID,
		VesselID:   tow.TowboatID,
		BargeID:    c.BargeID,
		FacilityID: s.anchorageFacilityID,
		CargoIDs:   []string{c.ID},
		OccurredAt: a.at,
		Notes:      fmt.Sprintf("Completed loading barge %s (%s)", c.BargeID, c.Commodity),
	})
	if a.cargoIdx+1 < len(cargo) {
		s.schedule(action{
			at:       a.at.Add(s.randDuration(15*time.Minute, 45*time.Minute)),
			kind:     actionTowLoadStart,
			entityID: tow.ID,
			cargoIdx: a.cargoIdx + 1,
		})
		return
	}
	s.schedule(action{
		at:       a.at.Add(s.randDuration(30*time.Minute, 60*time.Minute)),
		kind:     actionTowDepart,
		entityID: tow.ID,
	})
}

func (s *Simulator) handleTowDepart(a action) {
	tow := s.towsByID[a.entityID]
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeDeparture,
		TowID:      tow.ID,
		VesselID:   tow.TowboatID,
		FacilityID: s.anchorageFacilityID,
		OccurredAt: a.at,
		Notes:      fmt.Sprintf("%s departed anchorage", tow.Name),
	})
	s.schedule(action{
		at:       a.at.Add(s.randDuration(36*time.Hour, 120*time.Hour)),
		kind:     actionTowArrive,
		entityID: tow.ID,
	})
}

func (s *Simulator) handleServiceArrive(a action) {
	v := s.vessels[a.entityID]
	berthID := ""
	facID := s.serviceFacilityID
	if berth, ok := s.pickFreeServiceBerth(v); ok {
		berthID = berth.ID
		facID = s.facilityForBerth(berth.ID)
		s.berthOwner[berthID] = v.ID
	}
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeArrival,
		VesselID:   v.ID,
		FacilityID: facID,
		BerthID:    berthID,
		OccurredAt: a.at,
		Notes:      fmt.Sprintf("%s arrived at service dock", v.Name),
	})
	s.schedule(action{
		at:       a.at.Add(s.randDuration(15*time.Minute, 45*time.Minute)),
		kind:     actionServiceWork,
		entityID: v.ID,
		berthID:  berthID,
		facID:    facID,
	})
}

func (s *Simulator) handleServiceWork(a action) {
	note := serviceNotes[s.rng.IntN(len(serviceNotes))]
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeService,
		VesselID:   a.entityID,
		FacilityID: a.facID,
		BerthID:    a.berthID,
		OccurredAt: a.at,
		Notes:      note,
	})
	s.schedule(action{
		at:       a.at.Add(s.randDuration(2*time.Hour, 8*time.Hour)),
		kind:     actionServiceDepart,
		entityID: a.entityID,
		berthID:  a.berthID,
		facID:    a.facID,
	})
}

func (s *Simulator) handleServiceDepart(a action) {
	v := s.vessels[a.entityID]
	s.emit(domain.TrafficEvent{
		EventType:  domain.EventTypeDeparture,
		VesselID:   v.ID,
		FacilityID: a.facID,
		BerthID:    a.berthID,
		OccurredAt: a.at,
		Notes:      fmt.Sprintf("%s departed service dock", v.Name),
	})
	if a.berthID != "" {
		delete(s.berthOwner, a.berthID)
	}
	s.schedule(action{
		at:       a.at.Add(s.randDuration(24*time.Hour, 72*time.Hour)),
		kind:     actionServiceArrive,
		entityID: v.ID,
	})
}

func singleID(id string) []string {
	if id == "" {
		return nil
	}
	return []string{id}
}
