// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/token"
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

type countingLogWriter struct {
	calls atomic.Int32
}

func (w *countingLogWriter) Push(index string, data any) (map[string]any, error) {
	w.calls.Add(1)
	return map[string]any{"ok": true, "accepted": int64(1), "error": ""}, nil
}

type countingHTTPCli struct {
	calls atomic.Int32
}

func (c *countingHTTPCli) Request(method, url string, headers map[string]any, body any) (map[string]any, error) {
	c.calls.Add(1)
	return map[string]any{"status_code": 200, "body": "ok"}, nil
}

type countingDFCall struct {
	calls atomic.Int32
}

func (c *countingDFCall) Call(name string, kwargs map[string]any) map[string]any {
	c.calls.Add(1)
	return map[string]any{"ok": true}
}

type mockDQLRespCli struct {
	resp map[string]any
	err  error
}

func (m *mockDQLRespCli) Query(pos token.LnColPos, q, qTyp string, limit, offset, slimit int64, timeRange []any, alignTime, disableSampling bool, uuids ...string) (map[string]any, error) {
	return m.resp, m.err
}

func (m *mockDQLRespCli) TimeRange() []int64 { return nil }

func TestHardening_P0_04_SideEffectPolicyEnforcement(t *testing.T) {
	t.Run("replay_and_shadow_zero_production_calls", func(t *testing.T) {
		for _, prof := range []execctx.ExecutionProfile{execctx.ProfileReplay, execctx.ProfileShadow} {
			t.Run(string(prof), func(t *testing.T) {
				writer := &countingLogWriter{}
				httpCli := &countingHTTPCli{}
				dfCli := &countingDFCall{}
				tr := trigger.NewTr()

				sess, _, _ := newTestSession(t, prof, nil, nil)
				out, err := runScriptWithFuncs(t, Funcs, `
pl = push_log({"fields": {"message": "sim"}}, index="sec")
hr = http_request("GET", "https://example.com")
cf = call_func("remote_fn", {"a": 1})
trigger("hit", "high", {"k": "v"}, {"r": 1})
j, _ = dump_json({"pl": pl, "hr": hr, "cf": cf})
printf("%s", j)
`, map[runtimev2.TaskP]any{
					PSession:    sess,
					PLogWriter:  writer,
					PHTTPClient: httpCli,
					PCallFunc:   dfCli,
					PTrigger:    tr,
				})
				require.NoError(t, err)

				// ZERO production calls!
				assert.Equal(t, int32(0), writer.calls.Load(), "replay/shadow must NOT call production LogWriter")
				assert.Equal(t, int32(0), httpCli.calls.Load(), "replay/shadow must NOT call production HTTPClient")
				assert.Equal(t, int32(0), dfCli.calls.Load(), "replay/shadow must NOT call production DFCall")
				assert.Empty(t, tr.Result(), "replay/shadow must NOT call production Trigger")

				var res map[string]map[string]any
				require.NoError(t, json.Unmarshal([]byte(out), &res))
				assert.Equal(t, true, res["pl"]["recorded"])
				assert.Equal(t, true, res["hr"]["recorded"])
				assert.Equal(t, true, res["cf"]["recorded"])

				outcome, err := sess.Commit(context.Background(), nil, 0, "", false)
				require.NoError(t, err)
				require.Len(t, outcome.RecordedSideEffects, 4)
				names := []string{
					outcome.RecordedSideEffects[0].FuncName,
					outcome.RecordedSideEffects[1].FuncName,
					outcome.RecordedSideEffects[2].FuncName,
					outcome.RecordedSideEffects[3].FuncName,
				}
				assert.Equal(t, []string{"push_log", "http_request", "call_func", "trigger"}, names)
			})
		}
	})

	t.Run("detect_default_policy_denies_push_log_http_and_call_func_allows_trigger", func(t *testing.T) {
		writer := &countingLogWriter{}
		httpCli := &countingHTTPCli{}
		dfCli := &countingDFCall{}
		tr := trigger.NewTr()
		sess, _, _ := newTestSession(t, execctx.ProfileDetect, nil, nil)

		priv := map[runtimev2.TaskP]any{
			PSession:    sess,
			PLogWriter:  writer,
			PHTTPClient: httpCli,
			PCallFunc:   dfCli,
			PTrigger:    tr,
		}

		// Compile-time ceiling: ProfileDetect excludes push_log, http_request, call_func.
		detectFns := FuncsForProfile(execctx.ProfileDetect)
		assert.NotContains(t, detectFns, "push_log")
		assert.NotContains(t, detectFns, "http_request")
		assert.NotContains(t, detectFns, "call_func")
		assert.Contains(t, detectFns, "trigger")

		// Runtime ceiling: even if Funcs is passed and SideEffectPolicy allows them,
		// ProfileDetect MUST deny http_request, call_func, and push_log while allowing trigger.
		sess.Context().SideEffectPolicy = execctx.SideEffectPolicy{
			HTTPRequest: execctx.SideEffectAllow,
			CallFunc:    execctx.SideEffectAllow,
			PushLog:     execctx.SideEffectAllow,
			SignalEmit:  execctx.SideEffectAllow,
		}

		_, err := runScriptWithFuncs(t, Funcs, `http_request("GET", "https://example.com")`, priv)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "denied by side-effect policy")
		assert.Equal(t, int32(0), httpCli.calls.Load())

		_, err = runScriptWithFuncs(t, Funcs, `call_func("fn", {})`, priv)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "denied by side-effect policy")
		assert.Equal(t, int32(0), dfCli.calls.Load())

		_, err = runScriptWithFuncs(t, Funcs, `push_log({"fields": {"m": "ok"}})`, priv)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "denied by side-effect policy")
		assert.Equal(t, int32(0), writer.calls.Load())

		_, err = runScriptWithFuncs(t, Funcs, `trigger("ok", "high")`, priv)
		require.NoError(t, err)
		assert.Empty(t, tr.Result(), "Detect with PSession must route trigger() into session outbox, not standalone Trigger")
		lease, err := sess.Txn().Partition(), error(nil)
		_ = lease
		// Verify staged trigger commits via session outbox.
		clk := sess.Context().Clock
		memStore := state.NewMemoryStore(state.WithClock(clk))
		sess2, ec2, _ := newTestSession(t, execctx.ProfileDetect, memStore, clk)
		priv2 := map[runtimev2.TaskP]any{
			PSession: sess2,
			PTrigger: trigger.NewTr(),
		}
		_, err = runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `trigger("ok", "high", {"k": "v"})`, priv2)
		require.NoError(t, err)
		l2, err := memStore.AcquireLease(context.Background(), state.PartitionKeyFromContext(ec2), "w", time.Minute, clk.Now().UnixMilli())
		require.NoError(t, err)
		out2, err := sess2.Commit(context.Background(), l2, clk.Now().UnixMilli(), "c", true)
		require.NoError(t, err)
		require.Len(t, out2.EmittedTriggers, 1)
		assert.Equal(t, "ok", out2.EmittedTriggers[0].Result)
		assert.Equal(t, "high", out2.EmittedTriggers[0].Status)
	})

	t.Run("judge_denies_all_side_effects_even_with_full_fn_table", func(t *testing.T) {
		writer := &countingLogWriter{}
		httpCli := &countingHTTPCli{}
		dfCli := &countingDFCall{}
		tr := trigger.NewTr()
		sess, _, _ := newTestSession(t, execctx.ProfileJudge, nil, nil)
		priv := map[runtimev2.TaskP]any{
			PSession:    sess,
			PLogWriter:  writer,
			PHTTPClient: httpCli,
			PCallFunc:   dfCli,
			PTrigger:    tr,
		}
		for _, script := range []string{
			`push_log({"fields": {"m": "x"}})`,
			`http_request("GET", "https://example.com")`,
			`call_func("fn", {})`,
			`trigger("x", "high")`,
		} {
			_, err := runScriptWithFuncs(t, Funcs, script, priv)
			require.Error(t, err, "judge must deny %s", script)
		}
		assert.Equal(t, int32(0), writer.calls.Load())
		assert.Equal(t, int32(0), httpCli.calls.Load())
		assert.Equal(t, int32(0), dfCli.calls.Load())
		assert.Empty(t, tr.Result())
	})
}

