// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	arbfuncs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	dffunc "github.com/GuanceCloud/pipeline-go/pkg/arbiter/df-func"
	"github.com/GuanceCloud/platypus/pkg/mcp"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Round-2 Bug #1: Re-entrant MCP Pipeline builtin (Tier-2 create_point evaluating
// a Wave 1 fn that calls Tier-1 set_tag) must NOT deadlock and must preserve mutations.
func TestRound2_Bug1_MCPPipelineReentrantNoDeadlock(t *testing.T) {
	srv := NewFullMCPServer(FullMCPOptions{})
	script := `fn side_effect(x str) -> str {
    set_tag(inside_fn, "yes")
    return x + "-tagged"
}
create_point("child", {}, {"k": side_effect("hello")})
`
	done := make(chan mcp.RPCResponse, 1)
	go func() {
		done <- callMCPRPC(t, srv, map[string]any{
			"jsonrpc": "2.0",
			"id":      2001,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "platypus_run_trace",
				"arguments": map[string]any{
					"profile": "pipeline",
					"script":  script,
					"input":   map[string]any{"message": "reentrant"},
				},
			},
		})
	}()

	select {
	case resp := <-done:
		res, isErr := decodeToolPayload[mcp.RunTraceResult](t, resp)
		assert.False(t, isErr)
		require.True(t, res.OK, "err=%s", res.Error)
		assert.Equal(t, "yes", res.Output["inside_fn"])
		assert.Equal(t, "yes", res.Tags["inside_fn"])
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: MCP Pipeline re-entrant create_point -> fn -> set_tag did not finish within 5s")
	}
}

// Round-2 Bug #2: normalizeJSONNumbers must never mutate caller-owned maps/slices
// in place; 16 goroutines sharing an immutable PipelineInput must be 100% race-free.
func TestRound2_Bug2_NormalizeJSONNumbersConcurrentNoRace(t *testing.T) {
	sharedNested := map[string]any{
		"code":   json.Number("500"),
		"ratio":  json.Number("1.5"),
		"nested": map[string]any{"count": json.Number("42")},
		"items":  []any{json.Number("1"), json.Number("2"), map[string]any{"id": json.Number("9")}},
	}
	sharedInput := PipelineInput{
		Measurement: "http_log",
		Tags:        map[string]string{"env": "prod"},
		Fields: map[string]any{
			"message": "err",
			"status":  json.Number("503"),
			"meta":    sharedNested,
		},
	}

	script := `add_key(status_type, value_type(status))
strfmt(status_str, "%d", status)
`
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			res := DebugRunPipeline(PipelineDebugRequest{
				Script:               script,
				Input:                sharedInput,
				DisableStatusMapping: true,
			})
			assert.True(t, res.OK, "goroutine %d err=%s", id, res.Error)
			assert.Equal(t, "int", res.Fields["status_type"])
			assert.Equal(t, "503", res.Fields["status_str"])

			batch := DebugBatchCompare(BatchCompareRequest{
				Profile:              "pipeline",
				OldScript:            script,
				NewScript:            script,
				DisableStatusMapping: true,
				Inputs:               []PipelineInput{sharedInput},
			})
			assert.True(t, batch.OK, "goroutine %d batch err=%s", id, batch.Error)
			assert.Equal(t, 1, batch.Matches)
		}(g)
	}
	wg.Wait()

	// Caller's original json.Number values must remain untouched (no in-place mutation).
	_, stillNum := sharedInput.Fields["status"].(json.Number)
	assert.True(t, stillNum, "caller-owned PipelineInput.Fields must not be mutated in place")
	_, stillNestedNum := sharedNested["code"].(json.Number)
	assert.True(t, stillNestedNum, "caller-owned nested map must not be mutated in place")
}

