// Package geminibilling reports month-to-date Google-billed spend for the Gemini
// API projects behind the proxy, read from the Cloud Billing export to BigQuery.
package geminibilling

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// DefaultRefreshInterval is how long a reading is reused when the config sets none.
const DefaultRefreshInterval = 30 * time.Minute

// Google bills in Pacific time: invoice.month in the export is the Pacific month.
var billingLocation = mustLoadLocation("America/Los_Angeles")

// project.dataset.table; the table can't be a query parameter, so it is validated.
var exportTablePattern = regexp.MustCompile(`^[a-z][a-z0-9:.\-]{4,61}[a-z0-9]\.[A-Za-z0-9_]+\.[A-Za-z0-9_\-]+$`)

// Row is one project's month-to-date totals from the billing export.
type Row struct {
	Cost        float64
	Credits     float64
	Currency    string
	DataThrough time.Time
}

// Querier reads month-to-date totals per project from one export table.
type Querier interface {
	MonthToDate(ctx context.Context, jobProject, exportTable, month string, projectIDs []string) (map[string]Row, error)
}

// ProjectSpend is what the usage page shows for one project.
type ProjectSpend struct {
	ProjectID string `json:"project_id"`
	Label     string `json:"label,omitempty"`
	// Spent is Google's cost before credits, the figure the monthly cap is set against.
	Spent float64 `json:"spent"`
	// Credits is the credit applied this month (a positive amount).
	Credits  float64  `json:"credits"`
	Cap      float64  `json:"cap"`
	Left     *float64 `json:"left,omitempty"`
	Currency string   `json:"currency,omitempty"`
	// DataThrough is the newest export time Google has loaded for the project.
	DataThrough *time.Time `json:"data_through,omitempty"`
	// Stale is set when the last refresh failed and older figures are shown.
	Stale bool   `json:"stale,omitempty"`
	Error string `json:"error,omitempty"`
}

// Snapshot is the endpoint response.
type Snapshot struct {
	Enabled   bool           `json:"enabled"`
	Month     string         `json:"month,omitempty"`
	CheckedAt *time.Time     `json:"checked_at,omitempty"`
	Projects  []ProjectSpend `json:"projects"`
}

// Service caches readings so page loads don't each run a BigQuery job.
type Service struct {
	mu        sync.Mutex
	newClient func(ctx context.Context, credentialsFile string) (Querier, error)
	now       func() time.Time

	cfg       config.GeminiBillingConfig
	client    Querier
	snapshot  *Snapshot
	fetchedAt time.Time
}

// NewService returns a service that queries BigQuery.
func NewService() *Service {
	return &Service{newClient: newBigQueryClient, now: time.Now}
}

