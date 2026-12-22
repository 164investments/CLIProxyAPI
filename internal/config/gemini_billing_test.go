package config

import "testing"

func TestGeminiBillingParsesFromV8ObservabilitySection(t *testing.T) {
	cfg, err := ParseConfigBytes([]byte(`
config-version: 8
observability:
    gemini-billing:
        enabled: true
        credentials-file: "/tmp/sa.json"
        refresh-interval: "15m"
        projects:
            - project-id: "proj-a"
              label: "164 Investments"
              cap-usd: 95
              export-table: "billing-a.billing_export.gcp_billing_export_v1_AAAAAA_BBBBBB_CCCCCC"
`))
	if err != nil {
		t.Fatalf("ParseConfigBytes: %v", err)
	}
	gb := cfg.GeminiBilling
	if !gb.Enabled || gb.CredentialsFile != "/tmp/sa.json" || gb.RefreshInterval != "15m" {
		t.Fatalf("unexpected gemini-billing settings: %+v", gb)
	}
	if len(gb.Projects) != 1 || gb.Projects[0].ProjectID != "proj-a" || gb.Projects[0].CapUSD != 95 {
		t.Fatalf("unexpected projects: %+v", gb.Projects)
	}
}

func TestGeminiBillingParsesFromLegacyTopLevelKey(t *testing.T) {
	cfg, err := ParseConfigBytes([]byte(`
gemini-billing:
    enabled: true
    projects:
        - project-id: "proj-b"
          cap-usd: 95
          export-table: "billing-b.ds.tbl"
`))
	if err != nil {
		t.Fatalf("ParseConfigBytes: %v", err)
	}
	if !cfg.GeminiBilling.Enabled || len(cfg.GeminiBilling.Projects) != 1 {
		t.Fatalf("unexpected gemini-billing: %+v", cfg.GeminiBilling)
	}
}
