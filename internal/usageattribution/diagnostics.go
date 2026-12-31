package usageattribution

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

func (a *Aggregator) Timeseries(
	filter Filter,
	since, until time.Time,
	bucket string,
	splitBy GroupBy,
	topN int,
) TimeseriesSnapshot {
	now := time.Now()
	if since.IsZero() {
		since = now.Add(-7 * 24 * time.Hour)
	}
	if until.IsZero() {
		until = now
	}
	bucket = strings.ToLower(strings.TrimSpace(bucket))
	if bucket != "hour" && bucket != "day" {
		if until.Sub(since) <= 48*time.Hour {
			bucket = "hour"
		} else {
			bucket = "day"
		}
	}
	if topN <= 0 || topN > 20 {
		topN = 5
	}

	sinceHourUnix := since.Truncate(time.Hour).Unix()
	untilHourUnix := until.Truncate(time.Hour).Unix()

	bucketTimestamp := func(hourUnix int64) time.Time {
		t := time.Unix(hourUnix, 0).In(time.Local)
		if bucket == "day" {
			return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
		}
		return t.Truncate(time.Hour)
	}

	totalsByTs := make(map[int64]*TimeseriesPoint)
	splitTotals := make(map[string]*Row)
	splitByTs := make(map[string]map[int64]*TimeseriesPoint)
	hasSplit := splitBy != ""

	a.mu.RLock()
	for k, b := range a.hourly {
		if k.hourUnix < sinceHourUnix || k.hourUnix > untilHourUnix {
			continue
		}
		if !matchesFilter(k, b, filter) {
			continue
		}
		ts := bucketTimestamp(k.hourUnix)
		tsKey := ts.Unix()

		pt, ok := totalsByTs[tsKey]
		if !ok {
			pt = &TimeseriesPoint{Timestamp: ts}
			totalsByTs[tsKey] = pt
		}
		addBucketToPoint(pt, b)

		if hasSplit {
			sKey := bucketGroupValue(k, splitBy)
			sr, ok := splitTotals[sKey]
			if !ok {
				sr = &Row{Key: sKey}
				splitTotals[sKey] = sr
			}
			accumulateRow(sr, b, isOvernightHour(k.hourUnix))

			ptsMap, ok := splitByTs[sKey]
			if !ok {
				ptsMap = make(map[int64]*TimeseriesPoint)
				splitByTs[sKey] = ptsMap
			}
			spt, ok := ptsMap[tsKey]
			if !ok {
				spt = &TimeseriesPoint{Timestamp: ts}
				ptsMap[tsKey] = spt
			}
			addBucketToPoint(spt, b)
		}
	}
	a.mu.RUnlock()

	points := sortedPoints(totalsByTs)

	var series []TimeseriesSeries
	if hasSplit && len(splitTotals) > 0 {
		ranked := make([]Row, 0, len(splitTotals))
		for _, r := range splitTotals {
			r.finalize()
			ranked = append(ranked, *r)
		}
		sortRows(ranked, SortByEstimatedUSD)
		if len(ranked) > topN {
			ranked = ranked[:topN]
		}
		series = make([]TimeseriesSeries, 0, len(ranked))
		for _, r := range ranked {
			series = append(series, TimeseriesSeries{
				Key:    r.Key,
				Total:  r,
				Points: sortedPoints(splitByTs[r.Key]),
			})
		}
	}

	return TimeseriesSnapshot{
		Bucket:      bucket,
		SplitBy:     splitBy,
		Since:       since,
		Until:       until,
		GeneratedAt: now,
		Filters:     filter,
		Points:      points,
		Series:      series,
	}
}

func addBucketToPoint(pt *TimeseriesPoint, b *hourlyBucket) {
	pt.Requests += b.requests
	pt.Failed += b.failed
	pt.TotalTokens += b.totalTokens
	pt.InputTokens += b.inputTokens
	pt.OutputTokens += b.outputTokens
	pt.CacheReadTokens += b.cacheReadTokens
	pt.CacheCreationTokens += b.cacheCreationTokens
	pt.EstimatedUSD += b.estimatedUSD
	pt.RequestsOver200K += b.requestsOver200K
}

func sortedPoints(m map[int64]*TimeseriesPoint) []TimeseriesPoint {
	out := make([]TimeseriesPoint, 0, len(m))
	for _, pt := range m {
		pt.EstimatedUSD = round2(pt.EstimatedUSD)
		out = append(out, *pt)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Timestamp.Before(out[j].Timestamp) })
	return out
}

