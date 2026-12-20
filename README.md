# octopus_iog_exporter

A Prometheus exporter for **Octopus Energy (GB)** that reports the price being
charged right now, with first-class support for **Intelligent Octopus Go**:
separate prices for **EV charging** and **everything else**, taking the
car's smart-charging slots into account.

Every 5 minutes it polls Octopus for:

- the account's meter points and the tariff in force on each (REST),
- the rate timetable for each tariff, about a day either side of now (REST),
- on Intelligent tariffs, the EV's planned charging slots (GraphQL
  `flexPlannedDispatches`).

Prices are worked out **when Prometheus scrapes**, from that stored timetable
and slot list, so a slot starting at 14:07 or the 23:30 off-peak start shows up
on the very next scrape, not up to 5 minutes later. Scrapes never call Octopus.

## How Intelligent Octopus Go is priced

| Time | `load="ev"` | `load="home"` |
|---|---|---|
| Off-peak window (23:30–05:30) | off-peak | off-peak |
| `SMART` slot outside the window | **off-peak** | peak (off-peak with `-dispatch-whole-home`) |
| `BOOST` slot (you pressed "bump charge") | peak | peak |
| Anything else | peak | peak |

The prices themselves come from Octopus, not hard-coded numbers, so price
changes are picked up automatically. Octopus publishes them in two ways, and
the exporter asks each product which one it uses:

- **Current Intelligent Octopus Go products** (tariff codes like
  `E-1R-IOG-SMB-VAR-26-10-29-H`, including "Go Max") are "four-rate EV"
  tariffs: open-ended `day` and `night` rates for the home, and separate
  `ev_peak` and `ev_off_peak` rates for the car. These carry no times, so
  the exporter applies the off-peak window itself: `-off-peak-window`
  (default `23:30-05:30`, as Octopus describes the product) in
  `-timezone` (default `Europe/London`, so it follows BST).
- **Older Intelligent products** (`INTELLI-VAR-...`) publish one timetable
  already split into peak and off-peak slots; the window comes from that.

Whether the rest of the house also gets the cheap rate during smart slots
outside the window has varied between Octopus terms and accounts, so it is a
setting: off by default (EV only), `-dispatch-whole-home` to turn it on.
Check your current Intelligent Octopus Go terms and set it to match.

For non-Intelligent tariffs, `ev` and `home` are both just the current rate.

## Container image

Images for `linux/amd64` and `linux/arm64` are published to the GitHub
Container Registry:

```sh
docker pull ghcr.io/yaytay/octopus_iog_exporter:latest
```

Each release is also tagged with its version, e.g.
`ghcr.io/yaytay/octopus_iog_exporter:1.0.0`.

## Build

```sh
go test ./...
go build -o octopus_iog_exporter .
./octopus_iog_exporter -version
```

