package dql

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/errcode"
	"github.com/GuanceCloud/platypus/pkg/token"
)

var (
	_ DQL = (*DQLCliOpenAPI)(nil)
)

type DQLCliOpenAPI struct {
	Endpoint string
	Path     string
	URL      string

	APIKey string
	WSUUID string

	Timerange []int64
}

func NewDQLOpenAPI(endpoint, path, key string, timeRange []int64) *DQLCliOpenAPI {
	u, _ := url.JoinPath(endpoint, path)
	return &DQLCliOpenAPI{
		Endpoint:  endpoint,
		Path:      path,
		URL:       u,
		APIKey:    key,
		Timerange: timeRange,
	}
}

func (cli *DQLCliOpenAPI) Query(pos token.LnColPos, q, qTyp string, limit, offset, slimit int64, timeRange []any, alignTime, disableSampling bool, uuids ...string) (map[string]any, error) {
	resp, err := cli.request(context.Background(), QueryRequest{
		Pos: pos, Query: q, QueryType: qTyp, Limit: limit, Offset: offset, SLimit: slimit,
		TimeRange: timeRange, AlignTime: alignTime, DisableSampling: disableSampling, WorkspaceUUIDs: uuids,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	result := map[string]any{}

	contentType := resp.Header.Get("Content-Type")
	if strings.Contains(contentType, "application/json") {
		buf, err := arbiterhttp.ReadBody(resp.Body)
		if err != nil {
			return nil, err
		}

		var mp map[string]any
		if err := json.Unmarshal(buf, &mp); err != nil {
			return nil, err
		}

		if code, _ := mp["errorCode"].(string); code != "" {
			result["error_code"] = code
		}
		if message, _ := mp["message"].(string); message != "" {
			result["message"] = message
		}
		result["series"] = cli.GetSeries(mp)
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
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

func (cli *DQLCliOpenAPI) TimeRange() []int64 {
	if len(cli.Timerange) == 2 {
		return append([]int64{}, cli.Timerange...)
	}
	return nil
}

func (cli *DQLCliOpenAPI) GetSeries(resp map[string]any) []any {
	var datas []any
	if v, ok := resp["content"]; ok {
		if v, ok := v.(map[string]any); ok {
			if v, ok := v["data"]; ok {
				if v, ok := v.([]any); ok {
					datas = v
				}
			}
		}
	}

	if len(datas) == 0 {
		return []any{}
	}

	data := datas[0]

	dataMap, ok := data.(map[string]any)
	if !ok {
		return []any{}
	}
	series, ok := dataMap["series"]
	if !ok {
		return []any{}
	}
	seriesLi, ok := series.([]any)
	if !ok {
		return []any{}
	}

	return getSeries(seriesLi)
}

func getSeries(series []any) []any {
	var seriesPts []any
	for _, sElem := range series {
		elem, ok := sElem.(map[string]any)
		if !ok {
			continue
		}
		columns, ok := elem["columns"]
		if !ok {
			continue
		}
		colNames, ok := columns.([]any)
		if !ok {
			continue
		}

		values, ok := elem["values"]
		if !ok {
			continue
		}
		vals, ok := values.([]any)
		if !ok {
			continue
		}

		tags, _ := elem["tags"].(map[string]any)
		name, hasName := elem["name"].(string)

		pts := []any{}

		for _, col := range vals {
			c, ok := col.([]any)
			if !ok {
				continue
			}
			if len(c) != len(colNames) {
				continue
			}
			cols := map[string]any{}
			for i := range c {
				if n, ok := colNames[i].(string); ok {
					cols[n] = c[i]
				}
			}
			rowTags := maps.Clone(tags)
			if hasName {
				if rowTags == nil {
					rowTags = map[string]any{}
				}
				rowTags["name"] = name
			}
			pts = append(pts, map[string]any{
				"tags":    rowTags,
				"columns": cols,
			})

		}
		seriesPts = append(seriesPts, pts)
	}

	return seriesPts
}

func (cli *DQLCliOpenAPI) request(ctx context.Context, queryReq QueryRequest) (*http.Response, error) {
	url := cli.URL
	if url == "" {
		return nil, fmt.Errorf("dql query url is empty")
	}

	query := map[string]any{
		"q":                    queryReq.Query,
		"disable_sampling":     queryReq.DisableSampling,
		"limit":                queryReq.Limit,
		"offset":               queryReq.Offset,
		"alignTime":            queryReq.AlignTime,
		"disableMultipleField": false,
	}

	if queryReq.SLimit > 0 {
		query["slimit"] = queryReq.SLimit
	}

	if len(queryReq.TimeRange) == 2 {
		query["timeRange"] = queryReq.TimeRange
	} else if len(cli.Timerange) == 2 {
		query["timeRange"] = cli.Timerange
	}

	if len(queryReq.WorkspaceUUIDs) > 0 {
		query["workspace_uuids"] = queryReq.WorkspaceUUIDs
	}

	b, err := json.Marshal(map[string]any{
		"queries": []map[string]any{
			{
				"qtype": queryReq.QueryType,
				"query": query,
			},
		},
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("DF-API-KEY", cli.APIKey)
	req.Header.Set("Content-Type", "application/json")

	return client.Do(req)
}

func (cli *DQLCliOpenAPI) QueryView(ctx context.Context, req QueryRequest) (*QueryView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resp, err := cli.request(ctx, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return decodeView(resp, false, nil)
}
