package main

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	rateLabels      = []string{"fuel", "meter_point", "direction", "tariff_code", "register", "vat"}
	standingLabels  = []string{"fuel", "meter_point", "direction", "tariff_code", "vat"}
	validToLabels   = []string{"fuel", "meter_point", "direction", "tariff_code", "register"}
	effectiveLabels = []string{"meter_point", "tariff_code", "load", "vat"}

	descUnitRate = prometheus.NewDesc("octopus_unit_rate_pence_per_kwh",
		"Published unit rate for the current time slot, in pence per kWh.", rateLabels, nil)
	descUnitRateValidTo = prometheus.NewDesc("octopus_unit_rate_valid_to_timestamp_seconds",
		"Unix time at which the current unit rate stops applying (absent if open-ended).", validToLabels, nil)
	descStanding = prometheus.NewDesc("octopus_standing_charge_pence_per_day",
		"Standing charge currently being charged, in pence per day.", standingLabels, nil)
	descEffective = prometheus.NewDesc("octopus_electricity_price_pence_per_kwh",
		"Price being charged right now for imported electricity, by load: 'ev' for EV charging, 'home' for everything else. Takes Intelligent Octopus smart-charging slots into account.",
		effectiveLabels, nil)
	descDispatchActive = prometheus.NewDesc("octopus_ev_dispatch_active",
		"1 if a planned charging slot of this type is in progress for the EV device.", []string{"device_id", "type"}, nil)
	descDispatchStart = prometheus.NewDesc("octopus_ev_dispatch_start_timestamp_seconds",
		"Start of the current or next planned charging slot.", []string{"device_id", "type"}, nil)
	descDispatchEnd = prometheus.NewDesc("octopus_ev_dispatch_end_timestamp_seconds",
		"End of the current or next planned charging slot.", []string{"device_id", "type"}, nil)
	descDispatchesPlanned = prometheus.NewDesc("octopus_ev_dispatches_planned",
		"Number of current and future planned charging slots for the EV device.", []string{"device_id"}, nil)
	descDispatchEnergy = prometheus.NewDesc("octopus_ev_dispatches_planned_energy_kwh",
		"Energy Octopus plans to add across current and future charging slots.", []string{"device_id"}, nil)
	descUp = prometheus.NewDesc("octopus_up",
		"1 if the most recent poll of the Octopus API fully succeeded, else 0.", nil, nil)
	descLastSuccess = prometheus.NewDesc("octopus_last_success_timestamp_seconds",
		"Unix time of the most recent fully successful poll.", nil, nil)
	descPollErrors = prometheus.NewDesc("octopus_poll_errors_total",
		"Number of errors encountered while polling the Octopus API.", nil, nil)
	descPollDuration = prometheus.NewDesc("octopus_poll_duration_seconds",
		"How long the most recent poll took.", nil, nil)
)

// dispatchTypes are the SmartFlexChargingType values. Only SMART slots are
// charged at the off-peak rate; BOOST is charged at the normal rate.
var dispatchTypes = []string{"SMART", "BOOST", "TEST"}

// meterData is everything fetched for one meter point. Rates are whole
// timetables covering roughly a day either side of the poll; which entry
// applies is decided at scrape time.
type meterData struct {
	fuel        Fuel
	point       string
	dir         string
	tariff      string
	intelligent bool
	// fourRate is set for current Intelligent Octopus Go products, which
	// publish open-ended day/night (home) and ev_peak/ev_off_peak (EV)
	// rates; the off-peak window is applied by the exporter.
	fourRate  bool
	registers []string          // e.g. ["standard"], ["day", "night"], or the four above
	unit      map[string][]Rate // register -> timetable
	standing  []Rate
	// Metered consumption from the start of yesterday (import electricity
	// only); hasUsage is false where the meter point lists no meters.
	usage    []Interval
	hasUsage bool
}

