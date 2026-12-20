package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

const (
	iogTariff  = "E-1R-INTELLI-VAR-24-10-29-C"
	peak       = 36.12
	offPeak    = 6.6
	evDeviceID = "00000000-0000-0000-0000-00000000abcd"
)

func at(day, h, m int) time.Time { return time.Date(2026, 12, day, h, m, 0, 0, time.UTC) }
func tp(t time.Time) *time.Time  { return &t }

func TestProductCode(t *testing.T) {
	cases := map[string]string{
		"E-1R-AGILE-24-10-01-C":        "AGILE-24-10-01",
		"E-2R-VAR-22-11-01-A":          "VAR-22-11-01",
		"G-1R-SILVER-24-12-01-N":       "SILVER-24-12-01",
		"E-1R-OUTGOING-VAR-24-10-26-B": "OUTGOING-VAR-24-10-26",
		iogTariff:                      "INTELLI-VAR-24-10-29",
	}
	for in, want := range cases {
		got, err := ProductCode(in)
		if err != nil || got != want {
			t.Errorf("ProductCode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ProductCode("bogus"); err == nil {
		t.Error("expected error for bogus tariff code")
	}
	if !IsIntelligent(iogTariff) || IsIntelligent("E-1R-AGILE-24-10-01-C") {
		t.Error("IsIntelligent wrong")
	}
}

func TestFilterPaymentMethodAndPick(t *testing.T) {
	dd, ndd := "DIRECT_DEBIT", "NON_DIRECT_DEBIT"
	rates := []Rate{
		{ValueIncVAT: 25, ValidFrom: tp(at(17, 12, 0)), ValidTo: tp(at(17, 12, 30)), PaymentMethod: &ndd},
		{ValueIncVAT: 20, ValidFrom: tp(at(17, 12, 0)), ValidTo: tp(at(17, 12, 30)), PaymentMethod: &dd},
	}
	if r, ok := pickRate(filterPaymentMethod(rates, dd), at(17, 12, 10)); !ok || r.ValueIncVAT != 20 {
		t.Fatalf("DD: got %+v %v", r, ok)
	}
	if r, ok := pickRate(filterPaymentMethod(rates, ndd), at(17, 12, 10)); !ok || r.ValueIncVAT != 25 {
		t.Fatalf("NDD: got %+v %v", r, ok)
	}
	// valid_to is exclusive.
	if _, ok := pickRate(rates, at(17, 12, 30)); ok {
		t.Fatal("rate ending 12:30 should not cover 12:30")
	}
	// Open-ended rate covers now.
	if r, ok := pickRate([]Rate{{ValueIncVAT: 24.5, ValidFrom: tp(at(1, 0, 0))}}, at(17, 12, 0)); !ok || r.ValueIncVAT != 24.5 {
		t.Fatalf("open-ended: got %+v %v", r, ok)
	}
}

// iogTimetable mirrors what the REST API returns for Intelligent Octopus Go:
// alternating 05:30-23:30 peak and 23:30-05:30 off-peak slots.
func iogTimetable() []Rate {
	var out []Rate
	for d := 15; d <= 19; d++ {
		out = append(out,
			Rate{ValueIncVAT: offPeak, ValueExcVAT: offPeak / 1.05, ValidFrom: tp(at(d-1, 23, 30)), ValidTo: tp(at(d, 5, 30))},
			Rate{ValueIncVAT: peak, ValueExcVAT: peak / 1.05, ValidFrom: tp(at(d, 5, 30)), ValidTo: tp(at(d, 23, 30))},
		)
	}
	return out
}

func TestOffPeakRate(t *testing.T) {
	tt := iogTimetable()
	for _, now := range []time.Time{at(17, 14, 0), at(17, 1, 0), at(17, 23, 0), at(17, 6, 0)} {
		if r, ok := offPeakRate(tt, now); !ok || r.ValueIncVAT != offPeak {
			t.Errorf("%s: got %v %v, want %v", now.Format("15:04"), r.ValueIncVAT, ok, offPeak)
		}
	}
	// Flat tariff: off-peak is just the current rate.
	flat := []Rate{{ValueIncVAT: 24.5, ValidFrom: tp(at(1, 0, 0))}}
	if r, _ := offPeakRate(flat, at(17, 14, 0)); r.ValueIncVAT != 24.5 {
		t.Errorf("flat: got %v", r.ValueIncVAT)
	}
	// Price change at midnight on the 18th: the nearest cheap slot wins, so
	// on the evening of the 18th we use the new 7.5p, not the old 6.6p.
	changed := []Rate{
		{ValueIncVAT: 6.6, ValidFrom: tp(at(16, 23, 30)), ValidTo: tp(at(17, 5, 30))},
		{ValueIncVAT: 36, ValidFrom: tp(at(17, 5, 30)), ValidTo: tp(at(17, 23, 30))},
		{ValueIncVAT: 7.5, ValidFrom: tp(at(17, 23, 30)), ValidTo: tp(at(18, 5, 30))},
		{ValueIncVAT: 38, ValidFrom: tp(at(18, 5, 30)), ValidTo: tp(at(18, 23, 30))},
	}
	if r, _ := offPeakRate(changed, at(18, 20, 0)); r.ValueIncVAT != 7.5 {
		t.Errorf("price change: got %v, want 7.5", r.ValueIncVAT)
	}
}

// ---- fake Octopus API ------------------------------------------------------

type fakeOctopus struct {
	*httptest.Server
	mu          sync.Mutex
	tokenCalls  int
	expireFirst bool // reject the first issued token once, as if it expired
	rejected    bool
	hideProduct bool // product endpoint 404s, forcing the guess from the code
	dispatches  []map[string]any
	sessions    []map[string]any
	usageCalls  int
}

// consumptionJSON is what the meter has sent Octopus by 14:30 on the 17th:
// all of the 16th and the 17th up to 06:00. Base load is 0.5 kWh per
// half-hour. The car is plugged in from 21:00 on the 16th to 02:00 on the
// 17th but only charges 23:00-01:00: 14 kWh, adding 3.5 kWh to each of
// those four half-hours. Spreading the session evenly would wrongly put 8.4
// kWh on the 16th; reading it from the meter puts 7 kWh either side.
func consumptionJSON() string {
	type iv struct {
		C float64 `json:"consumption"`
		S string  `json:"interval_start"`
		E string  `json:"interval_end"`
	}
	var res []iv
	for t := at(16, 0, 0); t.Before(at(17, 6, 0)); t = t.Add(30 * time.Minute) {
		c := 0.5
		if !t.Before(at(16, 23, 0)) && t.Before(at(17, 1, 0)) {
			c += 3.5
		}
		res = append(res, iv{c, t.Format(time.RFC3339), t.Add(30 * time.Minute).Format(time.RFC3339)})
	}
	b, _ := json.Marshal(map[string]any{"count": len(res), "next": nil, "previous": nil, "results": res})
	return string(b)
}

// Four-rate Intelligent Octopus Go Max, as the live API serves it: product
// detail lists four unit-rate listings, each an open-ended single rate, and
// standard-unit-rates exists but is empty.
const (
	iogMaxProduct = "IOG-SMB-VAR-26-10-29"
	iogMaxTariff  = "E-1R-" + iogMaxProduct + "-H"
	maxDay        = 37.6786
	maxNight      = 6.5
)

func iogMaxProductJSON() string {
	link := func(rel string) string {
		return fmt.Sprintf(`{"href":"https://api.example/v1/products/%s/electricity-tariffs/%s/%s/","method":"GET","rel":"%s"}`,
			iogMaxProduct, iogMaxTariff, strings.ReplaceAll(rel, "_", "-"), rel)
	}
	return `{"code":"` + iogMaxProduct + `","full_name":"Intelligent Octopus Go Max",
"single_register_electricity_tariffs":{},"dual_register_electricity_tariffs":{},
"four_rate_ev_electricity_tariffs":{
 "_A":{"direct_debit_monthly":{"code":"E-1R-` + iogMaxProduct + `-A","links":[]}},
 "_H":{"direct_debit_monthly":{"code":"` + iogMaxTariff + `","standing_charge_inc_vat":47.74,"links":[` +
		link("standing_charges") + `,` + link("day_unit_rates") + `,` + link("night_unit_rates") + `,` +
		link("ev_device_peak_unit_rates") + `,` + link("ev_device_off_peak_unit_rates") + `]}}},
"single_register_gas_tariffs":{},"sample_quotes":{"_H":{"direct_debit_monthly":{"electricity_single_rate":{"annual_cost_inc_vat":0}}}}}`
}

func liveRate(v float64) string {
	return fmt.Sprintf(`{"count":1,"next":null,"previous":null,"results":[{"value_exc_vat":%v,"value_inc_vat":%v,"valid_from":"2026-10-29T00:00:00Z","valid_to":null,"payment_method":null}]}`, v, v)
}

const accountJSON = `{
  "number": "A-TEST1234",
  "properties": [
    {
      "id": 1,
      "moved_out_at": null,
      "electricity_meter_points": [
        {"mpan": "1000000000001", "is_export": false,
         "meters": [{"serial_number": "21L0000001"}, {"serial_number": "OLD0000001"}],
         "agreements": [
          {"tariff_code": "E-1R-OLD-20-01-01-C", "valid_from": "2020-01-01T00:00:00Z", "valid_to": "2024-01-01T00:00:00Z"},
          {"tariff_code": "{{TARIFF}}", "valid_from": "2024-01-01T00:00:00Z", "valid_to": null}
        ]},
        {"mpan": "1000000000002", "is_export": true, "agreements": [
          {"tariff_code": "E-1R-OUTGOING-VAR-24-10-26-C", "valid_from": "2024-01-01T00:00:00Z", "valid_to": null}
        ]}
      ],
      "gas_meter_points": [
        {"mprn": "2000000001", "agreements": [
          {"tariff_code": "G-1R-VAR-22-11-01-C", "valid_from": "2023-01-01T00:00:00+00:00", "valid_to": null}
        ]}
      ]
    },
    {
      "id": 2,
      "moved_out_at": "2022-01-01T00:00:00Z",
      "electricity_meter_points": [
        {"mpan": "9999999999999", "is_export": false, "agreements": [
          {"tariff_code": "E-1R-AGILE-24-10-01-C", "valid_from": "2020-01-01T00:00:00Z", "valid_to": null}
        ]}
      ],
      "gas_meter_points": []
    }
  ]
}`

func openRate(inc, exc float64) string {
	return fmt.Sprintf(`{"count":1,"next":null,"previous":null,"results":[{"value_exc_vat":%v,"value_inc_vat":%v,"valid_from":"2023-01-01T00:00:00Z","valid_to":null,"payment_method":"DIRECT_DEBIT"}]}`, exc, inc)
}

func newFakeOctopus(t *testing.T, tariff string) *fakeOctopus {
	t.Helper()
	f := &fakeOctopus{
		// Octopus returns the Decimal as a string; include both forms.
		dispatches: []map[string]any{
			{"start": "2026-12-17T14:00:00+00:00", "end": "2026-12-17T15:00:00+00:00", "type": "SMART", "energyAddedKwh": "-7.2"},
			{"start": "2026-12-17T18:00:00+00:00", "end": "2026-12-17T18:30:00+00:00", "type": "BOOST", "energyAddedKwh": -3.6},
			{"start": "2026-12-18T00:00:00+00:00", "end": "2026-12-18T04:00:00+00:00", "type": "SMART", "energyAddedKwh": nil},
		},
		sessions: []map[string]any{
			{"start": "2026-12-16T21:00:00+00:00", "end": "2026-12-17T02:00:00+00:00", "type": "SMART",
				"energyAdded": map[string]any{"value": "14.00", "unit": "KILOWATT_HOUR"}, "cost": map[string]any{"amountAsMinorUnits": 91}},
			{"start": "2026-12-17T18:00:00+00:00", "end": "2026-12-17T18:30:00+00:00", "type": "BOOST",
				"energyAdded": map[string]any{"value": 3.6, "unit": "KILOWATT_HOUR"}, "cost": map[string]any{"amountAsMinorUnits": "130"}},
		},
	}
	iog, _ := json.Marshal(map[string]any{"results": iogTimetable()})
	routes := map[string]string{
		"/accounts/A-TEST1234/": strings.ReplaceAll(accountJSON, "{{TARIFF}}", tariff),
		"/electricity-meter-points/1000000000001/meters/21L0000001/consumption/": consumptionJSON(),
		"/electricity-meter-points/1000000000001/meters/OLD0000001/consumption/": `{"count":0,"next":null,"previous":null,"results":[]}`,
		// Older Intelligent product: no product route (404), so the
		// exporter guesses standard-unit-rates from the code.
		"/products/" + iogMaxProduct + "/": iogMaxProductJSON(),
		"/products/" + iogMaxProduct + "/electricity-tariffs/" + iogMaxTariff + "/standard-unit-rates/":           `{"count":0,"next":null,"previous":null,"results":[]}`,
		"/products/" + iogMaxProduct + "/electricity-tariffs/" + iogMaxTariff + "/day-unit-rates/":                liveRate(maxDay),
		"/products/" + iogMaxProduct + "/electricity-tariffs/" + iogMaxTariff + "/night-unit-rates/":              liveRate(maxNight),
		"/products/" + iogMaxProduct + "/electricity-tariffs/" + iogMaxTariff + "/ev-device-peak-unit-rates/":     liveRate(maxDay),
		"/products/" + iogMaxProduct + "/electricity-tariffs/" + iogMaxTariff + "/ev-device-off-peak-unit-rates/": liveRate(maxNight),
		"/products/" + iogMaxProduct + "/electricity-tariffs/" + iogMaxTariff + "/standing-charges/":              liveRate(47.74),
		"/products/INTELLI-VAR-24-10-29/electricity-tariffs/" + iogTariff + "/standard-unit-rates/":               string(iog),
		"/products/INTELLI-VAR-24-10-29/electricity-tariffs/" + iogTariff + "/standing-charges/":                  openRate(48, 45.71),
		"/products/OUTGOING-VAR-24-10-26/electricity-tariffs/E-1R-OUTGOING-VAR-24-10-26-C/standard-unit-rates/":   openRate(15, 15),
		"/products/VAR-22-11-01/gas-tariffs/G-1R-VAR-22-11-01-C/standard-unit-rates/":                             openRate(6.3, 6),
		"/products/VAR-22-11-01/gas-tariffs/G-1R-VAR-22-11-01-C/standing-charges/":                                openRate(31.5, 30),
	}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql/" {
			f.graphql(t, w, r)
			return
		}
		if user, _, ok := r.BasicAuth(); !ok || user != "sk_test" {
			http.Error(w, `{"detail":"auth"}`, http.StatusUnauthorized)
			return
		}
		body, ok := routes[r.URL.Path]
		f.mu.Lock()
		if strings.HasSuffix(r.URL.Path, "/consumption/") {
			f.usageCalls++
		}
		hide := f.hideProduct && strings.HasPrefix(r.URL.Path, "/products/") && strings.Count(r.URL.Path, "/") == 3
		f.mu.Unlock()
		if !ok || hide {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, body)
	}))
	return f
}

