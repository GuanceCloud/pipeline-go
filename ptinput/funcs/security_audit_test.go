// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"context"
	"math"
	"net"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/pipeline-go/ptinput/plcache"
	"github.com/GuanceCloud/pipeline-go/ptinput/plmap"
	"github.com/GuanceCloud/pipeline-go/ptinput/ptwindow"
	"github.com/GuanceCloud/platypus/pkg/ast"
	plengine "github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func runLegacyAndVM(t *testing.T, script string, fields map[string]any, setup func(pt *ptinput.Pt)) (legErr, vmErr error, ptLeg, ptVM *ptinput.Pt) {
	t.Helper()
	fixedTime := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)

	legScripts, legErrs := plengine.ParseScript(map[string]string{"sec.p": script}, FuncsMap, FuncsCheckMap)
	vmProg, vmCompileErr := vm.CompileSource("sec.p", script, vm.CompileOptions{
		Profile:  vm.ProfilePipelineV1,
		Registry: DefaultPipelineVMRegistry(),
	})
	if legErrs["sec.p"] != nil || vmCompileErr != nil {
		return legErrs["sec.p"], vmCompileErr, nil, nil
	}

	makePt := func() *ptinput.Pt {
		fc := make(map[string]any, len(fields))
		for k, v := range fields {
			fc[k] = v
		}
		p := ptinput.NewPlPt(point.Logging, "sec", nil, fc, fixedTime).(*ptinput.Pt)
		if setup != nil {
			setup(p)
		}
		return p
	}

	ptLeg = makePt()
	if e := legScripts["sec.p"].Run(ptLeg, nil); e != nil {
		legErr = e
	}

	ptVM = makePt()
	vmErr = vm.Run(vmProg, vm.ExecOptions{
		Input:         ptVM,
		HostPoint:     ptVM,
		LegacyV1Funcs: DefaultPipelineLegacyV1Dispatch(),
	})
	return legErr, vmErr, ptLeg, ptVM
}

