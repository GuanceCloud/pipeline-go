// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"encoding/base64"
	"math"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArbiterB64Bounded(t *testing.T) {
	// Exact boundary: 12 MiB raw encodes to exactly 16 MiB.
	exactRaw := strings.Repeat("A", 12<<20)
	enc, err := b64EncodeBounded(exactRaw)
	require.NoError(t, err)
	assert.Equal(t, maxBase64OutputBytes, len(enc))

	// 12 MiB + 1 raw exceeds 16 MiB encoded output.
	_, err = b64EncodeBounded(strings.Repeat("A", (12<<20)+1))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "b64enc output exceeds max size")

	// Valid decode under cap succeeds; invalid base64 returns ("", false, nil).
	dec, ok, err := b64DecodeBounded(base64.StdEncoding.EncodeToString([]byte("hello")))
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "hello", dec)

	dec, ok, err = b64DecodeBounded("not-valid-base64!!!")
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Empty(t, dec)

	// Oversized decode (> 16 MiB) is rejected before allocating decode buffer.
	_, ok, err = b64DecodeBounded(strings.Repeat("AAAA", 6<<20))
	require.Error(t, err)
	assert.False(t, ok)
	assert.Contains(t, err.Error(), "b64dec output exceeds max size")
}

func TestArbiterReplaceBounded(t *testing.T) {
	// Normal replacement with capture groups matches stdlib ReplaceAllString.
	re := regexp.MustCompile(`(\w+)=(\d+)`)
	got, ok := boundedReplaceAllString(re, "a=1 b=2", "${1}:${2}")
	require.True(t, ok)
	assert.Equal(t, "a:1 b:2", got)

	// No match returns src unchanged.
	got, ok = boundedReplaceAllString(re, "no matches here", "replacement")
	require.True(t, ok)
	assert.Equal(t, "no matches here", got)

	// Multi-byte expansion bomb: 200 * 100 KiB = 20 MiB > 16 MiB.
	reA := regexp.MustCompile("a")
	_, ok = boundedReplaceAllString(reA, strings.Repeat("a", 200), strings.Repeat("X", 100*1024))
	assert.False(t, ok)

	// Zero-width regex with 1-byte replacement: 9 MiB -> 18 MiB + 1 > 16 MiB.
	// Must NOT slip past the fast path.
	reEmpty := regexp.MustCompile("")
	_, ok = boundedReplaceAllString(reEmpty, strings.Repeat("a", 9<<20), "X")
	assert.False(t, ok)

	// $0 backreference amplification bomb: 1000x "$0" on 1 MiB -> 1 GiB > 16 MiB,
	// rejected incrementally without allocating 1 GiB.
	reAll := regexp.MustCompile(".*")
	_, ok = boundedReplaceAllString(reAll, strings.Repeat("a", 1<<20), strings.Repeat("$0", 1000))
	assert.False(t, ok)

	// Empty-match-after-match parity with stdlib ReplaceAllString (`a*` on `"ab"`).
	reStar := regexp.MustCompile("a*")
	got, ok = boundedReplaceAllString(reStar, "ab", "$0X")
	require.True(t, ok)
	assert.Equal(t, reStar.ReplaceAllString("ab", "$0X"), got)

	// Pure deletion on <= 16 MiB string always stays within cap.
	got, ok = boundedReplaceAllString(reA, strings.Repeat("a", 100), "")
	require.True(t, ok)
	assert.Empty(t, got)
}

