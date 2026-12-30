// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"math"
	"sort"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/ptinput/plcache"
	plengine "github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTier1PromotedRegistryCoverage(t *testing.T) {
	specs := tier1PipelineSpecs()
	reg := DefaultPipelineVMRegistry()
	require.Equal(t, len(FuncsMap), reg.Len())
	require.Equal(t, 76, len(FuncsMap), "expected all 76 Pipeline builtins in FuncsMap")

	promoted := []string{
		"json_all", "kv_split", "load_json", "valid_json", "vaild_json",
		"strfmt", "url_parse", "url_decode", "b64enc", "b64dec",
		"hash", "append", "delete", "parse_date", "parse_int",
		"format_int", "datetime", "timestamp", "adjust_timezone",
		"set_measurement", "pt_name", "pt_kvs_set_map", "pt_kvs_keys",
		"cover", "sql_cover", "slice_string", "sample", "value_type",
		"cache_get", "cache_set",
	}
	for _, name := range promoted {
		spec, ok := specs[name]
		require.True(t, ok, "expected %q in tier1PipelineSpecs()", name)
		assert.True(t, spec.Invoke != nil || spec.RawInvoke != nil, "Tier 1 spec %q missing handler", name)
		regSpec, regOK := reg.Lookup(name)
		require.True(t, regOK, "expected %q in DefaultPipelineVMRegistry", name)
		assert.Equal(t, name, regSpec.Name)
	}

	// 34 original Tier 1 + 2 valid_json/vaild_json + 28 newly promoted = 64 Tier 1 (63 native + use)
	assert.Equal(t, 64, len(specs), "expected 64 Tier 1 specs (63 native + use)")
}

func runParityCaseWithSchemaBind(t *testing.T, script string, tags map[string]string, fields map[string]any) {
	t.Helper()
	fixedTime := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)

	legScripts, legErrs := plengine.ParseScript(map[string]string{"test.p": script}, FuncsMap, FuncsCheckMap)
	vmProgs, vmErrs := vm.CompileBundle(map[string]string{"test.p": script}, vm.CompileOptions{
		Profile:  vm.ProfilePipelineV1,
		Registry: DefaultPipelineVMRegistry(),
	})

	legCompileErr := legErrs["test.p"]
	vmCompileErr := vmErrs["test.p"]
	if (legCompileErr != nil) != (vmCompileErr != nil) {
		t.Fatalf("compile error mismatch:\n  script=%s\n  legacy=%v\n  vm=%v", script, legCompileErr, vmCompileErr)
	}
	if legCompileErr != nil {
		return
	}

	makePt := func() *ptinput.Pt {
		tc := make(map[string]string, len(tags))
		for k, v := range tags {
			tc[k] = v
		}
		fc := make(map[string]any, len(fields))
		for k, v := range fields {
			fc[k] = v
		}
		return ptinput.NewPlPt(point.Logging, "test", tc, fc, fixedTime).(*ptinput.Pt)
	}

	// 1. Legacy AST reference
	ptLeg := makePt()
	errLeg := legScripts["test.p"].Run(ptLeg, nil)
	if errLeg == nil {
		ptLeg.KeyTime2Time()
	}

	// 2. Register VM on *ptinput.Pt directly
	ptVM := makePt()
	errVM := vm.Run(vmProgs["test.p"], vm.ExecOptions{
		Input:         ptVM,
		HostPoint:     ptVM,
		LegacyV1Funcs: DefaultPipelineLegacyV1Dispatch(),
	})
	if errVM == nil {
		ptVM.KeyTime2Time()
	}

	// 3. Register VM on *ptinput.PointView with BindVMProgramSchema
	ptPV := makePt()
	prog := vmProgs["test.p"]
	keys := make([]string, 0, len(prog.Keys)+len(prog.OutputKeys)+2)
	keys = append(keys, prog.Keys...)
	keys = append(keys, prog.OutputKeys...)
	keys = append(keys, "time", "status")
	schema := ptinput.NewFieldSchema(keys...)
	BindVMProgramSchema(prog, schema)

	pv := ptinput.AcquirePointView()
	defer ptinput.ReleasePointView(pv)
	pv.BindPt(ptPV, schema)
	errPV := vm.Run(prog, vm.ExecOptions{
		Input:         pv,
		SlotInput:     pv.SlotInput(),
		HostPoint:     pv,
		LegacyV1Funcs: DefaultPipelineLegacyV1Dispatch(),
	})
	if errPV == nil {
		pv.KeyTime2Time()
	}
	pv.CommitPt()

	assert.Equal(t, errLeg != nil, errVM != nil, "VM runtime err mismatch: legacy=%v vm=%v", errLeg, errVM)
	assert.Equal(t, errLeg != nil, errPV != nil, "PointView runtime err mismatch: legacy=%v pv=%v", errLeg, errPV)

	nameL, timeL, dropL, tagsL, fieldsL := snapshotPt(ptLeg)
	nameV, timeV, dropV, tagsV, fieldsV := snapshotPt(ptVM)
	nameP, timeP, dropP, tagsP, fieldsP := snapshotPt(ptPV)

	assert.Equal(t, nameL, nameV, "VM measurement mismatch")
	assert.Equal(t, timeL, timeV, "VM time mismatch")
	assert.Equal(t, dropL, dropV, "VM drop mismatch")
	assert.Equal(t, tagsL, tagsV, "VM tags mismatch")
	assert.Equal(t, fieldsL, fieldsV, "VM fields mismatch")

	assert.Equal(t, nameL, nameP, "PointView measurement mismatch")
	assert.Equal(t, timeL, timeP, "PointView time mismatch")
	assert.Equal(t, dropL, dropP, "PointView drop mismatch")
	assert.Equal(t, tagsL, tagsP, "PointView tags mismatch")
	assert.Equal(t, fieldsL, fieldsP, "PointView fields mismatch")
}