func TestSecurityStrfmtDoSGuards(t *testing.T) {
	blockedCases := []struct {
		name   string
		script string
		fields map[string]any
	}{
		{name: "giant_width_s", script: `strfmt(out, "%999999999s", "a")`},
		{name: "medium_giant_width_s", script: `strfmt(out, "%10000000s", "a")`},
		{name: "giant_zero_pad_d", script: `strfmt(out, "%0999999999d", 1)`},
		{name: "giant_left_align_v", script: `strfmt(out, "%-999999999v", "x")`},
		{name: "giant_prec_f", script: `strfmt(out, "%.999999999f", 1.5)`},
		{name: "giant_prec_d", script: `strfmt(out, "%.999999999d", 1)`},
		{name: "giant_width_and_prec_f", script: `strfmt(out, "%999999999.999999999f", 1.5)`},
		{name: "dynamic_star_width", script: `strfmt(out, "%*s", 999999999, "a")`},
		{name: "dynamic_star_neg_width", script: `strfmt(out, "%*s", -999999999, "a")`},
		{name: "dynamic_indexed_star_width", script: `strfmt(out, "%[1]*s", 999999999, "a")`},
		{name: "dynamic_indexed_star_prec", script: `strfmt(out, "%[1].*[2]f", 999999999, 1.5)`},
		{name: "dynamic_dot_indexed_star_prec", script: `strfmt(out, "%.[1]*f", 999999999, 1.5)`},
		{name: "sum_of_medium_widths", script: `strfmt(out, "` + strings.Repeat("%1000000s", 20) + `", "a")`},
		{name: "escaped_percent_then_giant", script: `strfmt(out, "%%%999999999s", "a")`},
		{name: "giant_percent_width", script: `strfmt(out, "%999999999%")`},
		{
			name:   "repeated_indexed_big_string",
			script: `strfmt(out, "` + strings.Repeat("%[1]s", 20) + `", big)`,
			fields: map[string]any{"big": strings.Repeat("A", 1<<20)},
		},
		{
			name:   "repeated_big_float_f",
			script: `strfmt(out, "` + strings.Repeat("%[1]f", 70000) + `", 1e308)`,
		},
		{
			name:   "hex_expansion_bomb",
			script: `strfmt(out, "%x", big)`,
			fields: map[string]any{"big": strings.Repeat("A", 9<<20)},
		},
		{
			name:   "hash_space_hex_5x_bomb",
			script: `strfmt(out, "%# x", big)`,
			fields: map[string]any{"big": strings.Repeat("a", 5<<20)},
		},
		{
			name:   "container_hash_space_hex_5x_bomb",
			script: `strfmt(out, "%# x", [big])`,
			fields: map[string]any{"big": strings.Repeat("a", 5<<20)},
		},
		{
			name:   "repeated_binary_min_int64",
			script: `strfmt(out, "` + strings.Repeat("%[1]b", 300000) + `", n)`,
			fields: map[string]any{"n": int64(math.MinInt64)},
		},
		{
			name:   "repeated_quoted_nul_bomb",
			script: `strfmt(out, "` + strings.Repeat("%[1]q", 10) + `", big)`,
			fields: map[string]any{"big": strings.Repeat("\x00", 1<<20)},
		},
		{
			name:   "container_list_width_multiplication",
			script: `a = [1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1]; strfmt(out, "%1000000v", a)`,
		},
		{
			name:   "container_list_float_prec_multiplication",
			script: `a = [1.5,1.5,1.5,1.5,1.5,1.5,1.5,1.5,1.5,1.5,1.5,1.5,1.5,1.5,1.5,1.5,1.5,1.5,1.5,1.5]; strfmt(out, "%.1000000f", a)`,
		},
		{
			name:   "container_map_width_multiplication",
			script: `m = {"a":1,"b":2,"c":3,"d":4,"e":5,"f":6,"g":7,"h":8,"i":9,"j":10}; strfmt(out, "%1000000v", m)`,
		},
		{
			name:   "percent_v_precision_int_amplification",
			script: `strfmt(out, "` + strings.Repeat("%.1000000[1]v", 20) + `", 1)`,
		},
		{
			name:   "container_list_percent_v_precision",
			script: `a = [1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1,1]; strfmt(out, "%.1000000v", a)`,
		},
		{
			name:   "unused_extra_giant_arg",
			script: `strfmt(out, "ok", big)`,
			fields: map[string]any{"big": strings.Repeat("Z", (16<<20)+1024)},
		},
		{
			name:   "cyclic_map_arg",
			script: `m = {}; m["self"] = m; strfmt(out, "%v", m)`,
		},
		{
			name:   "cyclic_map_extra_arg",
			script: `m = {}; m["self"] = m; strfmt(out, "ok", m)`,
		},
		{
			name: "exponential_dag_list",
			script: `
a = ["0123456789abcdef", "0123456789abcdef"]
a = [a, a]
a = [a, a]
a = [a, a]
a = [a, a]
a = [a, a]
a = [a, a]
a = [a, a]
a = [a, a]
a = [a, a]
a = [a, a]
a = [a, a]
a = [a, a]
a = [a, a]
a = [a, a]
a = [a, a]
a = [a, a]
strfmt(out, "%v", a)
`,
		},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			var before, after goruntime.MemStats
			goruntime.ReadMemStats(&before)
			legErr, vmErr, _, _ := runLegacyAndVM(t, tc.script, tc.fields, nil)
			goruntime.ReadMemStats(&after)
			require.Error(t, legErr, "legacy must reject %s", tc.name)
			require.Error(t, vmErr, "vm must reject %s", tc.name)
			// Ensure pre-flight rejection never allocates huge intermediate buffers
			// (e.g. hundreds of MiB inside fmt.Sprintf before rejecting).
			allocDelta := after.TotalAlloc - before.TotalAlloc
			assert.Less(t, allocDelta, uint64(64<<20), "unexpectedly large allocation %d bytes for %s", allocDelta, tc.name)
		})
	}

	// Direct safeSprintf tests with Go int (the exact type fmt.Sprintf expands for %*s).
	t.Run("direct_go_int_star_width_and_minint64", func(t *testing.T) {
		for _, tc := range []struct {
			fmts string
			args []any
		}{
			{"%*s", []any{999999999, "a"}},
			{"%*s", []any{-999999999, "a"}},
			{"%*s", []any{math.MinInt64, "a"}},
			{"%.*f", []any{999999999, 1.5}},
			{"%[1]*[2]s", []any{999999999, "a"}},
			{"%[2]*[1]s", []any{"a", 999999999}},
			{"%1000000v", []any{make([]byte, 20)}},
			{"%.1000000v", []any{make([]byte, 20)}},
		} {
			_, err := safeSprintf(tc.fmts, tc.args)
			require.Error(t, err, "expected safeSprintf to reject %q %v", tc.fmts, tc.args)
		}

		// Benign formats with %%, escaped %%999999999s, UTF-8, negative precision, missing/extra args must succeed.
		out, err := safeSprintf("100%% 你好 %%999999999s %.*f %s", []any{-1, 1.5, "ok"})
		require.NoError(t, err)
		assert.Contains(t, out, "100% 你好 %999999999s")

		legErr, vmErr, ptLeg, ptVM := runLegacyAndVM(t, `strfmt(out, "%%999999999s")`, nil, nil)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Equal(t, "%999999999s", ptLeg.Fields()["out"])
		assert.Equal(t, "%999999999s", ptVM.Fields()["out"])
	})
}

