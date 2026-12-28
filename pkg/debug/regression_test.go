// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/pkg/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Defect #1: Wave 1 expressions (??, f()[0], fn default args) inside MCP & Playground builtin arguments.
func TestRegression_Defect1_Wave1ExprsInMCPAndPlaygroundBuiltins(t *testing.T) {
	srv := NewFullMCPServer(FullMCPOptions{})
	pgSrv, err := NewFullPlaygroundServer(PlaygroundOptions{})
	require.NoError(t, err)
	ts := httptest.NewServer(pgSrv.Handler())
	defer ts.Close()

	pipeScript := `fn get_arr() -> list {
    return [42, 99]
}
fn label(x str, suffix str = "-ok") -> str {
    return x + suffix
}
add_key(region, missing ?? "unknown")
add_key(v, get_arr()[0])
add_key(result, label("api"))
env_v = missing ?? "prod"
set_tag(env, env_v)
strfmt(summary, "%s:%d", label("svc"), get_arr()[0])
pt_kvs_set("fallback_key", missing ?? "fb_val")
`
	// Via MCP server
	mcpPipeResp := callMCPRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      101,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "platypus_run_trace",
			"arguments": map[string]any{
				"profile": "pipeline",
				"script":  pipeScript,
				"input":   map[string]any{"message": "hello"},
			},
		},
	})
	mcpPipe, isErr := decodeToolPayload[mcp.RunTraceResult](t, mcpPipeResp)
	assert.False(t, isErr)
	require.True(t, mcpPipe.OK, "err=%s", mcpPipe.Error)
	assert.Equal(t, "unknown", mcpPipe.Output["region"])
	assert.Equal(t, float64(42), mcpPipe.Output["v"])
	assert.Equal(t, "api-ok", mcpPipe.Output["result"])
	assert.Equal(t, "prod", mcpPipe.Output["env"])
	assert.Equal(t, "svc-ok:42", mcpPipe.Output["summary"])
	assert.Equal(t, "fb_val", mcpPipe.Output["fallback_key"])

	// Via Playground /api/run
	body, _ := json.Marshal(map[string]any{
		"profile": "pipeline",
		"wave1":   true,
		"script":  pipeScript,
		"input":   map[string]any{"message": "hello"},
	})
	resp, err := http.Post(ts.URL+"/api/run", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	var pgPipe mcp.RunTraceResult
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&pgPipe))
	_ = resp.Body.Close()
	require.True(t, pgPipe.OK, "err=%s", pgPipe.Error)
	assert.Equal(t, "unknown", pgPipe.Output["region"])
	assert.Equal(t, float64(42), pgPipe.Output["v"])
	assert.Equal(t, "api-ok", pgPipe.Output["result"])
	assert.Equal(t, "svc-ok:42", pgPipe.Output["summary"])

	// Arbiter: trigger(status=sev ?? "high"), printf("v=%v", x ?? "fb"), fn defaults + subscript
	arbScript := `fn get_arr() -> list {
    return [77]
}
fn pick_sev(s str = "critical") -> str {
    return s
}
sev = nil
x = nil
printf("v=%v", x ?? "fb")
trigger(result=1, status=sev ?? "high")
trigger(result=get_arr()[0], status=pick_sev())
`
	mcpArbResp := callMCPRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      102,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "platypus_run_trace",
			"arguments": map[string]any{
				"profile": "arbiter",
				"script":  arbScript,
				"input":   map[string]any{},
			},
		},
	})
	mcpArb, isErr := decodeToolPayload[mcp.RunTraceResult](t, mcpArbResp)
	assert.False(t, isErr)
	require.True(t, mcpArb.OK, "err=%s", mcpArb.Error)
	assert.Equal(t, []string{"v=fb"}, mcpArb.Stdout)
	require.Len(t, mcpArb.Triggers, 2)
	assert.Equal(t, "high", mcpArb.Triggers[0]["status"])
	assert.Equal(t, float64(77), mcpArb.Triggers[1]["result"])
	assert.Equal(t, "critical", mcpArb.Triggers[1]["status"])

	// Arbiter via Playground /api/run
	arbBody, _ := json.Marshal(map[string]any{
		"profile": "arbiter",
		"wave1":   true,
		"script":  arbScript,
		"input":   map[string]any{},
	})
	resp, err = http.Post(ts.URL+"/api/run", "application/json", bytes.NewReader(arbBody))
	require.NoError(t, err)
	var pgArb mcp.RunTraceResult
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&pgArb))
	_ = resp.Body.Close()
	require.True(t, pgArb.OK, "err=%s", pgArb.Error)
	assert.Equal(t, []string{"v=fb"}, pgArb.Stdout)
	require.Len(t, pgArb.Triggers, 2)
	assert.Equal(t, "high", pgArb.Triggers[0]["status"])
}

