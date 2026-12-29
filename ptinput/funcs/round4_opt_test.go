// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func refJSONMaxDepth(s string, maxDepth int) (int, bool) {
	depth := 0
	maxSeen := 0
	inStr := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\\' {
				i++
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{', '[':
			depth++
			if depth > maxDepth {
				return depth, false
			}
			if depth > maxSeen {
				maxSeen = depth
			}
		case '}', ']':
			if depth > 0 {
				depth--
			}
		}
	}
	return maxSeen, true
}

func TestJSONMaxDepthSIMDParity(t *testing.T) {
	cases := []string{
		"",
		`{}`,
		`{"a":"hello"}`,
		`{"a":"he\"llo{{{"}`,
		`{"a":"he\\\"llo{{{"}`,
		`{"a":"he\\"}{"b":[[[]]]}`,
		`{"a":"he\\\\"}{"b":[[[]]]}`,
		`{"a":"unterminated{{{`,
		`{"a":"trailing\`,
		`{"a":"trailing\"`,
		`{"a":"trailing\\"`,
		`""""""`,
		`"\"\"\"\"{"}`,
		strings.Repeat("[", 300) + strings.Repeat("]", 300),
		`{"k":"` + strings.Repeat(`\\`, 50) + `\"` + strings.Repeat(`{`, 40) + `"}`,
		`{"k":"` + strings.Repeat(`\\`, 50) + `"` + strings.Repeat(`{`, 5) + `}}}}}`,
	}

	rng := rand.New(rand.NewSource(42))
	alphabet := []byte(`"{}[]\abc,:01 `)
	for i := 0; i < 300; i++ {
		n := rng.Intn(96)
		b := make([]byte, n)
		for j := range b {
			b[j] = alphabet[rng.Intn(len(alphabet))]
		}
		cases = append(cases, string(b))
	}

	for _, maxDepth := range []int{0, 1, 3, 16, maxJSONNestingDepth} {
		for _, tc := range cases {
			wantD, wantOK := refJSONMaxDepth(tc, maxDepth)
			gotD, gotOK := jsonMaxDepth(tc, maxDepth)
			require.Equal(t, wantOK, gotOK, "maxDepth=%d input=%q", maxDepth, tc)
			require.Equal(t, wantD, gotD, "maxDepth=%d input=%q", maxDepth, tc)
		}
	}
}

func TestSplitSimpleGJSONPathAndValidateNoAmplifyParity(t *testing.T) {
	doc := `{"a":{"b":{"c":42,"d.e":"dot","arr":[{"x":1},{"x":2}]}},"foo[bar":"br","foo@bar":"at","foo#bar":"hash","foo|bar":"pipe"}`
	paths := []string{
		"",
		"a",
		"a.b.c",
		`a.b.d\.e`,
		`a.b.arr.1.x`,
		`a.b.arr.0.x`,
		`a.*.c`,
		`a.?.c`,
		`a.#.x`,
		`a.b|@reverse`,
		`a.[b,c]`,
		`a.{b,c}`,
		`@this`,
		`a.@pretty`,
		`foo[bar`,
		`foo{bar`,
		`foo@bar`,
		`foo#bar`,
		`foo|bar`,
		`foo\[bar`,
		`foo\{bar`,
		`foo\@bar`,
		`foo\#bar`,
		`foo\|bar`,
		`a.b.arr.#(x==2).x`,
		`a.b.arr.#(unclosed`,
		`a.b\`,
		`!a`,
	}

	var idx ptinput.JSONDocIndex
	for _, p := range paths {
		segs, escFlags, simple, noAmplify := ptinput.SplitSimpleGJSONPath(p)
		if noAmplify && len(p) <= maxGJSONPathLen {
			assert.True(t, validateGJSONPath(doc, 4, p), "noAmplify=true must guarantee validateGJSONPath=true for %q", p)
			assert.True(t, validateGJSONPath("{}", 1, p), "noAmplify=true must guarantee validateGJSONPath=true on small doc for %q", p)
		}
		if simple {
			raw, kind, found, supported := idx.GetSegments(doc, segs, escFlags)
			require.True(t, supported, "simple path %q must be supported", p)
			gr := gjson.Get(doc, p)
			assert.Equal(t, gr.Exists(), found, "exists mismatch for %q", p)
			if found {
				assert.Equal(t, gr.Raw, raw, "raw mismatch for %q (kind=%d)", p, kind)
			}
		}
	}
}

func TestVMMarshalJSONPooledMapAllocsAndParity(t *testing.T) {
	var store vm.ObjectStore
	outerMap := make(map[string]any, 20)
	for i := 0; i < 20; i++ {
		innerMap := make(map[string]any, 6)
		for j := 0; j < 6; j++ {
			innerMap[fmt.Sprintf("k%02d", j)] = int64(i*10 + j)
		}
		outerMap[fmt.Sprintf("outer_%02d", 19-i)] = innerMap
	}
	outer := store.FromAny(outerMap, ast.Map)

	got, err := vmMarshalJSON(&store, outer)
	require.NoError(t, err)
	goVal, _ := store.ToAny(outer)
	wantBytes, err := json.Marshal(goVal)
	require.NoError(t, err)
	assert.Equal(t, string(wantBytes), got)

	// Verify 0 heap allocations during recursive map marshaling (no kvBuf escape,
	// no make([]vmJSONKV), no sort reflection allocs), even under -race where
	// sync.Pool intentionally drops entries.
	st := &vmMarshalState{
		buf: make([]byte, 0, len(got)+64),
		kvs: make([]vmJSONKV, 0, 64),
	}
	var seenBuf [16]vmJSONObjKey
	allocs := testing.AllocsPerRun(100, func() {
		st.buf = st.buf[:0]
		st.kvs = st.kvs[:0]
		if err := appendVMJSON(st, &store, outer, 0, seenBuf[:0], nil); err != nil || len(st.buf) != len(got) {
			t.Fatal(err)
		}
	})
	assert.Equal(t, float64(0), allocs, "appendVMJSON on nested 20-key maps must allocate 0 heap objects")
}

func TestRegexpDeduplicationAndDropRawExpr(t *testing.T) {
	reg := DefaultPipelineVMRegistry()
	src := `
replace(_, "foo[0-9]+", "bar")
replace(_, "foo[0-9]+", "baz")
a = match("hello\\s+world", _)
b = match("hello\\s+world", _)
gjson(_, "user.name", "uname")
json(_, user.id)
add_key("tag1", "v1")
`
	prog, err := vm.CompileSource("dedup_drop.p", src, vm.CompileOptions{
		Profile:  vm.ProfilePipelineV1,
		Registry: reg,
	})
	require.NoError(t, err)

	var matchRes []*compiledMatchSite
	var jsonSites []*compiledVMJSONSite
	for i := range prog.CallSites {
		cs := &prog.CallSites[i]
		assert.Nil(t, cs.RawExpr, "native Tier 1 call %q should drop RawExpr", cs.Name)
		assert.NotEmpty(t, cs.ArgPos, "native Tier 1 call %q should retain compact ArgPos", cs.Name)
		switch cd := cs.ConstData.(type) {
		case *compiledMatchSite:
			matchRes = append(matchRes, cd)
		case *compiledVMJSONSite:
			jsonSites = append(jsonSites, cd)
		case *compiledGJSONSite:
			assert.True(t, cd.hasStaticPath)
			assert.True(t, cd.staticSimple)
			assert.True(t, cd.staticNoAmplify)
			assert.Equal(t, []string{"user", "name"}, cd.staticParts)
			assert.Nil(t, cd.staticEsc)
			assert.True(t, cd.hasStaticDst)
			assert.Equal(t, "uname", cd.dstNorm)
		}
	}
	require.Len(t, matchRes, 2)
	assert.Same(t, matchRes[0].re, matchRes[1].re, "identical match patterns must share compiled *regexp.Regexp")
	require.Len(t, jsonSites, 1)
	assert.Nil(t, jsonSites[0].jpath, "simple json() site should not pin AST jpath")
}