func TestSecurityKVSplitZeroWidthAndSizeBounds(t *testing.T) {
	bigInput := strings.Repeat("a=1 ", 60000) // 240 KiB (> maxKVSplitFields for zero-width split)
	for _, pat := range []string{"", "(?:)", "a*", "\\\\b"} {
		t.Run("zero_width_"+pat, func(t *testing.T) {
			script := `kv_split(_, field_split_pattern="` + pat + `", include_keys=["a"])`
			legErr, vmErr, _, _ := runLegacyAndVM(t, script, map[string]any{"message": bigInput}, nil)
			require.Error(t, legErr, "legacy must cap field count for pattern %q", pat)
			require.Error(t, vmErr, "vm must cap field count for pattern %q", pat)
		})
	}

	t.Run("zero_width_dotstar_single_and_multiline", func(t *testing.T) {
		script := `kv_split(_, field_split_pattern=".*", include_keys=["a"])`
		// Single-line greedy .* consumes the whole string in 1 match (2 empty parts) without OOM.
		legErr, vmErr, _, _ := runLegacyAndVM(t, script, map[string]any{"message": bigInput}, nil)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)

		// Multi-line .* matches every line, exceeding maxKVSplitFields and rejected cleanly.
		multiLine := strings.Repeat("a=1\n", maxKVSplitFields+1000)
		legErr, vmErr, _, _ = runLegacyAndVM(t, script, map[string]any{"message": multiLine}, nil)
		require.Error(t, legErr)
		require.Error(t, vmErr)
	})

	t.Run("oversized_input", func(t *testing.T) {
		script := `kv_split(_, include_keys=["a"])`
		legErr, vmErr, _, _ := runLegacyAndVM(t, script, map[string]any{
			"message": strings.Repeat("x", maxKVSplitInputBytes+1),
		}, nil)
		require.Error(t, legErr)
		require.Error(t, vmErr)
	})
}

