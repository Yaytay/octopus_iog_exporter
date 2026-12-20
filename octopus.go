package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"octopus_iog_exporter/internal/version"
)

const (
	defaultBaseURL    = "https://api.octopus.energy/v1"
	defaultGraphQLURL = "https://api.octopus.energy/v1/graphql/"
)

// Client is a minimal client for the Octopus Energy (GB) REST and GraphQL APIs.
type Client struct {
	BaseURL    string
	GraphQLURL string
	APIKey     string
	HTTP       *http.Client

	// Recorder, if set, receives the body of every successful API response
	// made with a context from withCall: the REST JSON, or the GraphQL
	// "data" object. The token request is never recorded.
	Recorder func(call string, key map[string]string, body []byte)

	tokenMu  sync.Mutex
	token    string
	tokenExp time.Time
}

type callTag struct {
	call string
	key  map[string]string
}

type callTagKey struct{}

// withCall labels the requests made with ctx for the Recorder.
func withCall(ctx context.Context, call string, key map[string]string) context.Context {
	return context.WithValue(ctx, callTagKey{}, callTag{call, key})
}

func (c *Client) record(ctx context.Context, body []byte) {
	if c.Recorder == nil {
		return
	}
	if t, ok := ctx.Value(callTagKey{}).(callTag); ok {
		c.Recorder(t.call, t.key, body)
	}
}

func NewClient(apiKey string) *Client {
	return &Client{
		BaseURL:    defaultBaseURL,
		GraphQLURL: defaultGraphQLURL,
		APIKey:     apiKey,
		HTTP:       &http.Client{Timeout: 30 * time.Second},
	}
}

// ---- Account ---------------------------------------------------------------

type Account struct {
	Number     string     `json:"number"`
	Properties []Property `json:"properties"`
}

type Property struct {
	ID                     int                     `json:"id"`
	MovedOutAt             *time.Time              `json:"moved_out_at"`
	ElectricityMeterPoints []ElectricityMeterPoint `json:"electricity_meter_points"`
	GasMeterPoints         []GasMeterPoint         `json:"gas_meter_points"`
}

type ElectricityMeterPoint struct {
	MPAN       string      `json:"mpan"`
	IsExport   bool        `json:"is_export"`
	Agreements []Agreement `json:"agreements"`
	Meters     []struct {
		SerialNumber string `json:"serial_number"`
	} `json:"meters"`
}

type GasMeterPoint struct {
	MPRN       string      `json:"mprn"`
	Agreements []Agreement `json:"agreements"`
}

type Agreement struct {
	TariffCode string     `json:"tariff_code"`
	ValidFrom  time.Time  `json:"valid_from"`
	ValidTo    *time.Time `json:"valid_to"`
}

// Active reports whether the agreement covers time t.
func (a Agreement) Active(t time.Time) bool {
	if t.Before(a.ValidFrom) {
		return false
	}
	return a.ValidTo == nil || t.Before(*a.ValidTo)
}

// ActiveAgreement returns the agreement in force at time t, if any.
func ActiveAgreement(agreements []Agreement, t time.Time) (Agreement, bool) {
	for _, a := range agreements {
		if a.Active(t) {
			return a, true
		}
	}
	return Agreement{}, false
}

func (c *Client) GetAccount(ctx context.Context, number string) (*Account, error) {
	ctx = withCall(ctx, "account", nil)
	var acc Account
	if err := c.get(ctx, "/accounts/"+url.PathEscape(number)+"/", nil, &acc); err != nil {
		return nil, err
	}
	return &acc, nil
}

// ---- Tariffs & rates -------------------------------------------------------

// Rate is one entry from a unit-rate or standing-charge listing. Values are pence.
type Rate struct {
	ValueExcVAT   float64    `json:"value_exc_vat"`
	ValueIncVAT   float64    `json:"value_inc_vat"`
	ValidFrom     *time.Time `json:"valid_from"`
	ValidTo       *time.Time `json:"valid_to"`
	PaymentMethod *string    `json:"payment_method"`
}

func (r Rate) covers(t time.Time) bool {
	if r.ValidFrom != nil && t.Before(*r.ValidFrom) {
		return false
	}
	return r.ValidTo == nil || t.Before(*r.ValidTo)
}

// distance is how far t is from the rate's validity period (0 if inside it).
func (r Rate) distance(t time.Time) time.Duration {
	if r.ValidFrom != nil && t.Before(*r.ValidFrom) {
		return r.ValidFrom.Sub(t)
	}
	if r.ValidTo != nil && !t.Before(*r.ValidTo) {
		return t.Sub(*r.ValidTo)
	}
	return 0
}