func TestHardening_P0_14_FnDQLMarksSessionIncomplete(t *testing.T) {
	cases := []struct {
		name string
		resp map[string]any
	}{
		{"http_500", map[string]any{"status_code": 500, "series": []any{}}},
		{"error_code", map[string]any{"status_code": 200, "error_code": "kodo.timeout", "series": []any{}}},
		{"partial_true", map[string]any{"status_code": 200, "partial": true, "series": []any{}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
			store := state.NewMemoryStore(state.WithClock(clk))
			sess, ec, _ := newTestSession(t, execctx.ProfileDetect, store, clk)

			_, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `
r = dql("L::re(.*)")
state_put("k", "v")
`, map[runtimev2.TaskP]any{
				PSession: sess,
				PDQLCli:  &mockDQLRespCli{resp: tc.resp},
			})
			require.NoError(t, err)
			assert.True(t, sess.IsDQLIncomplete(), "fn_dql must auto-mark session incomplete for %s", tc.name)

			lease, err := store.AcquireLease(context.Background(), state.PartitionKeyFromContext(ec), "w", time.Minute, clk.Now().UnixMilli())
			require.NoError(t, err)
			_, err = sess.Commit(context.Background(), lease, clk.Now().UnixMilli(), "cur", true)
			require.ErrorIs(t, err, session.ErrIncompleteExecution)
		})
	}
}