func TestSecurityDeepJSONAndXMLNoStackOverflow(t *testing.T) {
	deepArr := strings.Repeat("[", 5000) + strings.Repeat("]", 5000)
	deepObj := strings.Repeat(`{"a":`, 5000) + "1" + strings.Repeat("}", 5000)

	for _, tc := range []struct {
		name string
		doc  string
	}{
		{"deep_array", deepArr},
		{"deep_object", deepObj},
	} {
		t.Run("valid_json_"+tc.name, func(t *testing.T) {
			legErr, vmErr, ptLeg, ptVM := runLegacyAndVM(t, `add_key(v1, valid_json(_)); add_key(v2, vaild_json(_))`,
				map[string]any{"message": tc.doc}, nil)
			require.NoError(t, legErr)
			require.NoError(t, vmErr)
			assert.Equal(t, false, ptLeg.Fields()["v1"])
			assert.Equal(t, false, ptVM.Fields()["v1"])
			assert.Equal(t, false, ptLeg.Fields()["v2"])
			assert.Equal(t, false, ptVM.Fields()["v2"])
		})

		t.Run("load_json_"+tc.name, func(t *testing.T) {
			legErr, vmErr, _, _ := runLegacyAndVM(t, `x = load_json(_)`, map[string]any{"message": tc.doc}, nil)
			require.Error(t, legErr)
			require.Error(t, vmErr)
		})

		t.Run("json_and_json_all_and_gjson_"+tc.name, func(t *testing.T) {
			legErr, vmErr, _, _ := runLegacyAndVM(t, `json(_, a); json_all(_, include_keys=["a"]); gjson(_, "a", "ga")`,
				map[string]any{"message": tc.doc}, nil)
			require.NoError(t, legErr)
			require.NoError(t, vmErr)
		})
	}

	t.Run("deep_xml_no_stack_overflow", func(t *testing.T) {
		deepXML := strings.Repeat("<a>", 2000) + "hi" + strings.Repeat("</a>", 2000)
		legErr, vmErr, ptLeg, ptVM := runLegacyAndVM(t, `xml(_, "//a", out)`, map[string]any{"message": deepXML}, nil)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Nil(t, ptLeg.Fields()["out"])
		assert.Nil(t, ptVM.Fields()["out"])
	})

	t.Run("gjson_path_amplification_blocked_and_benign_preserved", func(t *testing.T) {
		bigDoc := `{"a":"` + strings.Repeat("x", 1<<20) + `"}`
		multipath := "[" + strings.Repeat("a,", 80) + "a]"
		legErr, vmErr, ptLeg, ptVM := runLegacyAndVM(t, `gjson(_, jp, "out")`,
			map[string]any{"message": bigDoc, "jp": multipath}, nil)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Nil(t, ptLeg.Fields()["out"])
		assert.Nil(t, ptVM.Fields()["out"])

		// Chained exponential pipe bomb on tiny 24-byte doc.
		pipeBomb := strings.Repeat("[@this,@this]|", 16) + "@this"
		legErr, vmErr, ptLeg, ptVM = runLegacyAndVM(t, `gjson(_, jp, "out")`,
			map[string]any{"message": `{"a":"0123456789abcdef"}`, "jp": pipeBomb}, nil)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Nil(t, ptLeg.Fields()["out"])
		assert.Nil(t, ptVM.Fields()["out"])

		// @pretty on 100 KiB JSON at depth 250 (would expand ~50 MiB).
		deepPrettyDoc := strings.Repeat("[", 240) + strings.Repeat("1,", 50000) + "1" + strings.Repeat("]", 240)
		legErr, vmErr, ptLeg, ptVM = runLegacyAndVM(t, `gjson(_, "@pretty", "out")`,
			map[string]any{"message": deepPrettyDoc}, nil)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Nil(t, ptLeg.Fields()["out"])
		assert.Nil(t, ptVM.Fields()["out"])

		// @pretty custom giant indent option bomb.
		customPretty := `@pretty:{"indent":"` + strings.Repeat(" ", 500) + `"}`
		medDoc := strings.Repeat("[", 10) + strings.Repeat("1,", 50000) + "1" + strings.Repeat("]", 10)
		legErr, vmErr, ptLeg, ptVM = runLegacyAndVM(t, `gjson(_, jp, "out")`,
			map[string]any{"message": medDoc, "jp": customPretty}, nil)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Nil(t, ptLeg.Fields()["out"])
		assert.Nil(t, ptVM.Fields()["out"])

		// Bare '(' in path must NOT disable validation for pipe or multipath bombs.
		bareParenPipe := "(|" + strings.Repeat("[@this,@this]|", 22) + "@this"
		var b1, a1 goruntime.MemStats
		goruntime.ReadMemStats(&b1)
		legErr, vmErr, ptLeg, ptVM = runLegacyAndVM(t, `gjson(_, jp, "out")`,
			map[string]any{"message": `{"(":"0123456789abcdef"}`, "jp": bareParenPipe}, nil)
		goruntime.ReadMemStats(&a1)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Nil(t, ptLeg.Fields()["out"])
		assert.Nil(t, ptVM.Fields()["out"])
		assert.Less(t, a1.TotalAlloc-b1.TotalAlloc, uint64(16<<20))

		bareParenMP := "(." + "[" + strings.Repeat("a,", 80) + "a]"
		goruntime.ReadMemStats(&b1)
		legErr, vmErr, ptLeg, ptVM = runLegacyAndVM(t, `gjson(_, jp, "out")`,
			map[string]any{"message": `{"(":` + bigDoc + `}`, "jp": bareParenMP}, nil)
		goruntime.ReadMemStats(&a1)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Nil(t, ptLeg.Fields()["out"])
		assert.Nil(t, ptVM.Fields()["out"])
		assert.Less(t, a1.TotalAlloc-b1.TotalAlloc, uint64(16<<20))

		// Single quote inside #(...) must NOT swallow a trailing pipe bomb.
		singleQuoteBypass := `items.#(a=='x)|` + strings.Repeat("[@this,@this]|", 20) + `a=='y)`
		legErr, vmErr, ptLeg, ptVM = runLegacyAndVM(t, `gjson(_, jp, "out")`,
			map[string]any{"message": `{"items":[{"a":"'x"}]}`, "jp": singleQuoteBypass}, nil)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Nil(t, ptLeg.Fields()["out"])
		assert.Nil(t, ptVM.Fields()["out"])

		// @group key-transposition bomb (30 KiB doc -> ~811 MiB output) blocked pre-flight.
		groupBombDoc := `{"` + strings.Repeat("k", 10<<10) + `":[` + strings.Repeat("1,", 10000) + `1]}`
		goruntime.ReadMemStats(&b1)
		legErr, vmErr, ptLeg, ptVM = runLegacyAndVM(t, `gjson(_, "@group", "out")`,
			map[string]any{"message": groupBombDoc}, nil)
		goruntime.ReadMemStats(&a1)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Nil(t, ptLeg.Fields()["out"])
		assert.Nil(t, ptVM.Fields()["out"])
		assert.Less(t, a1.TotalAlloc-b1.TotalAlloc, uint64(16<<20))

		// Benign multipath, @group, query predicate, and pipe modifiers continue to work with Legacy/VM parity.
		benignDoc := `{"name":{"first":"Tom"},"age":37,"children":["a","b","c"],"grp":{"k":["x","y"],"n":[1,2]},"items":[{"a":"ok","v":7}]}`
		legErr, vmErr, ptLeg, ptVM = runLegacyAndVM(t,
			`gjson(_, "{name.first,age}", "mp"); gjson(_, "children|@reverse", "rev"); gjson(_, "grp|@group", "g"); gjson(_, "items.#(a==\"ok\").v", "q")`,
			map[string]any{"message": benignDoc}, nil)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Equal(t, `{"first":"Tom","age":37}`, ptLeg.Fields()["mp"])
		assert.Equal(t, ptLeg.Fields()["mp"], ptVM.Fields()["mp"])
		assert.Equal(t, `["c","b","a"]`, ptLeg.Fields()["rev"])
		assert.Equal(t, ptLeg.Fields()["rev"], ptVM.Fields()["rev"])
		assert.Equal(t, `[{"k":"x","n":1},{"k":"y","n":2}]`, ptLeg.Fields()["g"])
		assert.Equal(t, ptLeg.Fields()["g"], ptVM.Fields()["g"])
		assert.Equal(t, float64(7), ptLeg.Fields()["q"])
		assert.Equal(t, ptLeg.Fields()["q"], ptVM.Fields()["q"])
	})
}