func TestPromotedTier1DifferentialOracle(t *testing.T) {
	cases := []struct {
		name   string
		script string
		tags   map[string]string
		fields map[string]any
	}{
		{
			name: "json_all_static_dynamic_patterns_array_and_escaped_keys",
			script: `
json_all(_, include_keys=["service", "age", "ok", "esc\"k"], key_patterns=["trace_?d", "p_*"])
json_all(arr_json, include_keys=["[0]", "[1]", "[2]"])
dyn_k = ["extra"]
dyn_p = ["dyn_*"]
json_all(dyn_json, include_keys=dyn_k, key_patterns=dyn_p)
json_all(dyn_json, include_keys=nil, key_patterns=nil)
json_all(dyn_json, include_keys=[])
json_all(bad_json, include_keys=["a"])
json_all(missing_json, include_keys=["a"])
json_all(_)
`,
			fields: map[string]any{
				"message":  `{"service":"api","age":37,"ok":true,"esc\"k":"yes","trace_id":"t1","trace_span":"skip","p_one":1.5,"nested":{"x":1},"null_v":null}`,
				"arr_json": `["first", 2, {"ignored": true}]`,
				"dyn_json": `{"extra":"e","dyn_x":"dx","skip":"no"}`,
				"bad_json": `{"a":`,
			},
		},
		{
			name: "json_all_dynamic_nil_and_type_errors",
			script: `
nk = nil
json_all(_, include_keys=nk)
`,
			fields: map[string]any{"message": `{"a":1}`},
		},
		{
			name:   "json_all_dynamic_non_list_error",
			script: `bad = 123; json_all(_, include_keys=bad)`,
			fields: map[string]any{"message": `{"a":1}`},
		},
		{
			name:   "json_all_dynamic_non_str_elem_error",
			script: `bad = ["ok", 1]; json_all(_, include_keys=bad)`,
			fields: map[string]any{"message": `{"ok":1}`},
		},
		{
			name:   "json_all_compile_error_non_list",
			script: `json_all(_, include_keys="a")`,
		},
		{
			name: "kv_split_literal_regex_anchored_dynamic_trim_prefix",
			script: `
r0 = kv_split(_)
r1 = kv_split(_, include_keys=["a", "b"], trim_value=",", trim_key="x", prefix="kv_")
r2 = kv_split(custom, field_split_pattern="\\+", value_split_pattern="::", include_keys=["k1", "k2"])
r3 = kv_split(reg_in, field_split_pattern="[ ,]+", value_split_pattern="[:=]+", include_keys=["m", "n"])
r4 = kv_split(anc_in, field_split_pattern="(?:^|\\s+)", value_split_pattern="=", include_keys=["p", "q"])
dyn_keys = ["d1", 99, "d2"]
r5 = kv_split(dyn_in, include_keys=dyn_keys)
bad_keys = 123
r6 = kv_split(dyn_in, include_keys=bad_keys)
r7 = kv_split(missing_kv, include_keys=["a"])
add_key(res_flags, [r0, r1, r2, r3, r4, r5, r6, r7])
`,
			fields: map[string]any{
				"message": "xa=1, b=2 c=3",
				"custom":  "k1::v1+k2::v2+k3::v3",
				"reg_in":  "m=10,  n::20  z:=30",
				"anc_in":  "p=1   q=2",
				"dyn_in":  "d1=x d2=y d3=z",
			},
		},
		{
			name:   "kv_split_compile_error_bad_regex",
			script: `kv_split(_, field_split_pattern="[unclosed", include_keys=["a"])`,
		},
		{
			name: "load_json_containers_scalars_unicode_invalid",
			script: `
o = load_json(_)
add_key(u_name, o["user"]["name"])
add_key(u_emoji, o["emoji"])
add_key(u_arr_last, o["nums"][-1])
add_key(u_dup, o["dup"])
add_key(s_num, load_json(" 42.5 "))
add_key(s_true, load_json("true"))
add_key(s_false, load_json("false"))
add_key(s_null, load_json("null"))
add_key(s_str, load_json('"hello\\nworld"'))
add_key(s_empty, load_json("   "))
add_key(s_bad, load_json("{bad"))
add_key(s_arr_empty, len(load_json("[]")))
add_key(s_obj_empty, len(load_json("{}")))
got_assign = load_json(assigned_json = '{"k":9}')
add_key(assigned_seen, assigned_json)
add_key(assigned_k, got_assign["k"])
`,
			fields: map[string]any{
				"message": `{"user":{"name":"alice"},"emoji":"\uD83D\uDE00","nums":[1,2,3],"dup":1,"dup":2}`,
			},
		},
		{
			name:   "load_json_non_string_error",
			script: `x = load_json(123)`,
		},
		{
			name: "load_json_overflowed_scalar_and_nested_numbers_return_nil",
			script: `
v1 = load_json("1e999")
v2 = load_json("-1e999")
v3 = load_json("1.7976931348623159e308")
v4 = load_json("{\"x\": 1e999}")
add_key(t1, value_type(v1))
add_key(t2, value_type(v2))
add_key(t3, value_type(v3))
add_key(t4, value_type(v4))
`,
		},
		{
			name: "append_no_backing_slice_aliasing_after_load_json_and_prior_append",
			script: `
a = load_json("[1, 2]")
b = append(a, 3)
c = append(a, 4)
add_key(out_a, a)
add_key(out_b, b)
add_key(out_c, c)
d = [10, 20]
d = append(d, 30)
e = append(d, 40)
f = append(d, 50)
add_key(out_e, e)
add_key(out_f, f)
`,
		},
		{
			name: "strfmt_verbs_types_escape_and_assign_sideeffect",
			script: `
strfmt(out1, "%s=%d (%.2f) %v %%", "k", 7, 3.14159, true)
strfmt(out2, "%[2]s-%[1]d", 42, "ans")
strfmt(out3, "%#v %q %x", "hi", "a\"b", "AB")
strfmt(out4, "%v", [1, "x"])
strfmt(out5, "%v", missing_key)
strfmt(out6, "val=%d", side_var = 55)
add_key(side_seen, side_var)
strfmt(_, "replaced_%s", "msg")
`,
			fields: map[string]any{"message": "orig"},
		},
		{
			name:   "strfmt_compile_error_non_literal_fmt",
			script: `f = "%s"; strfmt(out, f, "a")`,
		},
		{
			name: "url_parse_full_relative_prefix_named_missing",
			script: `
u1 = url_parse(full)
add_key(s1, u1["scheme"])
add_key(h1, u1["host"])
add_key(p1, u1["port"])
add_key(pa1, u1["path"])
add_key(q1a, u1["params"]["a"])
add_key(q1b, u1["params"]["b"])

u2 = url_parse(full, "up_")
add_key(s2, u2["up_scheme"])
add_key(q2a, u2["up_params"]["a"])

pfx = "dyn_"
u3 = url_parse(key=full, prefix=pfx)
add_key(h3, u3["dyn_host"])

u4 = url_parse(rel)
add_key(pa4, u4["path"])

u5 = url_parse(dotted.url)
add_key(h5, u5["host"])

u6 = url_parse(no_such_url)
add_key(u6_nil, u6 == nil)
`,
			fields: map[string]any{
				"full":       "https://api.example.com:8443/v1/items?a=1&b=x&b=y",
				"rel":        "/var/log/app.log",
				"dotted.url": "http://svc.local/health",
			},
		},
		{
			name:   "url_parse_invalid_url_error",
			script: `u = url_parse(bad_u)`,
			fields: map[string]any{"bad_u": "http://[::1]:namedport"},
		},
		{
			name:   "url_parse_invalid_prefix_var_error",
			script: `p = 123; u = url_parse(full, p)`,
			fields: map[string]any{"full": "https://example.com"},
		},
		{
			name: "url_decode_utf8_coercion_and_missing",
			script: `
url_decode(u1)
url_decode(num_u)
url_decode(missing_u)
url_decode(_)
`,
			fields: map[string]any{
				"u1":      "http%3A%2F%2Fexample.com%2Fs%3Fwd%3D%E6%B5%8B%E8%AF%95+ok",
				"num_u":   int64(42),
				"message": "a%20b%2Fc",
			},
		},
		{
			name:   "url_decode_invalid_escape_error",
			script: `url_decode(bad)`,
			fields: map[string]any{"bad": "hello%ZZworld"},
		},
		{
			name: "b64enc_and_b64dec_utf8_roundtrip_and_non_string_ignored",
			script: `
b64enc(s1)
b64dec(s2)
b64enc(s3)
b64dec(s3)
b64enc(non_str)
b64dec(non_str)
b64enc(missing_k)
b64dec(missing_k)
`,
			fields: map[string]any{
				"s1":      "你好, world",
				"s2":      "5L2g5aW9LCB3b3JsZA==",
				"s3":      "roundtrip-123",
				"non_str": int64(999),
			},
		},
		{
			name:   "b64dec_invalid_input_error",
			script: `b64dec(bad)`,
			fields: map[string]any{"bad": "!!!not-base64!!!"},
		},
		{
			name:   "b64enc_compile_error_literal",
			script: `b64enc("literal")`,
		},
		{
			name: "hash_all_methods_named_args_and_sideeffect",
			script: `
add_key(h_md5, hash("abc", "md5"))
add_key(h_sha1, hash("abc", "sha1"))
add_key(h_sha256, hash("abc", "sha256"))
add_key(h_sha512, hash("abc", "sha512"))
add_key(h_unk, hash("abc", "unknown"))
add_key(h_named, hash(method="sha256", text="abc"))
add_key(seen_method, method)
add_key(seen_text, text)
`,
			fields: map[string]any{"message": "x"},
		},
		{
			name:   "hash_runtime_type_error",
			script: `x = 123; hash(x, "md5")`,
		},
		{
			name: "append_const_list_unassigned_nested_nonlist_and_sideeffect",
			script: `
a = [1, 2]
append(a, 99)
add_key(a_unchanged, a)
b = append(a, 3)
c = append(a, 4)
add_key(b_out, b)
add_key(c_out, c)
nested = append(b, ["x", true])
add_key(nested_out, nested)
res_nonlist = append(not_list, 1)
add_key(nl_is_nil, res_nonlist == nil)
res_missing = append(no_such_var, 1)
add_key(ms_is_nil, res_missing == nil)
d = append(a, side_el = 77)
add_key(side_el_seen, side_el)
add_key(d_out, d)
`,
			fields: map[string]any{"not_list": "str"},
		},
		{
			name: "delete_map_nested_index_negative_dynamic_oob_and_named",
			script: `
m = load_json(_)
delete(m["b"][-1], "c")
delete(m, "a")
delete(key="e", src=m)
k = "nested"
idx = 0
delete(m[k][idx], "drop_me")
delete(m["b"][-99], "c")
delete(m["missing"], "x")
delete(no_such_map, "x")
delete(m["b"][0 + 1], "keep_check")
add_key(out, m)
`,
			fields: map[string]any{
				"message": `{"a":"b","b":[0,{"c":"d","keep_check":1,"stay":2}],"e":1,"nested":[{"drop_me":1,"ok":2}]}`,
			},
		},
		{
			name: "parse_date_positional_named_months_short_year_nonstring",
			script: `
parse_date(t1, "2026", "Jun", "15", "10", "20", "30", "123", "456", "789", "+8")
parse_date(key=t2, yy="09", MM="Sep", dd="6", hh="16", mm="40", ss="03", zone="CST")
parse_date(key=t3, yy="2025", MM="january", dd="02", hh="03", mm="04", ss="05", ms=999, zone="UTC")
parse_date(t4, "2026", "05", "10", "08", "09", "00")
`,
			fields: map[string]any{"message": "x"},
		},
		{
			name:   "parse_date_invalid_hour_error",
			script: `parse_date(t1, "2026", "06", "15", "25", "00", "00")`,
		},
		{
			name:   "parse_date_invalid_tz_error",
			script: `parse_date(t1, "2026", "06", "15", "10", "00", "00", zone="Invalid/Zone")`,
		},
		{
			name: "parse_int_and_format_int_all_bases_and_invalid",
			script: `
add_key(p16, parse_int("6a60b39fd95aaf71", 16))
add_key(p0, parse_int("0xff", 0))
add_key(pnamed, parse_int(base=2, val="10101"))
add_key(pbad_base, parse_int("10", 99))
add_key(pbad_type, parse_int(123, 10))
add_key(pbad_nil, parse_int(nil, 10))
add_key(f16, format_int(255, 16))
add_key(f2, format_int(35, 2))
add_key(f36, format_int(35, 36))
add_key(fnamed, format_int(base=16, val=17))
add_key(fbad_neg, format_int(35, -1))
add_key(fbad_0, format_int(35, 0))
add_key(fbad_1, format_int(35, 1))
add_key(fbad_37, format_int(35, 37))
add_key(fbad_type, format_int("35", 10))
add_key(fbad_nil, format_int(nil, 10))
add_key(fbad_vt, value_type(format_int(35, 0)))
`,
			fields: map[string]any{"message": "x"},
		},
		{
			name: "datetime_all_precisions_inner_custom_tz_and_missing_key_bad_tz",
			script: `
datetime(t_s, "s", "RFC3339", "UTC")
datetime(t_ms, "ms", "RFC3339Nano", tz="UTC")
datetime(t_us, "us", fmt="%Y-%m-%d %H:%M:%S", tz="Asia/Tokyo")
datetime(t_ns, "ns", "ANSIC", "UTC")
datetime(t_str, "s", "%Y/%m/%d", "UTC")
datetime(t_flt, "s", "Kitchen", "UTC")
datetime(missing_ts, "s", "RFC3339", "Invalid/Zone")
`,
			fields: map[string]any{
				"t_s":   int64(1610960605),
				"t_ms":  int64(1610960605001),
				"t_us":  int64(1610960605000000),
				"t_ns":  int64(1610960605000000000),
				"t_str": "1610960605",
				"t_flt": float64(1610960605),
			},
		},
		{
			name:   "datetime_present_key_invalid_tz_error",
			script: `datetime(t_s, "s", "RFC3339", "Invalid/Zone")`,
			fields: map[string]any{"t_s": int64(1610960605)},
		},
		{
			name: "set_measurement_and_pt_name_all_variants",
			script: `
add_key(n0, pt_name())
set_measurement("lit_meas")
add_key(n1, pt_name())
set_measurement(src_meas, true)
add_key(n2, pt_name())
set_measurement(num_meas, true)
add_key(n3, pt_name())
set_measurement(dot.meas, true)
add_key(n4, pt_name())
add_key(n5, pt_name("via_pt_name"))
add_key(n6, pt_name(123))
add_key(n7, pt_name(pt_side = "from_assign"))
add_key(pt_side_seen, pt_side)
`,
			fields: map[string]any{
				"src_meas": "from_field",
				"num_meas": int64(77),
				"dot.meas": "dotted_val",
			},
		},
		{
			name: "pt_kvs_set_map_and_pt_kvs_keys_full_parity",
			script: `
m = {"a": 1, "b": "two", "p_1": true, "p_2": [1, 2], "_": "lit_under", "drop": "x"}
c1 = pt_kvs_set_map(m, include_keys=["a", "a", "_"], key_patterns=["p_*"])
c2 = pt_kvs_set_map(m, include_keys=["b"], as_tag=true)
c3 = pt_kvs_set_map(m, include_keys=["p_2"], raw=true)
c4 = pt_kvs_set_map(m)
c5 = pt_kvs_set_map(m, include_keys=[])
dyn_inc = ["drop"]
dyn_pat = ["p_?"]
c6 = pt_kvs_set_map(m, include_keys=dyn_inc, key_patterns=dyn_pat)
add_key(counts, [c1, c2, c3, c4, c5, c6])
add_key(seen_as_tag, as_tag)
add_key(seen_raw, raw)
all_ks = pt_kvs_keys()
tag_ks = pt_kvs_keys(tags=true, fields=false)
fld_ks = pt_kvs_keys(false, true)
none_ks = pt_kvs_keys(false, false)
add_key(seen_tags_var, tags)
add_key(seen_fields_var, fields)
add_key(k_lens, [len(all_ks), len(tag_ks), len(fld_ks), len(none_ks)])
add_key(has_b_tag, "b" in tag_ks)
add_key(has_a_fld, "a" in fld_ks)
`,
			tags:   map[string]string{"env": "prod"},
			fields: map[string]any{"message": "orig"},
		},
		{
			name:   "pt_kvs_set_map_compile_error_bad_elem",
			script: `pt_kvs_set_map({"a": 1}, include_keys=[1])`,
		},
		{
			name: "cover_ascii_han_negative_float_invalid_and_nonstring",
			script: `
cover(p1, [4, 7])
cover(p2, [-4, -1])
cover(p3, [2, 5])
cover(p4, [0, 3])
cover(p5, [3, 2])
cover(p6, [1.0, 2.0])
cover(non_str, [1, 2])
cover(missing_k, [1, 2])
`,
			fields: map[string]any{
				"p1":      "13812345678",
				"p2":      "13812345678",
				"p3":      "a刘é波z",
				"p4":      "abcdef",
				"p5":      "abcdef",
				"p6":      "hello",
				"non_str": int64(12345),
			},
		},
		{
			name: "sql_cover_queries_escape_and_missing",
			script: `
sql_cover(q1)
sql_cover(q2)
sql_cover(missing_sql)
`,
			fields: map[string]any{
				"q1": "SELECT * FROM users WHERE id = 42 AND name = 'alice'",
				"q2": `SELECT * FROM foo WHERE name = 'backslash\' AND id = '1234'`,
			},
		},
		{
			name: "slice_string_ascii_utf8_bounds_and_named_sideeffect",
			script: `
add_key(s1, slice_string("█汉字15384073392", 0, 5))
add_key(s2, slice_string("abcdefghij", 2, 6))
add_key(s3, slice_string("abc", -1, 2))
add_key(s4, slice_string("abc", 2, 1))
add_key(s5, slice_string("abc", 2, 2))
add_key(s6, slice_string("abc", 0, 100))
add_key(s7, slice_string("abc", 10, 20))
add_key(s8, slice_string(end=4, name="hello", start=1))
add_key(seen_name, name)
add_key(seen_start, start)
add_key(seen_end, end)
`,
			fields: map[string]any{"message": "x"},
		},
		{
			name:   "slice_string_runtime_type_error",
			script: `x = 123; slice_string(x, 0, 1)`,
		},
		{
			name: "sample_boundaries_and_arith",
			script: `
add_key(s0, sample(0))
add_key(s1, sample(1))
add_key(s_gt, sample(2))
add_key(s_lt, sample(-0.5))
add_key(s_a0, sample(1 - 1))
add_key(s_a1, sample(0.5 + 0.5))
`,
			fields: map[string]any{"message": "x"},
		},
		{
			name:   "sample_non_numeric_arith_error",
			script: `sample("a" + "b")`,
		},
		{
			name: "value_type_all_types_named_nil_missing_attr",
			script: `
add_key(vt_b, value_type(true))
add_key(vt_i, value_type(123))
add_key(vt_f, value_type(1.5))
add_key(vt_s, value_type("hi"))
add_key(vt_l, value_type([1, 2]))
add_key(vt_m, value_type({"a": 1}))
add_key(vt_n, value_type(nil))
add_key(vt_miss, value_type(no_such_var))
add_key(vt_attr, value_type(a.b))
add_key(vt_named, value_type(val=42))
`,
			fields: map[string]any{"message": "x"},
		},
		{
			name: "adjust_timezone_missing_and_non_int_error",
			script: `
adjust_timezone(missing_ts)
adjust_timezone(bad_ts)
`,
			fields: map[string]any{"bad_ts": "not-an-int"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runParityCaseWithSchemaBind(t, tc.script, tc.tags, tc.fields)
		})
	}
}