func TestHardening_P2_01_FuncsForProfileDeepCopy(t *testing.T) {
	// FuncsForProfile preserves exact *runtimev2.Fn pointer identity for VM
	// registry promotion and ProgramCache fingerprinting while isolating the map.
	f1 := FuncsForProfile(execctx.ProfileDetect)
	f2 := FuncsForProfile(execctx.ProfileDetect)
	assert.Same(t, Funcs["len"], f1["len"])
	assert.Same(t, f1["state_get"], f2["state_get"])

	delete(f1, "len")
	assert.Contains(t, f2, "len", "mutating returned map must not affect internal registry")

	// Legacy Funcs MUST NOT contain any of the 10 new stateful builtins.
	assert.Len(t, Funcs, 44)
	for name := range statefulFuncs {
		assert.NotContains(t, Funcs, name)
	}

	// ExportProfileFuncsForDocs deep-copies *runtimev2.Fn and nested Params for inspection.
	docFns := ExportProfileFuncsForDocs(execctx.ProfileDetect)
	origName := statefulFuncs["state_get"].Desc.Params[0].Name
	assert.NotSame(t, statefulFuncs["state_get"], docFns["state_get"])

	docFns["state_get"].Call = nil
	docFns["state_get"].Desc.Params[0].Name = "tampered"

	assert.NotNil(t, statefulFuncs["state_get"].Call)
	assert.Equal(t, origName, statefulFuncs["state_get"].Desc.Params[0].Name)

	docFns2 := ExportProfileFuncsForDocs(execctx.ProfileDetect)
	assert.NotNil(t, docFns2["state_get"].Call)
	assert.Equal(t, origName, docFns2["state_get"].Desc.Params[0].Name)
}

func TestHardening_P2_02_ExecContextDeepCopyAndNilTaskGuard(t *testing.T) {
	// Nil task must return PlError without panicking.
	require.NotPanics(t, func() {
		plErr := FnExecContext(nil, nil)
		require.NotNil(t, plErr)
	})

	// Mutating nested map inside script must NOT mutate original execCtx.Input.
	nested := map[string]any{"secret": "original"}
	ec := &execctx.Context{
		RuleID:  "r1",
		Profile: execctx.ProfileDetect,
		Input:   map[string]any{"nested": nested},
	}
	_, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `
c = exec_context()
c["input"]["nested"]["secret"] = "tampered"
`, map[runtimev2.TaskP]any{
		PExecContext: ec,
	})
	require.NoError(t, err)
	assert.Equal(t, "original", nested["secret"], "script mutation must not leak back into execCtx.Input")
}

