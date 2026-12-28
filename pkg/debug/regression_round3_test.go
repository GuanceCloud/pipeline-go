// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	arbfuncs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	dffunc "github.com/GuanceCloud/pipeline-go/pkg/arbiter/df-func"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/request"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Round-3 Bug #1: normalizeJSONNumbersCOW must memoize shared DAGs in O(V+E)
// (binary DAG depth=30 in < 50ms) and break self-cycles cleanly without aliasing.
func TestRound3_Bug1_NormalizeJSONNumbersDAGAndSelfCycle(t *testing.T) {
	t.Run("binary_dag_depth_30_fast", func(t *testing.T) {
		var sliceNode any = []any{json.Number("7")}
		for i := 0; i < 30; i++ {
			sliceNode = []any{sliceNode, sliceNode}
		}
		var mapNode any = map[string]any{"v": json.Number("9")}
		for i := 0; i < 30; i++ {
			mapNode = map[string]any{"l": mapNode, "r": mapNode}
		}

		start := time.Now()
		resSlice := normalizeJSONNumbersValue(sliceNode)
		resMap := normalizeJSONNumbersValue(mapNode)
		elapsed := time.Since(start)
		assert.Less(t, elapsed, 2*time.Second, "30-level binary DAG must normalize via memoization, took %v", elapsed)

		// Descend left branch to verify leaf was normalized to int64.
		cur := resSlice
		for i := 0; i < 30; i++ {
			cur = cur.([]any)[0]
		}
		assert.Equal(t, int64(7), cur.([]any)[0])

		curM := resMap
		for i := 0; i < 30; i++ {
			curM = curM.(map[string]any)["l"]
		}
		assert.Equal(t, int64(9), curM.(map[string]any)["v"])
	})

	t.Run("self_cycle_normalized_without_double_nesting_or_mutation", func(t *testing.T) {
		m := map[string]any{"n": json.Number("42")}
		m["self"] = m

		out := normalizeJSONNumbersMap(m)
		assert.Equal(t, map[string]any{"n": int64(42), "self": "<cycle>"}, out)

		// Original map must be completely untouched.
		assert.Equal(t, json.Number("42"), m["n"])
		assert.Equal(t, reflect.ValueOf(m).Pointer(), reflect.ValueOf(m["self"]).Pointer())

		// Also verify through DebugRunPipeline that runtime sees {"n": 42, "self": "<cycle>"}.
		res := DebugRunPipeline(PipelineDebugRequest{
			Script: `got = pt_kvs_get("cyc", raw=true)
add_key(got_n, got["n"])
add_key(got_n_type, value_type(got["n"]))
add_key(got_self, got["self"])
`,
			Input:                PipelineInput{Fields: map[string]any{"cyc": m}},
			DisableStatusMapping: true,
		})
		require.True(t, res.OK, "err=%s", res.Error)
		assert.Equal(t, int64(42), res.Fields["got_n"])
		assert.Equal(t, "int", res.Fields["got_n_type"])
		assert.Equal(t, "<cycle>", res.Fields["got_self"])
	})
}