The image is built by [GoReleaser](https://goreleaser.com/) from
`.goreleaser.yaml`. The `Dockerfile` only copies in a binary that GoReleaser
has already built, so plain `docker build` does not work. To build the
binaries and images locally without publishing anything:

```sh
GITHUB_REPOSITORY_OWNER=yaytay goreleaser release --snapshot --clean --skip=publish
```

### CI and releases

- **Build and Test** (`.github/workflows/build-test.yml`) runs a GoReleaser
  snapshot build (binaries and images) on every push and pull request.
  Nothing is published.
- **Release** (`.github/workflows/release.yml`) runs when a version tag such
  as `1.0.0` is pushed. It builds the binaries and images, pushes the images
  to `ghcr.io/<owner>/octopus_iog_exporter` (as `<version>` and `latest`) and
  creates a GitHub release.

```sh
git tag -a 1.0.0 -m "1.0.0"
git push origin 1.0.0
```

## Configure

| Setting | Env var | Flag | Default |
|---|---|---|---|
| API key (required) | `OCTOPUS_API_KEY` or `OCTOPUS_API_KEY_FILE` | – | – |
| Account number (required, e.g. `A-1234ABCD`) | `OCTOPUS_ACCOUNT_NUMBER` or `OCTOPUS_ACCOUNT_NUMBER_FILE` | – | – |
| Listen address | `OCTOPUS_LISTEN_ADDRESS` | `-listen` | `:9862` |
| Metrics path | `OCTOPUS_METRICS_PATH` | `-metrics-path` | `/metrics` |
| Poll interval | `OCTOPUS_POLL_INTERVAL` | `-interval` | `5m` |
| Preferred payment method | `OCTOPUS_PAYMENT_METHOD` | `-payment-method` | `DIRECT_DEBIT` |
| EV device to track | `OCTOPUS_EV_DEVICE_ID` | `-ev-device-id` | every EV device on the account |
| Smart slots cheap for whole home | `OCTOPUS_DISPATCH_WHOLE_HOME=true` | `-dispatch-whole-home` | `false` |
| Off-peak window (four-rate tariffs) | `OCTOPUS_OFF_PEAK_WINDOW` | `-off-peak-window` | `23:30-05:30` |
| Timezone of that window and of "today"/"yesterday" | `OCTOPUS_TIMEZONE` | `-timezone` | `Europe/London` |
| Minimum time between smart meter data fetches | `OCTOPUS_USAGE_INTERVAL` | `-usage-interval` | `30m` |

Get your API key from the Octopus dashboard (Personal details → API access).
The same key is used for the REST API and, via a short-lived token, for GraphQL.
Credentials are read only from the environment or a file, never from flags, so
they don't show up in process listings. Prefer the `*_FILE` variants with a
secret manager (Docker/Kubernetes secrets, Vault agent, etc.) over plain env vars.

```sh
docker run -d -p 9862:9862 \
  -e OCTOPUS_ACCOUNT_NUMBER_FILE=/run/secrets/octopus_account \
  -e OCTOPUS_API_KEY_FILE=/run/secrets/octopus_api_key \
  -v /path/to/secrets:/run/secrets:ro \
  ghcr.io/yaytay/octopus_iog_exporter:latest
```

Prometheus (scrape more often than the poll so slot changes land promptly):

```yaml
scrape_configs:
  - job_name: octopus
    scrape_interval: 30s
    static_configs:
      - targets: ['localhost:9862']
```

## Health check

The image has no shell or tools, so the exporter checks itself:

- `GET /health` returns `200` with a small JSON status while the exporter
  is serving and its poll loop is running, and `503` if polling has stalled
  (no poll has finished in twice the poll interval plus 2 minutes).
- `octopus_iog_exporter -health` calls `/health` on the exporter already
  running on the listen address (`-listen` / `OCTOPUS_LISTEN_ADDRESS`) and
  exits `0` if healthy, `1` if not. It needs no credentials.

The image's `HEALTHCHECK` runs `-health` every 30 seconds, so `docker ps`
shows the container as `healthy` or `unhealthy`.

Health doesn't depend on Octopus being reachable: restarting the container
wouldn't fix an Octopus outage, and the exporter keeps serving the last data
it fetched. Alert on `octopus_up == 0` or a stale
`octopus_last_success_timestamp_seconds` for that instead.

Kubernetes ignores the image's `HEALTHCHECK`; use the endpoint directly:

```yaml
livenessProbe:
  httpGet:
    path: /health
    port: 9862
  periodSeconds: 30
  failureThreshold: 3
```

## Metrics

| Metric | Labels | Meaning |
|---|---|---|
| `octopus_electricity_price_pence_per_kwh` | `meter_point`, `tariff_code`, `load` (`ev`/`home`), `vat` | **Price being charged now**, per load |
| `octopus_unit_rate_pence_per_kwh` | `fuel`, `meter_point`, `direction`, `tariff_code`, `register`, `vat` | Published rate for the current time slot (ignores charging slots) |
| `octopus_unit_rate_valid_to_timestamp_seconds` | as above minus `vat` | When the current time slot ends |
| `octopus_standing_charge_pence_per_day` | `fuel`, `meter_point`, `direction`, `tariff_code`, `vat` | Standing charge now |
| `octopus_ev_dispatch_active` | `device_id`, `type` (`SMART`/`BOOST`/`TEST`) | 1 while a slot of that type is running |
| `octopus_ev_dispatch_start_timestamp_seconds` / `_end_` | `device_id`, `type` | Current or next slot of that type |
| `octopus_ev_dispatches_planned` | `device_id` | Number of current and future slots |
| `octopus_ev_dispatches_planned_energy_kwh` | `device_id` | kWh Octopus plans to add in those slots |
| `octopus_electricity_usage_kwh` | `meter_point`, `period` (`today`/`yesterday`), `load` (`total`/`ev`/`home`) | Metered use Octopus has received, split EV vs home (see below) |
| `octopus_electricity_usage_intervals` | `meter_point`, `period` | Half-hours of meter data Octopus has for the period (48 = full day) |
| `octopus_electricity_usage_data_until_timestamp_seconds` | `meter_point` | End of the latest half-hour of meter data |
| `octopus_ev_charged_kwh` | `device_id`, `period`, `type` (`SMART`/`BOOST`) | Energy added by charging sessions |
| `octopus_ev_charge_cost_pence` | `device_id`, `period`, `type` | What Octopus charges for those sessions |
| `octopus_up` | – | 1 if the last poll fully succeeded |
| `octopus_last_success_timestamp_seconds` | – | Time of the last fully successful poll |
| `octopus_poll_errors_total` | – | Errors seen while polling |
| `octopus_poll_duration_seconds` | – | Duration of the last poll |

Other label values: `fuel` = `electricity`/`gas`; `direction` = `import`/`export`
(Outgoing tariffs); `register` = whichever unit rates the tariff publishes:
`standard`; `day`/`night` (Economy 7, and the home rates on four-rate
Intelligent Go); `ev_peak`/`ev_off_peak` (the EV rates on four-rate
Intelligent Go); `vat` = `inc`/`exc`. `meter_point` is the MPAN or MPRN.

If a tariff's rate listing has no rate covering the current time, the poll
reports an error and `octopus_up` is 0, rather than the metric just being
absent.

Example queries:

```promql
# What charging the car costs right now (p/kWh inc VAT)
octopus_electricity_price_pence_per_kwh{load="ev",vat="inc"}

# What running the house costs right now
octopus_electricity_price_pence_per_kwh{load="home",vat="inc"}

# Is the car on a cheap smart slot outside the off-peak window?
octopus_ev_dispatch_active{type="SMART"} == 1

# Alert if data is stale
time() - octopus_last_success_timestamp_seconds > 900

# Yesterday's split, as Octopus sees it
octopus_electricity_usage_kwh{period="yesterday"}

# How many hours behind the meter data is
(time() - octopus_electricity_usage_data_until_timestamp_seconds) / 3600

# EV energy and cost so far today
sum by (period) (octopus_ev_charged_kwh{period="today"})
sum by (period) (octopus_ev_charge_cost_pence{period="today"}) / 100
```

## Usage: what Octopus thinks you are using

Without an Octopus Home Mini there is no live consumption feed. Octopus
knows about your usage from two places, and the exporter reports both:

1. **Charging sessions** from your car or charger (GraphQL
   `chargingSessions`): start, end and kWh added per session, tagged
   `SMART` or `BOOST`. These arrive soon after a session ends, so
   `octopus_ev_charged_kwh` is fairly current. Public charging (Electroverse)
   is excluded. Octopus may also give a cost per session; at the time of
   writing it returns none, so `octopus_ev_charge_cost_pence` only appears
   when it does.
2. **Smart meter half-hourly readings** (REST consumption) for the whole
   property, EV included. These reach Octopus in batches from the meter
   network, usually by the next day, so "today" is often partial or empty.
   `octopus_electricity_usage_intervals` and
   `octopus_electricity_usage_data_until_timestamp_seconds` show how far the
   data has got.

`octopus_electricity_usage_kwh` combines them for the half-hours the meter
data covers: `total` is metered, `ev` is session energy falling in those
half-hours, and `home` is `total - ev`. Restricting EV to the same half-hours
keeps the three consistent while meter data is incomplete. Where there is no
meter data yet for a period, no kWh figure is reported (rather than a
misleading 0).

### When within a session did the car charge?

A session runs from plug-in to unplug (or the end of the off-peak window),
but the car only draws power in its charging slots, and Octopus's session
record doesn't say when those were. That matters when a session crosses
midnight (which day gets the energy) and when meter data covers only part
of it. The exporter places each session's energy using the best evidence
it has:

1. **Slots it saw while polling.** Every 5 minutes it records any planned
   slot that has started, keeping three days. While the exporter runs
   continuously this gives the actual charging times. It's held in memory,
   so a restart loses it for sessions already under way.
2. **The meter readings.** Use above the quietest half-hour in the two hours
   before plug-in, capped at the charger's power (worked out from Octopus's
   slot plans, e.g. 3.6 kWh per 30-minute slot = 7.2 kW) so other overnight
   loads like a home battery aren't counted as EV. If the readings stop
   part-way through the session, the energy they don't account for is
   spread over the rest.