func TestHardening_P2_06_TimeNowSessionClockPrecisionAndParseDate(t *testing.T) {
	t.Run("time_now_uses_PSession_clock_and_validates_precision", func(t *testing.T) {
		fixed := time.Date(2032, 8, 10, 5, 6, 7, 0, time.UTC)
		sess, _, _ := newTestSession(t, execctx.ProfileDetect, nil, execctx.NewVirtualClock(fixed))

		out, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `printf("%d", time_now("s"))`, map[runtimev2.TaskP]any{
			PSession: sess,
		})
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf("%d", fixed.Unix()), out)

		_, err = runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `time_now("invalid_unit")`, map[runtimev2.TaskP]any{
			PSession: sess,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid time_now precision")
	})

	t.Run("parse_date_default_year_uses_target_location_and_fixed_offset", func(t *testing.T) {
		// 2026-12-31 20:00 UTC is already 2027-01-01 04:00 in +08:00!
		now := time.Date(2026, 12, 31, 20, 0, 0, 0, time.UTC)
		got, err := timestampHandleWithNow("14 May 19:11:40.164", "+8", now)
		require.NoError(t, err)
		want := time.Date(2027, 5, 14, 19, 11, 40, 164000000, time.FixedZone("+8", 8*3600)).UnixNano()
		assert.Equal(t, want, got, "default year must use now.In(loc).Year()")

		// "+0" in July MUST be fixed UTC+0 (NOT Europe/London BST +1!).
		gotZero, err := timestampHandleWithNow("2026-07-01 12:00:00", "+0", now)
		require.NoError(t, err)
		wantZero := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC).UnixNano()
		assert.Equal(t, wantZero, gotZero, "+0 must use FixedZone(0), not Europe/London DST")

		// Explicit ISO-8601 "Z" suffix must parse in time.UTC regardless of target/local timezone.
		gotUTC, err := timestampHandleWithNow("2021-05-27T06:54:14.760Z", "+8", now)
		require.NoError(t, err)
		wantUTC := time.Date(2021, 5, 27, 6, 54, 14, 760000000, time.UTC).UnixNano()
		assert.Equal(t, wantUTC, gotUTC)
	})
}

type mockDQLViewCli struct {
	view     *dql.QueryView
	viewErr  error
	lastCtx  context.Context
	viewCall atomic.Int32
	rawCall  atomic.Int32
	rawResp  map[string]any
	rawErr   error
}

func (m *mockDQLViewCli) Query(pos token.LnColPos, q, qTyp string, limit, offset, slimit int64, timeRange []any, alignTime, disableSampling bool, uuids ...string) (map[string]any, error) {
	m.rawCall.Add(1)
	return m.rawResp, m.rawErr
}

func (m *mockDQLViewCli) TimeRange() []int64 { return nil }

func (m *mockDQLViewCli) QueryView(ctx context.Context, req dql.QueryRequest) (*dql.QueryView, error) {
	m.viewCall.Add(1)
	m.lastCtx = ctx
	return m.view, m.viewErr
}

func TestHardening_P01_FastAppendMemoryQuotaPreCheck(t *testing.T) {
	reg := BuildArbiterVMRegistry(Funcs)
	spec, ok := reg.Lookup("append")
	require.True(t, ok)
	require.NotNil(t, spec.Invoke, "append should use fastAppend in Legacy registry")

	stmts, err := parser.ParsePipeline("append_oom.p", `
a = [1, 2, 3, 4]
for i = 0; i < 1000; i += 1 {
	a = append(a, i, i, i, i)
}
`)
	require.NoError(t, err)
	prog, err := vm.CompileAST("append_oom.p", stmts, vm.CompileOptions{
		Profile:  vm.ProfileArbiterV2,
		Registry: reg,
	})
	require.NoError(t, err)

	err = vm.Run(prog, vm.ExecOptions{
		PrivateV2: map[runtimev2.TaskP]any{
			PMemBudget: NewMemBudget(64 * 1024),
		},
	})
	require.Error(t, err)
	require.True(t, errors.Is(err, vm.ErrMemoryLimitExceeded), "expected ErrMemoryLimitExceeded, got: %v", err)
}