// Defect #2: JSON integer preservation on /api/debug/pipeline, /api/debug/arbiter, /api/debug/compare.
func TestRegression_Defect2_DebugEndpointsPreserveJSONIntegers(t *testing.T) {
	pgSrv, err := NewFullPlaygroundServer(PlaygroundOptions{})
	require.NoError(t, err)
	ts := httptest.NewServer(pgSrv.Handler())
	defer ts.Close()

	// /api/debug/pipeline
	pReq := `{
		"script": "add_key(code_type, value_type(code)); add_key(ratio_type, value_type(ratio)); strfmt(fmt_code, \"%d\", code)",
		"input": {"fields": {"code": 500, "ratio": 1.25}},
		"disable_status_mapping": true
	}`
	resp, err := http.Post(ts.URL+"/api/debug/pipeline", "application/json", strings.NewReader(pReq))
	require.NoError(t, err)
	var pRes PipelineDebugResult
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&pRes))
	_ = resp.Body.Close()
	require.True(t, pRes.OK, "err=%s", pRes.Error)
	assert.Equal(t, "int", pRes.Fields["code_type"])
	assert.Equal(t, "float", pRes.Fields["ratio_type"])
	assert.Equal(t, "500", pRes.Fields["fmt_code"])

	// /api/debug/arbiter with integer cells inside dql_mocks
	aReq := `{
		"script": "r = dql(\"q\"); c = dql_series_first(r, \"cnt\"); printf(\"%s:%d\", value_type(c), c)",
		"dql_mocks": {"*": {"status_code": 200, "series": [[{"columns": {"cnt": 42}}]]}}
	}`
	resp, err = http.Post(ts.URL+"/api/debug/arbiter", "application/json", strings.NewReader(aReq))
	require.NoError(t, err)
	var aRes ArbiterDebugResult
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&aRes))
	_ = resp.Body.Close()
	require.True(t, aRes.OK, "err=%s", aRes.Error)
	assert.Equal(t, "int:42", aRes.Stdout)

	// /api/debug/compare preserving integer inputs
	cReq := `{
		"profile": "pipeline",
		"old_script": "add_key(t, value_type(code))",
		"new_script": "add_key(t, \"int\")",
		"inputs": [{"fields": {"code": 500}}],
		"disable_status_mapping": true
	}`
	resp, err = http.Post(ts.URL+"/api/debug/compare", "application/json", strings.NewReader(cReq))
	require.NoError(t, err)
	var cRes BatchCompareResult
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&cRes))
	_ = resp.Body.Close()
	require.True(t, cRes.OK, "err=%s", cRes.Error)
	assert.Equal(t, 1, cRes.Matches)
	assert.Equal(t, 0, cRes.Mismatches)
}

