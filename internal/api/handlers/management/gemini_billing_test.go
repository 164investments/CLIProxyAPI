package management

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestGetGeminiBillingReportsDisabledWithoutQuerying(t *testing.T) {
	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/observability/usage/gemini-billing", nil)

	h := &Handler{cfg: &config.Config{}}
	h.GetGeminiBilling(ginCtx)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Enabled  bool              `json:"enabled"`
		Projects []json.RawMessage `json:"projects"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload.Enabled || payload.Projects == nil || len(payload.Projects) != 0 {
		t.Fatalf("unexpected payload: %s", rec.Body.String())
	}
}
