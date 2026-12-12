package registry

import (
	"encoding/json"
	"testing"
)

func resetLiveModelTestState(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		liveModelsMu.Lock()
		liveModelsOverlay = LiveModelsOverlay{}
		liveModelsMu.Unlock()

		liveCodexClientMu.Lock()
		liveCodexClientOverlay = nil
		liveCodexClientMu.Unlock()

		codexClientVersionMu.Lock()
		learnedCodexClientVersion = defaultCodexClientVersionFloor
		codexClientVersionCallback = nil
		codexClientVersionMu.Unlock()

		SetModelRefreshCallback(nil)
		_ = loadModelsFromBytes(embeddedModelsJSON, "test-reset")
		_, _ = loadCodexClientModelsFromBytes(embeddedCodexClientModelsJSON, "test-reset")
	})
}

func TestMergeLiveModelsAddsNewModelsSurvivesRefreshAndYieldsToUpstream(t *testing.T) {
	resetLiveModelTestState(t)

	var notified [][]string
	SetModelRefreshCallback(func(changed []string) {
		notified = append(notified, append([]string(nil), changed...))
	})

	changed := MergeLiveModels(&LiveModelsOverlay{
		CodexPro: []*ModelInfo{
			{ID: "gpt-6.4-astra", DisplayName: "Live 6.4 Astra", Type: "openai", OwnedBy: "openai"},
		},
		Claude: []*ModelInfo{
			{ID: "claude-opus-6-0", DisplayName: "Live Claude Opus 6.0", Type: "claude", OwnedBy: "anthropic"},
		},
	})
	if len(changed) != 2 {
		t.Fatalf("changed = %v, want claude and codex", changed)
	}
	if len(notified) != 1 {
		t.Fatalf("notified count = %d, want 1", len(notified))
	}
	if got := modelIDs(GetCodexProModels())["gpt-6.4-astra"]; got == nil || got.DisplayName != "Live 6.4 Astra" {
		t.Fatalf("codex-pro missing live gpt-6.4-astra: %+v", got)
	}
	if _, ok := modelIDs(GetCodexFreeModels())["gpt-6.4-astra"]; ok {
		t.Fatalf("codex-free should not inherit codex-pro live model")
	}
	if got := modelIDs(GetClaudeModels())["claude-opus-6-0"]; got == nil || got.DisplayName != "Live Claude Opus 6.0" {
		t.Fatalf("claude missing live claude-opus-6-0: %+v", got)
	}

	// A base catalog refresh without gpt-6.4-astra must preserve the live overlay.
	if err := loadModelsFromBytes(embeddedModelsJSON, "remote-refresh-without-6.4"); err != nil {
		t.Fatalf("reload base: %v", err)
	}
	if got := modelIDs(GetCodexProModels())["gpt-6.4-astra"]; got == nil || got.DisplayName != "Live 6.4 Astra" {
		t.Fatalf("live gpt-6.4-astra disappeared after base refresh: %+v", got)
	}

	// Once upstream includes gpt-6.4-astra, upstream's definition must win.
	var withUpstream staticModelsJSON
	if err := json.Unmarshal(embeddedModelsJSON, &withUpstream); err != nil {
		t.Fatalf("unmarshal embedded: %v", err)
	}
	withUpstream.CodexPro = append([]*ModelInfo{
		{ID: "gpt-6.4-astra", DisplayName: "Upstream 6.4 Astra", Type: "openai", OwnedBy: "openai"},
	}, withUpstream.CodexPro...)
	rawWithUpstream, err := json.Marshal(&withUpstream)
	if err != nil {
		t.Fatalf("marshal upstream: %v", err)
	}
	if err = loadModelsFromBytes(rawWithUpstream, "remote-refresh-with-6.4"); err != nil {
		t.Fatalf("reload upstream: %v", err)
	}
	if got := modelIDs(GetCodexProModels())["gpt-6.4-astra"]; got == nil || got.DisplayName != "Upstream 6.4 Astra" {
		t.Fatalf("upstream definition did not win: %+v", got)
	}
}

