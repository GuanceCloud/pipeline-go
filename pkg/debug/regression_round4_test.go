// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	arbfuncs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Round-4 Bug #1: Unused invalid/cyclic extra_patterns entry must NEVER suppress
// critical auditing of the main Grok pattern.
func TestRound4_Bug1_InvalidExtraPatternCannotSuppressCriticalMainPattern(t *testing.T) {
	t.Run("oversized_literal_main_pattern_with_cyclic_bad_extra", func(t *testing.T) {
		giantPat := strings.Repeat("x", 65537)
		script := `m, ok = grok("x", "` + giantPat + `", extra_patterns={"BAD": "%{BAD}"})`

		rep := InspectArbiter(InspectRequest{Script: script})
		assert.False(t, rep.OK, "oversized main pattern must fail inspection even with cyclic BAD extra_patterns")
		require.NotEmpty(t, rep.Diagnostics)
		assert.Equal(t, "grok_audit", rep.Diagnostics[0].Source)
		require.Len(t, rep.GrokAudit, 1)
		assert.False(t, rep.GrokAudit[0].Valid)
		assert.Equal(t, "critical", rep.GrokAudit[0].Risk)
		assert.Contains(t, rep.GrokAudit[0].CompileError, "exceeds limit")

		dbg := DebugRunArbiter(ArbiterDebugRequest{Script: script})
		assert.False(t, dbg.OK)
		assert.Contains(t, dbg.Error, "exceeds limit")

		direct := AnalyzeGrokPattern(giantPat, map[string]string{"BAD": "%{BAD}"})
		assert.False(t, direct.Valid)
		assert.Equal(t, "critical", direct.Risk)
	})

	t.Run("expanded_main_pattern_bomb_with_request_extra_and_cyclic_bad_extra", func(t *testing.T) {
		p0 := strings.Repeat("a", 10*1024)
		script := `m, ok = grok("x", "%{P0}%{P0}%{P0}%{P0}%{P0}%{P0}%{P0}%{P0}", extra_patterns={"BAD": "%{BAD}"})`
		extra := map[string]string{"P0": p0}

		rep := InspectArbiter(InspectRequest{
			Script:        script,
			ExtraPatterns: extra,
		})
		assert.False(t, rep.OK, "80 KiB expanded main pattern must fail inspection despite cyclic BAD extra")
		require.NotEmpty(t, rep.Diagnostics)
		assert.Equal(t, "grok_audit", rep.Diagnostics[0].Source)
		require.Len(t, rep.GrokAudit, 1)
		assert.False(t, rep.GrokAudit[0].Valid)
		assert.Equal(t, "critical", rep.GrokAudit[0].Risk)
		assert.Contains(t, rep.GrokAudit[0].CompileError, "exceeds audit cap")

		dbg := DebugRunArbiter(ArbiterDebugRequest{
			Script:        script,
			ExtraPatterns: extra,
		})
		assert.False(t, dbg.OK)
		assert.Contains(t, dbg.Error, "exceeds audit cap")
	})
}

// Round-4 Bug #2: Call-site extra_patterns overriding a leaf used by an unused
// request-level ExtraPatterns chain must be re-denormalized together and caught.
func TestRound4_Bug2_CallSiteOverrideExpandsUnusedRequestExtraPatterns(t *testing.T) {
	extra := map[string]string{
		"A": "x",
		"B": "%{A}%{A}%{A}%{A}",
		"C": "%{B}%{B}%{B}%{B}",
		"D": "%{C}%{C}%{C}%{C}",
		"E": "%{D}%{D}%{D}%{D}",
		"F": "%{E}%{E}%{E}%{E}",
		"G": "%{F}%{F}%{F}%{F}",
	}
	script := `m, ok = grok("x", "x", extra_patterns={"A": "` + strings.Repeat("a", 50) + `"})`

	start := time.Now()
	rep := InspectArbiter(InspectRequest{
		Script:        script,
		ExtraPatterns: extra,
	})
	assert.Less(t, time.Since(start), 1*time.Second)
	assert.False(t, rep.OK, "call-site override blowing up unused ExtraPatterns chain G must fail inspection")
	require.NotEmpty(t, rep.Diagnostics)
	assert.Equal(t, "grok_audit", rep.Diagnostics[0].Source)
	require.Len(t, rep.GrokAudit, 1)
	assert.False(t, rep.GrokAudit[0].Valid)
	assert.Equal(t, "critical", rep.GrokAudit[0].Risk)
	assert.Contains(t, rep.GrokAudit[0].CompileError, "exceeds audit cap")

	start = time.Now()
	dbg := DebugRunArbiter(ArbiterDebugRequest{
		Script:        script,
		ExtraPatterns: extra,
	})
	assert.Less(t, time.Since(start), 1*time.Second)
	assert.False(t, dbg.OK)
	assert.Contains(t, dbg.Error, "exceeds audit cap")
}

