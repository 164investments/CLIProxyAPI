package management

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usageattribution"
)

func parseAttributionFilter(c *gin.Context) usageattribution.Filter {
	onlyFailed := strings.EqualFold(strings.TrimSpace(c.Query("failed")), "true") ||
		strings.TrimSpace(c.Query("failed")) == "1"
	return usageattribution.Filter{
		Actor:           strings.TrimSpace(c.Query("actor")),
		User:            strings.TrimSpace(c.Query("user")),
		Project:         strings.TrimSpace(c.Query("project")),
		Business:        strings.TrimSpace(c.Query("business")),
		Computer:        strings.TrimSpace(c.Query("computer")),
		Client:          strings.TrimSpace(c.Query("client")),
		Feature:         strings.TrimSpace(c.Query("feature")),
		Provider:        strings.TrimSpace(c.Query("provider")),
		Model:           strings.TrimSpace(c.Query("model")),
		Account:         strings.TrimSpace(c.Query("account")),
		UserAgent:       strings.TrimSpace(c.Query("user_agent")),
		ReasoningEffort: strings.TrimSpace(c.Query("reasoning_effort")),
		StatusCode:      strings.TrimSpace(c.Query("status_code")),
		Endpoint:        strings.TrimSpace(c.Query("endpoint")),
		SessionID:       strings.TrimSpace(c.Query("session_id")),
		OnlyFailed:      onlyFailed,
	}
}

func parseTimeRange(c *gin.Context, defaultLookback time.Duration) (time.Time, time.Time, bool) {
	now := time.Now()
	since := now.Add(-defaultLookback)
	if value := strings.TrimSpace(c.Query("since")); value != "" {
		parsed, err := time.Parse(time.RFC3339, value)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "since must be an RFC3339 timestamp"})
			return time.Time{}, time.Time{}, false
		}
		since = parsed
	}
	until := now
	if value := strings.TrimSpace(c.Query("until")); value != "" {
		parsed, err := time.Parse(time.RFC3339, value)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "until must be an RFC3339 timestamp"})
			return time.Time{}, time.Time{}, false
		}
		until = parsed
	}
	return since, until, true
}

func (h *Handler) GetUsageAttribution(c *gin.Context) {
	rawGroup := strings.TrimSpace(c.Query("group_by"))
	groupBy := usageattribution.GroupByActor
	if rawGroup != "" {
		parsed, ok := usageattribution.ValidGroupBy(rawGroup)
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{
				"error": "group_by must be actor, user, project, business, computer, client, feature, provider, model, account, user_agent, reasoning_effort, status_code, endpoint, or session",
			})
			return
		}
		groupBy = parsed
	}

	sortBy := usageattribution.SortByEstimatedUSD
	if rawSort := strings.TrimSpace(c.Query("sort_by")); rawSort != "" {
		parsed, ok := usageattribution.ValidSortBy(rawSort)
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{
				"error": "sort_by must be estimated_usd, total_tokens, output_tokens, input_tokens, cache_creation_tokens, requests, failed, or over_200k",
			})
			return
		}
		sortBy = parsed
	}

	since, until, ok := parseTimeRange(c, 30*24*time.Hour)
	if !ok {
		return
	}

	limit := 100
	if value := strings.TrimSpace(c.Query("limit")); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "limit must be a positive integer"})
			return
		}
		limit = parsed
	}

	filter := parseAttributionFilter(c)
	c.JSON(http.StatusOK, usageattribution.Default().Query(groupBy, sortBy, filter, since, until, limit))
}

func (h *Handler) GetUsageTimeseries(c *gin.Context) {
	since, until, ok := parseTimeRange(c, 7*24*time.Hour)
	if !ok {
		return
	}
	bucket := strings.TrimSpace(c.Query("bucket"))
	if bucket != "" && bucket != "hour" && bucket != "day" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "bucket must be hour or day"})
		return
	}

	var splitBy usageattribution.GroupBy
	if rawSplit := strings.TrimSpace(c.Query("split_by")); rawSplit != "" {
		parsed, ok := usageattribution.ValidGroupBy(rawSplit)
		if !ok || parsed == usageattribution.GroupBySession {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid split_by dimension"})
			return
		}
		splitBy = parsed
	}

	topN := 5
	if value := strings.TrimSpace(c.Query("top_n")); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "top_n must be a positive integer"})
			return
		}
		topN = parsed
	}

	filter := parseAttributionFilter(c)
	c.JSON(http.StatusOK, usageattribution.Default().Timeseries(filter, since, until, bucket, splitBy, topN))
}

func (h *Handler) GetUsageDiagnostics(c *gin.Context) {
	since, until, ok := parseTimeRange(c, 7*24*time.Hour)
	if !ok {
		return
	}
	filter := parseAttributionFilter(c)
	c.JSON(http.StatusOK, usageattribution.Default().Diagnostics(filter, since, until))
}

func (h *Handler) GetUsageRecent(c *gin.Context) {
	limit := 50
	if value := strings.TrimSpace(c.Query("limit")); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "limit must be a positive integer"})
			return
		}
		limit = parsed
	}
	filter := parseAttributionFilter(c)
	c.JSON(http.StatusOK, usageattribution.Default().RecentEvents(filter, limit))
}