// Defect #3: Exponential DAG bomb, Grok expansion bomb, cumulative push_log & trigger caps.
func TestRegression_Defect3_DoSBounds(t *testing.T) {
	t.Run("3a_exponential_dag_bomb_push_log_bounded", func(t *testing.T) {
		start := time.Now()
		dagScript := `a = ["leaf"]
i = 0
while i < 14 {
    a = [a, a, a, a]
    i += 1
}
push_log({"x": a})
`
		res := DebugRunArbiter(ArbiterDebugRequest{Script: dagScript})
		elapsed := time.Since(start)
		require.True(t, res.OK, "err=%s", res.Error)
		assert.Less(t, elapsed, 2*time.Second, "DAG bomb must cap swiftly, took %v", elapsed)
		raw, err := json.Marshal(res)
		require.NoError(t, err)
		assert.Less(t, len(raw), 4<<20, "serialized DAG output must stay bounded (< 4 MiB), got %d bytes", len(raw))

		// Also verify through MCP server
		srv := NewFullMCPServer(FullMCPOptions{})
		mcpResp := callMCPRPC(t, srv, map[string]any{
			"jsonrpc": "2.0",
			"id":      301,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "platypus_run_trace",
				"arguments": map[string]any{
					"profile": "arbiter",
					"script":  dagScript,
					"input":   map[string]any{},
				},
			},
		})
		mcpRes, isErr := decodeToolPayload[mcp.RunTraceResult](t, mcpResp)
		assert.False(t, isErr)
		require.True(t, mcpRes.OK, "err=%s", mcpRes.Error)
		mcpRaw, err := json.Marshal(mcpRes)
		require.NoError(t, err)
		assert.Less(t, len(mcpRaw), 4<<20)
	})

	t.Run("3b_grok_exponential_macro_expansion_bomb", func(t *testing.T) {
		// 5x expansion across 5 levels from a 64-byte base exceeds 200 KiB (and P6 > 1 MiB)
		// if not caught prior to denormalization / NFA compilation.
		bombScript := `add_pattern("P0", "(?:alpha|beta|gamma|delta|epsilon|zeta|eta|theta|iota|kappa)")
add_pattern("P1", "%{P0}%{P0}%{P0}%{P0}%{P0}")
add_pattern("P2", "%{P1}%{P1}%{P1}%{P1}%{P1}")
add_pattern("P3", "%{P2}%{P2}%{P2}%{P2}%{P2}")
add_pattern("P4", "%{P3}%{P3}%{P3}%{P3}%{P3}")
add_pattern("P5", "%{P4}%{P4}%{P4}%{P4}%{P4}")
grok(_, "%{P5:x}")
`
		start := time.Now()
		rep := InspectPipeline(InspectRequest{
			Script: bombScript,
		})
		elapsed := time.Since(start)
		assert.Less(t, elapsed, 2*time.Second, "Grok bomb audit must short-circuit quickly, took %v", elapsed)
		assert.False(t, rep.OK, "Grok bomb must fail static inspection instead of compiling huge NFA")
		require.NotEmpty(t, rep.Diagnostics)
		assert.Equal(t, "grok_audit", rep.Diagnostics[0].Source)
		require.Len(t, rep.GrokAudit, 1)
		assert.False(t, rep.GrokAudit[0].Valid)
		assert.Equal(t, "critical", rep.GrokAudit[0].Risk)
		assert.Contains(t, rep.GrokAudit[0].CompileError, "exceeds audit cap")
		assert.NotEmpty(t, rep.GrokAudit[0].Warnings)

		// DebugRunPipeline must also reject immediately without compiling the bomb.
		startRun := time.Now()
		dbg := DebugRunPipeline(PipelineDebugRequest{
			Script: bombScript,
			Input:  PipelineInput{Fields: map[string]any{"message": "alpha"}},
		})
		assert.Less(t, time.Since(startRun), 2*time.Second)
		assert.False(t, dbg.OK)
		assert.Contains(t, dbg.Error, "exceeds audit cap")
	})

	t.Run("3c_mcp_cumulative_push_log_cap", func(t *testing.T) {
		srv := NewFullMCPServer(FullMCPOptions{})
		script := `i = 0
while i < 300 {
    push_log({"fields": {"n": i}})
    i += 1
}
`
		resp := callMCPRPC(t, srv, map[string]any{
			"jsonrpc": "2.0",
			"id":      302,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "platypus_run_trace",
				"arguments": map[string]any{
					"profile": "arbiter",
					"script":  script,
					"input":   map[string]any{},
				},
			},
		})
		res, isErr := decodeToolPayload[mcp.RunTraceResult](t, resp)
		assert.False(t, isErr)
		require.True(t, res.OK, "err=%s", res.Error)
		logs, ok := res.Output["push_logs"].([]any)
		require.True(t, ok)
		assert.Len(t, logs, maxCapturedPushLogs)
		assert.Equal(t, true, res.Output["push_logs_truncated"])
	})

	t.Run("3d_arbiter_debug_trigger_cap", func(t *testing.T) {
		script := `i = 0
while i < 320 {
    trigger(result=i, status="info")
    i += 1
}
`
		res := DebugRunArbiter(ArbiterDebugRequest{Script: script})
		require.True(t, res.OK, "err=%s", res.Error)
		assert.Len(t, res.Triggers, maxCapturedTriggers)
		assert.True(t, res.TriggersTruncated)
	})
}

