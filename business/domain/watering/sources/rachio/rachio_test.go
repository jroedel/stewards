package rachio_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jroedel/stewards/business/domain/watering/sources/rachio"
	"github.com/jroedel/stewards/business/domain/watering/wateringbus"
)

// The fourteen kinds of event the Fathers' controller sent the Google Sheet
// between June and December 2026, cut down to the fields that matter here
// plus a few that do not, so the decoder is seen to ignore them. Every id,
// name and time is invented; the real payloads carry the property's address
// and its Wi-Fi network, and none of them is copied.
const device = "00000000-0000-4000-8000-0000000000d1"

func event(id, typ, sub, more string) string {
	return `{"id":"` + id + `","deviceId":"` + device + `","externalId":"stewards","type":"` + typ +
		`","subType":"` + sub + `","eventType":"X","timestamp":"2026-07-10T10:59:23Z","icon":"SCHEDULE"` + more + `}`
}

const zoneRun = `,"zoneNumber":3,"zoneId":"zone-3","zoneName":"Example bed","duration":470,"sequence":1234,
 "zoneRunStatus":{"startTime":"2026-07-10T10:51:32.149Z","endTime":"2026-07-10T10:59:22.000Z","duration":470,"zoneNumber":3,"executionType":"SCHEDULED"}`

func TestEveryKindTheControllerSends(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		run    *wateringbus.Run
		status *wateringbus.Status
	}{
		"a zone completing its run": {
			body: event("e1", "ZONE_STATUS", "ZONE_COMPLETED", zoneRun+`,"flowVolume":80.5,"flowMeasurementResult":{"flowMeterUsed":true,"status":"FLOW_POSITIVE_READING"}`),
			run: &wateringbus.Run{
				Device: device, Zone: 3, ZoneID: "zone-3", ZoneName: "Example bed",
				Start:   time.Date(2026, 7, 10, 10, 51, 32, 149e6, time.UTC),
				End:     time.Date(2026, 7, 10, 10, 59, 22, 0, time.UTC),
				Gallons: 80.5, Measured: true, Ended: wateringbus.Completed, Execution: "SCHEDULED", FlowStatus: "FLOW_POSITIVE_READING",
			},
		},
		"a zone stopped early": {
			body: event("e2", "ZONE_STATUS", "ZONE_STOPPED", zoneRun+`,"flowVolume":11.25`),
			run: &wateringbus.Run{
				Device: device, Zone: 3, ZoneID: "zone-3", ZoneName: "Example bed",
				Start:   time.Date(2026, 7, 10, 10, 51, 32, 149e6, time.UTC),
				End:     time.Date(2026, 7, 10, 10, 59, 22, 0, time.UTC),
				Gallons: 11.25, Measured: true, Ended: wateringbus.Stopped, Execution: "SCHEDULED",
			},
		},

		// Nothing to count in any of these; each is kept raw only.
		"a zone starting":        {body: event("e3", "ZONE_STATUS", "ZONE_STARTED", zoneRun+`,"flowVolume":0.0`)},
		"a soak starting":        {body: event("e4", "ZONE_STATUS", "ZONE_CYCLING", `,"zoneNumber":-9`)},
		"a soak finishing":       {body: event("e5", "ZONE_STATUS", "ZONE_CYCLING_COMPLETED", `,"zoneNumber":-9`)},
		"a schedule starting":    {body: event("e6", "SCHEDULE_STATUS", "SCHEDULE_STARTED", `,"scheduleName":"Quick Run"`)},
		"a schedule completing":  {body: event("e7", "SCHEDULE_STATUS", "SCHEDULE_COMPLETED", `,"scheduleName":"Quick Run"`)},
		"a schedule stopped":     {body: event("e8", "SCHEDULE_STATUS", "SCHEDULE_STOPPED", `,"scheduleName":"Quick Run"`)},
		"a skip for rain":        {body: event("e9", "WEATHER_INTELLIGENCE", "WEATHER_INTELLIGENCE_SKIP", `,"observed":29.3`)},
		"a skip for the climate": {body: event("e10", "WEATHER_INTELLIGENCE", "WEATHER_INTELLIGENCE_CLIMATE_SKIP", `,"threshold":0.0`)},

		// A day offline is a reminder, not a change: the change was the
		// OFFLINE event a day before.
		"a day offline": {body: event("e11", "DEVICE_STATUS", "OFFLINE_NOTIFICATION", `,"heartbeatDate":"2026-07-09T10:00:00Z"`)},

		"going offline": {
			body:   event("e12", "DEVICE_STATUS", "OFFLINE", `,"connectId":1`),
			status: &wateringbus.Status{Device: device, State: wateringbus.Offline, At: time.Date(2026, 7, 10, 10, 59, 23, 0, time.UTC)},
		},
		"coming back online": {
			body:   event("e13", "DEVICE_STATUS", "ONLINE", `,"network":{"rssi":-76,"band":"5"}`),
			status: &wateringbus.Status{Device: device, State: wateringbus.Online, At: time.Date(2026, 7, 10, 10, 59, 23, 0, time.UTC), RSSI: -76},
		},
		"a power cycle": {
			body:   event("e14", "DEVICE_STATUS", "COLD_REBOOT", `,"network":{"rssi":-78}`),
			status: &wateringbus.Status{Device: device, State: wateringbus.Rebooted, At: time.Date(2026, 7, 10, 10, 59, 23, 0, time.UTC), RSSI: -78},
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, err := rachio.Parse([]byte(tc.body))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}

			if e.Device != device || e.Tag != "stewards" || e.ID == "" || string(e.Raw) != tc.body {
				t.Errorf("the envelope is %+v", e)
			}

			switch {
			case tc.run == nil && e.Run != nil:
				t.Errorf("read as a run: %+v", *e.Run)
			case tc.run != nil && e.Run == nil:
				t.Error("not read as a run")
			case tc.run != nil && *e.Run != *tc.run:
				t.Errorf("run = %+v\nwant  %+v", *e.Run, *tc.run)
			}

			switch {
			case tc.status == nil && e.Status != nil:
				t.Errorf("read as a status: %+v", *e.Status)
			case tc.status != nil && e.Status == nil:
				t.Error("not read as a status")
			case tc.status != nil && *e.Status != *tc.status:
				t.Errorf("status = %+v\nwant     %+v", *e.Status, *tc.status)
			}
		})
	}
}