3. **Evenly across the session**, as a last resort.

Caveats:
- Session energy is what the car/charger reports as added; the meter
  measures what came from the grid, so charging losses end up in `home`. If
  the EV figure ever exceeds the metered total for a period, `home` is
  clamped to 0.
- With no slot history, the meter-based placement can be thrown by another
  large load running at the same time as the car (up to the charger's
  power). Daily EV totals are unaffected; only which half-hour or day the
  energy lands in can shift.
- Sessions are only fetched when the account has an Intelligent tariff and an
  EV device; meter readings are fetched for every import electricity meter.

## Raw API values (`octopus_api_*`)

Everything above except these metrics involves some calculation by the
exporter (picking the rate in force, splitting EV from home, and so on).
For checking figures with Octopus, the `octopus_api_*` metrics give the
values exactly as the Octopus API returned them, with no calculation:

- the number is the API's own value, in the API's units and sign (planned
  dispatch energy stays negative, as Octopus sends it);
- labels are named after the API fields and hold the API's strings,
  timestamps included, exactly as sent (`"2026-12-16T22:09:00+00:00"`);
- an API `null` is an empty label; a null value gives no series (except
  planned dispatch energy, shown as `NaN`);
- nothing is filtered: past agreements, every payment method's rates, and
  zero-energy sessions all appear.

