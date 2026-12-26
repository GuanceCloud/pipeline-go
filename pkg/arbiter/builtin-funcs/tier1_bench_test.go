// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs_test

import (
	"testing"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter"
)

func BenchmarkPromotedBuiltins(b *testing.B) {
	cases := []struct {
		name   string
		script string
	}{
		{
			name: "str_split",
			script: `
s = "alpha,beta,gamma,delta,epsilon,zeta,eta,theta"
n = 0
for i = 0; i < 64; i += 1 {
	parts = str_split(s, ",")
	n += len(parts)
}
`,
		},
		{
			name: "trim",
			script: `
s = "   \t\n  hello arbiter world  \r\n\t  "
n = 0
for i = 0; i < 64; i += 1 {
	t = trim(s)
	n += len(t)
}
`,
		},
		{
			name: "strfmt",
			script: `
n = 0
for i = 0; i < 64; i += 1 {
	s = strfmt("host=%s status=%d latency=%.2fms", "edge-gw-01", 200, 12.34)
	n += len(s)
}
`,
		},
		{
			name: "url_parse",
			script: `
u = "https://api.example.com:8443/v1/events/search?env=prod&service=auth&tag=a&tag=b"
n = 0
for i = 0; i < 64; i += 1 {
	p, ok = url_parse(u)
	if ok {
		n += len(p["path"])
	}
}
`,
		},
		{
			name: "url_decode",
			script: `
s = "https%3A%2F%2Fexample.com%2Fsearch%3Fq%3Dhello+world%26lang%3Den"
n = 0
for i = 0; i < 64; i += 1 {
	d, ok = url_decode(s)
	if ok {
		n += len(d)
	}
}
`,
		},
		{
			name: "user_agent",
			script: `
ua = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
n = 0
for i = 0; i < 64; i += 1 {
	r = user_agent(ua)
	n += len(r["browser"])
}
`,
		},
		{
			name: "delete",
			script: `
n = 0
for i = 0; i < 64; i += 1 {
	m = {"a": 1, "b": 2, "c": 3, "d": 4}
	delete(m, "b")
	delete(m, "d")
	n += len(m)
}
`,
		},
		{
			name: "time_now",
			script: `
n = 0
for i = 0; i < 64; i += 1 {
	n += time_now("ms")
}
`,
		},
		{
			name: "sql_cover",
			script: `
q = "SELECT id, name, email FROM users WHERE tenant_id = 42 AND status = 'active' AND created_at > 1700000000"
n = 0
for i = 0; i < 64; i += 1 {
	s, ok = sql_cover(q)
	if ok {
		n += len(s)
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
					if err := compiled.Run(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