func TestArbiterStrJoinBounded(t *testing.T) {
	// Normal join ignoring non-strings matches across Legacy and VM helpers.
	gotLegacy, err := joinStringsBounded([]any{"a", 123, "b", nil, "c"}, "-")
	require.NoError(t, err)
	assert.Equal(t, "a-b-c", gotLegacy)

	gotVM, err := joinVMStringsBounded([]vm.Value{
		vm.StringValue("a"),
		vm.IntValue(123),
		vm.StringValue("b"),
		vm.NilValue(),
		vm.StringValue("c"),
	}, "-")
	require.NoError(t, err)
	assert.Equal(t, gotLegacy, gotVM)

	// Single string with huge unused separator succeeds on both paths.
	hugeSep := strings.Repeat(":", (16<<20)+1)
	gotLegacy, err = joinStringsBounded([]any{"only"}, hugeSep)
	require.NoError(t, err)
	assert.Equal(t, "only", gotLegacy)

	gotVM, err = joinVMStringsBounded([]vm.Value{vm.StringValue("only")}, hugeSep)
	require.NoError(t, err)
	assert.Equal(t, "only", gotVM)

	// Two empty strings with huge separator exceed 16 MiB and are rejected before Grow.
	_, err = joinStringsBounded([]any{"", ""}, hugeSep)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "str_join output exceeds max size")

	_, err = joinVMStringsBounded([]vm.Value{vm.StringValue(""), vm.StringValue("")}, hugeSep)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "str_join output exceeds max size")

	// Repeated 1 MiB strings exceeding 16 MiB total.
	chunk := strings.Repeat("Z", 1<<20)
	anyChunks := make([]any, 17)
	vmChunks := make([]vm.Value, 17)
	for i := range anyChunks {
		anyChunks[i] = chunk
		vmChunks[i] = vm.StringValue(chunk)
	}
	_, err = joinStringsBounded(anyChunks, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "str_join output exceeds max size")

	_, err = joinVMStringsBounded(vmChunks, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "str_join output exceeds max size")

	// Exact 16 MiB boundary succeeds.
	_, err = joinStringsBounded(anyChunks[:16], "")
	require.NoError(t, err)
	_, err = joinVMStringsBounded(vmChunks[:16], "")
	require.NoError(t, err)
}

func TestArbiterXMLInputAndOutputCaps(t *testing.T) {
	t.Run("oversized_input_rejected", func(t *testing.T) {
		task := runtimev2.GetTask("xml_cap.p", Funcs)
		defer runtimev2.PutTask(task)

		hugeXML := "<a><b>" + strings.Repeat("x", (4<<20)+1) + "</b></a>"
		expr := &ast.CallExpr{
			Name: "xml_query",
			ParamNormalized: []*ast.Node{
				ast.WrapStringLiteral(&ast.StringLiteral{Val: hugeXML}),
				ast.WrapStringLiteral(&ast.StringLiteral{Val: "/a/b"}),
			},
		}
		err := FnXML(task, expr)
		require.NotNil(t, err)
		assert.Contains(t, err.Error(), "xml_query input exceeds max size")
	})

	t.Run("valid_xml_within_cap", func(t *testing.T) {
		task := runtimev2.GetTask("xml_ok.p", Funcs)
		defer runtimev2.PutTask(task)

		expr := &ast.CallExpr{
			Name: "xml_query",
			ParamNormalized: []*ast.Node{
				ast.WrapStringLiteral(&ast.StringLiteral{Val: "<root><item>ok</item></root>"}),
				ast.WrapStringLiteral(&ast.StringLiteral{Val: "/root/item"}),
			},
		}
		err := FnXML(task, expr)
		require.Nil(t, err)
		vals, gErr := task.Regs.GetMultiRet()
		require.NoError(t, gErr)
		require.Len(t, vals, 2)
		assert.Equal(t, "ok", vals[0].V)
		assert.Equal(t, true, vals[1].V)
	})
}

