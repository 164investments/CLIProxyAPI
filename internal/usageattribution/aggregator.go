package usageattribution

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const (
	defaultDataPath        = "usage/attribution.jsonl"
	defaultRetentionDays   = 90
	sessionRetentionWindow = 14 * 24 * time.Hour
	maxTrackedSessions     = 25000
	recentBufferCapacity   = 1000
	pruneInterval          = 10 * time.Minute
)

var (
	authPrefixPat = regexp.MustCompile(`^(?:claude|codex|antigravity|gemini|openai|vertex|xai|kimi|meta|devin)-(?:[0-9a-f]{6,}-)?`)
	authSuffixPat = regexp.MustCompile(`(?:-(?:pro|plus|team|enterprise|max|free))?\.json$`)
	emailPattern  = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	uaVersionPart = regexp.MustCompile(`^([A-Za-z0-9._\-]+)(?:/([0-9]+(?:\.[0-9]+)?|[A-Za-z][A-Za-z0-9._\-]*))?`)
)

type hourlyKey struct {
	hourUnix        int64
	user            string
	project         string
	business        string
	computer        string
	client          string
	feature         string
	provider        string
	model           string
	account         string
	userAgent       string
	reasoningEffort string
	statusCode      string
	endpoint        string
}

type hourlyBucket struct {
	requests            int64
	failed              int64
	totalTokens         int64
	inputTokens         int64
	outputTokens        int64
	cacheReadTokens     int64
	cacheCreationTokens int64
	reasoningTokens     int64
	estimatedUSD        float64
	maxTokens           int64
	requestsOver100K    int64
	requestsOver200K    int64
	latencySumMs        int64
	cacheSplitPrompt    int64
	cacheSplitRead      int64
	cacheSplitReqs      int64
	lastSeen            time.Time
}

type sessionState struct {
	summary SessionSummary
}

type Aggregator struct {
	mu        sync.RWMutex
	enabled   bool
	path      string
	retention time.Duration
	labels    map[string]config.UsageAttributionLabel

	interned   map[string]string
	hourly     map[hourlyKey]*hourlyBucket
	sessions   map[string]*sessionState
	recent     []Event
	recentNext int
	recentFull bool
	lastPruned time.Time

	fileMu     sync.Mutex
	appendFile *os.File
	appendPath string
}

var defaultAggregator = newAggregator()

func newAggregator() *Aggregator {
	return &Aggregator{
		interned: make(map[string]string, 512),
		hourly:   make(map[hourlyKey]*hourlyBucket, 4096),
		sessions: make(map[string]*sessionState, 1024),
		recent:   make([]Event, 0, recentBufferCapacity),
	}
}

// NewAggregator creates an isolated Aggregator instance (primarily for tests).
func NewAggregator() *Aggregator { return newAggregator() }

func init() { usage.RegisterNamedPlugin("usage-attribution", defaultAggregator) }

func Default() *Aggregator { return defaultAggregator }

func Configure(cfg config.UsageAttributionConfig, baseDir string) error {
	return defaultAggregator.Configure(cfg, baseDir)
}

func (a *Aggregator) Close() error {
	a.fileMu.Lock()
	defer a.fileMu.Unlock()
	if a.appendFile != nil {
		err := a.appendFile.Close()
		a.appendFile = nil
		a.appendPath = ""
		return err
	}
	return nil
}

func (a *Aggregator) Configure(cfg config.UsageAttributionConfig, baseDir string) error {
	days := cfg.RetentionDays
	if days <= 0 {
		days = defaultRetentionDays
	}
	path := strings.TrimSpace(cfg.DataPath)
	if path == "" {
		path = defaultDataPath
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(baseDir, path)
	}
	labels := make(map[string]config.UsageAttributionLabel, len(cfg.ClientKeyLabels))
	for fingerprint, label := range cfg.ClientKeyLabels {
		fingerprint = strings.ToLower(strings.TrimSpace(fingerprint))
		if len(fingerprint) == sha256.Size*2 {
			labels[fingerprint] = label
		}
	}
	a.mu.Lock()
	unchanged := a.path == path && a.retention == time.Duration(days)*24*time.Hour && a.enabled == cfg.Enabled
	pathChanged := a.path != path
	a.enabled, a.path, a.retention, a.labels = cfg.Enabled, path, time.Duration(days)*24*time.Hour, labels
	a.mu.Unlock()

	if pathChanged || !cfg.Enabled {
		_ = a.Close()
	}
	if !cfg.Enabled || unchanged {
		return nil
	}
	return a.load()
}

