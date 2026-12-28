// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	stdjson "encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseStrictJSONToVMParity(t *testing.T) {
	validCases := []string{
		`null`,
		`true`,
		`false`,
		`0`,
		`-0`,
		`42`,
		`-123456789012345`,
		`9007199254740993`,
		`3.141592653589793`,
		`1e-7`,
		`1.5e+21`,
		`""`,
		`"hello"`,
		`"a\"b\\c\/d\be\ff\ng\rh\ti"`,
		`"\u0041\u0000\u001f\u003c\u003e\u0026"`,
		`"\uD83D\uDE00"`,
		`"\uD800"`,
		`"\uDC00"`,
		`"\uD800\u0041"`,
		`"中文🚀"`,
		`{}`,
		`[]`,
		`{"a":1,"a":2}`,
		`{"k":"v","arr":[1,true,false,null,{"nested":[1.5,-2]}]}`,
		`["{\"workspace\":\"abc\",\"nested\":\"\\\"hi\\\"\"}"]`,
		strings.Repeat("[", maxJSONNestingDepth) + "1" + strings.Repeat("]", maxJSONNestingDepth),
	}

	var store vm.ObjectStore
	for _, tc := range validCases {
		store.Reset()
		val, depthExceeded, ok := parseStrictJSONToVM(&store, tc, maxJSONNestingDepth)
		require.False(t, depthExceeded, "input=%q", tc)
		require.True(t, ok, "input=%q", tc)

		gotAny, _ := store.ToAny(val)
		var wantAny any
		require.NoError(t, stdjson.Unmarshal([]byte(tc), &wantAny), "input=%q", tc)
		assert.Equal(t, wantAny, gotAny, "input=%q", tc)
	}

	// Raw non-UTF-8 byte inside unescaped JSON string preserves verbatim bytes
	// (matching goccy/go-json.Unmarshal and previous parseValidJSONToVM behavior).
	store.Reset()
	valRaw, depthExceeded, ok := parseStrictJSONToVM(&store, "\"bad\xffutf8\"", maxJSONNestingDepth)
	require.False(t, depthExceeded)
	require.True(t, ok)
	assert.Equal(t, "bad\xffutf8", valRaw.Str)

	invalidCases := []string{
		``,
		` `,
		`tru`,
		`fals`,
		`nul`,
		`01`,
		`-01`,
		`+1`,
		`1.`,
		`.5`,
		`1e`,
		`1e+`,
		`1e500`,
		`{"a":1,}`,
		`[1,2,]`,
		`{"a":1} extra`,
		`[1] [2]`,
		`"unterminated`,
		`"bad\xescape"`,
		`"bad\u123g"`,
		`"bad\u12"`,
		"\"raw\x01ctrl\"",
		`{a:1}`,
		`{"a" 1}`,
	}
	for _, tc := range invalidCases {
		store.Reset()
		_, depthExceeded, ok := parseStrictJSONToVM(&store, tc, maxJSONNestingDepth)
		assert.False(t, depthExceeded, "input=%q", tc)
		assert.False(t, ok, "invalid input must fail: %q", tc)
	}

	// Nesting depth exceeded returns depthExceeded=true.
	for _, tc := range []string{
		strings.Repeat("[", maxJSONNestingDepth+1) + strings.Repeat("]", maxJSONNestingDepth+1),
		strings.Repeat(`{"a":`, maxJSONNestingDepth+1) + "1" + strings.Repeat("}", maxJSONNestingDepth+1),
	} {
		store.Reset()
		_, depthExceeded, ok := parseStrictJSONToVM(&store, tc, maxJSONNestingDepth)
		assert.True(t, depthExceeded)
		assert.False(t, ok)
	}
}

func TestVMMarshalJSONParity(t *testing.T) {
	var store vm.ObjectStore
	inputs := []any{
		map[string]any{},
		[]any{},
		map[string]any{"b": int64(2), "a": int64(1), "c": true, "d": false, "e": nil},
		map[string]any{
			"html":    "<script>&\"'\\\n\r\t\b\f\x00\x1f",
			"sep":     "a\u2028b\u2029c",
			"badutf8": "x\xffy",
			"unicode": "中文🚀",
		},
		[]any{
			float64(0),
			math.Copysign(0, -1),
			float64(1e-7),
			float64(1e-6),
			float64(1e-5),
			float64(3.14159),
			float64(1e20),
			float64(1e21),
			float64(-1e-9),
			float64(1e-10),
		},
		// > 16 keys exercises heap sort path in sortVMJSONKVs.
		map[string]any{
			"k20": int64(20), "k01": int64(1), "k15": int64(15), "k03": int64(3),
			"k19": int64(19), "k02": int64(2), "k14": int64(14), "k04": int64(4),
			"k18": int64(18), "k05": int64(5), "k13": int64(13), "k06": int64(6),
			"k17": int64(17), "k07": int64(7), "k12": int64(12), "k08": int64(8),
			"k16": int64(16), "k09": int64(9), "k11": int64(11), "k10": int64(10),
			"nested": []any{map[string]any{"z": "last", "a": "first"}},
		},
	}

	for i, in := range inputs {
		store.Reset()
		dt := ast.Map
		if _, isList := in.([]any); isList {
			dt = ast.List
		}
		v := store.FromAny(in, dt)
		got, err := vmMarshalJSON(&store, v)
		require.NoError(t, err, "case %d", i)

		goVal, _ := store.ToAny(v)
		wantBytes, err := json.Marshal(goVal)
		require.NoError(t, err, "case %d", i)
		assert.Equal(t, string(wantBytes), got, "case %d", i)
	}

	// NaN / Inf rejected cleanly.
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		store.Reset()
		ref, list := store.AllocList(1)
		list = append(list, vm.FloatValue(bad))
		store.SetList(ref, list)
		_, err := vmMarshalJSON(&store, vm.ListRefValue(ref))
		assert.Error(t, err)
	}

	// Self-referential cyclic list and map rejected cleanly.
	store.Reset()
	lRef, l := store.AllocList(1)
	l = append(l, vm.ListRefValue(lRef))
	store.SetList(lRef, l)
	_, err := vmMarshalJSON(&store, vm.ListRefValue(lRef))
	assert.ErrorIs(t, err, errVMJSONCycle)

	mRef := store.AllocSmallMap(1)
	store.MapSet(mRef, "self", vm.MapRefValue(mRef))
	_, err = vmMarshalJSON(&store, vm.MapRefValue(mRef))
	assert.ErrorIs(t, err, errVMJSONCycle)
}

func BenchmarkVMMarshalJSONVsToAny(b *testing.B) {
	var store vm.ObjectStore
	sample := map[string]any{
		"timestamp": []any{"ts", "created_at"},
		"principal": []any{"user.email", "user.name", "user.id"},
		"client_ip": []any{"client.ip", "src_ip"},
		"service":   "example-service",
		"labels": map[string]any{
			"resource_id": "object",
			"group_id":    "group",
			"account_id":  "user",
			"peer_ip":     "ip",
		},
	}
	v := store.FromAny(sample, ast.Map)

	b.Run("DirectVMMarshalJSON", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			s, err := vmMarshalJSON(&store, v)
			if err != nil || len(s) == 0 {
				b.Fatal(err)
			}
		}
	})
	b.Run("ToAnyPlusGoJSON", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			goVal, _ := store.ToAny(v)
			bs, err := json.Marshal(goVal)
			if err != nil || len(bs) == 0 {
				b.Fatal(err)
			}
			_ = string(bs)
		}
	})
}
