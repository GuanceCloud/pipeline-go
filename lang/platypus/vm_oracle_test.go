// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package platypus_test

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/internal/oracle"
	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/lang/platypus"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVMOracleComprehensiveCorpus(t *testing.T) {
	fixedTime := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	cases := []oracle.PipelineCase{
		{
			ID:          "nginx_access_full",
			EntryScript: "nginx.p",
			Scripts: map[string]string{
				"nginx.p": `
add_pattern("access_common", "%{NOTSPACE:client_ip} %{NOTSPACE:http_ident} %{NOTSPACE:http_auth} \\[%{HTTPDATE:time}\\] \"%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}\" %{INT:status_code} %{INT:bytes}")
grok(_, '%{access_common} "%{NOTSPACE:referrer}" "%{GREEDYDATA:agent}"')
user_agent(agent)
cast(status_code, "int")
cast(bytes, "int")
group_between(status_code, [200, 299], "OK", status)
group_between(status_code, [400, 499], "warning", status)
group_between(status_code, [500, 599], "error", status)
nullif(http_ident, "-")
nullif(http_auth, "-")
default_time(time)
drop_origin_data()
set_tag(service, "nginx")
`,
			},
			Category:    point.Logging,
			Measurement: "nginx",
			Fields: map[string]any{
				"message": `127.0.0.1 - - [15/Jun/2026:10:20:30 +0800] "GET /api/v1/orders?id=42 HTTP/1.1" 502 4096 "https://example.com" "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/122.0.0.0 Safari/537.36"`,
			},
			Time: fixedTime,
		},
		{
			ID:          "json_multi_extract_and_routing",
			EntryScript: "json.p",
			Scripts: map[string]string{
				"json.p": `
json(_, service, svc)
json(_, http.method, method)
json(_, http.status, status_code)
json(_, http.latency_ms, latency)
json(_, items[0].sku, first_sku)
json(_, extra, ext, delete_after_extract=true)
cast(status_code, "int")
if status_code >= 500 {
    add_key(status, "error")
    add_key(alert, true)
} elif status_code >= 400 {
    add_key(status, "warning")
} else {
    add_key(status, "info")
}
set_tag(env, "prod")
rename(resp_code, status_code)
`,
			},
			Category:    point.Logging,
			Measurement: "app",
			Fields: map[string]any{
				"message": `{"service":"checkout","http":{"method":"POST","status":"503","latency_ms":145.5},"items":[{"sku":"SKU-1"}],"extra":"drop-me"}`,
			},
			Time: fixedTime,
		},
		{
			ID:          "json_all_and_gjson_and_valid_json",
			EntryScript: "json_all.p",
			Scripts: map[string]string{
				"json_all.p": `
add_key(is_valid, valid_json(_))
add_key(is_vaild, vaild_json(_))
gjson(_, "meta.ver", "version")
json_all()
`,
			},
			Category:    point.Logging,
			Measurement: "app",
			Fields: map[string]any{
				"message": `{"meta":{"ver":"2.1"},"count":10,"ok":true}`,
			},
			Time: fixedTime,
		},
		{
			ID:          "mongodb_backtick_json",
			EntryScript: "mongo.p",
			Scripts: map[string]string{
				"mongo.p": `
json(_, t, "tmp")
json(tmp, ` + "`$date`" + `, "time")
json(_, s, "status")
json(_, c, "component")
json(_, msg, "msg")
drop_key(tmp)
default_time(time)
`,
			},
			Category:    point.Logging,
			Measurement: "mongodb",
			Fields: map[string]any{
				"message": `{"t":{"$date":"2026-06-15T08:00:00.123+00:00"},"s":"I","c":"NETWORK","msg":"connection accepted"}`,
			},
			Time: fixedTime,
		},
		{
			ID:          "use_child_exit_and_transitive_use",
			EntryScript: "parent.p",
			Scripts: map[string]string{
				"grandchild.p": `
add_key(step_gc, "done")
exit()
add_key(never_gc, true)
`,
				"child.p": `
add_key(step_child_before, 1)
use("grandchild.p")
add_key(step_child_after, 2)
exit()
add_key(never_child, true)
`,
				"parent.p": `
add_key(step_parent_before, "start")
use("child.p")
add_key(step_parent_after, "end")
`,
			},
			Category:    point.Logging,
			Measurement: "app",
			Fields:      map[string]any{"message": "chain"},
			Time:        fixedTime,
		},
		{
			ID:          "use_circular_dependency_compile_error",
			EntryScript: "a.p",
			Scripts: map[string]string{
				"a.p": `use("b.p")`,
				"b.p": `use("a.p")`,
			},
			Category:    point.Logging,
			Measurement: "app",
			Fields:      map[string]any{"message": "cycle"},
			Time:        fixedTime,
		},
		{
			ID:          "use_missing_child_compile_error",
			EntryScript: "a.p",
			Scripts: map[string]string{
				"a.p": `use("does_not_exist.p")`,
			},
			Category:    point.Logging,
			Measurement: "app",
			Fields:      map[string]any{"message": "missing"},
			Time:        fixedTime,
		},
		{
			ID:          "cache_direct_and_use_child",
			EntryScript: "main.p",
			Scripts: map[string]string{
				"sub.p": `
cache_set("k_sub", "val_from_sub", 30)
`,
				"main.p": `
use("sub.p")
v = cache_get("k_sub")
add_key(cached_val, v)
`,
			},
			Category:    point.Logging,
			Measurement: "app",
			Fields:      map[string]any{"message": "cache"},
			Time:        fixedTime,
		},
		{
			ID:          "create_point_subpoint_metric",
			EntryScript: "cp.p",
			Scripts: map[string]string{
				"cp.p": `
add_key(seen, true)
create_point("derived_metric", {"host": "h1"}, {"val": 42, "latency": 1.5}, category="metric")
`,
			},
			Category:    point.Logging,
			Measurement: "app",
			Fields:      map[string]any{"message": "make sub"},
			Time:        fixedTime,
		},
		{
			ID:          "setopt_disable_status_mapping",
			EntryScript: "opt.p",
			Scripts: map[string]string{
				"opt.p": `
setopt(status_mapping=false)
add_key(status, "e")
`,
			},
			Category:    point.Logging,
			Measurement: "app",
			Fields:      map[string]any{"message": "raw status"},
			Time:        fixedTime,
		},
		{
			ID:          "log_option_ignore_status_drops_point",
			EntryScript: "ign.p",
			Scripts: map[string]string{
				"ign.p": `add_key(status, "debug")`,
			},
			Category:    point.Logging,
			Measurement: "app",
			Fields:      map[string]any{"message": "dbg"},
			Time:        fixedTime,
			LogOption:   &lang.LogOption{IgnoreStatus: []string{"debug"}},
		},
		{
			ID:          "pt_kvs_full_operations_and_literal_underscore",
			EntryScript: "kvs.p",
			Scripts: map[string]string{
				"kvs.p": `
pt_kvs_set("_", "under")
pt_kvs_set("dyn_tag", "tval", as_tag=true)
pt_kvs_set("dyn_map", {"k": "v"}, raw=true)
pt_kvs_set_map({"keep1": 10, "keep2": "ok", "skip": "no", "p_hit": true}, include_keys=["keep1"], key_patterns=["p_*"])
add_key(from_raw, pt_kvs_get("dyn_map", raw=true)["k"])
add_key(from_msg, pt_kvs_get("_"))
pt_kvs_del("old_key")
`,
			},
			Category:    point.Logging,
			Measurement: "app",
			Fields:      map[string]any{"message": "hello", "old_key": "gone"},
			Time:        fixedTime,
		},
		{
			ID:          "strings_regex_cidr_cover_url_xml_b64",
			EntryScript: "text.p",
			Scripts: map[string]string{
				"text.p": `
lowercase(up_s)
uppercase(lo_s)
trim(sp_s)
replace(rep_s, "\\d+", "X")
add_key(m_ok, match("^[a-z]+X$", rep_s))
add_key(c_ok, cidr(ip, "10.0.0.0/8"))
add_key(r_len, strlen("hello世界"))
add_key(b_len, len("hello世界"))
cover(secret, [3, 6])
sql_cover(sql_stmt)
url_decode(encoded_url)
url_parse(full_url)
b64enc(plain_txt)
b64dec(b64_txt)
xml(xml_doc, "/root/item", item_val)
strfmt(formatted, "%s=%d", up_s, 7)
add_key(t_id, conv_traceid_w3c_to_dd("4bf92f3577b34da6a3ce929d0e0e4736"))
`,
			},
			Category:    point.Logging,
			Measurement: "app",
			Fields: map[string]any{
				"up_s":        "ABC",
				"lo_s":        "xyz",
				"sp_s":        "  hi  ",
				"rep_s":       "abc123",
				"ip":          "10.20.30.40",
				"secret":      "1234567890",
				"sql_stmt":    "SELECT name FROM users WHERE id = 123",
				"encoded_url": "a%20b%2Fc",
				"full_url":    "https://host.local:8080/a/b?x=1",
				"plain_txt":   "hello",
				"b64_txt":     "d29ybGQ=",
				"xml_doc":     "<root><item>val1</item></root>",
			},
			Time: fixedTime,
		},
		{
			ID:          "time_functions_and_timezone_and_duration",
			EntryScript: "tm.p",
			Scripts: map[string]string{
				"tm.p": `
default_time_with_fmt(fmt_ts, "2006-01-02 15:04:05", "UTC")
parse_date(pd_ts, "2026", "Jun", "15", "10", "20", "30", "0", "UTC")
datetime(fmt_ts, "ns", "RFC3339")
parse_duration(dur)
duration_precision(dur, "ns", "us")
default_time(time, "UTC")
`,
			},
			Category:    point.Logging,
			Measurement: "app",
			Fields: map[string]any{
				"fmt_ts": "2026-06-15 10:20:30",
				"dur":    "150ms",
				"time":   "2026-06-15T10:20:30Z",
			},
			Time: fixedTime,
		},
		{
			ID:          "commit_prefix_on_runtime_error",
			EntryScript: "prefix.p",
			Scripts: map[string]string{
				"prefix.p": `
add_key(prefix_written, "yes")
set_tag(prefix_tag, "t1")
duration_precision(nonexistent_dur, "ms", "ns")
add_key(after_err, "no")
`,
			},
			Category:    point.Logging,
			Measurement: "app",
			Fields:      map[string]any{"message": "err"},
			Time:        fixedTime,
		},
		{
			ID:          "loops_containers_indexing_slicing_arithmetic",
			EntryScript: "ctrl.p",
			Scripts: map[string]string{
				"ctrl.p": `
nums = [10, 20, 30, 40, 50]
total = 0
for x in nums {
    if x == 20 {
        continue
    }
    if x == 50 {
        break
    }
    total += x
}
sub = nums[1:4]
m = {"a": 1, "b": 2}
m["c"] = total
delete(m, "a")
add_key(total)
add_key(sub_len, len(sub))
add_key(m_c, m["c"])
add_key(has_b, "b" in m)
add_key(has_a, "a" in m)
`,
			},
			Category:    point.Logging,
			Measurement: "app",
			Fields:      map[string]any{"message": "loop"},
			Time:        fixedTime,
		},
		{
			ID:          "metric_category_pipeline",
			EntryScript: "metric.p",
			Scripts: map[string]string{
				"metric.p": `
cast(cpu_usage, "float")
if cpu_usage > 80.0 {
    set_tag(hot, "true")
}
add_key(cpu_pct, cpu_usage / 100.0)
`,
			},
			Category:    point.Metric,
			Measurement: "cpu",
			Tags:        map[string]string{"host": "node-1"},
			Fields:      map[string]any{"cpu_usage": "85.5"},
			Time:        fixedTime,
		},
	}

	rep := oracle.RunPipelineCorpus(
		context.Background(),
		oracle.LegacyPipelineBackend{},
		[]oracle.PipelineBackend{oracle.VMPipelineBackend{}, oracle.VMBatchPipelineBackend{}},
		cases,
	)

	for _, mm := range rep.Mismatches {
		t.Errorf("MISMATCH case=%s candidate=%s diffs=%+v", mm.CaseID, mm.Candidate, mm.Diffs)
	}
	require.Equal(t, len(cases), rep.Total)
	require.Equal(t, len(cases), rep.Passed)
	require.Equal(t, 0, rep.Failed)
}

