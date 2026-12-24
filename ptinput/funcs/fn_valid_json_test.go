// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	tu "github.com/GuanceCloud/cliutils/testutil"
	"github.com/GuanceCloud/pipeline-go/ptinput"
)

func TestValidJson(t *testing.T) {
	cases := []struct {
		name, pl, in string
		outkey       string
		expect       interface{}
		fail         bool
	}{
		{
			name: "map",
			in:   `{"a":{"first": [2.2, 1.1], "ff": "[2.2, 1.1]","second":2,"third":"aBC","forth":true},"age":47}`,
			pl: `
			if valid_json(_) {
				d = load_json(_)
				add_key("abc", d["a"]["first"][0])
			}
			`,
			outkey: "abc",
			expect: 2.2,
		},
		{
			name: "map",
			in:   `{"a"??:{"first": [2.2, 1.1], "ff": "[2.2, 1.1]","second":2,"third":"aBC","forth":true},"age":47}`,
			pl: `
			if valid_json(_) {
			} else {
				d = load_json(_)
				add_key("abc", d["a"]["first"][0])
			}
			`,
			outkey: "abc",
			expect: 2.2,
			fail:   true,
		},
		{
			name:   "map",
			in:     ``,
			pl:     "add_key(`in`, valid_json(_))",
			outkey: "in",
			expect: false,
		},
		{
			name: "for-compatibility-with-older-versions",
			in:   `{"a":{"first": [2.2, 1.1], "ff": "[2.2, 1.1]","second":2,"third":"aBC","forth":true},"age":47}`,
			pl: ` 
			if vaild_json(_) {
				d = load_json(_)
				add_key("abc", d["a"]["first"][0])
			}
			`,
			outkey: "abc",
			expect: 2.2,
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

			t.Log(pt.Fields())
			if errR != nil {
				if tc.fail {
					return
				}
				t.Fatal(errR)
			} else {
				v, _, _ := pt.Get(tc.outkey)
				tu.Equals(t, tc.expect, v)
				t.Logf("[%d] PASS", idx)
			}
		})
	}
}

func BenchmarkValidJSON(b *testing.B) {
	runner, err := NewTestingRunner(`add_key("is_valid", valid_json(_))`)
	if err != nil {
		b.Fatal(err)
	}

	const validPayload = `{"a":{"first":[2.2,1.1],"ff":"[2.2, 1.1]","second":2,"third":"aBC","forth":true},"age":47,"service":"api","status":"ok","trace_id":"abc123"}`
	const invalidPayload = `{"a"??:{"first":[2.2,1.1],"age":47}`

	b.Run("valid", func(b *testing.B) {
		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": validPayload}, time.Now())
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if errR := runScript(runner, pt); errR != nil {
				b.Fatal(errR)
			}
		}
	})

	b.Run("invalid", func(b *testing.B) {
		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": invalidPayload}, time.Now())
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if errR := runScript(runner, pt); errR != nil {
				b.Fatal(errR)
			}
		}
	})
}
