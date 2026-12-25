package dql

import (
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"

	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp"
	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp/testserver"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/stretchr/testify/require"
)

func TestDQLCliKodoAlignTime(t *testing.T) {
	var bodies []map[string]any
	srv := testserver.Start(t, arbiterhttp.DQL, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var got map[string]any
		require.NoError(t, json.Unmarshal(body, &got))
		bodies = append(bodies, got)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message":"","error_code":"","content":[{"Series":[],"query_progress":{"scanned_compressed_bytes":0,"scanned_rows":0}}]}`))
	}))

	cli := NewDQLKodo(srv, "wksp", nil)
	_, err := cli.Query(token.LnColPos{}, "M::cpu", "dql", 10, 0, 0, nil, true, true)
	require.NoError(t, err)
	_, err = cli.Query(token.LnColPos{}, "M::cpu", "dql", 10, 0, 0, nil, false, false)
	require.NoError(t, err)

	require.Len(t, bodies, 2)
	require.Equal(t, true, kodoQuery(t, bodies[0])["align_time"])
	require.Equal(t, true, kodoQuery(t, bodies[0])["disable_sampling"])
	require.Equal(t, false, kodoQuery(t, bodies[0])["disable_streaming_aggregation"])
	require.Equal(t, false, kodoQuery(t, bodies[1])["align_time"])
	require.Equal(t, false, kodoQuery(t, bodies[1])["disable_sampling"])
	require.Equal(t, false, kodoQuery(t, bodies[1])["disable_streaming_aggregation"])
}

func TestDQLCliOpenAPIAlignTime(t *testing.T) {
	var bodies []map[string]any
	srv := testserver.Start(t, arbiterhttp.DQL, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var got map[string]any
		require.NoError(t, json.Unmarshal(body, &got))
		bodies = append(bodies, got)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":{"data":[{"series":[]}]},"errorCode":"","message":"","success":true}`))
	}))

	cli := NewDQLOpenAPI(srv, OpenAPIPath, "key", nil)
	_, err := cli.Query(token.LnColPos{}, "M::cpu", "dql", 10, 0, 0, nil, true, true)
	require.NoError(t, err)
	_, err = cli.Query(token.LnColPos{}, "M::cpu", "dql", 10, 0, 0, nil, false, false)
	require.NoError(t, err)

	require.Len(t, bodies, 2)
	require.Equal(t, true, openAPIQuery(t, bodies[0])["alignTime"])
	require.Equal(t, true, openAPIQuery(t, bodies[0])["disable_sampling"])
	require.Equal(t, false, openAPIQuery(t, bodies[1])["alignTime"])
	require.Equal(t, false, openAPIQuery(t, bodies[1])["disable_sampling"])
}

func kodoQuery(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	queries, ok := body["queries"].([]any)
	require.True(t, ok)
	require.Len(t, queries, 1)
	query, ok := queries[0].(map[string]any)
	require.True(t, ok)
	return query
}

func openAPIQuery(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	queries, ok := body["queries"].([]any)
	require.True(t, ok)
	require.Len(t, queries, 1)
	queryWrap, ok := queries[0].(map[string]any)
	require.True(t, ok)
	query, ok := queryWrap["query"].(map[string]any)
	require.True(t, ok)
	return query
}

func TestKodoProgress(t *testing.T) {
	server := testserver.Start(t, client, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"content":[{"query_progress":{"scanned_rows":3,"scanned_compressed_bytes":5}}]}`)
	}))
	cli := NewDQLKodo(server, "test", nil)
	query := func() {
		if _, err := cli.Query(token.LnColPos{}, "q", "dql", 10, 0, 0, nil, true, true); err != nil {
			t.Error(err)
		}
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(query)
	}
	wg.Wait()
	require.Equal(t, ProgressMetric{ScannedRows: 36, ScannedCompressedBytes: 60, Count: 12}, *cli.MetricTotal)
	cli.MetricTotal = nil
	query()
	resp := &QueryResultKodo{Content: []*QueryContent{{}}}
	require.Empty(t, cli.GetSeries(resp, &ProgressMetric{}))
	require.Empty(t, cli.GetSeries(resp, nil))
}

func TestOpenAPIMessageAndTags(t *testing.T) {
	server := testserver.Start(t, client, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"message":"warning","errorCode":"","content":{"data":[{"series":[{"tags":{"a":"x"},"columns":["c"],"values":[[1],[2]]}]}]}}`)
	}))
	cli := NewDQLOpenAPI(server, OpenAPIPath, "", nil)
	res, err := cli.Query(token.LnColPos{}, "q", "dql", 10, 0, 0, nil, true, true)
	require.NoError(t, err)
	require.Equal(t, "warning", res["message"])
	rows := res["series"].([]any)[0].([]any)
	rows[0].(map[string]any)["tags"].(map[string]any)["a"] = "changed"
	require.Equal(t, "x", rows[1].(map[string]any)["tags"].(map[string]any)["a"])
}
