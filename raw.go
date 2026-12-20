package main

// Values exactly as read from the Octopus API, for comparing with what
// Octopus says, independent of anything this exporter calculates.
//
// Every successful API response the exporter makes is kept (the latest per
// call), and the octopus_api_* metrics are taken straight from it:
//
//   - metric values are the API's numbers, unchanged, in Octopus's units;
//   - labels carry the API's own strings (timestamps exactly as sent, e.g.
//     "2026-12-16T23:00:00Z"), named after the API field;
//   - an API null is an empty label, or for a value, no sample at all
//     (except planned dispatch energy, where null is reported as NaN);
//   - nothing is filtered: e.g. rates for every payment method are listed.
//
// Only the fields named below are exported; other parts of the responses
// (such as the account's address) are never output.

import (
	"bytes"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type rawEntry struct {
	call string
	key  map[string]string
	body []byte
	at   time.Time
}

func rawKey(call string, key map[string]string) string {
	ks := make([]string, 0, len(key))
	for k, v := range key {
		ks = append(ks, k+"="+v)
	}
	sort.Strings(ks)
	return call + "|" + strings.Join(ks, ",")
}

// recordRaw is the Client's Recorder: it keeps the latest response per call.
func (e *Exporter) recordRaw(call string, key map[string]string, body []byte) {
	e.rawMu.Lock()
	defer e.rawMu.Unlock()
	e.raw[rawKey(call, key)] = rawEntry{call, key, bytes.Clone(body), e.now()}
}

// pruneRaw drops responses not refreshed for over a day (e.g. a tariff that
// is no longer on the account).
func (e *Exporter) pruneRaw(now time.Time) {
	e.rawMu.Lock()
	defer e.rawMu.Unlock()
	for k, r := range e.raw {
		if now.Sub(r.at) > 26*time.Hour {
			delete(e.raw, k)
		}
	}
}

func (e *Exporter) rawEntries() []rawEntry {
	e.rawMu.Lock()
	defer e.rawMu.Unlock()
	out := make([]rawEntry, 0, len(e.raw))
	for _, r := range e.raw {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return rawKey(out[i].call, out[i].key) < rawKey(out[j].call, out[j].key) })
	return out
}

var (
	descAPIFetched = prometheus.NewDesc("octopus_api_fetched_timestamp_seconds",
		"When the exporter last received this API response (exporter clock).",
		[]string{"call", "request"}, nil)
	descAPIElecMeter = prometheus.NewDesc("octopus_api_electricity_meter",
		"Account endpoint: an electricity meter on a meter point (always 1).",
		[]string{"mpan", "is_export", "serial_number"}, nil)
	descAPIElecAgreement = prometheus.NewDesc("octopus_api_electricity_agreement",
		"Account endpoint: an electricity tariff agreement (always 1).",
		[]string{"mpan", "tariff_code", "valid_from", "valid_to"}, nil)
	descAPIGasMeter = prometheus.NewDesc("octopus_api_gas_meter",
		"Account endpoint: a gas meter on a meter point (always 1).",
		[]string{"mprn", "serial_number"}, nil)
	descAPIGasAgreement = prometheus.NewDesc("octopus_api_gas_agreement",
		"Account endpoint: a gas tariff agreement (always 1).",
		[]string{"mprn", "tariff_code", "valid_from", "valid_to"}, nil)
	descAPIRate = prometheus.NewDesc("octopus_api_rate",
		"Products endpoint: a rate as published (pence; per kWh for unit rates, per day for standing charges). 'field' is the API field the value came from.",
		[]string{"fuel", "tariff_code", "listing", "valid_from", "valid_to", "payment_method", "field"}, nil)
	descAPIConsumption = prometheus.NewDesc("octopus_api_consumption",
		"Consumption endpoint: metered consumption for one interval (kWh for electricity).",
		[]string{"mpan", "serial_number", "interval_start", "interval_end"}, nil)
	descAPIDevice = prometheus.NewDesc("octopus_api_device",
		"GraphQL devices: a smart-flex device on the account (always 1).",
		[]string{"device_id", "device_type"}, nil)
	descAPIPlannedDispatch = prometheus.NewDesc("octopus_api_flex_planned_dispatch_energy_added_kwh",
		"GraphQL flexPlannedDispatches: energyAddedKwh as sent (Octopus reports it as negative; NaN if null).",
		[]string{"device_id", "start", "end", "type"}, nil)
	descAPISessionEnergy = prometheus.NewDesc("octopus_api_charging_session_energy_added",
		"GraphQL chargingSessions: energyAdded.value as sent, in energyAdded.unit.",
		[]string{"device_id", "start", "end", "type", "unit"}, nil)
	descAPISessionCost = prometheus.NewDesc("octopus_api_charging_session_cost_amount_minor_units",
		"GraphQL chargingSessions: cost.amountAsMinorUnits as sent (absent when Octopus returns no cost).",
		[]string{"device_id", "start", "end", "type"}, nil)
)

