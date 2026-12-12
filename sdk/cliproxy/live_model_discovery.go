package cliproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

const (
	liveModelDiscoveryInitialDelay     = 5 * time.Second
	liveModelDiscoveryInterval         = 30 * time.Minute
	liveModelDiscoveryOnDemandCooldown = 2 * time.Minute
	liveModelDiscoveryHTTPTimeout      = 15 * time.Second
	liveModelDiscoveryMaxBodyBytes     = 8 << 20
	liveClaudeDiscoveryUserAgent       = "claude-cli/2.1.346 (external, cli)"
	liveClaudeAnthropicVersion         = "2023-06-01"
	liveClaudeAnthropicBeta            = "oauth-2025-04-20"
)

var (
	codexLiveModelsEndpoint  = "https://chatgpt.com/backend-api/codex/models"
	claudeLiveModelsEndpoint = "https://api.anthropic.com/v1/models"
	liveDiscoveryNowFunc     = time.Now
)

// startLiveModelDiscovery starts a background loop that polls OpenAI Codex and
// Anthropic Claude /models endpoints using pooled OAuth credentials so newly
// released models become routable before router-for-me/models adds them.
func (s *Service) startLiveModelDiscovery(ctx context.Context) {
	if s == nil || s.coreManager == nil || registry.IsLocalModelOnly() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	triggerCh := make(chan struct{}, 1)
	registry.SetCodexClientVersionCallback(func(version string) {
		log.Infof("live model discovery: Codex client version advanced to %s, scheduling refresh", version)
		select {
		case triggerCh <- struct{}{}:
		default:
		}
	})

	go s.runLiveModelDiscoveryLoop(ctx, triggerCh)
}

func (s *Service) runLiveModelDiscoveryLoop(ctx context.Context, triggerCh <-chan struct{}) {
	initialTimer := time.NewTimer(liveModelDiscoveryInitialDelay)
	select {
	case <-ctx.Done():
		initialTimer.Stop()
		return
	case <-initialTimer.C:
	}

	var lastRun time.Time
	var mu sync.Mutex
	runNow := func(reason string) {
		mu.Lock()
		lastRun = liveDiscoveryNowFunc()
		mu.Unlock()
		s.refreshLiveUpstreamModels(ctx, reason)
	}

	runNow("startup")

	ticker := time.NewTicker(liveModelDiscoveryInterval)
	defer ticker.Stop()
	log.Infof("live upstream model discovery started (interval=%s)", liveModelDiscoveryInterval)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runNow("periodic")
		case <-triggerCh:
			mu.Lock()
			since := liveDiscoveryNowFunc().Sub(lastRun)
			mu.Unlock()
			if since < liveModelDiscoveryOnDemandCooldown {
				continue
			}
			runNow("codex-client-version-advanced")
		}
	}
}

func (s *Service) refreshLiveUpstreamModels(ctx context.Context, reason string) {
	if s == nil || s.coreManager == nil || ctx.Err() != nil {
		return
	}
	s.discoverLiveCodexModels(ctx, reason)
	s.discoverLiveClaudeModels(ctx, reason)
}

func (s *Service) liveDiscoveryHTTPClient(auth *coreauth.Auth) *http.Client {
	client := &http.Client{Timeout: liveModelDiscoveryHTTPTimeout}
	proxyURL := ""
	if auth != nil {
		proxyURL = strings.TrimSpace(auth.ProxyURL)
	}
	if proxyURL == "" && s != nil {
		s.cfgMu.RLock()
		cfg := s.cfg
		s.cfgMu.RUnlock()
		if cfg != nil {
			proxyURL = strings.TrimSpace(cfg.ProxyURL)
		}
	}
	if transport, _, errProxy := proxyutil.BuildHTTPTransport(proxyURL); errProxy == nil && transport != nil {
		client.Transport = transport
	}
	return client
}

func codexPlanBucket(a *coreauth.Auth) string {
	if a == nil || a.Attributes == nil {
		return "pro"
	}
	switch strings.ToLower(strings.TrimSpace(a.Attributes["plan_type"])) {
	case "free":
		return "free"
	case "team", "business", "go":
		return "team"
	case "plus":
		return "plus"
	case "pro":
		return "pro"
	default:
		return "pro"
	}
}