func TestPromotedTier1TimestampAndAdjustTimezoneParity(t *testing.T) {
	script := `
ts_ns = timestamp()
ts_us = timestamp("us")
ts_ms = timestamp("ms")
ts_s = timestamp("s")
ts_named = timestamp(precision="ms")
ts_other = timestamp(123)
add_key(ts_ns)
add_key(ts_us)
add_key(ts_ms)
add_key(ts_s)
add_key(ts_named)
add_key(ts_other)
add_key(adj, ts_ns - 3600000000000)
adjust_timezone(adj)
`
	prog, err := vm.CompileSource("ts.p", script, vm.CompileOptions{
		Profile:  vm.ProfilePipelineV1,
		Registry: DefaultPipelineVMRegistry(),
	})
	require.NoError(t, err)
	schema := ptinput.NewFieldSchema(prog.AllKeys()...)
	BindVMProgramSchema(prog, schema)

	pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": "x"}, time.Now()).(*ptinput.Pt)
	pv := ptinput.AcquirePointView()
	defer ptinput.ReleasePointView(pv)
	pv.BindPt(pt, schema)
	require.NoError(t, vm.Run(prog, vm.ExecOptions{
		Input:         pv,
		SlotInput:     pv.SlotInput(),
		HostPoint:     pv,
		LegacyV1Funcs: DefaultPipelineLegacyV1Dispatch(),
	}))
	pv.CommitPt()

	now := time.Now().UnixNano()
	nsVal, _, err := pt.Get("ts_ns")
	require.NoError(t, err)
	assert.Less(t, math.Abs(float64(now-nsVal.(int64))), float64(2*time.Second))

	usVal, _, err := pt.Get("ts_us")
	require.NoError(t, err)
	assert.Less(t, math.Abs(float64(now-usVal.(int64)*1000)), float64(2*time.Second))

	msVal, _, err := pt.Get("ts_ms")
	require.NoError(t, err)
	assert.Less(t, math.Abs(float64(now-msVal.(int64)*1e6)), float64(2*time.Second))

	sVal, _, err := pt.Get("ts_s")
	require.NoError(t, err)
	assert.Less(t, math.Abs(float64(now-sVal.(int64)*1e9)), float64(2*time.Second))

	adjVal, _, err := pt.Get("adj")
	require.NoError(t, err)
	assert.Less(t, math.Abs(float64(now-adjVal.(int64))), float64(2*time.Second))
}