type rateList struct {
	Results []Rate `json:"results"`
}

// ProductCode derives the product code from a tariff code, e.g.
// "E-1R-AGILE-24-10-01-C" -> "AGILE-24-10-01".
func ProductCode(tariffCode string) (string, error) {
	parts := strings.Split(tariffCode, "-")
	if len(parts) < 4 {
		return "", fmt.Errorf("unrecognised tariff code %q", tariffCode)
	}
	return strings.Join(parts[2:len(parts)-1], "-"), nil
}

// RegisterCount returns 1 for single-rate tariffs ("E-1R-...") and 2 for
// dual-rate tariffs such as Economy 7 ("E-2R-...").
func RegisterCount(tariffCode string) int {
	parts := strings.SplitN(tariffCode, "-", 3)
	if len(parts) >= 2 && parts[1] == "2R" {
		return 2
	}
	return 1
}

// IsIntelligent reports whether a tariff code is one of the older Intelligent
// Octopus tariffs that publish a time-sliced standard-unit-rates timetable.
// Current Intelligent Octopus Go products ("IOG-...") are recognised instead
// by their EV-device rates; see UnitRateKinds.
func IsIntelligent(tariffCode string) bool {
	return strings.Contains(tariffCode, "-INTELLI-") || strings.Contains(tariffCode, "-IOG-")
}

// UnitRateKinds asks the product endpoint which unit-rate listings exist for
// a tariff, e.g. ["day-unit-rates", "night-unit-rates",
// "ev-device-peak-unit-rates", "ev-device-off-peak-unit-rates"]. It returns
// nil (no error) if the product doesn't list the tariff, e.g. because the
// product has been withdrawn.
func (c *Client) UnitRateKinds(ctx context.Context, tariffCode string) ([]string, error) {
	product, err := ProductCode(tariffCode)
	if err != nil {
		return nil, err
	}
	var p map[string]json.RawMessage
	if err := c.get(ctx, "/products/"+url.PathEscape(product)+"/", nil, &p); err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
			return nil, nil
		}
		return nil, err
	}
	type tariff struct {
		Code  string `json:"code"`
		Links []struct {
			Rel string `json:"rel"`
		} `json:"links"`
	}
	for key, raw := range p {
		// single_register_, dual_register_, four_rate_ev_ ... _electricity_tariffs
		if !strings.HasSuffix(key, "_electricity_tariffs") {
			continue
		}
		var regions map[string]map[string]tariff
		if json.Unmarshal(raw, &regions) != nil {
			continue
		}
		for _, byPayment := range regions {
			for _, t := range byPayment {
				if t.Code != tariffCode {
					continue
				}
				var kinds []string
				for _, l := range t.Links {
					if strings.HasSuffix(l.Rel, "_unit_rates") {
						kinds = append(kinds, strings.ReplaceAll(l.Rel, "_", "-"))
					}
				}
				return kinds, nil
			}
		}
	}
	return nil, nil
}

// registerName turns a rate listing kind into the register label value:
// "standard-unit-rates" -> "standard", "ev-device-off-peak-unit-rates" ->
// "ev_off_peak".
func registerName(kind string) string {
	s := strings.TrimSuffix(kind, "-unit-rates")
	s = strings.TrimPrefix(s, "ev-device-")
	if strings.HasPrefix(kind, "ev-device-") {
		s = "ev-" + s
	}
	return strings.ReplaceAll(s, "-", "_")
}

// Register names used by four-rate EV tariffs.
const (
	regDay       = "day"
	regNight     = "night"
	regEVPeak    = "ev_peak"
	regEVOffPeak = "ev_off_peak"
)

// Fuel is "electricity" or "gas".
type Fuel string

const (
	Electricity Fuel = "electricity"
	Gas         Fuel = "gas"
)

// Rates fetches a rate listing (e.g. "standard-unit-rates", "day-unit-rates",
// "night-unit-rates", "standing-charges") for every period overlapping
// [from, to].
func (c *Client) Rates(ctx context.Context, fuel Fuel, tariffCode, kind string, from, to time.Time) ([]Rate, error) {
	ctx = withCall(ctx, "rates", map[string]string{"fuel": string(fuel), "tariff_code": tariffCode, "listing": kind})
	product, err := ProductCode(tariffCode)
	if err != nil {
		return nil, err
	}
	path := fmt.Sprintf("/products/%s/%s-tariffs/%s/%s/",
		url.PathEscape(product), fuel, url.PathEscape(tariffCode), kind)
	q := url.Values{}
	q.Set("period_from", from.UTC().Format(time.RFC3339))
	q.Set("period_to", to.UTC().Format(time.RFC3339))
	q.Set("page_size", "1500")

	var list rateList
	if err := c.get(ctx, path, q, &list); err != nil {
		return nil, err
	}
	return list.Results, nil
}

