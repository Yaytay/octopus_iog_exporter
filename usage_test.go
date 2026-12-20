package main

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// value finds the sample for desc with exactly these labels.
func value(t *testing.T, samples []sample, d *prometheus.Desc, labels ...string) (float64, bool) {
	t.Helper()
	for _, s := range samples {
		if s.desc == d && strings.Join(s.labels, "|") == strings.Join(labels, "|") {
			return s.value, true
		}
	}
	return 0, false
}

func expect(t *testing.T, samples []sample, want float64, d *prometheus.Desc, labels ...string) {
	t.Helper()
	got, ok := value(t, samples, d, labels...)
	if !ok {
		t.Errorf("%v %v: missing, want %v", d, labels, want)
		return
	}
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("%v %v = %v, want %v", d, labels, got, want)
	}
}

// halfHours builds contiguous meter data from 'from', one value per half-hour.
func halfHours(from time.Time, kwh ...float64) []Interval {
	var out []Interval
	for i, v := range kwh {
		s := from.Add(time.Duration(i) * 30 * time.Minute)
		out = append(out, Interval{Start: s, End: s.Add(30 * time.Minute), KWh: v})
	}
	return out
}

func TestSessionSpans(t *testing.T) {
	// Plugged in 22:00-02:00 (as Octopus reports sessions), charging
	// 23:30-00:30 only.
	sess := ChargingSession{Start: at(16, 22, 0), End: at(17, 2, 0), KWh: 8}
	approx := func(name string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-9 {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
	yesterday := func(sp []span) float64 { return shareOf(sp, at(16, 0, 0), at(17, 0, 0)) }

	// 1. Slots seen while polling win.
	hist := []Dispatch{
		{Start: at(16, 23, 30), End: at(17, 0, 30), Type: "SMART"},
		{Start: at(17, 14, 0), End: at(17, 15, 0), Type: "SMART"}, // outside session
		{Start: at(16, 22, 0), End: at(17, 2, 0), Type: "TEST"},   // ignored
	}
	sp := sessionSpans(sess, hist, nil, 0)
	approx("history: yesterday", yesterday(sp), 0.5)
	approx("history: 23:30-00:00", shareOf(sp, at(16, 23, 30), at(17, 0, 0)), 0.5)
	approx("history: 22:00-23:30", shareOf(sp, at(16, 22, 0), at(16, 23, 30)), 0)

	// 2. No history, meter covers the session: its shape above baseline.
	// Base 0.4; charging adds 4 per half-hour.
	meter := halfHours(at(16, 21, 0), 0.4, 0.4, 0.5, 0.4, 0.4, 4.4, 4.4, 0.4, 0.4, 0.4, 0.4, 0.4)
	sp = sessionSpans(sess, nil, meter, 10)
	// Weights: 22:00 half-hour 0.1 above base, 23:30 and 00:00 4.0 each.
	approx("meter: yesterday", yesterday(sp), (0.1+4)/8.1)
	approx("meter: 01:00-02:00", shareOf(sp, at(17, 1, 0), at(17, 2, 0)), 0)
	// A 7.2 kW charger can't draw more than 3.6 kWh a half-hour; the rest
	// is other load (e.g. a home battery) and isn't counted as EV.
	approx("meter capped: yesterday", yesterday(sessionSpans(sess, nil, meter, 7.2)), (0.1+3.6)/7.3)

	// Meter data stops part-way (it lags a day). Modelled on a real night:
	// plugged in 22:00, charging from 23:00, data up to midnight only.
	partial := halfHours(at(16, 21, 0), 0.01, 0.01, 0.01, 0.01, 4.61, 3.21)
	sp = sessionSpans(sess, nil, partial, 7.2)
	// 23:00: min(4.6, 3.6) = 3.6; 23:30: 3.2; so 6.8 of 8 kWh before
	// midnight and the remaining 1.2 spread over 00:00-02:00.
	approx("partial: yesterday", yesterday(sp), 6.8/8)
	approx("partial: 22:00-23:00", shareOf(sp, at(16, 22, 0), at(16, 23, 0)), 0)
	approx("partial: 00:00-01:00", shareOf(sp, at(17, 0, 0), at(17, 1, 0)), 1.2/8/2)
	// If the covered part already accounts for the whole session, it's all there.
	small := sess
	small.KWh = 5
	approx("partial, small session", yesterday(sessionSpans(small, nil, partial, 7.2)), 1)

	// Covered part shows no charging: the energy goes after it.
	short := halfHours(at(16, 21, 0), 1, 1, 1, 1, 1, 1)
	approx("short flat", yesterday(sessionSpans(sess, nil, short, 7.2)), 0)
	// A gap stops coverage: 22:00-22:30 covered (no charge), rest after.
	gappy := append(halfHours(at(16, 21, 0), 1, 1, 1), halfHours(at(16, 23, 0), 1, 1, 1, 1, 1, 1)...)
	approx("gap", yesterday(sessionSpans(sess, nil, gappy, 7.2)), 1.5/3.5)

	// Fully covered but flat, or no meter data at all: even split.
	approx("flat: even", yesterday(sessionSpans(sess, nil, halfHours(at(16, 21, 0), 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1), 7.2)), 0.5)
	approx("no meter: even", yesterday(sessionSpans(sess, nil, nil, 7.2)), 0.5)

	// Zero-length session counts where it starts.
	z := ChargingSession{Start: at(16, 23, 0), End: at(16, 23, 0)}
	approx("instant", yesterday(sessionSpans(z, nil, nil, 0)), 1)
}

func TestChargerKW(t *testing.T) {
	slots := []Dispatch{
		{Start: at(18, 0, 0), End: at(18, 0, 30), EnergyAddedKwh: -3.6},
		{Start: at(18, 5, 30), End: at(18, 6, 0), EnergyAddedKwh: -3.3955}, // partial slot
	}
	if kw := chargerKW(slots); math.Abs(kw-7.2) > 1e-9 {
		t.Errorf("chargerKW = %v, want 7.2", kw)
	}
	if kw := chargerKW(nil, []Dispatch{{Start: at(18, 0, 0), End: at(18, 1, 0)}}); kw != defaultChargerKW {
		t.Errorf("no energy data: %v, want default", kw)
	}
}

func TestRecordHistory(t *testing.T) {
	f := newFakeOctopus(t, iogMaxTariff)
	defer f.Close()
	exp := newTestExporter(f, false)
	planned := []Dispatch{
		{Start: at(17, 14, 0), End: at(17, 15, 0), Type: "SMART"},
		{Start: at(17, 18, 0), End: at(17, 18, 30), Type: "BOOST"},
	}
	h := exp.recordHistory("d", planned, at(17, 13, 0))
	if len(h) != 0 {
		t.Fatalf("future slots recorded: %v", h)
	}
	h = exp.recordHistory("d", planned, at(17, 14, 5))
	if len(h) != 1 {
		t.Fatalf("started slot not recorded: %v", h)
	}
	// Slot cut short and dropped from the plan: the record keeps its last
	// known end.
	planned[0].End = at(17, 14, 30)
	exp.recordHistory("d", planned, at(17, 14, 10))
	h = exp.recordHistory("d", planned[1:], at(17, 14, 40))
	if len(h) != 1 || !h[0].End.Equal(at(17, 14, 30)) {
		t.Fatalf("history after update = %v", h)
	}
	// Old slots are dropped after three days.
	if h = exp.recordHistory("d", nil, at(21, 0, 0)); len(h) != 0 {
		t.Fatalf("old slots kept: %v", h)
	}
}

func TestEVCostOnlyWhenSupplied(t *testing.T) {
	// Live Octopus sessions have "cost": null.
	snap := snapshot{devices: []evDevice{{id: "d", sessions: []ChargingSession{
		{Start: at(17, 1, 0), End: at(17, 2, 0), Type: "SMART", KWh: 5},
	}}}}
	s := usageSamples(snap, at(17, 12, 0), Options{})
	expect(t, s, 5, descEVCharged, "d", "today", "SMART")
	for _, x := range s {
		if x.desc == descEVCost {
			t.Fatalf("cost reported without data from Octopus: %v", x.labels)
		}
	}
}

func TestUsage(t *testing.T) {
	f := newFakeOctopus(t, iogMaxTariff)
	defer f.Close()
	exp := newTestExporter(f, false)
	exp.opts.UsageInterval = 30 * time.Minute

	now := at(17, 14, 30)
	snap, errs := exp.fetch(context.Background(), now)
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	s := usageSamples(snap, now, exp.opts)
	const mp = "1000000000001"

	// Meter data: yesterday complete; today up to 06:00. The 23:00-01:00
	// smart charge is split 7 kWh either side of midnight.
	expect(t, s, 48, descUsageIntervals, mp, "yesterday")
	expect(t, s, 31, descUsage, mp, "yesterday", "total")
	expect(t, s, 7, descUsage, mp, "yesterday", "ev")
	expect(t, s, 24, descUsage, mp, "yesterday", "home")
	expect(t, s, 12, descUsageIntervals, mp, "today")
	expect(t, s, 13, descUsage, mp, "today", "total")
	expect(t, s, 7, descUsage, mp, "today", "ev")
	expect(t, s, 6, descUsage, mp, "today", "home")
	expect(t, s, float64(at(17, 6, 0).Unix()), descUsageUntil, mp)

	// EV sessions are reported for the whole day regardless of meter data,
	// so today's includes the 18:00 boost the meter hasn't reached.
	expect(t, s, 7, descEVCharged, evDeviceID, "today", "SMART")
	expect(t, s, 45.5, descEVCost, evDeviceID, "today", "SMART")
	expect(t, s, 3.6, descEVCharged, evDeviceID, "today", "BOOST")
	expect(t, s, 130, descEVCost, evDeviceID, "today", "BOOST")
	expect(t, s, 7, descEVCharged, evDeviceID, "yesterday", "SMART")
	expect(t, s, 0, descEVCharged, evDeviceID, "yesterday", "BOOST")

	// Consumption is not refetched within the usage interval (one call per
	// meter serial per refresh).
	if f.calls() != 2 {
		t.Fatalf("usage calls after first poll = %d, want 2", f.calls())
	}
	if _, errs := exp.fetch(context.Background(), now.Add(10*time.Minute)); len(errs) != 0 || f.calls() != 2 {
		t.Fatalf("within interval: errs=%v calls=%d, want no refetch", errs, f.calls())
	}
	if _, errs := exp.fetch(context.Background(), now.Add(31*time.Minute)); len(errs) != 0 || f.calls() != 4 {
		t.Fatalf("after interval: errs=%v calls=%d, want refetch", errs, f.calls())
	}

	// Just after midnight, with no new data: the 17th becomes 'yesterday'
	// and 'today' has no meter data, so no kWh figure rather than a fake 0.
	s = usageSamples(snap, at(18, 0, 10), exp.opts)
	expect(t, s, 12, descUsageIntervals, mp, "yesterday")
	expect(t, s, 13, descUsage, mp, "yesterday", "total")
	expect(t, s, 0, descUsageIntervals, mp, "today")
	if _, ok := value(t, s, descUsage, mp, "today", "total"); ok {
		t.Error("today's usage should be absent with no meter data")
	}
}

func TestUsageHomeNotNegative(t *testing.T) {
	snap := snapshot{
		meters: []meterData{{
			fuel: Electricity, point: "1", dir: "import", hasUsage: true,
			usage: []Interval{{Start: at(17, 1, 0), End: at(17, 1, 30), KWh: 1}},
		}},
		devices: []evDevice{{id: "d", sessions: []ChargingSession{
			{Start: at(17, 1, 0), End: at(17, 1, 30), Type: "SMART", KWh: 1.2},
		}}},
	}
	s := usageSamples(snap, at(17, 12, 0), Options{})
	expect(t, s, 0, descUsage, "1", "today", "home")
	expect(t, s, 1.2, descUsage, "1", "today", "ev")
}

func TestUsageDaysFollowUKTime(t *testing.T) {
	// In BST, 'today' starts at 23:00 UTC the previous evening.
	loc := london(t)
	ps := periods(time.Date(2027, 6, 16, 10, 0, 0, 0, time.UTC), loc)
	if want := time.Date(2027, 6, 15, 23, 0, 0, 0, time.UTC); !ps[0].a.Equal(want) {
		t.Fatalf("today starts %s, want %s", ps[0].a.UTC(), want)
	}
	// The day the clocks go forward is 23 hours long.
	ps = periods(time.Date(2027, 3, 28, 12, 0, 0, 0, time.UTC), loc)
	if d := ps[0].b.Sub(ps[0].a); d != 23*time.Hour {
		t.Fatalf("clock-change day is %s long, want 23h", d)
	}
}