type evDevice struct {
	id         string
	dispatches []Dispatch
	sessions   []ChargingSession
	// history is the charging slots seen in progress while polling, kept for
	// a few days; Octopus doesn't otherwise say when within a session the
	// car actually charged.
	history []Dispatch
}

type snapshot struct {
	meters  []meterData
	devices []evDevice
}

// Options configures an Exporter.
type Options struct {
	Account       string
	PaymentMethod string
	// EVDeviceID, if set, skips device discovery and uses this device.
	EVDeviceID string
	// DispatchWholeHome applies the off-peak rate to the 'home' price as
	// well as the 'ev' price during SMART slots outside the off-peak window.
	DispatchWholeHome bool
	// Off-peak window for tariffs whose published rates don't carry times
	// (four-rate Intelligent Octopus Go), as offsets from local midnight.
	OffPeakStart, OffPeakEnd time.Duration
	// Location the window and day boundaries are in; nil means UTC.
	Location *time.Location
	// UsageInterval is the minimum time between fetches of metered
	// consumption, which Octopus only updates a few times a day.
	UsageInterval time.Duration
}

// inOffPeak reports whether now falls in the configured off-peak window.
func (o Options) inOffPeak(now time.Time) bool {
	loc := o.Location
	if loc == nil {
		loc = time.UTC
	}
	t := now.In(loc)
	tod := time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute + time.Duration(t.Second())*time.Second
	if o.OffPeakStart <= o.OffPeakEnd {
		return tod >= o.OffPeakStart && tod < o.OffPeakEnd
	}
	return tod >= o.OffPeakStart || tod < o.OffPeakEnd // window crosses midnight
}

// ParseWindow parses "HH:MM-HH:MM" into offsets from midnight.
func ParseWindow(s string) (start, end time.Duration, err error) {
	parse := func(v string) (time.Duration, error) {
		t, err := time.Parse("15:04", strings.TrimSpace(v))
		if err != nil {
			return 0, err
		}
		return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute, nil
	}
	a, b, ok := strings.Cut(s, "-")
	if !ok {
		return 0, 0, fmt.Errorf("window %q: want HH:MM-HH:MM", s)
	}
	if start, err = parse(a); err != nil {
		return 0, 0, fmt.Errorf("window %q: %w", s, err)
	}
	if end, err = parse(b); err != nil {
		return 0, 0, fmt.Errorf("window %q: %w", s, err)
	}
	if start == end {
		return 0, 0, fmt.Errorf("window %q is empty", s)
	}
	return start, end, nil
}

// Exporter polls Octopus on a schedule and serves prices as a
// prometheus.Collector. Scrapes never call the Octopus API directly.
type Exporter struct {
	client *Client
	opts   Options
	logger *slog.Logger
	now    func() time.Time

	mu           sync.RWMutex
	snap         snapshot
	up           bool
	lastSuccess  time.Time
	lastPoll     time.Time // when the last poll finished, for /health
	started      time.Time
	pollErrors   float64
	pollDuration time.Duration

	// Used only by the polling goroutine: last good results, reused when a
	// later fetch fails. Stale entries are harmless because every value is
	// matched against the clock at scrape time.
	lastAccount    *Account
	lastRates      map[string][]Rate
	lastDevices    []Device
	lastDispatches map[string][]Dispatch
	rateKinds      map[string][]string // tariff -> unit-rate listings (static)
	lastUsage      map[string][]Interval
	lastUsageFetch map[string]time.Time
	lastSessions   map[string][]ChargingSession
	history        map[string][]Dispatch // device -> slots seen started

	rawMu sync.Mutex
	raw   map[string]rawEntry // latest API response per call, for octopus_api_*
}

