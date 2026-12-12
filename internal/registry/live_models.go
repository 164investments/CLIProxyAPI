package registry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	log "github.com/sirupsen/logrus"
)

// LiveModelsOverlay holds models discovered directly from live upstream
// provider endpoints (OpenAI Codex and Anthropic Claude) before
// router-for-me/models lists them.
type LiveModelsOverlay struct {
	Claude    []*ModelInfo
	CodexFree []*ModelInfo
	CodexTeam []*ModelInfo
	CodexPlus []*ModelInfo
	CodexPro  []*ModelInfo
}

const (
	defaultCodexClientVersionFloor = "0.177.3"
	maxCodexClientVersionJumpMinor = 100
)

var (
	localModelOnly atomic.Bool

	liveModelsMu      sync.RWMutex
	liveModelsOverlay LiveModelsOverlay

	liveCodexClientMu      sync.RWMutex
	liveCodexClientOverlay []json.RawMessage

	codexClientVersionMu       sync.RWMutex
	learnedCodexClientVersion  = defaultCodexClientVersionFloor
	codexClientVersionCallback func(version string)
)

// SetLocalModelOnly records whether CLIProxyAPI was started with --local-model.
func SetLocalModelOnly(enabled bool) {
	localModelOnly.Store(enabled)
}

// IsLocalModelOnly reports whether remote and live upstream model fetches are disabled.
func IsLocalModelOnly() bool {
	return localModelOnly.Load()
}

// SetCodexClientVersionCallback registers a callback invoked whenever an incoming
// Codex client advances the learned Codex client_version.
func SetCodexClientVersionCallback(cb func(version string)) {
	codexClientVersionMu.Lock()
	codexClientVersionCallback = cb
	codexClientVersionMu.Unlock()
}

// LearnedCodexClientVersion returns the highest valid Codex client version observed
// (at least defaultCodexClientVersionFloor).
func LearnedCodexClientVersion() string {
	codexClientVersionMu.RLock()
	defer codexClientVersionMu.RUnlock()
	return learnedCodexClientVersion
}

// ObserveCodexClientVersion raises the learned Codex client version when version
// is a valid higher semver within a sane bound of the current version.
// It returns the current learned version and whether it increased.
func ObserveCodexClientVersion(version string) (string, bool) {
	parsed, normalized, ok := parseCodexClientSemver(version)
	if !ok {
		return LearnedCodexClientVersion(), false
	}

	codexClientVersionMu.Lock()
	currentParsed, _, _ := parseCodexClientSemver(learnedCodexClientVersion)
	if !isHigherCodexClientVersionWithinBound(currentParsed, parsed) {
		current := learnedCodexClientVersion
		codexClientVersionMu.Unlock()
		return current, false
	}
	learnedCodexClientVersion = normalized
	cb := codexClientVersionCallback
	codexClientVersionMu.Unlock()

	if cb != nil {
		go cb(normalized)
	}
	return normalized, true
}

func parseCodexClientSemver(raw string) ([3]int, string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return [3]int{}, "", false
	}
	// Reject suffixes like -alpha / +build for baseline advancement.
	if strings.ContainsAny(trimmed, "-+") {
		return [3]int{}, "", false
	}
	parts := strings.Split(trimmed, ".")
	if len(parts) != 3 {
		return [3]int{}, "", false
	}
	var out [3]int
	for i, p := range parts {
		if p == "" || len(p) > 4 {
			return [3]int{}, "", false
		}
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || v >= 1000 {
			return [3]int{}, "", false
		}
		out[i] = v
	}
	if out[0] > 2 {
		return [3]int{}, "", false
	}
	return out, fmt.Sprintf("%d.%d.%d", out[0], out[1], out[2]), true
}

func isHigherCodexClientVersionWithinBound(current, candidate [3]int) bool {
	if candidate[0] < current[0] {
		return false
	}
	if candidate[0] == current[0] {
		if candidate[1] < current[1] {
			return false
		}
		if candidate[1] == current[1] && candidate[2] <= current[2] {
			return false
		}
		if candidate[1]-current[1] > maxCodexClientVersionJumpMinor {
			return false
		}
		return true
	}
	// Allow stepping up at most one major version (e.g. 0.x -> 1.0).
	return candidate[0]-current[0] == 1 && candidate[1] <= maxCodexClientVersionJumpMinor
}