// Defect #4: DebugBatchCompare input cloning preserves >2,048 keys with NO "__truncated__" key injection.
func TestRegression_Defect4_BatchCompareLargeInputNoTruncation(t *testing.T) {
	fields := make(map[string]any, 2500)
	for i := 0; i < 2500; i++ {
		fields[fmt.Sprintf("k_%04d", i)] = fmt.Sprintf("v_%04d", i)
	}
	script := `add_key(tail_ok, k_2499 == "v_2499")
add_key(has_trunc, pt_kvs_get("__truncated__") != nil)
`
	batch := DebugBatchCompare(BatchCompareRequest{
		Profile:              "pipeline",
		OldScript:            script,
		NewScript:            script,
		DisableStatusMapping: true,
		Inputs:               []PipelineInput{{Fields: fields}},
	})
	require.True(t, batch.OK, "err=%s", batch.Error)
	assert.Equal(t, 1, batch.Matches)
	assert.Equal(t, 0, batch.Mismatches)

	// Verify directly via DebugRunPipeline on cloned input that key 2499 exists and __truncated__ does NOT.
	single := DebugRunPipeline(PipelineDebugRequest{
		Script:               script,
		Input:                clonePipelineInput(PipelineInput{Fields: fields}),
		DisableStatusMapping: true,
	})
	require.True(t, single.OK, "err=%s", single.Error)
	assert.Equal(t, true, single.Fields["tail_ok"])
	assert.Equal(t, false, single.Fields["has_trunc"])
}

