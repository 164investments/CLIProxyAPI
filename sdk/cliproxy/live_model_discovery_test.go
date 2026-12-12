package cliproxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestLiveModelDiscoveryCodexAndClaudeWithAuthFallback(t *testing.T) {
	origCodexEndpoint := codexLiveModelsEndpoint
	origClaudeEndpoint := claudeLiveModelsEndpoint
	origNow := liveDiscoveryNowFunc
	t.Cleanup(func() {
		codexLiveModelsEndpoint = origCodexEndpoint
		claudeLiveModelsEndpoint = origClaudeEndpoint
		liveDiscoveryNowFunc = origNow
		// Clear live overlays introduced by this test.
		registry.MergeLiveModels(&registry.LiveModelsOverlay{
			Claude:    []*registry.ModelInfo{},
			CodexFree: []*registry.ModelInfo{},
			CodexTeam: []*registry.ModelInfo{},
			CodexPlus: []*registry.ModelInfo{},
			CodexPro:  []*registry.ModelInfo{},
		})
	})

	liveDiscoveryNowFunc = func() time.Time { return time.Unix(1800000000, 0) }

	var codexCalls atomic.Int32
	codexServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		codexCalls.Add(1)
		if r.Header.Get("Authorization") == "Bearer expired-codex-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("client_version") == "" {
			http.Error(w, "missing client_version", http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") == "Bearer free-codex-token" {
			_, _ = w.Write([]byte(`{"models":[{
				"slug":"gpt-6-luna",
				"display_name":"GPT-6-Luna",
				"description":"Free model",
				"base_instructions":"You are Codex.",
				"minimal_client_version":"0.155.0",
				"visibility":"list",
				"default_reasoning_level":"medium",
				"supported_reasoning_levels":[{"effort":"low","description":"Low"},{"effort":"medium","description":"Medium"}],
				"context_window":272000,
				"max_context_window":272000,
				"priority":10,
				"supported_in_api":true,
				"available_in_plans":["free","plus","pro","team"]
			}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"models":[{
			"slug":"gpt-6.4-astra",
			"display_name":"GPT-6.4-Astra",
			"description":"Next frontier model",
			"base_instructions":"You are Codex.",
			"minimal_client_version":"0.180.0",
			"visibility":"list",
			"default_reasoning_level":"medium",
			"supported_reasoning_levels":[
				{"effort":"low","description":"Low"},
				{"effort":"medium","description":"Medium"},
				{"effort":"high","description":"High"},
				{"effort":"xhigh","description":"Extra High"},
				{"effort":"max","description":"Max"},
				{"effort":"ultra","description":"Ultra"},
				{"effort":"persistent","description":"Persistent"}
			],
			"context_window":300000,
			"max_context_window":900000,
			"priority":1,
			"supported_in_api":true,
			"available_in_plans":["plus","pro","team"]
		}]}`))
	}))
	defer codexServer.Close()

	var claudeCalls atomic.Int32
	claudeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claudeCalls.Add(1)
		if r.Header.Get("Authorization") == "Bearer expired-claude-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"data":[
			{
				"type":"model",
				"id":"claude-opus-6-0",
				"display_name":"Claude Opus 6.0",
				"created_at":"2026-12-20T00:00:00Z",
				"max_input_tokens":1000000,
				"max_tokens":128000,
				"lifecycle":"active",
				"deprecated_at":null,
				"capabilities":{
					"effort":{"supported":true,"low":{"supported":true},"medium":{"supported":true},"high":{"supported":true},"xhigh":{"supported":true},"max":{"supported":true}},
					"image_input":{"supported":true},
					"server_tools":{"web_search":{"supported":true}},
					"thinking":{"supported":true,"types":{"adaptive":{"supported":true},"disabled":{"supported":false}}}
				}
			},
			{
				"type":"model",
				"id":"claude-retired-1",
				"display_name":"Retired",
				"lifecycle":"retired"
			}
		]}`))
	}))
	defer claudeServer.Close()

	codexLiveModelsEndpoint = codexServer.URL
	claudeLiveModelsEndpoint = claudeServer.URL

	manager := coreauth.NewManager(nil, nil, nil)
	ctx := context.Background()
	for _, a := range []*coreauth.Auth{
		{
			ID:         "codex-pro-expired",
			Provider:   "codex",
			Attributes: map[string]string{"plan_type": "pro"},
			Metadata:   map[string]any{"access_token": "expired-codex-token", "account_id": "acct-1"},
		},
		{
			ID:         "codex-pro-good",
			Provider:   "codex",
			Attributes: map[string]string{"plan_type": "pro"},
			Metadata:   map[string]any{"access_token": "good-codex-token", "account_id": "acct-2"},
		},
		{
			ID:         "codex-free-good",
			Provider:   "codex",
			Attributes: map[string]string{"plan_type": "free"},
			Metadata:   map[string]any{"access_token": "free-codex-token", "account_id": "acct-3"},
		},
		{
			ID:       "claude-expired",
			Provider: "claude",
			Metadata: map[string]any{"access_token": "expired-claude-token"},
		},
		{
			ID:       "claude-good",
			Provider: "claude",
			Metadata: map[string]any{"access_token": "good-claude-token"},
		},
	} {
		if _, err := manager.Register(ctx, a); err != nil {
			t.Fatalf("register %s: %v", a.ID, err)
		}
	}

	svc := &Service{
		cfg:         &config.Config{},
		coreManager: manager,
	}
	svc.refreshLiveUpstreamModels(ctx, "test")

	if codexCalls.Load() < 3 {
		t.Fatalf("expected codex fallback across expired + good pro + free auths, got %d calls", codexCalls.Load())
	}
	if claudeCalls.Load() < 2 {
		t.Fatalf("expected claude fallback across expired + good auth, got %d calls", claudeCalls.Load())
	}

	findModel := func(list []*registry.ModelInfo, id string) *registry.ModelInfo {
		for _, m := range list {
			if m != nil && m.ID == id {
				return m
			}
		}
		return nil
	}

	proModel := findModel(registry.GetCodexProModels(), "gpt-6.4-astra")
	if proModel == nil {
		t.Fatalf("expected gpt-6.4-astra in codex-pro")
	}
	if proModel.ContextLength != 300000 {
		t.Fatalf("gpt-6.4-astra context_length = %d, want 300000", proModel.ContextLength)
	}
	// Client-only "ultra" and "persistent" must be filtered out of models.json thinking levels.
	if proModel.Thinking == nil || len(proModel.Thinking.Levels) != 5 {
		t.Fatalf("gpt-6.4-astra wire thinking levels = %+v, want [low medium high xhigh max]", proModel.Thinking)
	}
	if findModel(registry.GetCodexTeamModels(), "gpt-6.4-astra") == nil {
		t.Fatalf("expected gpt-6.4-astra populated for codex-team via available_in_plans")
	}
	if findModel(registry.GetCodexPlusModels(), "gpt-6.4-astra") == nil {
		t.Fatalf("expected gpt-6.4-astra populated for codex-plus via available_in_plans")
	}
	if findModel(registry.GetCodexFreeModels(), "gpt-6.4-astra") != nil {
		t.Fatalf("gpt-6.4-astra must not appear in codex-free")
	}

	var clientCatalog struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(registry.GetCodexClientModelsJSON(), &clientCatalog); err != nil {
		t.Fatalf("decode client catalog: %v", err)
	}
	hasClient64 := false
	for _, m := range clientCatalog.Models {
		if m["slug"] == "gpt-6.4-astra" {
			hasClient64 = true
			break
		}
	}
	if !hasClient64 {
		t.Fatalf("expected gpt-6.4-astra in Codex client catalog")
	}

	claudeModel := findModel(registry.GetClaudeModels(), "claude-opus-6-0")
	if claudeModel == nil {
		t.Fatalf("expected claude-opus-6-0 in claude models")
	}
	if claudeModel.ContextLength != 1000000 || claudeModel.MaxCompletionTokens != 128000 {
		t.Fatalf("unexpected claude token limits: context=%d max=%d", claudeModel.ContextLength, claudeModel.MaxCompletionTokens)
	}
	if claudeModel.Thinking == nil || !claudeModel.Thinking.DynamicAllowed || claudeModel.Thinking.ZeroAllowed || len(claudeModel.Thinking.Levels) != 5 {
		t.Fatalf("unexpected claude thinking config: %+v", claudeModel.Thinking)
	}
	if claudeModel.NativeCapabilities == nil || claudeModel.NativeCapabilities.WebSearch == nil || !*claudeModel.NativeCapabilities.WebSearch {
		t.Fatalf("expected claude web_search native capability")
	}
	if findModel(registry.GetClaudeModels(), "claude-retired-1") != nil {
		t.Fatalf("retired claude model should not be added")
	}
}
