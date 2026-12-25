// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package platypus_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/constants"
	"github.com/GuanceCloud/pipeline-go/internal/oracle"
	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/lang/platypus"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	evalNginxScript = `
add_pattern("access_common", "%{NOTSPACE:client_ip} %{NOTSPACE:http_ident} %{NOTSPACE:http_auth} \\[%{HTTPDATE:time}\\] \"%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}\" %{INT:status_code} %{INT:bytes}")
if grok(_, '%{access_common} "%{NOTSPACE:referrer}" "%{GREEDYDATA:agent}"') {
    cast(status_code, "int")
    cast(bytes, "int")
    group_between(status_code, [200, 299], "OK", status)
    group_between(status_code, [400, 499], "warning", status)
    group_between(status_code, [500, 599], "error", status)
    default_time(time)
    rename(resp_bytes, bytes)
    drop_origin_data()
    set_tag(service, "nginx")
}
`
	evalApacheScript = `
if grok(_, "%{COMMONAPACHELOG}") {
    cast(response, "int")
    if bytes != "-" {
        cast(bytes, "int")
    }
    default_time(timestamp)
    set_tag(service, "apache")
}
`
	evalEnvoyScript = `
add_pattern("envoy_log", "\\[%{TIMESTAMP_ISO8601:ts}\\] \"%{WORD:method} %{NOTSPACE:path} %{NOTSPACE:protocol}\" %{INT:status:int} %{NOTSPACE:flags} %{INT:rx:int} %{INT:tx:int} %{INT:duration_ms:int}")
if grok(_, "%{envoy_log}") {
    default_time(ts)
    set_tag(service, "envoy")
}
`
	evalJavaMultilineScript = `
if grok(_, "%{TIMESTAMP_ISO8601:ts} \\[%{LOGLEVEL:level}\\] \\[%{NOTSPACE:thread}\\] %{NOTSPACE:logger} status=%{INT:code:int} - %{GREEDYLINES:detail}") {
    default_time(ts)
    if code >= 500 {
        set_tag(severity, "critical")
    } else {
        set_tag(severity, "normal")
    }
}
`
	evalK8sJSONScript = `
json(_, kubernetes.namespace_name, namespace)
json(_, kubernetes.pod_name, pod)
json(_, kubernetes.container_name, container)
json(_, kubernetes.labels.app, app)
json(_, level, level)
json(_, latency_ms, latency_ms)
cast(latency_ms, "float")
if level == "ERROR" {
    add_key(status, "error")
} elif latency_ms > 200.0 {
    add_key(status, "warning")
} else {
    add_key(status, "info")
}
set_tag(cluster, "prod-cn")
`
	evalCloudTrailWave1Script = `
