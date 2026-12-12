package openai

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	codexmodels "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/models"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

func (h *OpenAIAPIHandler) codexClientModelsResponse(clientVersion ...string) map[string]any {
	return h.buildCodexClientModelsResponse(h.Models(), clientVersion...)
}

func (h *OpenAIAPIHandler) codexOnlyClientModelsResponse(clientVersion ...string) map[string]any {
	modelRegistry := registry.GetGlobalRegistry()
	return h.buildCodexClientModelsResponse(filterCodexProviderModels(h.Models(), modelRegistry.GetModelProviders), clientVersion...)
}

func (h *OpenAIAPIHandler) buildCodexClientModelsResponse(models []map[string]any, clientVersion ...string) map[string]any {
	version := ""
	if len(clientVersion) > 0 {
		version = clientVersion[0]
	}
	if version != "" {
		registry.ObserveCodexClientVersion(version)
	}
	optimizeMultiAgentV2 := h != nil && h.Cfg != nil && h.Cfg.Client.Codex.OptimizeMultiAgentV2
	var applyPatchCapabilityForModel codexmodels.ApplyPatchCapabilityForModelFunc
	if h != nil && h.Cfg != nil && h.Cfg.Client.Codex.EnableApplyPatch {
		applyPatchCapabilityForModel = h.SupportsApplyPatchModel
	}
	modelRegistry := registry.GetGlobalRegistry()
	return codexmodels.BuildResponseForClientWithToolCapabilities(models, modelRegistry.GetModelProviders, modelRegistry.GetResponsesWebSearchCapability, applyPatchCapabilityForModel, optimizeMultiAgentV2, version)
}

func filterCodexProviderModels(models []map[string]any, providersForModel func(string) []string) []map[string]any {
	if providersForModel == nil {
		return nil
	}
	filtered := make([]map[string]any, 0, len(models))
	for _, model := range models {
		id, _ := model["id"].(string)
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if isCodexBackedModel(id, providersForModel) {
			filtered = append(filtered, model)
		}
	}
	return filtered
}

func isCodexBackedModel(id string, providersForModel func(string) []string) bool {
	for _, provider := range providersForModel(id) {
		if strings.EqualFold(strings.TrimSpace(provider), "codex") {
			return true
		}
	}
	return false
}

// CodexModels handles the /v1/codex/models endpoint, returning the Codex client
// model catalog restricted to Codex-backed models so Codex's model_catalog_url
// does not pull unrelated Claude or Gemini models into the Codex picker.
func (h *OpenAIAPIHandler) CodexModels(c *gin.Context) {
	clientVersion := c.Query("client_version")
	body, errMarshal := codexmodels.MarshalCompact(h.codexOnlyClientModelsResponse(clientVersion))
	if errMarshal != nil {
		c.JSON(http.StatusInternalServerError, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: fmt.Sprintf("Failed to encode model list: %v", errMarshal),
				Type:    "server_error",
			},
		})
		return
	}
	h.WriteModelListResponse(c, h.HandlerType(), body)
}

// CodexClientModelsResponse builds a Codex client model response.
func CodexClientModelsResponse(models []map[string]any) map[string]any {
	return codexmodels.BuildResponse(models, nil, false)
}

// CodexClientModelsResponseWithMultiAgentV2 builds a Codex client model response
// and advertises multi-agent v2 for synthesized models when enabled.
func CodexClientModelsResponseWithMultiAgentV2(models []map[string]any, enabled bool) map[string]any {
	return codexmodels.BuildResponse(models, nil, enabled)
}

// CodexClientModelsResponseForClient builds a Codex client model response
// tailored for a specific client version.
func CodexClientModelsResponseForClient(models []map[string]any, clientVersion string, enabled bool) map[string]any {
	return codexmodels.BuildResponseForClient(models, nil, enabled, clientVersion)
}