// Defect #5: Strict VM-vs-VM error diffing, companion use() Grok audit + Wave 1 ABI propagation, SubPoint Category.
func TestRegression_Defect5_CompareErrorsCompanionUseAndSubPointCategory(t *testing.T) {
	t.Run("5a_different_runtime_errors_mismatch", func(t *testing.T) {
		fuelBomb := `i = 0; while true { i += 1 }`
		memBomb := `s = "aaaaaaaaaa"; i = 0; while i < 30 { s = s + s; i += 1 }`

		res := DebugRunPipeline(PipelineDebugRequest{
			Script:         fuelBomb,
			CompareScript:  memBomb,
			Fuel:           500,
			MaxStringBytes: 4096,
		})
		require.NotNil(t, res.ScriptCompare)
		assert.False(t, res.ScriptCompare.Matched, "fuel exhausted vs memory limit exceeded must NOT match")
		require.NotEmpty(t, res.ScriptCompare.Diffs)
		assert.Equal(t, "error", res.ScriptCompare.Diffs[0].Scope)

		batch := DebugBatchCompare(BatchCompareRequest{
			Profile:        "arbiter",
			OldScript:      fuelBomb,
			NewScript:      memBomb,
			Fuel:           500,
			MaxStringBytes: 4096,
		})
		require.True(t, batch.OK)
		assert.Equal(t, 1, batch.Mismatches)
		assert.False(t, batch.Cases[0].Compare.Matched)
	})

	t.Run("5b_companion_use_grok_audit_and_wave1_abi_propagation", func(t *testing.T) {
		mainSrc := `use("child.p")`
		childSrc := `v = missing ?? "fallback"
add_key(from_child, v)
grok(_, "%{IPV6:ip} %{DATA:a} %{DATA:b} %{DATA:c}")
`
		rep := InspectPipeline(InspectRequest{
			Name:    "main.p",
			Script:  mainSrc,
			Scripts: map[string]string{"child.p": childSrc},
		})
		require.True(t, rep.OK, "diags=%+v", rep.Diagnostics)
		assert.Equal(t, 2, rep.MinLanguageABI, "Wave 1 child script must propagate MinLanguageABI=2")
		require.Len(t, rep.GrokAudit, 1)
		assert.Equal(t, "child.p", rep.GrokAudit[0].Script)
		assert.Contains(t, []string{"high", "critical"}, rep.GrokAudit[0].Risk)

		dbg := DebugRunPipeline(PipelineDebugRequest{
			Name:                 "main.p",
			Script:               mainSrc,
			Scripts:              map[string]string{"child.p": childSrc},
			Input:                PipelineInput{Fields: map[string]any{"message": "test"}},
			CompareLegacy:        true,
			DisableStatusMapping: true,
		})
		require.True(t, dbg.OK, "err=%s", dbg.Error)
		assert.Equal(t, "fallback", dbg.Fields["from_child"])
		require.NotNil(t, dbg.LegacyCompare)
		assert.Contains(t, dbg.LegacyCompare.SkippedReason, "Wave 1")
	})

	t.Run("5c_subpoint_category_captured_and_compared", func(t *testing.T) {
		oldSrc := `create_point("ev", tags={}, fields={"a": 1}, category="logging")`
		newSrc := `create_point("ev", tags={}, fields={"a": 1}, category="metric")`

		res := DebugRunPipeline(PipelineDebugRequest{
			Script:               oldSrc,
			CompareScript:        newSrc,
			DisableStatusMapping: true,
		})
		require.True(t, res.OK, "err=%s", res.Error)
		require.Len(t, res.SubPoints, 1)
		assert.Equal(t, "logging", res.SubPoints[0].Category)
		require.NotNil(t, res.ScriptCompare)
		assert.False(t, res.ScriptCompare.Matched, "different sub-point categories must produce diff")
		require.NotEmpty(t, res.ScriptCompare.Diffs)
		assert.Equal(t, "sub_point", res.ScriptCompare.Diffs[0].Scope)
	})
}

// Defect #6: Playground DefaultFuel / MaxStringBytes / DefaultMaxSteps enforced on /api/debug/*.
func TestRegression_Defect6_PlaygroundLimitsEnforcedOnDebugEndpoints(t *testing.T) {
	pgSrv, err := NewFullPlaygroundServer(PlaygroundOptions{
		DefaultFuel:     250,
		MaxStringBytes:  1024,
		DefaultMaxSteps: 12,
	})
	require.NoError(t, err)
	ts := httptest.NewServer(pgSrv.Handler())
	defer ts.Close()

	// Caller omits fuel -> gets configured 250; caller tries fuel=999999 -> clamped to 250!
	for _, body := range []string{
		`{"script":"i = 0; while i < 500 { i += 1 }"}`,
		`{"script":"i = 0; while i < 500 { i += 1 }","fuel":999999}`,
	} {
		resp, err := http.Post(ts.URL+"/api/debug/pipeline", "application/json", strings.NewReader(body))
		require.NoError(t, err)
		var res PipelineDebugResult
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&res))
		_ = resp.Body.Close()
		assert.False(t, res.OK)
		assert.Equal(t, int64(250), res.FuelLimit)
		assert.Contains(t, res.Error, "fuel exhausted")
	}

	// Configured DefaultMaxSteps=12 truncates trace even if caller requests max_steps=5000.
	resp, err := http.Post(ts.URL+"/api/debug/arbiter", "application/json", strings.NewReader(`{"script":"i = 0; while i < 40 { i += 1 }","max_steps":5000,"capture_trace":true}`))
	require.NoError(t, err)
	var arbRes ArbiterDebugResult
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&arbRes))
	_ = resp.Body.Close()
	require.True(t, arbRes.OK, "err=%s", arbRes.Error)
	assert.True(t, arbRes.TraceTruncated)
	require.NotNil(t, arbRes.Trace)
	assert.Len(t, arbRes.Trace.Steps, 12)
}

