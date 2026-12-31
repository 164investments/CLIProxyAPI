package management

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usageattribution"
)

func TestUsageAttributionHandlers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &Handler{}

	usageattribution.Default().RecordEvent(usageattribution.Event{
		Timestamp:           time.Now(),
		User:                "hayden",
		Project:             "unattributed",
		Business:            "Simply VRM",
		Client:              "hayden/Simply VRM",
		Feature:             "handler-test",
		Provider:            "claude",
		Model:               "claude-opus-5-6",
		Account:             "user@example.com",
		SessionID:           "handler-test-session",
		UserAgent:           "claude-cli/2.1",
		StatusCode:          200,
		Requests:            1,
		TotalTokens:         15000,
		InputTokens:         500,
		OutputTokens:        300,
		CacheReadTokens:     14000,
		CacheCreationTokens: 200,
	})

	router := gin.New()
	router.GET("/attribution", h.GetUsageAttribution)
	router.GET("/timeseries", h.GetUsageTimeseries)
	router.GET("/diagnostics", h.GetUsageDiagnostics)
	router.GET("/recent", h.GetUsageRecent)

	for _, tc := range []struct {
		url        string
		wantStatus int
	}{
		{"/attribution?group_by=actor&sort_by=estimated_usd&provider=claude", http.StatusOK},
		{"/attribution?group_by=feature&feature=handler-test", http.StatusOK},
		{"/attribution?group_by=invalid", http.StatusBadRequest},
		{"/attribution?sort_by=invalid", http.StatusBadRequest},
		{"/timeseries?bucket=hour&split_by=actor&provider=claude", http.StatusOK},
		{"/timeseries?bucket=minute", http.StatusBadRequest},
		{"/diagnostics?provider=claude", http.StatusOK},
		{"/recent?limit=10&feature=handler-test", http.StatusOK},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, tc.url, nil)
		router.ServeHTTP(w, req)
		if w.Code != tc.wantStatus {
			t.Fatalf("GET %s status = %d, want %d (body=%s)", tc.url, w.Code, tc.wantStatus, w.Body.String())
		}
		if tc.wantStatus == http.StatusOK {
			var payload map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
				t.Fatalf("GET %s invalid JSON: %v", tc.url, err)
			}
		}
	}
}
