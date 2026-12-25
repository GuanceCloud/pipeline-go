package funcs

import (
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	tu "github.com/GuanceCloud/cliutils/testutil"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/ptinput/plcache"
)

func TestCache(t *testing.T) {
	cases := []struct {
		name, pl, in string
		expected     interface{}
		fail         bool
		outkey       string
	}{
		{
			name: "test_set_get_with_exp",
			pl: `cache_set("a", "123", 5)
			a = cache_get("a")
			add_key(abc, a)`,
			in:       `[]`,
			expected: "123",
			outkey:   "abc",
		},
		{
			name: "test_set_get_without_exp",
			pl: `a = cache_set("a", "123")
			a = cache_get("a")
			add_key(abc, a)`,
			in:       `[]`,
			expected: "123",
			outkey:   "abc",
		},
		{
			name: "test_set_get_int_dtype",
			pl: `cache_set("n", 41, 5)
			v = cache_get("n") + 1
			add_key(abc, v)`,
			in:       `[]`,
			expected: int64(42),
			outkey:   "abc",
		},
		{
			name: "test_set_get_float_dtype",
			pl: `cache_set("f", 1.5, 5)
			v = cache_get("f") + 2.0
			add_key(abc, v)`,
			in:       `[]`,
			expected: float64(3.5),
			outkey:   "abc",
		},
		{
			name: "test_set_get_bool_dtype",
			pl: `cache_set("b", true, 5)
			if cache_get("b") {
				add_key(abc, true)
			}`,
			in:       `[]`,
			expected: true,
			outkey:   "abc",
		},
		{
			name: "test_set_get_list_dtype",
			pl: `cache_set("l", [1, 2, 3], 5)
			v = cache_get("l")
			add_key(abc, len(v))`,
			in:       `[]`,
			expected: int64(3),
			outkey:   "abc",
		},
		{
			name: "test_set_get_map_dtype",
			pl: `cache_set("m", {"k": "val"}, 5)
			v = cache_get("m")
			add_key(abc, v["k"])`,
			in:       `[]`,
			expected: "val",
			outkey:   "abc",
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
			cache, _ := plcache.NewCache(time.Second, 100)
			pt := ptinput.NewPlPt(
				point.Logging, "test", nil, map[string]any{"message": tc.in}, time.Now())
			pt.SetCache(cache)
			errR := runScript(runner, pt)

			if errR != nil {
				t.Fatal(errR.Error())
			}

			cache.Stop()

			v, _, _ := pt.Get(tc.outkey)
			// tu.Equals(t, nil, err)
			tu.Equals(t, tc.expected, v)

			t.Logf("[%d] PASS", idx)
		})
	}
}
