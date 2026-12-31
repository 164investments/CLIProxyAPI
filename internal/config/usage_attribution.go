package config

type UsageAttributionConfig struct {
	Enabled         bool                             `yaml:"enabled" json:"enabled"`
	DataPath        string                           `yaml:"data-path" json:"data-path"`
	RetentionDays   int                              `yaml:"retention-days" json:"retention-days"`
	ClientKeyLabels map[string]UsageAttributionLabel `yaml:"client-key-labels" json:"client-key-labels"`
}

type UsageAttributionLabel struct {
	User     string `yaml:"user" json:"user"`
	Business string `yaml:"business" json:"business"`
	Project  string `yaml:"project" json:"project"`
	Computer string `yaml:"computer" json:"computer"`
	Feature  string `yaml:"feature" json:"feature"`
}