func (a *Aggregator) load() error {
	a.mu.RLock()
	path, retention := a.path, a.retention
	a.mu.RUnlock()
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open usage attribution ledger: %w", err)
	}
	defer f.Close()

	now := time.Now()
	cutoff := now.Add(-retention)
	sessionCutoff := now.Add(-sessionRetentionWindow)

	interned := make(map[string]string, 512)
	hourly := make(map[hourlyKey]*hourlyBucket, 8192)
	sessions := make(map[string]*sessionState, 1024)
	recent := make([]Event, 0, recentBufferCapacity)
	recentNext := 0
	recentFull := false

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 2<<20)
	for scanner.Scan() {
		var event Event
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			continue
		}
		if event.Timestamp.IsZero() || event.Timestamp.Before(cutoff) {
			continue
		}
		ingestInto(interned, hourly, sessions, sessionCutoff, event)
		if len(recent) < recentBufferCapacity {
			recent = append(recent, event)
		} else {
			recent[recentNext] = event
			recentNext = (recentNext + 1) % recentBufferCapacity
			recentFull = true
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read usage attribution ledger: %w", err)
	}
	trimSessions(sessions, sessionCutoff)

	a.mu.Lock()
	a.interned = interned
	a.hourly = hourly
	a.sessions = sessions
	a.recent = recent
	a.recentNext = recentNext
	a.recentFull = recentFull
	a.lastPruned = now
	a.mu.Unlock()
	return nil
}

func (a *Aggregator) HandleUsage(ctx context.Context, record usage.Record) {
	a.mu.RLock()
	enabled, labels, path := a.enabled, a.labels, a.path
	a.mu.RUnlock()
	if !enabled {
		return
	}

	meta := logging.GetClientRequestMetadata(ctx)
	fingerprint := clientFingerprint(record.APIKey)
	label := labels[fingerprint]

	cacheRead := record.Detail.CacheReadTokens
	cacheCreation := record.Detail.CacheCreationTokens
	if cacheRead == 0 && cacheCreation == 0 && record.Detail.CachedTokens > 0 {
		cacheRead = record.Detail.CachedTokens
	}
	reasoning := record.Detail.ReasoningTokens
	totalTokens := record.Detail.TotalTokens
	if totalTokens == 0 {
		totalTokens = record.Detail.InputTokens + record.Detail.OutputTokens + cacheRead + cacheCreation
	}

	statusCode := logging.GetResponseStatus(ctx)
	event := Event{
		Timestamp:           time.Now(),
		User:                first(meta.User, label.User, "unattributed"),
		Project:             first(meta.Project, label.Project, "unattributed"),
		Business:            first(meta.Business, label.Business, "unattributed"),
		Computer:            first(meta.Computer, label.Computer, "unattributed"),
		Client:              clientDisplay(fingerprint, label),
		Feature:             first(meta.Feature, label.Feature),
		Provider:            first(record.Provider, "unknown"),
		Model:               first(record.ResponseModel, record.Model, "unknown"),
		Account:             sanitizeAccount(record.Source, record.AuthID, record.AuthIndex, record.APIKey),
		AuthIndex:           strings.TrimSpace(record.AuthIndex),
		SessionID:           first(meta.SessionID, record.SessionID),
		ParentSessionID:     first(meta.ParentSessionID, record.ParentSessionID),
		NodeKind:            strings.TrimSpace(meta.NodeKind),
		IsFork:              meta.IsFork,
		IsCompaction:        meta.IsCompaction,
		UserAgent:           normalizeUserAgent(meta.UserAgent),
		Endpoint:            strings.TrimSpace(logging.GetEndpoint(ctx)),
		ReasoningEffort:     strings.ToLower(strings.TrimSpace(record.ReasoningEffort)),
		ServiceTier:         first(record.ResponseServiceTier, record.ServiceTier),
		StatusCode:          statusCode,
		RequestID:           strings.TrimSpace(record.RequestID),
		TraceID:             strings.TrimSpace(record.TraceID),
		Requests:            1,
		Failed:              record.Failed,
		TotalTokens:         totalTokens,
		InputTokens:         record.Detail.InputTokens,
		OutputTokens:        record.Detail.OutputTokens,
		CacheReadTokens:     cacheRead,
		CacheCreationTokens: cacheCreation,
		ReasoningTokens:     reasoning,
		LatencyMs:           record.Latency.Milliseconds(),
	}

	a.RecordEvent(event)
	_ = a.appendEvent(path, event)
}