func TestArbiterMatchBounded(t *testing.T) {
	multiMiB := strings.Repeat("a", 4<<20)

	// Zero-width regexes with n=-1 and huge positive n are bounded immediately.
	for _, pat := range []string{"", ".*", "(?:)", `\b`} {
		src := multiMiB
		if pat == `\b` {
			src = strings.Repeat("a ", 1<<20)
		} else if pat == ".*" {
			src = strings.Repeat("a\n", 1<<20)
		}
		re := regexp.MustCompile(pat)
		_, err := boundedMatchSubmatch(re, src, -1)
		require.Error(t, err, "pattern=%q n=-1", pat)
		assert.Contains(t, err.Error(), "match count exceeds max limit")

		_, err = boundedMatchSubmatch(re, src, 1_000_000)
		require.Error(t, err, "pattern=%q n=1000000", pat)
		assert.Contains(t, err.Error(), "match count exceeds max limit")
	}

	// Exact boundary: 10000 matches succeeds, 10001 fails.
	reA := regexp.MustCompile("a")
	matches, err := boundedMatchSubmatch(reA, strings.Repeat("a", maxMatchCount), -1)
	require.NoError(t, err)
	assert.Len(t, matches, maxMatchCount)

	_, err = boundedMatchSubmatch(reA, strings.Repeat("a", maxMatchCount+1), -1)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "match count exceeds max limit")

	// n=0 returns nil without error even on huge input.
	matches, err = boundedMatchSubmatch(regexp.MustCompile(""), multiMiB, 0)
	require.NoError(t, err)
	assert.Empty(t, matches)

	// Capture-group cell amplification: 25 groups -> max 100000/26 = 3846 matches.
	reManyGroups := regexp.MustCompile(strings.Repeat("(a)", 25))
	_, err = boundedMatchSubmatch(reManyGroups, strings.Repeat("a", 25*4000), -1)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "match total submatch count exceeds max limit")

	// Total matched bytes cap (> 16 MiB) rejected even with n=1.
	reAll := regexp.MustCompile(".*")
	_, err = boundedMatchSubmatch(reAll, strings.Repeat("x", maxMatchOutputBytes+1), 1)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "match output exceeds max size")

	// Exact 16 MiB match succeeds.
	matches, err = boundedMatchSubmatch(reAll, strings.Repeat("x", maxMatchOutputBytes), 1)
	require.NoError(t, err)
	require.Len(t, matches, 1)
	assert.Len(t, matches[0][0], maxMatchOutputBytes)
}

func TestArbiterFormatBounded(t *testing.T) {
	// Giant literal & dynamic width/precision bombs rejected in O(1).
	bombCases := []struct {
		name   string
		format string
		args   []any
		substr string
	}{
		{"giant_s", "%999999999s", []any{"x"}, "format width exceeds max limit"},
		{"giant_zero_d", "%0999999999d", []any{int64(1)}, "format width exceeds max limit"},
		{"giant_10m_s", "%10000000s", []any{"x"}, "format width exceeds max limit"},
		{"giant_prec_f", "%.999999999f", []any{1.5}, "format precision exceeds max limit"},
		{"giant_both", "%999999999.999999999f", []any{1.5}, "format width exceeds max limit"},
		{"star_pos", "%*s", []any{int64(999999999), "x"}, "format width exceeds max limit"},
		{"star_neg", "%*s", []any{int64(-999999999), "x"}, "format width exceeds max limit"},
		{"star_minint64", "%*s", []any{int64(math.MinInt64), "x"}, "format width exceeds max limit"},
		{"indexed_star", "%[1]*s", []any{int64(999999999), "x"}, "format width exceeds max limit"},
		{"indexed_star_swap", "%[2]*[1]s", []any{"x", int64(999999999)}, "format width exceeds max limit"},
		{"star_prec", "%.*f", []any{int64(999999999), 1.5}, "format precision exceeds max limit"},
		{"indexed_star_prec", "%.[1]*f", []any{int64(999999999), 1.5}, "format precision exceeds max limit"},
		{"escaped_then_bomb", "%%%999999999s", []any{"x"}, "format width exceeds max limit"},
		{"multi_medium_widths", strings.Repeat("%100000s", 200), repeatAny("x", 200), "output exceeds max size"},
		{"multi_medium_precs", strings.Repeat("%.100000f", 200), repeatAny(1.0, 200), "output exceeds max size"},
		{"reuse_arg_bomb", strings.Repeat("%[1]s", 20), []any{strings.Repeat("A", 1<<20)}, "output exceeds max size"},
		{"extra_args_bomb", "hi", repeatAny(strings.Repeat("B", 1<<20), 20), "output exceeds max size"},
		{"missing_args_bomb", strings.Repeat("%d", 2_000_000), nil, "output exceeds max size"},
		{"quote_nul_bomb", "%q", []any{strings.Repeat("\x00", 5<<20)}, "output exceeds max size"},
		{"plus_quote_utf8_bomb", "%+q", []any{strings.Repeat("中", 3<<20)}, "output exceeds max size"},
		{"hex_bomb", "%x", []any{strings.Repeat("a", 9<<20)}, "output exceeds max size"},
		{"plain_over_16m", strings.Repeat("a", maxFmtOutputBytes+1), nil, "output exceeds max size"},
		{"nan_map_reuse_bomb", strings.Repeat("%[1]v", 20), []any{map[string]any{"x": math.NaN(), "s": strings.Repeat("A", 1<<20)}}, "output exceeds max size"},
	}

	for _, tc := range bombCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := boundedFormat("strfmt", tc.format, tc.args)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.substr)
		})
	}

	// Escaped %% followed by digits is literal text and MUST succeed.
	got, err := boundedFormat("strfmt", "%%999999999s", nil)
	require.NoError(t, err)
	assert.Equal(t, "%999999999s", got)

	// %.5s on a >16 MiB string truncates to 5 bytes and succeeds cleanly.
	got, err = boundedFormat("strfmt", "%.5s", []any{strings.Repeat("Z", maxFmtOutputBytes+100)})
	require.NoError(t, err)
	assert.Equal(t, "ZZZZZ", got)

	// Cyclic container rejected cleanly without stack overflow.
	cyc := map[string]any{}
	cyc["self"] = cyc
	_, err = boundedFormat("printf", "%v", []any{cyc})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cyclic")
}