// Defect #7: Deterministic pt_kvs_keys, raw composite pt_kvs_set/get, persistent create_point,
// AllowOutboundNetwork for Arbiter HTTP, and deterministic dql_timerange_get in MCP oracle diff.
func TestRegression_Defect7_MCPPointAndArbiterFidelity(t *testing.T) {
	srv := NewFullMCPServer(FullMCPOptions{})

	t.Run("7a_deterministic_pt_kvs_keys_oracle_parity", func(t *testing.T) {
		script := `keys = pt_kvs_keys()
add_key(all_keys, keys)
`
		in := map[string]any{"z": "1", "a": "2", "m": "3", "b": "4", "k": "5"}
		for run := 0; run < 5; run++ {
			resp := callMCPRPC(t, srv, map[string]any{
				"jsonrpc": "2.0",
				"id":      701 + run,
				"method":  "tools/call",
				"params": map[string]any{
					"name": "platypus_oracle_diff",
					"arguments": map[string]any{
						"profile": "pipeline",
						"script":  script,
						"inputs":  []map[string]any{in},
					},
				},
			})
			res, isErr := decodeToolPayload[mcp.OracleDiffResult](t, resp)
			assert.False(t, isErr)
			require.True(t, res.OK, "err=%s", res.Error)
			assert.Equal(t, 0, res.Mismatches, "run %d cases: %+v", run, res.Cases)
		}
	})

	t.Run("7b_raw_composite_pt_kvs_set_and_get", func(t *testing.T) {
		script := `pt_kvs_set("meta_map", {"a": 1, "b": "hi"}, raw=true)
got = pt_kvs_get("meta_map", raw=true)
add_key(got_type, value_type(got))
add_key(got_a, got["a"])
`
		resp := callMCPRPC(t, srv, map[string]any{
			"jsonrpc": "2.0",
			"id":      710,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "platypus_run_trace",
				"arguments": map[string]any{
					"profile": "pipeline",
					"script":  script,
					"input":   map[string]any{"message": "raw test"},
				},
			},
		})
		res, isErr := decodeToolPayload[mcp.RunTraceResult](t, resp)
		assert.False(t, isErr)
		require.True(t, res.OK, "err=%s", res.Error)
		assert.Equal(t, "map", res.Output["got_type"])
		assert.Equal(t, float64(1), res.Output["got_a"])
	})

	t.Run("7c_persistent_create_point_cap", func(t *testing.T) {
		script := `i = 0
while i < 4100 {
    create_point("ev", {}, {"n": i})
    i += 1
}
`
		resp := callMCPRPC(t, srv, map[string]any{
			"jsonrpc": "2.0",
			"id":      715,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "platypus_run_trace",
				"arguments": map[string]any{
					"profile": "pipeline",
					"script":  script,
					"input":   map[string]any{"message": "subpoint cap"},
					"fuel":    200000,
				},
			},
		})
		res, isErr := decodeToolPayload[mcp.RunTraceResult](t, resp)
		assert.True(t, isErr, "MCP tool envelope marks runtime error with isError=true")
		assert.False(t, res.OK, "4100 create_point calls must trip persistent 4096 sub-point limit")
		assert.Contains(t, res.Error, "4096")
	})

	t.Run("7d_allow_outbound_network_arbiter_http", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("pong"))
		}))
		defer ts.Close()

		netSrv := NewFullMCPServer(FullMCPOptions{AllowOutboundNetwork: true})
		resp := callMCPRPC(t, netSrv, map[string]any{
			"jsonrpc": "2.0",
			"id":      720,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "platypus_run_trace",
				"arguments": map[string]any{
					"profile": "arbiter",
					"script":  `r = http_request("GET", "` + ts.URL + `"); printf("%v:%v", r["status_code"], r["body"])`,
					"input":   map[string]any{},
				},
			},
		})
		res, isErr := decodeToolPayload[mcp.RunTraceResult](t, resp)
		assert.False(t, isErr)
		require.True(t, res.OK, "err=%s", res.Error)
		assert.Equal(t, []string{"200:pong"}, res.Stdout)
	})

	t.Run("7e_deterministic_dql_timerange_get_oracle_parity", func(t *testing.T) {
		script := `tr = dql_timerange_get()
trigger(result=tr[1] - tr[0], status="info", related_data={"start": tr[0], "end": tr[1]})
`
		resp := callMCPRPC(t, srv, map[string]any{
			"jsonrpc": "2.0",
			"id":      730,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "platypus_oracle_diff",
				"arguments": map[string]any{
					"profile": "arbiter",
					"script":  script,
					"inputs":  []map[string]any{{}},
				},
			},
		})
		res, isErr := decodeToolPayload[mcp.OracleDiffResult](t, resp)
		assert.False(t, isErr)
		require.True(t, res.OK, "err=%s", res.Error)
		assert.Equal(t, 1, res.Matches)
		assert.Equal(t, 0, res.Mismatches, "cases: %+v", res.Cases)
	})
}