// RecordEvent ingests an already-constructed Event into the in-memory rollups.
func (a *Aggregator) RecordEvent(event Event) {
	now := event.Timestamp
	if now.IsZero() {
		now = time.Now()
		event.Timestamp = now
	}
	a.mu.Lock()
	sessionCutoff := now.Add(-sessionRetentionWindow)
	ingestInto(a.interned, a.hourly, a.sessions, sessionCutoff, event)
	if len(a.recent) < recentBufferCapacity {
		a.recent = append(a.recent, event)
	} else {
		a.recent[a.recentNext] = event
		a.recentNext = (a.recentNext + 1) % recentBufferCapacity
		a.recentFull = true
	}
	if a.lastPruned.IsZero() || now.Sub(a.lastPruned) >= pruneInterval {
		a.pruneLocked(now)
	}
	a.mu.Unlock()
}

func (a *Aggregator) pruneLocked(now time.Time) {
	cutoffUnix := now.Add(-a.retention).Truncate(time.Hour).Unix()
	for k := range a.hourly {
		if k.hourUnix < cutoffUnix {
			delete(a.hourly, k)
		}
	}
	trimSessions(a.sessions, now.Add(-sessionRetentionWindow))
	a.lastPruned = now
}

func (a *Aggregator) appendEvent(path string, event Event) error {
	if path == "" {
		return nil
	}
	line, err := json.Marshal(event)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	a.fileMu.Lock()
	defer a.fileMu.Unlock()
	if a.appendFile == nil || a.appendPath != path {
		if a.appendFile != nil {
			_ = a.appendFile.Close()
			a.appendFile = nil
			a.appendPath = ""
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		a.appendFile = f
		a.appendPath = path
	}
	_, err = a.appendFile.Write(line)
	return err
}

func internStr(table map[string]string, s string) string {
	if s == "" {
		return ""
	}
	if v, ok := table[s]; ok {
		return v
	}
	// Cap interning table size to guard against unexpected high-cardinality headers.
	if len(table) > 50000 {
		return s
	}
	table[s] = s
	return s
}

func statusBucketLabel(code int, failed bool) string {
	if code > 0 {
		return strconv.Itoa(code)
	}
	if failed {
		return "error"
	}
	return "ok"
}

func ingestInto(
	interned map[string]string,
	hourly map[hourlyKey]*hourlyBucket,
	sessions map[string]*sessionState,
	sessionCutoff time.Time,
	event Event,
) {
	reqs := event.Requests
	if reqs <= 0 {
		reqs = 1
	}
	key := hourlyKey{
		hourUnix:        event.Timestamp.Truncate(time.Hour).Unix(),
		user:            internStr(interned, first(event.User, "unattributed")),
		project:         internStr(interned, first(event.Project, "unattributed")),
		business:        internStr(interned, first(event.Business, "unattributed")),
		computer:        internStr(interned, first(event.Computer, "unattributed")),
		client:          internStr(interned, first(event.Client, "unattributed")),
		feature:         internStr(interned, first(event.Feature, "untagged")),
		provider:        internStr(interned, first(event.Provider, "unknown")),
		model:           internStr(interned, first(event.Model, "unknown")),
		account:         internStr(interned, first(event.Account, "unknown")),
		userAgent:       internStr(interned, first(event.UserAgent, "unknown")),
		reasoningEffort: internStr(interned, first(event.ReasoningEffort, "default")),
		statusCode:      internStr(interned, statusBucketLabel(event.StatusCode, event.Failed)),
		endpoint:        internStr(interned, first(event.Endpoint, "unknown")),
	}

	b, ok := hourly[key]
	if !ok {
		b = &hourlyBucket{}
		hourly[key] = b
	}

	estUSD := EstimateUSD(
		key.provider,
		key.model,
		event.InputTokens,
		event.CacheReadTokens,
		event.CacheCreationTokens,
		event.OutputTokens,
		event.TotalTokens,
	)

	b.requests += reqs
	if event.Failed {
		b.failed += reqs
	}
	b.totalTokens += event.TotalTokens
	b.inputTokens += event.InputTokens
	b.outputTokens += event.OutputTokens
	b.cacheReadTokens += event.CacheReadTokens
	b.cacheCreationTokens += event.CacheCreationTokens
	b.reasoningTokens += event.ReasoningTokens
	b.estimatedUSD += estUSD
	if event.TotalTokens > b.maxTokens {
		b.maxTokens = event.TotalTokens
	}
	if event.TotalTokens >= 100000 {
		b.requestsOver100K += reqs
	}
	if event.TotalTokens >= 200000 {
		b.requestsOver200K += reqs
	}
	if event.LatencyMs > 0 {
		b.latencySumMs += event.LatencyMs
	}
	if readTok, promptTok, okCache := promptTokensForCacheRate(
		key.provider,
		key.model,
		event.InputTokens,
		event.CacheReadTokens,
		event.CacheCreationTokens,
	); okCache {
		b.cacheSplitRead += readTok
		b.cacheSplitPrompt += promptTok
		b.cacheSplitReqs += reqs
	}
	if event.Timestamp.After(b.lastSeen) {
		b.lastSeen = event.Timestamp
	}

	// Track individual sessions within the active session window.
	if sid := strings.TrimSpace(event.SessionID); sid != "" && !event.Timestamp.Before(sessionCutoff) {
		st, exists := sessions[sid]
		if !exists {
			st = &sessionState{
				summary: SessionSummary{
					SessionID:       sid,
					ParentSessionID: strings.TrimSpace(event.ParentSessionID),
					Actor:           ActorKey(key.user, key.project, key.client),
					User:            key.user,
					Project:         key.project,
					Feature:         key.feature,
					Provider:        key.provider,
					Model:           key.model,
					Account:         key.account,
					UserAgent:       key.userAgent,
					NodeKind:        internStr(interned, event.NodeKind),
					FirstSeen:       event.Timestamp,
					LastSeen:        event.Timestamp,
				},
			}
			sessions[sid] = st
		}
		s := &st.summary
		s.Requests += reqs
		if event.Failed {
			s.Failed += reqs
		}
		s.TotalTokens += event.TotalTokens
		s.InputTokens += event.InputTokens
		s.OutputTokens += event.OutputTokens
		s.CacheReadTokens += event.CacheReadTokens
		s.CacheCreationTokens += event.CacheCreationTokens
		s.ReasoningTokens += event.ReasoningTokens
		s.EstimatedUSD += estUSD
		if event.TotalTokens > s.MaxTokens {
			s.MaxTokens = event.TotalTokens
		}
		if event.IsCompaction {
			s.Compactions++
		}
		if event.IsFork {
			s.Forks++
		}
		if event.Timestamp.Before(s.FirstSeen) {
			s.FirstSeen = event.Timestamp
		}
		if event.Timestamp.After(s.LastSeen) {
			s.LastSeen = event.Timestamp
			s.Model = key.model
			if key.account != "unknown" {
				s.Account = key.account
			}
			if key.feature != "untagged" {
				s.Feature = key.feature
			}
		}
		if s.ParentSessionID == "" && event.ParentSessionID != "" {
			s.ParentSessionID = strings.TrimSpace(event.ParentSessionID)
		}
	}
}

func trimSessions(sessions map[string]*sessionState, cutoff time.Time) {
	for id, st := range sessions {
		if st.summary.LastSeen.Before(cutoff) {
			delete(sessions, id)
		}
	}
	if len(sessions) <= maxTrackedSessions {
		return
	}
	type pair struct {
		id       string
		lastSeen time.Time
	}
	all := make([]pair, 0, len(sessions))
	for id, st := range sessions {
		all = append(all, pair{id: id, lastSeen: st.summary.LastSeen})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].lastSeen.Before(all[j].lastSeen) })
	evict := len(sessions) - maxTrackedSessions
	for i := 0; i < evict; i++ {
		delete(sessions, all[i].id)
	}
}

