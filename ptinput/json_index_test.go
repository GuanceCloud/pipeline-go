// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package ptinput

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func assertJSONIndexMatchesGJSON(t *testing.T, idx *JSONDocIndex, doc, path string) {
	t.Helper()
	want := gjson.Get(doc, path)
	raw, kind, found, supported := idx.GetSimple(doc, path)
	if !supported {
		return
	}
	if !found {
		assert.False(t, want.Exists(), "doc=%s path=%q: index missed existing gjson result %+v", doc, path, want)
		return
	}
	require.True(t, want.Exists(), "doc=%s path=%q: index found raw=%q kind=%d but gjson missed", doc, path, raw, kind)
	assert.Equal(t, want.Raw, raw, "doc=%s path=%q raw mismatch", doc, path)
	switch kind {
	case JSONKindNull:
		assert.Equal(t, gjson.Null, want.Type, "doc=%s path=%q", doc, path)
	case JSONKindFalse:
		assert.Equal(t, gjson.False, want.Type, "doc=%s path=%q", doc, path)
	case JSONKindTrue:
		assert.Equal(t, gjson.True, want.Type, "doc=%s path=%q", doc, path)
	case JSONKindNumber:
		assert.Equal(t, gjson.Number, want.Type, "doc=%s path=%q", doc, path)
		gotF, _ := strconv.ParseFloat(raw, 64)
		assert.Equal(t, want.Float(), gotF, "doc=%s path=%q", doc, path)
	case JSONKindString:
		assert.Equal(t, gjson.String, want.Type, "doc=%s path=%q", doc, path)
		assert.Equal(t, want.Str, raw[1:len(raw)-1], "doc=%s path=%q", doc, path)
	case JSONKindStringEscaped:
		assert.Equal(t, gjson.String, want.Type, "doc=%s path=%q", doc, path)
		assert.Equal(t, want.Str, UnescapeGJSONString(raw[1:len(raw)-1]), "doc=%s path=%q", doc, path)
	case JSONKindObject, JSONKindArray:
		assert.Equal(t, gjson.JSON, want.Type, "doc=%s path=%q", doc, path)
		assert.Equal(t, want.String(), raw, "doc=%s path=%q", doc, path)
	}
}

func TestJSONDocIndexParityWithGJSON(t *testing.T) {
	// Build a large (>40 keys) JSON document to exercise linear -> 32-bucket -> 64-bucket hash promotion.
	var largeSB strings.Builder
	largeSB.WriteString(`{"first":"v0","dup":"first_wins","dup":"second_loses","0":"obj_zero","nested":{"inner":{"leaf":"ok","": "empty_key"},"arr":[10,{"k":"arr_obj"},true,false,null,"esc\"\\\/\b\f\n\r\t\u0041\uD83D\uDE00"]},"annotations":{"authorization.k8s.io/decision":"allow","a\\b":"slash"},"surrogates":{"lone":"\uD800","lone_a":"\uD800\u0041","low":"\uDC00"}`)
	for i := 0; i < 45; i++ {
		fmt.Fprintf(&largeSB, `,"k%02d":%d`, i, i*3)
	}
	largeSB.WriteString(`}`)
	largeDoc := largeSB.String()

	idx := &JSONDocIndex{}
	paths := []string{
		"first",
		"nested.inner.leaf", // pause root after nested, descend twice
		"k00",               // resume root past nested
		"missing_a",         // scans to EOF of root, marks root scanned
		"missing_b",         // O(1) miss on scanned hash root
		"dup",               // duplicate key: first wins
		"0",                 // numeric key on object
		"nested.inner.",     // trailing dot -> empty key ""
		"nested.arr.0",
		"nested.arr.1.k",
		"nested.arr.2",
		"nested.arr.3",
		"nested.arr.4",
		"nested.arr.5",
		"nested.arr.99",
		"nested.arr.non_num",
		"nested.arr.0.too_deep",
		`annotations.authorization\.k8s\.io/decision`,
		`annotations.a\\b`,
		"surrogates.lone",
		"surrogates.lone_a",
		"surrogates.low",
		"k20",
		"k44",
		"nested",
		"nested.arr",
	}
	for _, p := range paths {
		_, _, _, supported := idx.GetSimple(largeDoc, p)
		require.True(t, supported, "path=%q should be supported by index", p)
		assertJSONIndexMatchesGJSON(t, idx, largeDoc, p)
	}

	// Root array document.
	arrDoc := `[{"x":1},{"y":[10,20,30]},null,"plain"]`
	for _, p := range []string{"0.x", "1.y.2", "1.y.5", "2", "3", "9", "abc"} {
		_, _, _, supported := idx.GetSimple(arrDoc, p)
		require.True(t, supported, "arr path=%q", p)
		assertJSONIndexMatchesGJSON(t, idx, arrDoc, p)
	}

	// Escaped key names in JSON document.
	escKeyDoc := `{"a\"b": 1, "a.b": 2, "u\u0041": "ok", "num": -1.25e+3}`
	for _, p := range []string{`a"b`, `a\.b`, "uA", "num", "missing"} {
		assertJSONIndexMatchesGJSON(t, idx, escKeyDoc, p)
	}

	// DSL paths and non-strict/malformed JSON must report supported=false (defer to gjson.Get).
	for _, dsl := range []string{
		"",
		"@pretty",
		"!true",
		"{first,k00}",
		"[first,k00]",
		"nested.*",
		"nested.?",
		"nested.arr.#",
		"nested.arr.#(k==\"arr_obj\")",
		"nested.arr|@reverse",
		"nested.@keys",
		"nested.{inner}",
	} {
		_, _, _, supported := idx.GetSimple(largeDoc, dsl)
		assert.False(t, supported, "DSL path %q must defer to gjson.Get", dsl)
	}

	// Escaped segment hitting array must defer to gjson.Get.
	_, _, _, supported := idx.GetSimple(arrDoc, `\0`)
	assert.False(t, supported)

	// Non-strict/malformed docs defer safely to gjson.Get when scanning the malformed container.
	for _, tc := range []struct {
		doc  string
		path string
	}{
		{`""`, "missing"},
		{`123`, "missing"},
		{`{"a":1,}`, "missing"},
		{`{a:1}`, "missing"},
		{`{"a": +1}`, "missing"},
		{`{"a": 01}`, "missing"},
		{`{"a": [1,]}`, "a.1"},
		{`{"a": {]}}`, "missing"},
	} {
		idx.Reset()
		_, _, _, sup := idx.GetSimple(tc.doc, tc.path)
		assert.False(t, sup, "malformed doc %q path %q must defer", tc.doc, tc.path)
	}
}

func TestJSONDocIndexZeroAllocAfterWarmup(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`{"a":{"b":{"c":"hit"}},"x":42`)
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&sb, `,"f%02d":"val_%02d"`, i, i)
	}
	sb.WriteString(`}`)
	doc := sb.String()

	pv := AcquirePointView()
	defer ReleasePointView(pv)

	queries := []string{"a.b.c", "x", "f15", "f29", "miss_1", "miss_2", "a.b.miss"}
	// Warmup
	for _, q := range queries {
		_, _, _, _ = pv.JSONIndexLookup(doc, q)
	}
	pv.Reset()

	allocs := testing.AllocsPerRun(200, func() {
		for _, q := range queries {
			_, _, _, sup := pv.JSONIndexLookup(doc, q)
			if !sup {
				t.Fatalf("expected supported for %q", q)
			}
		}
		pv.Reset()
	})
	assert.Equal(t, float64(0), allocs, "warmed PointView JSONDocIndex lookups must allocate 0 heap objects")
}
