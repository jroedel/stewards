// Package rachio reads the Rachio controller's webhooks: what a JSON body
// from Rachio's cloud means, as a wateringbus.Event.
//
// This is the only place that knows Rachio's field names, so a change on
// Rachio's side is a change here and nowhere else, and wateringbus.Rederive
// can carry it back over every event already stored. It is in
// business/domain/watering/sources rather than foundation/ because "zone"
// and "run" are the garden's words; foundation knows none.
//
// The shapes are the ones the Fathers' controller sent to the Google Sheet
// that received them before this app did, 2,660 of them in fourteen kinds
// between June and December 2026. Only two carry water: a zone completing
// its run and a zone stopped early, each with the flow meter's gallons and
// the run's own start and end. A cycle-and-soak schedule sends one of those
// per cycle. Zone starting, soaking, schedule and weather-skip events carry
// nothing to count, and are kept raw only.
package rachio

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jroedel/stewards/business/domain/watering/wateringbus"
)

// body is the part of a webhook read here. Every field is optional on the
// wire; what is missing is decided below, not by the decoder.
type body struct {
	ID         string `json:"id"`
	DeviceID   string `json:"deviceId"`
	ExternalID string `json:"externalId"`
	Type       string `json:"type"`
	SubType    string `json:"subType"`
	Timestamp  string `json:"timestamp"`

	// MQTTTimestamp is when Rachio's cloud got the message from the
	// controller, in Unix milliseconds. See occurred.
	MQTTTimestamp int64 `json:"mqttTimestamp"`

	ZoneNumber int    `json:"zoneNumber"`
	ZoneID     string `json:"zoneId"`
	ZoneName   string `json:"zoneName"`

	// Duration is the run's seconds, for a run with no start of its own.
	Duration float64 `json:"duration"`

	// FlowVolume is the gallons in every event seen; Rachio's current
	// documentation calls it flowVolumeG, so both are read.
	FlowVolume  *float64 `json:"flowVolume"`
	FlowVolumeG *float64 `json:"flowVolumeG"`

	ZoneRunStatus *struct {
		StartTime     string `json:"startTime"`
		EndTime       string `json:"endTime"`
		ExecutionType string `json:"executionType"`
	} `json:"zoneRunStatus"`

	FlowMeasurementResult *struct {
		Status string `json:"status"`
	} `json:"flowMeasurementResult"`

	Network *struct {
		RSSI int `json:"rssi"`
	} `json:"network"`
}

// ErrNotAnEvent is a body that is not a Rachio event at all.
var ErrNotAnEvent = errors.New("the body is not a Rachio event")

// Parse reads one webhook body. An event of a kind that carries neither a
// run nor a status is not an error: it comes back with both nil, to be kept
// raw.
func Parse(raw []byte) (wateringbus.Event, error) {
	var b body
	if err := json.Unmarshal(raw, &b); err != nil {
		return wateringbus.Event{}, fmt.Errorf("%w: %v", ErrNotAnEvent, err)
	}

	if b.ID == "" || b.DeviceID == "" {
		return wateringbus.Event{}, fmt.Errorf("%w: it has no id or no deviceId", ErrNotAnEvent)
	}

	e := wateringbus.Event{
		ID: b.ID, Device: b.DeviceID, Tag: b.ExternalID,
		Type: b.Type, SubType: b.SubType,
		OccurredAt: occurred(b),
		Raw:        raw,
	}

	switch {
	case b.Type == "ZONE_STATUS" && (b.SubType == "ZONE_COMPLETED" || b.SubType == "ZONE_STOPPED"):
		e.Run = run(b, e.OccurredAt)
	case b.Type == "ZONE_STATUS" && b.SubType == "ZONE_STARTED":
		e.Start = start(b, e.OccurredAt)
	case b.Type == "DEVICE_STATUS":
		e.Status = status(b, e.OccurredAt)
	}

	e.Heard = heard(b)

	return e, nil
}