// Defect #8: fn add_pattern scope isolation, dynamic extra_patterns in Arbiter, and ExtraPatterns execution parity.
func TestRegression_Defect8_GrokAuditScopeDynamicAndExtraPatterns(t *testing.T) {
	t.Run("8a_fn_does_not_inherit_top_level_add_pattern", func(t *testing.T) {
		src := `add_pattern("TOP_ONLY", "[a-z]+")
fn parse_line() {
    grok(_, "^%{TOP_ONLY:tok}$")
}
grok(_, "^%{TOP_ONLY:outer}$")
`
		rep := InspectPipeline(InspectRequest{Script: src})
		require.Len(t, rep.GrokAudit, 2)
		// Entry 0 inside fn: TOP_ONLY is NOT inherited -> invalid!
		assert.False(t, rep.GrokAudit[0].Valid)
		assert.Equal(t, 3, rep.GrokAudit[0].Line)
		// Entry 1 at top-level: TOP_ONLY IS visible -> valid!
		assert.True(t, rep.GrokAudit[1].Valid)
		assert.Equal(t, 5, rep.GrokAudit[1].Line)
	})

	t.Run("8b_arbiter_dynamic_extra_patterns_not_high_risk", func(t *testing.T) {
		src := `pats = {"DYN_TOK": "tok-[0-9]+"}
m, ok = grok("tok-123", "^%{DYN_TOK:t}$", extra_patterns=pats)
`
		rep := InspectArbiter(InspectRequest{Script: src})
		require.True(t, rep.OK, "diags=%+v", rep.Diagnostics)
		require.Len(t, rep.GrokAudit, 1)
		assert.True(t, rep.GrokAudit[0].DynamicExtraPatterns)
		assert.True(t, rep.GrokAudit[0].Valid)
		assert.Equal(t, "low", rep.GrokAudit[0].Risk)
		assert.Empty(t, rep.GrokAudit[0].CompileError)
		assert.NotEmpty(t, rep.GrokAudit[0].Warnings)
	})

	t.Run("8c_extra_patterns_honored_in_inspect_and_debug_run", func(t *testing.T) {
		extra := map[string]string{"ORDER_ID": "ord-[0-9]+"}

		// Pipeline Inspect + DebugRun (VM + Legacy)
		pRep := InspectPipeline(InspectRequest{
			Script:        `grok(_, "^%{ORDER_ID:oid}$")`,
			ExtraPatterns: extra,
		})
		require.True(t, pRep.OK, "diags=%+v", pRep.Diagnostics)

		pDbg := DebugRunPipeline(PipelineDebugRequest{
			Script:               `grok(_, "^%{ORDER_ID:oid}$")`,
			ExtraPatterns:        extra,
			Input:                PipelineInput{Fields: map[string]any{"message": "ord-9876"}},
			CompareLegacy:        true,
			DisableStatusMapping: true,
		})
		require.True(t, pDbg.OK, "err=%s", pDbg.Error)
		assert.Equal(t, "ord-9876", pDbg.Fields["oid"])
		require.NotNil(t, pDbg.LegacyCompare)
		assert.True(t, pDbg.LegacyCompare.ParityOK, "diffs=%+v legErr=%s", pDbg.LegacyCompare.Diffs, pDbg.LegacyCompare.LegacyError)

		// Arbiter Inspect + DebugRun (VM + Legacy)
		aRep := InspectArbiter(InspectRequest{
			Script:        `m, ok = grok("ord-9876", "^%{ORDER_ID:oid}$"); if ok { trigger(result=m["oid"], status="info") }`,
			ExtraPatterns: extra,
		})
		require.True(t, aRep.OK, "diags=%+v", aRep.Diagnostics)

		aDbg := DebugRunArbiter(ArbiterDebugRequest{
			Script:        `m, ok = grok("ord-9876", "^%{ORDER_ID:oid}$"); if ok { trigger(result=m["oid"], status="info") }`,
			ExtraPatterns: extra,
			CompareLegacy: true,
		})
		require.True(t, aDbg.OK, "err=%s", aDbg.Error)
		require.Len(t, aDbg.Triggers, 1)
		assert.Equal(t, "ord-9876", aDbg.Triggers[0].Result)
		require.NotNil(t, aDbg.LegacyCompare)
		assert.True(t, aDbg.LegacyCompare.ParityOK, "diffs=%+v legErr=%s", aDbg.LegacyCompare.Diffs, aDbg.LegacyCompare.LegacyError)
	})
}