// filterPaymentMethod keeps rates for the preferred payment method plus those
// with no payment method. If that leaves nothing, all rates are kept.
func filterPaymentMethod(rates []Rate, paymentMethod string) []Rate {
	var out []Rate
	for _, r := range rates {
		if r.PaymentMethod == nil || strings.EqualFold(*r.PaymentMethod, paymentMethod) {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return rates
	}
	return out
}

// pickRate returns the rate in force at now.
func pickRate(rates []Rate, now time.Time) (Rate, bool) {
	for _, r := range rates {
		if r.covers(now) {
			return r, true
		}
	}
	return Rate{}, false
}

// offPeakRate returns the cheap rate nearest in time to now: the current rate
// if nothing nearby is cheaper (we are already off-peak, or the tariff is
// flat), otherwise the cheaper period closest to now. Looking for the nearest
// one rather than the cheapest copes with a price change part-way through the
// fetched window.
func offPeakRate(rates []Rate, now time.Time) (Rate, bool) {
	cur, ok := pickRate(rates, now)
	if !ok {
		return Rate{}, false
	}
	best, found := cur, false
	var bestDist time.Duration
	for _, r := range rates {
		if r.ValueIncVAT >= cur.ValueIncVAT {
			continue
		}
		if d := r.distance(now); !found || d < bestDist {
			best, bestDist, found = r, d, true
		}
	}
	return best, true
}

// ---- GraphQL: smart-charging devices and dispatches -----------------------

// Device is a smart-flex device (EV or charger) on the account.
type Device struct {
	ID         string `json:"id"`
	DeviceType string `json:"deviceType"`
}

// Dispatch is a planned smart-charging slot for a device.
type Dispatch struct {
	Start          time.Time `json:"start"`
	End            time.Time `json:"end"`
	Type           string    `json:"type"` // SMART, BOOST or TEST
	EnergyAddedKwh decimal   `json:"energyAddedKwh"`
}

func (d Dispatch) covers(t time.Time) bool { return !t.Before(d.Start) && t.Before(d.End) }

// decimal decodes a GraphQL Decimal, which may arrive as a string or number.
type decimal float64

func (d *decimal) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "null" || s == "" {
		*d = 0
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("decimal %q: %w", s, err)
	}
	*d = decimal(f)
	return nil
}

// EVDevices lists the account's electric-vehicle devices (cars or chargers
// that Octopus controls).
func (c *Client) EVDevices(ctx context.Context, account string) ([]Device, error) {
	ctx = withCall(ctx, "devices", nil)
	const q = `query devices($account: String!) {
  devices(accountNumber: $account) { id deviceType }
}`
	var out struct {
		Devices []Device `json:"devices"`
	}
	if err := c.graphql(ctx, q, map[string]any{"account": account}, &out); err != nil {
		return nil, err
	}
	var evs []Device
	for _, d := range out.Devices {
		if d.DeviceType == "ELECTRIC_VEHICLES" {
			evs = append(evs, d)
		}
	}
	return evs, nil
}

// PlannedDispatches returns the device's dispatches for roughly the next 24
// hours, including any in progress.
func (c *Client) PlannedDispatches(ctx context.Context, deviceID string) ([]Dispatch, error) {
	ctx = withCall(ctx, "flex_planned_dispatches", map[string]string{"device_id": deviceID})
	const q = `query dispatches($device: String!) {
  flexPlannedDispatches(deviceId: $device) { start end type energyAddedKwh }
}`
	var out struct {
		Dispatches []Dispatch `json:"flexPlannedDispatches"`
	}
	if err := c.graphql(ctx, q, map[string]any{"device": deviceID}, &out); err != nil {
		return nil, err
	}
	return out.Dispatches, nil
}

type gqlError struct {
	Message    string `json:"message"`
	Extensions struct {
		ErrorCode string `json:"errorCode"`
		ErrorType string `json:"errorType"`
	} `json:"extensions"`
}