func TestNestedNewlyPromotedTier1InsideTier2(t *testing.T) {
	script := `
cache_set("h", hash("abc", "sha256"), 60)
cache_set("s", slice_string("hello world", 0, 5), 60)
cache_set("f", format_int(parse_int("ff", 16), 16), 60)
cache_set("vt", value_type(load_json('{"k":1}')), 60)
add_key(got_h, cache_get("h"))
add_key(got_s, cache_get("s"))
add_key(got_f, cache_get("f"))
add_key(got_vt, cache_get("vt"))
create_point("sub", {"t": slice_string("abcdef", 1, 4)}, {"n": parse_int("10", 16), "pn": pt_name()})
`
	legScripts, legErrs := plengine.ParseScript(map[string]string{"t.p": script}, FuncsMap, FuncsCheckMap)
	require.Empty(t, legErrs)
	vmProg, err := vm.CompileSource("t.p", script, vm.CompileOptions{
		Profile:  vm.ProfilePipelineV1,
		Registry: DefaultPipelineVMRegistry(),
	})
	require.NoError(t, err)

	c1, err := plcache.NewCache(time.Second, 60)
	require.NoError(t, err)
	defer c1.Stop()
	c2, err := plcache.NewCache(time.Second, 60)
	require.NoError(t, err)
	defer c2.Stop()

	fixedTime := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)
	ptLeg := ptinput.NewPlPt(point.Logging, "orig", nil, map[string]any{"message": "m"}, fixedTime).(*ptinput.Pt)
	ptLeg.SetCache(c1)
	require.Nil(t, legScripts["t.p"].Run(ptLeg, nil))

	ptVM := ptinput.NewPlPt(point.Logging, "orig", nil, map[string]any{"message": "m"}, fixedTime).(*ptinput.Pt)
	ptVM.SetCache(c2)
	require.NoError(t, vm.Run(vmProg, vm.ExecOptions{
		Input:         ptVM,
		HostPoint:     ptVM,
		LegacyV1Funcs: DefaultPipelineLegacyV1Dispatch(),
	}))

	assert.Equal(t, ptLeg.Fields(), ptVM.Fields())
	require.Len(t, ptLeg.GetSubPoint(), 1)
	require.Len(t, ptVM.GetSubPoint(), 1)
	assert.Equal(t, ptLeg.GetSubPoint()[0].Tags(), ptVM.GetSubPoint()[0].Tags())
	assert.Equal(t, ptLeg.GetSubPoint()[0].Fields(), ptVM.GetSubPoint()[0].Fields())
}