func (f *fakeOctopus) graphql(t *testing.T, w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Errorf("bad graphql request: %v", err)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	gqlErr := func(code, msg string) {
		reply(map[string]any{"data": nil, "errors": []any{map[string]any{"message": msg, "extensions": map[string]any{"errorCode": code}}}})
	}

	if strings.Contains(req.Query, "obtainKrakenToken") {
		if req.Variables["key"] != "sk_test" {
			gqlErr("KT-CT-1139", "Authentication failed.")
			return
		}
		f.tokenCalls++
		reply(map[string]any{"data": map[string]any{"obtainKrakenToken": map[string]any{
			"token":   fmt.Sprintf("tok-%d", f.tokenCalls),
			"payload": map[string]any{"exp": time.Now().Add(time.Hour).Unix()},
		}}})
		return
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "tok-") {
		gqlErr("KT-CT-1139", "Authorization header not provided.")
		return
	}
	if f.expireFirst && !f.rejected && auth == "tok-1" {
		f.rejected = true
		// Deliberately no recognisable code or wording: only errorType.
		reply(map[string]any{"data": nil, "errors": []any{map[string]any{
			"message":    "Signature has expired.",
			"extensions": map[string]any{"errorType": "AUTHORIZATION", "errorCode": "KT-CT-0000"},
		}}})
		return
	}
	switch {
	case strings.Contains(req.Query, "flexPlannedDispatches"):
		if req.Variables["device"] != evDeviceID {
			gqlErr("KT-CT-4301", "Unable to find device.")
			return
		}
		reply(map[string]any{"data": map[string]any{"flexPlannedDispatches": f.dispatches}})
	case strings.Contains(req.Query, "chargingSessions"):
		if req.Variables["device"] != evDeviceID || req.Variables["after"] == nil || req.Variables["before"] == nil {
			gqlErr("KT-CT-4301", "bad sessions request")
			return
		}
		// As the live API: a page size is required and must be <= 100.
		if m := regexp.MustCompile(`first:\s*(\d+)`).FindStringSubmatch(req.Query); m == nil {
			gqlErr("", "You must provide a `first` or `last` value to properly paginate the connection")
			return
		} else if n, _ := strconv.Atoi(m[1]); n > 100 {
			gqlErr("", "Invalid pagination parameters.")
			return
		}
		var edges []any
		for _, s := range f.sessions {
			edges = append(edges, map[string]any{"node": s})
		}
		reply(map[string]any{"data": map[string]any{"devices": []any{
			map[string]any{"id": evDeviceID, "chargingSessions": map[string]any{"edges": edges}},
		}}})
	case strings.Contains(req.Query, "devices("):
		reply(map[string]any{"data": map[string]any{"devices": []any{
			map[string]any{"id": evDeviceID, "deviceType": "ELECTRIC_VEHICLES"},
			map[string]any{"id": "battery-1", "deviceType": "BATTERIES"},
		}}})
	default:
		gqlErr("UNKNOWN", "unexpected query")
	}
}

