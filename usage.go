package main

// Usage as Octopus sees it, without a Home Mini:
//
//   - Smart meter half-hourly consumption (REST) for the whole property, EV
//     included. Octopus only gets this from the meter in batches, typically
//     the next day, so "today" is usually partial or empty.
//   - EV charging sessions (GraphQL) from the car or charger, which arrive
//     much sooner and say how much energy each session added and what it cost.
//
// "home" usage is meter total minus EV energy, computed only over the
// half-hours the meter data covers so that total = ev + home.

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"sort"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Interval is one half-hour of metered consumption.
type Interval struct {
	Start time.Time `json:"interval_start"`
	End   time.Time `json:"interval_end"`
	KWh   float64   `json:"consumption"`
}

// Consumption fetches metered electricity consumption for one meter between
// from and to, oldest first.
func (c *Client) Consumption(ctx context.Context, mpan, serial string, from, to time.Time) ([]Interval, error) {
	ctx = withCall(ctx, "consumption", map[string]string{"mpan": mpan, "serial_number": serial})
	path := fmt.Sprintf("/electricity-meter-points/%s/meters/%s/consumption/", url.PathEscape(mpan), url.PathEscape(serial))
	q := url.Values{}
	q.Set("period_from", from.UTC().Format(time.RFC3339))
	q.Set("period_to", to.UTC().Format(time.RFC3339))
	q.Set("page_size", "500")
	q.Set("order_by", "period")
	var out struct {
		Results []Interval `json:"results"`
	}
	if err := c.get(ctx, path, q, &out); err != nil {
		return nil, err
	}
	return out.Results, nil
}

// ChargingSession is a completed smart-charging session for an EV device.
type ChargingSession struct {
	Start     time.Time
	End       time.Time
	Type      string // SMART or BOOST
	KWh       float64
	CostPence float64
	HasCost   bool // Octopus doesn't always fill in cost
}

// span is a stretch of time carrying fraction w of a session's energy,
// spread evenly within it.
type span struct {
	a, b time.Time
	w    float64
}

func clip(a, b, lo, hi time.Time) (time.Time, time.Time) {
	if lo.After(a) {
		a = lo
	}
	if hi.Before(b) {
		b = hi
	}
	return a, b
}

// defaultChargerKW is assumed when no planned slot shows the charge rate: a
// typical 32 A single-phase home charger.
const defaultChargerKW = 7.4

// chargerKW estimates the charger's power from Octopus's own slot plans
// (energy added / slot length), e.g. 3.6 kWh in 30 minutes = 7.2 kW.
func chargerKW(slots ...[]Dispatch) float64 {
	var kw float64
	for _, list := range slots {
		for _, d := range list {
			h := d.End.Sub(d.Start).Hours()
			if e := math.Abs(float64(d.EnergyAddedKwh)); h > 0 && e > 0 && e/h > kw {
				kw = e / h
			}
		}
	}
	if kw == 0 {
		return defaultChargerKW
	}
	return kw
}