func TestHardening_P01_RegistryProfileEffectsAndNoBypass(t *testing.T) {
	// 1. Legacy registry has exact 44 builtins; profiled Detect registry has 51 (44 - 3 + 10).
	legReg := BuildArbiterVMRegistry(Funcs)
	assert.Equal(t, 44, legReg.Len())

	detFns := FuncsForProfile(execctx.ProfileDetect)
	detReg := BuildArbiterVMRegistryWithProfile(detFns, execctx.ProfileDetect)
	assert.Same(t, detReg, BuildArbiterVMRegistryWithProfile(FuncsForProfile(execctx.ProfileDetect), execctx.ProfileDetect))
	assert.Equal(t, len(detFns), detReg.Len())

	// 2. All 10 stateful builtins must be non-EffectPure and NoLocalMutation=false.
	for name := range statefulFuncs {
		spec, ok := detReg.Lookup(name)
		require.True(t, ok, "missing stateful builtin %s", name)
		assert.NotEqual(t, vm.EffectPure, spec.Effects, "%s must not be EffectPure", name)
		assert.False(t, spec.NoLocalMutation, "%s must have NoLocalMutation=false", name)
		assert.Nil(t, spec.Invoke, "%s must not use fastInvoke", name)
		assert.NotNil(t, spec.RawInvoke, "%s must use RawInvoke", name)
	}

	// 3. Verified host-sensitive builtins remain on fastInvoke under profiles
	// while enforcing virtual clock, side-effect policy, and session semantics.
	repReg := BuildArbiterVMRegistryWithProfile(FuncsForProfile(execctx.ProfileReplay), execctx.ProfileReplay)
	for _, name := range []string{"time_now", "parse_date", "dql", "trigger", "push_log"} {
		spec, ok := repReg.Lookup(name)
		require.True(t, ok, "missing %s in replay registry", name)
		assert.NotNil(t, spec.Invoke, "%s should retain verified fastInvoke under profile", name)
	}

	// 4. Even unprofiled BuildArbiterVMRegistry cannot bypass PClock on VM!
	fixed := time.Date(2034, 5, 6, 7, 8, 9, 0, time.UTC)
	stmts, err := parser.ParsePipeline("clock_vm.p", `ts = time_now("s"); d, ok = parse_date("14 May 19:11:40.164", "UTC"); printf("%d:%d:%v", ts, d, ok)`)
	require.NoError(t, err)
	stmts, _ = PlanCalls(stmts, Funcs, legReg)
	prog, err := vm.CompileAST("clock_vm.p", stmts, vm.CompileOptions{Profile: vm.ProfileArbiterV2, Registry: legReg})
	require.NoError(t, err)
	var out strings.Builder
	require.NoError(t, vm.Run(prog, vm.ExecOptions{
		PrivateV2: map[runtimev2.TaskP]any{
			PClock:  execctx.NewVirtualClock(fixed),
			PStdout: &out,
		},
	}))
	wantDate := time.Date(2034, 5, 14, 19, 11, 40, 164000000, time.UTC).UnixNano()
	assert.Equal(t, fmt.Sprintf("%d:%d:true", fixed.Unix(), wantDate), out.String())
}