// Rachio's documentation names the gallons flowVolumeG; the controller sends
// flowVolume. Either is read, and a run with no zoneRunStatus ends when the
// event says and began its duration before.
func TestARunWithTheDocumentedFieldAndNoRunStatus(t *testing.T) {
	e, err := rachio.Parse([]byte(event("e1", "ZONE_STATUS", "ZONE_COMPLETED", `,"zoneNumber":7,"duration":600,"flowVolumeG":38.2`)))
	if err != nil {
		t.Fatal(err)
	}

	end := time.Date(2026, 7, 10, 10, 59, 23, 0, time.UTC)
	if e.Run == nil || e.Run.Gallons != 38.2 || !e.Run.Measured || !e.Run.End.Equal(end) || !e.Run.Start.Equal(end.Add(-10*time.Minute)) {
		t.Errorf("run = %+v", e.Run)
	}
}

func TestWhatIsNotAnEvent(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":      `<html>`,
		"no id":         `{"deviceId":"d","type":"ZONE_STATUS"}`,
		"no device":     `{"id":"e1","type":"ZONE_STATUS"}`,
		"a JSON string": `"ZONE_COMPLETED"`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := rachio.Parse([]byte(body)); !errors.Is(err, rachio.ErrNotAnEvent) {
				t.Errorf("Parse = %v, want ErrNotAnEvent", err)
			}
		})
	}

	// A time Rachio wrote some other way is no time, not a failure: the
	// bus uses the arrival instead.
	e, err := rachio.Parse([]byte(strings.Replace(event("e1", "SCHEDULE_STATUS", "SCHEDULE_STARTED", ""), "2026-07-10T10:59:23Z", "yesterday", 1)))
	if err != nil || !e.OccurredAt.IsZero() {
		t.Errorf("Parse = %+v, %v", e, err)
	}
}

