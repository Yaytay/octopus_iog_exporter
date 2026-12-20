package main

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"
)

// TestRawAPIMetrics checks octopus_api_* repeat the API's values verbatim:
// unconverted numbers (negative planned energy, string decimals), timestamps
// exactly as sent, nulls as empty labels, and nothing filtered out.
func TestRawAPIMetrics(t *testing.T) {
	f := newFakeOctopus(t, iogTariff)
	defer f.Close()
	exp := newTestExporter(f, false)
	exp.now = func() time.Time { return at(17, 14, 30) }
	exp.Poll(context.Background())

	got := map[string]float64{}
	count := map[string]int{}
	for _, s := range rawSamples(exp.rawEntries()) {
		name := strings.Split(strings.Split(s.desc.String(), "fqName: \"")[1], "\"")[0]
		got[name+"{"+strings.Join(s.labels, ",")+"}"] = s.value
		count[name]++
	}
	want := map[string]float64{
		"octopus_api_flex_planned_dispatch_energy_added_kwh{" + evDeviceID + ",2026-12-17T14:00:00+00:00,2026-12-17T15:00:00+00:00,SMART}":      -7.2,
		"octopus_api_flex_planned_dispatch_energy_added_kwh{" + evDeviceID + ",2026-12-17T18:00:00+00:00,2026-12-17T18:30:00+00:00,BOOST}":      -3.6,
		"octopus_api_charging_session_energy_added{" + evDeviceID + ",2026-12-16T21:00:00+00:00,2026-12-17T02:00:00+00:00,SMART,KILOWATT_HOUR}": 14,
		"octopus_api_charging_session_cost_amount_minor_units{" + evDeviceID + ",2026-12-17T18:00:00+00:00,2026-12-17T18:30:00+00:00,BOOST}":    130,
		// Past agreements and export meters are listed too.
		"octopus_api_electricity_agreement{1000000000001,E-1R-OLD-20-01-01-C,2020-01-01T00:00:00Z,2024-01-01T00:00:00Z}": 1,
		"octopus_api_electricity_agreement{1000000000001," + iogTariff + ",2024-01-01T00:00:00Z,}":                       1,
		"octopus_api_electricity_meter{1000000000001,false,OLD0000001}":                                                  1,
		"octopus_api_device{battery-1,BATTERIES}":                                                                        1,
	}
	for k, v := range want {
		g, ok := got[k]
		if !ok {
			t.Errorf("missing %s", k)
		} else if g != v {
			t.Errorf("%s = %v, want %v", k, g, v)
		}
	}
	nullEnergy := "octopus_api_flex_planned_dispatch_energy_added_kwh{" + evDeviceID + ",2026-12-18T00:00:00+00:00,2026-12-18T04:00:00+00:00,SMART}"
	if v, ok := got[nullEnergy]; !ok || !math.IsNaN(v) {
		t.Errorf("null energyAddedKwh: got %v (present %v), want NaN", v, ok)
	}
	if count["octopus_api_rate"] == 0 {
		t.Error("no octopus_api_rate samples")
	}
	// Every consumption interval Octopus returned is there, unsummed.
	if count["octopus_api_consumption"] != 60 {
		t.Errorf("consumption intervals = %d, want 60 (16th 00:00 to 17th 06:00)", count["octopus_api_consumption"])
	}
	for _, c := range []string{"account", "rates", "consumption", "devices", "flex_planned_dispatches", "charging_sessions"} {
		found := false
		for k := range got {
			if strings.HasPrefix(k, "octopus_api_fetched_timestamp_seconds{"+c+",") {
				found = true
			}
		}
		if !found {
			t.Errorf("no fetched timestamp for %s", c)
		}
	}
}
