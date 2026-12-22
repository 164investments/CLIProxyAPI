package management

import (
	"context"
	"net/http"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/geminibilling"
)

var (
	geminiBillingOnce    sync.Once
	geminiBillingService *geminibilling.Service
)

// GetGeminiBilling returns month-to-date Google-billed spend per Gemini project
// against its monthly cap, read from the Cloud Billing export to BigQuery.
func (h *Handler) GetGeminiBilling(c *gin.Context) {
	if h == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "handler not initialized"})
		return
	}
	h.mu.Lock()
	var cfg config.GeminiBillingConfig
	if h.cfg != nil {
		cfg = h.cfg.GeminiBilling
	}
	h.mu.Unlock()

	geminiBillingOnce.Do(func() { geminiBillingService = geminibilling.NewService() })
	c.JSON(http.StatusOK, geminiBillingService.Snapshot(context.WithoutCancel(c.Request.Context()), cfg))
}