func TestHardening_P01_FnDQLContextPropagationAndViewOnly(t *testing.T) {
	t.Run("viewOnly_propagates_PContext_and_marks_incomplete_on_view_errors", func(t *testing.T) {
		clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
		sess, _, _ := newTestSession(t, execctx.ProfileReplay, nil, clk)

		ctxKey := struct{}{}
		runCtx := context.WithValue(context.Background(), ctxKey, "req-123")
		cli := &mockDQLViewCli{
			view: &dql.QueryView{
				StatusCode: 200,
				ErrorCode:  "kodo.partial_timeout",
			},
		}

		// Use Replay profile so viewOnly stays active when series is only read via dql_series_first.
		reg := BuildArbiterVMRegistryWithProfile(FuncsForProfile(execctx.ProfileReplay), execctx.ProfileReplay)
		stmts, err := parser.ParsePipeline("view_err.p", `
r = dql("L::re(.*)")
h = dql_series_first(r, "host")
`)
		require.NoError(t, err)
		stmts, _ = PlanCalls(stmts, FuncsForProfile(execctx.ProfileReplay), reg)
		prog, err := vm.CompileAST("view_err.p", stmts, vm.CompileOptions{Profile: vm.ProfileArbiterV2, Registry: reg})
		require.NoError(t, err)

		require.NoError(t, vm.Run(prog, vm.ExecOptions{
			PrivateV2: map[runtimev2.TaskP]any{
				PSession: sess,
				PDQLCli:  cli,
				PContext: runCtx,
			},
		}))
		assert.Equal(t, int32(1), cli.viewCall.Load())
		require.NotNil(t, cli.lastCtx)
		assert.Equal(t, "req-123", cli.lastCtx.Value(ctxKey))
		assert.True(t, sess.IsDQLIncomplete(), "viewOnly must inspect view.ErrorCode before replacing r with viewHandle")
	})

	t.Run("detect_disables_viewOnly_for_strict_single_page_gate", func(t *testing.T) {
		clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
		sess, _, _ := newTestSession(t, execctx.ProfileDetect, nil, clk)
		cli := &mockDQLViewCli{
			rawResp: map[string]any{"status_code": 200, "series": []any{}, "incomplete": true},
		}

		reg := BuildArbiterVMRegistryWithProfile(FuncsForProfile(execctx.ProfileDetect), execctx.ProfileDetect)
		stmts, err := parser.ParsePipeline("detect_no_view.p", `
r = dql("L::re(.*)")
h = dql_series_first(r, "host")
`)
		require.NoError(t, err)
		stmts, _ = PlanCalls(stmts, FuncsForProfile(execctx.ProfileDetect), reg)
		prog, err := vm.CompileAST("detect_no_view.p", stmts, vm.CompileOptions{Profile: vm.ProfileArbiterV2, Registry: reg})
		require.NoError(t, err)

		require.NoError(t, vm.Run(prog, vm.ExecOptions{
			PrivateV2: map[runtimev2.TaskP]any{
				PSession: sess,
				PDQLCli:  cli,
				PContext: context.Background(),
			},
		}))
		assert.Equal(t, int32(0), cli.viewCall.Load(), "ProfileDetect must disable viewOnly")
		assert.Equal(t, int32(1), cli.rawCall.Load(), "ProfileDetect must call full Query")
		assert.True(t, sess.IsDQLIncomplete())
	})

	t.Run("cancelled_PContext_aborts_dql_and_marks_incomplete", func(t *testing.T) {
		clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
		sess, _, _ := newTestSession(t, execctx.ProfileDetect, nil, clk)
		cli := &mockDQLViewCli{}
		runCtx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `r = dql("L::re(.*)")`, map[runtimev2.TaskP]any{
			PSession: sess,
			PDQLCli:  cli,
			PContext: runCtx,
		})
		require.Error(t, err)
		assert.Equal(t, int32(0), cli.rawCall.Load())
		assert.True(t, sess.IsDQLIncomplete())
	})
}

func TestHardening_P01_FastStringBuiltinsChargeMemoryQuota(t *testing.T) {
	reg := BuildArbiterVMRegistry(Funcs)

	cases := []struct {
		name   string
		script string
	}{
		{
			name: "str_join_in_map_loop",
			script: `
chunk = str_join(["` + strings.Repeat("a", 8192) + `", "` + strings.Repeat("b", 8192) + `"], "")
m = {}
for i = 0; i < 200; i += 1 {
	m[format_int(i, 10)] = str_join([chunk, chunk, chunk, chunk], "")
}
`,
		},
		{
			name: "strfmt_in_map_loop",
			script: `
chunk = "` + strings.Repeat("x", 16384) + `"
m = {}
for i = 0; i < 200; i += 1 {
	m[format_int(i, 10)] = strfmt("%s%s%s%s", chunk, chunk, chunk, chunk)
}
`,
		},
		{
			name: "b64enc_in_map_loop",
			script: `
chunk = "` + strings.Repeat("z", 32768) + `"
m = {}
for i = 0; i < 200; i += 1 {
	m[format_int(i, 10)] = b64enc(chunk)
}
`,
		},
		{
			name: "replace_in_map_loop",
			script: `
chunk = "` + strings.Repeat("a", 16384) + `"
m = {}
for i = 0; i < 200; i += 1 {
	r, _ = replace(chunk, "a", "bb")
	m[format_int(i, 10)] = r
}
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stmts, err := parser.ParsePipeline(tc.name+".p", tc.script)
			require.NoError(t, err)
			prog, err := vm.CompileAST(tc.name+".p", stmts, vm.CompileOptions{
				Profile:  vm.ProfileArbiterV2,
				Registry: reg,
			})
			require.NoError(t, err)

			err = vm.Run(prog, vm.ExecOptions{
				PrivateV2: map[runtimev2.TaskP]any{
					PMemBudget: NewMemBudget(1 << 20), // 1 MiB
				},
			})
			require.Error(t, err)
			require.True(t, errors.Is(err, vm.ErrMemoryLimitExceeded), "%s: expected ErrMemoryLimitExceeded, got: %v", tc.name, err)
		})
	}
}