func codexOAuthTokenAndAccount(a *coreauth.Auth) (token, accountID string) {
	if a == nil || a.Disabled {
		return "", ""
	}
	if a.Attributes != nil && strings.TrimSpace(a.Attributes["api_key"]) != "" {
		return "", ""
	}
	if a.Metadata == nil {
		return "", ""
	}
	if v, ok := a.Metadata["access_token"].(string); ok {
		token = strings.TrimSpace(v)
	}
	if v, ok := a.Metadata["account_id"].(string); ok {
		accountID = strings.TrimSpace(v)
	}
	return token, accountID
}

func (s *Service) discoverLiveCodexModels(ctx context.Context, reason string) {
	auths := s.coreManager.List()
	buckets := map[string][]*coreauth.Auth{
		"pro":  nil,
		"plus": nil,
		"team": nil,
		"free": nil,
	}
	for _, a := range auths {
		if a == nil || a.Disabled || !strings.EqualFold(strings.TrimSpace(a.Provider), "codex") {
			continue
		}
		tok, _ := codexOAuthTokenAndAccount(a)
		if tok == "" {
			continue
		}
		bucket := codexPlanBucket(a)
		buckets[bucket] = append(buckets[bucket], a)
	}

	clientVersion := registry.LearnedCodexClientVersion()
	overlay := &registry.LiveModelsOverlay{}
	var allRawClientModels []json.RawMessage
	seenRawSlugs := make(map[string]struct{})
	fetchedBuckets := make(map[string]bool)
	tierModelsFromPlans := map[string][]*registry.ModelInfo{
		"pro":  nil,
		"plus": nil,
		"team": nil,
	}
	seenPlanModel := map[string]map[string]struct{}{
		"pro":  {},
		"plus": {},
		"team": {},
	}

	for _, bucket := range []string{"pro", "plus", "team", "free"} {
		candidates := buckets[bucket]
		if len(candidates) == 0 {
			continue
		}
		var rawModels []json.RawMessage
		for _, auth := range candidates {
			if ctx.Err() != nil {
				return
			}
			fetched, errFetch := s.fetchCodexLiveModels(ctx, auth, clientVersion)
			if errFetch != nil {
				log.Debugf("live codex model discovery (%s, tier=%s, auth=%s): %v", reason, bucket, auth.ID, errFetch)
				continue
			}
			rawModels = fetched
			break
		}
		if len(rawModels) == 0 {
			continue
		}
		fetchedBuckets[bucket] = true

		tierInfos := make([]*registry.ModelInfo, 0, len(rawModels))
		for _, raw := range rawModels {
			info, plans, ok := codexModelInfoFromLiveEntry(raw)
			if !ok {
				continue
			}
			tierInfos = append(tierInfos, info)
			slugKey := strings.ToLower(strings.TrimSpace(info.ID))
			if bucket != "free" {
				if _, exists := seenRawSlugs[slugKey]; !exists {
					seenRawSlugs[slugKey] = struct{}{}
					allRawClientModels = append(allRawClientModels, raw)
				}
				for _, plan := range plans {
					var target string
					switch strings.ToLower(strings.TrimSpace(plan)) {
					case "pro":
						target = "pro"
					case "plus":
						target = "plus"
					case "team", "business", "go":
						target = "team"
					}
					if target == "" {
						continue
					}
					if _, exists := seenPlanModel[target][slugKey]; !exists {
						seenPlanModel[target][slugKey] = struct{}{}
						tierModelsFromPlans[target] = append(tierModelsFromPlans[target], info)
					}
				}
			}
		}

		switch bucket {
		case "pro":
			overlay.CodexPro = tierInfos
		case "plus":
			overlay.CodexPlus = tierInfos
		case "team":
			overlay.CodexTeam = tierInfos
		case "free":
			overlay.CodexFree = tierInfos
		}
	}

	// Fill any paid tier that has no dedicated auth in the pool using OpenAI's
	// own available_in_plans metadata from another fetched paid tier.
	if !fetchedBuckets["pro"] && len(tierModelsFromPlans["pro"]) > 0 {
		overlay.CodexPro = tierModelsFromPlans["pro"]
	}
	if !fetchedBuckets["plus"] && len(tierModelsFromPlans["plus"]) > 0 {
		overlay.CodexPlus = tierModelsFromPlans["plus"]
	}
	if !fetchedBuckets["team"] && len(tierModelsFromPlans["team"]) > 0 {
		overlay.CodexTeam = tierModelsFromPlans["team"]
	}

	if len(allRawClientModels) > 0 {
		if updated, errMerge := registry.MergeLiveCodexClientModels(allRawClientModels); errMerge != nil {
			log.Warnf("live codex client catalog merge failed (%s): %v", reason, errMerge)
		} else if updated {
			log.Infof("live codex client catalog updated (%s, client_version=%s, models=%d)", reason, clientVersion, len(allRawClientModels))
		}
	}
	if overlay.CodexPro != nil || overlay.CodexPlus != nil || overlay.CodexTeam != nil || overlay.CodexFree != nil {
		changed := registry.MergeLiveModels(overlay)
		if len(changed) == 0 {
			log.Debugf("live codex model discovery (%s, client_version=%s): no new models beyond catalog", reason, clientVersion)
		}
	}
}

