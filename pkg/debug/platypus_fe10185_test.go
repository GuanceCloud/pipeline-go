// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package debug

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/platypus/pkg/inspect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDebugAndInspectHardening_FE10185(t *testing.T) {
	wave1True := true

	t.Run("wave1_fn_named_args_in_debug_pipeline_and_arbiter", func(t *testing.T) {
		pipeSrc := `
fn score(base int, mul int = 2, bonus int = 1) -> int {
    return base * mul + bonus
}
fn label(prefix str, env str = "prod", suffix str = "ok") -> str {
    return prefix + ":" + env + ":" + suffix
}
add_key(s, score(bonus=7, base=10))
create_point(
    name=label(suffix="cpu", prefix="host"),
    tags={"env": label(prefix="t")},
    fields={"v": score(bonus=5, base=20)}
)
`
		pRes := DebugRunPipeline(PipelineDebugRequest{
			Script: pipeSrc,
			Wave1:  &wave1True,
			Input: PipelineInput{
				Measurement: "logs",
				Category:    point.Logging,
				Fields:      map[string]any{"message": "hi"},
			},
			CaptureTrace: true,
		})
		require.True(t, pRes.OK, "err=%s", pRes.Error)
		assert.Equal(t, int64(27), pRes.Fields["s"])
		require.Len(t, pRes.SubPoints, 1)
		assert.Equal(t, "host:prod:cpu", pRes.SubPoints[0].Measurement)
		assert.Equal(t, "t:prod:ok", pRes.SubPoints[0].Tags["env"])
		assert.Equal(t, int64(45), pRes.SubPoints[0].Fields["v"])

		arbSrc := `
fn calc(base int, mul int = 2, bonus int = 5) -> int {
    return base * mul + bonus
}
setopt(trigger_keepalive=calc(bonus=15, base=30))
trigger(result=calc(bonus=7, base=12), status="high")
`
		aRes := DebugRunArbiter(ArbiterDebugRequest{
			Script:       arbSrc,
			Wave1:        &wave1True,
			CaptureTrace: true,
		})
		require.True(t, aRes.OK, "err=%s", aRes.Error)
		require.NotNil(t, aRes.Options)
		assert.Equal(t, 75, aRes.Options.GetTriggerKeepalive())
		require.Len(t, aRes.Triggers, 1)
		assert.Equal(t, int64(31), aRes.Triggers[0].Result)
	})

	t.Run("hardened_oracle_diff_metadata_and_errors", func(t *testing.T) {
		eng := NewFullEngine(FullEngineOptions{})

		// 1. Tag vs field mismatch detected with MismatchReasons.
		tagVsField := eng.OracleDiff(inspect.OracleDiffRequest{
			OldScript: `add_key(env, "prod")`,
			NewScript: `set_tag(env, "prod")`,
			Profile:   "pipeline",
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, tagVsField.OK, "err=%s", tagVsField.Error)
		assert.Equal(t, 0, tagVsField.Matches)
		assert.Equal(t, 1, tagVsField.Mismatches)
		require.Len(t, tagVsField.Cases, 1)
		assert.False(t, tagVsField.Cases[0].Matched)
		assert.Contains(t, tagVsField.Cases[0].MismatchReasons, "tags mismatch")

		// 2. Measurement mismatch detected.
		measDiff := eng.OracleDiff(inspect.OracleDiffRequest{
			OldScript: `set_measurement("cpu")`,
			NewScript: `set_measurement("mem")`,
			Profile:   "pipeline",
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, measDiff.OK, "err=%s", measDiff.Error)
		assert.Equal(t, 1, measDiff.Mismatches)
		assert.False(t, measDiff.Cases[0].Matched)

		// 3. Drop mismatch detected.
		dropDiff := eng.OracleDiff(inspect.OracleDiffRequest{
			OldScript: `drop()`,
			NewScript: `add_key(a, 1)`,
			Profile:   "pipeline",
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, dropDiff.OK, "err=%s", dropDiff.Error)
		assert.Equal(t, 1, dropDiff.Mismatches)
		assert.False(t, dropDiff.Cases[0].Matched)

		// 4. Different runtime errors never match.
		errDiff := eng.OracleDiff(inspect.OracleDiffRequest{
			OldScript: `z = 0; x = 1 / z`,
			NewScript: `while true {}`,
			Profile:   "arbiter",
			Wave1:     &wave1True,
			Fuel:      100,
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, errDiff.OK, "err=%s", errDiff.Error)
		assert.Equal(t, 0, errDiff.Matches)
		assert.Equal(t, 1, errDiff.Mismatches)
		assert.Contains(t, errDiff.Cases[0].MismatchReasons, "error mismatch")

		// 5. Equivalent Wave 1 named-arg vs positional-arg scripts match cleanly.
		waveMatch := eng.OracleDiff(inspect.OracleDiffRequest{
			OldScript: `
fn add_scaled(a int, b int = 2, c int = 1) -> int { return a * b + c }
add_key(v, add_scaled(10, 2, 7))
`,
			NewScript: `
fn add_scaled(a int, b int = 2, c int = 1) -> int { return a * b + c }
add_key(v, add_scaled(c=7, a=10))
`,
			Profile: "pipeline",
			Wave1:   &wave1True,
			Inputs:  []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, waveMatch.OK, "err=%s", waveMatch.Error)
		assert.Equal(t, 1, waveMatch.Matches)
		assert.Equal(t, 0, waveMatch.Mismatches)
	})

	t.Run("run_trace_context_cancellation_engine_and_playground", func(t *testing.T) {
		eng := NewFullEngine(FullEngineOptions{})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		res := eng.RunTraceContext(ctx, inspect.RunTraceRequest{
			Script:  `while true {}`,
			Profile: "arbiter",
			Wave1:   &wave1True,
			Fuel:    100000,
		})
		assert.False(t, res.OK)
		assert.Equal(t, int64(0), res.FuelUsed)
		assert.Contains(t, res.Error, "canceled")

		// Playground HTTP /api/run propagates request context cancellation.
		srv, err := NewFullPlaygroundServer(PlaygroundOptions{Addr: "127.0.0.1:0"})
		require.NoError(t, err)
		body := mustMarshalRaw(t, inspect.RunTraceRequest{
			Script:  `while true {}`,
			Profile: "arbiter",
			Wave1:   &wave1True,
			Fuel:    100000,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/run", bytes.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)

		var httpRes inspect.RunTraceResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &httpRes))
		assert.False(t, httpRes.OK)
		assert.Equal(t, int64(0), httpRes.FuelUsed)
		assert.Contains(t, httpRes.Error, "canceled")
	})

	t.Run("deep_copy_map_decoupled_from_sanitize", func(t *testing.T) {
		// Direct inspect.DeepCopyMap preserves >2,000 items, >20 depth, and NaN/Inf.
		items := make([]any, 2050)
		for i := range items {
			items[i] = int64(i)
		}
		deep := map[string]any{}
		cur := deep
		for i := 0; i < 20; i++ {
			nxt := map[string]any{}
			cur["n"] = nxt
			cur = nxt
		}
		cur["leaf"] = "intact"
		orig := map[string]any{
			"items": items,
			"deep":  deep,
			"nan":   math.NaN(),
			"pinf":  math.Inf(1),
		}
		cp := inspect.DeepCopyMap(orig)
		cpItems, ok := cp["items"].([]any)
		require.True(t, ok)
		require.Len(t, cpItems, 2050)
		assert.Equal(t, int64(2049), cpItems[2049])
		assert.True(t, math.IsNaN(cp["nan"].(float64)))
		assert.True(t, math.IsInf(cp["pinf"].(float64), 1))

		// End-to-end FullEngine RunTrace sees all 2,050 items in Pipeline & Arbiter.
		eng := NewFullEngine(FullEngineOptions{})
		pipeRun := eng.RunTrace(inspect.RunTraceRequest{
			Script:  `add_key(n, len(items))`,
			Profile: "pipeline",
			Wave1:   &wave1True,
			Input:   mustMarshalRaw(t, map[string]any{"items": items}),
		})
		require.True(t, pipeRun.OK, "err=%s", pipeRun.Error)
		assert.Equal(t, int64(2050), pipeRun.Output["n"])

		rows := make([]any, 2050)
		for i := range rows {
			rows[i] = map[string]any{"columns": map[string]any{"v": int64(i)}}
		}
		arbRun := eng.RunTrace(inspect.RunTraceRequest{
			Script: `
resp = dql("L::re(.*):(v) [5m]")
vals = dql_series_get(resp, "v")
trigger(result=len(vals[0]), status="info")
`,
			Profile: "arbiter",
			Wave1:   &wave1True,
			Input: mustMarshalRaw(t, map[string]any{
				"dql_mocks": map[string]any{
					"*": map[string]any{
						"status_code": 200,
						"series":      []any{rows},
					},
				},
			}),
		})
		require.True(t, arbRun.OK, "err=%s", arbRun.Error)
		require.Len(t, arbRun.Triggers, 1)
		assert.Equal(t, int64(2050), arbRun.Triggers[0]["result"])
	})

	t.Run("truncated_trace_preserves_accurate_fuel_used", func(t *testing.T) {
		pipeLoop := `
s = 0
for i = 0; i < 80; i += 1 {
    s += i
}
add_key(s, s)
`
		fullPipe := DebugRunPipeline(PipelineDebugRequest{
			Script:       pipeLoop,
			Wave1:        &wave1True,
			Fuel:         10000,
			MaxSteps:     2000,
			CaptureTrace: true,
		})
		require.True(t, fullPipe.OK, "err=%s", fullPipe.Error)
		require.Greater(t, fullPipe.FuelUsed, int64(0))

		truncPipe := DebugRunPipeline(PipelineDebugRequest{
			Script:       pipeLoop,
			Wave1:        &wave1True,
			Fuel:         10000,
			MaxSteps:     1,
			CaptureTrace: true,
		})
		require.True(t, truncPipe.OK, "err=%s", truncPipe.Error)
		assert.True(t, truncPipe.TraceTruncated)
		assert.Equal(t, fullPipe.FuelUsed, truncPipe.FuelUsed)

		arbLoop := `
s = 0
for i = 0; i < 80; i += 1 {
    s += i
}
trigger(result=s, status="info")
`
		fullArb := DebugRunArbiter(ArbiterDebugRequest{
			Script:       arbLoop,
			Wave1:        &wave1True,
			Fuel:         10000,
			MaxSteps:     2000,
			CaptureTrace: true,
		})
		require.True(t, fullArb.OK, "err=%s", fullArb.Error)
		require.Greater(t, fullArb.FuelUsed, int64(0))

		truncArb := DebugRunArbiter(ArbiterDebugRequest{
			Script:       arbLoop,
			Wave1:        &wave1True,
			Fuel:         10000,
			MaxSteps:     1,
			CaptureTrace: true,
		})
		require.True(t, truncArb.OK, "err=%s", truncArb.Error)
		assert.True(t, truncArb.TraceTruncated)
		assert.Equal(t, fullArb.FuelUsed, truncArb.FuelUsed)
	})
}