func cloneStaticModelsJSON(src *staticModelsJSON) *staticModelsJSON {
	if src == nil {
		return &staticModelsJSON{}
	}
	return &staticModelsJSON{
		Claude:      cloneModelInfos(src.Claude),
		Gemini:      cloneModelInfos(src.Gemini),
		Vertex:      cloneModelInfos(src.Vertex),
		AIStudio:    cloneModelInfos(src.AIStudio),
		CodexFree:   cloneModelInfos(src.CodexFree),
		CodexTeam:   cloneModelInfos(src.CodexTeam),
		CodexPlus:   cloneModelInfos(src.CodexPlus),
		CodexPro:    cloneModelInfos(src.CodexPro),
		Kimi:        cloneModelInfos(src.Kimi),
		Antigravity: cloneModelInfos(src.Antigravity),
		XAI:         cloneModelInfos(src.XAI),
		Devin:       cloneModelInfos(src.Devin),
		Meta:        cloneModelInfos(src.Meta),
	}
}

// applyLiveModelsLocked adds live-discovered models to sections that lack their ID.
// Base catalog and fork overlay definitions always win when present.
// Caller must hold liveModelsMu (read or write).
func applyLiveModelsLocked(data *staticModelsJSON) {
	if data == nil {
		return
	}
	data.Claude = appendMissingModels(data.Claude, cloneModelInfos(liveModelsOverlay.Claude))
	data.CodexFree = appendMissingModels(data.CodexFree, cloneModelInfos(liveModelsOverlay.CodexFree))
	data.CodexTeam = appendMissingModels(data.CodexTeam, cloneModelInfos(liveModelsOverlay.CodexTeam))
	data.CodexPlus = appendMissingModels(data.CodexPlus, cloneModelInfos(liveModelsOverlay.CodexPlus))
	data.CodexPro = appendMissingModels(data.CodexPro, cloneModelInfos(liveModelsOverlay.CodexPro))
}

// commitBaseModels stores a freshly loaded base catalog (embedded or remote),
// re-applies fork and live overlays under strict lock order (liveModelsMu ->
// modelsCatalogStore.mu), and returns any changed provider names.
func commitBaseModels(parsed *staticModelsJSON) []string {
	if parsed == nil {
		return nil
	}
	liveModelsMu.RLock()
	defer liveModelsMu.RUnlock()

	modelsCatalogStore.mu.Lock()
	defer modelsCatalogStore.mu.Unlock()

	oldData := modelsCatalogStore.data
	if len(parsed.Meta) == 0 && oldData != nil && len(oldData.Meta) > 0 {
		parsed.Meta = cloneModelInfos(oldData.Meta)
	}
	baseCopy := cloneStaticModelsJSON(parsed)
	effective := cloneStaticModelsJSON(baseCopy)
	applyForkModels(effective)
	applyLiveModelsLocked(effective)

	changed := detectChangedProviders(oldData, effective)
	modelsCatalogStore.base = baseCopy
	modelsCatalogStore.data = effective
	return changed
}

// MergeLiveModels merges newly discovered live upstream models into the
// in-memory live overlay and refreshes the active model catalog if anything changed.
// Non-nil sections in incoming replace that section in the live overlay; nil
// sections preserve previously discovered models.
func MergeLiveModels(incoming *LiveModelsOverlay) []string {
	if incoming == nil {
		return nil
	}
	liveModelsMu.Lock()
	if incoming.Claude != nil {
		liveModelsOverlay.Claude = cloneModelInfos(incoming.Claude)
	}
	if incoming.CodexFree != nil {
		liveModelsOverlay.CodexFree = cloneModelInfos(incoming.CodexFree)
	}
	if incoming.CodexTeam != nil {
		liveModelsOverlay.CodexTeam = cloneModelInfos(incoming.CodexTeam)
	}
	if incoming.CodexPlus != nil {
		liveModelsOverlay.CodexPlus = cloneModelInfos(incoming.CodexPlus)
	}
	if incoming.CodexPro != nil {
		liveModelsOverlay.CodexPro = cloneModelInfos(incoming.CodexPro)
	}

	modelsCatalogStore.mu.Lock()
	oldData := modelsCatalogStore.data
	base := modelsCatalogStore.base
	if base == nil {
		base = oldData
	}
	effective := cloneStaticModelsJSON(base)
	applyForkModels(effective)
	applyLiveModelsLocked(effective)

	changed := detectChangedProviders(oldData, effective)
	modelsCatalogStore.data = effective
	modelsCatalogStore.mu.Unlock()
	liveModelsMu.Unlock()

	if len(changed) > 0 {
		log.Infof("live model discovery updated catalog for providers: %v", changed)
		notifyModelRefresh(changed)
	}
	return changed
}