func (s *Service) fetchCodexLiveModels(ctx context.Context, auth *coreauth.Auth, clientVersion string) ([]json.RawMessage, error) {
	token, accountID := codexOAuthTokenAndAccount(auth)
	if token == "" {
		return nil, fmt.Errorf("missing oauth access token")
	}

	parsedURL, errURL := url.Parse(codexLiveModelsEndpoint)
	if errURL != nil {
		return nil, fmt.Errorf("parse codex models endpoint: %w", errURL)
	}
	query := parsedURL.Query()
	query.Set("client_version", clientVersion)
	parsedURL.RawQuery = query.Encode()

	reqCtx, cancel := context.WithTimeout(ctx, liveModelDiscoveryHTTPTimeout)
	defer cancel()

	req, errReq := http.NewRequestWithContext(reqCtx, http.MethodGet, parsedURL.String(), nil)
	if errReq != nil {
		return nil, fmt.Errorf("create codex models request: %w", errReq)
	}
	req.Close = true
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", fmt.Sprintf("codex_cli_rs/%s (Mac OS 26.0.0; arm64) Terminal", clientVersion))
	if accountID != "" {
		req.Header.Set("ChatGPT-Account-Id", accountID)
	}

	client := s.liveDiscoveryHTTPClient(auth)
	resp, errDo := client.Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("fetch codex models: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debugf("live codex models response close failed: %v", errClose)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	body, errRead := io.ReadAll(io.LimitReader(resp.Body, liveModelDiscoveryMaxBodyBytes+1))
	if errRead != nil {
		return nil, fmt.Errorf("read codex models body: %w", errRead)
	}
	if len(body) > liveModelDiscoveryMaxBodyBytes {
		return nil, fmt.Errorf("codex models body exceeded %d bytes", liveModelDiscoveryMaxBodyBytes)
	}

	var payload struct {
		Models []json.RawMessage `json:"models"`
	}
	if errDecode := json.Unmarshal(body, &payload); errDecode != nil {
		return nil, fmt.Errorf("decode codex models payload: %w", errDecode)
	}
	return payload.Models, nil
}

var codexWireAllowedReasoningLevels = map[string]struct{}{
	"none":    {},
	"minimal": {},
	"low":     {},
	"medium":  {},
	"high":    {},
	"xhigh":   {},
	"max":     {},
}

func codexModelInfoFromLiveEntry(raw json.RawMessage) (*registry.ModelInfo, []string, bool) {
	var entry struct {
		Slug                     string   `json:"slug"`
		DisplayName              string   `json:"display_name"`
		Description              string   `json:"description"`
		ContextWindow            int      `json:"context_window"`
		SupportedInAPI           *bool    `json:"supported_in_api"`
		AvailableInPlans         []string `json:"available_in_plans"`
		SupportedReasoningLevels []struct {
			Effort string `json:"effort"`
		} `json:"supported_reasoning_levels"`
	}
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, nil, false
	}
	slug := strings.TrimSpace(entry.Slug)
	if slug == "" {
		return nil, nil, false
	}
	if entry.SupportedInAPI != nil && !*entry.SupportedInAPI {
		return nil, nil, false
	}

	displayName := strings.TrimSpace(entry.DisplayName)
	if displayName == "" {
		displayName = slug
	}
	contextLength := entry.ContextWindow
	if contextLength <= 0 {
		contextLength = 272000
	}

	levels := make([]string, 0, len(entry.SupportedReasoningLevels))
	seenLevel := make(map[string]struct{}, len(entry.SupportedReasoningLevels))
	for _, rl := range entry.SupportedReasoningLevels {
		effort := strings.ToLower(strings.TrimSpace(rl.Effort))
		if _, ok := codexWireAllowedReasoningLevels[effort]; !ok {
			continue
		}
		if _, dup := seenLevel[effort]; dup {
			continue
		}
		seenLevel[effort] = struct{}{}
		levels = append(levels, effort)
	}

	var thinking *registry.ThinkingSupport
	if len(levels) > 0 {
		thinking = &registry.ThinkingSupport{Levels: levels}
	}

	webSearch := true
	info := &registry.ModelInfo{
		ID:                         slug,
		Object:                     "model",
		Created:                    liveDiscoveryNowFunc().Unix(),
		OwnedBy:                    "openai",
		Type:                       "openai",
		DisplayName:                displayName,
		Description:                strings.TrimSpace(entry.Description),
		ContextLength:              contextLength,
		MaxCompletionTokens:        128000,
		SupportedParameters:        []string{"tools"},
		SupportedInputModalities:   []string{"text", "image"},
		SupportedOutputModalities:  []string{"text"},
		Thinking:                   thinking,
		NativeCapabilities:         &registry.NativeCapabilities{WebSearch: &webSearch},
		SupportConfigurationUpdate: true,
	}
	return info, entry.AvailableInPlans, true
}

