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
		"\"bad\xffutf8\"",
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
		wantBytes, err := stdjson.Marshal(goVal)
		require.NoError(t, err, "case %d", i)

		if i == 3 {
			// Verify canonical RFC-8259 encoding (stable across Go 1.26 encoding/json v1 and Go 1.27+ v2)
			// plus semantic round-trip equivalence against stdlib encoding/json.
			wantCanonical := `{"badutf8":"x\ufffdy","html":"\u003cscript\u003e\u0026\"'\\\n\r\t\u0008\u000c\u0000\u001f","sep":"a\u2028b\u2029c","unicode":"中文🚀"}`
			assert.Equal(t, wantCanonical, got, "case %d canonical", i)
			var gotDecoded, wantDecoded any
			require.NoError(t, stdjson.Unmarshal([]byte(got), &gotDecoded))
			require.NoError(t, stdjson.Unmarshal(wantBytes, &wantDecoded))
			assert.Equal(t, wantDecoded, gotDecoded, "case %d semantic parity", i)
			continue
		}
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
			bs, err := stdjson.Marshal(goVal)
			if err != nil || len(bs) == 0 {
				b.Fatal(err)
			}
			_ = string(bs)
		}
	})
}

func TestLoadJSONLoneSurrogateRaceSafe(t *testing.T) {
	// Regression test: both Legacy and VM load_json must handle lone UTF-16
	// surrogates safely under -race without triggering goccy/go-json checkptr aborts.
	for _, tc := range []string{`"\uD800"`, `"\uDC00"`, `"\uD800\u0041"`, `{"a":"\uD800"}`} {
		legErr, vmErr, ptLeg, ptVM := runLegacyAndVM(t, `v = load_json(_); add_key(out, v)`, map[string]any{"message": tc}, nil)
		require.NoError(t, legErr, "input=%q", tc)
		require.NoError(t, vmErr, "input=%q", tc)
		assert.Equal(t, ptLeg.Fields(), ptVM.Fields(), "input=%q", tc)
	}
}

func TestGJSONAndJSONIndexedParityWithLegacy(t *testing.T) {
	script := `
gjson(_, "user.email", "email")
gjson(_, "user.roles.1", "role1")
gjson(_, "annotations.authorization\\.k8s\\.io/decision", "decision")
gjson(_, "missing.a.b", "m1")
gjson(_, "missing2", "m2")
gjson(_, "meta", "meta_raw")
gjson(_, "count", "cnt")
gjson(_, "ok", "is_ok")
gjson(_, "user.roles|@reverse", "rev_roles")
json(_, user.email, "j_email")
json(_, user.roles[0], "j_role0")
`
	msg := `{"user":{"email":"a@example.com","roles":["admin","viewer"]},"annotations":{"authorization.k8s.io/decision":"allow"},"meta":{"env":"prod","tier":2},"count":42,"ok":true,"k01":1,"k02":2,"k03":3,"k04":4,"k05":5,"k06":6,"k07":7,"k08":8,"k09":9,"k10":10,"k11":11,"k12":12,"k13":13,"k14":14,"k15":15,"k16":16,"k17":17,"k18":18,"k19":19,"k20":20}`
	legErr, vmErr, ptLeg, ptVM := runLegacyAndVM(t, script, map[string]any{"message": msg}, nil)
	require.NoError(t, legErr)
	require.NoError(t, vmErr)
	assert.Equal(t, ptLeg.Fields(), ptVM.Fields())
	assert.Equal(t, ptLeg.Tags(), ptVM.Tags())
	fields := ptVM.Fields()
	assert.Equal(t, "a@example.com", fields["email"])
	assert.Equal(t, "viewer", fields["role1"])
	assert.Equal(t, "allow", fields["decision"])
	assert.Equal(t, float64(42), fields["cnt"])
	assert.Equal(t, true, fields["is_ok"])
	assert.Equal(t, "a@example.com", fields["j_email"])
	assert.Equal(t, "admin", fields["j_role0"])
	assert.NotContains(t, fields, "m1")
	assert.NotContains(t, fields, "m2")
}