// Round-4 Bug #3: Unbudgeted nil elements and pre-allocation on large cyclic slices
// must remain strictly bounded in both CPU time and memory.
func TestRound4_Bug3_NilBudgetAndCyclicSlicePreallocBounded(t *testing.T) {
	shared := make([]any, 50000)
	shared[0] = shared
	root := make([]any, 500)
	for i := range root {
		root[i] = shared
	}

	start := time.Now()
	normOut := normalizeJSONNumbersValue(root)
	assert.Less(t, time.Since(start), 200*time.Millisecond, "normalizeJSONNumbersValue on 500x50000 cyclic nil slice took too long")
	assert.NotNil(t, normOut)

	start = time.Now()
	cloneOut := deepCloneInputMap(map[string]any{"bomb": root})
	assert.Less(t, time.Since(start), 200*time.Millisecond, "deepCloneInputMap on 500x50000 cyclic nil slice took too long")
	assert.NotNil(t, cloneOut["bomb"])

	start = time.Now()
	res := DebugRunPipeline(PipelineDebugRequest{
		Script:               `add_key(ok, true)`,
		Input:                PipelineInput{Fields: map[string]any{"bomb": root}},
		DisableStatusMapping: true,
	})
	assert.Less(t, time.Since(start), 200*time.Millisecond, "DebugRunPipeline on 500x50000 cyclic nil slice took too long")
	require.True(t, res.OK, "err=%s", res.Error)
	assert.Equal(t, true, res.Fields["ok"])
}

// Round-4 Bug #4: Nested typed json.Number containers ([][]json.Number,
// map[string][]json.Number, [][][]json.Number) must promote seamlessly without losing data.
func TestRound4_Bug4_NestedTypedJSONNumberContainersPreserved(t *testing.T) {
	mat2 := [][]json.Number{{"42", "99"}}
	mapSlice := map[string][]json.Number{"x": {"42", "1.5"}}
	mat3 := [][][]json.Number{{{"7"}}}

	// Via deepCloneInputMap & NewMockDQLClient
	cli := NewMockDQLClient(map[string]map[string]any{
		"*": {
			"status_code": int64(200),
			"series":      []any{},
			"mat2":        mat2,
			"map_slice":   mapSlice,
			"mat3":        mat3,
		},
	}, nil)
	resp, err := cli.Query(token.InvalidLnColPos, "L::test", "dql", 10, 0, 0, nil, false, false)
	require.NoError(t, err)
	assert.Equal(t, []any{[]any{int64(42), int64(99)}}, resp["mat2"])
	assert.Equal(t, map[string]any{"x": []any{int64(42), float64(1.5)}}, resp["map_slice"])
	assert.Equal(t, []any{[]any{[]any{int64(7)}}}, resp["mat3"])

	// Via normalizeJSONNumbersValue directly
	assert.Equal(t, []any{[]any{int64(42), int64(99)}}, normalizeJSONNumbersValue(mat2))
	assert.Equal(t, map[string]any{"x": []any{int64(42), float64(1.5)}}, normalizeJSONNumbersValue(mapSlice))
	assert.Equal(t, []any{[]any{[]any{int64(7)}}}, normalizeJSONNumbersValue(mat3))

	// Via DebugRunPipeline & DebugBatchCompare
	pipeScript := `m2 = load_json(mat2)
ms = load_json(map_slice)
m3 = load_json(mat3)
add_key(v2, m2[0][0])
add_key(vms, ms["x"][0])
add_key(v3, m3[0][0][0])
`
	pipeIn := PipelineInput{
		Fields: map[string]any{
			"mat2":      mat2,
			"map_slice": mapSlice,
			"mat3":      mat3,
		},
	}
	pRes := DebugRunPipeline(PipelineDebugRequest{
		Script:               pipeScript,
		Input:                pipeIn,
		DisableStatusMapping: true,
	})
	require.True(t, pRes.OK, "err=%s", pRes.Error)
	assert.Equal(t, `[[42,99]]`, pRes.Fields["mat2"])
	assert.Equal(t, `{"x":[42,1.5]}`, pRes.Fields["map_slice"])
	assert.Equal(t, `[[[7]]]`, pRes.Fields["mat3"])
	assert.Equal(t, float64(42), pRes.Fields["v2"])
	assert.Equal(t, float64(42), pRes.Fields["vms"])
	assert.Equal(t, float64(7), pRes.Fields["v3"])

	batchRes := DebugBatchCompare(BatchCompareRequest{
		Profile:              "pipeline",
		OldScript:            pipeScript,
		NewScript:            pipeScript,
		DisableStatusMapping: true,
		Inputs:               []PipelineInput{pipeIn},
	})
	require.True(t, batchRes.OK, "err=%s", batchRes.Error)
	assert.Equal(t, 1, batchRes.Matches)
	assert.Equal(t, 0, batchRes.Mismatches)
}