func repeatAny(v any, n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = v
	}
	return out
}

func TestArbiterStrSplitBounded(t *testing.T) {
	// Empty separator over multi-MiB string rejected before allocation.
	huge := strings.Repeat("a", 8<<20)
	_, err := splitStringBounded(huge, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "str_split result exceeds max elements")

	_, err = splitStringVMBounded(huge, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "str_split result exceeds max elements")

	// Exact boundary: 100,000 parts succeeds, 100,001 fails for both sep="" and sep=",".
	exactEmpty := strings.Repeat("x", maxStrSplitParts)
	gotAny, err := splitStringBounded(exactEmpty, "")
	require.NoError(t, err)
	assert.Len(t, gotAny, maxStrSplitParts)

	gotVM, err := splitStringVMBounded(exactEmpty, "")
	require.NoError(t, err)
	assert.Len(t, gotVM, maxStrSplitParts)

	_, err = splitStringBounded(exactEmpty+"x", "")
	require.Error(t, err)
	_, err = splitStringVMBounded(exactEmpty+"x", "")
	require.Error(t, err)

	exactComma := strings.Repeat(",", maxStrSplitParts-1)
	gotAny, err = splitStringBounded(exactComma, ",")
	require.NoError(t, err)
	assert.Len(t, gotAny, maxStrSplitParts)

	gotVM, err = splitStringVMBounded(exactComma, ",")
	require.NoError(t, err)
	assert.Len(t, gotVM, maxStrSplitParts)

	_, err = splitStringBounded(exactComma+",", ",")
	require.Error(t, err)
	_, err = splitStringVMBounded(exactComma+",", ",")
	require.Error(t, err)

	// Invalid UTF-8 parity with strings.Split(s, "").
	badUTF8 := "a\xff\xfe中b"
	want := strings.Split(badUTF8, "")
	gotAny, err = splitStringBounded(badUTF8, "")
	require.NoError(t, err)
	gotVM, err = splitStringVMBounded(badUTF8, "")
	require.NoError(t, err)
	require.Len(t, gotAny, len(want))
	require.Len(t, gotVM, len(want))
	for i, w := range want {
		assert.Equal(t, w, gotAny[i])
		assert.Equal(t, w, gotVM[i].Str)
	}
}

