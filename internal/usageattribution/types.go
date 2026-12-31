package usageattribution

import (
	"strings"
	"time"
)

type GroupBy string

const (
	GroupByActor           GroupBy = "actor"
	GroupByUser            GroupBy = "user"
	GroupByProject         GroupBy = "project"
	GroupByBusiness        GroupBy = "business"
	GroupByComputer        GroupBy = "computer"
	GroupByClient          GroupBy = "client"
	GroupByFeature         GroupBy = "feature"
	GroupByProvider        GroupBy = "provider"
	GroupByModel           GroupBy = "model"
	GroupByAccount         GroupBy = "account"
	GroupByUserAgent       GroupBy = "user_agent"
	GroupByReasoningEffort GroupBy = "reasoning_effort"
	GroupByStatusCode      GroupBy = "status_code"
	GroupByEndpoint        GroupBy = "endpoint"
	GroupBySession         GroupBy = "session"
)

func ValidGroupBy(value string) (GroupBy, bool) {
	v := GroupBy(strings.ToLower(strings.TrimSpace(value)))
	switch v {
	case GroupByActor,
		GroupByUser,
		GroupByProject,
		GroupByBusiness,
		GroupByComputer,
		GroupByClient,
		GroupByFeature,
		GroupByProvider,
		GroupByModel,
		GroupByAccount,
		GroupByUserAgent,
		GroupByReasoningEffort,
		GroupByStatusCode,
		GroupByEndpoint,
		GroupBySession:
		return v, true
	default:
		return GroupByActor, false
	}
}

type SortBy string

const (
	SortByEstimatedUSD  SortBy = "estimated_usd"
	SortByTotalTokens   SortBy = "total_tokens"
	SortByOutputTokens  SortBy = "output_tokens"
	SortByInputTokens   SortBy = "input_tokens"
	SortByCacheCreation SortBy = "cache_creation_tokens"
	SortByRequests      SortBy = "requests"
	SortByFailed        SortBy = "failed"
	SortByOver200K      SortBy = "over_200k"
)

func ValidSortBy(value string) (SortBy, bool) {
	v := SortBy(strings.ToLower(strings.TrimSpace(value)))
	switch v {
	case SortByEstimatedUSD,
		SortByTotalTokens,
		SortByOutputTokens,
		SortByInputTokens,
		SortByCacheCreation,
		SortByRequests,
		SortByFailed,
		SortByOver200K:
		return v, true
	default:
		return SortByTotalTokens, false
	}
}

