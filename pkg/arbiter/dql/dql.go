package dql

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/errcode"
	"github.com/GuanceCloud/platypus/pkg/token"
)

const (
	OpenAPIPath = "/api/v1/df/query_data_v1"
	KodoPath    = "/v1/query"
)

var client = arbiterhttp.DQL

var (
	_ DQL = (*DQLCliKodo)(nil)
)

type DQL interface {
	Query(pos token.LnColPos, q, qTyp string, limit, offset, slimit int64, timeRange []any, alignTime, disableSampling bool, uuids ...string) (map[string]any, error)
	TimeRange() []int64
}

type DQLCliKodo struct {
	URL       string
	WSUUID    string
	Timerange []int64

	MetricTotal *ProgressMetric
}

func NewDQLKodo(url, uuid string, timeRange []int64) *DQLCliKodo {
	return &DQLCliKodo{
		URL:         url,
		WSUUID:      uuid,
		Timerange:   timeRange,
		MetricTotal: &ProgressMetric{},
	}
}

func (cli *DQLCliKodo) TimeRange() []int64 {
	if len(cli.Timerange) == 2 {
		return append([]int64{}, cli.Timerange...)
	}
	return nil
}

func (cli *DQLCliKodo) Query(pos token.LnColPos, q, qTyp string, limit, offset, slimit int64, timeRange []any, alignTime, disableSampling bool, uuids ...string) (map[string]any, error) {
	resp, err := cli.request(context.Background(), QueryRequest{
		Pos: pos, Query: q, QueryType: qTyp, Limit: limit, Offset: offset, SLimit: slimit,
		TimeRange: timeRange, AlignTime: alignTime, DisableSampling: disableSampling, WorkspaceUUIDs: uuids,
	})
	if err != nil {
		return nil, err
	}
	var curMetric ProgressMetric
	defer resp.Body.Close()

	result := map[string]any{}

	contentType := resp.Header.Get("Content-Type")
	if strings.Contains(contentType, "application/json") {
		body, err := arbiterhttp.ReadBody(resp.Body)
		if err != nil {
			return nil, err
		}
		qResp := &QueryResultKodo{}
		if err := json.Unmarshal(body, qResp); err != nil {
			return nil, err
		}
		if qResp.ErrorCode != nil {
			result["error_code"] = qResp.ErrorCode
		}
		if qResp.Message != nil {
			result["message"] = qResp.Message
		}

		result["series"] = cli.GetSeries(qResp, &curMetric)

		if total := cli.MetricTotal; total != nil {
			atomic.AddInt64(&total.ScannedCompressedBytes, curMetric.ScannedCompressedBytes)
			atomic.AddInt64(&total.ScannedRows, curMetric.ScannedRows)
			atomic.AddInt64(&total.Count, 1)
		}
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		result["error_code"] = errcode.ArbiterFnErr
		result["message"] = fmt.Sprintf(
			"expected Content-Type of the request response was `%s`, but it was actually `%s`",
			"application/json",
			contentType,
		)
		result["series"] = []any{}
	}

	result["status_code"] = resp.StatusCode

	return result, nil
}

// GetSeries returns series, scanned_compressed_bytes and scanned_rows
func (cli *DQLCliKodo) GetSeries(qResult *QueryResultKodo, metric *ProgressMetric) []any {
	if qResult == nil || len(qResult.Content) == 0 || qResult.Content[0] == nil {
		return []any{}
	}

	data := qResult.Content[0]

	if metric != nil {
		if progress := data.QueryProgress; progress != nil {
			metric.ScannedCompressedBytes = progress.ScannedCompressedBytes
			metric.ScannedRows = progress.ScannedRows
		}
		metric.Count++
	}

	return getSeries(data.Series)
}

type ProgressMetric struct {
	ScannedCompressedBytes int64
	ScannedRows            int64

	Count int64
}

type QueryResultKodo struct {
	Message   any             `json:"message"`
	ErrorCode any             `json:"error_code"`
	Content   []*QueryContent `json:"content"`
}

type QueryContent struct {
	Series        []any          `json:"Series"`
	QueryProgress *QueryProgress `json:"query_progress"`
}

type Series struct {
	Columns []string `json:"columns"`
	Values  []any    `json:"values"`
}

type QueryProgress struct {
	ScannedCompressedBytes int64 `json:"scanned_compressed_bytes"`
	ScannedRows            int64 `json:"scanned_rows"`
}

func (cli *DQLCliKodo) request(ctx context.Context, queryReq QueryRequest) (*http.Response, error) {
	url := cli.URL
	if url == "" {
		return nil, fmt.Errorf("dql query url is empty")
	}

	query := map[string]any{
		"query":                         queryReq.Query,
		"qtype":                         queryReq.QueryType,
		"limit":                         queryReq.Limit,
		"offset":                        queryReq.Offset,
		"align_time":                    queryReq.AlignTime,
		"disable_sampling":              queryReq.DisableSampling,
		"disable_multiple_field":        false,
		"disable_streaming_aggregation": false,
		"disable_slimit":                true,
		"mask_visible":                  true,
	}

	if queryReq.SLimit > 0 {
		query["slimit"] = queryReq.SLimit
	}

	if len(queryReq.TimeRange) == 2 {
		query["time_range"] = queryReq.TimeRange
	} else if len(cli.Timerange) == 2 {
		query["time_range"] = cli.Timerange
	}

	if len(queryReq.WorkspaceUUIDs) > 0 {
		query["workspace_uuids"] = queryReq.WorkspaceUUIDs
	}

	b, err := json.Marshal(map[string]any{
		"workspace_uuid": cli.WSUUID,
		// "query_source":   "arbiter",
		"queries": []map[string]any{
			query,
		},
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Referer", "arbiter")

	return client.Do(req)
}

func (cli *DQLCliKodo) QueryView(ctx context.Context, req QueryRequest) (*QueryView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resp, err := cli.request(ctx, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return decodeView(resp, true, cli.MetricTotal)
}