// Round-3 Bug #2: Unused oversized keys in Arbiter grok() extra_patterns must
// immediately fail static Grok audit as critical before compilation.
func TestRound3_Bug2_UnusedOversizedArbiterExtraPatternsBlocked(t *testing.T) {
	unusedBomb := `m, ok = grok("42", "^%{INT:n}$", extra_patterns={
    "P0": "(?:alpha|beta|gamma|delta|epsilon|zeta|eta|theta|iota|kappa)",
    "P1": "%{P0}%{P0}%{P0}%{P0}%{P0}",
    "P2": "%{P1}%{P1}%{P1}%{P1}%{P1}",
    "P3": "%{P2}%{P2}%{P2}%{P2}%{P2}",
    "P4": "%{P3}%{P3}%{P3}%{P3}%{P3}",
    "P5": "%{P4}%{P4}%{P4}%{P4}%{P4}",
    "P6": "%{P5}%{P5}%{P5}%{P5}%{P5}",
    "P7": "%{P6}%{P6}%{P6}%{P6}%{P6}",
    "P8": "%{P7}%{P7}%{P7}%{P7}%{P7}",
    "P9": "%{P8}%{P8}%{P8}%{P8}%{P8}"
})
`
	start := time.Now()
	rep := InspectArbiter(InspectRequest{Script: unusedBomb})
	assert.Less(t, time.Since(start), 1*time.Second)
	assert.False(t, rep.OK, "unused oversized extra_patterns must fail inspection")
	require.NotEmpty(t, rep.Diagnostics)
	assert.Equal(t, "grok_audit", rep.Diagnostics[0].Source)
	require.Len(t, rep.GrokAudit, 1)
	assert.False(t, rep.GrokAudit[0].Valid)
	assert.Equal(t, "critical", rep.GrokAudit[0].Risk)
	assert.Contains(t, rep.GrokAudit[0].CompileError, "exceeds audit cap")

	start = time.Now()
	dbg := DebugRunArbiter(ArbiterDebugRequest{Script: unusedBomb})
	assert.Less(t, time.Since(start), 1*time.Second)
	assert.False(t, dbg.OK)
	assert.Contains(t, dbg.Error, "exceeds audit cap")

	start = time.Now()
	batch := DebugBatchCompare(BatchCompareRequest{
		Profile:   "arbiter",
		OldScript: `trigger(result=1, status="info")`,
		NewScript: unusedBomb,
	})
	assert.Less(t, time.Since(start), 1*time.Second)
	assert.False(t, batch.OK)
	assert.Contains(t, batch.Error, "exceeds audit cap")

	// Also when pattern arg itself is dynamic (not a string literal).
	dynPatBomb := `p = "^%{INT:n}$"
m, ok = grok("42", p, extra_patterns={
    "P0": "(?:alpha|beta|gamma|delta|epsilon|zeta|eta|theta|iota|kappa)",
    "P1": "%{P0}%{P0}%{P0}%{P0}%{P0}",
    "P2": "%{P1}%{P1}%{P1}%{P1}%{P1}",
    "P3": "%{P2}%{P2}%{P2}%{P2}%{P2}",
    "P4": "%{P3}%{P3}%{P3}%{P3}%{P3}",
    "P5": "%{P4}%{P4}%{P4}%{P4}%{P4}"
})
`
	repDyn := InspectArbiter(InspectRequest{Script: dynPatBomb})
	assert.False(t, repDyn.OK)
	require.NotEmpty(t, repDyn.Diagnostics)
	assert.Equal(t, "grok_audit", repDyn.Diagnostics[0].Source)

	// Direct AnalyzeGrokPattern with unused oversized custom pattern.
	direct := AnalyzeGrokPattern("^%{INT:n}$", map[string]string{
		"P0": "(?:alpha|beta|gamma|delta|epsilon|zeta|eta|theta|iota|kappa)",
		"P1": "%{P0}%{P0}%{P0}%{P0}%{P0}",
		"P2": "%{P1}%{P1}%{P1}%{P1}%{P1}",
		"P3": "%{P2}%{P2}%{P2}%{P2}%{P2}",
		"P4": "%{P3}%{P3}%{P3}%{P3}%{P3}",
		"P5": "%{P4}%{P4}%{P4}%{P4}%{P4}",
	})
	assert.False(t, direct.Valid)
	assert.Equal(t, "critical", direct.Risk)
}

// Round-3 Bug #3: deepCloneInputMap must replace containers past maxCloneInputDepth
// with "<max-depth>" instead of returning caller-owned mutable containers uncloned.
func TestRound3_Bug3_DeepCloneMaxDepthNoCallerAliasing(t *testing.T) {
	leaf := map[string]any{"secret": "original"}
	cur := leaf
	for i := 0; i < 66; i++ {
		cur = map[string]any{"child": cur}
	}

	cli := NewMockDQLClient(map[string]map[string]any{
		"*": {"status_code": int64(200), "series": []any{}, "deep": cur},
	}, nil)

	resp, err := cli.Query(token.InvalidLnColPos, "L::test", "dql", 10, 0, 0, nil, false, false)
	require.NoError(t, err)

	// Walk down cloned response; before reaching leaf (depth 66) it must hit "<max-depth>".
	node := resp["deep"]
	hitMaxDepth := false
	for i := 0; i < 70; i++ {
		if s, ok := node.(string); ok && s == "<max-depth>" {
			hitMaxDepth = true
			break
		}
		m, ok := node.(map[string]any)
		require.True(t, ok, "unexpected node type %T at depth %d", node, i)
		node = m["child"]
	}
	assert.True(t, hitMaxDepth, "66-level map must terminate with <max-depth> instead of aliasing leaf")
	assert.Equal(t, "original", leaf["secret"])

	// Also verify scalars at depth == maxCloneInputDepth+1 still survive intact while containers stop.
	scalarCur := map[string]any{"val": int64(123), "sub": map[string]any{"x": 1}}
	for i := 0; i < maxCloneInputDepth; i++ {
		scalarCur = map[string]any{"child": scalarCur}
	}
	cloned := deepCloneInputMap(scalarCur)
	walk := cloned
	for i := 0; i < maxCloneInputDepth; i++ {
		walk = walk["child"].(map[string]any)
	}
	assert.Equal(t, int64(123), walk["val"])
	assert.Equal(t, "<max-depth>", walk["sub"])
}

