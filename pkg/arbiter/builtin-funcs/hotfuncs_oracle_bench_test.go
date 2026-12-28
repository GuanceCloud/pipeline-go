// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter"
	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArbiterSmallMapBuiltinsOracleParity(t *testing.T) {
	// Construct >12 keys JSON and >12 query params URL to verify AllocSmallMap transparent promotion parity.
	jsonParts := make([]string, 0, 18)
	for i := 0; i < 16; i++ {
		jsonParts = append(jsonParts, fmt.Sprintf(`"k%02d":%d`, i, i))
	}
	jsonParts = append(jsonParts, `"k00":777`, `"esc":"a\nb\"c"`, `"arr":[1,{"x":true},null]`)
	bigJSON := "{" + strings.Join(jsonParts, ",") + "}"

	qParts := make([]string, 0, 18)
	for i := 0; i < 15; i++ {
		qParts = append(qParts, fmt.Sprintf("p%02d=v%02d", i, i))
	}
	qParts = append(qParts, "p00=v00b", "enc=hello%20world")
	bigURL := "https://api.example.com:8443/v1/items?" + strings.Join(qParts, "&")

	cases := []struct {
		name   string
		script string
		extra  []arbiter.Opt
	}{
		{
			name: "load_json_small_large_nested_invalid_overflow",
			script: fmt.Sprintf(`
m0, ok0 = load_json("{}")
m1, ok1 = load_json(%q)
m2, ok2 = load_json("1e500")
m3, ok3 = load_json("{bad}")
m4, ok4 = load_json("null")
g1, gok1 = gjson(%q, "arr.1")
s1, _ = dump_json(m1)
printf("%%v:%%d|%%v:%%d:%%v:%%v:%%s|%%v|%%v|%%v:%%v|%%v:%%v|%%d", ok0, len(m0), ok1, len(m1), m1["k00"], m1["k15"], m1["esc"], ok2, ok3, ok4, m4, gok1, g1["x"], len(s1))
`, bigJSON, bigJSON),
		},
		{
			name: "url_parse_small_large_empty_invalid_typednil",
			script: fmt.Sprintf(`
u0, ok0 = url_parse("https://example.com/path")
u1, ok1 = url_parse(%q)
u2, ok2 = url_parse("://bad url")
s2, _ = dump_json(u2)
printf("%%v:%%d|%%v:%%d:%%v:%%v|%%v:%%s", ok0, len(u0["params"]), ok1, len(u1["params"]), len(u1["params"]["p00"]), u1["params"]["enc"][0], ok2, s2)
`, bigURL),
		},
		{
			name: "geoip_found_nilrec_err",
			script: `
g1 = geoip("114.114.114.114")
g2 = geoip("unknown")
g3 = geoip("bad-err-ip")
s3, _ = dump_json(g3)
printf("%s:%s|%s|%s:%d", g1["city"], g1["isp"], g2["isp"], s3, len(g3))
`,
		},
		{
			name: "geoip_no_db",
			script: `
g = geoip("1.2.3.4")
s, _ = dump_json(g)
printf("%s:%d", s, len(g))
`,
			extra: []arbiter.Opt{func(c *arbiter.Config) {
				delete(c.Private, funcs.PGeoIPDB)
			}},
		},
		{
			name: "user_agent_smallmap",
			script: `
u = user_agent("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
s, _ = dump_json(u)
printf("%s:%s:%d:%s", u["browser"], u["os"], len(u), s)
`,
		},
		{
			name: "parse_date_all_fastpaths",
			script: `
t1, ok1 = parse_date("15/Jun/2026:10:20:30 +0800")
t2, ok2 = parse_date("14 May 2019 19:11:40.164", "Asia/Tokyo")
t3, ok3 = parse_date("2021/12/02 - 11:55:34", "UTC")
t4, ok4 = parse_date("1638417343001")
t5, ok5 = parse_date("not-a-date")
printf("%v:%d|%v:%d|%v:%d|%v:%d|%v:%d", ok1, t1, ok2, t2, ok3, t3, ok4, t4, ok5, t5)
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := compareLegacyAndVM(t, tc.script, tc.extra...)
			require.Empty(t, got.CompileErr+got.RunErr)
			assert.NotEmpty(t, got.Stdout)
		})
	}
}

func TestArbiterJSONRegressionOracleParity(t *testing.T) {
	// >12 keys + duplicate key after flat->hash promotion to verify first-wins across promotion boundary.
	bigDupParts := make([]string, 0, 17)
	for i := 0; i < 15; i++ {
		bigDupParts = append(bigDupParts, fmt.Sprintf(`"k%02d":%d`, i, i))
	}
	bigDupParts = append(bigDupParts, `"k00":999`, `"k14":888`)
	bigDupJSON := `{"obj":{` + strings.Join(bigDupParts, ",") + `}}`

	cases := []struct {
		name       string
		script     string
		wantStdout string
	}{
		// D1: gjson duplicate keys must preserve first-wins (matching gjson Result.Map/Value).
		{
			name: "D1_gjson_dup_keys_basic",
			script: `
v, ok = gjson('{"obj":{"a":1,"a":2}}', 'obj')
s, _ = dump_json(v)
printf("%v|%v|%s", ok, v["a"], s)
`,
			wantStdout: "true|1|{\"a\":1}\n",
		},
		{
			name: "D1_gjson_dup_keys_unicode_escape",
			script: `
v, ok = gjson('{"obj":{"a":1,"\\u0061":2}}', 'obj')
s, _ = dump_json(v)
printf("%v|%v|%s", ok, v["a"], s)
`,
			wantStdout: "true|1|{\"a\":1}\n",
		},
		{
			name: "D1_gjson_dup_keys_in_array",
			script: `
v, ok = gjson('{"arr":[{"a":1,"a":2}]}', 'arr')
s, _ = dump_json(v)
printf("%v|%v|%s", ok, v[0]["a"], s)
`,
			wantStdout: "true|1|[{\"a\":1}]\n",
		},
		{
			name: "D1_gjson_dup_keys_multipath",
			script: `
v, ok = gjson('{"a":1,"b":2}', '{x:a,x:b}')
s, _ = dump_json(v)
printf("%v|%v|%s", ok, v["x"], s)
`,
			wantStdout: "true|1|{\"x\":1}\n",
		},
		{
			name: "D1_gjson_dup_keys_null_first_and_promoted_map",
			script: fmt.Sprintf(`
v1, ok1 = gjson('{"obj":{"a":null,"a":2}}', 'obj')
v2, ok2 = gjson(%q, 'obj')
s1, _ = dump_json(v1)
printf("%%v|%%s|%%v|%%d|%%v|%%v", ok1, s1, ok2, len(v2), v2["k00"], v2["k14"])
`, bigDupJSON),
			wantStdout: "true|{\"a\":null}\n|true|15|0|14",
		},
		// D2: load_json malformed UTF-16 surrogate escapes must match goccy/go-json ("\ufffdA"),
		// while gjson continues matching gjson's own unescaping.
		{
			name: "D2_load_json_lone_surrogate_string",
			script: `
v, ok = load_json('"\\uD800\\u0041"')
printf("%v|%q|%d", ok, v, len(v))
`,
			wantStdout: "true|\"\ufffdA\"|4",
		},
		{
			name: "D2_load_json_lone_surrogate_object_keys_and_values",
			script: `
v1, ok1 = load_json('{"\\uD800\\u0041":1,"\\uD800":2}')
v2, ok2 = load_json('"\\uD800\\uD800\\uDC00"')
v3, ok3 = load_json('"\\uDC00\\u0041"')
v4, ok4 = load_json('{"k":"\\uD800\\u0041"}')
g1, gok1 = gjson('{"k":"\\uD800\\u0041"}', '@this')
s1, _ = dump_json(v1)
printf("%v|%d|%s|%v|%q|%v|%q|%v|%q|%v|%q", ok1, len(v1), s1, ok2, v2, ok3, v3, ok4, v4["k"], gok1, g1["k"])
`,
			wantStdout: "true|2|{\"\ufffd\":2,\"\ufffdA\":1}\n|true|\"\ufffd\U00010000\"|true|\"\ufffdA\"|true|\"\ufffdA\"|true|\"\ufffd\"",
		},
		// D3: load_json non-strict JSON inputs accepted by Legacy goccy/go-json.
		{
			name: "D3_load_json_nonstrict_inputs",
			script: `
v1, ok1 = load_json("01")
v2, ok2 = load_json("-01")
v3, ok3 = load_json("1.")
v4, ok4 = load_json('{"a":01}')
v5, ok5 = load_json("\"a\x01b\"")
printf("%v:%v|%v:%v|%v:%v|%v:%v|%v:%q", ok1, v1, ok2, v2, ok3, v3, ok4, v4["a"], ok5, v5)
`,
			wantStdout: "true:1|true:-1|true:1|true:1|true:\"a\\x01b\"",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := compareLegacyAndVM(t, tc.script)
			require.Empty(t, got.CompileErr+got.RunErr)
			if tc.wantStdout != "" {
				assert.Equal(t, tc.wantStdout, got.Stdout)
			} else {
				assert.NotEmpty(t, got.Stdout)
			}
		})
	}
}

func BenchmarkArbiterSmallMapBuiltins(b *testing.B) {
	cases := []struct {
		name   string
		script string
		runOpt []arbiter.Opt
	}{
		{
			name: "load_json_small",
			script: `
j = "{\"user\":{\"id\":42,\"name\":\"alice\"},\"ok\":true,\"code\":200}"
n = 0
for i = 0; i < 64; i += 1 {
	d, ok = load_json(j)
	if ok {
		n += len(d)
	}
}
`,
		},
		{
			name: "geoip",
			script: `
n = 0
for i = 0; i < 64; i += 1 {
	g = geoip("114.114.114.114")
	n += len(g["city"])
}
`,
			runOpt: []arbiter.Opt{func(c *arbiter.Config) {
				c.Private[funcs.PGeoIPDB] = oracleFixture{}
			}},
		},
		{
			name: "parse_date_httpdate",
			script: `
n = 0
for i = 0; i < 64; i += 1 {
	ts, ok = parse_date("15/Jun/2026:10:20:30 +0800")
	if ok {
		n += ts
	}
}
`,
		},
	}

	for _, tc := range cases {
		for _, eng := range []struct {
			name string
			opt  arbiter.Opt
		}{
			{"Legacy", arbiter.WithEngineLegacy()},
			{"VM", arbiter.WithEngineVM()},
		} {
			b.Run(tc.name+"/"+eng.name, func(b *testing.B) {
				compiled, err := arbiter.Compile(tc.name+".p", tc.script, eng.opt)
				if err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					if err := compiled.Run(tc.runOpt...); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
