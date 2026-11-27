package weather

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
)

// ErrNoSource means the provider has nothing to fetch from (the "none"
// provider, or a provider that is not configured).
var ErrNoSource = errors.New("no weather data source configured")

// Condition is a coarse sky/precipitation code; see docs/weather.md.
type Condition string

// Condition codes. Every provider maps its own descriptions onto these.
const (
	ConditionUnknown      Condition = "unknown"
	ConditionClear        Condition = "clear"
	ConditionPartlyCloudy Condition = "partly_cloudy"
	ConditionCloudy       Condition = "cloudy"
	ConditionFog          Condition = "fog"
	ConditionDrizzle      Condition = "drizzle"
	ConditionRain         Condition = "rain"
	ConditionHeavyRain    Condition = "heavy_rain"
	ConditionSnow         Condition = "snow"
	ConditionSleet        Condition = "sleet"
	ConditionThunderstorm Condition = "thunderstorm"
)

// Observation is one reading from a provider. Nil fields are unknown and are
// left out of the payload, never sent as zero.
type Observation struct {
	ObservedAt time.Time
	Station    string

	AirTempC           *float64
	FeelsLikeC         *float64
	DewPointC          *float64
	HumidityPct        *float64
	PressureHPa        *float64
	WindSpeedMps       *float64
	WindGustMps        *float64
	WindDirDeg         *float64
	CloudCoverPct      *float64
	SolarIrradianceWm2 *float64
	UVIndex            *float64
	Raining            *bool
	PrecipRateMmH      *float64
	PrecipLastHourMm   *float64
	PrecipTodayMm      *float64
	Condition          Condition
	ConditionText      string
}

// Provider fetches the newest observation from one data source.
type Provider interface {
	Name() string
	Fetch(ctx context.Context) (Observation, error)
}

// ProviderConfig is what a provider constructor gets from the service config.
type ProviderConfig struct {
	Latitude, Longitude float64
	HasLocation         bool
	// Attributes holds the provider's own settings (the "provider_config"
	// attribute), for keys such as an API token or a station address.
	Attributes map[string]any
}

// ProviderConstructor builds a provider.
type ProviderConstructor func(ProviderConfig) (Provider, error)

var providers = map[string]ProviderConstructor{
	"none": func(ProviderConfig) (Provider, error) { return noneProvider{}, nil },
}

// RegisterProvider makes a provider selectable by name. Call it from init().
func RegisterProvider(name string, ctor ProviderConstructor) {
	providers[name] = ctor
}

func newProvider(name string, cfg ProviderConfig) (Provider, error) {
	ctor, ok := providers[name]
	if !ok {
		names := make([]string, 0, len(providers))
		for n := range providers {
			names = append(names, n)
		}
		sort.Strings(names)
		return nil, fmt.Errorf("unknown provider %q (have: %v)", name, names)
	}
	return ctor(cfg)
}

// noneProvider is the placeholder until a real data source exists.
type noneProvider struct{}

func (noneProvider) Name() string { return "none" }

func (noneProvider) Fetch(context.Context) (Observation, error) { return Observation{}, ErrNoSource }
