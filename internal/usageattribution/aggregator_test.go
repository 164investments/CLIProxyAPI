package usageattribution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestSanitizeAccountNeverLeaksSecrets(t *testing.T) {
	cases := []struct {
		name      string
		source    string
		authID    string
		authIndex string
		clientKey string
		want      string
	}{
		{
			name:   "oauth email in source",
			source: "user@example.com",
			want:   "user@example.com",
		},
		{
			name:   "email extracted from auth filename",
			source: "",
			authID: "claude-27941753-User@Example.com.json",
			want:   "user@example.com",
		},
		{
			name:   "email extracted from codex pro auth filename",
			source: "",
			authID: "codex-028a4340-team@example.org-pro.json",
			want:   "team@example.org",
		},
		{
			name:      "sk key in source is redacted",
			source:    "sk-ant-api03-verysecretvalue1234567890",
			authIndex: "abcdef1234567890",
			want:      "auth-abcdef12",
		},
		{
			name:      "google API key in source is redacted",
			source:    "AIzaSyD1234567890abcdefghijklmnop",
			authID:    "nb3-free-credits",
			authIndex: "99887766",
			want:      "nb3-free-credits",
		},
		{
			name:      "client key echoed as source is redacted",
			source:    "my-client-key-secret",
			clientKey: "my-client-key-secret",
			authIndex: "1122334455",
			want:      "auth-11223344",
		},
		{
			name:      "opaque long token without email is redacted",
			source:    "SSBtnc5TQG7rXTHZkjTNMsBU8iXE_IwtfiV39W7WmdFFJCKU3Ro8GQ",
			authIndex: "deadbeef01",
			want:      "auth-deadbeef",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeAccount(tc.source, tc.authID, tc.authIndex, tc.clientKey)
			if got != tc.want {
				t.Fatalf("sanitizeAccount(%q, %q, %q) = %q, want %q", tc.source, tc.authID, tc.authIndex, got, tc.want)
			}
		})
	}
}