// Round-2 Bug #3: Grok expansion bomb blocked in CompareScript & DebugBatchCompare,
// and hyphenated / dotted pattern names (P-0..P-5, A.1..A.5) caught identically.
func TestRound2_Bug3_GrokBombCompareBatchAndHyphenDotNames(t *testing.T) {
	pipeBomb := `add_pattern("P0", "(?:alpha|beta|gamma|delta|epsilon|zeta|eta|theta|iota|kappa)")
add_pattern("P1", "%{P0}%{P0}%{P0}%{P0}%{P0}")
add_pattern("P2", "%{P1}%{P1}%{P1}%{P1}%{P1}")
add_pattern("P3", "%{P2}%{P2}%{P2}%{P2}%{P2}")
add_pattern("P4", "%{P3}%{P3}%{P3}%{P3}%{P3}")
add_pattern("P5", "%{P4}%{P4}%{P4}%{P4}%{P4}")
grok(_, "%{P5:x}")
`
	arbBomb := `m, ok = grok("alpha", "%{P5:x}", extra_patterns={
    "P0": "(?:alpha|beta|gamma|delta|epsilon|zeta|eta|theta|iota|kappa)",
    "P1": "%{P0}%{P0}%{P0}%{P0}%{P0}",
    "P2": "%{P1}%{P1}%{P1}%{P1}%{P1}",
    "P3": "%{P2}%{P2}%{P2}%{P2}%{P2}",
    "P4": "%{P3}%{P3}%{P3}%{P3}%{P3}",
    "P5": "%{P4}%{P4}%{P4}%{P4}%{P4}"
})
`
	t.Run("3a_compare_script_and_batch_compare_bombs_blocked", func(t *testing.T) {
		start := time.Now()
		pRes := DebugRunPipeline(PipelineDebugRequest{
			Script:        `add_key(ok, true)`,
			CompareScript: pipeBomb,
			Input:         PipelineInput{Fields: map[string]any{"message": "alpha"}},
		})
		assert.Less(t, time.Since(start), 2*time.Second)
		require.NotNil(t, pRes.ScriptCompare)
		assert.False(t, pRes.ScriptCompare.Matched)
		assert.Contains(t, pRes.ScriptCompare.NewError, "exceeds audit cap")

		start = time.Now()
		aRes := DebugRunArbiter(ArbiterDebugRequest{
			Script:        `trigger(result=1, status="info")`,
			CompareScript: arbBomb,
		})
		assert.Less(t, time.Since(start), 2*time.Second)
		require.NotNil(t, aRes.ScriptCompare)
		assert.False(t, aRes.ScriptCompare.Matched)
		assert.Contains(t, aRes.ScriptCompare.NewError, "exceeds audit cap")

		// Pipeline DebugBatchCompare: bomb in OldScript and bomb in NewScript
		for _, pair := range [][2]string{{pipeBomb, `add_key(ok, true)`}, {`add_key(ok, true)`, pipeBomb}} {
			start = time.Now()
			bRes := DebugBatchCompare(BatchCompareRequest{
				Profile:   "pipeline",
				OldScript: pair[0],
				NewScript: pair[1],
				Inputs:    []PipelineInput{{Fields: map[string]any{"message": "alpha"}}},
			})
			assert.Less(t, time.Since(start), 2*time.Second)
			assert.False(t, bRes.OK)
			assert.Contains(t, bRes.Error, "exceeds audit cap")
		}

		// Arbiter DebugBatchCompare: bomb in OldScript and bomb in NewScript
		for _, pair := range [][2]string{{arbBomb, `trigger(result=1, status="info")`}, {`trigger(result=1, status="info")`, arbBomb}} {
			start = time.Now()
			bRes := DebugBatchCompare(BatchCompareRequest{
				Profile:   "arbiter",
				OldScript: pair[0],
				NewScript: pair[1],
			})
			assert.Less(t, time.Since(start), 2*time.Second)
			assert.False(t, bRes.OK)
			assert.Contains(t, bRes.Error, "exceeds audit cap")
		}
	})

	t.Run("3b_hyphen_and_dot_pattern_name_bombs_blocked", func(t *testing.T) {
		hyphenBomb := `add_pattern("P-0", "(?:alpha|beta|gamma|delta|epsilon|zeta|eta|theta|iota|kappa)")
add_pattern("P-1", "%{P-0}%{P-0}%{P-0}%{P-0}%{P-0}")
add_pattern("P-2", "%{P-1}%{P-1}%{P-1}%{P-1}%{P-1}")
add_pattern("P-3", "%{P-2}%{P-2}%{P-2}%{P-2}%{P-2}")
add_pattern("P-4", "%{P-3}%{P-3}%{P-3}%{P-3}%{P-3}")
add_pattern("P-5", "%{P-4}%{P-4}%{P-4}%{P-4}%{P-4}")
grok(_, "%{P-5:x}")
`
		dotBomb := `add_pattern("A.0", "(?:alpha|beta|gamma|delta|epsilon|zeta|eta|theta|iota|kappa)")
add_pattern("A.1", "%{A.0}%{A.0}%{A.0}%{A.0}%{A.0}")
add_pattern("A.2", "%{A.1}%{A.1}%{A.1}%{A.1}%{A.1}")
add_pattern("A.3", "%{A.2}%{A.2}%{A.2}%{A.2}%{A.2}")
add_pattern("A.4", "%{A.3}%{A.3}%{A.3}%{A.3}%{A.3}")
add_pattern("A.5", "%{A.4}%{A.4}%{A.4}%{A.4}%{A.4}")
grok(_, "%{A.5:x}")
`
		for name, src := range map[string]string{"hyphen": hyphenBomb, "dot": dotBomb} {
			start := time.Now()
			rep := InspectPipeline(InspectRequest{Script: src})
			assert.Less(t, time.Since(start), 2*time.Second, "%s bomb took too long", name)
			assert.False(t, rep.OK, "%s bomb must fail inspection", name)
			require.Len(t, rep.GrokAudit, 1)
			assert.False(t, rep.GrokAudit[0].Valid)
			assert.Equal(t, "critical", rep.GrokAudit[0].Risk)
			assert.Contains(t, rep.GrokAudit[0].CompileError, "exceeds audit cap")
		}
	})
}

