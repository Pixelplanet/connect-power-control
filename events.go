package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/busapi"
	"github.com/prusa3d/prusa-connect/sdk/wirerpc"
)

// The extension tells the host's event stream four things: a printer was
// turned off by itself, such a turn-off failed, a plug or its broker went
// away while its printer was printing, and a print's energy record closed. The host gives each the type
// module.yaml names for its endpoint, and the operator's own webhook or MQTT
// sink delivers it. The extension itself sends nothing anywhere.
//
// A host that does not serve the call, and an operator who did not approve
// the endpoints, are both the normal case: nothing is told then, nothing is
// logged, and nothing else changes.

const (
	endpointAutoOffDone   = "auto_off_done"
	endpointAutoOffFailed = "auto_off_failed"
	endpointPlugLost      = "plug_lost"
	endpointPrintRecorded = "print_recorded"

	// maxRecordedQueue bounds the prints waiting for print.recorded. A flush
	// adds what it wrote and the next tick tells it, so the queue is short
	// unless the tick does not run.
	maxRecordedQueue = 64

	// emitTimeout bounds one event, so a host that does not answer cannot
	// hold up the tick.
	emitTimeout = 2 * time.Second
	// plugLostAfter is how long a plug or its broker must be away during a
	// print before that is told.
	plugLostAfter = 60 * time.Second

	reasonPrintFinished = "print_finished"
	reasonIdle          = "idle"

	causePlugOffline   = "plug_offline"
	causeBrokerOffline = "broker_offline"
)

// eventEmitter is the Emit of busapi.Client.
type eventEmitter interface {
	Emit(ctx context.Context, endpoint, key string, data any) error
}

// autoOffEvent is the payload of auto_off.done and auto_off.failed. It names
// the printer and never a plug's address, topic or entity.
type autoOffEvent struct {
	DeviceID   string `json:"device_id"`
	DeviceName string `json:"device_name,omitempty"`
	JobID      string `json:"job_id,omitempty"`
	// Reason is print_finished or idle.
	Reason string `json:"reason"`
	// Error is why the turn-off failed, with addresses and secrets taken out.
	Error string `json:"error,omitempty"`
}

// plugLostEvent is the payload of plug.lost.
type plugLostEvent struct {
	DeviceID   string `json:"device_id"`
	DeviceName string `json:"device_name,omitempty"`
	JobID      string `json:"job_id,omitempty"`
	Driver     string `json:"driver"`
	// Cause is plug_offline or broker_offline.
	Cause string `json:"cause"`
}

// printRecordedEvent is the payload of print.recorded: the row of the
// Prints table on the Energy tab, told once when the print's record closes.
type printRecordedEvent struct {
	DeviceID    string    `json:"device_id"`
	DeviceName  string    `json:"device_name,omitempty"`
	JobID       string    `json:"job_id,omitempty"`
	FileName    string    `json:"file_name"`
	Outcome     string    `json:"outcome"`
	StartedAt   time.Time `json:"started_at"`
	EndedAt     time.Time `json:"ended_at"`
	DurationSec int       `json:"duration_sec"`
	EnergyWh    float64   `json:"energy_wh"`
	// Cost is null with no price, and for a print with no reading.
	Cost     *float64 `json:"cost"`
	Currency string   `json:"currency"`
	// MeteredSec is how long the plug was on with a reading during the print.
	MeteredSec int `json:"metered_sec"`
	// EndEstimated says the print ended while nothing was sampled, so its end
	// is the last sample before that time.
	EndEstimated bool `json:"end_estimated"`
}

// eventKey is the routing key of an event: the printer's id where the host
// takes it as one, else none.
func eventKey(deviceID string) string {
	if len(deviceID) > busapi.MaxKeyBytes {
		return ""
	}
	for i := range len(deviceID) {
		if deviceID[i] <= ' ' || deviceID[i] == 0x7f {
			return ""
		}
	}
	return deviceID
}

// emitEvent tells the host's event stream one thing. It never fails for its
// caller: an event that cannot be told is dropped. The caller does not hold
// m.mu.
func (m *module) emitEvent(ctx context.Context, endpoint, deviceID string, data any) {
	if !m.eventMayBeTold(endpoint) {
		return
	}

	emitCtx, cancel := context.WithTimeout(ctx, emitTimeout)
	defer cancel()
	err := m.events.Emit(emitCtx, endpoint, eventKey(deviceID), data)
	if err == nil {
		return
	}

	// The host serves no bus.emit: an older core, or an install where no
	// event was approved. Nothing is tried again in this run.
	if refused, ok := errors.AsType[*wirerpc.Error](err); ok && refused.Code == wirerpc.CodeMethodNotFound {
		m.eventsOff.Store(true)
		return
	}
	// The operator approved other events and not this one.
	if errors.Is(err, busapi.ErrNoEndpoint) {
		m.eventOff.Store(endpoint, true)
		return
	}
	// Anything else is of the moment. This event is dropped, and said once.
	if _, logged := m.eventLogged.LoadOrStore(endpoint, true); !logged {
		fmt.Fprintf(os.Stderr, "%s: the event %s was not told to the server: %v\n", logName, endpoint, err)
	}
}