func TestSliceStringInvalidUTF8Parity(t *testing.T) {
	// Invalid UTF-8 bytes must fall back to []rune replacement semantics identically in Legacy & VM.
	raw := "a\xff\xfeb"
	runParityCaseWithSchemaBind(t, `add_key(out, slice_string(raw, 0, 4)); add_key(out2, slice_string(raw, 1, 3))`,
		nil, map[string]any{"raw": raw})
}

func TestPtKvsKeysOrderAndPointViewCommitParity(t *testing.T) {
	script := `
add_key(new_f, 123)
set_tag(new_t, "tv")
ks = pt_kvs_keys()
add_key(ks_count, len(ks))
`
	fixedTime := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)
	legScripts, legErrs := plengine.ParseScript(map[string]string{"k.p": script}, FuncsMap, FuncsCheckMap)
	require.Empty(t, legErrs)
	prog, err := vm.CompileSource("k.p", script, vm.CompileOptions{
		Profile:  vm.ProfilePipelineV1,
		Registry: DefaultPipelineVMRegistry(),
	})
	require.NoError(t, err)
	schema := ptinput.NewFieldSchema(prog.AllKeys()...)
	BindVMProgramSchema(prog, schema)

	ptLeg := ptinput.NewPlPt(point.Logging, "svc", map[string]string{"t0": "v0"}, map[string]any{"message": "m"}, fixedTime).(*ptinput.Pt)
	require.Nil(t, legScripts["k.p"].Run(ptLeg, nil))

	ptPV := ptinput.NewPlPt(point.Logging, "svc", map[string]string{"t0": "v0"}, map[string]any{"message": "m"}, fixedTime).(*ptinput.Pt)
	pv := ptinput.AcquirePointView()
	defer ptinput.ReleasePointView(pv)
	pv.BindPt(ptPV, schema)
	require.NoError(t, vm.Run(prog, vm.ExecOptions{
		Input:         pv,
		SlotInput:     pv.SlotInput(),
		HostPoint:     pv,
		LegacyV1Funcs: DefaultPipelineLegacyV1Dispatch(),
	}))
	pv.CommitPt()

	assert.Equal(t, ptLeg.Fields()["ks_count"], ptPV.Fields()["ks_count"])
	kLeg := ptKvsKeyList(ptLeg, true, true)
	kPV := ptKvsKeyList(ptPV, true, true)
	sLeg := make([]string, len(kLeg))
	for i, v := range kLeg {
		sLeg[i] = v.(string)
	}
	sPV := make([]string, len(kPV))
	for i, v := range kPV {
		sPV[i] = v.(string)
	}
	sort.Strings(sLeg)
	sort.Strings(sPV)
	assert.Equal(t, sLeg, sPV)
}