// heard is whether the event comes from the controller reaching the cloud,
// rather than from the cloud about it. Zones and schedules are run by the
// controller and reported by it; ONLINE and a cold reboot are it calling
// in. OFFLINE and the day-offline notice are the cloud noticing silence,
// and a weather skip is the cloud's own decision, made whether or not the
// controller is listening. Anything not named here -- a rain delay, a kind
// not yet seen -- is not taken as a sign of life.
func heard(b body) bool {
	switch b.Type {
	case "ZONE_STATUS", "SCHEDULE_STATUS":
		return true
	case "DEVICE_STATUS":
		return b.SubType == "ONLINE" || b.SubType == "COLD_REBOOT"
	}

	return false
}

func run(b body, at time.Time) *wateringbus.Run {
	r := &wateringbus.Run{
		Device: b.DeviceID, Zone: b.ZoneNumber, ZoneID: b.ZoneID, ZoneName: b.ZoneName,
		Ended: wateringbus.Completed,
	}

	if b.SubType == "ZONE_STOPPED" {
		r.Ended = wateringbus.Stopped
	}

	switch {
	case b.FlowVolume != nil:
		r.Gallons, r.Measured = *b.FlowVolume, true
	case b.FlowVolumeG != nil:
		r.Gallons, r.Measured = *b.FlowVolumeG, true
	}

	if f := b.FlowMeasurementResult; f != nil {
		r.FlowStatus = f.Status
	}

	// The run's own start and end are in zoneRunStatus, to the
	// millisecond. Without them, it ended when the event says and began
	// its duration before.
	r.End = at
	if z := b.ZoneRunStatus; z != nil {
		r.Execution = z.ExecutionType
		r.Start = when(z.StartTime)

		if end := when(z.EndTime); !end.IsZero() {
			r.End = end
		}
	}

	if r.Start.IsZero() && !r.End.IsZero() {
		r.Start = r.End.Add(-time.Duration(b.Duration * float64(time.Second)))
	}

	return r
}

// start is a ZONE_STARTED event: the zone, when it began and when it was set
// to stop, from zoneRunStatus where it has them.
func start(b body, at time.Time) *wateringbus.Start {
	s := &wateringbus.Start{Zone: b.ZoneNumber, ZoneID: b.ZoneID, ZoneName: b.ZoneName, At: at}

	if z := b.ZoneRunStatus; z != nil {
		if t := when(z.StartTime); !t.IsZero() {
			s.At = t
		}

		s.PlannedEnd = when(z.EndTime)
	}

	if s.PlannedEnd.IsZero() {
		s.PlannedEnd = s.At.Add(time.Duration(b.Duration * float64(time.Second)))
	}

	return s
}

// status is a DEVICE_STATUS event as a change of state. The notice Rachio
// sends after a day offline is not a change -- the controller went offline a
// day before, and that event was the change -- so it is kept raw only, and
// "offline since" stays the moment it went.
func status(b body, at time.Time) *wateringbus.Status {
	var state wateringbus.State

	switch b.SubType {
	case "ONLINE":
		state = wateringbus.Online
	case "OFFLINE":
		state = wateringbus.Offline
	case "COLD_REBOOT":
		state = wateringbus.Rebooted
	default:
		return nil
	}

	s := &wateringbus.Status{Device: b.DeviceID, State: state, At: at}
	if b.Network != nil {
		s.RSSI = b.Network.RSSI
	}

	return s
}

// occurred is when the event happened. mqttTimestamp when there is one, and
// timestamp only when there is not (a weather skip, which the cloud writes
// without hearing from the controller).
//
// Not timestamp first, because on an OFFLINE it is not the drop: in the
// sheet's log an OFFLINE's timestamp was a median of 5.9 hours, and up to
// eight days, before the event arrived, and in half of them it equals the
// stamp of the ONLINE that began the session it ends. mqttTimestamp matched
// the arrival to the minute on every OFFLINE, ONLINE and run. The drop was
// confirmed against the access point's own log: an OFFLINE stamped with its
// session's start arrived when the controller's Wi-Fi dropped.
func occurred(b body) time.Time {
	if b.MQTTTimestamp > 0 {
		return time.UnixMilli(b.MQTTTimestamp).UTC()
	}

	return when(b.Timestamp)
}

// when reads Rachio's times, which come with and without fractions of a
// second and, in weather events, to the nanosecond. Zero when absent or
// unreadable.
func when(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}

	return t.UTC()
}
