// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"sort"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/platypus/pkg/ast"
	plengine "github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockGeoIPDB struct{}

func (mockGeoIPDB) Init(string, map[string]string) {}
func (mockGeoIPDB) SearchIsp(string) string        { return "MockISP" }
func (m mockGeoIPDB) GeoWithChecker(ip string, _ ipdb.CheckData) (*ipdb.IPdbRecord, error) {
	return m.Geo(ip)
}
func (mockGeoIPDB) Geo(ip string) (*ipdb.IPdbRecord, error) {
	if ip == "1.2.3.4" {
		return &ipdb.IPdbRecord{
			City:    "Hangzhou",
			Region:  "Zhejiang",
			Country: "CN",
			Isp:     "Alibaba",
		}, nil
	}
	return &ipdb.IPdbRecord{
		City:    "Unknown",
		Region:  "Unknown",
		Country: "XX",
		Isp:     "Unknown",
	}, nil
}

func TestDefaultPipelineVMRegistryCoverage(t *testing.T) {
	reg := DefaultPipelineVMRegistry()
	require.NotNil(t, reg)
	assert.Equal(t, len(FuncsMap), reg.Len(), "VM registry must register every builtin in FuncsMap")

	for name := range FuncsMap {
		spec, ok := reg.Lookup(name)
		require.True(t, ok, "missing builtin %q in DefaultPipelineVMRegistry", name)
		assert.Equal(t, name, spec.Name)
		assert.True(t, spec.Invoke != nil || spec.RawInvoke != nil, "builtin %q has nil handlers", name)
	}

	// Default singleton returns same instance on repeated calls.
	assert.Same(t, reg, BuildPipelineVMRegistry(FuncsMap, FuncsCheckMap))
}

func TestBuildPipelineVMRegistryCustomOverride(t *testing.T) {
	customCalled := false
	customCall := map[string]runtime.FuncCall{
		"add_key": FuncsMap["add_key"], // unmodified standard -> Tier 1
		"my_custom": func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			customCalled = true
			ctx.Regs.ReturnAppend("custom_ok", ast.String)
			return nil
		},
	}
	customCheck := map[string]runtime.FuncCheck{
		"add_key": FuncsCheckMap["add_key"],
		"my_custom": func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			return nil
		},
	}

	reg := BuildPipelineVMRegistry(customCall, customCheck)
	require.Equal(t, 2, reg.Len())

	addSpec, ok := reg.Lookup("add_key")
	require.True(t, ok)
	assert.NotNil(t, addSpec.Invoke, "unmodified standard builtin should keep Tier 1 Invoke")

	custSpec, ok := reg.Lookup("my_custom")
	require.True(t, ok)
	assert.NotNil(t, custSpec.RawInvoke, "custom builtin should be wrapped as Tier 2 RawInvoke")

	prog, err := vm.CompileSource("custom.p", `add_key(out, my_custom())`, vm.CompileOptions{
		Profile:  vm.ProfilePipelineV1,
		Registry: reg,
	})
	require.NoError(t, err)

	pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": "m"}, time.Unix(1700000000, 0))
	require.NoError(t, vm.Run(prog, vm.ExecOptions{
		Input:         pt,
		HostPoint:     pt,
		LegacyV1Funcs: BuildPipelineLegacyV1Dispatch(reg, customCall),
	}))
	assert.True(t, customCalled)
	v, _, err := pt.Get("out")
	require.NoError(t, err)
	assert.Equal(t, "custom_ok", v)
}

func snapshotPt(pt ptinput.PlInputPt) (string, int64, bool, map[string]string, map[string]any) {
	return pt.GetPtName(), pt.PtTime().UnixNano(), pt.Dropped(), pt.Tags(), pt.Fields()
}