func TestVMOracleAll17DataKitRealScripts(t *testing.T) {
	dir := os.Getenv("PIPELINE_SCRIPT_DIRECTORY")
	if dir == "" {
		dir = "/Users/vircoys/gitlab.jiagouyun.com/cloudcare-tools/datakit/internal/pipeline/testdata/jit-real-scripts"
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Skipf("DataKit real pipeline scripts directory %q not present: %v", dir, err)
	}

	var scriptFiles []string
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".p" {
			scriptFiles = append(scriptFiles, e.Name())
		}
	}
	sort.Strings(scriptFiles)
	require.NotEmpty(t, scriptFiles, "expected .p scripts in %s", dir)

	sampleLogs := map[string][]string{
		"nginx.p": {
			`192.168.1.10 - admin [15/Jun/2026:10:20:30 +0800] "GET /api/health HTTP/1.1" 200 512 "https://ref.local" "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/120.0.0.0"`,
			`2026/06/15 10:20:30 [error] 123#0: *456 upstream timed out, client: 10.0.0.5, server: api.local, request: "POST /v1/pay HTTP/1.1", upstream: "http://127.0.0.1:8080/v1/pay", host: "api.local"`,
			`unmatched malformed nginx line`,
		},
		"apache.p": {
			`192.168.1.1 - - [15/Jun/2026:10:20:30 +0800] "GET /index.html HTTP/1.1" 404 1234`,
			`[Mon Jun 15 10:20:30.123456 2026] [core:error] [pid 1234:tid 5678] AH00124: Request exceeded limit`,
			`unmatched apache log`,
		},
		"mysql.p": {
			`2026-06-15T10:20:30.123456Z 42 Query SELECT * FROM orders`,
			`2026-06-15T10:20:30.123456Z 0 [Warning] Changed limits: max_open_files: 1024`,
			"# Time: 2026-06-15T10:20:30.123456Z\n# User@Host: root @ localhost [127.0.0.1] Id: 99\n# Query_time: 1.523 Lock_time: 0.012 Rows_sent: 10 Rows_examined: 5000\n# Thread_id: 99 Killed: 0 Errno: 0\nSELECT * FROM huge_table;",
			`unmatched mysql log`,
		},
		"redis.p": {
			`1234:M 15 Jun 2026 10:20:30.123 * Ready to accept connections`,
			`1234:C 15 Jun 2026 10:20:30.123 # Warning: no config file specified`,
			`unmatched redis log`,
		},
		"mongodb.p": {
			`{"t":{"$date":"2026-06-15T10:20:30.123+00:00"},"s":"I","c":"NETWORK","ctx":"conn1","msg":"Accepted connection"}`,
			`not json at all`,
		},
		"elasticsearch.p": {
			`[2026-06-15T10:20:30,123][WARN ][i.s.s.query ] [es-node-1] [logs-2026][0] took[150ms], took_millis[150] extra`,
			`[2026-06-15T10:20:30,123][INFO ][o.e.n.Node ] [es-node-1] started`,
			`unmatched es log`,
		},
		"consul.p": {
			`Jun 15 10:20:30 consul-1 consul[1234]: 2026-06-15T10:20:30.123+0800 [INFO] agent.server: Raft leadership acquired`,
			`unmatched consul line`,
		},
		"dameng.p": {
			`2026-06-15 10:20:30 [ERROR] database checkpoint failed`,
			`unmatched dameng`,
		},
		"jenkins.p": {
			"2026-06-15 10:20:30.123+0000 [id=42]\tWARNING\thudson.model.Run finished",
			`unmatched jenkins`,
		},
		"kafka.p": {
			`2026-06-15 10:20:30,123 [main] INFO  KafkaServer - started`,
			`125 [worker] ERROR Broker - failed`,
			`unmatched kafka`,
		},
		"kingbase.p": {
			`2026-06-15 10:20:30.123 CST [1234] ERROR: relation does not exist`,
			`unmatched kingbase`,
		},
		"postgresql.p": {
			`2026-06-15 10:20:30.123 UTC [1234] postgres@mydb ERROR: duplicate key value`,
			`2026-06-15 10:20:30.123 UTC [1234] LOG: database system is ready`,
			`unmatched pg`,
		},
		"rabbitmq.p": {
			`2026-06-15 10:20:30.123 [info] accepting AMQP connection`,
			`ERROR REPORT==== 15-Jun-2026::10:20:30 === crasher`,
			`unmatched rabbit`,
		},
		"solr.p": {
			`2026-06-15 10:20:30.123 INFO (qtp123-1) [ x:core1 ] o.a.s.c.S.Request [core1] webapp=/solr path=/select params={q=*:*} hits=10 status=0 QTime=5`,
			`unmatched solr`,
		},
		"sqlserver.p": {
			`2026-06-15 10:20:30.12 spid51 Database 'master' started`,
			`unmatched sqlserver`,
		},
		"tdengine.p": {
			`06/15 10:20:30.123456 00001234 TAOS_HTTP info "| 200 | 12.5ms | 10.0.0.1 | POST | /rest/sql "`,
			`06/15 10:20:30.123456 00001234 TAOS_HTTP error failed`,
			`unmatched tdengine`,
		},
		"tomcat.p": {
			`15-Jun-2026 10:20:30.123 INFO [main] org.apache.catalina.startup.Catalina.start Server startup`,
			`127.0.0.1 - - [15/Jun/2026:10:20:30 +0800] "GET /app HTTP/1.1" 500 2048`,
			`unmatched tomcat`,
		},
	}

	fixedTime := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	var cases []oracle.PipelineCase

	for _, name := range scriptFiles {
		srcBytes, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		src := string(srcBytes)

		msgs := sampleLogs[name]
		if len(msgs) == 0 {
			msgs = []string{"generic test log message"}
		}
		for i, msg := range msgs {
			cases = append(cases, oracle.PipelineCase{
				ID:          name + "#" + string(rune('0'+i)),
				Name:        name,
				EntryScript: name,
				Scripts:     map[string]string{name: src},
				Category:    point.Logging,
				Measurement: name,
				Tags:        map[string]string{"host": "test-host"},
				Fields:      map[string]any{"message": msg},
				Time:        fixedTime,
			})
		}
	}

	rep := oracle.RunPipelineCorpus(
		context.Background(),
		oracle.LegacyPipelineBackend{},
		[]oracle.PipelineBackend{oracle.VMPipelineBackend{}, oracle.VMBatchPipelineBackend{}},
		cases,
	)

	for _, mm := range rep.Mismatches {
		t.Errorf("MISMATCH case=%s candidate=%s diffs=%+v", mm.CaseID, mm.Candidate, mm.Diffs)
	}
	assert.Equal(t, 17, len(scriptFiles), "expected all 17 DataKit scripts")
	require.Equal(t, len(cases), rep.Passed, "all %d real DataKit script runs must have 0 mismatches", len(cases))
	require.Equal(t, 0, rep.Failed)
	t.Logf("Verified %d/17 DataKit real scripts across %d test cases (Legacy vs VM vs VM-RunBatch): 0 mismatches", len(scriptFiles), rep.Total)
}

