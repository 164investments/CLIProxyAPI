package geminibilling

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const bigQueryReadScope = "https://www.googleapis.com/auth/bigquery.readonly"

// Credits in the standard export are negative amounts nested per row.
const monthToDateSQL = "SELECT project.id AS project_id, " +
	"SUM(cost) AS cost, " +
	"SUM(IFNULL((SELECT SUM(c.amount) FROM UNNEST(credits) AS c), 0)) AS credits, " +
	"ANY_VALUE(currency) AS currency, " +
	"UNIX_MICROS(MAX(export_time)) AS data_through " +
	"FROM `%s` " +
	"WHERE invoice.month = @month AND project.id IN UNNEST(@project_ids) " +
	"GROUP BY project_id"

type bigQueryClient struct {
	http    *http.Client
	baseURL string
}

func newBigQueryClient(_ context.Context, credentialsFile string) (Querier, error) {
	var creds *google.Credentials
	if credentialsFile != "" {
		data, errRead := os.ReadFile(credentialsFile)
		if errRead != nil {
			return nil, fmt.Errorf("read credentials file: %w", errRead)
		}
		parsed, errParse := google.CredentialsFromJSON(context.Background(), data, bigQueryReadScope)
		if errParse != nil {
			return nil, fmt.Errorf("parse credentials file: %w", errParse)
		}
		creds = parsed
	} else {
		found, errFind := google.FindDefaultCredentials(context.Background(), bigQueryReadScope)
		if errFind != nil {
			return nil, fmt.Errorf("no credentials-file and no default credentials: %w", errFind)
		}
		creds = found
	}
	client := oauth2.NewClient(context.Background(), creds.TokenSource)
	return &bigQueryClient{http: client, baseURL: "https://bigquery.googleapis.com/bigquery/v2"}, nil
}

type queryParameter struct {
	Name           string         `json:"name"`
	ParameterType  map[string]any `json:"parameterType"`
	ParameterValue map[string]any `json:"parameterValue"`
}

type queryResponse struct {
	JobComplete bool `json:"jobComplete"`
	Rows        []struct {
		F []struct {
			V *string `json:"v"`
		} `json:"f"`
	} `json:"rows"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (c *bigQueryClient) MonthToDate(ctx context.Context, jobProject, exportTable, month string, projectIDs []string) (map[string]Row, error) {
	ids := make([]map[string]any, 0, len(projectIDs))
	for _, id := range projectIDs {
		ids = append(ids, map[string]any{"value": id})
	}
	body, errMarshal := json.Marshal(map[string]any{
		"query":         fmt.Sprintf(monthToDateSQL, exportTable),
		"useLegacySql":  false,
		"parameterMode": "NAMED",
		"timeoutMs":     30000,
		"queryParameters": []queryParameter{
			{Name: "month", ParameterType: map[string]any{"type": "STRING"}, ParameterValue: map[string]any{"value": month}},
			{
				Name:           "project_ids",
				ParameterType:  map[string]any{"type": "ARRAY", "arrayType": map[string]any{"type": "STRING"}},
				ParameterValue: map[string]any{"arrayValues": ids},
			},
		},
	})
	if errMarshal != nil {
		return nil, fmt.Errorf("encode query: %w", errMarshal)
	}

	endpoint := c.baseURL + "/projects/" + url.PathEscape(jobProject) + "/queries"
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if errReq != nil {
		return nil, fmt.Errorf("build query request: %w", errReq)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, errDo := c.http.Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("bigquery query: %w", errDo)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, errRead := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if errRead != nil {
		return nil, fmt.Errorf("read bigquery response: %w", errRead)
	}

	var parsed queryResponse
	if errJSON := json.Unmarshal(raw, &parsed); errJSON != nil {
		return nil, fmt.Errorf("bigquery returned HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		if parsed.Error != nil && parsed.Error.Message != "" {
			return nil, fmt.Errorf("bigquery HTTP %d: %s", resp.StatusCode, parsed.Error.Message)
		}
		return nil, fmt.Errorf("bigquery returned HTTP %d", resp.StatusCode)
	}
	if !parsed.JobComplete {
		return nil, fmt.Errorf("bigquery query did not finish in time")
	}
	return parseRows(parsed)
}

func parseRows(parsed queryResponse) (map[string]Row, error) {
	out := make(map[string]Row, len(parsed.Rows))
	for _, r := range parsed.Rows {
		if len(r.F) < 5 || r.F[0].V == nil {
			continue
		}
		cost, errCost := parseFloat(r.F[1].V)
		if errCost != nil {
			return nil, fmt.Errorf("parse cost: %w", errCost)
		}
		credits, errCredits := parseFloat(r.F[2].V)
		if errCredits != nil {
			return nil, fmt.Errorf("parse credits: %w", errCredits)
		}
		row := Row{Cost: cost, Credits: credits}
		if r.F[3].V != nil {
			row.Currency = *r.F[3].V
		}
		if r.F[4].V != nil {
			micros, errTime := strconv.ParseInt(*r.F[4].V, 10, 64)
			if errTime != nil {
				return nil, fmt.Errorf("parse export time: %w", errTime)
			}
			row.DataThrough = time.UnixMicro(micros).UTC()
		}
		out[*r.F[0].V] = row
	}
	return out, nil
}

func parseFloat(v *string) (float64, error) {
	if v == nil {
		return 0, nil
	}
	return strconv.ParseFloat(*v, 64)
}
