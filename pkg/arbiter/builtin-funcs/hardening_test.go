// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"encoding/base64"
	"regexp"
	"strings"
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