// sessionSpans works out when within a session the energy was actually
// drawn. A session runs from plug-in to unplug (or the end of the off-peak
// window) and Octopus doesn't say when charging happened within it, so:
//
//  1. charging slots the exporter saw while polling (history), if any
//     overlap the session, weighted by duration;
//  2. otherwise, if meter data reaches the start of the session, its
//     half-hours' use above the pre-plug-in baseline, capped at the
//     charger's power so other overnight loads (a home battery, heating)
//     aren't counted. If the meter data stops part-way through the
//     session, whatever session energy the covered part doesn't account
//     for is spread over the rest;
//  3. otherwise, evenly across the session.
func sessionSpans(s ChargingSession, history []Dispatch, meter []Interval, kw float64) []span {
	if !s.End.After(s.Start) {
		return []span{{s.Start, s.Start, 1}}
	}
	normalise := func(sp []span) []span {
		var tot float64
		for _, x := range sp {
			tot += x.w
		}
		if tot <= 0 {
			return nil
		}
		for i := range sp {
			sp[i].w /= tot
		}
		return sp
	}

	var sp []span
	for _, d := range history {
		if d.Type == "TEST" {
			continue
		}
		a, b := clip(d.Start, d.End, s.Start, s.End)
		if b.After(a) {
			sp = append(sp, span{a, b, b.Sub(a).Seconds()})
		}
	}
	if sp = normalise(sp); sp != nil {
		return sp
	}

	if covered := coveredPrefix(meter, s.Start, s.End); covered != nil {
		if kw <= 0 {
			kw = defaultChargerKW
		}
		t := covered[len(covered)-1].End
		if t.After(s.End) {
			t = s.End
		}
		// Baseline: the quietest half-hour from two hours before plug-in.
		base := math.Inf(1)
		for _, iv := range meter {
			if iv.End.After(s.Start.Add(-2*time.Hour)) && iv.Start.Before(t) && iv.KWh < base {
				base = iv.KWh
			}
		}
		var evKWh float64
		for _, iv := range covered {
			a, b := clip(iv.Start, iv.End, s.Start, t)
			frac := float64(b.Sub(a)) / float64(iv.End.Sub(iv.Start))
			w := math.Min((iv.KWh-base)*frac, kw*b.Sub(a).Hours())
			if w > 0 {
				sp = append(sp, span{a, b, w})
				evKWh += w
			}
		}
		if !t.Before(s.End) { // whole session covered: use the shape
			if sp = normalise(sp); sp != nil {
				return sp
			}
		} else if s.KWh > 0 { // covered part, then the rest
			covEV := math.Min(evKWh, s.KWh)
			for i := range sp {
				sp[i].w *= covEV / evKWh / s.KWh
			}
			if rest := (s.KWh - covEV) / s.KWh; rest > 0 {
				sp = append(sp, span{t, s.End, rest})
			}
			return sp
		}
	}
	return []span{{s.Start, s.End, 1}}
}

// coveredPrefix returns the meter intervals that cover [a, b) contiguously
// from a, stopping at the first gap or the end of the data; nil if the data
// doesn't reach a. meter must be sorted by start.
func coveredPrefix(meter []Interval, a, b time.Time) []Interval {
	var out []Interval
	for _, iv := range meter {
		if !iv.End.After(a) || !iv.Start.Before(b) {
			continue
		}
		if len(out) == 0 && iv.Start.After(a) {
			return nil
		}
		if len(out) > 0 && !iv.Start.Equal(out[len(out)-1].End) {
			break
		}
		out = append(out, iv)
	}
	return out
}

// shareOf returns the fraction of a session's energy that falls in [a, b).
func shareOf(spans []span, a, b time.Time) float64 {
	var sum float64
	for _, x := range spans {
		if !x.b.After(x.a) { // instantaneous
			if !x.a.Before(a) && x.a.Before(b) {
				sum += x.w
			}
			continue
		}
		lo, hi := clip(x.a, x.b, a, b)
		if hi.After(lo) {
			sum += x.w * float64(hi.Sub(lo)) / float64(x.b.Sub(x.a))
		}
	}
	return sum
}