func claudeOAuthToken(a *coreauth.Auth) string {
	if a == nil || a.Disabled {
		return ""
	}
	if a.Attributes != nil && strings.TrimSpace(a.Attributes["api_key"]) != "" {
		return ""
	}
	return strings.TrimSpace(claudeauth.ReadMetadataString(&a.Metadata, "access_token"))
}

func (s *Service) discoverLiveClaudeModels(ctx context.Context, reason string) {
	auths := s.coreManager.List()
	var candidates []*coreauth.Auth
	for _, a := range auths {
		if a == nil || a.Disabled || !strings.EqualFold(strings.TrimSpace(a.Provider), "claude") {
			continue
		}
		if claudeOAuthToken(a) == "" {
			continue
		}
		candidates = append(candidates, a)
	}
	if len(candidates) == 0 {
		return
	}

	var models []*registry.ModelInfo
	for _, auth := range candidates {
		if ctx.Err() != nil {
			return
		}
		fetched, errFetch := s.fetchClaudeLiveModels(ctx, auth)
		if errFetch != nil {
			log.Debugf("live claude model discovery (%s, auth=%s): %v", reason, auth.ID, errFetch)
			continue
		}
		models = fetched
		break
	}
	if len(models) == 0 {
		return
	}

	changed := registry.MergeLiveModels(&registry.LiveModelsOverlay{Claude: models})
	if len(changed) == 0 {
		log.Debugf("live claude model discovery (%s): no new models beyond catalog (%d live models checked)", reason, len(models))
	}
}

type claudeLiveModelCapability struct {
	Supported bool `json:"supported"`
}

type claudeLiveModelEntry struct {
	ID             string  `json:"id"`
	DisplayName    string  `json:"display_name"`
	CreatedAt      string  `json:"created_at"`
	MaxInputTokens int     `json:"max_input_tokens"`
	MaxTokens      int     `json:"max_tokens"`
	Lifecycle      string  `json:"lifecycle"`
	DeprecatedAt   *string `json:"deprecated_at"`
	Capabilities   struct {
		Effort struct {
			Supported bool                      `json:"supported"`
			Low       claudeLiveModelCapability `json:"low"`
			Medium    claudeLiveModelCapability `json:"medium"`
			High      claudeLiveModelCapability `json:"high"`
			XHigh     claudeLiveModelCapability `json:"xhigh"`
			Max       claudeLiveModelCapability `json:"max"`
		} `json:"effort"`
		ImageInput  claudeLiveModelCapability `json:"image_input"`
		ServerTools struct {
			WebSearch claudeLiveModelCapability `json:"web_search"`
		} `json:"server_tools"`
		Thinking struct {
			Supported bool `json:"supported"`
			Types     struct {
				Adaptive claudeLiveModelCapability `json:"adaptive"`
				Disabled claudeLiveModelCapability `json:"disabled"`
			} `json:"types"`
		} `json:"thinking"`
	} `json:"capabilities"`
}