// Which events show the controller itself reached the cloud. Rachio's
// OFFLINE arrives hours late and is not always followed by an ONLINE, so
// the status counts any of these after it as the controller being back;
// the cloud's own notices and decisions do not count.
func TestWhichEventsShowTheControllerWasHeardFrom(t *testing.T) {
	for _, tc := range []struct {
		typ, sub string
		heard    bool
	}{
		{"ZONE_STATUS", "ZONE_COMPLETED", true},
		{"ZONE_STATUS", "ZONE_STARTED", true},
		{"ZONE_STATUS", "ZONE_CYCLING", true},
		{"SCHEDULE_STATUS", "SCHEDULE_STARTED", true},
		{"DEVICE_STATUS", "ONLINE", true},
		{"DEVICE_STATUS", "COLD_REBOOT", true},
		{"DEVICE_STATUS", "OFFLINE", false},
		{"DEVICE_STATUS", "OFFLINE_NOTIFICATION", false},
		{"WEATHER_INTELLIGENCE", "WEATHER_INTELLIGENCE_SKIP", false},
		{"RAIN_DELAY", "RAIN_DELAY_STARTED", false},
	} {
		e, err := rachio.Parse([]byte(event("e1", tc.typ, tc.sub, `,"zoneNumber":3,"flowVolume":1`)))
		if err != nil {
			t.Fatalf("%s/%s: %v", tc.typ, tc.sub, err)
		}

		if e.Heard != tc.heard {
			t.Errorf("%s/%s: Heard = %v, want %v", tc.typ, tc.sub, e.Heard, tc.heard)
		}
	}
}

// An OFFLINE's timestamp is the start of the session it ends, often hours
// before; the time the cloud got it, mqttTimestamp, is when the controller
// dropped.
func TestAnOfflineHappenedWhenTheCloudHeardItNotWhenItIsStamped(t *testing.T) {
	dropped := time.Date(2026, 12, 2, 8, 7, 22, 0, time.UTC)
	body := event("e1", "DEVICE_STATUS", "OFFLINE", `,"connectId":7`)
	body = strings.Replace(body, "2026-07-10T10:59:23Z", "2026-12-02T05:24:39Z", 1)
	body = strings.Replace(body, "}", `,"mqttTimestamp":`+strconv.FormatInt(dropped.UnixMilli(), 10)+`}`, 1)

	e, err := rachio.Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}

	if !e.OccurredAt.Equal(dropped) || e.Status == nil || !e.Status.At.Equal(dropped) {
		t.Errorf("OccurredAt = %s, status %+v; want %s", e.OccurredAt, e.Status, dropped)
	}
}

// A run whose event gives no volume is water nobody knows, not none. A
// measured zero is a reading, and says so in its flow status.
func TestARunWithNoVolumeIsUnmeasuredNotZero(t *testing.T) {
	e, err := rachio.Parse([]byte(event("e1", "ZONE_STATUS", "ZONE_STOPPED", zoneRun)))
	if err != nil {
		t.Fatal(err)
	}

	if e.Run == nil || e.Run.Measured {
		t.Errorf("run = %+v; want one that is not measured", e.Run)
	}

	e, err = rachio.Parse([]byte(event("e2", "ZONE_STATUS", "ZONE_STOPPED", zoneRun+`,"flowVolume":0.0,"flowMeasurementResult":{"flowMeterUsed":true,"status":"FLOW_ZERO_READING"}`)))
	if err != nil {
		t.Fatal(err)
	}

	if e.Run == nil || !e.Run.Measured || e.Run.Gallons != 0 || e.Run.FlowStatus != "FLOW_ZERO_READING" {
		t.Errorf("run = %+v; want a measured zero", e.Run)
	}
}

// A zone starting is kept, with when it began and was set to stop: the
// trace of a run whose end is never heard.
func TestAZoneStartIsReadWithItsPlannedEnd(t *testing.T) {
	e, err := rachio.Parse([]byte(event("e1", "ZONE_STATUS", "ZONE_STARTED", zoneRun+`,"flowVolume":0.0`)))
	if err != nil {
		t.Fatal(err)
	}

	want := wateringbus.Start{
		Zone: 3, ZoneID: "zone-3", ZoneName: "Example bed",
		At:         time.Date(2026, 7, 10, 10, 51, 32, 149e6, time.UTC),
		PlannedEnd: time.Date(2026, 7, 10, 10, 59, 22, 0, time.UTC),
	}

	if e.Start == nil || *e.Start != want || e.Run != nil {
		t.Errorf("start = %+v, run %+v; want %+v", e.Start, e.Run, want)
	}
}