// Snapshot preserves the legacy call signature while returning the enriched Row fields.
func (a *Aggregator) Snapshot(groupBy GroupBy, since time.Time, limit int) Snapshot {
	return a.Query(groupBy, SortByEstimatedUSD, Filter{}, since, time.Time{}, limit)
}

func (a *Aggregator) Query(
	groupBy GroupBy,
	sortBy SortBy,
	filter Filter,
	since, until time.Time,
	limit int,
) Snapshot {
	if normalized, ok := ValidGroupBy(string(groupBy)); ok {
		groupBy = normalized
	} else {
		groupBy = GroupByActor
	}
	if normalized, ok := ValidSortBy(string(sortBy)); ok {
		sortBy = normalized
	} else {
		sortBy = SortByEstimatedUSD
	}
	now := time.Now()
	if since.IsZero() {
		since = now.Add(-30 * 24 * time.Hour)
	}
	if until.IsZero() {
		until = now
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}

	if groupBy == GroupBySession {
		return a.queryBySession(sortBy, filter, since, until, limit)
	}

	sinceHourUnix := since.Truncate(time.Hour).Unix()
	untilHourUnix := until.Truncate(time.Hour).Unix()

	a.mu.RLock()
	rows := make(map[string]*Row, 64)
	var total Row
	for k, b := range a.hourly {
		if k.hourUnix < sinceHourUnix || k.hourUnix > untilHourUnix {
			continue
		}
		if !matchesFilter(k, b, filter) {
			continue
		}
		overnight := isOvernightHour(k.hourUnix)
		gKey := bucketGroupValue(k, groupBy)
		row, ok := rows[gKey]
		if !ok {
			row = &Row{Key: gKey}
			rows[gKey] = row
		}
		accumulateRow(row, b, overnight)
		accumulateRow(&total, b, overnight)
	}
	a.mu.RUnlock()

	result := make([]Row, 0, len(rows))
	for _, r := range rows {
		r.finalize()
		result = append(result, *r)
	}
	total.finalize()
	sortRows(result, sortBy)
	if len(result) > limit {
		result = result[:limit]
	}

	return Snapshot{
		GroupBy:     groupBy,
		SortBy:      sortBy,
		Since:       since,
		Until:       until,
		GeneratedAt: now,
		Filters:     filter,
		Total:       total,
		Rows:        result,
	}
}