| Metric | Source (API call → field) |
|---|---|
| `octopus_api_electricity_meter{mpan, is_export, serial_number}` | REST `/accounts/{n}/` → `electricity_meter_points[].meters[]` (value 1) |
| `octopus_api_electricity_agreement{mpan, tariff_code, valid_from, valid_to}` | same → `electricity_meter_points[].agreements[]` (value 1) |
| `octopus_api_gas_meter`, `octopus_api_gas_agreement` | same, `gas_meter_points[]` (keyed by `mprn`) |
| `octopus_api_rate{fuel, tariff_code, listing, valid_from, valid_to, payment_method, field}` | REST `/products/…/{listing}/` → `results[].value_exc_vat` / `value_inc_vat` (pence) |
| `octopus_api_consumption{mpan, serial_number, interval_start, interval_end}` | REST `…/meters/{serial}/consumption/` → `results[].consumption` (kWh) |
| `octopus_api_device{device_id, device_type}` | GraphQL `devices` → `id`, `deviceType` (value 1) |
| `octopus_api_flex_planned_dispatch_energy_added_kwh{device_id, start, end, type}` | GraphQL `flexPlannedDispatches` → `energyAddedKwh` |
| `octopus_api_charging_session_energy_added{device_id, start, end, type, unit}` | GraphQL `chargingSessions` → `energyAdded.value` |
| `octopus_api_charging_session_cost_amount_minor_units{device_id, start, end, type}` | same → `cost.amountAsMinorUnits` (only when not null) |
| `octopus_api_fetched_timestamp_seconds{call, request}` | when the exporter last received that response (exporter's clock) |

Each series reflects the latest successful response to that request. If a
call fails, the previous response stays until it is a day old, so check
`octopus_api_fetched_timestamp_seconds` for its age. The values only cover
the ranges the exporter asks for: rates from 24 hours ago to 24 hours
ahead, consumption from the start of the day before yesterday, and charging
sessions over the same period. The account response also holds details such
as the address; those are never exported.

Series with timestamps in their labels come and go as the window moves
(about 48 new consumption series a day). That suits a home Prometheus; if
you want to keep them out of long-term storage, drop `octopus_api_.*` with
`metric_relabel_configs`.

## Behaviour notes

- If a request fails, the last fetched timetable and slots keep being used; as
  they are matched against the clock at scrape time, values simply disappear
  once they are no longer in force. `octopus_up` drops to 0 meanwhile.
- Slots are only as current as the last poll: if Octopus reschedules or
  cancels a slot, the exporter sees it on the next 5-minute poll.
- Octopus is reported to cap smart charging billed at the off-peak rate
  (around 6 hours a day). The dispatch API doesn't mark slots beyond a cap,
  so the exporter treats every `SMART` slot as off-peak; if you regularly
  charge for more than that outside the window, the `ev` price may read low.
- Moved-out properties and expired agreements are ignored.
- Economy 7-style dual-rate tariffs: the API gives day and night prices but
  not the switch-over times (they depend on the meter), so both are exported
  as unit rates and no `ev`/`home` price is produced.
- Gas consumption isn't reported (SMETS2 gas meters report in m³, which
  needs a conversion factor to kWh).
