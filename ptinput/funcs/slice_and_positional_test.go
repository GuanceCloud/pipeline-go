// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"math"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/ptinput/plcache"
	plengine "github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sliceStringRunesOracle(s string, start, end int64) string {
	rs := []rune(s)
	n := int64(len(rs))
	if start < 0 || start >= end || start >= n {
		return ""
	}
	if end > n {
		end = n
	}
	return string(rs[start:end])
}

func TestSliceStringRunesOracleExhaustiveAndBoundaries(t *testing.T) {
	corpus := []string{
		"",
		"a",
		"hello_world_0123456789",
		"ab中X",
		"中文测试字符串",
		"abc中文def😀ghi",
		"abc\xff",
		"a\xff\xfeb",
		"\xff\xfe\xfd",
		"prefix_\uFFFD_suffix",
		"\uFFFD\xff\uFFFD",
		"😀🎉🚀✨",
		"go-biz-member-center-v2",
	}
	bounds := []int64{
		math.MinInt64,
		-10,
		-1,
		0,
		1,
		2,
		3,
		4,
		5,
		6,
		10,
		23,
		24,
		100,
		math.MaxInt32,
		math.MaxInt32 + 1,
		math.MaxInt64 - 1,
		math.MaxInt64,
	}

	for _, s := range corpus {
		for _, start := range bounds {
			for _, end := range bounds {
				got := sliceStringRunes(s, start, end)
				want := sliceStringRunesOracle(s, start, end)
				if got != want {
					t.Fatalf("sliceStringRunes(%q, %d, %d) = %q, want %q", s, start, end, got, want)
				}
			}
		}
	}

	// Randomized differential check against []rune oracle across valid/malformed byte strings.
	rng := rand.New(rand.NewSource(20261229))
	frags := []string{"a", "b", "0", "-", "_", "中", "文", "😀", "\uFFFD", "\xff", "\xfe", "\x80", "\xc2"}
	for i := 0; i < 5000; i++ {
		n := rng.Intn(16)
		var sb strings.Builder
		for j := 0; j < n; j++ {
			sb.WriteString(frags[rng.Intn(len(frags))])
		}
		s := sb.String()
		for k := 0; k < 10; k++ {
			start := int64(rng.Intn(len(s)+6) - 2)
			end := int64(rng.Intn(len(s)+6) - 2)
			got := sliceStringRunes(s, start, end)
			want := sliceStringRunesOracle(s, start, end)
			if got != want {
				t.Fatalf("rand[%d] sliceStringRunes(%q, %d, %d) = %q, want %q", i, s, start, end, got, want)
			}
		}
	}
}

func FuzzSliceStringRunesOracle(f *testing.F) {
	f.Add("hello", int64(0), int64(1))
	f.Add("ab中X", int64(1), int64(3))
	f.Add("a\xff\xfeb", int64(1), int64(3))
	f.Add("abc\xff", int64(0), int64(3))
	f.Add("prefix_\uFFFD_suffix", int64(6), int64(9))
	f.Add("ascii", int64(0), int64(math.MaxInt64))

	f.Fuzz(func(t *testing.T, s string, start, end int64) {
		if len(s) > 256 {
			return
		}
		got := sliceStringRunes(s, start, end)
		want := sliceStringRunesOracle(s, start, end)
		if got != want {
			t.Fatalf("sliceStringRunes(%q, %d, %d) = %q, want %q", s, start, end, got, want)
		}
	})
}