func TestSecurityWildcardURLDecodeSQLDateTimeBounds(t *testing.T) {
	t.Run("wildcard_pattern_length_and_count_limits", func(t *testing.T) {
		longPat := strings.Repeat("a*", 2500) // > 4096 bytes
		legErr, vmErr, _, _ := runLegacyAndVM(t, `json_all(_, key_patterns=["`+longPat+`"])`, map[string]any{"message": `{"a":1}`}, nil)
		require.Error(t, legErr)
		require.Error(t, vmErr)

		legErr, vmErr, _, _ = runLegacyAndVM(t, `pt_kvs_set_map({"a": 1}, key_patterns=["`+longPat+`"])`, nil, nil)
		require.Error(t, legErr)
		require.Error(t, vmErr)

		// Consecutive wildcards collapse cleanly without blowup.
		legErr, vmErr, ptLeg, ptVM := runLegacyAndVM(t, `json_all(_, key_patterns=["`+strings.Repeat("*", 500)+`id"])`,
			map[string]any{"message": `{"trace_id":"abc"}`}, nil)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Equal(t, "abc", ptLeg.Fields()["trace_id"])
		assert.Equal(t, "abc", ptVM.Fields()["trace_id"])
	})

	t.Run("url_parse_query_param_explosion", func(t *testing.T) {
		hugeQuery := "https://example.com/?" + strings.Repeat("a=1&", maxURLQueryParams+10)
		legErr, vmErr, _, _ := runLegacyAndVM(t, `u = url_parse(u_in)`, map[string]any{"u_in": hugeQuery}, nil)
		require.Error(t, legErr)
		require.Error(t, vmErr)
	})

	t.Run("url_decode_oversized", func(t *testing.T) {
		legErr, vmErr, _, _ := runLegacyAndVM(t, `url_decode(u_in)`, map[string]any{
			"u_in": strings.Repeat("a", maxURLInputBytes+1),
		}, nil)
		require.Error(t, legErr)
		require.Error(t, vmErr)
	})

	t.Run("decode_oversized", func(t *testing.T) {
		legErr, vmErr, _, _ := runLegacyAndVM(t, `decode(msg, "utf-8")`, map[string]any{
			"msg": strings.Repeat("a", maxDecodeInputBytes+1),
		}, nil)
		require.Error(t, legErr)
		require.Error(t, vmErr)
	})

	t.Run("sql_cover_oversized", func(t *testing.T) {
		legErr, vmErr, _, _ := runLegacyAndVM(t, `sql_cover(q)`, map[string]any{
			"q": strings.Repeat("a", maxSQLCoverInputBytes+1),
		}, nil)
		require.Error(t, legErr)
		require.Error(t, vmErr)
	})

	t.Run("datetime_oversized_fmt", func(t *testing.T) {
		// 100 copies of %1024Y => 102,400 bytes > maxDateTimeOutputBytes (64 KiB)
		ampFmt := strings.Repeat("%1024Y", 100)
		legErr, vmErr, _, _ := runLegacyAndVM(t, `datetime(ts, "s", "`+ampFmt+`", "UTC")`, map[string]any{
			"ts": int64(1700000000),
		}, nil)
		require.Error(t, legErr)
		require.Error(t, vmErr)

		// Format string > 4096 bytes rejected at compile time.
		hugeFmt := strings.Repeat("Y", maxDateTimeFmtLen+1)
		legErr, vmErr, _, _ = runLegacyAndVM(t, `datetime(ts, "s", "`+hugeFmt+`", "UTC")`, map[string]any{
			"ts": int64(1700000000),
		}, nil)
		require.Error(t, legErr)
		require.Error(t, vmErr)
	})

	t.Run("user_agent_huge_input_bounded_parity", func(t *testing.T) {
		hugeUA := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/120.0.0.0 " + strings.Repeat("X", 2<<20)
		legErr, vmErr, ptLeg, ptVM := runLegacyAndVM(t, `user_agent(ua)`, map[string]any{"ua": hugeUA}, nil)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Equal(t, ptLeg.Fields()["browser"], ptVM.Fields()["browser"])
		assert.Equal(t, ptLeg.Fields()["os"], ptVM.Fields()["os"])
	})
}

