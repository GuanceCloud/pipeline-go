// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func callMCPRPC(t *testing.T, srv *mcp.Server, req map[string]any) mcp.RPCResponse {
	t.Helper()
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	raw = append(raw, '\n')

	var out bytes.Buffer
	err = srv.Serve(context.Background(), bytes.NewReader(raw), &out)
	require.NoError(t, err)

	var resp mcp.RPCResponse
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp), "raw=%s", out.String())
	return resp
}

func decodeToolPayload[T any](t *testing.T, resp mcp.RPCResponse) (T, bool) {
	t.Helper()
	require.Nil(t, resp.Error, "unexpected RPC error: %+v", resp.Error)
	rawRes, err := json.Marshal(resp.Result)
	require.NoError(t, err)

	var toolRes mcp.ToolCallResult
	require.NoError(t, json.Unmarshal(rawRes, &toolRes))
	require.NotEmpty(t, toolRes.Content)

	var payload T
	require.NoError(t, json.Unmarshal([]byte(toolRes.Content[0].Text), &payload), "text=%s", toolRes.Content[0].Text)
	return payload, toolRes.IsError
}

func TestFullMCPServer_ListBuiltins120AndToolsList(t *testing.T) {
	srv := NewFullMCPServer(FullMCPOptions{})

	// 1. initialize
	initResp := callMCPRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": mcp.ProtocolVersion},
	})
	require.Nil(t, initResp.Error)

	// 2. tools/list
	listResp := callMCPRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
	})
	require.Nil(t, listResp.Error)
	rawList, err := json.Marshal(listResp.Result)
	require.NoError(t, err)
	var toolsList mcp.ToolsListResult
	require.NoError(t, json.Unmarshal(rawList, &toolsList))
	toolNames := make([]string, 0, len(toolsList.Tools))
	for _, tl := range toolsList.Tools {
		toolNames = append(toolNames, tl.Name)
	}
	assert.Contains(t, toolNames, "platypus_check")
	assert.Contains(t, toolNames, "platypus_run_trace")
	assert.Contains(t, toolNames, "platypus_disasm")
	assert.Contains(t, toolNames, "platypus_list_builtins")
	assert.Contains(t, toolNames, "platypus_oracle_diff")
	assert.Contains(t, toolNames, "grok_check")

	// 3. platypus_list_builtins (all profiles -> >= 120)
	allResp := callMCPRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "platypus_list_builtins",
			"arguments": map[string]any{},
		},
	})
	allBuiltins, isErr := decodeToolPayload[mcp.ListBuiltinsResult](t, allResp)
	assert.False(t, isErr)
	assert.GreaterOrEqual(t, allBuiltins.Count, 120, "expected >= 120 total builtins across Pipeline & Arbiter")
	assert.Equal(t, allBuiltins.Count, len(allBuiltins.Builtins))

	// Pipeline profile -> 76 builtins
	pipeResp := callMCPRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "platypus_list_builtins",
			"arguments": map[string]any{"profile": "pipeline"},
		},
	})
	pipeBuiltins, _ := decodeToolPayload[mcp.ListBuiltinsResult](t, pipeResp)
	assert.Equal(t, 76, pipeBuiltins.Count)
	pipeSet := map[string]mcp.BuiltinDoc{}
	for _, b := range pipeBuiltins.Builtins {
		assert.Equal(t, "pipeline", b.Profile)
		assert.NotEmpty(t, b.Signature, "empty signature for pipeline builtin %s", b.Name)
		assert.NotEmpty(t, b.Description, "empty description for pipeline builtin %s", b.Name)
		pipeSet[b.Name] = b
	}
	assert.Contains(t, pipeSet, "grok")
	assert.Contains(t, pipeSet, "user_agent")
	assert.Contains(t, pipeSet, "kv_split")
	assert.Contains(t, pipeSet, "pt_kvs_set")
	assert.Contains(t, pipeSet, "query_refer_table")

	// Arbiter profile -> 44 builtins
	arbResp := callMCPRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "platypus_list_builtins",
			"arguments": map[string]any{"profile": "arbiter"},
		},
	})
	arbBuiltins, _ := decodeToolPayload[mcp.ListBuiltinsResult](t, arbResp)
	assert.Equal(t, 44, arbBuiltins.Count)
	arbSet := map[string]mcp.BuiltinDoc{}
	for _, b := range arbBuiltins.Builtins {
		assert.Equal(t, "arbiter", b.Profile)
		assert.NotEmpty(t, b.Signature, "empty signature for arbiter builtin %s", b.Name)
		assert.NotEmpty(t, b.Description, "empty description for arbiter builtin %s", b.Name)
		arbSet[b.Name] = b
	}
	assert.Contains(t, arbSet, "dql")
	assert.Contains(t, arbSet, "dql_series_get")
	assert.Contains(t, arbSet, "cidr")
	assert.Contains(t, arbSet, "trigger")
	assert.Contains(t, arbSet, "push_log")
}