fn classify_event(src, err_code) {
    if err_code != nil && err_code != "" {
        return "error"
    }
    if src not in ["sts.amazonaws.com", "iam.amazonaws.com"] {
        return "info"
    }
    return "warning"
}
raw = load_json(_)
if raw != nil {
    recs = raw["Records"]
    if recs != nil {
        err_cnt = 0
        for idx, rec in recs {
            src = rec["eventSource"] ?? "unknown"
            ec = rec["errorCode"] ?? ""
            sev = classify_event(src, ec)
            if sev == "error" {
                err_cnt = err_cnt + 1
            }
            if idx == 0 {
                add_key(first_event, rec["eventName"] ?? "none")
                add_key(first_sev, sev)
            }
        }
        add_key(error_records, err_cnt)
        add_key(total_records, len(recs))
    }
}
`
)

func assertPipelineOracleParity(t *testing.T, cases []oracle.PipelineCase) {
	t.Helper()
	rep := oracle.RunPipelineCorpus(
		context.Background(),
		oracle.LegacyPipelineBackend{},
		[]oracle.PipelineBackend{oracle.VMPipelineBackend{}, oracle.VMBatchPipelineBackend{}},
		cases,
	)
	for _, mm := range rep.Mismatches {
		t.Errorf("MISMATCH case=%s candidate=%s diffs=%+v", mm.CaseID, mm.Candidate, mm.Diffs)
	}
	require.Equal(t, len(cases), rep.Passed)
	require.Equal(t, 0, rep.Failed)
}

func TestEval_S1_AccessLogsOracleParity(t *testing.T) {
	fixedTime := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	cases := []oracle.PipelineCase{
		{
			ID:          "s1_nginx_ipv4_200",
			EntryScript: "nginx.p",
			Scripts:     map[string]string{"nginx.p": evalNginxScript},
			Category:    point.Logging,
			Measurement: "nginx",
			Fields: map[string]any{
				"message": `10.20.30.40 - alice [15/Jun/2026:10:20:30 +0800] "GET /api/v1/items?page=1 HTTP/1.1" 200 1024 "https://shop.example.com" "curl/8.6.0"`,
			},
			Time: fixedTime,
		},
		{
			ID:          "s1_nginx_ipv6_503",
			EntryScript: "nginx.p",
			Scripts:     map[string]string{"nginx.p": evalNginxScript},
			Category:    point.Logging,
			Measurement: "nginx",
			Fields: map[string]any{
				"message": `2001:db8::1 - - [15/Jun/2026:10:20:31 +0000] "POST /checkout HTTP/2.0" 503 0 "-" "Mozilla/5.0"`,
			},
			Time: fixedTime,
		},
		{
			ID:          "s1_nginx_malformed_mismatch",
			EntryScript: "nginx.p",
			Scripts:     map[string]string{"nginx.p": evalNginxScript},
			Category:    point.Logging,
			Measurement: "nginx",
			Fields: map[string]any{
				"message": `corrupted access log line without brackets or status`,
			},
			Time: fixedTime,
		},
		{
			ID:          "s1_apache_common_dash_bytes",
			EntryScript: "apache.p",
			Scripts:     map[string]string{"apache.p": evalApacheScript},
			Category:    point.Logging,
			Measurement: "apache",
			Fields: map[string]any{
				"message": `192.168.1.50 - frank [15/Jun/2026:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.0" 304 -`,
			},
			Time: fixedTime,
		},
		{
			ID:          "s1_envoy_access",
			EntryScript: "envoy.p",
			Scripts:     map[string]string{"envoy.p": evalEnvoyScript},
			Category:    point.Logging,
			Measurement: "envoy",
			Fields: map[string]any{
				"message": `[2026-06-15T10:20:30.123Z] "POST /v1/traces HTTP/2" 200 - 4096 128 17`,
			},
			Time: fixedTime,
		},
	}

	assertPipelineOracleParity(t, cases)
}