func TestArbiterJSONURLUASQLDateBounds(t *testing.T) {
	// load_json oversized input and deep nesting.
	_, _, _, err := loadJSONBounded(strings.Repeat(" ", maxJSONInputBytes+1))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "load_json input exceeds max size")

	_, _, ok, err := loadJSONBounded(strings.Repeat("[", maxJSONNestingDepth+1) + "1" + strings.Repeat("]", maxJSONNestingDepth+1))
	require.NoError(t, err)
	assert.False(t, ok)

	// gjson oversized input and multipath amplification.
	_, _, err = gjsonGetBounded(strings.Repeat(" ", maxJSONInputBytes+1), "a")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "gjson input exceeds max size")

	doc100K := `{"a":"` + strings.Repeat("x", 100<<10) + `"}`
	mp := "[" + strings.Repeat("a,", 200) + "a]"
	_, _, err = gjsonGetBounded(doc100K, mp)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "gjson multipath fan-out exceeds max limit")

	doc1M := `{"a":"` + strings.Repeat("x", 1<<20) + `"}`
	mp20 := "[" + strings.Repeat("a,", 19) + "a]"
	_, _, err = gjsonGetBounded(doc1M, mp20)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "gjson result exceeds max size")

	// dump_json oversized indent and cyclic container.
	_, _, err = dumpJSONBounded(map[string]any{"a": 1}, strings.Repeat(" ", maxDumpJSONIndentBytes+1))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dump_json indent exceeds max size")

	// url_parse oversized URL and query params.
	_, _, err = parseURLBounded("http://example.com/" + strings.Repeat("a", maxURLParseInputBytes))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "url_parse input exceeds max size")

	_, _, err = parseURLBounded("http://example.com/?" + strings.Repeat("k=1&", maxURLQueryParams))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "url_parse query parameters exceed max limit")

	// sql_cover oversized input.
	_, _, err = sqlCoverBounded("SELECT " + strings.Repeat("1+", maxSQLCoverInputBytes/2))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sql_cover input exceeds max size")

	// parse_date oversized input returns errDateNoMatch quickly.
	_, err = TimestampHandle(strings.Repeat("1", maxParseDateInputBytes+100), "UTC")
	require.Error(t, err)

	// user_agent concurrent cache hammer under -race + mutation isolation.
	uas := []string{
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
		"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)",
		strings.Repeat("CustomUA/1.0 ", 400), // > maxCachedUserAgentBytes -> bypasses cache
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				m := UserAgentHandle(uas[(id+i)%len(uas)])
				m["browser"] = "mutated"
			}
		}(g)
	}
	wg.Wait()
	fresh := UserAgentHandle(uas[0])
	assert.Equal(t, "Chrome", fresh["browser"])
}

func measureAllocDelta(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	if after.TotalAlloc < before.TotalAlloc {
		return 0
	}
	return after.TotalAlloc - before.TotalAlloc
}

func makeDAGList(leaf any, doublings int) []any {
	cur := []any{leaf}
	for range doublings {
		cur = []any{cur, cur}
	}
	return cur
}