// Snapshot returns cached figures, refreshing them when older than the refresh interval.
func (s *Service) Snapshot(ctx context.Context, cfg config.GeminiBillingConfig) Snapshot {
	if !cfg.Enabled || len(cfg.Projects) == 0 {
		return Snapshot{Enabled: false, Projects: []ProjectSpend{}}
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if !reflect.DeepEqual(s.cfg, cfg) {
		s.cfg = cfg
		s.client = nil
		s.snapshot = nil
	}
	now := s.now()
	month := InvoiceMonth(now)
	if s.snapshot != nil && s.snapshot.Month == month && now.Sub(s.fetchedAt) < refreshInterval(cfg) {
		return copySnapshot(s.snapshot)
	}

	next := s.refresh(ctx, cfg, month, now)
	s.snapshot = &next
	s.fetchedAt = now
	return copySnapshot(s.snapshot)
}

func (s *Service) refresh(ctx context.Context, cfg config.GeminiBillingConfig, month string, now time.Time) Snapshot {
	checkedAt := now
	out := Snapshot{Enabled: true, Month: month, CheckedAt: &checkedAt, Projects: make([]ProjectSpend, 0, len(cfg.Projects))}

	if s.client == nil {
		client, errClient := s.newClient(ctx, strings.TrimSpace(cfg.CredentialsFile))
		if errClient != nil {
			return s.failAll(out, cfg, fmt.Sprintf("billing credentials: %v", errClient))
		}
		s.client = client
	}

	type group struct {
		jobProject, table string
		ids               []string
	}
	groups := map[string]*group{}
	order := []string{}
	configErrors := map[string]string{}
	for _, p := range cfg.Projects {
		id := strings.TrimSpace(p.ProjectID)
		table := strings.Trim(strings.TrimSpace(p.ExportTable), "`")
		if !exportTablePattern.MatchString(table) {
			configErrors[id] = "export-table must be project.dataset.table"
			continue
		}
		jobProject := strings.TrimSpace(p.JobProject)
		if jobProject == "" {
			jobProject = strings.SplitN(table, ".", 2)[0]
		}
		key := jobProject + "|" + table
		if groups[key] == nil {
			groups[key] = &group{jobProject: jobProject, table: table}
			order = append(order, key)
		}
		groups[key].ids = append(groups[key].ids, id)
	}

	rows := map[string]Row{}
	queryErrors := map[string]string{}
	for _, key := range order {
		g := groups[key]
		result, errQuery := s.client.MonthToDate(ctx, g.jobProject, g.table, month, g.ids)
		if errQuery != nil {
			for _, id := range g.ids {
				queryErrors[id] = errQuery.Error()
			}
			continue
		}
		for id, row := range result {
			rows[id] = row
		}
	}

	for _, p := range cfg.Projects {
		id := strings.TrimSpace(p.ProjectID)
		item := ProjectSpend{ProjectID: id, Label: p.Label, Cap: p.CapUSD}
		if msg, bad := configErrors[id]; bad {
			item.Error = msg
		} else if msg, failed := queryErrors[id]; failed {
			item = s.previousOrError(item, month, msg)
		} else {
			// No rows yet this month means nothing billed so far.
			row := rows[id]
			item.Spent = round2(row.Cost)
			item.Credits = round2(math.Abs(row.Credits))
			item.Currency = row.Currency
			if !row.DataThrough.IsZero() {
				through := row.DataThrough
				item.DataThrough = &through
			}
		}
		if item.Error == "" || item.Stale {
			item.Left = leftOf(item.Cap, item.Spent)
		}
		out.Projects = append(out.Projects, item)
	}
	return out
}

func (s *Service) failAll(out Snapshot, cfg config.GeminiBillingConfig, msg string) Snapshot {
	for _, p := range cfg.Projects {
		item := ProjectSpend{ProjectID: strings.TrimSpace(p.ProjectID), Label: p.Label, Cap: p.CapUSD}
		item = s.previousOrError(item, out.Month, msg)
		if item.Stale {
			item.Left = leftOf(item.Cap, item.Spent)
		}
		out.Projects = append(out.Projects, item)
	}
	return out
}

// previousOrError keeps the last good figures for this month and marks them stale.
func (s *Service) previousOrError(item ProjectSpend, month, msg string) ProjectSpend {
	item.Error = msg
	if s.snapshot == nil || s.snapshot.Month != month {
		return item
	}
	for _, prev := range s.snapshot.Projects {
		if prev.ProjectID == item.ProjectID && (prev.Error == "" || prev.Stale) {
			item.Spent, item.Credits, item.Currency, item.DataThrough = prev.Spent, prev.Credits, prev.Currency, prev.DataThrough
			item.Stale = true
		}
	}
	return item
}

// InvoiceMonth is the billing month (YYYYMM, Pacific) that contains t.
func InvoiceMonth(t time.Time) string {
	return t.In(billingLocation).Format("200601")
}

func refreshInterval(cfg config.GeminiBillingConfig) time.Duration {
	if d, err := time.ParseDuration(strings.TrimSpace(cfg.RefreshInterval)); err == nil && d >= time.Minute {
		return d
	}
	return DefaultRefreshInterval
}

func leftOf(capUSD, spent float64) *float64 {
	if capUSD <= 0 {
		return nil
	}
	left := round2(math.Max(capUSD-spent, 0))
	return &left
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func copySnapshot(in *Snapshot) Snapshot {
	out := *in
	out.Projects = append([]ProjectSpend(nil), in.Projects...)
	return out
}

func mustLoadLocation(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		// Fall back to a fixed Pacific standard offset if tzdata is missing.
		return time.FixedZone("PST", -8*60*60)
	}
	return loc
}