func (a *Aggregator) queryBySession(
	sortBy SortBy,
	filter Filter,
	since, until time.Time,
	limit int,
) Snapshot {
	now := time.Now()
	a.mu.RLock()
	result := make([]Row, 0, len(a.sessions))
	var total Row
	for _, st := range a.sessions {
		s := st.summary
		if s.LastSeen.Before(since) || s.FirstSeen.After(until) {
			continue
		}
		if !matchesSessionFilter(s, filter) {
			continue
		}
		r := Row{
			Key:                 s.SessionID,
			Requests:            s.Requests,
			Failed:              s.Failed,
			TotalTokens:         s.TotalTokens,
			InputTokens:         s.InputTokens,
			OutputTokens:        s.OutputTokens,
			CacheReadTokens:     s.CacheReadTokens,
			CacheCreationTokens: s.CacheCreationTokens,
			ReasoningTokens:     s.ReasoningTokens,
			EstimatedUSD:        s.EstimatedUSD,
			MaxTokens:           s.MaxTokens,
			LastSeen:            s.LastSeen,
		}
		if readTok, promptTok, okCache := promptTokensForCacheRate(
			s.Provider, s.Model, s.InputTokens, s.CacheReadTokens, s.CacheCreationTokens,
		); okCache {
			r.cacheSplitRead = readTok
			r.cacheSplitPrompt = promptTok
			total.cacheSplitRead += readTok
			total.cacheSplitPrompt += promptTok
		}
		r.finalize()
		result = append(result, r)

		total.Requests += s.Requests
		total.Failed += s.Failed
		total.TotalTokens += s.TotalTokens
		total.InputTokens += s.InputTokens
		total.OutputTokens += s.OutputTokens
		total.CacheReadTokens += s.CacheReadTokens
		total.CacheCreationTokens += s.CacheCreationTokens
		total.ReasoningTokens += s.ReasoningTokens
		total.EstimatedUSD += s.EstimatedUSD
		if s.MaxTokens > total.MaxTokens {
			total.MaxTokens = s.MaxTokens
		}
		if s.LastSeen.After(total.LastSeen) {
			total.LastSeen = s.LastSeen
		}
	}
	a.mu.RUnlock()

	total.finalize()
	sortRows(result, sortBy)
	if len(result) > limit {
		result = result[:limit]
	}

	return Snapshot{
		GroupBy:     GroupBySession,
		SortBy:      sortBy,
		Since:       since,
		Until:       until,
		GeneratedAt: now,
		Filters:     filter,
		Total:       total,
		Rows:        result,
	}
}