func london(t testing.TB) *time.Location {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func newTestExporter(f *fakeOctopus, wholeHome bool) *Exporter {
	c := NewClient("sk_test")
	c.BaseURL = f.URL
	c.GraphQLURL = f.URL + "/graphql/"
	start, end, _ := ParseWindow("23:30-05:30")
	loc, _ := time.LoadLocation("Europe/London")
	return NewExporter(c, Options{
		Account: "A-TEST1234", PaymentMethod: "DIRECT_DEBIT", DispatchWholeHome: wholeHome,
		OffPeakStart: start, OffPeakEnd: end, Location: loc,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestParseWindowAndInOffPeak(t *testing.T) {
	start, end, err := ParseWindow("23:30-05:30")
	if err != nil || start != 23*time.Hour+30*time.Minute || end != 5*time.Hour+30*time.Minute {
		t.Fatalf("ParseWindow: %v %v %v", start, end, err)
	}
	for _, bad := range []string{"", "23:30", "25:00-05:30", "05:30-05:30"} {
		if _, _, err := ParseWindow(bad); err == nil {
			t.Errorf("ParseWindow(%q): expected error", bad)
		}
	}
	o := Options{OffPeakStart: start, OffPeakEnd: end, Location: london(t)}
	cases := []struct {
		utc  time.Time
		want bool
	}{
		{time.Date(2026, 12, 17, 23, 29, 59, 0, time.UTC), false}, // GMT: local = UTC
		{time.Date(2026, 12, 17, 23, 30, 0, 0, time.UTC), true},
		{time.Date(2026, 12, 18, 5, 29, 59, 0, time.UTC), true},
		{time.Date(2026, 12, 18, 5, 30, 0, 0, time.UTC), false},
		{time.Date(2027, 6, 15, 22, 15, 0, 0, time.UTC), false}, // BST: 23:15 local
		{time.Date(2027, 6, 15, 22, 30, 0, 0, time.UTC), true},  // BST: 23:30 local
		{time.Date(2027, 6, 16, 4, 29, 0, 0, time.UTC), true},   // BST: 05:29 local
		{time.Date(2027, 6, 16, 4, 30, 0, 0, time.UTC), false},  // BST: 05:30 local
	}
	for _, c := range cases {
		if got := o.inOffPeak(c.utc); got != c.want {
			t.Errorf("inOffPeak(%s) = %v, want %v", c.utc.Format(time.RFC3339), got, c.want)
		}
	}
}

func TestRegisterName(t *testing.T) {
	for in, want := range map[string]string{
		"standard-unit-rates":           "standard",
		"day-unit-rates":                "day",
		"night-unit-rates":              "night",
		"ev-device-peak-unit-rates":     "ev_peak",
		"ev-device-off-peak-unit-rates": "ev_off_peak",
	} {
		if got := registerName(in); got != want {
			t.Errorf("registerName(%q) = %q, want %q", in, got, want)
		}
	}
}

// The bug as reported: on Intelligent Octopus Go Max only standing charges
// appeared, because the exporter asked for standard-unit-rates (empty for
// this product) instead of the four rates the product publishes.
func TestFourRateIntelligentGo(t *testing.T) {
	f := newFakeOctopus(t, iogMaxTariff)
	defer f.Close()

	for _, wholeHome := range []bool{false, true} {
		exp := newTestExporter(f, wholeHome)
		snap, errs := exp.fetch(context.Background(), at(17, 13, 50))
		if len(errs) != 0 {
			t.Fatalf("unexpected errors: %v", errs)
		}
		var m meterData
		for _, x := range snap.meters {
			if x.tariff == iogMaxTariff {
				m = x
			}
		}
		if !m.fourRate || !m.intelligent {
			t.Fatalf("meter not recognised as four-rate intelligent: %+v", m)
		}

		// All four published rates are exported as unit rates.
		regs := map[string]float64{}
		for _, s := range buildSamples(snap, at(17, 13, 55), exp.opts) {
			if s.desc == descUnitRate && s.labels[3] == iogMaxTariff && s.labels[5] == "inc" {
				regs[s.labels[4]] = s.value
			}
		}
		want := map[string]float64{regDay: maxDay, regNight: maxNight, regEVPeak: maxDay, regEVOffPeak: maxNight}
		if fmt.Sprint(regs) != fmt.Sprint(want) {
			t.Fatalf("unit rates = %v, want %v", regs, want)
		}

		duringSmartHome := maxDay
		if wholeHome {
			duringSmartHome = maxNight
		}
		cases := []struct {
			name     string
			now      time.Time
			ev, home float64
		}{
			{"daytime, no slot", at(17, 13, 55), maxDay, maxDay},
			{"smart slot", at(17, 14, 30), maxNight, duringSmartHome},
			{"boost at peak", at(17, 18, 10), maxDay, maxDay},
			{"just before window", time.Date(2026, 12, 17, 23, 29, 59, 0, time.UTC), maxDay, maxDay},
			{"window starts 23:30", at(17, 23, 30), maxNight, maxNight},
			{"in window with slot", at(18, 1, 0), maxNight, maxNight},
			{"in window after slot", at(18, 5, 0), maxNight, maxNight},
			{"window ends 05:30", at(18, 5, 30), maxDay, maxDay},
		}
		for _, c := range cases {
			ev, home, ok := prices(buildSamples(snap, c.now, exp.opts))
			if !ok || ev != c.ev || home != c.home {
				t.Errorf("wholeHome=%v %s: ev=%v home=%v (ok=%v); want ev=%v home=%v", wholeHome, c.name, ev, home, ok, c.ev, c.home)
			}
		}
	}
}

// If the product can't tell us the rate types, the guess (standard-unit-rates)
// comes back empty for a four-rate product: that must be a reported error,
// not a silently missing metric with octopus_up=1.
func TestMissingUnitRateIsReported(t *testing.T) {
	f := newFakeOctopus(t, iogMaxTariff)
	defer f.Close()
	f.mu.Lock()
	f.hideProduct = true
	f.mu.Unlock()
	exp := newTestExporter(f, false)
	_, errs := exp.fetch(context.Background(), at(17, 13, 50))
	found := false
	for _, err := range errs {
		if strings.Contains(err.Error(), "standard-unit-rates for "+iogMaxTariff+" has no rate in force") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a 'no rate in force' error, got %v", errs)
	}
}

// prices extracts the ev/home inc-VAT prices from a sample list.
func prices(samples []sample) (ev, home float64, ok bool) {
	n := 0
	for _, s := range samples {
		if s.desc == descEffective && s.labels[3] == "inc" {
			n++
			if s.labels[2] == "ev" {
				ev = s.value
			} else {
				home = s.value
			}
		}
	}
	return ev, home, n == 2
}

func TestIntelligentGoPricing(t *testing.T) {
	f := newFakeOctopus(t, iogTariff)
	defer f.Close()

	for _, wholeHome := range []bool{false, true} {
		exp := newTestExporter(f, wholeHome)
		snap, errs := exp.fetch(context.Background(), at(17, 13, 50))
		if len(errs) != 0 {
			t.Fatalf("unexpected errors: %v", errs)
		}
		if len(snap.devices) != 1 || snap.devices[0].id != evDeviceID {
			t.Fatalf("expected the one EV device, got %+v", snap.devices)
		}

		duringSmartHome := peak
		if wholeHome {
			duringSmartHome = offPeak
		}
		cases := []struct {
			name     string
			now      time.Time
			ev, home float64
		}{
			{"peak, no slot", at(17, 13, 55), peak, peak},
			{"smart slot starts", at(17, 14, 0), offPeak, duringSmartHome},
			{"smart slot mid", at(17, 14, 37), offPeak, duringSmartHome},
			{"smart slot ended", at(17, 15, 0), peak, peak},
			{"boost is charged at peak", at(17, 18, 10), peak, peak},
			{"off-peak window, no slot", at(17, 23, 45), offPeak, offPeak},
			{"off-peak window with slot", at(18, 1, 0), offPeak, offPeak},
		}
		for _, c := range cases {
			ev, home, ok := prices(buildSamples(snap, c.now, exp.opts))
			if !ok || ev != c.ev || home != c.home {
				t.Errorf("wholeHome=%v %s: ev=%v home=%v (ok=%v); want ev=%v home=%v", wholeHome, c.name, ev, home, ok, c.ev, c.home)
			}
		}
	}
}

func TestCollectOutput(t *testing.T) {
	f := newFakeOctopus(t, iogTariff)
	defer f.Close()
	exp := newTestExporter(f, false)
	exp.now = func() time.Time { return at(17, 14, 30) }
	exp.Poll(context.Background())

	want := fmt.Sprintf(`
# HELP octopus_electricity_price_pence_per_kwh Price being charged right now for imported electricity, by load: 'ev' for EV charging, 'home' for everything else. Takes Intelligent Octopus smart-charging slots into account.
# TYPE octopus_electricity_price_pence_per_kwh gauge
octopus_electricity_price_pence_per_kwh{load="ev",meter_point="1000000000001",tariff_code="%[1]s",vat="exc"} %[2]v
octopus_electricity_price_pence_per_kwh{load="ev",meter_point="1000000000001",tariff_code="%[1]s",vat="inc"} 6.6
octopus_electricity_price_pence_per_kwh{load="home",meter_point="1000000000001",tariff_code="%[1]s",vat="exc"} %[3]v
octopus_electricity_price_pence_per_kwh{load="home",meter_point="1000000000001",tariff_code="%[1]s",vat="inc"} 36.12
# HELP octopus_ev_dispatch_active 1 if a planned charging slot of this type is in progress for the EV device.
# TYPE octopus_ev_dispatch_active gauge
octopus_ev_dispatch_active{device_id="%[4]s",type="BOOST"} 0
octopus_ev_dispatch_active{device_id="%[4]s",type="SMART"} 1
octopus_ev_dispatch_active{device_id="%[4]s",type="TEST"} 0
# HELP octopus_ev_dispatch_start_timestamp_seconds Start of the current or next planned charging slot.
# TYPE octopus_ev_dispatch_start_timestamp_seconds gauge
octopus_ev_dispatch_start_timestamp_seconds{device_id="%[4]s",type="BOOST"} %[5]d
octopus_ev_dispatch_start_timestamp_seconds{device_id="%[4]s",type="SMART"} %[6]d
# HELP octopus_ev_dispatches_planned Number of current and future planned charging slots for the EV device.
# TYPE octopus_ev_dispatches_planned gauge
octopus_ev_dispatches_planned{device_id="%[4]s"} 3
# HELP octopus_ev_dispatches_planned_energy_kwh Energy Octopus plans to add across current and future charging slots.
# TYPE octopus_ev_dispatches_planned_energy_kwh gauge
octopus_ev_dispatches_planned_energy_kwh{device_id="%[4]s"} 10.8
# HELP octopus_up 1 if the most recent poll of the Octopus API fully succeeded, else 0.
# TYPE octopus_up gauge
octopus_up 1
`, iogTariff, offPeak/1.05, peak/1.05, evDeviceID, at(17, 18, 0).Unix(), at(17, 14, 0).Unix())

	if err := testutil.CollectAndCompare(exp, strings.NewReader(want),
		"octopus_electricity_price_pence_per_kwh", "octopus_ev_dispatch_active", "octopus_ev_dispatch_start_timestamp_seconds",
		"octopus_ev_dispatches_planned", "octopus_ev_dispatches_planned_energy_kwh", "octopus_up"); err != nil {
		t.Fatal(err)
	}

	// Lint the full output for naming / help / consistency problems.
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(exp)
	if _, err := reg.Gather(); err != nil {
		t.Fatal(err)
	}
}

func TestTokenRefreshedWhenRejected(t *testing.T) {
	f := newFakeOctopus(t, iogTariff)
	defer f.Close()
	f.expireFirst = true
	exp := newTestExporter(f, false)
	if _, errs := exp.fetch(context.Background(), at(17, 13, 50)); len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if f.tokenCalls != 2 {
		t.Fatalf("token calls = %d, want 2 (initial + refresh)", f.tokenCalls)
	}
	// Token is cached afterwards.
	if _, errs := exp.fetch(context.Background(), at(17, 13, 55)); len(errs) != 0 || f.tokenCalls != 2 {
		t.Fatalf("errs=%v tokenCalls=%d; want token reused", errs, f.tokenCalls)
	}
}

func TestCachedDataUsedWhenAPIDown(t *testing.T) {
	f := newFakeOctopus(t, iogTariff)
	exp := newTestExporter(f, false)
	if _, errs := exp.fetch(context.Background(), at(17, 13, 50)); len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	f.Close() // API now unreachable

	snap, errs := exp.fetch(context.Background(), at(17, 13, 55))
	if len(errs) == 0 {
		t.Fatal("expected errors with API down")
	}
	// The cached timetable and slots still give the right prices later on.
	if ev, home, ok := prices(buildSamples(snap, at(17, 14, 30), exp.opts)); !ok || ev != offPeak || home != peak {
		t.Fatalf("from cache: ev=%v home=%v ok=%v", ev, home, ok)
	}
}

func (f *fakeOctopus) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.usageCalls
}