func TestPositionalAndNamedBuiltinsVMParityAndBridge(t *testing.T) {
	scripts := []struct {
		name   string
		script string
	}{
		{
			name: "pt_kvs_get_positional_and_named",
			script: `
k = "x"
a = pt_kvs_get(k)
b = pt_kvs_get("x")
c = pt_kvs_get("x", true)
d = pt_kvs_get(raw=true, name="x")
m = pt_kvs_get("_")
pt_kvs_set("out_a", a)
pt_kvs_set("out_b", b)
pt_kvs_set("out_c", c)
pt_kvs_set("out_d", d)
pt_kvs_set("out_m", m)
pt_kvs_set("seen_name", name)
pt_kvs_set("seen_raw", raw)
`,
		},
		{
			name: "pt_kvs_set_positional_named_and_underscore",
			script: `
pt_kvs_set("f1", "v1")
pt_kvs_set("t1", "tv1", true)
pt_kvs_set("f2", "v2", false, true)
pt_kvs_set("f3", "v3", raw=true)
pt_kvs_set("t2", as_tag=true, value="tv2")
pt_kvs_set("_", "literal_underscore")
pt_kvs_set("seen_as_tag", as_tag)
pt_kvs_set("seen_value", value)
`,
		},
		{
			name: "pt_kvs_del_positional_and_named",
			script: `
pt_kvs_del("_")
pt_kvs_del(name="drop_me")
pt_kvs_set("seen_del_name", name)
`,
		},
		{
			name: "slice_string_positional_and_named_side_effect",
			script: `
s = "hello_中文"
r1 = slice_string(s, 0, 1)
r2 = slice_string("hello", end=4, start=1)
r3 = slice_string(name="hello", start=1, end=4)
pt_kvs_set("r1", r1)
pt_kvs_set("r2", r2)
pt_kvs_set("r3", r3)
pt_kvs_set("seen_start", start)
pt_kvs_set("seen_end", end)
pt_kvs_set("seen_name", name)
`,
		},
	}

	baseTags := map[string]string{"env": "prod"}
	baseFields := map[string]any{"message": "orig_msg", "x": "val_x", "drop_me": "bye"}

	for _, tc := range scripts {
		t.Run(tc.name, func(t *testing.T) {
			runParityCaseWithSchemaBind(t, tc.script, baseTags, baseFields)
		})
	}

	// Verify mismatched PointView schema falls back cleanly without misreading wrong slot.
	t.Run("mismatched_pointview_schema", func(t *testing.T) {
		script := `v = pt_kvs_get("x"); pt_kvs_set("y", v)`
		progs, errs := vm.CompileBundle(map[string]string{"test.p": script}, vm.CompileOptions{
			Profile:  vm.ProfilePipelineV1,
			Registry: DefaultPipelineVMRegistry(),
		})
		require.Empty(t, errs)
		prog := progs["test.p"]
		boundSchema := ptinput.NewFieldSchema("x", "y")
		BindVMProgramSchema(prog, boundSchema)

		// Execute with a DIFFERENT schema instance.
		otherSchema := ptinput.NewFieldSchema("z", "x", "other", "y")
		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"x": "hello"}, time.Now()).(*ptinput.Pt)
		pv := ptinput.AcquirePointView()
		defer ptinput.ReleasePointView(pv)
		pv.BindPt(pt, otherSchema)
		require.NoError(t, vm.Run(prog, vm.ExecOptions{
			Input:         pv,
			HostPoint:     pv,
			LegacyV1Funcs: DefaultPipelineLegacyV1Dispatch(),
		}))
		pv.CommitPt()
		got, _, err := pt.Get("y")
		require.NoError(t, err)
		assert.Equal(t, "hello", got)
	})

	// Verify exact error message and PosChain parity on reordered named-arg type errors.
	t.Run("reordered_named_arg_error_position_parity", func(t *testing.T) {
		errCases := []string{
			`x = 1; slice_string("hello", end="bad", start=1)`,
			`x = 1; pt_kvs_get(raw="bad", name="x")`,
			`x = 1; pt_kvs_set("k", "v", raw="bad")`,
		}
		for _, script := range errCases {
			legScripts, legErrs := plengine.ParseScript(map[string]string{"test.p": script}, FuncsMap, FuncsCheckMap)
			require.Empty(t, legErrs)
			vmProgs, vmErrs := vm.CompileBundle(map[string]string{"test.p": script}, vm.CompileOptions{
				Profile:  vm.ProfilePipelineV1,
				Registry: DefaultPipelineVMRegistry(),
			})
			require.Empty(t, vmErrs)

			ptLeg := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"x": "v"}, time.Now()).(*ptinput.Pt)
			errLeg := legScripts["test.p"].Run(ptLeg, nil)
			ptVM := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"x": "v"}, time.Now()).(*ptinput.Pt)
			errVM := vm.Run(vmProgs["test.p"], vm.ExecOptions{
				Input:         ptVM,
				HostPoint:     ptVM,
				LegacyV1Funcs: DefaultPipelineLegacyV1Dispatch(),
			})
			require.NotNil(t, errLeg, "script=%s", script)
			require.Error(t, errVM, "script=%s", script)

			vmPlErr, ok2 := errVM.(*errchain.PlError)
			require.True(t, ok2, "expected *errchain.PlError")
			assert.Equal(t, errLeg.Err, vmPlErr.Err, "script=%s", script)
			assert.Equal(t, errLeg.PosChain, vmPlErr.PosChain, "script=%s", script)
		}
	})

	// Regression for generic Platypus bridge (LegacyV1Funcs omitted): bridge leaves
	// CallSite.ArgNames nil, so compile-time cd.positional MUST prevent mis-dispatch
	// of reordered named arguments.
	t.Run("generic_bridge_without_LegacyV1Funcs_reordered_named_args", func(t *testing.T) {
		script := `
cache_set("sliced", slice_string("hello", end=4, start=1), 60)
v = cache_get("sliced")
pt_kvs_set("res", v)
cache_set("set_ok", pt_kvs_set("raw_field", "rv", raw=true), 60)
`
		vmProgs, vmErrs := vm.CompileBundle(map[string]string{"test.p": script}, vm.CompileOptions{
			Profile:  vm.ProfilePipelineV1,
			Registry: DefaultPipelineVMRegistry(),
		})
		require.Empty(t, vmErrs)

		cache, err := plcache.NewCache(16, 16)
		require.NoError(t, err)
		defer cache.Stop()

		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": "m"}, time.Now()).(*ptinput.Pt)
		pt.SetCache(cache)

		// Intentionally omit LegacyV1Funcs to exercise Platypus's generic bridge!
		require.NoError(t, vm.Run(vmProgs["test.p"], vm.ExecOptions{
			Input:     pt,
			HostPoint: pt,
		}))

		got, _, err := pt.Get("res")
		require.NoError(t, err)
		assert.Equal(t, "ell", got)

		// raw=true must NOT have been misinterpreted as as_tag=true!
		_, isTag := pt.Tags()["raw_field"]
		assert.False(t, isTag, "pt_kvs_set(..., raw=true) must not be treated as as_tag=true via generic bridge")
		rawGot, _, err := pt.Get("raw_field")
		require.NoError(t, err)
		assert.Equal(t, "rv", rawGot)
	})
}

func BenchmarkSliceStringRunesShapes(b *testing.B) {
	cases := []struct {
		name  string
		s     string
		start int64
		end   int64
	}{
		{"ascii_16_0_1", "go-biz-order-svc", 0, 1},
		{"ascii_24_15_16", "go-biz-member-center-v2!", 15, 16},
		{"ascii_24_oor", "go-biz-member-center-v2!", 24, 25},
		{"ascii_128_64_96", strings.Repeat("abcdefgh", 16), 64, 96},
		{"cjk_start0", "中文测试字符串abc", 0, 4},
		{"ascii_prefix_then_cjk", strings.Repeat("a", 64) + "中文测试", 10, 40},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = sliceStringRunes(tc.s, tc.start, tc.end)
			}
		})
	}
}