func (a *Aggregator) RecentEvents(filter Filter, limit int) RecentEventsSnapshot {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	a.mu.RLock()
	ordered := make([]Event, 0, len(a.recent))
	if a.recentFull {
		ordered = append(ordered, a.recent[a.recentNext:]...)
		ordered = append(ordered, a.recent[:a.recentNext]...)
	} else {
		ordered = append(ordered, a.recent...)
	}
	a.mu.RUnlock()

	// Walk newest-first and apply filter.
	matched := make([]Event, 0, min(limit, len(ordered)))
	for i := len(ordered) - 1; i >= 0; i-- {
		ev := ordered[i]
		if !matchesEventFilter(ev, filter) {
			continue
		}
		matched = append(matched, ev)
		if len(matched) >= limit {
			break
		}
	}

	return RecentEventsSnapshot{
		GeneratedAt: time.Now(),
		Filters:     filter,
		Total:       len(matched),
		Events:      matched,
	}
}

func accumulateRow(row *Row, b *hourlyBucket, overnight bool) {
	row.Requests += b.requests
	row.Failed += b.failed
	row.TotalTokens += b.totalTokens
	row.InputTokens += b.inputTokens
	row.OutputTokens += b.outputTokens
	row.CacheReadTokens += b.cacheReadTokens
	row.CacheCreationTokens += b.cacheCreationTokens
	row.ReasoningTokens += b.reasoningTokens
	row.EstimatedUSD += b.estimatedUSD
	if b.maxTokens > row.MaxTokens {
		row.MaxTokens = b.maxTokens
	}
	row.RequestsOver100K += b.requestsOver100K
	row.RequestsOver200K += b.requestsOver200K
	if overnight {
		row.OvernightRequests += b.requests
	}
	row.latencySumMs += b.latencySumMs
	row.cacheSplitPrompt += b.cacheSplitPrompt
	row.cacheSplitRead += b.cacheSplitRead
	row.cacheSplitReqs += b.cacheSplitReqs
	if b.lastSeen.After(row.LastSeen) {
		row.LastSeen = b.lastSeen
	}
}

func sortRows(rows []Row, sortBy SortBy) {
	sort.Slice(rows, func(i, j int) bool {
		switch sortBy {
		case SortByEstimatedUSD:
			if rows[i].EstimatedUSD != rows[j].EstimatedUSD {
				return rows[i].EstimatedUSD > rows[j].EstimatedUSD
			}
		case SortByOutputTokens:
			if rows[i].OutputTokens != rows[j].OutputTokens {
				return rows[i].OutputTokens > rows[j].OutputTokens
			}
		case SortByInputTokens:
			if rows[i].InputTokens != rows[j].InputTokens {
				return rows[i].InputTokens > rows[j].InputTokens
			}
		case SortByCacheCreation:
			if rows[i].CacheCreationTokens != rows[j].CacheCreationTokens {
				return rows[i].CacheCreationTokens > rows[j].CacheCreationTokens
			}
		case SortByRequests:
			if rows[i].Requests != rows[j].Requests {
				return rows[i].Requests > rows[j].Requests
			}
		case SortByFailed:
			if rows[i].Failed != rows[j].Failed {
				return rows[i].Failed > rows[j].Failed
			}
		case SortByOver200K:
			if rows[i].RequestsOver200K != rows[j].RequestsOver200K {
				return rows[i].RequestsOver200K > rows[j].RequestsOver200K
			}
		default:
			if rows[i].TotalTokens != rows[j].TotalTokens {
				return rows[i].TotalTokens > rows[j].TotalTokens
			}
		}
		if rows[i].TotalTokens != rows[j].TotalTokens {
			return rows[i].TotalTokens > rows[j].TotalTokens
		}
		return rows[i].Key < rows[j].Key
	})
}

func ActorKey(user, project, client string) string {
	if u := strings.TrimSpace(user); u != "" && u != "unattributed" {
		return u
	}
	if p := strings.TrimSpace(project); p != "" && p != "unattributed" {
		return p
	}
	if c := strings.TrimSpace(client); c != "" && c != "unattributed" && c != "Uncategorized" {
		return c
	}
	return "unattributed"
}