type nilRecordGeoIPDB struct{}

func (nilRecordGeoIPDB) Init(string, map[string]string) {}
func (nilRecordGeoIPDB) SearchIsp(string) string        { return "" }
func (nilRecordGeoIPDB) Geo(string) (*ipdb.IPdbRecord, error) {
	return nil, nil
}
func (nilRecordGeoIPDB) GeoWithChecker(string, ipdb.CheckData) (*ipdb.IPdbRecord, error) {
	return nil, nil
}

func TestSecurityNilDerefsPanicsAndStatefulBounds(t *testing.T) {
	t.Run("geoip_nil_record_no_panic", func(t *testing.T) {
		legErr, vmErr, ptLeg, ptVM := runLegacyAndVM(t, `geoip(ip)`, map[string]any{"ip": "1.2.3.4"}, func(pt *ptinput.Pt) {
			pt.SetIPDB(nilRecordGeoIPDB{})
		})
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Nil(t, ptLeg.Fields()["city"])
		assert.Nil(t, ptVM.Fields()["city"])

		res, err := GeoIPHandle(nilRecordGeoIPDB{}, "1.2.3.4")
		assert.NoError(t, err)
		assert.Nil(t, res)
	})

	t.Run("point_window_giant_size_blocked", func(t *testing.T) {
		pool := ptwindow.NewManager()
		defer pool.Deprecated()
		for _, script := range []string{
			`point_window(1000000000, 10)`,
			`point_window(10, 1000000000)`,
		} {
			legErr, vmErr, _, _ := runLegacyAndVM(t, script, map[string]any{"host": "h", "filepath": "/a"}, func(pt *ptinput.Pt) {
				pt.SetPtWinPool(pool)
			})
			require.Error(t, legErr, "legacy must reject %s", script)
			require.Error(t, vmErr, "vm must reject %s", script)
		}
	})

	t.Run("agg_create_tiny_interval_rejected", func(t *testing.T) {
		legErr, vmErr, _, _ := runLegacyAndVM(t, `agg_create("b", on_interval="1ns")`, nil, nil)
		require.Error(t, legErr)
		require.Error(t, vmErr)
	})

	t.Run("cache_set_expiration_overflow_and_cyclic_value", func(t *testing.T) {
		c, err := plcache.NewCache(time.Second, 60)
		require.NoError(t, err)
		defer c.Stop()

		// Huge expiration clamps safely without int64 duration overflow.
		legErr, vmErr, _, _ := runLegacyAndVM(t, `cache_set("k", "v", 9223372036854775807); add_key(got, cache_get("k"))`,
			nil, func(pt *ptinput.Pt) { pt.SetCache(c) })
		require.NoError(t, legErr)
		require.NoError(t, vmErr)

		// Cyclic value rejected cleanly.
		legErr, vmErr, _, _ = runLegacyAndVM(t, `m = {}; m["self"] = m; cache_set("cyc", m, 10)`,
			nil, func(pt *ptinput.Pt) { pt.SetCache(c) })
		require.Error(t, legErr)
		require.Error(t, vmErr)

		// Exponential DAG of 1 MiB strings rejected before cloning/marshaling (cumulative byte budget).
		legErr, vmErr, _, _ = runLegacyAndVM(t, `
a = [big, big]
a = [a, a]
a = [a, a]
a = [a, a]
cache_set("dag", a, 10)
`, map[string]any{"big": strings.Repeat("A", 1<<20)}, func(pt *ptinput.Pt) { pt.SetCache(c) })
		require.Error(t, legErr)
		require.Error(t, vmErr)

		// JSON escape expansion bomb in http_request body rejected before json.Marshal.
		assert.Error(t, checkCompositeBounds([]any{strings.Repeat("<", 3<<20)}, maxStrfmtArgDepth, maxStrfmtArgNodes, int(defaultMaxHTTPReqBodySize)))
		_, errMarshal := boundedJSONMarshal([]any{strings.Repeat("<", 3<<20)}, int(defaultMaxHTTPReqBodySize))
		assert.Error(t, errMarshal)
	})

	t.Run("delete_nil_index_expr_obj_no_panic", func(t *testing.T) {
		assert.NotPanics(t, func() {
			indexExprDel(&runtime.Task{}, &ast.IndexExpr{Obj: nil}, "k")
		})
	})

	t.Run("format_int_bad_base_no_panic", func(t *testing.T) {
		for _, script := range []string{
			`add_key(r, format_int(42, 0))`,
			`add_key(r, format_int(42, 1))`,
			`add_key(r, format_int(42, -5))`,
			`add_key(r, format_int(42, 37))`,
		} {
			legErr, vmErr, ptLeg, ptVM := runLegacyAndVM(t, script, nil, nil)
			require.NoError(t, legErr)
			require.NoError(t, vmErr)
			assert.Equal(t, "", ptLeg.Fields()["r"])
			assert.Equal(t, "", ptVM.Fields()["r"])
		}
	})

	t.Run("http_request_case_trailing_dot_and_multicast", func(t *testing.T) {
		old := gNetFilterPolicy.Load()
		defer gNetFilterPolicy.Store(old)

		ReplaceNetFilter(true, nil, []string{"Allowed.Example.COM."})
		assert.False(t, filterURLWithLookup("https://allowed.example.com/ok", true, nil, []string{"Allowed.Example.COM."}, nil))
		assert.True(t, isInternalIP(net.ParseIP("224.0.0.1")))
		assert.True(t, isInternalIP(net.ParseIP("ff02::1")))

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		ReplaceNetFilter(true, nil, nil)
		conn, err := policyDialContext(ctx, "tcp", "224.0.0.1:80")
		if conn != nil {
			_ = conn.Close()
		}
		require.Error(t, err)
	})

	t.Run("create_point_subpoint_cap", func(t *testing.T) {
		script := `
for i = 0; i < 4200; i = i + 1 {
	create_point("m", {}, {"v": i})
}
`
		legErr, vmErr, _, _ := runLegacyAndVM(t, script, nil, nil)
		require.Error(t, legErr)
		require.Error(t, vmErr)
	})

	t.Run("pt_kvs_keys_nil_point_no_panic", func(t *testing.T) {
		pv := ptinput.AcquirePointView()
		defer ptinput.ReleasePointView(pv)
		assert.Empty(t, ptKvsKeyList(pv, true, true))
	})
}