func TestPipelineVMNoLocalMutationRegistryAuditAndParity(t *testing.T) {
	// Exact allowlist of Pipeline v1 Tier-1 Invoke builtins verified to NEVER call v.SetLocal.
	// Builtins that support named-arg SetLocal (add_key, len, strlen, valid_json, vaild_json,
	// pt_kvs_get/set/del/set_map/keys, load_json, strfmt, hash, append, pt_name, slice_string)
	// and all RawInvoke / Tier-2 legacy builtins MUST keep NoLocalMutation == false.
	wantTrue := map[string]bool{
		"set_tag":    true,
		"match":      true,
		"cidr":       true,
		"gjson":      true,
		"geoip":      true,
		"user_agent": true,
		"json_all":   true,
		"kv_split":   true,
		"url_parse":  true,
		"parse_date": true,
		"parse_int":  true,
		"format_int": true,
		"timestamp":  true,
		"sample":     true,
		"value_type": true,
	}

	reg := DefaultPipelineVMRegistry()
	for name := range FuncsMap {
		spec, ok := reg.Lookup(name)
		require.True(t, ok, name)
		if wantTrue[name] {
			assert.True(t, spec.NoLocalMutation, "Pipeline v1 builtin %q should have NoLocalMutation=true", name)
			assert.NotNil(t, spec.Invoke, name)
			assert.Nil(t, spec.RawInvoke, name)
		} else {
			assert.False(t, spec.NoLocalMutation, "Pipeline v1 builtin %q must keep NoLocalMutation=false", name)
		}
	}

	// Verify loop with NoLocalMutation:true builtins (cidr, match, parse_int, format_int)
	// AND SetLocal-capable builtins (len, add_key with named arg) both match Legacy 100%.
	script := `
a = 7
b = 11
sum = 0
for i = 0; i < 6; i += 1 {
    if cidr("10.1.2.3", "10.0.0.0/8") && match("^err", "error_42") {
        n = parse_int("10", 16)
        inv = a * b + 1
        sum = sum + inv + n + i
    }
}
s = "hello"
ln = len(x = s)
add_key(sum, sum)
add_key(ln, ln)
add_key(x_val, x)
add_key(hex_sum, format_int(sum, 16))
`
	runParityCaseWithSchemaBind(t, script, nil, map[string]any{"message": "init"})
}