// ChargingSessions returns the device's SMART and BOOST charging sessions
// that started in [after, before).
func (c *Client) ChargingSessions(ctx context.Context, account, deviceID string, after, before time.Time) ([]ChargingSession, error) {
	ctx = withCall(ctx, "charging_sessions", map[string]string{"device_id": deviceID})
	const sessions = `chargingSessions(after: $after, before: $before, sessionTypes: [SMART, BOOST], first: 100) {
      edges { node { start end energyAdded { value unit } cost { amountAsMinorUnits } ... on SmartFlexChargingSession { type } } }
    }`
	const q = `query sessions($account: String!, $device: String!, $after: DateTime!, $before: DateTime!) {
  devices(accountNumber: $account, deviceId: $device) {
    id
    ... on SmartFlexVehicle { ` + sessions + ` }
    ... on SmartFlexChargePoint { ` + sessions + ` }
  }
}`
	type node struct {
		Start       time.Time `json:"start"`
		End         time.Time `json:"end"`
		Type        string    `json:"type"`
		EnergyAdded *struct {
			Value decimal `json:"value"`
			Unit  string  `json:"unit"`
		} `json:"energyAdded"`
		Cost *struct {
			AmountAsMinorUnits decimal `json:"amountAsMinorUnits"`
		} `json:"cost"`
	}
	var out struct {
		Devices []struct {
			ID               string `json:"id"`
			ChargingSessions *struct {
				Edges []struct {
					Node *node `json:"node"`
				} `json:"edges"`
			} `json:"chargingSessions"`
		} `json:"devices"`
	}
	vars := map[string]any{
		"account": account, "device": deviceID,
		"after": after.UTC().Format(time.RFC3339), "before": before.UTC().Format(time.RFC3339),
	}
	if err := c.graphql(ctx, q, vars, &out); err != nil {
		return nil, err
	}
	var res []ChargingSession
	for _, d := range out.Devices {
		if d.ID != deviceID || d.ChargingSessions == nil {
			continue
		}
		for _, e := range d.ChargingSessions.Edges {
			n := e.Node
			if n == nil {
				continue
			}
			s := ChargingSession{Start: n.Start, End: n.End, Type: n.Type}
			if n.EnergyAdded != nil {
				if n.EnergyAdded.Unit != "" && n.EnergyAdded.Unit != "KILOWATT_HOUR" {
					return nil, fmt.Errorf("charging session energy in unexpected unit %q", n.EnergyAdded.Unit)
				}
				s.KWh = float64(n.EnergyAdded.Value)
			}
			if n.Cost != nil {
				s.CostPence = float64(n.Cost.AmountAsMinorUnits)
				s.HasCost = true
			}
			res = append(res, s)
		}
	}
	return res, nil
}

// ---- Fetching ---------------------------------------------------------------

// dayStart returns local midnight at the start of t's day.
func dayStart(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
}

func (o Options) loc() *time.Location {
	if o.Location == nil {
		return time.UTC
	}
	return o.Location
}