func TestMergeLiveCodexClientModelsAddsValidSkipsInvalidAndSurvivesRefresh(t *testing.T) {
	resetLiveModelTestState(t)

	validLive := json.RawMessage(`{
		"slug": "gpt-6.4-astra",
		"display_name": "GPT-6.4-Astra",
		"description": "Future flagship model",
		"base_instructions": "You are Codex.",
		"minimal_client_version": "0.180.0",
		"visibility": "list",
		"default_reasoning_level": "medium",
		"supported_reasoning_levels": [
			{"effort": "low", "description": "Low"},
			{"effort": "medium", "description": "Medium"},
			{"effort": "high", "description": "High"}
		],
		"context_window": 272000,
		"max_context_window": 872000,
		"priority": 1
	}`)
	invalidLive := json.RawMessage(`{"slug": "broken-model"}`)

	updated, err := MergeLiveCodexClientModels([]json.RawMessage{invalidLive, validLive})
	if err != nil {
		t.Fatalf("MergeLiveCodexClientModels: %v", err)
	}
	if !updated {
		t.Fatalf("expected catalog to update")
	}

	var payload codexClientModelsPayload
	if err = json.Unmarshal(GetCodexClientModelsJSON(), &payload); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	found := false
	for _, m := range payload.Models {
		if m["slug"] == "gpt-6.4-astra" {
			found = true
		}
		if m["slug"] == "broken-model" {
			t.Fatalf("invalid live model should have been skipped")
		}
	}
	if !found {
		t.Fatalf("live gpt-6.4-astra missing from Codex client catalog")
	}

	// Reloading base embedded catalog must keep the live overlay model.
	if _, err = loadCodexClientModelsFromBytes(embeddedCodexClientModelsJSON, "refresh"); err != nil {
		t.Fatalf("reload base: %v", err)
	}
	if err = json.Unmarshal(GetCodexClientModelsJSON(), &payload); err != nil {
		t.Fatalf("decode catalog after reload: %v", err)
	}
	found = false
	for _, m := range payload.Models {
		if m["slug"] == "gpt-6.4-astra" {
			found = true
		}
	}
	if !found {
		t.Fatalf("live gpt-6.4-astra disappeared after base catalog reload")
	}
}

func TestObserveCodexClientVersionBounds(t *testing.T) {
	resetLiveModelTestState(t)

	if v, raised := ObserveCodexClientVersion("0.160.0"); raised || v != defaultCodexClientVersionFloor {
		t.Fatalf("older version should not change floor: got (%q, %v)", v, raised)
	}
	if v, raised := ObserveCodexClientVersion("0.178.0-alpha.1"); raised || v != defaultCodexClientVersionFloor {
		t.Fatalf("prerelease version should not advance floor: got (%q, %v)", v, raised)
	}
	if v, raised := ObserveCodexClientVersion("9.9.9"); raised || v != defaultCodexClientVersionFloor {
		t.Fatalf("out-of-bounds version should be ignored: got (%q, %v)", v, raised)
	}
	if v, raised := ObserveCodexClientVersion("0.500.0"); raised || v != defaultCodexClientVersionFloor {
		t.Fatalf("large minor jump should be ignored: got (%q, %v)", v, raised)
	}

	gotCh := make(chan string, 1)
	SetCodexClientVersionCallback(func(ver string) {
		gotCh <- ver
	})
	if v, raised := ObserveCodexClientVersion("0.180.2"); !raised || v != "0.180.2" {
		t.Fatalf("expected raise to 0.180.2, got (%q, %v)", v, raised)
	}
	if cbVer := <-gotCh; cbVer != "0.180.2" {
		t.Fatalf("callback got %q, want 0.180.2", cbVer)
	}
	if v, raised := ObserveCodexClientVersion("0.180.2"); raised || v != "0.180.2" {
		t.Fatalf("same version should not raise again: got (%q, %v)", v, raised)
	}
}
