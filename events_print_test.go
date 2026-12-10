package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/busapi"
)

func (e toldEvent) recorded() printRecordedEvent {
	got, _ := e.data.(printRecordedEvent)
	return got
}

// printEventModule is energyModule with an emitter and one price, 0.3 a kWh.
func printEventModule(t *testing.T) (*module, *testClock, DeviceConfig, *emitFake) {
	t.Helper()
	m, clock, cfg := energyModule(t, energyStart)
	changeEnergy(m, func(s *EnergySettings) { s.Tariffs = []Tariff{{Price: 0.3}} })
	events := &emitFake{}
	m.events = events
	return m, clock, cfg, events
}

// A print is told once, after it is in the print store, with the figures and
// the cost of its row on the Energy tab.
func TestAFinishedPrintIsToldWithItsRow(t *testing.T) {
	m, clock, cfg, events := printEventModule(t)
	tick(m, clock, cfg, idlePrinter, 0)
	safety := printingPrinter
	safety.DeviceName = "Mk4 in the hall"
	for range 3 {
		tick(m, clock, cfg, safety, 5*time.Second)
	}
	closing := idlePrinter
	closing.DeviceName = "Mk4 in the hall"
	tick(m, clock, cfg, closing, 5*time.Second)

	// Closed, but not yet in the store: nothing is told.
	m.tellRecordedPrints(context.Background())
	if told := events.told(); len(told) != 0 {
		t.Fatalf("a print not yet written was told: %+v", told)
	}

	mustSave(t, m)
	m.tellRecordedPrints(context.Background())
	told := events.told()
	if len(told) != 1 || told[0].endpoint != endpointPrintRecorded || told[0].key != "p1" {
		t.Fatalf("told %+v, want one print_recorded for p1", told)
	}
	got := told[0].recorded()
	row := reportOf(t, m, "month", "", "", "p1").Prints[0]
	if got.DeviceID != "p1" || got.DeviceName != "Mk4 in the hall" || got.JobID != row.JobID || got.FileName != row.FileName ||
		got.Outcome != row.Outcome || got.DurationSec != row.DurationSec || got.EnergyWh != row.EnergyWh ||
		got.MeteredSec != row.MeteredSec || got.EndEstimated != row.EndEstimated ||
		!got.StartedAt.Equal(row.StartedAt) || !got.EndedAt.Equal(row.EndedAt) {
		t.Fatalf("event %+v does not match the row %+v", got, row)
	}
	if got.Cost == nil || row.Cost == nil || *got.Cost != *row.Cost || got.Currency != "EUR" {
		t.Fatalf("cost %v %q, the row says %v", got.Cost, got.Currency, row.Cost)
	}

	// Nothing more on the next tick.
	m.tellRecordedPrints(context.Background())
	if n := len(events.told()); n != 1 {
		t.Fatalf("told %d events after a second tick, want 1", n)
	}
}

// A print whose end is found twice is one print in the store, and one event.
func TestAPrintFinalizedTwiceIsToldOnce(t *testing.T) {
	m, _, _, events := printEventModule(t)
	started := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	queuePrint(m, "p1", printRecord("a.gcode", started, time.Hour, 50))
	mustSave(t, m)
	queuePrint(m, "p1", printRecord("a.gcode", started, 2*time.Hour, 60))
	mustSave(t, m)
	m.tellRecordedPrints(context.Background())
	told := events.told()
	if len(told) != 1 || told[0].recorded().EnergyWh != 50 {
		t.Fatalf("told %+v, want the first copy once", told)
	}
}

// Without a price the cost is null, and the payload still says so.
func TestAPrintWithoutAPriceHasANullCost(t *testing.T) {
	m, _, _, events := printEventModule(t)
	changeEnergy(m, func(s *EnergySettings) { s.Tariffs = nil })
	queuePrint(m, "p1", printRecord("a.gcode", time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC), time.Hour, 50))
	mustSave(t, m)
	m.tellRecordedPrints(context.Background())
	told := events.told()
	if len(told) != 1 || told[0].recorded().Cost != nil {
		t.Fatalf("told %+v, want one event with no cost", told)
	}
	raw, err := json.Marshal(told[0].data)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"cost":null`) {
		t.Fatalf("payload %s has no null cost", raw)
	}
}

// An endpoint the operator did not approve keeps nothing and prices nothing.
func TestAnUnapprovedPrintEventKeepsNothing(t *testing.T) {
	m, _, _, events := printEventModule(t)
	events.answers = map[string]error{endpointPrintRecorded: busapi.ErrNoEndpoint}
	start := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	queuePrint(m, "p1", printRecord("a.gcode", start, time.Hour, 50))
	mustSave(t, m)
	m.tellRecordedPrints(context.Background())
	if events.asked() != 1 {
		t.Fatalf("asked %d times, want 1", events.asked())
	}
	queuePrint(m, "p1", printRecord("b.gcode", start.Add(2*time.Hour), time.Hour, 50))
	mustSave(t, m)
	m.mu.RLock()
	kept := len(m.energy.recorded)
	m.mu.RUnlock()
	if kept != 0 {
		t.Fatalf("%d prints are kept for an endpoint that goes nowhere", kept)
	}
	m.tellRecordedPrints(context.Background())
	if events.asked() != 1 {
		t.Fatalf("asked %d times after the endpoint was refused, want 1", events.asked())
	}
}

// With no emitter, a flush keeps nothing for the event.
func TestNoEmitterKeepsNoRecordedPrints(t *testing.T) {
	m, _, _ := energyModule(t, energyStart)
	queuePrint(m, "p1", printRecord("a.gcode", time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC), time.Hour, 50))
	mustSave(t, m)
	m.mu.RLock()
	kept := len(m.energy.recorded)
	m.mu.RUnlock()
	if kept != 0 {
		t.Fatalf("%d prints are kept with no emitter", kept)
	}
	m.tellRecordedPrints(context.Background())
}