func bucketGroupValue(k hourlyKey, groupBy GroupBy) string {
	switch groupBy {
	case GroupByActor:
		return ActorKey(k.user, k.project, k.client)
	case GroupByUser:
		return k.user
	case GroupByProject:
		return k.project
	case GroupByBusiness:
		return k.business
	case GroupByComputer:
		return k.computer
	case GroupByClient:
		return k.client
	case GroupByFeature:
		return k.feature
	case GroupByProvider:
		return k.provider
	case GroupByModel:
		return k.model
	case GroupByAccount:
		return k.account
	case GroupByUserAgent:
		return k.userAgent
	case GroupByReasoningEffort:
		return k.reasoningEffort
	case GroupByStatusCode:
		return k.statusCode
	case GroupByEndpoint:
		return k.endpoint
	default:
		return ActorKey(k.user, k.project, k.client)
	}
}

func matchesFilter(k hourlyKey, b *hourlyBucket, f Filter) bool {
	if f.OnlyFailed && b.failed == 0 {
		return false
	}
	if f.Actor != "" && !strings.EqualFold(ActorKey(k.user, k.project, k.client), f.Actor) {
		return false
	}
	if f.User != "" && !strings.EqualFold(k.user, f.User) {
		return false
	}
	if f.Project != "" && !strings.EqualFold(k.project, f.Project) {
		return false
	}
	if f.Business != "" && !strings.EqualFold(k.business, f.Business) {
		return false
	}
	if f.Computer != "" && !strings.EqualFold(k.computer, f.Computer) {
		return false
	}
	if f.Client != "" && !strings.EqualFold(k.client, f.Client) {
		return false
	}
	if f.Feature != "" && !strings.EqualFold(k.feature, f.Feature) {
		return false
	}
	if f.Provider != "" && !strings.EqualFold(k.provider, f.Provider) {
		return false
	}
	if f.Model != "" && !strings.EqualFold(k.model, f.Model) {
		return false
	}
	if f.Account != "" && !strings.EqualFold(k.account, f.Account) {
		return false
	}
	if f.UserAgent != "" && !strings.EqualFold(k.userAgent, f.UserAgent) {
		return false
	}
	if f.ReasoningEffort != "" && !strings.EqualFold(k.reasoningEffort, f.ReasoningEffort) {
		return false
	}
	if f.StatusCode != "" && !strings.EqualFold(k.statusCode, f.StatusCode) {
		return false
	}
	if f.Endpoint != "" && !strings.EqualFold(k.endpoint, f.Endpoint) {
		return false
	}
	return true
}

func matchesSessionFilter(s SessionSummary, f Filter) bool {
	if f.OnlyFailed && s.Failed == 0 {
		return false
	}
	if f.Actor != "" && !strings.EqualFold(s.Actor, f.Actor) {
		return false
	}
	if f.User != "" && !strings.EqualFold(s.User, f.User) {
		return false
	}
	if f.Project != "" && !strings.EqualFold(s.Project, f.Project) {
		return false
	}
	if f.Feature != "" && !strings.EqualFold(s.Feature, f.Feature) {
		return false
	}
	if f.Provider != "" && !strings.EqualFold(s.Provider, f.Provider) {
		return false
	}
	if f.Model != "" && !strings.EqualFold(s.Model, f.Model) {
		return false
	}
	if f.Account != "" && !strings.EqualFold(s.Account, f.Account) {
		return false
	}
	if f.UserAgent != "" && !strings.EqualFold(s.UserAgent, f.UserAgent) {
		return false
	}
	if f.SessionID != "" && !strings.EqualFold(s.SessionID, f.SessionID) {
		return false
	}
	return true
}

