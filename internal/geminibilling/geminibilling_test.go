package geminibilling

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

type fakeQuerier struct {
	calls int
	rows  map[string]map[string]Row // by export table
	err   error
	month string
}

func (f *fakeQuerier) MonthToDate(_ context.Context, _ string, table, month string, _ []string) (map[string]Row, error) {
	f.calls++
	f.month = month
	if f.err != nil {
		return nil, f.err
	}
	return f.rows[table], nil
}

func testConfig() config.GeminiBillingConfig {
	return config.GeminiBillingConfig{
		Enabled: true,
		Projects: []config.GeminiBillingProject{
			{ProjectID: "proj-164", Label: "164 Investments", CapUSD: 95, ExportTable: "billing-164.billing_export.gcp_billing_export_v1_A"},
			{ProjectID: "staykit-images-trevor", Label: "Trevor", CapUSD: 95, ExportTable: "billing-trevor.billing_export.gcp_billing_export_v1_B"},
		},
	}
}

func newTestService(q *fakeQuerier, now *time.Time) *Service {
	return &Service{
		newClient: func(context.Context, string) (Querier, error) { return q, nil },
		now:       func() time.Time { return *now },
	}
}

func TestSnapshotComputesSpentLeftAndDataThroughPerProject(t *testing.T) {
	through := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)
	q := &fakeQuerier{rows: map[string]map[string]Row{
		"billing-164.billing_export.gcp_billing_export_v1_A":    {"proj-164": {Cost: 95.4, Credits: -95.4, Currency: "USD", DataThrough: through}},
		"billing-trevor.billing_export.gcp_billing_export_v1_B": {"staykit-images-trevor": {Cost: 12.345, Credits: -12.345, Currency: "USD", DataThrough: through}},
	}}
	now := time.Date(2026, 12, 22, 23, 50, 0, 0, time.UTC)
	got := newTestService(q, &now).Snapshot(context.Background(), testConfig())

	if !got.Enabled || got.Month != "202612" || len(got.Projects) != 2 {
		t.Fatalf("unexpected snapshot: %+v", got)
	}
	capped, trevor := got.Projects[0], got.Projects[1]
	if capped.Spent != 95.4 || capped.Left == nil || *capped.Left != 0 {
		t.Fatalf("over-cap project should show 0 left: %+v", capped)
	}
	if trevor.Spent != 12.35 || trevor.Credits != 12.35 || trevor.Left == nil || *trevor.Left != 82.65 {
		t.Fatalf("unexpected figures: %+v left=%v", trevor, trevor.Left)
	}
	if trevor.DataThrough == nil || !trevor.DataThrough.Equal(through) || trevor.Error != "" {
		t.Fatalf("unexpected data_through/error: %+v", trevor)
	}
}

func TestSnapshotUsesPacificInvoiceMonth(t *testing.T) {
	// 2027-01-01 03:00 UTC is still December 31 in Pacific time.
	now := time.Date(2027, 1, 1, 3, 0, 0, 0, time.UTC)
	q := &fakeQuerier{}
	newTestService(q, &now).Snapshot(context.Background(), testConfig())
	if q.month != "202612" {
		t.Fatalf("expected Pacific December, got %s", q.month)
	}
}

func TestSnapshotCachesUntilRefreshIntervalOrMonthChange(t *testing.T) {
	q := &fakeQuerier{}
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	s := newTestService(q, &now)
	cfg := testConfig()

	s.Snapshot(context.Background(), cfg)
	now = now.Add(10 * time.Minute)
	s.Snapshot(context.Background(), cfg)
	if q.calls != 2 { // one query per export table
		t.Fatalf("expected cached second read, got %d queries", q.calls)
	}
	now = now.Add(DefaultRefreshInterval)
	s.Snapshot(context.Background(), cfg)
	if q.calls != 4 {
		t.Fatalf("expected refresh after interval, got %d queries", q.calls)
	}
}

func TestSnapshotNoRowsMeansNothingBilledYet(t *testing.T) {
	q := &fakeQuerier{rows: map[string]map[string]Row{}}
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	got := newTestService(q, &now).Snapshot(context.Background(), testConfig())
	p := got.Projects[1]
	if p.Spent != 0 || p.Left == nil || *p.Left != 95 || p.Error != "" {
		t.Fatalf("unexpected empty-month figures: %+v", p)
	}
}

