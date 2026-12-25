package arbiter

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/stretchr/testify/require"
)

type countingProvider struct {
	dql.DQL
	views   int
	request dql.QueryRequest
}

func (c *countingProvider) QueryView(ctx context.Context, req dql.QueryRequest) (*dql.QueryView, error) {
	c.views++
	c.request = req
	return c.DQL.(dql.DQLViewProvider).QueryView(ctx, req)
}

func TestDQLViewEndToEnd(t *testing.T) {
	const series = `[{"columns":["ignored"],"values":[]},{"name":"cpu","tags":{"host":"edge","name":"overridden","value":"tag","id":42},"columns":["time","value","mixed","bool","str"],"values":[[100,null,1,true,"a"],[200,3,"two",false,"b"],[300,4.5,{"a":3},null,"c"],[1],null]}]`
	kodo := dql.NewDQLKodo("http://fixture.invalid", "ws", nil)
	for _, tc := range []struct {
		name string
		cli  dql.DQL
		body string
	}{
		{"Kodo", kodo, `{"error_code":"partial","message":"warning","content":[{"cost":"7ms","query_progress":{"scanned_rows":8,"scanned_compressed_bytes":42},"Series":` + series + `}]}`},
		{"OpenAPI", dql.NewDQLOpenAPI("http://fixture.invalid", dql.OpenAPIPath, "key", nil), `{"errorCode":"partial","message":"warning","content":{"data":[{"cost":"7ms","series":` + series + `}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveDQL(t, []byte(tc.body))
			provider := &countingProvider{DQL: tc.cli}
			view, err := provider.QueryView(t.Context(), dql.QueryRequest{Query: "cpu"})
			require.NoError(t, err)
			require.Equal(t, "partial", view.ErrorCode)
			require.Equal(t, "warning", view.Message)
			require.Equal(t, "7ms", view.Cost)
			require.Equal(t, 200, view.StatusCode)
			require.Len(t, view.Series, 2)
			sv := view.Series[1]
			require.Equal(t, 3, sv.NumRows)
			sum, n := sv.SumFloat64(1)
			require.Equal(t, 7.5, sum)
			require.Equal(t, 2, n)
			rows := sv.MaterializeLegacyRows()
			require.Equal(t, map[string]any{"name": "cpu", "host": "edge", "id": float64(42), "value": "tag"}, rows[0]["tags"])
			require.Equal(t, map[string]any{"a": float64(3)}, rows[2]["columns"].(map[string]any)["mixed"])
			if tc.cli == kodo {
				require.Equal(t, dql.ProgressMetric{Count: 1, ScannedRows: 8, ScannedCompressedBytes: 42}, *kodo.MetricTotal)
			}
			const query = `r=dql("cpu", workspace_uuid="wk", limit=42, offset=3, slimit=2, time_range=[1,2],align_time=false,disable_sampling=false)
 `
			const helpers = `a=dql_series_get(r,"value")
 b=dql_series_first(r,"value")
 host=dql_series_first(name="host",series=r)
 labels=dql_series_get(r,"name")
 flags=dql_series_get(r,"bool")
 mixed=dql_series_get(r,"mixed")
 printf("%v",[a[1],b,host,labels[1],flags[1],mixed[1],dql_series_first(r,"id")])`
			const inspect = `printf("%v",[r["status_code"],r["error_code"],r["message"],r["series"][1][0]["columns"]["time"]])`
			for _, backend := range []Opt{WithEngineLegacy(), WithEngineVM()} {
				before := provider.views
				run := func(src string, client dql.DQL) string {
					var out bytes.Buffer
					require.NoError(t, Run("query", src, backend, WithDQLClient(client), WithStdout(&out)))
					return out.String()
				}
				want := run(query+helpers, rowsOnly{tc.cli})
				require.JSONEq(t, `[[null,3,4.5],null,"edge",["cpu","cpu","cpu"],[true,false,null],[1,"two",{"a":3}],42]`, want)
				require.Equal(t, want, run(query+helpers, provider))
				require.Equal(t, before+1, provider.views)
				req := provider.request
				require.Equal(t, dql.QueryRequest{Pos: req.Pos, Query: "cpu", QueryType: "dql", Limit: 42, Offset: 3, SLimit: 2, TimeRange: []any{int64(1), int64(2)}, WorkspaceUUIDs: []string{"wk"}}, req)
				require.Equal(t, `[200,"partial","warning",100]`, run(query+inspect, provider))
				require.Equal(t, run(query+`alias=r;printf("%v",alias)`, rowsOnly{tc.cli}), run(query+`alias=r;printf("%v",alias)`, provider))
				require.Equal(t, before+1, provider.views)
				require.Equal(t, "edge", run(`printf("%s",dql_series_first(dql("cpu"),"host"))`, provider))
				require.Equal(t, before+2, provider.views)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			_, err = provider.QueryView(ctx, dql.QueryRequest{})
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestDQLViewAllocations(t *testing.T) {
	const n = 10000
	for _, tc := range []struct {
		name string
		cli  dql.DQL
		body []byte
	}{
		{"kodo", dql.NewDQLKodo("http://fixture.invalid", "ws", nil), numericRows(n)},
		{"openapi", dql.NewDQLOpenAPI("http://fixture.invalid", dql.OpenAPIPath, "key", nil), bytes.ReplaceAll(bytes.ReplaceAll(numericRows(n), []byte(`"content":[{"Series"`), []byte(`"content":{"data":[{"series"`)), []byte(`]}]}]}`), []byte(`]}]}]}}`))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveDQL(t, tc.body)
			for _, backend := range []Opt{WithEngineVM(), WithEngineLegacy()} {
				s, err := Compile("alloc", seriesRule+fmt.Sprintf(`if n!=%d || host!="host-a" {len(123)}`, n), backend)
				require.NoError(t, err)
				client := WithDQLClient(tc.cli)
				allocs := testing.AllocsPerRun(3, func() {
					if err := s.Run(client); err != nil {
						t.Fatal(err)
					}
				})
				// The legacy list boxes one float per row. VM registers need no boxing.
				limit := float64(500)
				if s.script.Legacy != nil {
					limit += n
				}
				require.Less(t, allocs, limit)
				t.Logf("legacy=%v %g allocs for %d rows", s.script.Legacy != nil, allocs, n)
			}
		})
	}
}

type attachedResult struct{ fixture }

func (attachedResult) Query(_ token.LnColPos, _, _ string, _, _, _ int64, _ []any, _, _ bool, _ ...string) (map[string]any, error) {
	col := dql.NewInt64Column("n", 2)
	col.Ints[0] = 9007199254740993
	col.SetValid(0)
	view := &dql.QueryView{Series: []*dql.SeriesView{dql.NewSeriesView("cpu", nil, 2, []dql.Column{col})}}
	return map[string]any{"series": view, "status_code": 200}, nil
}

func TestDQLAttachedView(t *testing.T) {
	for _, src := range []string{
		`r=dql("cpu");a=dql_series_get(r,"n");b=dql_series_first(r,"n");printf("%v",[a,b])`,
		`r=dql("cpu");a=dql_series_get(r,"n");b=r["series"][0][0]["columns"]["n"];printf("%v",[a,b])`,
	} {
		got := compareEngines(t, src, WithDQLClient(attachedResult{}))
		require.Empty(t, got.CompileErr)
		require.Empty(t, got.RunErr)
		require.Equal(t, "[[[9007199254740993,null]],9007199254740993]", got.Stdout)
	}
}
func TestDQLViewInvalidResponse(t *testing.T) {
	for _, body := range []string{`{"content":[`, `{"content":[{"Series":[{"columns":["n"],"values":[[1e9999]]}]}]}`} {
		t.Run(body, func(t *testing.T) {
			serveDQL(t, []byte(body))
			cli := dql.NewDQLKodo("http://fixture.invalid", "ws", nil)
			_, err := cli.QueryView(t.Context(), dql.QueryRequest{})
			require.Error(t, err)
			require.Zero(t, cli.MetricTotal.Count)
		})
	}
}

func TestDQLDirectInspection(t *testing.T) {
	for _, data := range []string{`[]`, `[{"columns":["n"],"values":[[1]]}]`, `[{"tags":{},"columns":["n"],"values":[[1]]}]`} {
		t.Run(data, func(t *testing.T) {
			serveDQL(t, []byte(`{"content":[{"Series":`+data+`}]}`))
			got := compareEngines(t, `r=dql("cpu");s,ok=dump_json(r);printf("%s:%v",s,r["series"])`, WithDQLKodo("http://fixture.invalid", "ws", nil))
			require.Empty(t, got.RunErr)
		})
	}
}

func TestDQLViewConcurrentRuns(t *testing.T) {
	// A cached program must never hold a view or its execution-local handle.
	const src = `r=dql("cpu")
 if r["status_code"]==200 {
  a=dql_series_get(r,"value")
  h=dql_series_first(r,"host")
  printf("%s:%v",h,a)
 }`
	serveDQL(t, numericRows(2))
	for _, engine := range []Opt{WithEngineLegacy(), WithEngineVM()} {
		s, err := Compile("shared", src, engine)
		require.NoError(t, err)
		var workers sync.WaitGroup
		for i := 0; i < 8; i++ {
			workers.Go(func() {
				client := &countingProvider{DQL: dql.NewDQLKodo("http://fixture.invalid", "ws", nil)}
				for j := 0; j < 10; j++ {
					var out bytes.Buffer
					if err := s.Run(WithStdout(&out), WithDQLClient(client)); err != nil {
						t.Error(err)
						return
					}
					if got := out.String(); got != "host-a:[[0.5,1.5]]" {
						t.Errorf("unexpected output %q", got)
					}
				}
				if client.views != 10 {
					t.Errorf("got %d view calls", client.views)
				}
			})
		}
		workers.Wait()
	}
}