func matchesEventFilter(e Event, f Filter) bool {
	if f.OnlyFailed && !e.Failed {
		return false
	}
	if f.Actor != "" && !strings.EqualFold(ActorKey(e.User, e.Project, e.Client), f.Actor) {
		return false
	}
	if f.User != "" && !strings.EqualFold(e.User, f.User) {
		return false
	}
	if f.Project != "" && !strings.EqualFold(e.Project, f.Project) {
		return false
	}
	if f.Business != "" && !strings.EqualFold(e.Business, f.Business) {
		return false
	}
	if f.Client != "" && !strings.EqualFold(e.Client, f.Client) {
		return false
	}
	if f.Feature != "" && !strings.EqualFold(first(e.Feature, "untagged"), f.Feature) {
		return false
	}
	if f.Provider != "" && !strings.EqualFold(e.Provider, f.Provider) {
		return false
	}
	if f.Model != "" && !strings.EqualFold(e.Model, f.Model) {
		return false
	}
	if f.Account != "" && !strings.EqualFold(first(e.Account, "unknown"), f.Account) {
		return false
	}
	if f.UserAgent != "" && !strings.EqualFold(first(e.UserAgent, "unknown"), f.UserAgent) {
		return false
	}
	if f.SessionID != "" && !strings.EqualFold(e.SessionID, f.SessionID) {
		return false
	}
	if f.StatusCode != "" && !strings.EqualFold(statusBucketLabel(e.StatusCode, e.Failed), f.StatusCode) {
		return false
	}
	return true
}

func isOvernightHour(hourUnix int64) bool {
	h := time.Unix(hourUnix, 0).In(time.Local).Hour()
	return h >= 22 || h < 6
}

func clientFingerprint(key string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(key)))
	return hex.EncodeToString(sum[:])
}

func clientDisplay(fingerprint string, label config.UsageAttributionLabel) string {
	if label.User != "" || label.Project != "" || label.Business != "" || label.Computer != "" {
		parts := make([]string, 0, 3)
		for _, p := range []string{label.User, label.Project, label.Business, label.Computer} {
			if p = strings.TrimSpace(p); p != "" {
				parts = append(parts, p)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "/")
		}
	}
	if len(fingerprint) >= 12 {
		return "key-" + fingerprint[:12]
	}
	return "unattributed"
}

func looksLikeSecret(value, clientAPIKey string) bool {
	v := strings.TrimSpace(value)
	if v == "" {
		return false
	}
	if clientAPIKey != "" && v == strings.TrimSpace(clientAPIKey) {
		return true
	}
	lower := strings.ToLower(v)
	for _, prefix := range []string{"sk-", "aiza", "gsk_", "xai-", "gho_", "ghp_", "bearer ", "ya29."} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	// Long opaque single-token string without '@' or spaces is likely a key or hash.
	if len(v) >= 24 && !strings.ContainsAny(v, "@ /") {
		return true
	}
	return false
}

// sanitizeAccount extracts a non-secret account identifier (typically OAuth email
// or project label) from upstream usage record fields.
func sanitizeAccount(source, authID, authIndex, clientAPIKey string) string {
	src := strings.TrimSpace(source)
	if src != "" && !looksLikeSecret(src, clientAPIKey) {
		if email := emailPattern.FindString(src); email != "" {
			return strings.ToLower(email)
		}
		return src
	}
	aid := strings.TrimSpace(authID)
	if aid != "" {
		base := filepath.Base(aid)
		cleaned := authSuffixPat.ReplaceAllString(base, "")
		cleaned = authPrefixPat.ReplaceAllString(cleaned, "")
		if email := emailPattern.FindString(cleaned); email != "" {
			return strings.ToLower(email)
		}
		stem := strings.TrimSuffix(base, ".json")
		if stem != "" && !looksLikeSecret(stem, clientAPIKey) {
			return stem
		}
	}
	if idx := strings.TrimSpace(authIndex); idx != "" {
		if len(idx) > 8 {
			idx = idx[:8]
		}
		return "auth-" + idx
	}
	return "unknown"
}

// normalizeUserAgent collapses verbose User-Agent headers into compact,
// low-cardinality client identifiers (e.g., "claude-cli/2.1", "codex_cli_rs/0.180").
func normalizeUserAgent(ua string) string {
	ua = strings.TrimSpace(ua)
	if ua == "" {
		return "unknown"
	}
	if idx := strings.IndexByte(ua, '('); idx > 0 {
		ua = strings.TrimSpace(ua[:idx])
	}
	fields := strings.Fields(ua)
	if len(fields) == 0 {
		return "unknown"
	}
	firstTok := fields[0]
	if m := uaVersionPart.FindStringSubmatch(firstTok); len(m) >= 2 {
		if len(m) >= 3 && m[2] != "" {
			out := m[1] + "/" + m[2]
			if len(out) > 64 {
				return out[:64]
			}
			return out
		}
		if len(m[1]) > 64 {
			return m[1][:64]
		}
		return m[1]
	}
	if len(firstTok) > 64 {
		return firstTok[:64]
	}
	return firstTok
}

func first(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