type Filter struct {
	Actor           string `json:"actor,omitempty"`
	User            string `json:"user,omitempty"`
	Project         string `json:"project,omitempty"`
	Business        string `json:"business,omitempty"`
	Computer        string `json:"computer,omitempty"`
	Client          string `json:"client,omitempty"`
	Feature         string `json:"feature,omitempty"`
	Provider        string `json:"provider,omitempty"`
	Model           string `json:"model,omitempty"`
	Account         string `json:"account,omitempty"`
	UserAgent       string `json:"user_agent,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	StatusCode      string `json:"status_code,omitempty"`
	Endpoint        string `json:"endpoint,omitempty"`
	SessionID       string `json:"session_id,omitempty"`
	OnlyFailed      bool   `json:"only_failed,omitempty"`
}

// Event is the durable JSONL record appended to attribution.jsonl.
// Existing field names are preserved verbatim for backward compatibility with
// historical records; newly added fields use omitempty so legacy lines load cleanly.
type Event struct {
	Timestamp           time.Time `json:"Timestamp"`
	User                string    `json:"User"`
	Project             string    `json:"Project"`
	Business            string    `json:"Business"`
	Computer            string    `json:"Computer"`
	Client              string    `json:"Client"`
	Provider            string    `json:"Provider"`
	Model               string    `json:"Model"`
	Requests            int64     `json:"Requests"`
	TotalTokens         int64     `json:"TotalTokens"`
	InputTokens         int64     `json:"InputTokens"`
	OutputTokens        int64     `json:"OutputTokens"`
	LatencyMs           int64     `json:"LatencyMs"`
	Failed              bool      `json:"Failed"`
	Feature             string    `json:"Feature,omitempty"`
	Account             string    `json:"Account,omitempty"`
	AuthIndex           string    `json:"AuthIndex,omitempty"`
	SessionID           string    `json:"SessionID,omitempty"`
	ParentSessionID     string    `json:"ParentSessionID,omitempty"`
	NodeKind            string    `json:"NodeKind,omitempty"`
	IsFork              bool      `json:"IsFork,omitempty"`
	IsCompaction        bool      `json:"IsCompaction,omitempty"`
	UserAgent           string    `json:"UserAgent,omitempty"`
	Endpoint            string    `json:"Endpoint,omitempty"`
	ReasoningEffort     string    `json:"ReasoningEffort,omitempty"`
	ServiceTier         string    `json:"ServiceTier,omitempty"`
	StatusCode          int       `json:"StatusCode,omitempty"`
	RequestID           string    `json:"RequestID,omitempty"`
	TraceID             string    `json:"TraceID,omitempty"`
	CacheReadTokens     int64     `json:"CacheReadTokens,omitempty"`
	CacheCreationTokens int64     `json:"CacheCreationTokens,omitempty"`
	ReasoningTokens     int64     `json:"ReasoningTokens,omitempty"`
}

type Row struct {
	Key                 string    `json:"key"`
	Requests            int64     `json:"requests"`
	Failed              int64     `json:"failed"`
	TotalTokens         int64     `json:"total_tokens"`
	InputTokens         int64     `json:"input_tokens"`
	OutputTokens        int64     `json:"output_tokens"`
	CacheReadTokens     int64     `json:"cache_read_tokens"`
	CacheCreationTokens int64     `json:"cache_creation_tokens"`
	ReasoningTokens     int64     `json:"reasoning_tokens"`
	EstimatedUSD        float64   `json:"estimated_usd"`
	AvgTokensPerRequest int64     `json:"avg_tokens_per_request"`
	MaxTokens           int64     `json:"max_tokens"`
	RequestsOver100K    int64     `json:"requests_over_100k"`
	RequestsOver200K    int64     `json:"requests_over_200k"`
	OvernightRequests   int64     `json:"overnight_requests"`
	AvgLatencyMs        int64     `json:"avg_latency_ms"`
	CacheHitRate        float64   `json:"cache_hit_rate"`
	HasCacheSplit       bool      `json:"has_cache_split"`
	LastSeen            time.Time `json:"last_seen"`

	// Internal accumulators used before finalize().
	latencySumMs     int64
	cacheSplitPrompt int64
	cacheSplitRead   int64
	cacheSplitReqs   int64
}

func (r *Row) finalize() {
	if r.Requests > 0 {
		r.AvgTokensPerRequest = r.TotalTokens / r.Requests
		r.AvgLatencyMs = r.latencySumMs / r.Requests
	}
	if r.cacheSplitPrompt > 0 {
		r.CacheHitRate = round4(float64(r.cacheSplitRead) / float64(r.cacheSplitPrompt))
		r.HasCacheSplit = true
	}
	r.EstimatedUSD = round2(r.EstimatedUSD)
}

type Snapshot struct {
	GroupBy     GroupBy   `json:"group_by"`
	SortBy      SortBy    `json:"sort_by"`
	Since       time.Time `json:"since"`
	Until       time.Time `json:"until"`
	GeneratedAt time.Time `json:"generated_at"`
	Filters     Filter    `json:"filters,omitempty"`
	Total       Row       `json:"total"`
	Rows        []Row     `json:"rows"`
}

type TimeseriesPoint struct {
	Timestamp           time.Time `json:"timestamp"`
	Requests            int64     `json:"requests"`
	Failed              int64     `json:"failed"`
	TotalTokens         int64     `json:"total_tokens"`
	InputTokens         int64     `json:"input_tokens"`
	OutputTokens        int64     `json:"output_tokens"`
	CacheReadTokens     int64     `json:"cache_read_tokens"`
	CacheCreationTokens int64     `json:"cache_creation_tokens"`
	EstimatedUSD        float64   `json:"estimated_usd"`
	RequestsOver200K    int64     `json:"requests_over_200k"`
}

type TimeseriesSeries struct {
	Key    string            `json:"key"`
	Total  Row               `json:"total"`
	Points []TimeseriesPoint `json:"points"`
}

type TimeseriesSnapshot struct {
	Bucket      string             `json:"bucket"`
	SplitBy     GroupBy            `json:"split_by,omitempty"`
	Since       time.Time          `json:"since"`
	Until       time.Time          `json:"until"`
	GeneratedAt time.Time          `json:"generated_at"`
	Filters     Filter             `json:"filters,omitempty"`
	Points      []TimeseriesPoint  `json:"points"`
	Series      []TimeseriesSeries `json:"series,omitempty"`
}

type SessionSummary struct {
	SessionID           string    `json:"session_id"`
	ParentSessionID     string    `json:"parent_session_id,omitempty"`
	ChildSessions       int       `json:"child_sessions"`
	Actor               string    `json:"actor"`
	User                string    `json:"user"`
	Project             string    `json:"project"`
	Feature             string    `json:"feature,omitempty"`
	Provider            string    `json:"provider"`
	Model               string    `json:"model"`
	Account             string    `json:"account,omitempty"`
	UserAgent           string    `json:"user_agent,omitempty"`
	NodeKind            string    `json:"node_kind,omitempty"`
	Requests            int64     `json:"requests"`
	Failed              int64     `json:"failed"`
	TotalTokens         int64     `json:"total_tokens"`
	InputTokens         int64     `json:"input_tokens"`
	OutputTokens        int64     `json:"output_tokens"`
	CacheReadTokens     int64     `json:"cache_read_tokens"`
	CacheCreationTokens int64     `json:"cache_creation_tokens"`
	ReasoningTokens     int64     `json:"reasoning_tokens"`
	EstimatedUSD        float64   `json:"estimated_usd"`
	MaxTokens           int64     `json:"max_tokens"`
	Compactions         int64     `json:"compactions"`
	Forks               int64     `json:"forks"`
	FirstSeen           time.Time `json:"first_seen"`
	LastSeen            time.Time `json:"last_seen"`
}

type MatrixCell struct {
	Actor               string  `json:"actor"`
	Provider            string  `json:"provider"`
	Model               string  `json:"model"`
	Requests            int64   `json:"requests"`
	Failed              int64   `json:"failed"`
	TotalTokens         int64   `json:"total_tokens"`
	InputTokens         int64   `json:"input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens"`
	EstimatedUSD        float64 `json:"estimated_usd"`
	ShareOfUSD          float64 `json:"share_of_usd"`
	ShareOfOutput       float64 `json:"share_of_output"`
	AvgTokensPerRequest int64   `json:"avg_tokens_per_request"`
	RequestsOver200K    int64   `json:"requests_over_200k"`
}

type DiagnosticAlert struct {
	Severity       string  `json:"severity"`
	Category       string  `json:"category"`
	Target         string  `json:"target"`
	Provider       string  `json:"provider,omitempty"`
	Model          string  `json:"model,omitempty"`
	Title          string  `json:"title"`
	Detail         string  `json:"detail"`
	Recommendation string  `json:"recommendation"`
	EstimatedUSD   float64 `json:"estimated_usd,omitempty"`
}

type UnlabeledKeyInfo struct {
	Client       string    `json:"client"`
	Requests     int64     `json:"requests"`
	TotalTokens  int64     `json:"total_tokens"`
	OutputTokens int64     `json:"output_tokens"`
	EstimatedUSD float64   `json:"estimated_usd"`
	Models       []string  `json:"models"`
	LastSeen     time.Time `json:"last_seen"`
}

type DiagnosticsSummary struct {
	Requests          int64   `json:"requests"`
	Failed            int64   `json:"failed"`
	FailureRate       float64 `json:"failure_rate"`
	TotalTokens       int64   `json:"total_tokens"`
	InputTokens       int64   `json:"input_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	CacheReadTokens   int64   `json:"cache_read_tokens"`
	CacheCreation     int64   `json:"cache_creation_tokens"`
	ReasoningTokens   int64   `json:"reasoning_tokens"`
	EstimatedUSD      float64 `json:"estimated_usd"`
	CacheHitRate      float64 `json:"cache_hit_rate"`
	HasCacheSplit     bool    `json:"has_cache_split"`
	OpusShareOfClaude float64 `json:"opus_share_of_claude"`
	Over200KShare     float64 `json:"over_200k_share"`
	OvernightShare    float64 `json:"overnight_share"`
	UnlabeledShare    float64 `json:"unlabeled_share"`
	TrackedSessions   int     `json:"tracked_sessions"`
	ActiveActors      int     `json:"active_actors"`
	ActiveModels      int     `json:"active_models"`
}

type DiagnosticsSnapshot struct {
	Since         time.Time          `json:"since"`
	Until         time.Time          `json:"until"`
	GeneratedAt   time.Time          `json:"generated_at"`
	Filters       Filter             `json:"filters,omitempty"`
	Summary       DiagnosticsSummary `json:"summary"`
	Alerts        []DiagnosticAlert  `json:"alerts"`
	TopCulprits   []MatrixCell       `json:"top_culprits"`
	TopSessions   []SessionSummary   `json:"top_sessions"`
	UnlabeledKeys []UnlabeledKeyInfo `json:"unlabeled_keys"`
	Providers     []Row              `json:"providers"`
}

type RecentEventsSnapshot struct {
	GeneratedAt time.Time `json:"generated_at"`
	Filters     Filter    `json:"filters,omitempty"`
	Total       int       `json:"total"`
	Events      []Event   `json:"events"`
}