func (s *Service) fetchClaudeLiveModels(ctx context.Context, auth *coreauth.Auth) ([]*registry.ModelInfo, error) {
	token := claudeOAuthToken(auth)
	if token == "" {
		return nil, fmt.Errorf("missing oauth access token")
	}

	reqCtx, cancel := context.WithTimeout(ctx, liveModelDiscoveryHTTPTimeout)
	defer cancel()

	req, errReq := http.NewRequestWithContext(reqCtx, http.MethodGet, claudeLiveModelsEndpoint, nil)
	if errReq != nil {
		return nil, fmt.Errorf("create claude models request: %w", errReq)
	}
	req.Close = true
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-version", liveClaudeAnthropicVersion)
	req.Header.Set("anthropic-beta", liveClaudeAnthropicBeta)
	req.Header.Set("User-Agent", liveClaudeDiscoveryUserAgent)
	req.Header.Set("Accept", "application/json")

	client := s.liveDiscoveryHTTPClient(auth)
	resp, errDo := client.Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("fetch claude models: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debugf("live claude models response close failed: %v", errClose)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	body, errRead := io.ReadAll(io.LimitReader(resp.Body, liveModelDiscoveryMaxBodyBytes+1))
	if errRead != nil {
		return nil, fmt.Errorf("read claude models body: %w", errRead)
	}
	if len(body) > liveModelDiscoveryMaxBodyBytes {
		return nil, fmt.Errorf("claude models body exceeded %d bytes", liveModelDiscoveryMaxBodyBytes)
	}

	var payload struct {
		Data []claudeLiveModelEntry `json:"data"`
	}
	if errDecode := json.Unmarshal(body, &payload); errDecode != nil {
		return nil, fmt.Errorf("decode claude models payload: %w", errDecode)
	}

	out := make([]*registry.ModelInfo, 0, len(payload.Data))
	for _, entry := range payload.Data {
		if info, ok := claudeModelInfoFromLiveEntry(entry); ok {
			out = append(out, info)
		}
	}
	return out, nil
}

func claudeModelInfoFromLiveEntry(entry claudeLiveModelEntry) (*registry.ModelInfo, bool) {
	id := strings.TrimSpace(entry.ID)
	if id == "" || !strings.HasPrefix(strings.ToLower(id), "claude-") {
		return nil, false
	}
	if strings.EqualFold(strings.TrimSpace(entry.Lifecycle), "retired") {
		return nil, false
	}
	if entry.DeprecatedAt != nil && strings.TrimSpace(*entry.DeprecatedAt) != "" {
		return nil, false
	}

	displayName := strings.TrimSpace(entry.DisplayName)
	if displayName == "" {
		displayName = id
	}
	created := liveDiscoveryNowFunc().Unix()
	if ts := strings.TrimSpace(entry.CreatedAt); ts != "" {
		if parsed, errTime := time.Parse(time.RFC3339, ts); errTime == nil {
			created = parsed.Unix()
		}
	}
	contextLength := entry.MaxInputTokens
	if contextLength <= 0 {
		contextLength = 200000
	}
	maxTokens := entry.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 64000
	}

	var thinking *registry.ThinkingSupport
	if entry.Capabilities.Thinking.Supported {
		var levels []string
		if entry.Capabilities.Effort.Supported {
			for _, candidate := range []struct {
				name      string
				supported bool
			}{
				{"low", entry.Capabilities.Effort.Low.Supported},
				{"medium", entry.Capabilities.Effort.Medium.Supported},
				{"high", entry.Capabilities.Effort.High.Supported},
				{"xhigh", entry.Capabilities.Effort.XHigh.Supported},
				{"max", entry.Capabilities.Effort.Max.Supported},
			} {
				if candidate.supported {
					levels = append(levels, candidate.name)
				}
			}
		}
		thinking = &registry.ThinkingSupport{
			ZeroAllowed:    entry.Capabilities.Thinking.Types.Disabled.Supported,
			DynamicAllowed: entry.Capabilities.Thinking.Types.Adaptive.Supported,
			Levels:         levels,
		}
	}

	inputModalities := []string{"text"}
	if entry.Capabilities.ImageInput.Supported {
		inputModalities = append(inputModalities, "image")
	}

	var nativeCaps *registry.NativeCapabilities
	if entry.Capabilities.ServerTools.WebSearch.Supported {
		webSearch := true
		nativeCaps = &registry.NativeCapabilities{WebSearch: &webSearch}
	}

	return &registry.ModelInfo{
		ID:                        id,
		Object:                    "model",
		Created:                   created,
		OwnedBy:                   "anthropic",
		Type:                      "claude",
		DisplayName:               displayName,
		ContextLength:             contextLength,
		MaxCompletionTokens:       maxTokens,
		Thinking:                  thinking,
		SupportedInputModalities:  inputModalities,
		SupportedOutputModalities: []string{"text"},
		NativeCapabilities:        nativeCaps,
	}, true
}