var rawDescs = []*prometheus.Desc{
	descAPIFetched, descAPIElecMeter, descAPIElecAgreement, descAPIGasMeter, descAPIGasAgreement,
	descAPIRate, descAPIConsumption, descAPIDevice, descAPIPlannedDispatch, descAPISessionEnergy, descAPISessionCost,
}

// JSON helpers over a UseNumber decode, keeping values as sent.

func obj(v any) map[string]any { m, _ := v.(map[string]any); return m }
func arr(v any) []any          { a, _ := v.([]any); return a }

// str renders a JSON scalar as its text; null is "".
func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	}
	return ""
}

// num reads a JSON number, or a number sent as a string (GraphQL Decimal).
func num(v any) (float64, bool) {
	s := str(v)
	if s == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	return f, err == nil
}

// rawSamples turns stored responses into octopus_api_* samples.
func rawSamples(entries []rawEntry) []sample {
	var out []sample
	seen := map[string]bool{}
	add := func(d *prometheus.Desc, v float64, labels ...string) {
		k := d.String() + "\x00" + strings.Join(labels, "\x00")
		if seen[k] { // identical rows in a response: report once
			return
		}
		seen[k] = true
		out = append(out, gauge(d, v, labels...))
	}

	for _, r := range entries {
		dec := json.NewDecoder(bytes.NewReader(r.body))
		dec.UseNumber()
		var root any
		if dec.Decode(&root) != nil {
			continue
		}
		add(descAPIFetched, float64(r.at.Unix()), r.call, strings.TrimPrefix(rawKey("", r.key), "|"))
		m := obj(root)

		switch r.call {
		case "account":
			for _, p := range arr(m["properties"]) {
				pm := obj(p)
				for _, mp := range arr(pm["electricity_meter_points"]) {
					x := obj(mp)
					mpan, export := str(x["mpan"]), str(x["is_export"])
					for _, mt := range arr(x["meters"]) {
						add(descAPIElecMeter, 1, mpan, export, str(obj(mt)["serial_number"]))
					}
					for _, ag := range arr(x["agreements"]) {
						a := obj(ag)
						add(descAPIElecAgreement, 1, mpan, str(a["tariff_code"]), str(a["valid_from"]), str(a["valid_to"]))
					}
				}
				for _, mp := range arr(pm["gas_meter_points"]) {
					x := obj(mp)
					mprn := str(x["mprn"])
					for _, mt := range arr(x["meters"]) {
						add(descAPIGasMeter, 1, mprn, str(obj(mt)["serial_number"]))
					}
					for _, ag := range arr(x["agreements"]) {
						a := obj(ag)
						add(descAPIGasAgreement, 1, mprn, str(a["tariff_code"]), str(a["valid_from"]), str(a["valid_to"]))
					}
				}
			}

		case "rates":
			for _, res := range arr(m["results"]) {
				x := obj(res)
				for _, field := range []string{"value_exc_vat", "value_inc_vat"} {
					if v, ok := num(x[field]); ok {
						add(descAPIRate, v, r.key["fuel"], r.key["tariff_code"], r.key["listing"],
							str(x["valid_from"]), str(x["valid_to"]), str(x["payment_method"]), field)
					}
				}
			}

		case "consumption":
			for _, res := range arr(m["results"]) {
				x := obj(res)
				if v, ok := num(x["consumption"]); ok {
					add(descAPIConsumption, v, r.key["mpan"], r.key["serial_number"], str(x["interval_start"]), str(x["interval_end"]))
				}
			}

		case "devices":
			for _, d := range arr(m["devices"]) {
				x := obj(d)
				add(descAPIDevice, 1, str(x["id"]), str(x["deviceType"]))
			}

		case "flex_planned_dispatches":
			for _, d := range arr(m["flexPlannedDispatches"]) {
				x := obj(d)
				v, ok := num(x["energyAddedKwh"])
				if !ok {
					v = math.NaN()
				}
				add(descAPIPlannedDispatch, v, r.key["device_id"], str(x["start"]), str(x["end"]), str(x["type"]))
			}

		case "charging_sessions":
			for _, d := range arr(m["devices"]) {
				cs := obj(obj(d)["chargingSessions"])
				for _, e := range arr(cs["edges"]) {
					n := obj(obj(e)["node"])
					if n == nil {
						continue
					}
					start, end, typ := str(n["start"]), str(n["end"]), str(n["type"])
					if ea := obj(n["energyAdded"]); ea != nil {
						if v, ok := num(ea["value"]); ok {
							add(descAPISessionEnergy, v, r.key["device_id"], start, end, typ, str(ea["unit"]))
						}
					}
					if c := obj(n["cost"]); c != nil {
						if v, ok := num(c["amountAsMinorUnits"]); ok {
							add(descAPISessionCost, v, r.key["device_id"], start, end, typ)
						}
					}
				}
			}
		}
	}
	return out
}