func TestArbiterRedTeamPreAllocBombsLowMemory(t *testing.T) {
	// Keep each bomb rejection well below 8 MiB of heap allocations (previously 134–734 MiB).
	const maxRejectedAlloc = 8 << 20

	t.Run("defect1_trigger_dag_plus_cycle", func(t *testing.T) {
		big := makeDAGList("0123456789abcdef", 20)
		cyc := map[string]any{}
		cyc["self"] = cyc
		dimTags := map[string]any{"a": big, "b": cyc}
		var err error
		alloc := measureAllocDelta(func() {
			err = validateContainer("trigger dimension_tags", dimTags, maxFmtOutputBytes, 0)
		})
		require.Error(t, err)
		assert.Less(t, alloc, uint64(maxRejectedAlloc))

		dag21 := makeDAGList("0123456789abcdef", 21)
		alloc = measureAllocDelta(func() {
			err = validateContainer("trigger dimension_tags", map[string]any{"k": dag21}, maxFmtOutputBytes, 0)
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds max size")
		assert.Less(t, alloc, uint64(maxRejectedAlloc))
	})

	t.Run("defect2a_strfmt_unused_and_multi_containers", func(t *testing.T) {
		// 18 doublings of 16-byte string = ~6.8 MiB JSON.
		dag18 := makeDAGList("0123456789abcdef", 18)
		args16 := make([]any, 16)
		for i := range args16 {
			args16[i] = dag18
		}
		// Only %[1]s used: args[1..15] must NOT be marshaled (previously 641 MiB!).
		var out1, out16 string
		var err error
		alloc1 := measureAllocDelta(func() {
			out1, err = boundedFormat("strfmt", "%[1]s", args16[:1])
		})
		require.NoError(t, err)
		alloc16 := measureAllocDelta(func() {
			out16, err = boundedFormat("strfmt", "%[1]s", args16)
		})
		require.NoError(t, err)
		assert.Equal(t, out1, out16)
		assert.Greater(t, len(out16), 4<<20)
		assert.LessOrEqual(t, alloc16, alloc1+(4<<20), "unused container args must not be marshaled")

		// 4 referenced ~6.8 MiB containers (> 16 MiB total) rejected BEFORE json.Marshal.
		alloc := measureAllocDelta(func() {
			_, err = boundedFormat("strfmt", "%s%s%s%s", args16[:4])
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "output exceeds max size")
		assert.Less(t, alloc, uint64(maxRejectedAlloc))
	})

	t.Run("defect2b_strfmt_scalar_verb_amplification", func(t *testing.T) {
		fmtF := strings.Repeat("%[1]f", 200000)
		var err error
		alloc := measureAllocDelta(func() {
			_, err = boundedFormat("strfmt", fmtF, []any{math.MaxFloat64})
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "output exceeds max size")
		assert.Less(t, alloc, uint64(maxRejectedAlloc))

		fmtB := strings.Repeat("%[1]b", 300000)
		alloc = measureAllocDelta(func() {
			_, err = boundedFormat("strfmt", fmtB, []any{int64(math.MinInt64)})
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "output exceeds max size")
		assert.Less(t, alloc, uint64(maxRejectedAlloc))

		fmtP := strings.Repeat("%[1]p", 20)
		bigStr := strings.Repeat("A", 1<<20)
		alloc = measureAllocDelta(func() {
			_, err = boundedFormat("strfmt", fmtP, []any{bigStr})
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "output exceeds max size")
		assert.Less(t, alloc, uint64(maxRejectedAlloc))
	})

	t.Run("defect2c_strfmt_space_and_alt_hex_expansion", func(t *testing.T) {
		s8m := strings.Repeat("a", 8<<20)
		s6m := strings.Repeat("a", 6<<20)
		for _, tc := range []struct {
			name, format, input string
		}{
			{"alt_space_x", "%# x", s8m},
			{"alt_space_X", "%# X", s8m},
			{"space_x", "% x", s6m},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var err error
				alloc := measureAllocDelta(func() {
					_, err = boundedFormat("strfmt", tc.format, []any{tc.input})
				})
				require.Error(t, err)
				assert.Contains(t, err.Error(), "output exceeds max size")
				assert.Less(t, alloc, uint64(maxRejectedAlloc))
			})
		}
	})

	t.Run("defect3_dump_json_escape_and_int_and_nan_sharpv", func(t *testing.T) {
		lt15m := strings.Repeat("<", 15<<20)
		var err error
		alloc := measureAllocDelta(func() {
			_, _, err = dumpJSONBounded(lt15m, "")
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "dump_json output exceeds max size")
		assert.Less(t, alloc, uint64(maxRejectedAlloc))

		dagMinInt := makeDAGList(int64(math.MinInt64), 20)
		alloc = measureAllocDelta(func() {
			_, _, err = dumpJSONBounded(dagMinInt, "")
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "dump_json output exceeds max size")
		assert.Less(t, alloc, uint64(maxRejectedAlloc))

		nanMap := map[string]any{"x": math.NaN(), "s": strings.Repeat("\x00", 4<<20)}
		alloc = measureAllocDelta(func() {
			_, err = boundedFormat("strfmt", "%[1]#v%[1]#v%[1]#v%[1]#v", []any{nanMap})
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "output exceeds max size")
		assert.Less(t, alloc, uint64(maxRejectedAlloc))
	})

	t.Run("defect4_gjson_multipath_pipes_pretty_group_tostr", func(t *testing.T) {
		doc1m := `{"a":"` + strings.Repeat("x", 1<<20) + `","b":"ok"}`
		mp81 := "[" + strings.Repeat("a,", 80) + "a]"
		mp20 := "[" + strings.Repeat("a,", 19) + "a]"
		var err error
		var ok bool

		alloc := measureAllocDelta(func() {
			_, _, err = gjsonGetBounded(doc1m, mp81)
		})
		require.Error(t, err)
		assert.Less(t, alloc, uint64(maxRejectedAlloc))

		alloc = measureAllocDelta(func() {
			_, _, err = gjsonGetBounded(doc1m, mp20)
		})
		require.Error(t, err)
		assert.Less(t, alloc, uint64(maxRejectedAlloc))

		// Exponential chained pipes on tiny 24-byte doc.
		tinyDoc := `{"a":"0123456789abcdef"}`
		expPipes := strings.TrimSuffix(strings.Repeat("[@this,@this]|", 20), "|")
		alloc = measureAllocDelta(func() {
			_, _, err = gjsonGetBounded(tinyDoc, expPipes)
		})
		require.Error(t, err)
		assert.Less(t, alloc, uint64(maxRejectedAlloc))

		// @pretty on 8000-deep JSON (previously 734 MiB!) returns (nil, false) with ~0 alloc.
		deep8000 := strings.Repeat("[", 8000) + "1" + strings.Repeat("]", 8000)
		alloc = measureAllocDelta(func() {
			_, ok, err = gjsonGetBounded(deep8000, "@pretty")
		})
		require.NoError(t, err)
		assert.False(t, ok)
		assert.Less(t, alloc, uint64(maxRejectedAlloc))

		// @pretty at depth 256 with 100k elements rejected before pretty-printing.
		shallowWide := strings.Repeat("[", 256) + strings.Repeat("1,", 100000) + "1" + strings.Repeat("]", 256)
		alloc = measureAllocDelta(func() {
			_, _, err = gjsonGetBounded(shallowWide, "@pretty")
		})
		require.Error(t, err)
		assert.Less(t, alloc, uint64(maxRejectedAlloc))

		// @group key repetition bomb (nested inside object).
		groupDoc := `{"data":{"` + strings.Repeat("k", 50<<10) + `":[` + strings.Repeat("1,", 500) + `1]}}`
		alloc = measureAllocDelta(func() {
			_, _, err = gjsonGetBounded(groupDoc, "data.@group")
		})
		require.Error(t, err)
		assert.Less(t, alloc, uint64(maxRejectedAlloc))

		// Legitimate multipath extracting small fields from a 2 MiB doc still succeeds.
		bigLog := `{"blob":"` + strings.Repeat("z", 2<<20) + `","f1":"a","f2":"b","f3":"c","f4":"d","f5":"e","f6":"f","f7":"g","f8":"h","f9":"i","f10":"j"}`
		res, ok, err := gjsonGetBounded(bigLog, "{f1,f2,f3,f4,f5,f6,f7,f8,f9,f10}")
		require.NoError(t, err)
		require.True(t, ok)
		assert.Contains(t, res.Raw, `"f10":"j"`)
	})

	t.Run("round2_nan_container_verb_amplification", func(t *testing.T) {
		nanInts := make([]any, 101)
		nanInts[0] = math.NaN()
		for i := 1; i < len(nanInts); i++ {
			nanInts[i] = int64(1)
		}
		var err error
		alloc := measureAllocDelta(func() {
			_, err = boundedFormat("strfmt", "%1000000v", []any{nanInts})
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "output exceeds max size")
		assert.Less(t, alloc, uint64(maxRejectedAlloc))

		nanFloats := make([]any, 101)
		nanFloats[0] = math.NaN()
		for i := 1; i < len(nanFloats); i++ {
			nanFloats[i] = 1.5
		}
		alloc = measureAllocDelta(func() {
			_, err = boundedFormat("strfmt", "%.1000000f", []any{nanFloats})
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "output exceeds max size")
		assert.Less(t, alloc, uint64(maxRejectedAlloc))

		nanHexMap := map[string]any{"x": math.NaN(), "s": strings.Repeat("a", 5<<20)}
		alloc = measureAllocDelta(func() {
			_, err = boundedFormat("strfmt", "%# x", []any{nanHexMap})
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "output exceeds max size")
		assert.Less(t, alloc, uint64(maxRejectedAlloc))

		nanKeyMap := map[string]any{"x": math.NaN()}
		for i := range 20 {
			nanKeyMap[strings.Repeat("k", i+1)] = int64(i)
		}
		alloc = measureAllocDelta(func() {
			_, err = boundedFormat("strfmt", "%1000000v", []any{nanKeyMap})
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "output exceeds max size")
		assert.Less(t, alloc, uint64(maxRejectedAlloc))
	})

	t.Run("round2_gjson_bare_paren_quote_dotpipe_query_bypasses", func(t *testing.T) {
		pipe22 := strings.Repeat("[@this,@this]|", 22) + "@this"
		dotPipe22 := strings.Repeat("[@this,@this].", 22) + "[@this,@this]"
		cases := []struct {
			name, doc, path string
		}{
			{"bare_paren_pipe", `{"(": "0123456789abcdef"}`, "(|" + pipe22},
			{"bare_quote_pipe", `{"\"": "0123456789abcdef"}`, `"` + "|" + pipe22},
			{"query_smuggled_pipe", `[{"a":"0123456789abcdef"}]`, `#(` + pipe22 + `=="x")`},
			{"dot_pipe_chain", `{"a":"0123456789abcdef"}`, dotPipe22},
			{"unknown_mod_brace_pipe", `{"@foo:{": "0123456789abcdef"}`, "@foo:{|" + pipe22},
			{"unclosed_mod_arg", `{"a":"0123456789abcdef"}`, `@this:{"x":"|` + pipe22},
			{"unclosed_query_paren", `{"a":1}`, `#(a=="unclosed|` + pipe22},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var err error
				alloc := measureAllocDelta(func() {
					_, _, err = gjsonGetBounded(tc.doc, tc.path)
				})
				require.Error(t, err)
				assert.Less(t, alloc, uint64(maxRejectedAlloc))
			})
		}

		// Legitimate bare `(`, bare `"`, `#(name=="a|b")`, and `@pretty:{...}` still succeed.
		res, ok, err := gjsonGetBounded(`{"(": 1, "\"": 2}`, "(")
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, int64(1), res.Int())

		res, ok, err = gjsonGetBounded(`{"(": 1, "\"": 2}`, `"`)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, int64(2), res.Int())

		res, ok, err = gjsonGetBounded(`{"friends":[{"name":"a|b","age":44}]}`, `friends.#(name=="a|b").age`)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, int64(44), res.Int())

		res, ok, err = gjsonGetBounded(`{"a":1,"b":2}`, `{a,b}|@pretty:{"sortKeys":true,"indent":"  "}`)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Contains(t, res.Raw, `"a": 1`)
	})
}