func TestSnapshotKeepsLastGoodFiguresAsStaleWhenRefreshFails(t *testing.T) {
	q := &fakeQuerier{rows: map[string]map[string]Row{
		"billing-trevor.billing_export.gcp_billing_export_v1_B": {"staykit-images-trevor": {Cost: 40, Currency: "USD"}},
	}}
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	s := newTestService(q, &now)
	s.Snapshot(context.Background(), testConfig())

	q.err = errors.New("bigquery HTTP 403: Access Denied")
	now = now.Add(time.Hour)
	got := s.Snapshot(context.Background(), testConfig())
	p := got.Projects[1]
	if !p.Stale || p.Spent != 40 || p.Left == nil || *p.Left != 55 || !strings.Contains(p.Error, "403") {
		t.Fatalf("expected stale last-good figures with error, got %+v", p)
	}
}

func TestSnapshotRejectsUnsafeExportTable(t *testing.T) {
	q := &fakeQuerier{}
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	cfg := testConfig()
	cfg.Projects[0].ExportTable = "billing.ds.tbl` WHERE 1=1; --"
	got := newTestService(q, &now).Snapshot(context.Background(), cfg)
	if got.Projects[0].Error == "" || got.Projects[0].Left != nil {
		t.Fatalf("expected config error, got %+v", got.Projects[0])
	}
	if q.calls != 1 {
		t.Fatalf("only the valid table should be queried, got %d", q.calls)
	}
}

func TestSnapshotDisabled(t *testing.T) {
	got := NewService().Snapshot(context.Background(), config.GeminiBillingConfig{})
	if got.Enabled || got.Projects == nil || len(got.Projects) != 0 {
		t.Fatalf("unexpected disabled snapshot: %+v", got)
	}
}

func TestBigQueryClientSendsParameterizedQueryAndParsesRows(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(`{"jobComplete":true,"rows":[{"f":[{"v":"staykit-images-trevor"},{"v":"12.3456"},{"v":"-12.3456"},{"v":"USD"},{"v":"1798000000000000"}]}]}`))
	}))
	defer srv.Close()

	c := &bigQueryClient{http: srv.Client(), baseURL: srv.URL}
	rows, err := c.MonthToDate(context.Background(), "billing-trevor", "billing-trevor.ds.tbl", "202612", []string{"staykit-images-trevor"})
	if err != nil {
		t.Fatalf("MonthToDate: %v", err)
	}
	if gotPath != "/projects/billing-trevor/queries" {
		t.Fatalf("unexpected path %s", gotPath)
	}
	query, _ := gotBody["query"].(string)
	if !strings.Contains(query, "FROM `billing-trevor.ds.tbl`") || !strings.Contains(query, "invoice.month = @month") {
		t.Fatalf("unexpected query: %s", query)
	}
	if gotBody["parameterMode"] != "NAMED" || gotBody["useLegacySql"] != false {
		t.Fatalf("query must use named standard-SQL parameters: %v", gotBody)
	}
	row := rows["staykit-images-trevor"]
	if row.Cost != 12.3456 || row.Credits != -12.3456 || row.Currency != "USD" || row.DataThrough.UnixMicro() != 1798000000000000 {
		t.Fatalf("unexpected row: %+v", row)
	}
}

func TestBigQueryClientReportsGoogleError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Access Denied: Table billing:ds.tbl"}}`))
	}))
	defer srv.Close()

	c := &bigQueryClient{http: srv.Client(), baseURL: srv.URL}
	_, err := c.MonthToDate(context.Background(), "billing", "billing.ds.tbl", "202612", []string{"p"})
	if err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "Access Denied") {
		t.Fatalf("expected Google's error message, got %v", err)
	}
}

func TestServiceAccountConfigRejectsOtherCredentialTypes(t *testing.T) {
	external := []byte(`{"type":"external_account","credential_source":{"url":"http://169.254.169.254/x"}}`)
	if _, err := serviceAccountConfig(external); err == nil {
		t.Fatal("external_account credentials must be rejected")
	}
	redirected := []byte(`{"type":"service_account","client_email":"a@b.iam.gserviceaccount.com","private_key":"x","token_uri":"https://evil.example/token"}`)
	if _, err := serviceAccountConfig(redirected); err == nil || !strings.Contains(err.Error(), "token_uri") {
		t.Fatalf("a non-Google token_uri must be rejected, got %v", err)
	}
}