// Round-4 Bug #5: []json.Number / map[string]json.Number DAG memoization (5a)
// and deep-branch truncation never polluting shallow memo hits (5b).
func TestRound4_Bug5_JSONNumberMemoAndNoDeepTruncationMemoPollution(t *testing.T) {
	t.Run("5a_shared_json_number_slice_memoized_no_truncation", func(t *testing.T) {
		shared := make([]json.Number, 1024)
		for i := range shared {
			shared[i] = json.Number(strconv.Itoa(i))
		}
		root := make([]any, 1024)
		for i := range root {
			root[i] = shared
		}

		cli := NewMockDQLClient(map[string]map[string]any{
			"*": {"status_code": int64(200), "series": []any{}, "rows": root},
		}, nil)

		start := time.Now()
		resp, err := cli.Query(token.InvalidLnColPos, "L::test", "dql", 10, 0, 0, nil, false, false)
		require.NoError(t, err)
		assert.Less(t, time.Since(start), 100*time.Millisecond)

		rows, ok := resp["rows"].([]any)
		require.True(t, ok)
		require.Len(t, rows, 1024)
		lastRow, ok := rows[1023].([]any)
		require.True(t, ok, "rows[1023] must not be truncated, got %T", rows[1023])
		require.Len(t, lastRow, 1024)
		assert.Equal(t, int64(0), lastRow[0])
		assert.Equal(t, int64(1023), lastRow[1023])

		// Also verify normalizeJSONNumbersValue memoizes []json.Number similarly.
		start = time.Now()
		normRows := normalizeJSONNumbersValue(root).([]any)
		assert.Less(t, time.Since(start), 100*time.Millisecond)
		require.Len(t, normRows, 1024)
		assert.Equal(t, int64(1023), normRows[1023].([]any)[1023])
	})

	t.Run("5b_deep_branch_truncation_does_not_pollute_shallow_reference", func(t *testing.T) {
		target := map[string]any{
			"inner": map[string]any{"k": json.Number("77")},
		}
		// Wrap target so target itself sits at depth == maxCloneInputDepth (64)
		// and target["inner"] sits at depth 65 (> maxCloneInputDepth -> "<max-depth>").
		var deep any = target
		for i := 0; i < maxCloneInputDepth-2; i++ {
			deep = []any{deep}
		}
		// Slice guarantees index 0 (deep) is visited BEFORE index 1 (shallow).
		input := map[string]any{
			"pair": []any{deep, target},
		}

		// deepCloneInputMap
		cloned := deepCloneInputMap(input)
		pair := cloned["pair"].([]any)
		shallow, ok := pair[1].(map[string]any)
		require.True(t, ok, "shallow ref must be a map, got %T", pair[1])
		inner, ok := shallow["inner"].(map[string]any)
		require.True(t, ok, "shallow ref's inner must NOT be polluted with <max-depth>, got %#v", shallow["inner"])
		assert.Equal(t, int64(77), inner["k"])

		// normalizeJSONNumbersMap
		normed := normalizeJSONNumbersMap(input)
		normPair := normed["pair"].([]any)
		normShallow, ok := normPair[1].(map[string]any)
		require.True(t, ok)
		normInner, ok := normShallow["inner"].(map[string]any)
		require.True(t, ok, "norm shallow ref's inner must NOT be polluted with <max-depth>, got %#v", normShallow["inner"])
		assert.Equal(t, int64(77), normInner["k"])
	})
}

// Round-4 Bug #6: MCP Arbiter setopt must check injected POptions context BEFORE
// argument type validation, matching arbfuncs.FnSetopt and Legacy.
func TestRound4_Bug6_MCPSetoptChecksContextBeforeArgTypes(t *testing.T) {
	opts := FullMCPServerOptions(FullMCPOptions{})
	reg := opts.RegistryForProfile(vm.ProfileArbiterV2)

	script := `x = "bad"
setopt(x)
`
	prog, err := compileArbiterProgramWithFuncs("setopt_order.p", script, arbfuncs.Funcs, reg, parser.LanguageABIWave1, false, false)
	require.NoError(t, err)

	v := vm.Acquire()
	defer vm.Release(v)

	var execErr error
	require.NotPanics(t, func() {
		execErr = v.Execute(prog, vm.ExecOptions{
			Fuel: DefaultFuel,
			PrivateV2: map[runtimev2.TaskP]any{
				arbfuncs.POptions: (*opt.Option)(nil),
			},
		})
	})
	require.Error(t, execErr)
	assert.Contains(t, execErr.Error(), "type is unexpected", "context check must run before arg type validation")
}