func TestEval_S2_MultilineLongPrefixAndMismatchIsolation(t *testing.T) {
	fixedTime := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	stackFrame := "\n\tat com.guance.order.Processor.handle(Processor.java:142)"
	stack16K := strings.Repeat(stackFrame, (16*1024)/len(stackFrame)+1)
	prefix16K := strings.Repeat("noise-prefix ", (16*1024)/len("noise-prefix ")+1)
	mismatch16K := strings.Repeat("unmatched-payload ", (16*1024)/len("unmatched-payload ")+1)

	cases := []oracle.PipelineCase{
		{
			ID:          "s2_java_16k_stack",
			EntryScript: "java.p",
			Scripts:     map[string]string{"java.p": evalJavaMultilineScript},
			Category:    point.Logging,
			Measurement: "java",
			Fields: map[string]any{
				"message": "2026-06-15T10:11:12.123Z [ERROR] [worker-1] com.guance.OrderSvc status=500 - NullPointerException" + stack16K,
			},
			Time: fixedTime,
		},
		{
			ID:          "s2_16k_prefix_before_match",
			EntryScript: "java.p",
			Scripts:     map[string]string{"java.p": evalJavaMultilineScript},
			Category:    point.Logging,
			Measurement: "java",
			Fields: map[string]any{
				"message": prefix16K + "2026-06-15T10:11:12.123Z [WARN] [worker-2] com.guance.OrderSvc status=429 - rate limited",
			},
			Time: fixedTime,
		},
		{
			ID:          "s2_16k_mismatch_invalid_utf8",
			EntryScript: "java.p",
			Scripts:     map[string]string{"java.p": evalJavaMultilineScript},
			Category:    point.Logging,
			Measurement: "java",
			Fields: map[string]any{
				"message": mismatch16K + "\xff\xfe",
			},
			Time: fixedTime,
		},
	}

	assertPipelineOracleParity(t, cases)

	// Verify RunBatch alternating match -> mismatch -> match leaves zero stale captures.
	scripts, errs := platypus.NewScripts(
		map[string]string{"java.p": evalJavaMultilineScript},
		lang.WithCat(point.Logging),
		lang.WithNS(constants.NSDefault),
		lang.WithBackend(lang.BackendVM),
	)
	require.Empty(t, errs)
	sc := scripts["java.p"]

	pts := []*point.Point{
		point.NewPoint("java", point.NewKVs(map[string]any{
			"message": "2026-06-15T10:11:12.123Z [ERROR] [t1] com.App status=500 - boom",
		}), point.DefaultLoggingOptions()...),
		point.NewPoint("java", point.NewKVs(map[string]any{
			"message": mismatch16K,
		}), point.DefaultLoggingOptions()...),
		point.NewPoint("java", point.NewKVs(map[string]any{
			"message": "2026-06-15T10:11:13.456Z [INFO] [t2] com.App status=200 - ok",
		}), point.DefaultLoggingOptions()...),
	}
	batchRes := sc.RunBatch(pts, nil, nil)
	require.Equal(t, 3, batchRes.Processed)
	require.Equal(t, 0, batchRes.Errors)
	require.Len(t, batchRes.Kept, 3)

	assert.Equal(t, int64(500), batchRes.Kept[0].Get("code"))
	assert.Nil(t, batchRes.Kept[1].Get("code"), "mismatched point must not receive stale captures from prior point")
	assert.Nil(t, batchRes.Kept[1].Get("detail"))
	assert.Equal(t, int64(200), batchRes.Kept[2].Get("code"))
}

func TestEval_S3_StructuredTelemetryK8sAndCloudTrailWave1(t *testing.T) {
	fixedTime := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	k8sPayload := `{"kubernetes":{"namespace_name":"prod-orders","pod_name":"order-api-7f9b","container_name":"api","labels":{"app":"order-api"}},"level":"WARN","latency_ms":245.5}`

	assertPipelineOracleParity(t, []oracle.PipelineCase{
		{
			ID:          "s3_k8s_json",
			EntryScript: "k8s.p",
			Scripts:     map[string]string{"k8s.p": evalK8sJSONScript},
			Category:    point.Logging,
			Measurement: "k8s",
			Fields:      map[string]any{"message": k8sPayload},
			Time:        fixedTime,
		},
	})

	// Wave 1 CloudTrail nested Records[] transformation.
	cloudTrailPayload := `{"Records":[{"eventSource":"iam.amazonaws.com","eventName":"CreateAccessKey","errorCode":""},{"eventSource":"s3.amazonaws.com","eventName":"GetObject","errorCode":"AccessDenied"},{"eventSource":"ec2.amazonaws.com","eventName":"RunInstances"}]}`
	scripts, errs := platypus.NewScripts(
		map[string]string{"ct.p": evalCloudTrailWave1Script},
		lang.WithCat(point.Logging),
		lang.WithNS(constants.NSDefault),
		lang.WithBackend(lang.BackendVM),
		lang.WithLanguageABI(parser.LanguageABIWave1),
	)
	require.Empty(t, errs)
	sc := scripts["ct.p"]

	pt := point.NewPoint("cloudtrail", point.NewKVs(map[string]any{"message": cloudTrailPayload}), point.DefaultLoggingOptions()...)
	batch := sc.RunBatch([]*point.Point{pt}, nil, nil)
	require.Equal(t, 1, batch.Processed)
	require.Equal(t, 0, batch.Errors)
	assert.Equal(t, "CreateAccessKey", pt.Get("first_event"))
	assert.Equal(t, "warning", pt.Get("first_sev"))
	assert.Equal(t, int64(1), pt.Get("error_records"))
	assert.Equal(t, int64(3), pt.Get("total_records"))
}