// Round-3 Bug #4: deepCloneInputMap must preserve []json.Number and map[string]json.Number
// without silently zeroing elements or emptying maps.
func TestRound3_Bug4_DeepCloneTypedJSONNumberContainers(t *testing.T) {
	type customNums []json.Number
	type customNumMap map[string]json.Number

	origSlice := []json.Number{"42", "99", "3.5"}
	origMap := map[string]json.Number{"k": "42", "f": "1.25"}
	origNamedSlice := customNums{"7", "8"}
	origNamedMap := customNumMap{"a": "11"}

	cloned := deepCloneInputMap(map[string]any{
		"nums":        origSlice,
		"kv":          origMap,
		"named_nums":  origNamedSlice,
		"named_kv":    origNamedMap,
		"single_elem": json.Number("100"),
	})

	assert.Equal(t, []any{int64(42), int64(99), float64(3.5)}, cloned["nums"])
	assert.Equal(t, map[string]any{"k": int64(42), "f": float64(1.25)}, cloned["kv"])
	assert.Equal(t, int64(100), cloned["single_elem"])

	ns, ok := cloned["named_nums"].(customNums)
	require.True(t, ok, "customNums type must be preserved, got %T", cloned["named_nums"])
	assert.Equal(t, customNums{"7", "8"}, ns)
	ns[0] = "999"
	assert.Equal(t, json.Number("7"), origNamedSlice[0], "mutating clone must not mutate caller slice")

	nm, ok := cloned["named_kv"].(customNumMap)
	require.True(t, ok, "customNumMap type must be preserved, got %T", cloned["named_kv"])
	assert.Equal(t, customNumMap{"a": "11"}, nm)
	nm["a"] = "999"
	assert.Equal(t, json.Number("11"), origNamedMap["a"], "mutating clone must not mutate caller map")
}

// Round-3 Bug #5: cloneState.memo keys must include reflect.Type so named slice/map
// types sharing the same underlying pointer never collide with plain []any / map[string]any.
func TestRound3_Bug5_CloneMemoPreservesDistinctNamedTypes(t *testing.T) {
	type NamedSlice []any
	type NamedMap map[string]any

	plainSlice := []any{"x", int64(1)}
	plainMap := map[string]any{"k": "v"}

	cloned := deepCloneInputMap(map[string]any{
		"plain_slice": plainSlice,
		"named_slice": NamedSlice(plainSlice),
		"plain_map":   plainMap,
		"named_map":   NamedMap(plainMap),
	})

	ps, ok := cloned["plain_slice"].([]any)
	require.True(t, ok, "plain_slice must keep concrete type []any, got %T", cloned["plain_slice"])
	ns, ok := cloned["named_slice"].(NamedSlice)
	require.True(t, ok, "named_slice must keep concrete type NamedSlice, got %T", cloned["named_slice"])
	assert.Equal(t, []any{"x", int64(1)}, ps)
	assert.Equal(t, NamedSlice{"x", int64(1)}, ns)

	pm, ok := cloned["plain_map"].(map[string]any)
	require.True(t, ok, "plain_map must keep concrete type map[string]any, got %T", cloned["plain_map"])
	nm, ok := cloned["named_map"].(NamedMap)
	require.True(t, ok, "named_map must keep concrete type NamedMap, got %T", cloned["named_map"])
	assert.Equal(t, map[string]any{"k": "v"}, pm)
	assert.Equal(t, NamedMap{"k": "v"}, nm)

	// Mutating either clone must not affect the original or the other typed clone.
	ps[0] = "changed_plain"
	assert.Equal(t, "x", plainSlice[0])
	assert.Equal(t, "x", ns[0])
	pm["k"] = "changed_map"
	assert.Equal(t, "v", plainMap["k"])
	assert.Equal(t, "v", nm["k"])
}