func TestVMShadowOracleConcurrent(t *testing.T) {
	scripts, errs := platypus.NewScripts(map[string]string{
		"shadow.p": `
json(_, http.status, status_code)
cast(status_code, "int")
if status_code >= 500 {
    add_key(level, "error")
} else {
    add_key(level, "info")
}
set_tag(env, "prod")
`,
	}, lang.WithCat(point.Logging), lang.WithBackend(lang.BackendShadowOracle))
	require.Empty(t, errs)
	sc := scripts["shadow.p"]
	defer sc.Cleanup()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				msg := `{"http":{"status":"200"}}`
				if (id+i)%2 == 0 {
					msg = `{"http":{"status":"503"}}`
				}
				plpt := ptinput.NewPlPt(point.Logging, "nginx", nil, map[string]any{"message": msg}, time.Unix(1700000000, 0))
				require.NoError(t, sc.Run(plpt, nil, nil))
			}
		}(g)
	}
	wg.Wait()
	assert.Equal(t, uint64(0), sc.ShadowMismatches())
}

func TestVMWave1SyntaxInPlScript(t *testing.T) {
	script := `
fn classify(code int, fallback str = "unknown") -> str {
    if code >= 500 {
        return "error"
    } elif code >= 400 {
        return "warning"
    } elif code >= 200 {
        return "info"
    }
    return fallback
}

fn sum_down(n int) -> int {
    acc = 0
    while n > 0 {
        acc += n
        n -= 1
    }
    return acc
}

json(_, status, status_code)
json(_, env, raw_env)
cast(status_code, "int")

effective_env = raw_env ?? "default-env"
lvl = classify(status_code)
add_key(level, lvl)
set_tag(env, effective_env)
add_key(tri_sum, sum_down(5))

blocked = ["debug", "trace"]
add_key(not_blocked, lvl not in blocked)

meta = {"a": 10, "b": 20}
m_sum = 0
for k, v in meta {
    m_sum += v
}
add_key(meta_sum, m_sum)

rune_count = 0
for idx, ch in "a中b" {
    rune_count += 1
}
add_key(rune_count)
`

	scripts, errs := platypus.NewScripts(map[string]string{
		"wave1.p": script,
	}, lang.WithCat(point.Logging), lang.WithLanguageABI(parser.LanguageABIWave1))
	require.Empty(t, errs)
	sc := scripts["wave1.p"]
	defer sc.Cleanup()
	require.NotNil(t, sc.VMProgram())
	assert.Equal(t, int(parser.LanguageABIWave1), sc.VMProgram().MinLanguageABI)

	// 1. Single-point Run
	plpt := ptinput.NewPlPt(point.Logging, "app", nil, map[string]any{
		"message": `{"status":"503"}`,
	}, time.Unix(1700000000, 0))
	require.NoError(t, sc.Run(plpt, nil, nil))

	assert.Equal(t, "error", plpt.Fields()["level"])
	assert.Equal(t, "default-env", plpt.Tags()["env"])
	assert.Equal(t, int64(15), plpt.Fields()["tri_sum"])
	assert.Equal(t, true, plpt.Fields()["not_blocked"])
	assert.Equal(t, int64(30), plpt.Fields()["meta_sum"])
	assert.Equal(t, int64(3), plpt.Fields()["rune_count"])

	// 2. RunBatch across multiple points
	pt1 := point.NewPoint("app", point.NewKVs(map[string]any{"message": `{"status":"200","env":"staging"}`}), point.WithTime(time.Unix(1700000000, 0)))
	pt2 := point.NewPoint("app", point.NewKVs(map[string]any{"message": `{"status":"404"}`}), point.WithTime(time.Unix(1700000000, 0)))
	batchRes := sc.RunBatch([]*point.Point{pt1, pt2}, nil, nil)
	require.Equal(t, 2, batchRes.Processed)
	require.Equal(t, 0, batchRes.Errors)
	require.Equal(t, 0, batchRes.Dropped)
	require.Len(t, batchRes.Kept, 2)

	assert.Equal(t, "info", pt1.Get("level"))
	assert.Equal(t, "staging", pt1.GetTag("env"))
	assert.Equal(t, "warning", pt2.Get("level"))
	assert.Equal(t, "default-env", pt2.GetTag("env"))
}

func TestVMAggBucketsParity(t *testing.T) {
	runAgg := func(backend lang.EngineBackend) int {
		var uploaded int
		scripts, errs := platypus.NewScripts(map[string]string{
			"agg.p": `
agg_create("bkt1", on_interval="10s")
set_tag("host", "h1")
add_key("val", 3)
agg_metric("bkt1", "sum_v", "sum", ["host"], "val")
`,
		}, lang.WithCat(point.Logging), lang.WithBackend(backend), lang.WithAggBkt(func(cat point.Category, n string, d any) error {
			uploaded += len(d.([]*point.Point))
			return nil
		}, nil))
		require.Empty(t, errs)
		sc := scripts["agg.p"]

		pt := ptinput.NewPlPt(point.Logging, "log", nil, map[string]any{"message": "x"}, time.Unix(1700000000, 0))
		require.NoError(t, sc.Run(pt, nil, nil))
		sc.Cleanup()
		return uploaded
	}

	assert.Equal(t, runAgg(lang.BackendLegacy), runAgg(lang.BackendVM))
}