func TestEval_S5_GrokDefinitionTimePatternRedefinitionParity(t *testing.T) {
	fixedTime := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	cases := []oracle.PipelineCase{
		{
			ID:          "s5_redefine_referenced_pattern",
			EntryScript: "redef.p",
			Scripts: map[string]string{
				"redef.p": `
add_pattern("A", "foo")
add_pattern("B", "%{A}")
add_pattern("A", "bar")
ok_b = grok(_, "^%{B:val_b}$")
ok_a = grok(_, "^%{A:val_a}$")
`,
			},
			Category:    point.Logging,
			Measurement: "m",
			Fields:      map[string]any{"message": "foo"},
			Time:        fixedTime,
		},
		{
			ID:          "s5_redefine_with_typed_var",
			EntryScript: "redef_typed.p",
			Scripts: map[string]string{
				"redef_typed.p": `
add_pattern("NUM", "%{INT:n:int}")
add_pattern("WRAP", "id=%{NUM}")
add_pattern("NUM", "literal_only")
ok = grok(_, "^%{WRAP}$")
`,
			},
			Category:    point.Logging,
			Measurement: "m",
			Fields:      map[string]any{"message": "id=42"},
			Time:        fixedTime,
		},
	}

	assertPipelineOracleParity(t, cases)
}

type mockBatchIPDB struct{}

func (m *mockBatchIPDB) Init(string, map[string]string) {}
func (m *mockBatchIPDB) Geo(ip string) (*ipdb.IPdbRecord, error) {
	return &ipdb.IPdbRecord{Country: "CN", Region: "Zhejiang", City: "Hangzhou", Isp: "Alibaba"}, nil
}
func (m *mockBatchIPDB) GeoWithChecker(ip string, check ipdb.CheckData) (*ipdb.IPdbRecord, error) {
	rec, _ := m.Geo(ip)
	if check != nil {
		return check(rec), nil
	}
	return rec, nil
}
func (m *mockBatchIPDB) SearchIsp(string) string { return "Alibaba" }

func TestEval_RunBatchWithEnvAndErrorSubPointParity(t *testing.T) {
	t.Run("run_batch_with_env_geoip_parity", func(t *testing.T) {
		src := `geoip(client_ip)`
		for _, backend := range []lang.EngineBackend{lang.BackendLegacy, lang.BackendVM} {
			scripts, errs := platypus.NewScripts(
				map[string]string{"geo.p": src},
				lang.WithCat(point.Logging),
				lang.WithNS(constants.NSDefault),
				lang.WithBackend(backend),
			)
			require.Empty(t, errs)
			pt := point.NewPoint("access", point.NewKVs(map[string]any{"client_ip": "1.2.3.4"}), point.DefaultLoggingOptions()...)
			res := scripts["geo.p"].RunBatchWithEnv([]*point.Point{pt}, nil, nil, platypus.BatchEnv{
				IPDB: &mockBatchIPDB{},
			})
			require.Equal(t, 1, res.Processed)
			require.Equal(t, 0, res.Errors)
			assert.Equal(t, "Hangzhou", pt.Get("city"), "backend=%v", backend)
			assert.Equal(t, "CN", pt.Get("country"), "backend=%v", backend)
		}
	})

	t.Run("subpoint_before_runtime_error_parity", func(t *testing.T) {
		src := `
create_point("sub_m", {"k": "v"}, {"n": 1})
a = [1]
x = a[99]
`
		var legSubs, vmSubs int
		for _, backend := range []lang.EngineBackend{lang.BackendLegacy, lang.BackendVM} {
			scripts, errs := platypus.NewScripts(
				map[string]string{"suberr.p": src},
				lang.WithCat(point.Logging),
				lang.WithNS(constants.NSDefault),
				lang.WithBackend(backend),
			)
			require.Empty(t, errs)
			pt := point.NewPoint("m", point.NewKVs(map[string]any{"message": "x"}), point.DefaultLoggingOptions()...)
			res := scripts["suberr.p"].RunBatch([]*point.Point{pt}, nil, nil)
			require.Equal(t, 1, res.Errors)
			if backend == lang.BackendLegacy {
				legSubs = len(res.SubPoints)
			} else {
				vmSubs = len(res.SubPoints)
			}
		}
		assert.Equal(t, legSubs, vmSubs, "Legacy and VM RunBatch must agree on subpoints emitted before runtime error")
	})
}