// GraphQLError is returned when the response carries GraphQL errors.
type GraphQLError struct{ Errors []gqlError }

func (e *GraphQLError) Error() string {
	var parts []string
	for _, g := range e.Errors {
		if g.Extensions.ErrorCode != "" {
			parts = append(parts, g.Extensions.ErrorCode+": "+g.Message)
		} else {
			parts = append(parts, g.Message)
		}
	}
	return "octopus graphql: " + strings.Join(parts, "; ")
}

func (e *GraphQLError) isAuth() bool {
	for _, g := range e.Errors {
		m := strings.ToLower(g.Message)
		if g.Extensions.ErrorType == "AUTHORIZATION" || g.Extensions.ErrorCode == "KT-CT-1124" ||
			strings.Contains(m, "jwt") || strings.Contains(m, "token") || strings.Contains(m, "authoriz") {
			return true
		}
	}
	return false
}

// graphql runs an authenticated query, refreshing the token once if the
// server rejects it.
func (c *Client) graphql(ctx context.Context, query string, vars map[string]any, out any) error {
	for attempt := 0; ; attempt++ {
		tok, err := c.krakenToken(ctx)
		if err != nil {
			return err
		}
		var data json.RawMessage
		data, err = c.graphqlRaw(ctx, tok, query, vars, out)
		if err == nil {
			c.record(ctx, data)
		}
		var ge *GraphQLError
		var ae *APIError
		retry := (errors.As(err, &ge) && ge.isAuth()) || (errors.As(err, &ae) && ae.Status == http.StatusUnauthorized)
		if err == nil || !retry || attempt > 0 {
			return err
		}
		c.tokenMu.Lock()
		c.token = ""
		c.tokenMu.Unlock()
	}
}

// krakenToken returns a cached JWT, obtaining a new one from the API key when
// it is missing or within five minutes of expiry.
func (c *Client) krakenToken(ctx context.Context) (string, error) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if c.token != "" && time.Until(c.tokenExp) > 5*time.Minute {
		return c.token, nil
	}
	const q = `mutation token($key: String!) {
  obtainKrakenToken(input: {APIKey: $key}) { token payload }
}`
	var out struct {
		ObtainKrakenToken struct {
			Token   string `json:"token"`
			Payload struct {
				Exp int64 `json:"exp"`
			} `json:"payload"`
		} `json:"obtainKrakenToken"`
	}
	if _, err := c.graphqlRaw(ctx, "", q, map[string]any{"key": c.APIKey}, &out); err != nil {
		return "", fmt.Errorf("obtaining Kraken token: %w", err)
	}
	t := out.ObtainKrakenToken
	if t.Token == "" {
		return "", errors.New("obtaining Kraken token: empty token")
	}
	c.token = t.Token
	if t.Payload.Exp > 0 {
		c.tokenExp = time.Unix(t.Payload.Exp, 0)
	} else {
		c.tokenExp = time.Now().Add(55 * time.Minute)
	}
	return c.token, nil
}

// graphqlRaw posts one query, decodes its data into out and also returns the
// data object as received.
func (c *Client) graphqlRaw(ctx context.Context, token, query string, vars map[string]any, out any) (json.RawMessage, error) {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.GraphQLURL, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "octopus_iog_exporter/"+version.String())
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, &APIError{Status: resp.StatusCode, Path: "graphql", Body: strings.TrimSpace(string(b))}
	}
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []gqlError      `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return nil, fmt.Errorf("decoding graphql response: %w", err)
	}
	if len(env.Errors) > 0 {
		return nil, &GraphQLError{Errors: env.Errors}
	}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		return nil, errors.New("octopus graphql: empty data")
	}
	return env.Data, json.Unmarshal(env.Data, out)
}

// ---- REST HTTP -------------------------------------------------------------

// APIError is returned for non-2xx responses.
type APIError struct {
	Status int
	Path   string
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("octopus API %s: HTTP %d: %s", e.Path, e.Status, e.Body)
}

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	u := c.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	// Octopus REST uses HTTP basic auth with the API key as the username.
	// Product and rate endpoints are public, so it's optional there.
	if c.APIKey != "" {
		req.SetBasicAuth(c.APIKey, "")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "octopus_iog_exporter/"+version.String())

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &APIError{Status: resp.StatusCode, Path: path, Body: strings.TrimSpace(string(body))}
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decoding %s: %w", path, err)
	}
	c.record(ctx, body)
	return nil
}

var errNoActiveTariffs = errors.New("no active tariff agreements found on account")