func runParityCase(t *testing.T, script string, tags map[string]string, fields map[string]any, withGeoIP bool) {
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
		t.Fatalf("compile error mismatch: legacy=%v vm=%v", legCompileErr, vmCompileErr)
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
		p := ptinput.NewPlPt(point.Logging, "test", tc, fc, fixedTime).(*ptinput.Pt)
		if withGeoIP {
			p.SetIPDB(mockGeoIPDB{})
		}
		return p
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

	// 3. Register VM on *ptinput.PointView (with SlotInput)
	ptPV := makePt()
	prog := vmProgs["test.p"]
	keys := make([]string, 0, len(prog.Keys)+len(prog.OutputKeys)+2)
	keys = append(keys, prog.Keys...)
	keys = append(keys, prog.OutputKeys...)
	keys = append(keys, "time", "status")
	schema := ptinput.NewFieldSchema(keys...)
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

func TestTier1AndTier2BuiltinParity(t *testing.T) {
	cases := []struct {
		name      string
		script    string
		tags      map[string]string
		fields    map[string]any
		withGeoIP bool
	}{
		{
			name: "add_key_1arg_2arg_missing_nil_map_list",
			script: `
local_str = "hello"
local_nil = nil
add_key(local_str)
add_key(local_nil)
add_key(nonexistent_key)
add_key(k_int, 42)
add_key(k_float, 3.14)
add_key(k_bool, true)
add_key(k_list, [1, "two", true])
add_key(k_map, {"b": 2, "a": 1})
add_key(k_assign, x = 99)
add_key(x_seen, x)
`,
			fields: map[string]any{"message": "orig"},
		},
		{
			name: "drop_key_and_drop_origin_data_and_get_key",
			script: `
m = get_key(_)
add_key(msg_copy, m)
add_key(missing_copy, get_key(nope))
drop_key(temp_field)
drop_origin_data()
`,
			fields: map[string]any{"message": "secret", "temp_field": "bye", "keep": "ok"},
		},
		{
			name: "set_tag_1arg_2arg_missing_and_non_string",
			script: `
code = 503
set_tag(code)
set_tag(missing_tag)
set_tag(env, "prod")
set_tag(from_field, host_field)
set_tag(existing_tag, "updated")
add_key(existing_tag, "still_a_tag")
`,
			tags:   map[string]string{"existing_tag": "old"},
			fields: map[string]any{"message": "m", "host_field": "web-01"},
		},
		{
			name: "rename_field_and_tag_overwrite",
			script: `
rename(new_field, old_field)
rename(target_was_tag, src_field)
rename(target_was_field, src_tag)
rename(same_key, same_key)
rename(dest_missing, no_such_src)
`,
			tags:   map[string]string{"target_was_tag": "t1", "src_tag": "t2"},
			fields: map[string]any{"old_field": int64(7), "src_field": "f1", "target_was_field": "f2", "same_key": "s"},
		},
		{
			name: "cast_all_types_and_missing",
			script: `
cast(s_int, "int")
cast(s_float_int, "int")
cast(s_float, "float")
cast(s_bool, "bool")
cast(i_str, "str")
cast(f_string, "string")
cast(b_int, "int")
cast(missing_cast, "int")
`,
			fields: map[string]any{
				"s_int":       " 42 ",
				"s_float_int": "12.9",
				"s_float":     "3.25",
				"s_bool":      "true",
				"i_str":       int64(99),
				"f_string":    1.5,
				"b_int":       true,
			},
		},
		{
			name: "lowercase_uppercase_trim_len_strlen_valid_json",
			script: `
lowercase(a)
uppercase(b)
trim(c)
trim(d, "_-")
add_key(la, len(a))
add_key(ll, len([1, 2, 3]))
add_key(lm, len({"k": "v"}))
add_key(li, len(123))
add_key(sl_bytes, len("你好"))
add_key(sl_runes, strlen("你好"))
add_key(vj1, valid_json('{"ok":true}'))
add_key(vj2, vaild_json("not json"))
add_key(vj3, valid_json(123))
`,
			fields: map[string]any{
				"a": "HeLLo",
				"b": "woRLd",
				"c": "  spaced \t ",
				"d": "__--clean--__",
			},
		},
		{
			name: "replace_match_cidr_with_attr_and_call",
			script: `
replace(msg, "[0-9]+", "NUM")
replace(unchanged, "zzz", "ZZZ")
add_key(m1, match("^hello NUM$", msg))
add_key(m2, match("foo", attr.key))
add_key(m3, match("^world$", pt_kvs_get("nested")))
add_key(m4, match("^$", num_val))
add_key(c1, cidr(ip, "192.168.1.0/24"))
add_key(c2, cidr(ip, dyn_cidr))
add_key(c3, cidr(net.ip, "10.0.0.0/8"))
add_key(c4, cidr(ip, "bad-cidr"))
add_key(c5, cidr(num_val, "10.0.0.0/8"))
`,
			fields: map[string]any{
				"msg":       "hello 12345",
				"unchanged": "abc",
				"attr.key":  "foobar",
				"nested":    "world",
				"num_val":   int64(123),
				"ip":        "192.168.1.42",
				"dyn_cidr":  "192.168.0.0/16",
				"net.ip":    "10.1.2.3",
			},
		},
		{
			name: "grok_add_pattern_scoping_and_typed_vars",
			script: `
add_pattern("my_code", "[0-9]+")
if true {
    add_pattern("my_code", "ERR_[0-9]+")
    ok_inner = grok(inner_msg, "%{my_code:inner_code}")
    add_key(ok_inner)
}
ok_outer = grok(_, "%{my_code:code:int} %{NUMBER:latency:float} %{WORD:ok:bool} %{GREEDYDATA:rest}")
add_key(ok_outer)
ok_nomatch = grok(_, "^NEVER_MATCHES %{INT:x}$")
add_key(ok_nomatch)
`,
			fields: map[string]any{
				"inner_msg": "ERR_500",
				"message":   "200 12.5 true hello world ",
			},
		},
		{
			name: "json_paths_named_args_delete_after_extract_backtick",
			script: `
json(_, user.name, uname)
json(_, items[1].price, second_price)
json(_, ` + "`$meta`" + `.ver, meta_ver)
json(_, raw_space, kept_space, trim_space=false)
json(_, extra, extracted_extra, delete_after_extract=true)
json(_, nested_obj, nested_str)
json(_, null_field, should_not_exist)
`,
			fields: map[string]any{
				"message": `{"user":{"name":"  alice  "},"items":[{"price":10},{"price":25.5}],"$meta":{"ver":"v2"},"raw_space":"  keep  ","extra":"gone","nested_obj":{"a":1,"b":2},"null_field":null}`,
			},
		},
		{
			name: "gjson_positional_and_named",
			script: `
gjson(_, "http.status", "st")
gjson(input=_, json_path="http.ok", key_name="is_ok")
path_var = "http.path"
gjson(_, path_var)
`,
			fields: map[string]any{
				"message": `{"http":{"status":201,"ok":true,"path":"/api/v1"}}`,
			},
		},
		{
			name: "default_time_and_with_fmt_and_parse_duration_and_precision",
			script: `
default_time(ts_ok, "UTC")
default_time(ts_bad)
default_time_with_fmt(ts_fmt, "2006/01/02 15:04:05", "UTC")
parse_duration(dur)
duration_precision(dur, "ns", "ms")
default_time(time, "UTC")
`,
			fields: map[string]any{
				"ts_ok":  "2026-06-15T10:30:00Z",
				"ts_bad": "not-a-timestamp-at-all",
				"ts_fmt": "2026/06/15 11:00:00",
				"dur":    "250ms",
				"time":   "2026-06-15T12:00:00Z",
			},
		},
		{
			name: "geoip_and_user_agent_with_and_without_prefix",
			script: `
geoip(client_ip)
geoip(client_ip, "geo_")
user_agent(ua_str)
user_agent(ua_str, prefix="ua_")
`,
			fields: map[string]any{
				"client_ip": "1.2.3.4",
				"ua_str":    "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
			},
			withGeoIP: true,
		},
		{
			name: "pt_kvs_set_get_del_underscore_raw_named_sideeffect",
			script: `
pt_kvs_set("_", "literal_underscore")
pt_kvs_set("tag_k", 123, as_tag=true)
add_key(seen_as_tag, as_tag)
pt_kvs_set("raw_map", {"a": 1, "b": "x"}, raw=true)
add_key(seen_raw, raw)
got_raw = pt_kvs_get("raw_map", raw=true)
add_key(got_a, got_raw["a"])
add_key(got_msg, pt_kvs_get("_"))
pt_kvs_del("to_del")
pt_kvs_del("_")
`,
			fields: map[string]any{"message": "orig_msg", "to_del": "bye"},
		},
		{
			name: "nullif_group_between_group_in",
			script: `
nullif(dash, "-")
nullif(zero, 0)
nullif(keep_str, 0)
group_between(code, [200, 299], "OK", status)
group_between(code, [500, 599], "error", status)
group_in(sev, ["warn", "notice"], "warning", mapped_sev)
vals = ["a", "b"]
group_in(letter, vals, "matched", letter_out)
`,
			fields: map[string]any{
				"dash":     "-",
				"zero":     int64(0),
				"keep_str": "0",
				"code":     int64(503),
				"sev":      "notice",
				"letter":   "b",
			},
		},
		{
			name: "nested_tier1_inside_tier2_calls",
			script: `
arr = []
arr = append(arr, pt_kvs_get("k1"))
arr = append(arr, get_key(k2))
arr = append(arr, match("^[0-9]+$", k2))
arr = append(arr, cidr(ip, "10.0.0.0/8"))
arr = append(arr, len(k1))
add_key(joined, arr)
strfmt(fmt_out, "%s:%s", get_key(k1), pt_kvs_get("k2"))
parsed = load_json(get_key(raw_j))
add_key(parsed_x, parsed["x"])
`,
			fields: map[string]any{
				"k1":    "alpha",
				"k2":    "42",
				"ip":    "10.1.2.3",
				"raw_j": `{"x":7}`,
			},
		},
		{
			name: "drop_and_exit_early",
			script: `
add_key(before, 1)
drop()
exit()
add_key(after, 2)
`,
			fields: map[string]any{"message": "stop"},
		},
		{
			name: "tier2_builtins_suite",
			script: `
add_key(vt_int, value_type(123))
add_key(vt_str, value_type("hi"))
add_key(pi, parse_int("ff", 16))
add_key(fi, format_int(255, 16))
add_key(h, hash("hello", "sha256"))
add_key(ss, slice_string("hello world", 0, 5))
b64enc(enc_f)
b64dec(dec_f)
url_decode(u_dec)
url_parse(u_parse)
cover(phone, [4, 7])
sql_cover(sql_q)
kv_split(kv_line)
m = {"a": 1, "b": 2}
delete(m, "a")
add_key(m_after, m)
set_measurement(new_meas, false)
add_key(cur_name, pt_name())
ks = pt_kvs_keys()
add_key(key_count, len(ks))
`,
			fields: map[string]any{
				"enc_f":    "hello",
				"dec_f":    "aGVsbG8=",
				"u_dec":    "a%20b%2Fc",
				"u_parse":  "https://example.com:8443/v1/items?k=v",
				"phone":    "13812345678",
				"sql_q":    "SELECT * FROM users WHERE id = 42",
				"kv_line":  "env=prod region=hz",
				"new_meas": "custom_meas",
			},
		},
		{
			name:   "compile_error_invalid_grok_pattern",
			script: `grok(_, "%{NO_SUCH_PATTERN:x}")`,
		},
		{
			name:   "compile_error_cast_bad_type",
			script: `cast(a, "bogus")`,
		},
		{
			name:   "compile_error_add_pattern_scope_escape",
			script: `if true { add_pattern("scoped_p", "[0-9]+") }; grok(_, "%{scoped_p:x}")`,
		},
		{
			name: "runtime_error_commit_prefix_preserved",
			script: `
add_key(before_err, "committed")
duration_precision(missing_dur, "ms", "ns")
add_key(after_err, "never")
`,
			fields: map[string]any{"message": "err test"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runParityCase(t, tc.script, tc.tags, tc.fields, tc.withGeoIP)
		})
	}
}

func TestProgramKeyProjectionForPointView(t *testing.T) {
	script := `
add_pattern("d2", "%{YEAR}-%{MONTHNUM}-%{MONTHDAY} %{TIME}")
grok(_, "%{NOTSPACE:client_ip} %{INT:status_code} %{d2:time}")
json(_, meta.region, region)
cast(status_code, "int")
rename(resp_code, status_code)
add_key(env, "prod")
set_tag(service, "api")
default_time(time)
`
	prog, err := vm.CompileSource("proj.p", script, vm.CompileOptions{
		Profile:  vm.ProfilePipelineV1,
		Registry: DefaultPipelineVMRegistry(),
	})
	require.NoError(t, err)

	all := prog.AllKeys()
	sort.Strings(all)
	for _, want := range []string{"message", "client_ip", "status_code", "time", "region", "resp_code", "env", "service"} {
		assert.Contains(t, all, want, "expected %q in Program.AllKeys() for PointView schema", want)
	}
}
