// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	plengine "github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

func BenchmarkPromotedBuiltinsLegacyVsVM(b *testing.B) {
	fixedTime := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)

	cases := []struct {
		name   string
		script string
		fields map[string]any
		tags   map[string]string
	}{
		{
			name:   "kv_split",
			script: `kv_split(_, include_keys=["host", "region", "service", "status", "method", "env"])`,
			fields: map[string]any{
				"message": "host=web-01 region=us-west service=api status=200 latency=12.5ms method=GET path=/v1/write env=prod",
			},
		},
		{
			name:   "json_all",
			script: `json_all(_, include_keys=["service", "status", "region", "code"], key_patterns=["trace_*"])`,
			fields: map[string]any{
				"message": `{"service":"api","status":"ok","region":"hz","code":200,"trace_id":"abc123","trace_span":"def456","ignored":"val","nested":{"a":1}}`,
			},
		},
		{
			name:   "load_json",
			script: `d = load_json(_); add_key(v, d["user"]["id"])`,
			fields: map[string]any{
				"message": `{"user":{"id":42,"name":"alice"},"ok":true}`,
			},
		},
		{
			name:   "strfmt",
			script: `strfmt(out, "%s:%d:%s", svc, code, msg)`,
			fields: map[string]any{
				"svc":  "api-gw",
				"code": int64(200),
				"msg":  "ok",
			},
		},
		{
			name:   "url_parse",
			script: `u = url_parse(raw_url); add_key(host, u["host"]); add_key(path, u["path"])`,
			fields: map[string]any{
				"raw_url": "https://api.example.com:8443/v1/items?env=prod&limit=100",
			},
		},
		{
			name:   "url_decode",
			script: `url_decode(raw_url)`,
			fields: map[string]any{
				"raw_url": "https%3A%2F%2Fexample.com%2Fpath%3Fq%3Dhello%20world",
			},
		},
		{
			name:   "b64enc_b64dec",
			script: `b64enc(plain); b64dec(plain)`,
			fields: map[string]any{
				"plain": "hello-pipeline-tier1-benchmark-payload",
			},
		},
		{
			name:   "hash_sha256",
			script: `add_key(h, hash(msg, "sha256"))`,
			fields: map[string]any{
				"msg": "hello-pipeline-tier1-benchmark-payload",
			},
		},
		{
			name:   "append_delete",
			script: `arr = [1, 2, 3]; arr = append(arr, 4); m = {"a": 1, "b": 2}; delete(m, "a"); add_key(n, len(arr))`,
			fields: map[string]any{"message": "x"},
		},
		{
			name:   "parse_date",
			script: `parse_date(ts, yy="2026", MM="06", dd="15", hh="10", mm="30", ss="45", ms="123", zone="+8")`,
			fields: map[string]any{"message": "x"},
		},
		{
			name:   "datetime",
			script: `datetime(ts, "ms", "%Y-%m-%d %H:%M:%S", "UTC")`,
			fields: map[string]any{"ts": int64(1781519400123)},
		},
		{
			name:   "parse_int_format_int",
			script: `n = parse_int(hex_id, 16); add_key(out, format_int(n, 16))`,
			fields: map[string]any{"hex_id": "6a60b39fd95aaf71"},
		},
		{
			name:   "timestamp_adjust_tz",
			script: `t = timestamp("ns"); add_key(ts, t); adjust_timezone(ts)`,
			fields: map[string]any{"message": "x"},
		},
		{
			name:   "set_measurement_pt_name",
			script: `set_measurement(meas, false); add_key(cur, pt_name())`,
			fields: map[string]any{"meas": "custom_svc"},
		},
		{
			name:   "pt_kvs_set_map_keys",
			script: `n = pt_kvs_set_map({"k1": "v1", "k2": 2, "p_a": true, "drop": 0}, include_keys=["k1", "k2"], key_patterns=["p_*"]); ks = pt_kvs_keys(); add_key(cnt, n + len(ks))`,
			fields: map[string]any{"message": "x"},
			tags:   map[string]string{"env": "prod"},
		},
		{
			name:   "cover_slice_string",
			script: `cover(phone, [4, 7]); add_key(sub, slice_string(phone, 0, 7))`,
			fields: map[string]any{"phone": "13812345678"},
		},
		{
			name:   "sql_cover",
			script: `sql_cover(sql_q)`,
			fields: map[string]any{"sql_q": "SELECT id, name FROM users WHERE id = 12345 AND org = 'acme'"},
		},
		{
			name:   "sample_value_type",
			script: `ok = sample(1); vt = value_type(ok); add_key(out, vt)`,
			fields: map[string]any{"message": "x"},
		},
	}

	for _, tc := range cases {
		legScripts, legErrs := plengine.ParseScript(map[string]string{"bench.p": tc.script}, FuncsMap, FuncsCheckMap)
		if legErrs["bench.p"] != nil {
			b.Fatalf("%s legacy compile: %v", tc.name, legErrs["bench.p"])
		}
		legScript := legScripts["bench.p"]

		vmProg, err := vm.CompileSource("bench.p", tc.script, vm.CompileOptions{
			Profile:  vm.ProfilePipelineV1,
			Registry: DefaultPipelineVMRegistry(),
		})
		if err != nil {
			b.Fatalf("%s vm compile: %v", tc.name, err)
		}

		keys := make([]string, 0, len(vmProg.Keys)+len(vmProg.OutputKeys)+2)
		keys = append(keys, vmProg.Keys...)
		keys = append(keys, vmProg.OutputKeys...)
		keys = append(keys, "time", "status")
		schema := ptinput.NewFieldSchema(keys...)
		BindVMProgramSchema(vmProg, schema)

		dispatch := DefaultPipelineLegacyV1Dispatch()

		makeRawPt := func() *point.Point {
			var kvs point.KVs
			for k, v := range tc.tags {
				kvs = kvs.AddTag(k, v)
			}
			for k, v := range tc.fields {
				kvs = kvs.Set(k, v)
			}
			return point.NewPoint("bench", kvs, point.WithTime(fixedTime))
		}

		b.Run(tc.name+"/Legacy", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				pt := ptinput.PtWrap(point.Logging, makeRawPt())
				if err := legScript.Run(pt, nil); err != nil {
					b.Fatal(err)
				}
			}
		})

		b.Run(tc.name+"/VM_PointView", func(b *testing.B) {
			pv := ptinput.AcquirePointView()
			defer ptinput.ReleasePointView(pv)
			v := vm.Acquire()
			defer vm.Release(v)

			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				rawPt := makeRawPt()
				pv.Bind(rawPt, point.Logging, schema)
				if err := v.Execute(vmProg, vm.ExecOptions{
					Input:         pv,
					SlotInput:     pv.SlotInput(),
					HostPoint:     pv,
					LegacyV1Funcs: dispatch,
				}); err != nil {
					b.Fatal(err)
				}
				pv.Commit()
			}
		})
	}
}