func mergeCodexClientModelOverlay(data []byte, overlay []json.RawMessage) ([]byte, error) {
	if len(overlay) == 0 {
		return data, nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("decode Codex client model catalog: %w", err)
	}
	var models []json.RawMessage
	if raw, ok := top["models"]; ok {
		if err := json.Unmarshal(raw, &models); err != nil {
			return nil, fmt.Errorf("decode Codex client model catalog models: %w", err)
		}
	}

	seen := make(map[string]struct{}, len(models))
	for _, raw := range models {
		seen[codexClientModelSlug(raw)] = struct{}{}
	}
	var added []json.RawMessage
	for _, raw := range overlay {
		slug := codexClientModelSlug(raw)
		if _, ok := seen[slug]; ok || slug == "" {
			continue
		}
		seen[slug] = struct{}{}
		added = append(added, raw)
	}
	if len(added) == 0 {
		return data, nil
	}

	merged, err := json.Marshal(append(added, models...))
	if err != nil {
		return nil, fmt.Errorf("encode Codex client model catalog models: %w", err)
	}
	top["models"] = merged
	out, err := json.Marshal(top)
	if err != nil {
		return nil, fmt.Errorf("encode Codex client model catalog: %w", err)
	}
	return out, nil
}

// MergeLiveCodexClientModels validates incoming live Codex client model objects,
// merges them into the live overlay, and rebuilds the active Codex client catalog.
// Invalid individual entries are skipped so one malformed upstream model cannot
// reject valid models.
func MergeLiveCodexClientModels(models []json.RawMessage) (bool, error) {
	if len(models) == 0 {
		return false, nil
	}

	valid := make([]json.RawMessage, 0, len(models))
	seenIncoming := make(map[string]struct{}, len(models))
	for _, raw := range models {
		var parsed map[string]any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			log.Debugf("live Codex client model skipped (decode error): %v", err)
			continue
		}
		slug, errSlug := requiredCodexClientModelString(parsed, "slug")
		if errSlug != nil {
			continue
		}
		key := strings.ToLower(slug)
		if _, dup := seenIncoming[key]; dup {
			continue
		}
		if errVal := validateCodexClientModel(parsed); errVal != nil {
			log.Debugf("live Codex client model %q skipped (validation): %v", slug, errVal)
			continue
		}
		seenIncoming[key] = struct{}{}
		valid = append(valid, append(json.RawMessage(nil), raw...))
	}
	if len(valid) == 0 {
		return false, nil
	}

	liveCodexClientMu.Lock()
	defer liveCodexClientMu.Unlock()

	mergedOverlay := make([]json.RawMessage, 0, len(valid)+len(liveCodexClientOverlay))
	mergedOverlay = append(mergedOverlay, valid...)
	for _, existing := range liveCodexClientOverlay {
		key := codexClientModelSlug(existing)
		if _, replaced := seenIncoming[key]; replaced || key == "" {
			continue
		}
		mergedOverlay = append(mergedOverlay, existing)
	}
	liveCodexClientOverlay = mergedOverlay

	codexClientCatalogStore.mu.Lock()
	defer codexClientCatalogStore.mu.Unlock()
	base := codexClientCatalogStore.base
	if len(base) == 0 {
		base = embeddedCodexClientModelsJSON
	}
	out, err := applyForkCodexClientModels(base)
	if err != nil {
		return false, fmt.Errorf("apply fork Codex client models: %w", err)
	}
	out, err = mergeCodexClientModelOverlay(out, liveCodexClientOverlay)
	if err != nil {
		return false, fmt.Errorf("apply live Codex client models: %w", err)
	}
	if err = ValidateCodexClientModelsJSON(out); err != nil {
		return false, fmt.Errorf("validate live Codex client catalog: %w", err)
	}
	if bytes.Equal(codexClientCatalogStore.data, out) {
		return false, nil
	}
	codexClientCatalogStore.data = append([]byte(nil), out...)
	codexClientCatalogStore.revision++
	return true, nil
}