// Round-2 Bug #4: MCP Arbiter Tier-1 printf formats maps/lists as JSON ({"a":1})
// matching Legacy in platypus_oracle_diff AND enforces boundedFormat width/output caps.
func TestRound2_Bug4_MCPArbiterPrintfParityAndBoundedFormat(t *testing.T) {
	srv := NewFullMCPServer(FullMCPOptions{})

	t.Run("json_map_formatting_and_oracle_parity", func(t *testing.T) {
		script := `printf("%v", {"a": 1})`
		runResp := callMCPRPC(t, srv, map[string]any{
			"jsonrpc": "2.0",
			"id":      2041,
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
		runRes, isErr := decodeToolPayload[mcp.RunTraceResult](t, runResp)
		assert.False(t, isErr)
		require.True(t, runRes.OK, "err=%s", runRes.Error)
		assert.Equal(t, []string{`{"a":1}`}, runRes.Stdout)

		diffResp := callMCPRPC(t, srv, map[string]any{
			"jsonrpc": "2.0",
			"id":      2042,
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
		diffRes, isErr := decodeToolPayload[mcp.OracleDiffResult](t, diffResp)
		assert.False(t, isErr)
		require.True(t, diffRes.OK, "err=%s", diffRes.Error)
		assert.Equal(t, 1, diffRes.Matches)
		assert.Equal(t, 0, diffRes.Mismatches, "cases: %+v", diffRes.Cases)
	})

	t.Run("width_guard_blocks_20mb_allocation", func(t *testing.T) {
		script := `printf("%20000000s", "x")`
		runResp := callMCPRPC(t, srv, map[string]any{
			"jsonrpc": "2.0",
			"id":      2043,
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
		runRes, isErr := decodeToolPayload[mcp.RunTraceResult](t, runResp)
		assert.True(t, isErr)
		assert.False(t, runRes.OK)
		assert.Contains(t, runRes.Error, "printf")
		assert.Contains(t, runRes.Error, "exceeds")

		diffResp := callMCPRPC(t, srv, map[string]any{
			"jsonrpc": "2.0",
			"id":      2044,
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
		diffRes, isErr := decodeToolPayload[mcp.OracleDiffResult](t, diffResp)
		assert.False(t, isErr)
		require.True(t, diffRes.OK, "err=%s", diffRes.Error)
		assert.Equal(t, 0, diffRes.Mismatches, "VM and Legacy must both reject giant width cleanly: %+v", diffRes.Cases)
	})
}

// Round-2 Bug #5: ExtraPatterns preserve :int/:float/:bool typed captures (5a),
// never shift line numbers (5b), keep Arbiter grok on Tier-1 without leaked locals (5c),
// and work consistently inside fn bodies across Audit/Inspect/DebugRun (5d).
func TestRound2_Bug5_ExtraPatternsTypedLineTier1AndFnScope(t *testing.T) {
	extra := map[string]string{
		"MY_CODE":  "%{INT:code:int}",
		"MY_RATIO": "%{NUMBER:ratio:float}",
		"MY_ENTRY": "%{MY_CODE} %{MY_RATIO}",
	}

	t.Run("5a_typed_captures_preserved_pipeline_and_arbiter", func(t *testing.T) {
		pRes := DebugRunPipeline(PipelineDebugRequest{
			Script:               `grok(_, "^%{MY_ENTRY}$")`,
			ExtraPatterns:        extra,
			Input:                PipelineInput{Fields: map[string]any{"message": "503 1.25"}},
			CompareLegacy:        true,
			DisableStatusMapping: true,
		})
		require.True(t, pRes.OK, "err=%s", pRes.Error)
		assert.Equal(t, int64(503), pRes.Fields["code"])
		assert.Equal(t, float64(1.25), pRes.Fields["ratio"])
		require.NotNil(t, pRes.LegacyCompare)
		assert.True(t, pRes.LegacyCompare.ParityOK, "diffs=%+v legErr=%s", pRes.LegacyCompare.Diffs, pRes.LegacyCompare.LegacyError)

		aRes := DebugRunArbiter(ArbiterDebugRequest{
			Script:        `m, ok = grok("503 1.25", "^%{MY_ENTRY}$"); if ok { trigger(result=m["code"], status="info", related_data={"ratio": m["ratio"], "t": value_type(m["code"])}) }`,
			ExtraPatterns: extra,
			CompareLegacy: true,
		})
		require.True(t, aRes.OK, "err=%s", aRes.Error)
		require.Len(t, aRes.Triggers, 1)
		assert.Equal(t, int64(503), aRes.Triggers[0].Result)
		assert.Equal(t, "int", aRes.Triggers[0].RelatedData["t"])
		assert.Equal(t, float64(1.25), aRes.Triggers[0].RelatedData["ratio"])
		require.NotNil(t, aRes.LegacyCompare)
		assert.True(t, aRes.LegacyCompare.ParityOK, "diffs=%+v legErr=%s", aRes.LegacyCompare.Diffs, aRes.LegacyCompare.LegacyError)
	})

	t.Run("5b_no_line_number_shift_on_diagnostics_or_trace", func(t *testing.T) {
		// Compile error on line 3 must report line 3 (not 3 + len(extra)).
		errScript := "grok(_, \"^%{MY_CODE}$\")\nadd_key(a, 1)\nunknown_builtin_xyz(1)\n"
		pRep := InspectPipeline(InspectRequest{
			Script:        errScript,
			ExtraPatterns: extra,
		})
		assert.False(t, pRep.OK)
		require.NotEmpty(t, pRep.Diagnostics)
		assert.Equal(t, 3, pRep.Diagnostics[0].Line, "diagnostic line must not be shifted by ExtraPatterns")

		// Companion bundle error on line 3 must also keep exact line 3.
		bundleRep := InspectPipeline(InspectRequest{
			Name:          "main.p",
			Script:        "use(\"child.p\")\nadd_key(x, 1)\nunknown_builtin_xyz(1)\n",
			Scripts:       map[string]string{"child.p": `grok(_, "^%{MY_CODE}$")`},
			ExtraPatterns: extra,
		})
		assert.False(t, bundleRep.OK)
		require.NotEmpty(t, bundleRep.Diagnostics)
		assert.Equal(t, 3, bundleRep.Diagnostics[0].Line)

		// ExecutionTrace first step must start on line 1 (not line 4).
		traceRes := DebugRunPipeline(PipelineDebugRequest{
			Script:               "grok(_, \"^%{MY_CODE}$\")\nadd_key(done, true)\n",
			ExtraPatterns:        extra,
			Input:                PipelineInput{Fields: map[string]any{"message": "503"}},
			CaptureTrace:         true,
			DisableStatusMapping: true,
		})
		require.True(t, traceRes.OK, "err=%s", traceRes.Error)
		require.NotNil(t, traceRes.Trace)
		require.NotEmpty(t, traceRes.Trace.Steps)
		assert.Equal(t, 1, traceRes.Trace.Steps[0].Line, "trace line must not be shifted by ExtraPatterns")
	})

	t.Run("5c_arbiter_grok_stays_tier1_with_wave1_and_no_leaked_locals", func(t *testing.T) {
		script := `src = nil
m, ok = grok(src ?? "503 1.25", "^%{MY_ENTRY}$")
if ok {
    trigger(result=m["code"], status="info")
}
`
		res := DebugRunArbiter(ArbiterDebugRequest{
			Script:         script,
			ExtraPatterns:  extra,
			CaptureTrace:   true,
			SnapshotLocals: true,
		})
		require.True(t, res.OK, "err=%s", res.Error)
		require.Len(t, res.Triggers, 1)
		assert.Equal(t, int64(503), res.Triggers[0].Result)
		require.NotNil(t, res.Trace)
		for _, step := range res.Trace.Steps {
			for k := range step.Locals {
				assert.False(t, strings.HasPrefix(k, "\x00"), "synthetic local %q leaked into trace", k)
			}
			for k := range step.LocalsDiff {
				assert.False(t, strings.HasPrefix(k, "\x00"), "synthetic local %q leaked into trace diff", k)
			}
		}
	})

	t.Run("5d_extra_patterns_consistent_inside_fn_bodies", func(t *testing.T) {
		fnScript := `fn extract() {
    grok(_, "^%{MY_CODE}$")
}
extract()
`
		rep := InspectPipeline(InspectRequest{
			Script:        fnScript,
			ExtraPatterns: extra,
		})
		require.True(t, rep.OK, "diags=%+v", rep.Diagnostics)
		require.Len(t, rep.GrokAudit, 1)
		assert.True(t, rep.GrokAudit[0].Valid)

		dbg := DebugRunPipeline(PipelineDebugRequest{
			Script:               fnScript,
			ExtraPatterns:        extra,
			Input:                PipelineInput{Fields: map[string]any{"message": "503"}},
			DisableStatusMapping: true,
		})
		require.True(t, dbg.OK, "err=%s", dbg.Error)
		assert.Equal(t, int64(503), dbg.Fields["code"])
	})
}

// Round-2 Bug #6: Trailing JSON rejection (6a), nil map sanitize budget (6b),
// unsanitized diffing past 8,191 fields (6c), and DAG + typed slice deep cloning (6d).
func TestRound2_Bug6_SanitizeAndBatchCompareEdgeCases(t *testing.T) {
	t.Run("6a_trailing_json_garbage_rejected", func(t *testing.T) {
		pgSrv, err := NewFullPlaygroundServer(PlaygroundOptions{})
		require.NoError(t, err)
		ts := httptest.NewServer(pgSrv.Handler())
		defer ts.Close()

		for _, ep := range []string{"/api/debug/pipeline", "/api/debug/arbiter", "/api/debug/compare"} {
			resp, err := http.Post(ts.URL+ep, "application/json", strings.NewReader(`{"script":"add_key(a, 1)"} GARBAGE`))
			require.NoError(t, err)
			_ = resp.Body.Close()
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "endpoint %s must reject trailing garbage", ep)
		}
	})

	t.Run("6b_nil_map_charges_sanitize_budget", func(t *testing.T) {
		var nilMap map[string]any
		many := make([]any, maxDebugSanitizeNodes+1000)
		for i := range many {
			many[i] = nilMap
		}
		res := sanitizeDebugValue(many)
		outSlice, ok := res.([]any)
		require.True(t, ok)
		assert.Less(t, len(outSlice), len(many), "typed nil maps must consume sanitize node budget")
		assert.Equal(t, "<truncated>", outSlice[len(outSlice)-1])
	})

	t.Run("6c_batch_compare_detects_diff_past_9000_fields", func(t *testing.T) {
		fields := make(map[string]any, 9000)
		for i := 0; i < 9000; i++ {
			fields[fmt.Sprintf("k_%04d", i)] = i
		}
		batch := DebugBatchCompare(BatchCompareRequest{
			Profile:              "pipeline",
			OldScript:            `add_key(k_8999, "old_val")`,
			NewScript:            `add_key(k_8999, "new_val")`,
			DisableStatusMapping: true,
			Inputs:               []PipelineInput{{Fields: fields}},
		})
		require.True(t, batch.OK, "err=%s", batch.Error)
		assert.Equal(t, 0, batch.Matches)
		assert.Equal(t, 1, batch.Mismatches)
		require.Len(t, batch.Cases, 1)
		assert.False(t, batch.Cases[0].Compare.Matched)
		require.NotEmpty(t, batch.Cases[0].Compare.Diffs)
		assert.Equal(t, "k_8999", batch.Cases[0].Compare.Diffs[0].Key)
	})

	t.Run("6d_deep_clone_dag_memo_and_typed_slices", func(t *testing.T) {
		// 16-level 4-way DAG = 4^16 paths, only 17 nodes!
		var node any = []any{"leaf"}
		for i := 0; i < 16; i++ {
			node = []any{node, node, node, node}
		}
		origInts := []int{1, 2, 3}
		origStrs := []string{"a", "b"}
		origCustomMap := map[string]int{"x": 10}
		orig := map[string]any{
			"dag":    node,
			"ints":   origInts,
			"strs":   origStrs,
			"custom": origCustomMap,
		}

		start := time.Now()
		cloned := deepCloneInputMap(orig)
		assert.Less(t, time.Since(start), 200*time.Millisecond, "DAG memoization must avoid exponential cloning")

		// Mutating cloned typed slices/maps must NEVER mutate caller originals.
		clonedInts := cloned["ints"].([]int)
		clonedInts[0] = 999
		assert.Equal(t, 1, origInts[0])

		clonedStrs := cloned["strs"].([]string)
		clonedStrs[0] = "mutated"
		assert.Equal(t, "a", origStrs[0])

		clonedCustom := cloned["custom"].(map[string]int)
		clonedCustom["x"] = 777
		assert.Equal(t, 10, origCustomMap["x"])
	})
}

type stubDFCall struct {
	reply map[string]any
}

func (s stubDFCall) Call(name string, kwargs map[string]any) map[string]any {
	out := make(map[string]any, len(s.reply)+1)
	for k, v := range s.reply {
		out[k] = v
	}
	out["called"] = name
	return out
}

var _ dffunc.DFCall = stubDFCall{}

// Round-2 Bug #7: MCP Arbiter dql_timerange_get / call_func respect injected PrivateV2
// contexts (7a), and Playground /api/run clamps client fuel/max_steps overrides (7b).
func TestRound2_Bug7_MCPInjectedContextAndPlaygroundRunClamp(t *testing.T) {
	t.Run("7a_mcp_arbiter_respects_injected_dql_and_call_func", func(t *testing.T) {
		opts := FullMCPServerOptions(FullMCPOptions{})
		reg := opts.RegistryForProfile(vm.ProfileArbiterV2)

		script := `tr = dql_timerange_get()
cf = call_func("my_fn", {"a": 1})
trigger(result=cf["called"], status="info", related_data={"start": tr[0], "end": tr[1], "val": cf["v"]})
`
		prog, err := compileArbiterProgramWithFuncs("injected.p", script, arbfuncs.Funcs, reg, parser.LanguageABIWave1, false, false)
		require.NoError(t, err)

		h := newArbiterRunHandles(arbiterRunEnvConfig{
			dqlClient: NewMockDQLClient(nil, []int64{111000, 222000}),
			dfCall:    stubDFCall{reply: map[string]any{"ok": true, "v": "injected_ok"}},
		})
		v := vm.Acquire()
		defer vm.Release(v)
		err = v.Execute(prog, vm.ExecOptions{
			Fuel:      DefaultFuel,
			PrivateV2: h.private,
		})
		require.NoError(t, err)

		trigs := h.tr.Result()
		require.Len(t, trigs, 1)
		assert.Equal(t, "my_fn", trigs[0].Result)
		assert.Equal(t, int64(111000), trigs[0].RelatedData["start"])
		assert.Equal(t, int64(222000), trigs[0].RelatedData["end"])
		assert.Equal(t, "injected_ok", trigs[0].RelatedData["val"])
	})

	t.Run("7b_playground_api_run_clamps_fuel_and_max_steps", func(t *testing.T) {
		pgSrv, err := NewFullPlaygroundServer(PlaygroundOptions{
			DefaultFuel:     200,
			DefaultMaxSteps: 8,
		})
		require.NoError(t, err)
		ts := httptest.NewServer(pgSrv.Handler())
		defer ts.Close()

		// Client requests fuel=999999 -> clamped to configured 200 -> fuel exhausted!
		resp, err := http.Post(ts.URL+"/api/run", "application/json", strings.NewReader(`{
			"profile": "arbiter",
			"wave1": true,
			"script": "i = 0; while i < 500 { i += 1 }",
			"fuel": 999999
		}`))
		require.NoError(t, err)
		var fuelRes mcp.RunTraceResult
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&fuelRes))
		_ = resp.Body.Close()
		assert.False(t, fuelRes.OK)
		assert.Contains(t, fuelRes.Error, "fuel exhausted")

		// Client requests max_steps=5000 -> clamped to configured 8!
		resp2, err := http.Post(ts.URL+"/api/run", "application/json", strings.NewReader(`{
			"profile": "arbiter",
			"wave1": true,
			"script": "i = 0; while i < 30 { i += 1 }",
			"max_steps": 5000
		}`))
		require.NoError(t, err)
		var stepRes mcp.RunTraceResult
		require.NoError(t, json.NewDecoder(resp2.Body).Decode(&stepRes))
		_ = resp2.Body.Close()
		require.True(t, stepRes.OK, "err=%s", stepRes.Error)
		require.NotNil(t, stepRes.Trace)
		assert.True(t, stepRes.Trace.Truncated)
		assert.Len(t, stepRes.Trace.Steps, 8)
	})
}