func TestEval_S6_AdversarialSecuritySuite(t *testing.T) {
	t.Run("grok_billion_laughs_bomb_rejected", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString(`add_pattern("P00", "abcdefgh")` + "\n")
		for i := 1; i <= 25; i++ {
			fmt.Fprintf(&sb, "add_pattern(\"P%02d\", \"%%{P%02d}%%{P%02d}\")\n", i, i-1, i-1)
		}
		sb.WriteString(`grok(_, "%{P25:x}")` + "\n")

		start := time.Now()
		_, errs := platypus.NewScripts(
			map[string]string{"bomb.p": sb.String()},
			lang.WithCat(point.Logging),
			lang.WithNS(constants.NSDefault),
			lang.WithBackend(lang.BackendVM),
		)
		assert.Less(t, time.Since(start), 2*time.Second)
		require.NotEmpty(t, errs)
	})

	t.Run("deep_parser_nesting_rejected", func(t *testing.T) {
		src := "x = " + strings.Repeat("(", 1200) + "1" + strings.Repeat(")", 1200)
		_, errs := platypus.NewScripts(
			map[string]string{"deep.p": src},
			lang.WithCat(point.Logging),
			lang.WithNS(constants.NSDefault),
			lang.WithBackend(lang.BackendVM),
			lang.WithLanguageABI(parser.LanguageABIWave1),
		)
		require.NotEmpty(t, errs)
	})

	t.Run("wave1_exponential_default_args_rejected", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("fn f0(a = 1) { return a }\n")
		for i := 1; i <= 22; i++ {
			fmt.Fprintf(&sb, "fn f%d(a = f%d() + f%d()) { return a }\n", i, i-1, i-1)
		}
		sb.WriteString("x = f22()\n")

		start := time.Now()
		_, errs := platypus.NewScripts(
			map[string]string{"expdef.p": sb.String()},
			lang.WithCat(point.Logging),
			lang.WithNS(constants.NSDefault),
			lang.WithBackend(lang.BackendVM),
			lang.WithLanguageABI(parser.LanguageABIWave1),
		)
		assert.Less(t, time.Since(start), 2*time.Second)
		require.NotEmpty(t, errs)
	})

	t.Run("oversized_xml_input_safely_ignored", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{"xml.p": `xml(_, "/a/b", out)`},
			lang.WithCat(point.Logging),
			lang.WithNS(constants.NSDefault),
			lang.WithBackend(lang.BackendVM),
		)
		require.Empty(t, errs)
		hugeXML := "<a><b>" + strings.Repeat("x", 5<<20) + "</b></a>"
		pt := point.NewPoint("xml", point.NewKVs(map[string]any{"message": hugeXML}), point.DefaultLoggingOptions()...)
		start := time.Now()
		res := scripts["xml.p"].RunBatch([]*point.Point{pt}, nil, nil)
		assert.Less(t, time.Since(start), 2*time.Second)
		assert.Equal(t, 0, res.Errors)
		assert.Nil(t, pt.Get("out"))
	})
}