// fetchConsumption returns metered consumption from the start of the day
// before yesterday (so sessions that began that evening are covered),
// summed across the meter point's meters. It is refreshed at most every
// UsageInterval; in between, the cached data is returned.
func (e *Exporter) fetchConsumption(ctx context.Context, mpan string, serials []string, now time.Time, errs []error) ([]Interval, []error) {
	if last, ok := e.lastUsageFetch[mpan]; ok && now.Sub(last) < e.opts.UsageInterval {
		return e.lastUsage[mpan], errs
	}
	from := dayStart(now, e.opts.loc()).AddDate(0, 0, -2)
	byStart := map[time.Time]Interval{}
	failed := false
	for _, serial := range serials {
		iv, err := e.client.Consumption(ctx, mpan, serial, from, now)
		if err != nil {
			errs = append(errs, fmt.Errorf("fetching consumption for meter %s: %w", serial, err))
			failed = true
			continue
		}
		// A meter point can list old, replaced meters too; sum them.
		for _, x := range iv {
			k := x.Start.UTC()
			if prev, ok := byStart[k]; ok {
				x.KWh += prev.KWh
			}
			byStart[k] = x
		}
	}
	if failed {
		return e.lastUsage[mpan], errs
	}
	out := make([]Interval, 0, len(byStart))
	for _, x := range byStart {
		out = append(out, x)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	e.lastUsage[mpan] = out
	e.lastUsageFetch[mpan] = now
	return out, errs
}

// fetchSessions returns the device's charging sessions that could overlap
// yesterday or today.
func (e *Exporter) fetchSessions(ctx context.Context, deviceID string, now time.Time, errs []error) ([]ChargingSession, []error) {
	// Sessions are filtered by start time, so look back an extra day to
	// catch one that started the day before yesterday and ran past midnight.
	after := dayStart(now, e.opts.loc()).AddDate(0, 0, -2)
	s, err := e.client.ChargingSessions(ctx, e.opts.Account, deviceID, after, now.Add(time.Hour))
	if err != nil {
		return e.lastSessions[deviceID], append(errs, fmt.Errorf("fetching charging sessions for device %s: %w", deviceID, err))
	}
	e.lastSessions[deviceID] = s
	return s, errs
}

// ---- Metrics ---------------------------------------------------------------

var (
	descUsage = prometheus.NewDesc("octopus_electricity_usage_kwh",
		"Metered electricity use Octopus has received for the period, split into 'ev' (from charging sessions) and 'home' (the rest); only covers half-hours the meter data has reached, see octopus_electricity_usage_data_until_timestamp_seconds.",
		[]string{"meter_point", "period", "load"}, nil)
	descUsageIntervals = prometheus.NewDesc("octopus_electricity_usage_intervals",
		"Number of half-hours of meter data Octopus has for the period (48 for a complete normal day).",
		[]string{"meter_point", "period"}, nil)
	descUsageUntil = prometheus.NewDesc("octopus_electricity_usage_data_until_timestamp_seconds",
		"End of the latest half-hour of meter data Octopus has received.",
		[]string{"meter_point"}, nil)
	descEVCharged = prometheus.NewDesc("octopus_ev_charged_kwh",
		"Energy added by charging sessions in the period, as reported to Octopus by the car or charger.",
		[]string{"device_id", "period", "type"}, nil)
	descEVCost = prometheus.NewDesc("octopus_ev_charge_cost_pence",
		"Cost Octopus assigns to charging sessions in the period.",
		[]string{"device_id", "period", "type"}, nil)
)

var usageDescs = []*prometheus.Desc{descUsage, descUsageIntervals, descUsageUntil, descEVCharged, descEVCost}

type period struct {
	name string
	a, b time.Time
}

func periods(now time.Time, loc *time.Location) []period {
	today := dayStart(now, loc)
	return []period{
		{"today", today, today.AddDate(0, 0, 1)},
		{"yesterday", today.AddDate(0, 0, -1), today},
	}
}

// usageSamples builds the usage metrics for time now.
func usageSamples(s snapshot, now time.Time, o Options) []sample {
	var out []sample
	ps := periods(now, o.loc())

	// Meter readings help place session energy in time (see sessionSpans).
	var meter []Interval
	for _, m := range s.meters {
		if m.hasUsage && len(m.usage) > 0 {
			meter = m.usage
			break
		}
	}

	type placed struct {
		ChargingSession
		spans []span
	}
	var sessions []placed
	for _, d := range s.devices {
		var mine []placed
		hasCost := false
		kw := chargerKW(d.dispatches, d.history)
		for _, ss := range d.sessions {
			mine = append(mine, placed{ss, sessionSpans(ss, d.history, meter, kw)})
			hasCost = hasCost || ss.HasCost
		}
		sessions = append(sessions, mine...)
		for _, p := range ps {
			for _, t := range []string{"SMART", "BOOST"} {
				var kwh, cost float64
				for _, ss := range mine {
					if ss.Type != t {
						continue
					}
					share := shareOf(ss.spans, p.a, p.b)
					kwh += ss.KWh * share
					cost += ss.CostPence * share
				}
				out = append(out, gauge(descEVCharged, kwh, d.id, p.name, t))
				// Only report cost if Octopus supplies it; otherwise 0 would
				// look like free charging.
				if hasCost {
					out = append(out, gauge(descEVCost, cost, d.id, p.name, t))
				}
			}
		}
	}

	for _, m := range s.meters {
		if !m.hasUsage {
			continue
		}
		var until time.Time
		for _, iv := range m.usage {
			if iv.End.After(until) {
				until = iv.End
			}
		}
		if !until.IsZero() {
			out = append(out, gauge(descUsageUntil, float64(until.Unix()), m.point))
		}
		for _, p := range ps {
			var total, ev float64
			n := 0
			for _, iv := range m.usage {
				if iv.Start.Before(p.a) || !iv.Start.Before(p.b) {
					continue
				}
				n++
				total += iv.KWh
				for _, ss := range sessions {
					ev += ss.KWh * shareOf(ss.spans, iv.Start, iv.End)
				}
			}
			out = append(out, gauge(descUsageIntervals, float64(n), m.point, p.name))
			if n == 0 {
				continue // no meter data yet: don't report a misleading 0
			}
			// The car/charger measures energy into the car, the meter measures
			// energy from the grid; tiny mismatches can push this negative.
			home := total - ev
			if home < 0 {
				home = 0
			}
			out = append(out,
				gauge(descUsage, total, m.point, p.name, "total"),
				gauge(descUsage, ev, m.point, p.name, "ev"),
				gauge(descUsage, home, m.point, p.name, "home"),
			)
		}
	}
	return out
}