// Defect #10: TraceTruncated surfaced even when CaptureTrace == false, and full FuelUsed when MaxSteps omitted.
func TestRegression_Defect10_TraceTruncatedAlwaysSurfaced(t *testing.T) {
	loopScript := `i = 0
while i < 60 {
    i += 1
}
`
	pRes := DebugRunPipeline(PipelineDebugRequest{
		Script:       loopScript,
		MaxSteps:     10,
		CaptureTrace: false,
	})
	require.True(t, pRes.OK, "err=%s", pRes.Error)
	assert.Nil(t, pRes.Trace)
	assert.True(t, pRes.TraceTruncated)

	aRes := DebugRunArbiter(ArbiterDebugRequest{
		Script:       loopScript,
		MaxSteps:     10,
		CaptureTrace: false,
	})
	require.True(t, aRes.OK, "err=%s", aRes.Error)
	assert.Nil(t, aRes.Trace)
	assert.True(t, aRes.TraceTruncated)

	// When CaptureTrace == false and MaxSteps == 0, a 1500-iteration loop (~3000 line
	// steps, beyond DefaultMaxSteps=2000) gets full FuelUsed without premature truncation.
	biggerLoop := `i = 0
while i < 1500 {
    i += 1
}
`
	fullRes := DebugRunArbiter(ArbiterDebugRequest{
		Script:       biggerLoop,
		CaptureTrace: false,
	})
	require.True(t, fullRes.OK, "err=%s", fullRes.Error)
	assert.False(t, fullRes.TraceTruncated)
	assert.GreaterOrEqual(t, fullRes.FuelUsed, int64(1500))
	assert.Greater(t, fullRes.FuelUsed, aRes.FuelUsed)
}

// Defect #11: Empty string literal grok(_, "") reported in GrokAudit instead of silently skipped.
func TestRegression_Defect11_EmptyLiteralGrokReported(t *testing.T) {
	rep := InspectPipeline(InspectRequest{
		Script: `grok(_, "")`,
	})
	require.Len(t, rep.GrokAudit, 1)
	assert.False(t, rep.GrokAudit[0].Valid)
	assert.Equal(t, "pattern must not be empty", rep.GrokAudit[0].CompileError)
	assert.Equal(t, "high", rep.GrokAudit[0].Risk)
}

// Defect #12: default_time_with_fmt fallback doc accuracy.
func TestRegression_Defect12_DefaultTimeWithFmtDocAccurate(t *testing.T) {
	docs := FullBuiltinDocs()
	var found *mcp.BuiltinDoc
	for i := range docs {
		if docs[i].Name == "default_time_with_fmt" && docs[i].Profile == "pipeline" {
			found = &docs[i]
			break
		}
	}
	require.NotNil(t, found)
	assert.Contains(t, strings.ToLower(found.Description), "nanosecond")
	assert.Contains(t, found.Description, "int64")
}