// recordHistory remembers the device's slots that have started by now,
// updating one already seen (its end can move) and dropping old ones.
// Future slots aren't recorded until they start, as Octopus reschedules them.
func (e *Exporter) recordHistory(deviceID string, planned []Dispatch, now time.Time) []Dispatch {
	h := e.history[deviceID]
	for _, d := range planned {
		if d.Start.After(now) {
			continue
		}
		found := false
		for i := range h {
			if h[i].Start.Equal(d.Start) && h[i].Type == d.Type {
				h[i] = d
				found = true
				break
			}
		}
		if !found {
			h = append(h, d)
		}
	}
	cutoff := now.AddDate(0, 0, -3)
	kept := h[:0]
	for _, d := range h {
		if d.End.After(cutoff) {
			kept = append(kept, d)
		}
	}
	e.history[deviceID] = kept
	return append([]Dispatch(nil), kept...)
}

// unitRateKinds returns which unit-rate listings to fetch for a tariff,
// asking the product endpoint once and caching the answer. If the product
// doesn't say, it falls back to guessing from the tariff code.
func (e *Exporter) unitRateKinds(ctx context.Context, tariff string) ([]string, error) {
	kinds, cached := e.rateKinds[tariff]
	var err error
	if !cached {
		kinds, err = e.client.UnitRateKinds(ctx, tariff)
		if err == nil {
			e.rateKinds[tariff] = kinds
		}
	}
	if len(kinds) == 0 {
		kinds = []string{"standard-unit-rates"}
		if RegisterCount(tariff) == 2 {
			kinds = []string{"day-unit-rates", "night-unit-rates"}
		}
	}
	if err != nil {
		err = fmt.Errorf("looking up rate types for %s (guessing %v): %w", tariff, kinds, err)
	}
	return kinds, err
}

func NewExporter(c *Client, opts Options, logger *slog.Logger) *Exporter {
	e := &Exporter{
		client:         c,
		opts:           opts,
		logger:         logger,
		now:            time.Now,
		started:        time.Now(),
		lastRates:      map[string][]Rate{},
		lastDispatches: map[string][]Dispatch{},
		rateKinds:      map[string][]string{},
		lastUsage:      map[string][]Interval{},
		lastUsageFetch: map[string]time.Time{},
		lastSessions:   map[string][]ChargingSession{},
		history:        map[string][]Dispatch{},
		raw:            map[string]rawEntry{},
	}
	c.Recorder = e.recordRaw
	return e
}