// Round-3 Bug #6: Arbiter ExtraPatterns VM vs Legacy parity when call-site
// extra_patterns contains a non-string value for the same key.
func TestRound3_Bug6_ArbiterExtraPatternsNonStringCallSiteParity(t *testing.T) {
	res := DebugRunArbiter(ArbiterDebugRequest{
		Script: `m, ok = grok("42", "^%{MY_CODE}$", {"MY_CODE": 1})
if ok {
    trigger(result=m["code"], status="info")
}
`,
		ExtraPatterns: map[string]string{"MY_CODE": "%{INT:code:int}"},
		CompareLegacy: true,
	})
	require.True(t, res.OK, "err=%s", res.Error)
	require.Len(t, res.Triggers, 1)
	assert.Equal(t, int64(42), res.Triggers[0].Result)
	require.NotNil(t, res.LegacyCompare)
	assert.True(t, res.LegacyCompare.ParityOK, "VM and Legacy must match on non-string extra_patterns entry; diffs=%+v legErr=%s", res.LegacyCompare.Diffs, res.LegacyCompare.LegacyError)
}

type typedNilHTTPCli struct{}

func (c *typedNilHTTPCli) Request(_, _ string, _ map[string]any, _ any) (map[string]any, error) {
	// Dereference receiver to prove a typed-nil call would panic if invoked.
	_ = *c
	return nil, nil
}

type typedNilDFCall struct{}

func (c *typedNilDFCall) Call(_ string, _ map[string]any) map[string]any {
	_ = *c
	return nil
}

var (
	_ request.HTTPCli = (*typedNilHTTPCli)(nil)
	_ dffunc.DFCall   = (*typedNilDFCall)(nil)
)

// Round-3 Bug #7: Typed-nil injected Arbiter clients in PrivateV2 must return clean
// errors without panicking in Engine Arbiter VM wrappers.
func TestRound3_Bug7_EngineArbiterTypedNilInjectedClientsNoPanic(t *testing.T) {
	opts := FullInspectOptions(FullEngineOptions{})
	reg := opts.RegistryForProfile(vm.ProfileArbiterV2)

	cases := []struct {
		name   string
		script string
		priv   map[runtimev2.TaskP]any
	}{
		{
			name:   "typed_nil_dql_timerange_get",
			script: `tr = dql_timerange_get()`,
			priv:   map[runtimev2.TaskP]any{arbfuncs.PDQLCli: (*MockDQLClient)(nil)},
		},
		{
			name:   "typed_nil_http_request",
			script: `r = http_request("GET", "http://127.0.0.1:1/test")`,
			priv:   map[runtimev2.TaskP]any{arbfuncs.PHTTPClient: (*typedNilHTTPCli)(nil)},
		},
		{
			name:   "typed_nil_call_func",
			script: `r = call_func("demo", {})`,
			priv:   map[runtimev2.TaskP]any{arbfuncs.PCallFunc: (*typedNilDFCall)(nil)},
		},
		{
			name:   "typed_nil_setopt",
			script: `setopt(10)`,
			priv:   map[runtimev2.TaskP]any{arbfuncs.POptions: (*opt.Option)(nil)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prog, err := compileArbiterProgramWithFuncs(tc.name+".p", tc.script, arbfuncs.Funcs, reg, parser.LanguageABIWave1, false, false)
			require.NoError(t, err)

			v := vm.Acquire()
			defer vm.Release(v)

			var execErr error
			require.NotPanics(t, func() {
				execErr = v.Execute(prog, vm.ExecOptions{
					Fuel:      DefaultFuel,
					PrivateV2: tc.priv,
				})
			})
			require.Error(t, execErr)
			assert.Contains(t, execErr.Error(), "type is unexpected")
		})
	}
}
