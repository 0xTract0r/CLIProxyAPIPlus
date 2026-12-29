package config

// TitleTarget is a registered route. Credentials and base URLs belong to
// the provider configuration and are never accepted by the title API.
type TitleTarget struct {
	Provider string `yaml:"provider" json:"provider"`
	Model    string `yaml:"model" json:"model"`
}

type TitleRouting struct {
	Primary         TitleTarget `yaml:"primary" json:"primary"`
	Fallback        TitleTarget `yaml:"fallback" json:"fallback"`
	FallbackEnabled bool        `yaml:"fallback-enabled" json:"fallback_enabled"`
	IntervalMinutes int         `yaml:"interval-minutes" json:"interval_minutes"`
}
