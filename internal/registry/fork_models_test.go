package registry

import (
	"bytes"
	"encoding/json"
	"testing"
)

func modelIDs(models []*ModelInfo) map[string]*ModelInfo {
	out := make(map[string]*ModelInfo, len(models))
	for _, m := range models {
		out[m.ID] = m
	}
	return out
}

func TestEmbeddedCatalogIncludesForkCodexModels(t *testing.T) {
	data := getModels()
	for _, wantID := range []string{"gpt-6.3-astra", "gpt-6.2-sol"} {
		for name, section := range map[string][]*ModelInfo{
			"codex-team": data.CodexTeam,
			"codex-plus": data.CodexPlus,
			"codex-pro":  data.CodexPro,
		} {
			if _, ok := modelIDs(section)[wantID]; !ok {
				t.Fatalf("%s is missing %s", name, wantID)
			}
		}
		if _, ok := modelIDs(data.CodexFree)[wantID]; ok {
			t.Fatalf("codex-free should not list %s", wantID)
		}
	}
}

func TestApplyForkModelsKeepsUpstreamDefinition(t *testing.T) {
	upstream63 := &ModelInfo{ID: "gpt-6.3-astra", DisplayName: "Upstream 6.3"}
	upstream62 := &ModelInfo{ID: "gpt-6.2-sol", DisplayName: "Upstream 6.2"}
	data := &staticModelsJSON{CodexPro: []*ModelInfo{upstream63, upstream62}}
	applyForkModels(data)
	applyForkModels(data)

	for wantID, wantName := range map[string]string{
		"gpt-6.3-astra": "Upstream 6.3",
		"gpt-6.2-sol":   "Upstream 6.2",
	} {
		count := 0
		for _, m := range data.CodexPro {
			if m.ID == wantID {
				count++
				if m.DisplayName != wantName {
					t.Fatalf("overlay replaced the upstream definition for %s: %q", wantID, m.DisplayName)
				}
			}
		}
		if count != 1 {
			t.Fatalf("%s listed %d times, want 1", wantID, count)
		}
		if _, ok := modelIDs(data.CodexTeam)[wantID]; !ok {
			t.Fatalf("overlay was not added to codex-team for %s", wantID)
		}
	}
}

func TestCodexClientCatalogIncludesForkModels(t *testing.T) {
	var payload codexClientModelsPayload
	if err := json.Unmarshal(GetCodexClientModelsJSON(), &payload); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	slugs := map[string]bool{}
	for _, m := range payload.Models {
		slugs[m["slug"].(string)] = true
	}
	for _, want := range []string{"gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.1-sol"} {
		if !slugs[want] {
			t.Fatalf("catalog slugs = %v, want %s", slugs, want)
		}
	}
}

func TestApplyForkCodexClientModelsIsNoOpWhenUpstreamHasSlug(t *testing.T) {
	merged, err := applyForkCodexClientModels(embeddedCodexClientModelsJSON)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if bytes.Equal(merged, embeddedCodexClientModelsJSON) {
		t.Fatalf("expected the overlay to add fork models to the embedded catalog")
	}
	again, err := applyForkCodexClientModels(merged)
	if err != nil {
		t.Fatalf("apply twice: %v", err)
	}
	if !bytes.Equal(again, merged) {
		t.Fatalf("second apply changed a catalog that already lists the overlay models")
	}
	if err = ValidateCodexClientModelsJSON(merged); err != nil {
		t.Fatalf("merged catalog invalid: %v", err)
	}
}
