// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package platypus_test

import (
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/lang/platypus"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/platypus/pkg/parser"
)

const benchNginxScript = `
grok(_, "%{NOTSPACE:client_ip} %{NOTSPACE:http_ident} %{NOTSPACE:http_auth} \\[%{HTTPDATE:time}\\] \"%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}\" %{INT:status_code} %{INT:bytes}")
default_time(time)
cast(status_code, "int")
cast(bytes, "int")
rename(resp_bytes, bytes)
drop_origin_data()
if status_code >= 500 {
    add_key(status, "error")
} elif status_code >= 400 {
    add_key(status, "warning")
} else {
    add_key(status, "OK")
}
set_tag(service, "nginx")
`

const benchNginxLog = `192.168.1.42 - - [15/Jun/2026:10:20:30 +0800] "GET /api/v1/orders?id=12345 HTTP/1.1" 200 4096`

const benchJSONScript = `
json(_, service, svc)
json(_, env, deploy_env)
json(_, http.method, method)
json(_, http.path, path)
json(_, http.status, status_code)
json(_, http.latency_ms, latency_ms)
cast(status_code, "int")
if status_code >= 500 {
    add_key(status, "error")
    add_key(severity, "high")
} elif status_code >= 400 {
    add_key(status, "warning")
    add_key(severity, "medium")
} else {
    add_key(status, "info")
    add_key(severity, "low")
}
set_tag(env, deploy_env)
set_tag(service, svc)
`

const benchJSONLog = `{"service":"checkout","env":"prod","http":{"method":"POST","path":"/api/v1/pay","status":"503","latency_ms":142.5}}`

const benchLoopLegacyScript = `
total = 0
for i = 0; i < 20; i += 1 {
    total += i * 2 + 1
}
if status_code >= 500 {
    add_key(level, "error")
} elif status_code >= 400 {
    add_key(level, "warning")
} else {
    add_key(level, "info")
}
add_key(score, total)
set_tag(region, "cn-hangzhou")
`

const benchLoopWave1Script = `
fn score_and_level(code int, n int) -> (int, str) {
    total = 0
    i = 0
    while i < n {
        total += i * 2 + 1
        i += 1
    }
    if code >= 500 {
        return total, "error"
    } elif code >= 400 {
        return total, "warning"
    }
    return total, "info"
}

sc, lvl = score_and_level(status_code ?? 200, 20)
add_key(level, lvl)
add_key(score, sc)
set_tag(region, "cn-hangzhou")
`

func compileBenchScript(b *testing.B, name, src string, opts ...lang.Option) *platypus.PlScript {
	b.Helper()
	allOpts := append([]lang.Option{lang.WithCat(point.Logging)}, opts...)
	scripts, errs := platypus.NewScripts(map[string]string{name: src}, allOpts...)
	if len(errs) > 0 {
		b.Fatalf("compile %s failed: %v", name, errs)
	}
	sc := scripts[name]
	b.Cleanup(sc.Cleanup)
	return sc
}

func makeBenchPoint(name string, msg string, extra map[string]any, ts time.Time) *point.Point {
	fields := make(map[string]any, len(extra)+1)
	if msg != "" {
		fields["message"] = msg
	}
	for k, v := range extra {
		fields[k] = v
	}
	return point.NewPoint(name, point.NewKVs(fields), point.WithTime(ts))
}