// eventMayBeTold is false where an event of this endpoint is known to go
// nowhere: no emitter, a host that serves no bus.emit, or an endpoint the
// operator did not approve.
func (m *module) eventMayBeTold(endpoint string) bool {
	if m.events == nil || m.eventsOff.Load() {
		return false
	}
	_, off := m.eventOff.Load(endpoint)
	return !off
}

// keepRecordedPrints keeps the prints a flush added to the print store, for
// print.recorded. A print is in the store, and so in the Prints table, before
// it is told. The caller does not hold m.mu.
func (m *module) keepRecordedPrints(added []pendingPrint) {
	if len(added) == 0 || !m.eventMayBeTold(endpointPrintRecorded) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	q := append(m.energy.recorded, added...)
	if over := len(q) - maxRecordedQueue; over > 0 {
		q = q[over:]
	}
	m.energy.recorded = q
}

// tellRecordedPrints tells print.recorded for each print a flush added to
// the print store, priced by the rule of the Energy tab. The caller holds no
// lock.
func (m *module) tellRecordedPrints(ctx context.Context) {
	m.mu.Lock()
	queued := m.energy.recorded
	m.energy.recorded = nil
	m.mu.Unlock()

	for _, p := range queued {
		if !m.eventMayBeTold(endpointPrintRecorded) {
			return
		}
		rec := p.Record
		if rec.EndedAt == nil {
			continue
		}
		costs, _, currency := m.priceRecords(p.DeviceID, m.clock(), []pricedSpan{{
			started: rec.StartedAt, ended: *rec.EndedAt, energyWh: rec.EnergyWh,
			skip: rec.EnergyWh <= 0 && rec.MeteredSec <= 0,
		}})
		m.emitEvent(ctx, endpointPrintRecorded, p.DeviceID, printRecordedEvent{
			DeviceID:     p.DeviceID,
			DeviceName:   p.DeviceName,
			JobID:        clip(rec.JobID),
			FileName:     clip(rec.FileName),
			Outcome:      clip(rec.Outcome),
			StartedAt:    rec.StartedAt.UTC(),
			EndedAt:      rec.EndedAt.UTC(),
			DurationSec:  rec.DurationSec,
			EnergyWh:     round3(rec.EnergyWh),
			Cost:         costs[0],
			Currency:     currency,
			MeteredSec:   int(math.Round(rec.MeteredSec)),
			EndEstimated: rec.EndEstimated,
		})
	}
}

// lostWatch follows one printer's plug through a print.
type lostWatch struct {
	// printing says the printer was printing when it was last connected.
	printing bool
	jobID    string
	// since is from when the plug or its broker is away, and sent that this
	// print's event was told.
	since time.Time
	sent  bool
}

// plugLostDue follows a printer's plug for one tick. It answers true once per
// print, when the plug or its broker has been away for plugLostAfter while
// the printer prints. A printer that is away itself keeps what it last said:
// a print does not stop because Connect lost sight of it.
func (m *module) plugLostDue(deviceID string, cfg DeviceConfig, safety printerSafety, now time.Time) (cause string, due bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	watch := m.lost[deviceID]
	if safety.Connected {
		if !safety.printing() {
			delete(m.lost, deviceID)
			return "", false
		}
		if watch == nil {
			watch = &lostWatch{}
			m.lost[deviceID] = watch
		}
		if safety.JobID != "" && watch.jobID != "" && safety.JobID != watch.jobID {
			*watch = lostWatch{}
		}
		watch.printing = true
		if safety.JobID != "" {
			watch.jobID = safety.JobID
		}
	}
	if watch == nil || !watch.printing {
		return "", false
	}

	plug := m.plugs[cfg.plugKey()]
	switch {
	case plug != nil && plug.Online != nil && !*plug.Online:
		cause = causePlugOffline
	case cfg.usesMQTT() && m.settings().mqttConfigured() && !m.mqttUp:
		cause = causeBrokerOffline
	default:
		watch.since = time.Time{}
		return "", false
	}

	if watch.since.IsZero() {
		watch.since = now
	}
	if watch.sent || now.Sub(watch.since) < plugLostAfter {
		return "", false
	}
	watch.sent = true
	return cause, true
}