func BenchmarkEval_S1_AccessLogs(b *testing.B) {
	workloads := []struct {
		name   string
		script string
		line   string
	}{
		{
			name:   "Nginx",
			script: evalNginxScript,
			line:   `10.20.30.40 - alice [15/Jun/2026:10:20:30 +0800] "GET /api/v1/items?page=1 HTTP/1.1" 200 1024 "https://shop.example.com" "curl/8.6.0"`,
		},
		{
			name:   "Apache",
			script: evalApacheScript,
			line:   `192.168.1.50 - frank [15/Jun/2026:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.0" 200 2326`,
		},
		{
			name:   "Envoy",
			script: evalEnvoyScript,
			line:   `[2026-06-15T10:20:30.123Z] "POST /v1/traces HTTP/2" 200 - 4096 128 17`,
		},
	}

	for _, wl := range workloads {
		legMap, errs := platypus.NewScripts(map[string]string{"s.p": wl.script}, lang.WithCat(point.Logging), lang.WithNS(constants.NSDefault), lang.WithBackend(lang.BackendLegacy))
		if len(errs) > 0 {
			b.Fatal(errs)
		}
		vmMap, errs := platypus.NewScripts(map[string]string{"s.p": wl.script}, lang.WithCat(point.Logging), lang.WithNS(constants.NSDefault), lang.WithBackend(lang.BackendVM))
		if len(errs) > 0 {
			b.Fatal(errs)
		}
		legSc, vmSc := legMap["s.p"], vmMap["s.p"]

		b.Run(wl.name+"/Legacy", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				pt := point.NewPoint("log", point.NewKVs(map[string]any{"message": wl.line}), point.DefaultLoggingOptions()...)
				_ = legSc.RunBatch([]*point.Point{pt}, nil, nil)
			}
		})
		b.Run(wl.name+"/VM_Single", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				pt := point.NewPoint("log", point.NewKVs(map[string]any{"message": wl.line}), point.DefaultLoggingOptions()...)
				_ = vmSc.RunBatch([]*point.Point{pt}, nil, nil)
			}
		})
		b.Run(wl.name+"/VM_Batch64", func(b *testing.B) {
			const batchSize = 64
			pts := make([]*point.Point, batchSize)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i += batchSize {
				n := batchSize
				if i+n > b.N {
					n = b.N - i
				}
				for j := 0; j < n; j++ {
					pts[j] = point.NewPoint("log", point.NewKVs(map[string]any{"message": wl.line}), point.DefaultLoggingOptions()...)
				}
				_ = vmSc.RunBatch(pts[:n], nil, nil)
			}
		})
	}
}

func BenchmarkEval_S2_MultilineAndMismatch(b *testing.B) {
	stackFrame := "\n\tat com.guance.order.Processor.handle(Processor.java:142)"
	stack16K := "2026-06-15T10:11:12.123Z [ERROR] [worker-1] com.guance.OrderSvc status=500 - NPE" + strings.Repeat(stackFrame, (16*1024)/len(stackFrame)+1)
	mismatch16K := strings.Repeat("unmatched-log-payload ", (16*1024)/len("unmatched-log-payload ")+1)

	vmMap, errs := platypus.NewScripts(map[string]string{"java.p": evalJavaMultilineScript}, lang.WithCat(point.Logging), lang.WithNS(constants.NSDefault), lang.WithBackend(lang.BackendVM))
	if len(errs) > 0 {
		b.Fatal(errs)
	}
	vmSc := vmMap["java.p"]

	b.Run("Java16K_VM_Batch16", func(b *testing.B) {
		const batchSize = 16
		pts := make([]*point.Point, batchSize)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i += batchSize {
			n := batchSize
			if i+n > b.N {
				n = b.N - i
			}
			for j := 0; j < n; j++ {
				pts[j] = point.NewPoint("java", point.NewKVs(map[string]any{"message": stack16K}), point.DefaultLoggingOptions()...)
			}
			_ = vmSc.RunBatch(pts[:n], nil, nil)
		}
	})

	b.Run("Mismatch90Pct_VM_Batch64", func(b *testing.B) {
		const batchSize = 64
		pts := make([]*point.Point, batchSize)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i += batchSize {
			n := batchSize
			if i+n > b.N {
				n = b.N - i
			}
			for j := 0; j < n; j++ {
				msg := mismatch16K
				if j%10 == 0 {
					msg = stack16K
				}
				pts[j] = point.NewPoint("java", point.NewKVs(map[string]any{"message": msg}), point.DefaultLoggingOptions()...)
			}
			_ = vmSc.RunBatch(pts[:n], nil, nil)
		}
	})
}