func benchSingleScript(b *testing.B, sc *platypus.PlScript, meas, msg string, extra map[string]any) {
	ts := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	template := makeBenchPoint(meas, msg, extra, ts)
	baseKVs := append(point.KVs(nil), template.KVs()...)

	// Pre-allocate a scratch point reused across iterations (resetting KVs to original values).
	workKVs := make(point.KVs, len(baseKVs), len(baseKVs)+16)
	resetPt := func() *point.Point {
		workKVs = workKVs[:len(baseKVs)]
		for i, kv := range baseKVs {
			cp := *kv
			switch v := kv.Val.(type) {
			case *point.Field_S:
				sv := *v
				cp.Val = &sv
			case *point.Field_I:
				iv := *v
				cp.Val = &iv
			}
			workKVs[i] = &cp
		}
		template.PBPoint().Fields = workKVs
		template.PBPoint().Time = ts.UnixNano()
		return template
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		plpt := ptinput.PtWrap(point.Logging, resetPt())
		if err := sc.Run(plpt, nil, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func benchBatchScript(b *testing.B, sc *platypus.PlScript, meas, msg string, extra map[string]any) {
	const batchSize = 64
	ts := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	template := makeBenchPoint(meas, msg, extra, ts)
	baseKVs := append(point.KVs(nil), template.KVs()...)

	pts := make([]*point.Point, batchSize)
	backing := make([]point.KVs, batchSize)
	for j := 0; j < batchSize; j++ {
		backing[j] = make(point.KVs, len(baseKVs), len(baseKVs)+16)
		pts[j] = point.NewPoint(meas, nil, point.WithTime(ts))
	}

	resetBatch := func(n int) []*point.Point {
		for j := 0; j < n; j++ {
			kvs := backing[j][:len(baseKVs)]
			for i, kv := range baseKVs {
				cp := *kv
				switch v := kv.Val.(type) {
				case *point.Field_S:
					sv := *v
					cp.Val = &sv
				case *point.Field_I:
					iv := *v
					cp.Val = &iv
				}
				kvs[i] = &cp
			}
			pts[j].PBPoint().Fields = kvs
			pts[j].PBPoint().Time = ts.UnixNano()
		}
		return pts[:n]
	}

	b.ReportAllocs()
	b.ResetTimer()
	remaining := b.N
	for remaining > 0 {
		n := batchSize
		if remaining < n {
			n = remaining
		}
		res := sc.RunBatch(resetBatch(n), nil, nil)
		if res.Errors != 0 {
			b.Fatalf("unexpected batch errors: %d", res.Errors)
		}
		remaining -= n
	}
}

func BenchmarkNginxAccess_Legacy(b *testing.B) {
	sc := compileBenchScript(b, "nginx.p", benchNginxScript, lang.WithBackend(lang.BackendLegacy))
	benchSingleScript(b, sc, "nginx", benchNginxLog, nil)
}

func BenchmarkNginxAccess_VM(b *testing.B) {
	sc := compileBenchScript(b, "nginx.p", benchNginxScript, lang.WithBackend(lang.BackendVM))
	benchSingleScript(b, sc, "nginx", benchNginxLog, nil)
}

func BenchmarkNginxAccess_VM_RunBatch(b *testing.B) {
	sc := compileBenchScript(b, "nginx.p", benchNginxScript, lang.WithBackend(lang.BackendVM))
	benchBatchScript(b, sc, "nginx", benchNginxLog, nil)
}

func BenchmarkJSON6Fields_Legacy(b *testing.B) {
	sc := compileBenchScript(b, "json.p", benchJSONScript, lang.WithBackend(lang.BackendLegacy))
	benchSingleScript(b, sc, "app", benchJSONLog, nil)
}

func BenchmarkJSON6Fields_VM(b *testing.B) {
	sc := compileBenchScript(b, "json.p", benchJSONScript, lang.WithBackend(lang.BackendVM))
	benchSingleScript(b, sc, "app", benchJSONLog, nil)
}

func BenchmarkJSON6Fields_VM_RunBatch(b *testing.B) {
	sc := compileBenchScript(b, "json.p", benchJSONScript, lang.WithBackend(lang.BackendVM))
	benchBatchScript(b, sc, "app", benchJSONLog, nil)
}

func BenchmarkLogRoutingLoop_Legacy(b *testing.B) {
	sc := compileBenchScript(b, "loop.p", benchLoopLegacyScript, lang.WithBackend(lang.BackendLegacy))
	benchSingleScript(b, sc, "app", "req", map[string]any{"status_code": int64(503)})
}

func BenchmarkLogRoutingLoop_VM(b *testing.B) {
	sc := compileBenchScript(b, "loop.p", benchLoopLegacyScript, lang.WithBackend(lang.BackendVM))
	benchSingleScript(b, sc, "app", "req", map[string]any{"status_code": int64(503)})
}

func BenchmarkLogRoutingLoop_VM_RunBatch(b *testing.B) {
	sc := compileBenchScript(b, "loop.p", benchLoopLegacyScript, lang.WithBackend(lang.BackendVM))
	benchBatchScript(b, sc, "app", "req", map[string]any{"status_code": int64(503)})
}

func BenchmarkLogRoutingWave1Fn_VM_RunBatch(b *testing.B) {
	sc := compileBenchScript(b, "wave1.p", benchLoopWave1Script, lang.WithBackend(lang.BackendVM), lang.WithLanguageABI(parser.LanguageABIWave1))
	benchBatchScript(b, sc, "app", "req", map[string]any{"status_code": int64(503)})
}
