package config

// GeminiBillingConfig reads month-to-date Google Cloud spend for the Gemini API
// projects behind the proxy from each billing account's Cloud Billing export to
// BigQuery. The proxy only sees its own requests, so this is the only number that
// also counts use of the same keys outside the proxy.
type GeminiBillingConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// CredentialsFile is a service account key with BigQuery read access. When empty,
	// Application Default Credentials are used.
	CredentialsFile string `yaml:"credentials-file" json:"credentials-file"`
	// RefreshInterval is how long a reading is reused before BigQuery is queried
	// again (Go duration, default 30m). The export itself runs hours behind.
	RefreshInterval string                 `yaml:"refresh-interval" json:"refresh-interval"`
	Projects        []GeminiBillingProject `yaml:"projects" json:"projects"`
}

// GeminiBillingProject is one Google Cloud project with a monthly spend cap.
type GeminiBillingProject struct {
	ProjectID string `yaml:"project-id" json:"project-id"`
	Label     string `yaml:"label" json:"label"`
	// CapUSD is the project's monthly spend cap set in AI Studio.
	CapUSD float64 `yaml:"cap-usd" json:"cap-usd"`
	// ExportTable is the standard usage cost export table of the project's billing
	// account, as project.dataset.table.
	ExportTable string `yaml:"export-table" json:"export-table"`
	// JobProject runs (and pays for) the query. Defaults to ExportTable's project.
	JobProject string `yaml:"job-project" json:"job-project"`
}