func TestNormalizeUserAgent(t *testing.T) {
	cases := map[string]string{
		"":                                   "unknown",
		"claude-cli/2.1.325 (external, cli)": "claude-cli/2.1",
		"codex_cli_rs/0.180.0 (Mac OS 15.3)": "codex_cli_rs/0.180",
		"python-httpx/0.28.1":                "python-httpx/0.28",
		"Anthropic/JS 0.39.0":                "Anthropic/JS",
		"curl/8.7.1":                         "curl/8.7",
	}
	for in, want := range cases {
		if got := normalizeUserAgent(in); got != want {
			t.Errorf("normalizeUserAgent(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPricingAndCacheHitRate(t *testing.T) {
	// Claude Opus: 1M uncached input ($15) + 1M cache write ($18.75) + 10M cache read ($15) + 1M output ($75) = $123.75
	got := EstimateUSD("claude", "claude-opus-5-6", 1_000_000, 10_000_000, 1_000_000, 1_000_000, 13_000_000)
	if math.Abs(got-123.75) > 0.01 {
		t.Fatalf("Claude Opus exact USD = %.4f, want 123.75", got)
	}

	// Legacy Claude Opus row without cache split: total 10,000,000, input 0, output 0 -> inferred 10M cache read ($15)
	legacy := EstimateUSD("claude", "claude-opus-5-6", 0, 0, 0, 0, 10_000_000)
	if math.Abs(legacy-15.0) > 0.01 {
		t.Fatalf("Claude Opus legacy USD = %.4f, want 15.00", legacy)
	}

	// Codex Astra: input=2,000,000 includes cache_read=1,500,000 -> uncached=500,000 ($1.25) + read=1.5M ($0.375) + output=100k ($1.00) = $2.625
	codex := EstimateUSD("codex", "gpt-6.3-astra", 2_000_000, 1_500_000, 0, 100_000, 2_100_000)
	if math.Abs(codex-2.625) > 0.01 {
		t.Fatalf("Codex Astra USD = %.4f, want 2.625", codex)
	}

	read, prompt, ok := promptTokensForCacheRate("claude", "claude-opus-5-6", 100, 800, 100)
	if !ok || read != 800 || prompt != 1000 {
		t.Fatalf("promptTokensForCacheRate(claude) = (%d, %d, %v), want (800, 1000, true)", read, prompt, ok)
	}
	if _, _, okLegacy := promptTokensForCacheRate("claude", "claude-opus-5-6", 100, 0, 0); okLegacy {
		t.Fatalf("expected legacy row without cache fields to report ok=false")
	}
}

func TestHandleUsagePersistReloadAndQuery(t *testing.T) {
	tmpDir := t.TempDir()
	ledgerPath := filepath.Join(tmpDir, "usage", "attribution.jsonl")
	if err := os.MkdirAll(filepath.Dir(ledgerPath), 0o700); err != nil {
		t.Fatal(err)
	}

	// Seed a legacy 14-field row to ensure backward-compatible loading.
	legacyRow := map[string]any{
		"Timestamp":    time.Now().Add(-2 * time.Hour).Format(time.RFC3339),
		"User":         "unattributed",
		"Project":      "staykit",
		"Business":     "Simply VRM",
		"Computer":     "unattributed",
		"Client":       "Simply VRM",
		"Provider":     "claude",
		"Model":        "claude-opus-5-6",
		"Requests":     1,
		"TotalTokens":  30000,
		"InputTokens":  10,
		"OutputTokens": 400,
		"LatencyMs":    1200,
		"Failed":       false,
	}
	b, _ := json.Marshal(legacyRow)
	if err := os.WriteFile(ledgerPath, append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	clientKey := "test-hayden-key-123"
	cfg := config.UsageAttributionConfig{
		Enabled:       true,
		DataPath:      ledgerPath,
		RetentionDays: 90,
		ClientKeyLabels: map[string]config.UsageAttributionLabel{
			sha256Hex(clientKey): {
				User:     "hayden",
				Business: "Simply VRM",
			},
		},
	}

	agg := NewAggregator()
	defer agg.Close()
	if err := agg.Configure(cfg, tmpDir); err != nil {
		t.Fatalf("Configure failed: %v", err)
	}

	ctx := logging.WithEndpoint(context.Background(), "POST /v1/messages")
	ctx = logging.WithResponseStatusHolder(ctx)
	logging.SetResponseStatus(ctx, 200)
	ctx = logging.WithClientRequestMetadata(ctx, logging.ClientRequestMetadata{
		UserAgent:       "claude-cli/2.1.325 (external, cli)",
		SessionID:       "sess-child-1",
		ParentSessionID: "sess-root-1",
		NodeKind:        "subagent",
		Feature:         "pricing-audit",
		IsCompaction:    true,
	})

	agg.HandleUsage(ctx, usage.Record{
		RequestID:       "req-1",
		TraceID:         "abcd1234",
		Provider:        "claude",
		Model:           "claude-opus-5-6",
		ResponseModel:   "claude-opus-5-6",
		APIKey:          clientKey,
		Source:          "user@example.com",
		AuthID:          "claude-27941753-user@example.com.json",
		AuthIndex:       "4e990c8e5ce29369",
		ReasoningEffort: "high",
		Latency:         3500 * time.Millisecond,
		Detail: usage.Detail{
			InputTokens:         500,
			CacheReadTokens:     220000,
			CacheCreationTokens: 10000,
			OutputTokens:        2500,
			ReasoningTokens:     1200,
			TotalTokens:         233000,
		},
	})

	// Reload into a fresh aggregator to prove full JSONL round-trip.
	reloaded := NewAggregator()
	defer reloaded.Close()
	if err := reloaded.Configure(cfg, tmpDir); err != nil {
		t.Fatalf("reload Configure failed: %v", err)
	}

	snap := reloaded.Query(GroupByActor, SortByEstimatedUSD, Filter{Provider: "claude"}, time.Now().Add(-24*time.Hour), time.Now().Add(time.Minute), 10)
	if snap.Total.Requests != 2 {
		t.Fatalf("total requests = %d, want 2", snap.Total.Requests)
	}
	if len(snap.Rows) != 2 {
		t.Fatalf("rows len = %d, want 2", len(snap.Rows))
	}
	if snap.Rows[0].Key != "hayden" {
		t.Fatalf("top actor = %q, want hayden", snap.Rows[0].Key)
	}
	if snap.Rows[0].CacheReadTokens != 220000 || snap.Rows[0].CacheCreationTokens != 10000 || snap.Rows[0].ReasoningTokens != 1200 {
		t.Fatalf("cache/reasoning fields lost on reload: %+v", snap.Rows[0])
	}
	if !snap.Rows[0].HasCacheSplit || snap.Rows[0].CacheHitRate < 0.90 {
		t.Fatalf("unexpected cache hit rate: has=%v rate=%.4f", snap.Rows[0].HasCacheSplit, snap.Rows[0].CacheHitRate)
	}
	if snap.Rows[0].RequestsOver200K != 1 {
		t.Fatalf("expected RequestsOver200K=1, got %d", snap.Rows[0].RequestsOver200K)
	}

	// Filter by feature, account, user_agent, and reasoning_effort.
	featSnap := reloaded.Query(GroupByFeature, SortByRequests, Filter{Account: "user@example.com", UserAgent: "claude-cli/2.1", ReasoningEffort: "high"}, time.Now().Add(-24*time.Hour), time.Now().Add(time.Minute), 10)
	if len(featSnap.Rows) != 1 || featSnap.Rows[0].Key != "pricing-audit" {
		t.Fatalf("feature filtered query unexpected: %+v", featSnap.Rows)
	}

	// Verify recent events buffer returns newest first.
	recent := reloaded.RecentEvents(Filter{Actor: "hayden"}, 10)
	if len(recent.Events) != 1 || recent.Events[0].SessionID != "sess-child-1" || recent.Events[0].StatusCode != 200 {
		t.Fatalf("unexpected recent events: %+v", recent.Events)
	}
}

func TestDiagnosticsAlertsAndSubagentSessions(t *testing.T) {
	agg := NewAggregator()
	now := time.Now()

	// 1. High-volume short-context Opus caller (staykit) -> opus_downgrade_candidate
	for i := 0; i < 600; i++ {
		agg.RecordEvent(Event{
			Timestamp:           now.Add(-time.Duration(i%48) * time.Hour),
			User:                "unattributed",
			Project:             "staykit",
			Business:            "Simply VRM",
			Client:              "Simply VRM",
			Provider:            "claude",
			Model:               "claude-opus-5-6",
			Requests:            1,
			TotalTokens:         28000,
			InputTokens:         10,
			OutputTokens:        400,
			CacheReadTokens:     25000,
			CacheCreationTokens: 2590,
		})
	}

	// 2. Context-bloat caller + parent/child subagent session
	agg.RecordEvent(Event{
		Timestamp:       now.Add(-2 * time.Hour),
		User:            "hayden",
		Project:         "unattributed",
		Business:        "Simply VRM",
		Client:          "hayden/Simply VRM",
		Provider:        "claude",
		Model:           "claude-opus-5-6",
		SessionID:       "root-sess",
		Requests:        220,
		TotalTokens:     250000,
		InputTokens:     5000,
		OutputTokens:    2000,
		CacheReadTokens: 243000,
	})
	agg.RecordEvent(Event{
		Timestamp:       now.Add(-1 * time.Hour),
		User:            "hayden",
		Project:         "unattributed",
		Business:        "Simply VRM",
		Client:          "hayden/Simply VRM",
		Provider:        "claude",
		Model:           "claude-opus-5-6",
		SessionID:       "sub-sess-1",
		ParentSessionID: "root-sess",
		Requests:        10,
		TotalTokens:     50000,
		InputTokens:     1000,
		OutputTokens:    500,
	})

	// 3. Unlabeled key with spike in last 24h
	agg.RecordEvent(Event{
		Timestamp:    now.Add(-72 * time.Hour),
		User:         "unattributed",
		Project:      "unattributed",
		Business:     "unattributed",
		Client:       "key-deadbeef1234",
		Provider:     "claude",
		Model:        "claude-opus-5-6",
		Requests:     10,
		TotalTokens:  100000,
		InputTokens:  500,
		OutputTokens: 10000,
	})
	for i := 0; i < 60; i++ {
		agg.RecordEvent(Event{
			Timestamp:    now.Add(-2 * time.Hour),
			User:         "unattributed",
			Project:      "unattributed",
			Business:     "unattributed",
			Client:       "key-deadbeef1234",
			Provider:     "claude",
			Model:        "claude-opus-5-6",
			Requests:     1,
			TotalTokens:  200000,
			InputTokens:  1000,
			OutputTokens: 10000,
		})
	}

	// 4. Automated project using deprecated claude-opus-5-5 with >200k context bloat
	for i := 0; i < 120; i++ {
		agg.RecordEvent(Event{
			Timestamp:       now.Add(-2 * time.Hour),
			User:            "unattributed",
			Project:         "jarvis",
			Business:        "Simply VRM",
			Client:          "jarvis/Simply VRM",
			Provider:        "claude",
			Model:           "claude-opus-5-5",
			Requests:        1,
			TotalTokens:     240000,
			InputTokens:     5000,
			OutputTokens:    300,
			CacheReadTokens: 234700,
		})
	}
	for i := 0; i < 120; i++ {
		agg.RecordEvent(Event{
			Timestamp:       now.Add(-2 * time.Hour),
			User:            "unattributed",
			Project:         "jarvis",
			Business:        "Simply VRM",
			Client:          "jarvis/Simply VRM",
			Provider:        "claude",
			Model:           "claude-opus-5-5",
			Requests:        1,
			TotalTokens:     90000,
			InputTokens:     2000,
			OutputTokens:    300,
			CacheReadTokens: 87700,
		})
	}

	diag := agg.Diagnostics(Filter{}, now.Add(-7*24*time.Hour), now.Add(time.Minute))
	if diag.Summary.Requests == 0 || len(diag.TopCulprits) == 0 {
		t.Fatalf("expected populated diagnostics summary and culprits: %+v", diag.Summary)
	}
	if len(diag.UnlabeledKeys) != 1 || diag.UnlabeledKeys[0].Client != "key-deadbeef1234" {
		t.Fatalf("expected 1 unlabeled key, got %+v", diag.UnlabeledKeys)
	}

	cats := make(map[string]bool)
	for _, a := range diag.Alerts {
		cats[a.Category] = true
	}
	for _, wantCat := range []string{"opus_downgrade_candidate", "context_bloat", "unlabeled_key", "usage_spike", "stale_model"} {
		if !cats[wantCat] {
			t.Errorf("expected alert category %q in %+v", wantCat, diag.Alerts)
		}
	}

	foundRoot := false
	for _, s := range diag.TopSessions {
		if s.SessionID == "root-sess" {
			foundRoot = true
			if s.ChildSessions != 1 {
				t.Errorf("root-sess ChildSessions = %d, want 1", s.ChildSessions)
			}
		}
	}
	if !foundRoot {
		t.Errorf("expected root-sess in TopSessions: %+v", diag.TopSessions)
	}

	ts := agg.Timeseries(Filter{Provider: "claude"}, now.Add(-7*24*time.Hour), now.Add(time.Minute), "day", GroupByActor, 3)
	for _, a := range diag.Alerts {
		if a.Category == "context_bloat" && a.Target == "jarvis" && a.Severity == "info" {
			t.Errorf("automated context_bloat severity = %q, want warning/critical", a.Severity)
		}
		if a.Category == "context_bloat" && a.Target == "hayden" && a.Severity != "info" {
			t.Errorf("interactive context_bloat severity = %q, want info", a.Severity)
		}
	}
	if len(ts.Points) == 0 || len(ts.Series) == 0 {
		t.Fatalf("expected non-empty timeseries points and split series")
	}
}