func (a *Aggregator) Diagnostics(filter Filter, since, until time.Time) DiagnosticsSnapshot {
	now := time.Now()
	if since.IsZero() {
		since = now.Add(-7 * 24 * time.Hour)
	}
	if until.IsZero() {
		until = now
	}
	sinceHourUnix := since.Truncate(time.Hour).Unix()
	untilHourUnix := until.Truncate(time.Hour).Unix()
	spike24hUnix := until.Add(-24 * time.Hour).Truncate(time.Hour).Unix()

	type matrixKey struct {
		actor, provider, model string
	}
	type spikeTrack struct {
		recentUSD float64
		priorUSD  float64
		recentReq int64
		priorReq  int64
	}

	var total Row
	var claudeUSD, opusUSD float64
	var unlabeledUSD float64

	byProvider := make(map[string]*Row)
	byActor := make(map[string]*Row)
	actorInteractive := make(map[string]bool)
	byMatrix := make(map[matrixKey]*Row)
	bySpike := make(map[string]*spikeTrack)
	unlabeled := make(map[string]*UnlabeledKeyInfo)
	unlabeledModels := make(map[string]map[string]struct{})
	modelsSet := make(map[string]struct{})

	a.mu.RLock()
	for k, b := range a.hourly {
		if k.hourUnix < sinceHourUnix || k.hourUnix > untilHourUnix {
			continue
		}
		if !matchesFilter(k, b, filter) {
			continue
		}
		overnight := isOvernightHour(k.hourUnix)
		actor := ActorKey(k.user, k.project, k.client)
		modelsSet[k.model] = struct{}{}

		accumulateRow(&total, b, overnight)

		pr, ok := byProvider[k.provider]
		if !ok {
			pr = &Row{Key: k.provider}
			byProvider[k.provider] = pr
		}
		accumulateRow(pr, b, overnight)

		ar, ok := byActor[actor]
		if !ok {
			ar = &Row{Key: actor}
			byActor[actor] = ar
		}
		accumulateRow(ar, b, overnight)
		if k.user != "" && k.user != "unattributed" {
			actorInteractive[actor] = true
		}

		mk := matrixKey{actor: actor, provider: k.provider, model: k.model}
		mr, ok := byMatrix[mk]
		if !ok {
			mr = &Row{Key: actor + "|" + k.model}
			byMatrix[mk] = mr
		}
		accumulateRow(mr, b, overnight)

		if strings.EqualFold(k.provider, "claude") {
			claudeUSD += b.estimatedUSD
			if isOpusModel(k.model) {
				opusUSD += b.estimatedUSD
			}
		}

		if strings.HasPrefix(k.client, "key-") {
			unlabeledUSD += b.estimatedUSD
			uinfo, ok := unlabeled[k.client]
			if !ok {
				uinfo = &UnlabeledKeyInfo{Client: k.client}
				unlabeled[k.client] = uinfo
				unlabeledModels[k.client] = make(map[string]struct{})
			}
			uinfo.Requests += b.requests
			uinfo.TotalTokens += b.totalTokens
			uinfo.OutputTokens += b.outputTokens
			uinfo.EstimatedUSD += b.estimatedUSD
			if b.lastSeen.After(uinfo.LastSeen) {
				uinfo.LastSeen = b.lastSeen
			}
			unlabeledModels[k.client][k.model] = struct{}{}
		}

		st, ok := bySpike[actor]
		if !ok {
			st = &spikeTrack{}
			bySpike[actor] = st
		}
		if k.hourUnix >= spike24hUnix {
			st.recentUSD += b.estimatedUSD
			st.recentReq += b.requests
		} else {
			st.priorUSD += b.estimatedUSD
			st.priorReq += b.requests
		}
	}

	// Collect matching sessions & count subagent children.
	childCounts := make(map[string]int)
	sessions := make([]SessionSummary, 0, 32)
	for _, st := range a.sessions {
		s := st.summary
		if s.LastSeen.Before(since) || s.FirstSeen.After(until) {
			continue
		}
		if !matchesSessionFilter(s, filter) {
			continue
		}
		if s.ParentSessionID != "" {
			childCounts[s.ParentSessionID]++
		}
		s.EstimatedUSD = round2(s.EstimatedUSD)
		sessions = append(sessions, s)
	}
	a.mu.RUnlock()

	for i := range sessions {
		sessions[i].ChildSessions = childCounts[sessions[i].SessionID]
	}
	sort.Slice(sessions, func(i, j int) bool {
		if sessions[i].EstimatedUSD != sessions[j].EstimatedUSD {
			return sessions[i].EstimatedUSD > sessions[j].EstimatedUSD
		}
		return sessions[i].TotalTokens > sessions[j].TotalTokens
	})
	trackedSessions := len(sessions)
	if len(sessions) > 15 {
		sessions = sessions[:15]
	}

	total.finalize()

	// Build provider rows.
	providers := make([]Row, 0, len(byProvider))
	for _, r := range byProvider {
		r.finalize()
		providers = append(providers, *r)
	}
	sortRows(providers, SortByEstimatedUSD)

	// Build top culprits matrix.
	culprits := make([]MatrixCell, 0, len(byMatrix))
	for mk, r := range byMatrix {
		r.finalize()
		shareUSD := 0.0
		if total.EstimatedUSD > 0 {
			shareUSD = round4(r.EstimatedUSD / total.EstimatedUSD)
		}
		shareOut := 0.0
		if total.OutputTokens > 0 {
			shareOut = round4(float64(r.OutputTokens) / float64(total.OutputTokens))
		}
		culprits = append(culprits, MatrixCell{
			Actor:               mk.actor,
			Provider:            mk.provider,
			Model:               mk.model,
			Requests:            r.Requests,
			Failed:              r.Failed,
			TotalTokens:         r.TotalTokens,
			InputTokens:         r.InputTokens,
			OutputTokens:        r.OutputTokens,
			CacheReadTokens:     r.CacheReadTokens,
			CacheCreationTokens: r.CacheCreationTokens,
			EstimatedUSD:        r.EstimatedUSD,
			ShareOfUSD:          shareUSD,
			ShareOfOutput:       shareOut,
			AvgTokensPerRequest: r.AvgTokensPerRequest,
			RequestsOver200K:    r.RequestsOver200K,
		})
	}
	sort.Slice(culprits, func(i, j int) bool {
		if culprits[i].EstimatedUSD != culprits[j].EstimatedUSD {
			return culprits[i].EstimatedUSD > culprits[j].EstimatedUSD
		}
		return culprits[i].OutputTokens > culprits[j].OutputTokens
	})

	// Build unlabeled key list.
	unlabeledList := make([]UnlabeledKeyInfo, 0, len(unlabeled))
	for client, info := range unlabeled {
		info.EstimatedUSD = round2(info.EstimatedUSD)
		ms := make([]string, 0, len(unlabeledModels[client]))
		for m := range unlabeledModels[client] {
			ms = append(ms, m)
		}
		sort.Strings(ms)
		info.Models = ms
		unlabeledList = append(unlabeledList, *info)
	}
	sort.Slice(unlabeledList, func(i, j int) bool {
		if unlabeledList[i].EstimatedUSD != unlabeledList[j].EstimatedUSD {
			return unlabeledList[i].EstimatedUSD > unlabeledList[j].EstimatedUSD
		}
		return unlabeledList[i].TotalTokens > unlabeledList[j].TotalTokens
	})

	// Build deterministic, actionable alerts.
	alerts := make([]DiagnosticAlert, 0, 12)

	// 1. High-volume Opus callers with small average context -> prime downgrade candidates.
	for _, c := range culprits {
		if isOpusModel(c.Model) && c.Requests >= 500 && c.AvgTokensPerRequest < 60000 {
			sev := "warning"
			if c.Requests >= 5000 || c.ShareOfOutput >= 0.15 {
				sev = "critical"
			}
			alerts = append(alerts, DiagnosticAlert{
				Severity:       sev,
				Category:       "opus_downgrade_candidate",
				Target:         c.Actor,
				Provider:       c.Provider,
				Model:          c.Model,
				Title:          fmt.Sprintf("%s sends %d short-context calls to %s", c.Actor, c.Requests, c.Model),
				Detail:         fmt.Sprintf("Avg %dk tokens/req, %.1f%% of total output tokens (~$%.0f API equiv).", c.AvgTokensPerRequest/1000, c.ShareOfOutput*100, c.EstimatedUSD),
				Recommendation: "Route routine or automated calls to Sonnet, Haiku, or Codex instead of Opus.",
				EstimatedUSD:   c.EstimatedUSD,
			})
		}
	}

	// 2. Context bloat (>200k tokens/request): prioritize automated projects over interactive human coding.
	for actor, r := range byActor {
		r.finalize()
		isInteractive := actorInteractive[actor] || actor == "trevor-host" || actor == "studio-shared-key"
		minRatio := 0.10
		if isInteractive {
			minRatio = 0.25
		}
		if r.Requests >= 200 && r.RequestsOver200K >= 100 {
			ratio := float64(r.RequestsOver200K) / float64(r.Requests)
			if ratio >= minRatio {
				sev := "warning"
				rec := "Cap automated thread context below 200k and enable earlier compaction or light-context heartbeats."
				if !isInteractive && r.RequestsOver200K >= 1000 {
					sev = "critical"
				} else if isInteractive {
					sev = "info"
					rec = "Interactive coding session exceeding 200k; lower priority than automated-task leaks."
				}
				alerts = append(alerts, DiagnosticAlert{
					Severity:       sev,
					Category:       "context_bloat",
					Target:         actor,
					Title:          fmt.Sprintf("%s exceeds 200k tokens on %.0f%% of calls", actor, ratio*100),
					Detail:         fmt.Sprintf("%d of %d requests were >200k tokens (avg %dk, ~$%.0f API equiv).", r.RequestsOver200K, r.Requests, r.AvgTokensPerRequest/1000, r.EstimatedUSD),
					Recommendation: rec,
					EstimatedUSD:   r.EstimatedUSD,
				})
			}
		}
	}

	// 3. 24h usage spike vs prior baseline daily average.
	windowDays := until.Sub(since).Hours() / 24.0
	if windowDays >= 2.5 {
		priorDays := windowDays - 1.0
		for actor, st := range bySpike {
			if st.recentUSD < 10.0 {
				continue
			}
			baseline := st.priorUSD / priorDays
			if baseline > 1.0 && st.recentUSD >= baseline*2.5 {
				mult := st.recentUSD / baseline
				alerts = append(alerts, DiagnosticAlert{
					Severity:       "warning",
					Category:       "usage_spike",
					Target:         actor,
					Title:          fmt.Sprintf("%s spiked %.1fx in the last 24h", actor, mult),
					Detail:         fmt.Sprintf("~$%.0f API equiv (%d reqs) in last 24h vs ~$%.0f/day prior average.", st.recentUSD, st.recentReq, baseline),
					Recommendation: "Inspect recent sessions or background jobs for loops or newly enabled automation.",
					EstimatedUSD:   round2(st.recentUSD),
				})
			}
		}
	}

	// 4. Unlabeled API keys.
	for _, u := range unlabeledList {
		if u.Requests < 50 && u.EstimatedUSD < 5.0 {
			continue
		}
		sev := "info"
		if u.EstimatedUSD >= 50.0 || u.Requests >= 500 {
			sev = "warning"
		}
		alerts = append(alerts, DiagnosticAlert{
			Severity:       sev,
			Category:       "unlabeled_key",
			Target:         u.Client,
			Title:          fmt.Sprintf("Unlabeled key %s has %d requests", u.Client, u.Requests),
			Detail:         fmt.Sprintf("~$%.0f API equiv across %s.", u.EstimatedUSD, strings.Join(u.Models, ", ")),
			Recommendation: "Add this key's SHA-256 fingerprint to observability.attribution.client-key-labels or issue per-app keys.",
			EstimatedUSD:   u.EstimatedUSD,
		})
	}

	// 5. High failure/retry rate.
	for actor, r := range byActor {
		if r.Failed >= 20 && r.Requests > 0 {
			rate := float64(r.Failed) / float64(r.Requests)
			if rate >= 0.05 {
				alerts = append(alerts, DiagnosticAlert{
					Severity:       "warning",
					Category:       "high_failure_rate",
					Target:         actor,
					Title:          fmt.Sprintf("%s has %.1f%% failed requests", actor, rate*100),
					Detail:         fmt.Sprintf("%d failed of %d requests.", r.Failed, r.Requests),
					Recommendation: "Check client retry loops, invalid model names, or exhausted provider pool.",
					EstimatedUSD:   r.EstimatedUSD,
				})
			}
		}
	}

	// 6. Low cache hit rate (only when true cache-split telemetry is present).
	for actor, r := range byActor {
		if r.HasCacheSplit && r.cacheSplitPrompt >= 1_000_000 && r.CacheHitRate < 0.50 {
			alerts = append(alerts, DiagnosticAlert{
				Severity:       "warning",
				Category:       "low_cache_hit_rate",
				Target:         actor,
				Title:          fmt.Sprintf("%s cache hit rate is %.0f%%", actor, r.CacheHitRate*100),
				Detail:         fmt.Sprintf("%dM cache reads vs %dM cache writes + %dM uncached input.", r.CacheReadTokens/1_000_000, r.CacheCreationTokens/1_000_000, r.InputTokens/1_000_000),
				Recommendation: "Stabilize system prompts/tool prefixes and keep session affinity intact to avoid repeated cache misses.",
				EstimatedUSD:   r.EstimatedUSD,
			})
		}
	}

	// 7. Pool-wide Opus concentration.
	opusShare := 0.0
	if claudeUSD > 0 {
		opusShare = round4(opusUSD / claudeUSD)
		if opusShare >= 0.85 && total.Requests >= 500 {
			alerts = append(alerts, DiagnosticAlert{
				Severity:       "info",
				Category:       "opus_concentration",
				Target:         "claude",
				Provider:       "claude",
				Title:          fmt.Sprintf("Opus accounts for %.1f%% of Claude usage", opusShare*100),
				Detail:         fmt.Sprintf("~$%.0f of ~$%.0f Claude API-equivalent spend is on Opus models.", opusUSD, claudeUSD),
				Recommendation: "Reserve Opus for complex reasoning; route background jobs and subagents to Sonnet/Haiku or Codex.",
				EstimatedUSD:   round2(opusUSD),
			})
		}
	}

	// 8. Deprecated / stale model pins still receiving live traffic.
	for _, c := range culprits {
		if c.Requests >= 20 && isStaleModel(c.Model) {
			sev := "warning"
			if c.Requests >= 500 || c.EstimatedUSD >= 100.0 {
				sev = "critical"
			}
			alerts = append(alerts, DiagnosticAlert{
				Severity:       sev,
				Category:       "stale_model",
				Target:         c.Actor,
				Provider:       c.Provider,
				Model:          c.Model,
				Title:          fmt.Sprintf("%s still calls deprecated %s (%d reqs)", c.Actor, c.Model, c.Requests),
				Detail:         fmt.Sprintf("~$%.0f API equiv on an older model generation.", c.EstimatedUSD),
				Recommendation: staleModelReplacement(c.Model),
				EstimatedUSD:   c.EstimatedUSD,
			})
		}
	}

	// Sort alerts by severity then estimated USD descending.
	sevRank := map[string]int{"critical": 0, "warning": 1, "info": 2}
	sort.Slice(alerts, func(i, j int) bool {
		if sevRank[alerts[i].Severity] != sevRank[alerts[j].Severity] {
			return sevRank[alerts[i].Severity] < sevRank[alerts[j].Severity]
		}
		return alerts[i].EstimatedUSD > alerts[j].EstimatedUSD
	})

	if len(culprits) > 25 {
		culprits = culprits[:25]
	}

	summary := DiagnosticsSummary{
		Requests:          total.Requests,
		Failed:            total.Failed,
		TotalTokens:       total.TotalTokens,
		InputTokens:       total.InputTokens,
		OutputTokens:      total.OutputTokens,
		CacheReadTokens:   total.CacheReadTokens,
		CacheCreation:     total.CacheCreationTokens,
		ReasoningTokens:   total.ReasoningTokens,
		EstimatedUSD:      total.EstimatedUSD,
		CacheHitRate:      total.CacheHitRate,
		HasCacheSplit:     total.HasCacheSplit,
		OpusShareOfClaude: opusShare,
		TrackedSessions:   trackedSessions,
		ActiveActors:      len(byActor),
		ActiveModels:      len(modelsSet),
	}
	if total.Requests > 0 {
		summary.FailureRate = round4(float64(total.Failed) / float64(total.Requests))
		summary.Over200KShare = round4(float64(total.RequestsOver200K) / float64(total.Requests))
		summary.OvernightShare = round4(float64(total.OvernightRequests) / float64(total.Requests))
	}
	if total.EstimatedUSD > 0 {
		summary.UnlabeledShare = round4(unlabeledUSD / total.EstimatedUSD)
	}

	return DiagnosticsSnapshot{
		Since:         since,
		Until:         until,
		GeneratedAt:   now,
		Filters:       filter,
		Summary:       summary,
		Alerts:        alerts,
		TopCulprits:   culprits,
		TopSessions:   sessions,
		UnlabeledKeys: unlabeledList,
		Providers:     providers,
	}
}

func isStaleModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	return m == "claude-opus-5-5" || m == "claude-sonnet-5-5" ||
		m == "claude-opus-5" || m == "claude-sonnet-5" ||
		strings.HasPrefix(m, "claude-opus-4") ||
		strings.HasPrefix(m, "claude-sonnet-4") ||
		strings.HasPrefix(m, "claude-haiku-4") ||
		strings.HasPrefix(m, "claude-3-")
}

func staleModelReplacement(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if strings.Contains(m, "opus") {
		return "Upgrade frontier tasks to claude-opus-5-6 or route routine work to claude-sonnet-5-6."
	}
	if strings.Contains(m, "sonnet") {
		return "Upgrade balanced tasks to claude-sonnet-5-6."
	}
	if strings.Contains(m, "haiku") {
		return "Upgrade fast tasks to claude-haiku-5-5."
	}
	return "Upgrade to the current benchmarked generation for this model family."
}