func TestFullMCPServer_CheckRunTraceOracle_RealPipelineAndArbiter(t *testing.T) {
	srv := NewFullMCPServer(FullMCPOptions{})

	// --- Pipeline: grok + user_agent + kv_split + set_tag + drop_key ---
	pipeScript := `if grok(_, "^%{IPV4:client_ip} %{WORD:method} %{INT:status:int}$") {
    set_tag(service, "gateway")
}
user_agent(ua, prefix="ua_")
kv_split(attrs, include_keys=["env", "region"])
drop_key(tmp)
`
	pipeCheckResp := callMCPRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      10,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "platypus_check",
			"arguments": map[string]any{
				"profile": "pipeline",
				"script":  pipeScript,
			},
		},
	})
	pipeCheck, isErr := decodeToolPayload[mcp.CheckResult](t, pipeCheckResp)
	assert.False(t, isErr)
	require.True(t, pipeCheck.OK, "diagnostics: %+v", pipeCheck.Diagnostics)

	pipeRunResp := callMCPRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      11,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "platypus_run_trace",
			"arguments": map[string]any{
				"profile": "pipeline",
				"script":  pipeScript,
				"input": map[string]any{
					"message": "198.51.100.7 GET 200",
					"ua":      "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
					"attrs":   "env=prod region=eu-west-1 secret=ignored",
					"tmp":     "remove-me",
				},
				"include_disasm": true,
				"include_ssa":    true,
			},
		},
	})
	pipeRun, isErr := decodeToolPayload[mcp.RunTraceResult](t, pipeRunResp)
	assert.False(t, isErr)
	require.True(t, pipeRun.OK, "err=%s", pipeRun.Error)
	assert.Equal(t, "198.51.100.7", pipeRun.Output["client_ip"])
	assert.Equal(t, "GET", pipeRun.Output["method"])
	assert.Equal(t, float64(200), pipeRun.Output["status"])
	assert.Equal(t, "Chrome", pipeRun.Output["ua_browser"])
	assert.Equal(t, "prod", pipeRun.Output["env"])
	assert.Equal(t, "eu-west-1", pipeRun.Output["region"])
	assert.Equal(t, "gateway", pipeRun.Tags["service"])
	_, hasTmp := pipeRun.Output["tmp"]
	assert.False(t, hasTmp)
	require.NotNil(t, pipeRun.Trace)
	assert.Greater(t, len(pipeRun.Trace.Steps), 0)
	assert.NotEmpty(t, pipeRun.SSAIR)

	// Oracle diff (Legacy vs VM) on real Pipeline builtins -> 0 mismatches!
	pipeOracleResp := callMCPRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      12,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "platypus_oracle_diff",
			"arguments": map[string]any{
				"profile": "pipeline",
				"script":  pipeScript,
				"inputs": []map[string]any{
					{
						"message": "198.51.100.7 GET 200",
						"ua":      "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
						"attrs":   "env=prod region=eu-west-1",
						"tmp":     "bye",
					},
				},
			},
		},
	})
	pipeOracle, isErr := decodeToolPayload[mcp.OracleDiffResult](t, pipeOracleResp)
	assert.False(t, isErr)
	require.True(t, pipeOracle.OK, "err=%s", pipeOracle.Error)
	assert.Equal(t, 1, pipeOracle.Matches)
	assert.Equal(t, 0, pipeOracle.Mismatches, "cases: %+v", pipeOracle.Cases)

	// --- Arbiter: dql + dql_series_get + cidr + trigger + printf + push_log ---
	arbScript := `resp = dql("L::re(.*):(client_ip, fails) [5m]")
ips = dql_series_get(resp, "client_ip")
fails = dql_series_get(resp, "fails")
if len(ips) > 0 && len(ips[0]) > 0 {
    ip = ips[0][0]
    cnt = fails[0][0]
    if !cidr(ip, "10.0.0.0/8") && cnt >= 5 {
        printf("detected ip=%s cnt=%v", ip, cnt)
        push_log({"fields": {"ip": ip, "cnt": cnt}}, index="sec")
        trigger(result=cnt, status="high", dimension_tags={"ip": ip})
    }
}
`
	arbCheckResp := callMCPRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      20,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "platypus_check",
			"arguments": map[string]any{
				"profile": "arbiter",
				"script":  arbScript,
			},
		},
	})
	arbCheck, isErr := decodeToolPayload[mcp.CheckResult](t, arbCheckResp)
	assert.False(t, isErr)
	require.True(t, arbCheck.OK, "diagnostics: %+v", arbCheck.Diagnostics)

	arbInput := map[string]any{
		"dql_mocks": map[string]any{
			"*": map[string]any{
				"status_code": 200,
				"series": []any{
					[]any{
						map[string]any{
							"columns": map[string]any{
								"client_ip": "203.0.113.99",
								"fails":     12,
							},
						},
					},
				},
			},
		},
	}

	arbRunResp := callMCPRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      21,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "platypus_run_trace",
			"arguments": map[string]any{
				"profile": "arbiter",
				"script":  arbScript,
				"input":   arbInput,
			},
		},
	})
	arbRun, isErr := decodeToolPayload[mcp.RunTraceResult](t, arbRunResp)
	assert.False(t, isErr)
	require.True(t, arbRun.OK, "err=%s", arbRun.Error)
	require.Len(t, arbRun.Triggers, 1)
	assert.Equal(t, "high", arbRun.Triggers[0]["status"])
	assert.Equal(t, float64(12), arbRun.Triggers[0]["result"])
	assert.Equal(t, []string{"detected ip=203.0.113.99 cnt=12"}, arbRun.Stdout)
	assert.NotEmpty(t, arbRun.Output["push_logs"])

	// Arbiter Oracle diff (Legacy vs VM) -> 0 mismatches!
	arbOracleResp := callMCPRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      22,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "platypus_oracle_diff",
			"arguments": map[string]any{
				"profile": "arbiter",
				"script":  arbScript,
				"inputs":  []map[string]any{arbInput},
			},
		},
	})
	arbOracle, isErr := decodeToolPayload[mcp.OracleDiffResult](t, arbOracleResp)
	assert.False(t, isErr)
	require.True(t, arbOracle.OK, "err=%s", arbOracle.Error)
	assert.Equal(t, 1, arbOracle.Matches)
	assert.Equal(t, 0, arbOracle.Mismatches, "cases: %+v", arbOracle.Cases)

	// --- MCP Wave 1 user fn nested inside builtins + cycle safety + disasm + grok_check ---
	wavePipeResp := callMCPRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      30,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "platypus_run_trace",
			"arguments": map[string]any{
				"profile": "pipeline",
				"script": `fn tag_val(x str) -> str {
    return "svc-" + x
}
cyc = {}
cyc["self"] = cyc
svc = name ?? "default"
add_key(tagged, tag_val(svc))
`,
				"input": map[string]any{"name": "billing"},
			},
		},
	})
	wavePipe, isErr := decodeToolPayload[mcp.RunTraceResult](t, wavePipeResp)
	assert.False(t, isErr)
	require.True(t, wavePipe.OK, "err=%s", wavePipe.Error)
	assert.Equal(t, "svc-billing", wavePipe.Output["tagged"])

	disasmResp := callMCPRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      31,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "platypus_disasm",
			"arguments": map[string]any{
				"profile":     "arbiter",
				"script":      `x = 1 + 2; if cidr("10.0.0.1", "10.0.0.0/8") { trigger(result=x, status="info") }`,
				"include_ssa": true,
			},
		},
	})
	disasmRes, isErr := decodeToolPayload[mcp.DisasmResult](t, disasmResp)
	assert.False(t, isErr)
	require.True(t, disasmRes.OK)
	assert.NotEmpty(t, disasmRes.NoOpt)
	assert.NotEmpty(t, disasmRes.Opt)
	assert.NotEmpty(t, disasmRes.SSAIR)

	grokResp := callMCPRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      32,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "grok_check",
			"arguments": map[string]any{
				"pattern": "^%{IPV4:ip} %{INT:code:int}$",
				"samples": []string{"192.0.2.10 200", "invalid"},
			},
		},
	})
	grokRes, isErr := decodeToolPayload[mcp.GrokAnalysis](t, grokResp)
	assert.False(t, isErr)
	require.True(t, grokRes.Valid)
	assert.Equal(t, "low", grokRes.Risk)
	require.Len(t, grokRes.SampleResults, 2)
	assert.True(t, grokRes.SampleResults[0].Matched)
	assert.False(t, grokRes.SampleResults[1].Matched)
}

