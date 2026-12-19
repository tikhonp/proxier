// Package conf declares the subscriptions module's settings section and keys.
package conf

import (
	"time"

	"github.com/tikhonp/proxier/internal/platform/geoip"
	"github.com/tikhonp/proxier/internal/platform/settings"
)

const (
	LinkLanguage      = "subscriptions.link_language"
	ExpiryWarning     = "subscriptions.expiry_warning"
	AlertNetworks     = "subscriptions.alert_networks"
	AlertApps         = "subscriptions.alert_apps"
	NetworkCountryURL = "subscriptions.network_country_url"
	Tombstone         = "subscriptions.tombstone"
	FetchRetention    = "subscriptions.fetch_retention"
	CutOffRotates     = "subscriptions.cutoff_rotates"
)

const day = 24 * time.Hour

// Section is the module's settings section (Settings → Subscriptions).
var Section = settings.Section{
	Name: "subscriptions", Module: "subscriptions",
	Fields: []settings.Field{
		{Key: LinkLanguage, Kind: settings.Enum, Default: "ru", Options: []string{"en", "ru"}},
		{Key: ExpiryWarning, Kind: settings.Duration, Default: "72h0m0s", Min: int64(time.Hour), Max: int64(30 * day)},
		{Key: AlertNetworks, Kind: settings.Int, Default: "10", Min: 1, Max: 1000},
		{Key: AlertApps, Kind: settings.Int, Default: "5", Min: 1, Max: 1000},
		{Key: NetworkCountryURL, Kind: settings.String, Default: "https://ipinfo.io/{ip}/country", MaxLen: 300, Validate: geoip.ValidateURL},
		{Key: Tombstone, Kind: settings.Duration, Default: "720h0m0s", Min: int64(day), Max: int64(365 * day)},
		{Key: FetchRetention, Kind: settings.Duration, Default: "2160h0m0s", Min: int64(7 * day), Max: int64(365 * day)},
		{Key: CutOffRotates, Kind: settings.Bool, Default: "false"},
	},
}