func BenchmarkEval_S3_StructuredTelemetry(b *testing.B) {
	k8sPayload := `{"kubernetes":{"namespace_name":"prod-orders","pod_name":"order-api-7f9b","container_name":"api","labels":{"app":"order-api"}},"level":"WARN","latency_ms":245.5}`
	cloudTrailPayload := `{"Records":[{"eventSource":"iam.amazonaws.com","eventName":"CreateAccessKey","errorCode":""},{"eventSource":"s3.amazonaws.com","eventName":"GetObject","errorCode":"AccessDenied"},{"eventSource":"ec2.amazonaws.com","eventName":"RunInstances"}]}`

	legK8s, errs := platypus.NewScripts(map[string]string{"k8s.p": evalK8sJSONScript}, lang.WithCat(point.Logging), lang.WithNS(constants.NSDefault), lang.WithBackend(lang.BackendLegacy))
	if len(errs) > 0 {
		b.Fatal(errs)
	}
	vmK8s, errs := platypus.NewScripts(map[string]string{"k8s.p": evalK8sJSONScript}, lang.WithCat(point.Logging), lang.WithNS(constants.NSDefault), lang.WithBackend(lang.BackendVM))
	if len(errs) > 0 {
		b.Fatal(errs)
	}
	vmCT, errs := platypus.NewScripts(map[string]string{"ct.p": evalCloudTrailWave1Script}, lang.WithCat(point.Logging), lang.WithNS(constants.NSDefault), lang.WithBackend(lang.BackendVM), lang.WithLanguageABI(parser.LanguageABIWave1))
	if len(errs) > 0 {
		b.Fatal(errs)
	}

	b.Run("K8s/Legacy", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			pt := point.NewPoint("k8s", point.NewKVs(map[string]any{"message": k8sPayload}), point.DefaultLoggingOptions()...)
			_ = legK8s["k8s.p"].RunBatch([]*point.Point{pt}, nil, nil)
		}
	})
	b.Run("K8s/VM_Batch64", func(b *testing.B) {
		const batchSize = 64
		pts := make([]*point.Point, batchSize)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i += batchSize {
			n := batchSize
			if i+n > b.N {
				n = b.N - i
			}
			for j := 0; j < n; j++ {
				pts[j] = point.NewPoint("k8s", point.NewKVs(map[string]any{"message": k8sPayload}), point.DefaultLoggingOptions()...)
			}
			_ = vmK8s["k8s.p"].RunBatch(pts[:n], nil, nil)
		}
	})
	b.Run("CloudTrail_Wave1/VM_Batch64", func(b *testing.B) {
		const batchSize = 64
		pts := make([]*point.Point, batchSize)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i += batchSize {
			n := batchSize
			if i+n > b.N {
				n = b.N - i
			}
			for j := 0; j < n; j++ {
				pts[j] = point.NewPoint("ct", point.NewKVs(map[string]any{"message": cloudTrailPayload}), point.DefaultLoggingOptions()...)
			}
			_ = vmCT["ct.p"].RunBatch(pts[:n], nil, nil)
		}
	})
}

func TestWave1WithExplicitLegacyBackendRejectedConsistently(t *testing.T) {
	scripts, errs := platypus.NewScripts(
		map[string]string{"w1.p": `fn f(x) { return x + 1 }; add_key(v, f(1))`},
		lang.WithCat(point.Logging),
		lang.WithBackend(lang.BackendLegacy),
		lang.WithLanguageABI(parser.LanguageABIWave1),
	)
	assert.Empty(t, scripts)
	require.Contains(t, errs, "w1.p")
	assert.Contains(t, errs["w1.p"].Error(), "BackendLegacy does not support LanguageABIWave1")
}

func TestShadowOracleSkipsDuplicateSideEffects(t *testing.T) {
	var uploaded []*point.Point
	scripts, errs := platypus.NewScripts(
		map[string]string{
			"agg.p": `
agg_create("req_agg", on_count=100, keep_value=false)
agg_metric("req_agg", "cnt", "sum", ["svc"], "v")
add_key(ok, true)
`,
		},
		lang.WithCat(point.Logging),
		lang.WithBackend(lang.BackendShadowOracle),
		lang.WithAggBkt(func(_ point.Category, _ string, d any) error {
			uploaded = append(uploaded, d.([]*point.Point)...)
			return nil
		}, nil),
	)
	require.Empty(t, errs)
	sc := scripts["agg.p"]

	plpt := ptinput.NewPlPt(point.Logging, "svc", map[string]string{"svc": "api"}, map[string]any{"message": "hi", "v": int64(1)}, time.Unix(1700000000, 0))
	require.NoError(t, sc.Run(plpt, nil, nil))
	sc.Cleanup()

	require.Len(t, uploaded, 1)
	assert.Equal(t, float64(1), uploaded[0].Get("cnt"), "ShadowOracle must not duplicate agg_metric writes")
}