// Run polls immediately, then every interval (aligned to wall-clock multiples
// of interval plus a short offset) until ctx is cancelled.
func (e *Exporter) Run(ctx context.Context, interval time.Duration) {
	const offset = 15 * time.Second
	for {
		e.Poll(ctx)
		now := time.Now()
		next := now.Truncate(interval).Add(interval).Add(offset)
		if next.Sub(now) > interval {
			next = next.Add(-interval)
		}
		t := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// Poll fetches the account, rate timetables and EV dispatches once.
func (e *Exporter) Poll(ctx context.Context) {
	start := e.now()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	snap, errs := e.fetch(ctx, start)
	e.pruneRaw(start)
	for _, err := range errs {
		e.logger.Warn("poll error", "err", err)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	e.snap = snap
	e.pollDuration = time.Since(start)
	e.lastPoll = e.now()
	e.pollErrors += float64(len(errs))
	e.up = len(errs) == 0
	if e.up {
		e.lastSuccess = start
	}
	e.logger.Info("poll complete", "meters", len(snap.meters), "ev_devices", len(snap.devices), "errors", len(errs), "duration", e.pollDuration)
}

func (e *Exporter) fetch(ctx context.Context, now time.Time) (snapshot, []error) {
	var errs []error
	var snap snapshot

	acc, err := e.client.GetAccount(ctx, e.opts.Account)
	if err != nil {
		errs = append(errs, fmt.Errorf("fetching account: %w", err))
		if e.lastAccount == nil {
			return snap, errs
		}
		acc = e.lastAccount
	} else {
		e.lastAccount = acc
	}

	from, to := now.Add(-24*time.Hour), now.Add(24*time.Hour)
	rates := func(fuel Fuel, tariff, kind string) []Rate {
		key := string(fuel) + "|" + tariff + "|" + kind
		r, err := e.client.Rates(ctx, fuel, tariff, kind, from, to)
		if err != nil {
			errs = append(errs, fmt.Errorf("fetching %s for %s: %w", kind, tariff, err))
			return e.lastRates[key]
		}
		r = filterPaymentMethod(r, e.opts.PaymentMethod)
		e.lastRates[key] = r
		return r
	}
	// unitRates is rates() plus a check that the listing actually has a rate
	// for now, so an empty or wrong listing is reported rather than silently
	// producing no metric.
	unitRates := func(fuel Fuel, tariff, kind string) []Rate {
		n := len(errs)
		r := rates(fuel, tariff, kind)
		if len(errs) == n {
			if _, ok := pickRate(r, now); !ok {
				errs = append(errs, fmt.Errorf("%s for %s has no rate in force now", kind, tariff))
			}
		}
		return r
	}

	needDispatches := false
	for _, prop := range acc.Properties {
		if prop.MovedOutAt != nil && !prop.MovedOutAt.After(now) {
			continue
		}
		for _, mp := range prop.ElectricityMeterPoints {
			ag, ok := ActiveAgreement(mp.Agreements, now)
			if !ok {
				continue
			}
			m := meterData{fuel: Electricity, point: mp.MPAN, dir: "import", tariff: ag.TariffCode, unit: map[string][]Rate{}}
			if mp.IsExport {
				m.dir = "export"
			}
			kinds, err := e.unitRateKinds(ctx, ag.TariffCode)
			if err != nil {
				errs = append(errs, err)
			}
			for _, k := range kinds {
				reg := registerName(k)
				m.registers = append(m.registers, reg)
				m.unit[reg] = unitRates(Electricity, ag.TariffCode, k)
			}
			m.fourRate = slices.Contains(m.registers, regDay) && slices.Contains(m.registers, regNight) &&
				slices.Contains(m.registers, regEVPeak) && slices.Contains(m.registers, regEVOffPeak)
			// Export (Outgoing) tariffs have no standing charge.
			if !mp.IsExport {
				m.standing = rates(Electricity, ag.TariffCode, "standing-charges")
				if m.fourRate || IsIntelligent(ag.TariffCode) {
					m.intelligent = true
					needDispatches = true
				}
				var serials []string
				for _, mt := range mp.Meters {
					if mt.SerialNumber != "" {
						serials = append(serials, mt.SerialNumber)
					}
				}
				if len(serials) > 0 {
					m.hasUsage = true
					m.usage, errs = e.fetchConsumption(ctx, mp.MPAN, serials, now, errs)
				}
			}
			snap.meters = append(snap.meters, m)
		}
		for _, mp := range prop.GasMeterPoints {
			ag, ok := ActiveAgreement(mp.Agreements, now)
			if !ok {
				continue
			}
			snap.meters = append(snap.meters, meterData{
				fuel: Gas, point: mp.MPRN, dir: "import", tariff: ag.TariffCode,
				registers: []string{"standard"},
				unit:      map[string][]Rate{"standard": unitRates(Gas, ag.TariffCode, "standard-unit-rates")},
				standing:  rates(Gas, ag.TariffCode, "standing-charges"),
			})
		}
	}
	if len(snap.meters) == 0 {
		errs = append(errs, errNoActiveTariffs)
	}

	if needDispatches {
		snap.devices, errs = e.fetchDevices(ctx, now, errs)
	}
	return snap, errs
}

func (e *Exporter) fetchDevices(ctx context.Context, now time.Time, errs []error) ([]evDevice, []error) {
	devices := []Device{{ID: e.opts.EVDeviceID}}
	if e.opts.EVDeviceID == "" {
		d, err := e.client.EVDevices(ctx, e.opts.Account)
		if err != nil {
			errs = append(errs, fmt.Errorf("fetching EV devices: %w", err))
			d = e.lastDevices
		} else {
			e.lastDevices = d
		}
		devices = d
		if len(devices) == 0 && err == nil {
			e.logger.Warn("intelligent tariff but no EV devices found on account; EV price will follow the normal rate")
		}
	}
	var out []evDevice
	for _, d := range devices {
		ds, err := e.client.PlannedDispatches(ctx, d.ID)
		if err != nil {
			errs = append(errs, fmt.Errorf("fetching dispatches for device %s: %w", d.ID, err))
			ds = e.lastDispatches[d.ID]
		} else {
			e.lastDispatches[d.ID] = ds
		}
		var ss []ChargingSession
		ss, errs = e.fetchSessions(ctx, d.ID, now, errs)
		out = append(out, evDevice{id: d.ID, dispatches: ds, sessions: ss, history: e.recordHistory(d.ID, ds, now)})
	}
	return out, errs
}

// ---- Pricing (evaluated at scrape time) -----------------------------------

type sample struct {
	desc   *prometheus.Desc
	vtype  prometheus.ValueType
	value  float64
	labels []string
}

func gauge(d *prometheus.Desc, v float64, labels ...string) sample {
	return sample{d, prometheus.GaugeValue, v, labels}
}

// smartActive reports whether any device has a SMART slot covering now.
func smartActive(devices []evDevice, now time.Time) bool {
	for _, d := range devices {
		for _, ds := range d.dispatches {
			if ds.Type == "SMART" && ds.covers(now) {
				return true
			}
		}
	}
	return false
}

// evHomePrices works out what EV charging and everything else cost at now.
func evHomePrices(m meterData, now time.Time, smart bool, o Options) (ev, home Rate, ok bool) {
	switch {
	case m.fourRate:
		// Rates are open-ended; which one applies depends on the clock and
		// on whether the car is in a smart-charging slot.
		day, ok1 := pickRate(m.unit[regDay], now)
		night, ok2 := pickRate(m.unit[regNight], now)
		evPeak, ok3 := pickRate(m.unit[regEVPeak], now)
		evOff, ok4 := pickRate(m.unit[regEVOffPeak], now)
		if !(ok1 && ok2 && ok3 && ok4) {
			return Rate{}, Rate{}, false
		}
		ev, home = evPeak, day
		if o.inOffPeak(now) {
			ev, home = evOff, night
		}
		if smart {
			ev = evOff
			if o.DispatchWholeHome {
				home = night
			}
		}
		return ev, home, true

	case len(m.registers) == 1:
		// Single timetable; on older Intelligent tariffs it is time-sliced
		// into peak and off-peak, and smart slots get the off-peak price.
		timetable := m.unit[m.registers[0]]
		cur, ok := pickRate(timetable, now)
		if !ok {
			return Rate{}, Rate{}, false
		}
		ev, home = cur, cur
		if m.intelligent && smart {
			if off, ok := offPeakRate(timetable, now); ok {
				ev = off
				if o.DispatchWholeHome {
					home = off
				}
			}
		}
		return ev, home, true
	}
	// Economy 7-style day/night without published switch times.
	return Rate{}, Rate{}, false
}

// buildSamples turns a snapshot into metric samples for time now.
func buildSamples(s snapshot, now time.Time, o Options) []sample {
	var out []sample
	smart := smartActive(s.devices, now)

	for _, m := range s.meters {
		for _, reg := range m.registers {
			r, ok := pickRate(m.unit[reg], now)
			if !ok {
				continue
			}
			out = append(out,
				gauge(descUnitRate, r.ValueIncVAT, string(m.fuel), m.point, m.dir, m.tariff, reg, "inc"),
				gauge(descUnitRate, r.ValueExcVAT, string(m.fuel), m.point, m.dir, m.tariff, reg, "exc"),
			)
			if r.ValidTo != nil {
				out = append(out, gauge(descUnitRateValidTo, float64(r.ValidTo.Unix()), string(m.fuel), m.point, m.dir, m.tariff, reg))
			}
		}
		if r, ok := pickRate(m.standing, now); ok {
			out = append(out,
				gauge(descStanding, r.ValueIncVAT, string(m.fuel), m.point, m.dir, m.tariff, "inc"),
				gauge(descStanding, r.ValueExcVAT, string(m.fuel), m.point, m.dir, m.tariff, "exc"),
			)
		}

		if m.fuel != Electricity || m.dir != "import" {
			continue
		}
		ev, home, ok := evHomePrices(m, now, smart, o)
		if !ok {
			continue
		}
		out = append(out,
			gauge(descEffective, ev.ValueIncVAT, m.point, m.tariff, "ev", "inc"),
			gauge(descEffective, ev.ValueExcVAT, m.point, m.tariff, "ev", "exc"),
			gauge(descEffective, home.ValueIncVAT, m.point, m.tariff, "home", "inc"),
			gauge(descEffective, home.ValueExcVAT, m.point, m.tariff, "home", "exc"),
		)
	}

	for _, d := range s.devices {
		var upcoming []Dispatch
		for _, ds := range d.dispatches {
			if ds.End.After(now) {
				upcoming = append(upcoming, ds)
			}
		}
		sort.Slice(upcoming, func(i, j int) bool { return upcoming[i].Start.Before(upcoming[j].Start) })

		var energy float64
		for _, ds := range upcoming {
			energy += math.Abs(float64(ds.EnergyAddedKwh)) // Octopus reports energy added as negative
		}
		out = append(out,
			gauge(descDispatchesPlanned, float64(len(upcoming)), d.id),
			gauge(descDispatchEnergy, energy, d.id),
		)
		for _, t := range dispatchTypes {
			active := 0.0
			var next *Dispatch
			for i := range upcoming {
				if upcoming[i].Type != t {
					continue
				}
				if next == nil {
					next = &upcoming[i]
				}
				if upcoming[i].covers(now) {
					active = 1
				}
			}
			out = append(out, gauge(descDispatchActive, active, d.id, t))
			if next != nil {
				out = append(out,
					gauge(descDispatchStart, float64(next.Start.Unix()), d.id, t),
					gauge(descDispatchEnd, float64(next.End.Unix()), d.id, t),
				)
			}
		}
	}
	return append(out, usageSamples(s, now, o)...)
}

// ---- prometheus.Collector --------------------------------------------------

func (e *Exporter) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{
		descUnitRate, descUnitRateValidTo, descStanding, descEffective,
		descDispatchActive, descDispatchStart, descDispatchEnd, descDispatchesPlanned, descDispatchEnergy,
		descUp, descLastSuccess, descPollErrors, descPollDuration,
	} {
		ch <- d
	}
	for _, d := range usageDescs {
		ch <- d
	}
	for _, d := range rawDescs {
		ch <- d
	}
}

func (e *Exporter) Collect(ch chan<- prometheus.Metric) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	for _, s := range buildSamples(e.snap, e.now(), e.opts) {
		ch <- prometheus.MustNewConstMetric(s.desc, s.vtype, s.value, s.labels...)
	}
	up := 0.0
	if e.up {
		up = 1
	}
	ch <- prometheus.MustNewConstMetric(descUp, prometheus.GaugeValue, up)
	if !e.lastSuccess.IsZero() {
		ch <- prometheus.MustNewConstMetric(descLastSuccess, prometheus.GaugeValue, float64(e.lastSuccess.Unix()))
	}
	ch <- prometheus.MustNewConstMetric(descPollErrors, prometheus.CounterValue, e.pollErrors)
	ch <- prometheus.MustNewConstMetric(descPollDuration, prometheus.GaugeValue, e.pollDuration.Seconds())
	for _, s := range rawSamples(e.rawEntries()) {
		ch <- prometheus.MustNewConstMetric(s.desc, s.vtype, s.value, s.labels...)
	}
}
