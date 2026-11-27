# Weather conditions tick: spec

Status: **service built, no data source yet.** The `weather`/`conditions` service
publishes this tick today with `provider: "none"`, so the subject, payload shape,
recording and staleness handling exist and can be built against. Adding a real
source means writing one provider (see [Providers](#providers)); nothing on the
bus changes.

## Why the pool needs it

| Question | Weather inputs |
|---|---|
| How fast is the pool losing heat? Is heating worth it right now? | air temperature, wind, humidity, cloud cover |
| How much free heat is the sun adding? | solar irradiance, cloud cover, UV |
| Why did the water level / chemistry move? | rain (rate and totals), evaporation drivers (wind, humidity, temperature) |
| Should the pump run for freeze protection? | air temperature, dew point |

## Subjects

| Subject | When |
|---|---|
| `gorai.<robot_id>.weather.data` | Every tick (`tick_interval`, on the wall-clock boundary; default every minute) |
| `gorai.<robot_id>.weather.event` | When the source goes down or comes back |

The component name defaults to `weather`; `robot_id` is `pool` in this robot.

## `.data` payload

Every tick re-publishes the **latest known observation**, so consumers always have a
current value at the tick rate even though sources update far less often (typically
every 5–60 minutes). `ts` is the tick time; `observed_at` and `age_s` say how old the
observation is. Recorded as a time series, this is a step function sampled each tick.

Always present:

| Key | Type | Notes |
|---|---|---|
| `ts` | RFC 3339 | Tick time (UTC) |
| `provider` | string | Source in use (`none`, later e.g. `open-meteo`, `nws`, `ecowitt`) |
| `stale` | bool | `true` when there is no observation, or it is older than `max_age` |

Present when an observation exists (also while stale, so you can see how old it is):

| Key | Type | Notes |
|---|---|---|
| `observed_at` | RFC 3339 | When the source measured it |
| `age_s` | number | `ts - observed_at`, seconds |
| `station` | string | Source's station/grid ID, if it has one. Recorded as a label |

**Measurements**, only when fresh (`stale: false`), and only those the source
reports. A missing field means "unknown", never `0`:

| Key | Unit | Notes |
|---|---|---|
| `air_temp_c` | °C | |
| `feels_like_c` | °C | Apparent temperature |
| `dew_point_c` | °C | |
| `humidity_pct` | % | Relative humidity |
| `pressure_hpa` | hPa | Sea-level pressure |
| `wind_speed_mps` | m/s | Sustained |
| `wind_gust_mps` | m/s | |
| `wind_dir_deg` | ° | Direction the wind comes **from**, 0 = north |
| `cloud_cover_pct` | % | |
| `solar_irradiance_w_m2` | W/m² | Global horizontal irradiance |
| `uv_index` | index | |
| `raining` | bool | Precipitation happening now |
| `precip_rate_mm_h` | mm/h | |
| `precip_last_hour_mm` | mm | |
| `precip_today_mm` | mm | Since local midnight |
| `condition` | string | One of the codes below |
| `condition_text` | string | Source's own description, for display only |

Metric units throughout, matching `gorai-aquatemp` (°C). Convert for display, not on
the bus.

### `condition` codes

Coarse on purpose, so every source can map onto them. The number is what the recorder
stores as `weather_condition`.

| Code | Number |
|---|---|
| `unknown` | -1 |
| `clear` | 0 |
| `partly_cloudy` | 1 |
| `cloudy` | 2 |
| `fog` | 3 |
| `drizzle` | 4 |
| `rain` | 5 |
| `heavy_rain` | 6 |
| `snow` | 7 |
| `sleet` | 8 |
| `thunderstorm` | 9 |

### Examples

```json
{"ts":"2026-11-27T12:00:00Z","provider":"none","stale":true}
```

```json
{"ts":"2026-11-27T12:00:00Z","provider":"open-meteo","stale":false,
 "observed_at":"2026-11-27T11:45:00Z","age_s":900,"station":"37.77,-122.42",
 "air_temp_c":14.2,"humidity_pct":71,"wind_speed_mps":3.1,"wind_gust_mps":6.4,
 "wind_dir_deg":250,"cloud_cover_pct":40,"solar_irradiance_w_m2":310,"uv_index":2,
 "raining":false,"condition":"partly_cloudy","condition_text":"Partly cloudy"}
```

## `.event` payload

Same shape as the pool components' events:

```json
{"ts":"...","kind":"source_down","reason":"no_source"}
{"ts":"...","kind":"source_down","reason":"provider_error","error":"..."}
{"ts":"...","kind":"source_down","reason":"stale","age_s":2400}
{"ts":"...","kind":"source_up","observed_at":"..."}
```

- `no_source`: the provider has no data source configured (`none`). Published once at start.
- `provider_error`: the last fetch failed and there is no fresh observation to fall back on.
- `stale`: fetches succeed but the newest observation is older than `max_age`.
- Each is published once per transition, not every tick.

## Configuration

```json
{
  "name": "weather", "type": "weather", "model": "conditions",
  "attributes": {
    "robot_id": "pool",
    "provider": "none",
    "tick_interval": "1m",
    "poll_interval": "10m",
    "max_age": "90m",
    "location": { "latitude": 37.7749, "longitude": -122.4194 }
  }
}
```

| Attribute | Default | Notes |
|---|---|---|
| `provider` | `none` | Which source to use |
| `tick_interval` | `1m` | 1s–1h, must divide an hour |
| `poll_interval` | `10m` | How often to ask the provider. Minimum `1m`; respect the source's rate limits |
| `max_age` | `90m` | Older observations are reported as stale |
| `location` | | `latitude`/`longitude`, required by location-based providers |

## Providers

A provider is one Go type:

```go
type Provider interface {
    Name() string
    Fetch(ctx context.Context) (Observation, error) // newest observation
}
```

Register a constructor in `services/weather` and select it with `provider`. Return
`ErrNoSource` if there is nothing to fetch.

Candidates, to decide on when the data flow is sourced:

| Source | Pros | Cons |
|---|---|---|
| Local station (Ecowitt / Ambient / Davis / Tempest) over LAN | Measures *this* yard; solar and rain are local; works offline | Hardware; vendor-specific protocols |
| [Open-Meteo](https://open-meteo.com/) | Free, no key, worldwide, has irradiance | Model data, not a measurement at the pool |
| [NWS api.weather.gov](https://www.weather.gov/documentation/services-web-api) | Free, official US station observations | US only; nearest station may be miles away; no irradiance |
| OpenWeatherMap / Tomorrow.io | Rich fields | API key; rate limits; paid tiers |

Open questions for sourcing:

1. Local hardware or a web service (or a local station with a web fallback)?
2. If a web service: which, and what poll rate its terms allow.
3. Do we need forecasts (for example "it will be sunny for the next 4h, don't heat")?
   That would be a separate `.forecast` message, not part of this tick.