func TestFullPlaygroundServer_EndpointsAndPresets(t *testing.T) {
	// Refuse non-loopback by default.
	_, err := NewFullPlaygroundServer(PlaygroundOptions{Addr: "0.0.0.0:8788"})
	require.Error(t, err)

	srv, err := NewFullPlaygroundServer(PlaygroundOptions{})
	require.NoError(t, err)
	assert.Equal(t, DefaultPlaygroundAddr, srv.Addr())

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Static embedded frontend assets & security headers.
	for _, path := range []string{"/", "/style.css", "/app.js"} {
		resp, err := http.Get(ts.URL + path)
		require.NoError(t, err)
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode, "path=%s", path)
		assert.NotEmpty(t, body)
		assert.Equal(t, "DENY", resp.Header.Get("X-Frame-Options"))
		assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
		assert.NotEmpty(t, resp.Header.Get("Content-Security-Policy"))
	}

	// 2. /api/builtins returns all 120 builtins.
	resp, err := http.Get(ts.URL + "/api/builtins")
	require.NoError(t, err)
	var bList mcp.ListBuiltinsResult
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&bList))
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 120, bList.Count)

	// 3. /api/presets — verify EVERY curated preset executes as expected!
	resp, err = http.Get(ts.URL + "/api/presets")
	require.NoError(t, err)
	var presetWrap struct {
		Presets []struct {
			ID          string         `json:"id"`
			Profile     string         `json:"profile"`
			Wave1       bool           `json:"wave1"`
			ExpectError bool           `json:"expect_error"`
			Script      string         `json:"script"`
			Input       map[string]any `json:"input"`
		} `json:"presets"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&presetWrap))
	_ = resp.Body.Close()
	require.GreaterOrEqual(t, len(presetWrap.Presets), 4)

	for _, p := range presetWrap.Presets {
		t.Run("preset_"+p.ID, func(t *testing.T) {
			checkBody, _ := json.Marshal(map[string]any{
				"script":  p.Script,
				"profile": p.Profile,
				"wave1":   p.Wave1,
			})
			cResp, err := http.Post(ts.URL+"/api/check", "application/json", bytes.NewReader(checkBody))
			require.NoError(t, err)
			var checkRes mcp.CheckResult
			require.NoError(t, json.NewDecoder(cResp.Body).Decode(&checkRes))
			_ = cResp.Body.Close()

			if p.ExpectError {
				assert.False(t, checkRes.OK)
				assert.GreaterOrEqual(t, len(checkRes.Diagnostics), 2)
				return
			}
			require.True(t, checkRes.OK, "preset %s failed check: %+v", p.ID, checkRes.Diagnostics)

			runBody, _ := json.Marshal(map[string]any{
				"script":  p.Script,
				"input":   p.Input,
				"profile": p.Profile,
				"wave1":   p.Wave1,
			})
			rResp, err := http.Post(ts.URL+"/api/run", "application/json", bytes.NewReader(runBody))
			require.NoError(t, err)
			var runRes mcp.RunTraceResult
			require.NoError(t, json.NewDecoder(rResp.Body).Decode(&runRes))
			_ = rResp.Body.Close()
			require.True(t, runRes.OK, "preset %s failed run: %s", p.ID, runRes.Error)
			require.NotNil(t, runRes.Trace)
			assert.Greater(t, len(runRes.Trace.Steps), 0)
			assert.NotEmpty(t, runRes.SSAIR)
		})
	}

	// 4. Unified /api/debug/* endpoints.
	inspectReq := `{"profile":"pipeline","script":"grok(_, \"%{IPV6:ip} %{DATA:a} %{DATA:b} %{DATA:c}\")"}`
	iResp, err := http.Post(ts.URL+"/api/debug/inspect", "application/json", strings.NewReader(inspectReq))
	require.NoError(t, err)
	var iRep InspectReport
	require.NoError(t, json.NewDecoder(iResp.Body).Decode(&iRep))
	_ = iResp.Body.Close()
	assert.Equal(t, http.StatusOK, iResp.StatusCode)
	assert.True(t, iRep.OK)
	require.Len(t, iRep.GrokAudit, 1)
	assert.Contains(t, []string{"high", "critical"}, iRep.GrokAudit[0].Risk)

	pipeDebugReq := `{"script":"add_key(k, \"v\")","input":{"fields":{"message":"hi"}},"disable_status_mapping":true,"compare_legacy":true}`
	pResp, err := http.Post(ts.URL+"/api/debug/pipeline", "application/json", strings.NewReader(pipeDebugReq))
	require.NoError(t, err)
	var pRes PipelineDebugResult
	require.NoError(t, json.NewDecoder(pResp.Body).Decode(&pRes))
	_ = pResp.Body.Close()
	assert.True(t, pRes.OK)
	assert.Equal(t, "v", pRes.Fields["k"])
	require.NotNil(t, pRes.LegacyCompare)
	assert.True(t, pRes.LegacyCompare.ParityOK)

	arbDebugReq := `{"script":"trigger(result=1, status=\"info\")","compare_legacy":true}`
	aResp, err := http.Post(ts.URL+"/api/debug/arbiter", "application/json", strings.NewReader(arbDebugReq))
	require.NoError(t, err)
	var aRes ArbiterDebugResult
	require.NoError(t, json.NewDecoder(aResp.Body).Decode(&aRes))
	_ = aResp.Body.Close()
	assert.True(t, aRes.OK)
	require.Len(t, aRes.Triggers, 1)
	require.NotNil(t, aRes.LegacyCompare)
	assert.True(t, aRes.LegacyCompare.ParityOK)

	cmpReq := `{"profile":"pipeline","old_script":"add_key(a, 1)","new_script":"add_key(a, 2)","inputs":[{"fields":{"message":"x"}}],"disable_status_mapping":true}`
	cmResp, err := http.Post(ts.URL+"/api/debug/compare", "application/json", strings.NewReader(cmpReq))
	require.NoError(t, err)
	var cmRes BatchCompareResult
	require.NoError(t, json.NewDecoder(cmResp.Body).Decode(&cmRes))
	_ = cmResp.Body.Close()
	assert.True(t, cmRes.OK)
	assert.Equal(t, 1, cmRes.Mismatches)
}

func TestDebugAPIs_ConcurrentRaceSafety(t *testing.T) {
	srv := NewFullMCPServer(FullMCPOptions{})
	pgSrv, err := NewFullPlaygroundServer(PlaygroundOptions{})
	require.NoError(t, err)
	ts := httptest.NewServer(pgSrv.Handler())
	defer ts.Close()

	const workers = 8
	const iters = 4
	var wg sync.WaitGroup
	wg.Add(workers)

	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				// 1. InspectPipeline + InspectArbiter
				repP := InspectPipeline(InspectRequest{
					Script: `if grok(_, "^%{IPV4:ip} %{WORD:m}$") { add_key(ok, true) }`,
				})
				assert.True(t, repP.OK)

				repA := InspectArbiter(InspectRequest{
					Script: `m, ok = grok("10.0.0.1", "^%{IPV4:ip}$")
if ok && cidr(m["ip"], "10.0.0.0/8") { trigger(result=1, status="low") }`,
				})
				assert.True(t, repA.OK)

				// 2. DebugRunPipeline (with LegacyCompare + CompareScript + Trace)
				pr := DebugRunPipeline(PipelineDebugRequest{
					Script:               `if grok(_, "^%{IPV4:ip} %{INT:code:int}$") { add_key(hit, true) }`,
					CompareScript:        `if grok(_, "^%{IPV4:ip} %{INT:code:int}$") { add_key(hit, true) }`,
					CompareLegacy:        true,
					CaptureTrace:         true,
					DisableStatusMapping: true,
					Input:                PipelineInput{Fields: map[string]any{"message": "192.0.2.1 200"}},
				})
				assert.True(t, pr.OK)
				if pr.LegacyCompare != nil {
					assert.True(t, pr.LegacyCompare.ParityOK)
				}

				// 3. DebugRunArbiter (with LegacyCompare + Trace)
				ar := DebugRunArbiter(ArbiterDebugRequest{
					Script:        `if cidr("10.1.2.3", "10.0.0.0/8") { trigger(result="ok", status="info") }`,
					CompareLegacy: true,
					CaptureTrace:  true,
				})
				assert.True(t, ar.OK)
				if ar.LegacyCompare != nil {
					assert.True(t, ar.LegacyCompare.ParityOK)
				}

				// 4. MCP Server concurrent RPC over stdio pipe
				prIn, pwIn := io.Pipe()
				prOut, pwOut := io.Pipe()
				go func() {
					_, _ = pwIn.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"platypus_list_builtins","arguments":{}}}` + "\n"))
					_ = pwIn.Close()
				}()
				go func() {
					_ = srv.Serve(context.Background(), prIn, pwOut)
					_ = pwOut.Close()
				}()
				line, readErr := bufio.NewReader(prOut).ReadBytes('\n')
				assert.NoError(t, readErr)
				var rpcResp mcp.RPCResponse
				if assert.NoError(t, json.Unmarshal(bytes.TrimSpace(line), &rpcResp)) {
					assert.Nil(t, rpcResp.Error)
					assert.Contains(t, string(line), `\"count\": 120`)
				}
				_, _ = io.Copy(io.Discard, prOut)

				// 5. Playground HTTP concurrent check
				hResp, hErr := http.Post(ts.URL+"/api/check", "application/json", strings.NewReader(`{"profile":"pipeline","script":"add_key(a, 1)"}`))
				if assert.NoError(t, hErr) {
					_, _ = io.Copy(io.Discard, hResp.Body)
					_ = hResp.Body.Close()
					assert.Equal(t, http.StatusOK, hResp.StatusCode)
				}
			}
		}()
	}

	wg.Wait()
}
