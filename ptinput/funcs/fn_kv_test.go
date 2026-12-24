// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	tu "github.com/GuanceCloud/cliutils/testutil"
	"github.com/GuanceCloud/pipeline-go/ptinput"
)

func TestKV(t *testing.T) {
	cases := []struct {
		name, pl, in string
		expected     []interface{}
		fail         bool
		outkey       []string
	}{
		{
			name:     "normal",
			pl:       `kv_split(_)`,
			in:       `a=1 b=2 c=3`,
			expected: []any{nil, nil, nil},
			outkey:   []string{"a", "b", "c"},
		},
		{
			name: "normal1",
			pl: `kv_split(_,
				include_keys=["a", "b","c"])`,
			in:       `a=1, b=2 c=3`,
			expected: []any{"1,", "2", "3"},
			outkey:   []string{"a", "b", "c"},
		},
		{
			name: "trim_value",
			pl: `kv_split(_, trim_value=",",
			include_keys=["a", "b","c"])`,
			in:       `a=1, b=2 c=3`,
			expected: []any{"1", "2", "3"},
			outkey:   []string{"a", "b", "c"},
		},
		{
			name: "trim_key_skip_empty_str_key",
			pl: `kv_split(_, trim_value=",", trim_key="a",
			include_keys=["a", "b","c"])`,
			in:       `a=1, b=2 c=3`,
			expected: []any{nil, nil, "2", "3"},
			outkey:   []string{"", "a", "b", "c"},
		},
		{
			name: "prefix",
			pl: `kv_split(_, prefix="prefix_",trim_value=",", trim_key="a",
			include_keys=["a", "b","c"])`,
			in:       `a=1, b=2 c=3`,
			expected: []any{nil, nil, "2", "3"},
			outkey:   []string{"", "prefix_", "prefix_b", "prefix_c"},
		},
		{
			name:     "prefix",
			pl:       `kv_split(_, include_keys= ["b", ],prefix="prefix_",trim_value=",", trim_key="a")`,
			in:       `a=1, b=2 c=3`,
			expected: []any{nil, nil, "2", nil},
			outkey:   []string{"", "prefix_", "prefix_b", "prefix_c"},
		},
		{
			name: "value_split_pattern",
			pl: `kv_split(_, include_keys= ["b", ], field_split_pattern="\\+", value_split_pattern="::",
						prefix="prefix_",trim_value=",", trim_key="a")`,
			in:       `a::1,+b::2+c::3`,
			expected: []any{nil, nil, "2", nil},
			outkey:   []string{"", "prefix_", "prefix_b", "prefix_c"},
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner, err := NewTestingRunner(tc.pl)
			if err != nil {
				if tc.fail {
					t.Logf("[%d]expect error: %s", idx, err)
				} else {
					t.Errorf("[%d] failed: %s", idx, err)
				}
				return
			}
			pt := ptinput.NewPlPt(
				point.Logging, "test", nil, map[string]any{"message": tc.in}, time.Now())
			errR := runScript(runner, pt)

			if errR != nil {
				t.Fatal(errR.Error())
			}

			for i := range tc.outkey {
				// tu.Equals(t, nil, err)
				t.Log(tc.outkey[i])
				v, _, _ := pt.Get(tc.outkey[i])
				tu.Equals(t, tc.expected[i], v)
				t.Logf("[%d] PASS", idx)
			}
		})
	}
}

func TestKVSplitRegexAndDynamicKeys(t *testing.T) {
	t.Run("regex-separator", func(t *testing.T) {
		runner, err := NewTestingRunner(`kv_split(_, field_split_pattern="[ ,]+", value_split_pattern="[:=]+", include_keys=["a", "b", "c"])`)
		if err != nil {
			t.Fatal(err)
		}
		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{
			"message": "a=1,  b::2   c:=3 d=4",
		}, time.Now())
		if errR := runScript(runner, pt); errR != nil {
			t.Fatal(errR)
		}
		v, _, _ := pt.Get("a")
		tu.Equals(t, "1", v)
		v, _, _ = pt.Get("b")
		tu.Equals(t, "2", v)
		v, _, _ = pt.Get("c")
		tu.Equals(t, "3", v)
		v, _, _ = pt.Get("d")
		tu.Equals(t, nil, v)
	})

	t.Run("dynamic-include-keys", func(t *testing.T) {
		runner, err := NewTestingRunner(`
keys = ["a", "c"]
kv_split(_, include_keys=keys)
`)
		if err != nil {
			t.Fatal(err)
		}
		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{
			"message": "a=1 b=2 c=3",
		}, time.Now())
		if errR := runScript(runner, pt); errR != nil {
			t.Fatal(errR)
		}
		v, _, _ := pt.Get("a")
		tu.Equals(t, "1", v)
		v, _, _ = pt.Get("b")
		tu.Equals(t, nil, v)
		v, _, _ = pt.Get("c")
		tu.Equals(t, "3", v)
	})

	t.Run("regexp-cache-bounded", func(t *testing.T) {
		c := &reCache{m: map[string]*regexp.Regexp{}}
		for i := 0; i < maxRegexpCacheSize+100; i++ {
			re, err := c.getOrCompile(fmt.Sprintf("sep_%d", i))
			if err != nil || re == nil {
				t.Fatalf("compile failed at %d: %v", i, err)
			}
		}
		c.RLock()
		size := len(c.m)
		c.RUnlock()
		if size > maxRegexpCacheSize {
			t.Fatalf("expected cache size <= %d, got %d", maxRegexpCacheSize, size)
		}
	})
}

func BenchmarkKVSplit(b *testing.B) {
	const payload = "host=web-01 region=us-west service=api status=200 latency=12.5ms method=GET path=/v1/write env=prod"

	b.Run("default_literal", func(b *testing.B) {
		runner, err := NewTestingRunner(`kv_split(_, include_keys=["host", "region", "service", "status", "method", "env"])`)
		if err != nil {
			b.Fatal(err)
		}
		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": payload}, time.Now())
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if errR := runScript(runner, pt); errR != nil {
				b.Fatal(errR)
			}
		}
	})

	b.Run("custom_literal", func(b *testing.B) {
		runner, err := NewTestingRunner(`kv_split(_, field_split_pattern="\\+", value_split_pattern="::", include_keys=["host", "service", "status"])`)
		if err != nil {
			b.Fatal(err)
		}
		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{
			"message": "host::web-01+region::us-west+service::api+status::200+env::prod",
		}, time.Now())
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if errR := runScript(runner, pt); errR != nil {
				b.Fatal(errR)
			}
		}
	})

	b.Run("regex_fallback", func(b *testing.B) {
		runner, err := NewTestingRunner(`kv_split(_, field_split_pattern="[ ,]+", value_split_pattern="=", include_keys=["host", "region", "service", "status"])`)
		if err != nil {
			b.Fatal(err)
		}
		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{
			"message": "host=web-01,  region=us-west  service=api,status=200",
		}, time.Now())
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if errR := runScript(runner, pt); errR != nil {
				b.Fatal(errR)
			}
		}
	})
}