func TestSecurityConcurrentTier1AndStatefulRace(t *testing.T) {
	script := `
kv_split(kv_line, include_keys=["env", "svc"])
json_all(j_line, include_keys=["code"], key_patterns=["trace_*"])
d = load_json(j_line)
delete(d, "extra")
a = [1, 2]
b = append(a, 3)
strfmt(out, "%s:%s:%d", env, svc, len(b))
u = url_parse(raw_u)
url_decode(dec_u)
b64enc(b64_in)
b64dec(b64_in)
add_key(h, hash(b64_in, "sha256"))
add_key(ss, slice_string("hello世界", 0, 6))
cover(phone, [4, 7])
sql_cover(sql_q)
parse_date(pd, "2026", "06", "15", "10", "30", "00", zone="UTC")
datetime(pd, "ns", "%Y-%m-%d", "UTC")
add_key(fi, format_int(parse_int("ff", 16), 16))
add_key(vt, value_type(u))
add_key(sm, sample(1))
cache_set("k", {"v": b}, 30)
cv = cache_get("k")
add_key(cv_ok, value_type(cv))
agg_create("bkt", on_interval="10s")
agg_metric("bkt", "cnt", "sum", ["env"], "num")
`
	prog, err := vm.CompileSource("race.p", script, vm.CompileOptions{
		Profile:  vm.ProfilePipelineV1,
		Registry: DefaultPipelineVMRegistry(),
	})
	require.NoError(t, err)
	keys := make([]string, 0, len(prog.Keys)+len(prog.OutputKeys)+2)
	keys = append(keys, prog.Keys...)
	keys = append(keys, prog.OutputKeys...)
	keys = append(keys, "time", "status")
	schema := ptinput.NewFieldSchema(keys...)
	BindVMProgramSchema(prog, schema)

	cache, err := plcache.NewCache(time.Second, 60)
	require.NoError(t, err)
	defer cache.Stop()

	buks := plmap.NewAggBkt(nil, nil)
	defer buks.StopAllBukScanner()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pv := ptinput.AcquirePointView()
			defer ptinput.ReleasePointView(pv)
			v := vm.Acquire()
			defer vm.Release(v)

			for i := 0; i < 40; i++ {
				pt := ptinput.NewPlPt(point.Logging, "svc", nil, map[string]any{
					"kv_line": "env=prod svc=api",
					"j_line":  `{"code":200,"trace_id":"t1","extra":"rm"}`,
					"raw_u":   "https://example.com:443/v1?k=v",
					"dec_u":   "a%20b",
					"b64_in":  "hello",
					"phone":   "13812345678",
					"sql_q":   "SELECT * FROM t WHERE id = 1",
					"num":     int64(1),
				}, time.Now()).(*ptinput.Pt)
				pt.SetCache(cache)
				pt.SetAggBuckets(buks)

				pv.BindPt(pt, schema)
				err := v.Execute(prog, vm.ExecOptions{
					Input:         pv,
					SlotInput:     pv.SlotInput(),
					HostPoint:     pv,
					LegacyV1Funcs: DefaultPipelineLegacyV1Dispatch(),
				})
				assert.NoError(t, err)
				pv.CommitPt()
				assert.Equal(t, "prod:api:3", pt.Fields()["out"])
				assert.Equal(t, "ff", pt.Fields()["fi"])
				assert.Equal(t, "map", pt.Fields()["vt"])
				assert.Equal(t, true, pt.Fields()["sm"])
			}
		}()
	}
	wg.Wait()
}
