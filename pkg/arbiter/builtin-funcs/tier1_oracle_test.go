// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs_test

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter"
	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type oracleFixture struct{ ipdb.IPdb }

func (oracleFixture) Geo(ip string) (*ipdb.IPdbRecord, error) {
	if ip == "114.114.114.114" {
		return &ipdb.IPdbRecord{City: "Ji'an", Country: "CN", Region: "Jiangxi", Isp: "chinanet"}, nil
	}
	if ip == "bad-err-ip" {
		return nil, errors.New("lookup error")
	}
	return nil, nil
}
func (oracleFixture) Call(name string, kw map[string]any) map[string]any {
	return map[string]any{"name": name, "kwargs": kw, "ok": kw["arg_1"] != nil}
}
func (oracleFixture) Request(method, url string, _ map[string]any, _ any) (map[string]any, error) {
	if url == "http://localhost:80/test" {
		return nil, errors.New("blocked")
	}
	return map[string]any{"headers": map[string]any{"Date": "today", "Content-Type": "application/json"}, "status_code": 200, "body": "ok"}, nil
}
func (oracleFixture) TimeRange() []int64 { return []int64{1672531500000, 1672532100000} }
func (oracleFixture) Query(_ token.LnColPos, _, _ string, _, _, _ int64, _ []any, _, _ bool, _ ...string) (map[string]any, error) {
	return map[string]any{"status_code": 200, "series": []any{[]any{
		map[string]any{"columns": map[string]any{"time": float64(1744866108991), "message": `{"event":"DENY 10.1.2.3"}`}, "tags": map[string]any{"host": "172.16.241.111"}},
	}}}, nil
}

type typedNilLogWriter struct{}

func (*typedNilLogWriter) Push(string, any) (map[string]any, error) {
	return nil, nil
}

type oracleObs struct {
	Stdout     string
	Triggers   []trigger.Data
	Logs       []any
	Options    opt.Option
	CompileErr string
	RunErr     string
}

func (o *oracleObs) Push(index string, data any) (map[string]any, error) {
	o.Logs = append(o.Logs, index, data)
	return map[string]any{"ok": true, "accepted": int64(1), "error": ""}, nil
}

func runOracleBackend(src string, backend arbiter.Opt, extra ...arbiter.Opt) oracleObs {
	var obs oracleObs
	var buf bytes.Buffer
	tr := trigger.NewTr()

	s, err := arbiter.Compile("oracle_test.p", src, backend)
	if err != nil {
		obs.CompileErr = err.Error()
		return obs
	}
	opts := []arbiter.Opt{
		arbiter.WithStdout(&buf),
		arbiter.WithTrigger(tr),
		arbiter.WithOptions(&obs.Options),
		arbiter.WithLogWriter(&obs),
		arbiter.WithDQLClient(oracleFixture{}),
		func(c *arbiter.Config) {
			c.Private[funcs.PGeoIPDB] = oracleFixture{}
			c.Private[funcs.PHTTPClient] = oracleFixture{}
			c.Private[funcs.PCallFunc] = oracleFixture{}
		},
	}
	if err := s.Run(append(opts, extra...)...); err != nil {
		obs.RunErr = err.Error()
	}
	obs.Stdout = buf.String()
	obs.Triggers = tr.Result()
	return obs
}

func compareLegacyAndVM(t *testing.T, src string, extra ...arbiter.Opt) oracleObs {
	t.Helper()
	leg := runOracleBackend(src, arbiter.WithEngineLegacy(), extra...)
	vmRes := runOracleBackend(src, arbiter.WithEngineVM(), extra...)
	require.Equal(t, leg, vmRes, "Legacy vs VM mismatch for script:\n%s", src)
	return vmRes
}

func TestArbiterTier1Coverage40Of44(t *testing.T) {
	reg := funcs.BuildArbiterVMRegistry(funcs.Funcs)
	require.Equal(t, 44, reg.Len())

	expectedTier2 := map[string]bool{
		"http_request":      true,
		"call_func":         true,
		"setopt":            true,
		"dql_timerange_get": true,
	}
	newlyPromoted := []string{
		"str_split", "trim", "strfmt", "url_parse", "url_decode",
		"user_agent", "delete", "time_now", "sql_cover",
	}

	tier1Count := 0
	tier2Count := 0
	for name := range funcs.Funcs {
		spec, ok := reg.Lookup(name)
		require.True(t, ok, "missing builtin %s", name)
		if expectedTier2[name] {
			assert.Nil(t, spec.Invoke, "%s should remain Tier 2", name)
			assert.NotNil(t, spec.RawInvoke, "%s should have RawInvoke", name)
			tier2Count++
		} else {
			assert.NotNil(t, spec.Invoke, "%s should be Tier 1", name)
			assert.Nil(t, spec.RawInvoke, "%s should not use RawInvoke", name)
			tier1Count++
		}
	}
	assert.Equal(t, 40, tier1Count, "expected 40/44 Tier 1 builtins")
	assert.Equal(t, 4, tier2Count, "expected 4/44 Tier 2 builtins")

	for _, name := range newlyPromoted {
		spec, ok := reg.Lookup(name)
		require.True(t, ok, name)
		require.NotNil(t, spec.Invoke, "%s must be promoted to Tier 1", name)
		require.Nil(t, spec.RawInvoke, "%s must not stay on Tier 2", name)
	}
}

func TestArbiterOracleAll44Builtins(t *testing.T) {
	require.Len(t, funcs.Funcs, 44)
	for name := range funcs.Funcs {
		examples, ok := funcs.FnExps[name]
		require.True(t, ok, "missing examples for builtin %s", name)
		require.NotEmpty(t, examples.Progs, "empty examples for builtin %s", name)
		for i, tc := range examples.Progs {
			t.Run(fmt.Sprintf("%s/%d", name, i), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					got := compareLegacyAndVM(t, tc.Script)
					require.Empty(t, got.CompileErr)
					require.Empty(t, got.RunErr)
				})
			})
		}
	}
}

func TestArbiterOraclePromoted9BuiltinsParity(t *testing.T) {
	cases := []struct {
		name      string
		script    string
		expectErr bool
	}{
		// 1. str_split
		{
			name: "str_split_normal_and_edges",
			script: `
a = str_split("a,b,c", ",")
b = str_split("no-sep", ",")
c = str_split("", ",")
d = str_split("", "")
e = str_split(",a,,b,", ",")
f = str_split("a::b::", "::")
g = str_split("你好a世界", "")
h = str_split(sep="|", text="x|y|z")
printf("%v|%v|%v|%v|%v|%v|%v|%v", a, b, c, d, e, f, g, h)
`,
		},
		{name: "str_split_bad_text_type", script: `v = str_split(123, ",")`, expectErr: true},
		{name: "str_split_bad_sep_type", script: `v = str_split("a,b", 1)`, expectErr: true},

		// 2. trim
		{
			name: "trim_defaults_sides_unicode_named",
			script: `
a = trim(" \t\n\v\f\r hello \r\n\t ")
b = trim("\u0085\u00a0hello\u00a0\u0085")
c = trim("xxhelloxx", "x")
d = trim("xxhelloxx", "x", 0)
e = trim("xxhelloxx", "x", 1)
f = trim("xxhelloxx", "x", 2)
g = trim("xxhelloxx", "x", 99)
h = trim("   ", "")
i = trim("你好世界你", "你")
j = trim(side=1, val="abchelloabc", cutset="abc")
k = trim(val="  hi  ", side=2)
l = trim(val="zzhizz", cutset="z")
printf("%q|%q|%q|%q|%q|%q|%q|%q|%q|%q|%q|%q", a, b, c, d, e, f, g, h, i, j, k, l)
`,
		},
		{name: "trim_bad_val_type", script: `v = trim(123)`, expectErr: true},
		{name: "trim_bad_side_type", script: `v = trim("a", "", "left")`, expectErr: true},

		// 3. strfmt
		{
			name: "strfmt_verbs_containers_dynamic_indexed",
			script: `
m = {"b": 2, "a": 1}
li = [1, "two", true, nil]
nm, _ = grok("abc", "%{INT:n}")
nl, _ = match("abc", "[0-9]+")
s1 = strfmt("plain literal")
s2 = strfmt("100%% done %%999999999s")
s3 = strfmt("%s:%d:%.2f:%t:%v:%v:%v:%v", "ok", 42, 3.14159, true, m, li, nm, nl)
s4 = strfmt("%*s|%*s|%.*f|%*.*f", 5, "hi", -5, "hi", 3, 1.23456, 8, 2, 3.14159)
s5 = strfmt("%[2]s-%[1]d-%[2]*[1]s", "hi", 4)
s6 = strfmt("%d %s", 1)
s7 = strfmt("%d", 1, 2)
s8 = strfmt("%[9]d", 1)
s9 = strfmt("%*s", "bad", "x")
s10 = strfmt("%q|%+q|%x|%X|%#v|%10s", "a\nb", "中文", "ab", "ab", "hi", "你好")
nanm = {"x": cast("NaN", "float")}
s11 = strfmt("%v", nanm)
printf("%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s", s1, s2, s3, s4, s5, s6, s7, s8, s9, s10, s11)
`,
		},
		{name: "strfmt_bad_format_type", script: `v = strfmt(123)`, expectErr: true},
		{name: "strfmt_named_param_rejected", script: `v = strfmt(format="hi")`, expectErr: true},

		// 4. url_parse
		{
			name: "url_parse_valid_invalid_typed_nil",
			script: `
u1, ok1 = url_parse("https://api.example.com:8443/v1/items?a=1&b=hello+world&a=2&flag&empty=&bad=%ZZ&semi=1;2")
u2, ok2 = url_parse("http://[::1]:8080/ipv6?k=%E4%B8%AD%E6%96%87")
u3, ok3 = url_parse("/relative/path")
u4, ok4 = url_parse(url="http://example.com/named")
u5, ok5 = url_parse("://bad-url")
u6, ok6 = url_parse("http://[::1]:notaport/x")
j5, _ = dump_json(u5)
j6, _ = dump_json(u6)
printf("%v:%v|%v:%v|%v:%v|%v:%v|%s:%v:%s|%s:%v:%s",
	ok1, u1, ok2, u2, ok3, u3, ok4, u4,
	value_type(u5), ok5, j5, value_type(u6), ok6, j6)
`,
		},
		{name: "url_parse_bad_type", script: `u, ok = url_parse(123)`, expectErr: true},

		// 5. url_decode
		{
			name: "url_decode_valid_invalid_named",
			script: `
a, ok1 = url_decode("hello+world%21%20%E4%B8%AD%E6%96%87")
b, ok2 = url_decode("")
c, ok3 = url_decode("%ZZ")
d, ok4 = url_decode("%2")
e, ok5 = url_decode(val="a%2Fb")
printf("%q:%v|%q:%v|%q:%v|%q:%v|%q:%v", a, ok1, b, ok2, c, ok3, d, ok4, e, ok5)
`,
		},
		{name: "url_decode_bad_type", script: `v, ok = url_decode(nil)`, expectErr: true},

		// 6. user_agent
		{
			name: "user_agent_variants_and_cache_mutation_isolation",
			script: `
ua_str = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
u1 = user_agent(ua_str)
delete(u1, "browser")
u1["os"] = "mutated"
u2 = user_agent(header=ua_str)
u3 = user_agent("Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)")
u4 = user_agent("Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1")
u5 = user_agent("")
printf("%v|%v|%v|%v|%v", u1, u2, u3, u4, u5)
`,
		},
		{name: "user_agent_bad_type", script: `v = user_agent(123)`, expectErr: true},

		// 7. delete
		{
			name: "delete_nested_alias_empty_typed_nil_named",
			script: `
m = {"a": 1, "b": {"x": 10, "y": 20}, "c": [{"k": "v", "keep": 1}]}
alias = m
delete(alias, "a")
delete(m["b"], "x")
delete(m["c"][0], "k")
delete(m, "missing")
single = {"only": 1}
delete(key="only", m=single)
js, _ = dump_json(single)
tn, _ = grok("nope", "%{INT:n}")
delete(tn, "n")
jtn, _ = dump_json(tn)
printf("%v|%s|%s", m, js, jtn)
`,
		},
		{name: "delete_bad_map_type", script: `delete([1,2], "a")`, expectErr: true},
		{name: "delete_bad_key_type", script: `m = {"a": 1}; delete(m, 1)`, expectErr: true},

		// 8. time_now
		{
			name: "time_now_all_precisions_and_named",
			script: `
printf("%d|%d|%d|%d|%d|%d|%d",
	time_now(),
	time_now("ns"),
	time_now("us"),
	time_now("ms"),
	time_now("s"),
	time_now("unknown"),
	time_now(precision="ms"))
`,
		},
		{name: "time_now_bad_type", script: `v = time_now(123)`, expectErr: true},

		// 9. sql_cover
		{
			name: "sql_cover_valid_escapes_invalid_named",
			script: `
s1, ok1 = sql_cover("SELECT * FROM users WHERE id = 42 AND name = 'alice'")
s2, ok2 = sql_cover("SELECT * FROM foo WHERE name = 'backslash\\' AND id ='1234'")
s3, ok3 = sql_cover("SELECT * FROM t WHERE a = 'a\\' secret ' -- '")
s4, ok4 = sql_cover(val="INSERT INTO logs VALUES (1, 'hello')")
s5, ok5 = sql_cover("")
s6, ok6 = sql_cover("SELECT 'unterminated")
printf("%q:%v|%q:%v|%q:%v|%q:%v|%q:%v|%q:%v", s1, ok1, s2, ok2, s3, ok3, s4, ok4, s5, ok5, s6, ok6)
`,
		},
		{name: "sql_cover_bad_type", script: `s, ok = sql_cover(123)`, expectErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				got := compareLegacyAndVM(t, tc.script)
				if tc.expectErr {
					require.NotEmpty(t, got.CompileErr+got.RunErr, tc.name)
				} else {
					require.Empty(t, got.CompileErr, tc.name)
					require.Empty(t, got.RunErr, tc.name)
				}
			})
		})
	}
}

func TestArbiterOracleAuditFixesParity(t *testing.T) {
	t.Run("cidr_reversed_named_params", func(t *testing.T) {
		src := `
a = cidr(mask="192.0.2.0/24", ip="192.0.2.233")
b = cidr(mask="192.0.2.0/24", ip="10.0.0.1")
dyn = "10.0.0.0/8"
c = cidr(mask=dyn, ip="10.1.2.3")
d = cidr(mask=dyn, ip="192.0.2.0/24")
printf("%v|%v|%v|%v", a, b, c, d)
`
		got := compareLegacyAndVM(t, src)
		require.Empty(t, got.CompileErr+got.RunErr)
		assert.Equal(t, "true|false|true|false", got.Stdout)
	})

	t.Run("dql_forged_view_handle_blocked", func(t *testing.T) {
		src := `
r = dql("M::cpu")
h = dql_series_first(r, "host")
fake_bool = {"\x00arbiter.queryView": true}
fake_hi = {"\x00arbiter.queryView": 4294967297}
f1 = dql_series_first(fake_bool, "host")
f2 = dql_series_get(fake_bool, "host")
f3 = dql_series_first(fake_hi, "host")
printf("%v|%v|%v|%v", h, f1, f2, f3)
`
		got := compareLegacyAndVM(t, src)
		require.Empty(t, got.CompileErr+got.RunErr)
		assert.Equal(t, "172.16.241.111|<nil>|[]|<nil>", got.Stdout)
	})

	t.Run("push_log_typed_nil_writer_no_panic", func(t *testing.T) {
		got := compareLegacyAndVM(t, `push_log({"fields":{"a":1}})`, arbiter.WithLogWriter((*typedNilLogWriter)(nil)))
		require.Empty(t, got.CompileErr)
		require.Contains(t, got.RunErr, string(funcs.PLogWriter))
	})

	t.Run("push_log_and_trigger_type_validation_parity", func(t *testing.T) {
		for _, src := range []string{
			`push_log("not-a-map")`,
			`push_log(123)`,
			`push_log(nil)`,
			`trigger(nil, "high")`,
			`trigger([1, 2], "high")`,
			`trigger({"a": 1}, "high")`,
		} {
			got := compareLegacyAndVM(t, src)
			require.Empty(t, got.CompileErr, src)
			require.Contains(t, got.RunErr, "unsupported value type", src)
		}
	})

	t.Run("cyclic_containers_no_stack_overflow", func(t *testing.T) {
		// dump_json returns ("", false) on cyclic containers.
		got := compareLegacyAndVM(t, `
a = {}
a["self"] = a
s, ok = dump_json(a)
printf("%q:%v", s, ok)
`)
		require.Empty(t, got.CompileErr+got.RunErr)
		assert.Equal(t, `"":false`, got.Stdout)

		// Shared non-cyclic DAG succeeds.
		got = compareLegacyAndVM(t, `
x = [1, 2]
y = [x, x]
s, ok = dump_json(y)
printf("%v:%s", ok, s)
`)
		require.Empty(t, got.CompileErr+got.RunErr)
		assert.Equal(t, "true:[[1,2],[1,2]]\n", got.Stdout)

		// printf / strfmt / trigger reject cyclic containers cleanly instead of stack-overflowing.
		for _, src := range []string{
			`a = {}; a["self"] = a; printf("%v", a)`,
			`a = {}; a["self"] = a; s = strfmt("%v", a)`,
			`a = []; a = append(a, 1); m = {}; m["s"] = m; trigger(1, "high", dimension_tags={"k": m})`,
		} {
			got := compareLegacyAndVM(t, src)
			require.Empty(t, got.CompileErr, src)
			require.Contains(t, got.RunErr, "cyclic", src)
		}
	})

	t.Run("json_depth_256_vs_257_parity", func(t *testing.T) {
		d256 := strings.Repeat("[", 256) + "1" + strings.Repeat("]", 256)
		d257 := strings.Repeat("[", 257) + "1" + strings.Repeat("]", 257)
		src := fmt.Sprintf(`
v1, ok1 = load_json(%q)
v2, ok2 = load_json(%q)
g1, gok1 = gjson(%q, "@this")
g2, gok2 = gjson(%q, "@this")
printf("%%v:%%v|%%v:%%v|%%v:%%v|%%v:%%v", ok1, value_type(v1), ok2, value_type(v2), gok1, value_type(g1), gok2, value_type(g2))
`, d256, d257, d256, d257)
		got := compareLegacyAndVM(t, src)
		require.Empty(t, got.CompileErr+got.RunErr)
		assert.Equal(t, "true:list|false:nil|true:list|false:nil", got.Stdout)
	})

	t.Run("dos_bounds_parity_across_legacy_and_vm", func(t *testing.T) {
		cases := []struct {
			name    string
			script  string
			wantErr string
		}{
			{
				name:    "strfmt_giant_width",
				script:  `s = strfmt("%999999999s", "a")`,
				wantErr: "format width exceeds max limit",
			},
			{
				name:    "strfmt_giant_zero_pad_width",
				script:  `s = strfmt("%0999999999d", 1)`,
				wantErr: "format width exceeds max limit",
			},
			{
				name:    "strfmt_giant_precision",
				script:  `s = strfmt("%.999999999f", 1.5)`,
				wantErr: "format precision exceeds max limit",
			},
			{
				name:    "strfmt_giant_width_and_precision",
				script:  `s = strfmt("%999999999.999999999f", 1.5)`,
				wantErr: "format width exceeds max limit",
			},
			{
				name:    "strfmt_star_width",
				script:  `s = strfmt("%*s", 999999999, "a")`,
				wantErr: "format width exceeds max limit",
			},
			{
				name:    "strfmt_star_neg_width",
				script:  `s = strfmt("%*s", -999999999, "a")`,
				wantErr: "format width exceeds max limit",
			},
			{
				name:    "strfmt_indexed_star_width",
				script:  `s = strfmt("%[1]*s", 999999999, "a")`,
				wantErr: "format width exceeds max limit",
			},
			{
				name:    "strfmt_indexed_star_prec",
				script:  `s = strfmt("%.[1]*f", 999999999, 1.5)`,
				wantErr: "format precision exceeds max limit",
			},
			{
				name:    "strfmt_escaped_then_giant_width",
				script:  `s = strfmt("%%%999999999s", "a")`,
				wantErr: "format width exceeds max limit",
			},
			{
				name:    "printf_giant_width",
				script:  `printf("%999999999s", "a")`,
				wantErr: "format width exceeds max limit",
			},
			{
				name:    "printf_star_min_int64",
				script:  `printf("%*s", -9223372036854775807 - 1, "a")`,
				wantErr: "format width exceeds max limit",
			},
			{
				name:    "printf_star_max_int64",
				script:  fmt.Sprintf(`printf("%%*s", %d, "a")`, math.MaxInt64),
				wantErr: "format width exceeds max limit",
			},
			{
				name:    "strfmt_cumulative_widths",
				script:  fmt.Sprintf(`s = strfmt(%q, "a","a","a","a","a","a","a","a","a","a","a","a","a","a","a","a","a","a")`, strings.Repeat("%1000000s", 18)),
				wantErr: "output exceeds max size",
			},
			{
				name:    "match_zero_width_all",
				script:  fmt.Sprintf(`m, ok = match(%q, "", -1)`, strings.Repeat("a", 20000)),
				wantErr: "match count exceeds max limit",
			},
			{
				name:    "match_zero_width_dotstar_all",
				script:  fmt.Sprintf(`m, ok = match(%q, ".*", -1)`, strings.Repeat("a\n", 12000)),
				wantErr: "match count exceeds max limit",
			},
			{
				name:    "match_zero_width_empty_group_large_n",
				script:  fmt.Sprintf(`m, ok = match(%q, "(?:)", 50000)`, strings.Repeat("a", 20000)),
				wantErr: "match count exceeds max limit",
			},
			{
				name:    "match_word_boundary_all",
				script:  fmt.Sprintf(`m, ok = match(%q, "\\b", -1)`, strings.Repeat("a ", 12000)),
				wantErr: "match count exceeds max limit",
			},
			{
				name:    "str_split_empty_sep_explosion",
				script:  fmt.Sprintf(`p = str_split(%q, "")`, strings.Repeat("a", 120000)),
				wantErr: "str_split result exceeds max elements",
			},
			{
				name:    "str_split_comma_explosion",
				script:  fmt.Sprintf(`p = str_split(%q, ",")`, strings.Repeat(",", 100005)),
				wantErr: "str_split result exceeds max elements",
			},
			{
				name:    "dump_json_giant_indent",
				script:  fmt.Sprintf(`s, ok = dump_json({"a": 1}, %q)`, strings.Repeat(" ", 2048)),
				wantErr: "dump_json indent exceeds max size",
			},
			{
				name:    "dump_json_dag_bomb",
				script:  `a = ["0123456789abcdef"]; for i = 0; i < 24; i += 1 { a = [a, a] }; s, ok = dump_json(a)`,
				wantErr: "dump_json output exceeds max size",
			},
			{
				name:    "url_parse_query_explosion",
				script:  fmt.Sprintf(`u, ok = url_parse("http://example.com/?" + %q)`, strings.Repeat("a&", 10005)),
				wantErr: "url_parse query parameters exceed max limit",
			},
			{
				name:    "user_agent_oversized",
				script:  fmt.Sprintf(`u = user_agent(%q)`, strings.Repeat("A", 70000)),
				wantErr: "user_agent input exceeds max size",
			},
			{
				name:    "trigger_dag_oom_rejected",
				script:  `x = ["0123456789abcdef"]; for i = 0; i < 21; i += 1 { x = [x, x] }; trigger(1, "high", dimension_tags={"k": x})`,
				wantErr: "trigger dimension_tags exceeds max size",
			},
			{
				name:    "trigger_related_data_dag_rejected",
				script:  `x = ["0123456789abcdef"]; for i = 0; i < 21; i += 1 { x = [x, x] }; trigger(1, "high", related_data={"k": x})`,
				wantErr: "trigger related_data exceeds max size",
			},
			{
				name:    "http_request_dag_body_rejected",
				script:  `x = ["0123456789abcdef"]; for i = 0; i < 21; i += 1 { x = [x, x] }; resp = http_request("POST", "http://example.com/", x)`,
				wantErr: "http_request body exceeds max size",
			},
			{
				name:    "http_request_cyclic_body_rejected",
				script:  `a = {}; a["self"] = a; resp = http_request("POST", "http://example.com/", a)`,
				wantErr: "http_request body contains cyclic container",
			},
			{
				name:    "strfmt_multi_container_shared_budget",
				script:  `x = ["0123456789abcdef"]; for i = 0; i < 18; i += 1 { x = [x, x] }; s = strfmt("%s%s%s%s", x, x, x, x)`,
				wantErr: "strfmt output exceeds max size",
			},
			{
				name:    "strfmt_float_max_f_bomb",
				script:  fmt.Sprintf(`s = strfmt(%q, 1.7976931348623157e+308)`, strings.Repeat("%[1]f", 100000)),
				wantErr: "strfmt output exceeds max size",
			},
			{
				name:    "strfmt_alt_space_hex_bomb",
				script:  `s = "a"; for i = 0; i < 22; i += 1 { s = str_join([s, s], "") }; out = strfmt("%# x", s)`,
				wantErr: "strfmt output exceeds max size",
			},
			{
				name:    "dump_json_min_int64_dag_bomb",
				script:  `x = [-9223372036854775807 - 1]; for i = 0; i < 20; i += 1 { x = [x, x] }; s, ok = dump_json(x)`,
				wantErr: "dump_json output exceeds max size",
			},
			{
				name:    "dump_json_html_escape_bomb",
				script:  `s = "<"; for i = 0; i < 22; i += 1 { s = str_join([s, s], "") }; out, ok = dump_json(s)`,
				wantErr: "dump_json output exceeds max size",
			},
			{
				name:    "gjson_multipath_81_bomb",
				script:  fmt.Sprintf(`doc = strfmt('{"a":"%%s"}', str_join(["", ""], %q)); v, ok = gjson(doc, %q)`, strings.Repeat("x", 1<<20), "["+strings.Repeat("a,", 80)+"a]"),
				wantErr: "gjson multipath fan-out exceeds max limit",
			},
			{
				name:    "gjson_exponential_pipe_bomb",
				script:  fmt.Sprintf(`v, ok = gjson('{"a":"0123456789abcdef"}', %q)`, strings.TrimSuffix(strings.Repeat("[@this,@this]|", 10), "|")),
				wantErr: "gjson path exceeds max pipe stages",
			},
			{
				name:    "strfmt_nan_list_width_amplification",
				script:  `a = [cast("NaN", "float")]; for i = 0; i < 30; i += 1 { a = append(a, 1) }; s = strfmt("%1000000v", a)`,
				wantErr: "strfmt output exceeds max size",
			},
			{
				name:    "strfmt_nan_list_prec_amplification",
				script:  `a = [cast("NaN", "float")]; for i = 0; i < 30; i += 1 { a = append(a, 1.5) }; s = strfmt("%.1000000f", a)`,
				wantErr: "strfmt output exceeds max size",
			},
			{
				name:    "strfmt_nan_map_alt_space_hex",
				script:  `s = "a"; for i = 0; i < 22; i += 1 { s = str_join([s, s], "") }; m = {"x": cast("NaN", "float"), "s": s}; out = strfmt("%# x", m)`,
				wantErr: "strfmt output exceeds max size",
			},
			{
				name:    "gjson_bare_paren_pipe_bypass",
				script:  fmt.Sprintf(`v, ok = gjson('{"(": "0123456789abcdef"}', %q)`, "(|"+strings.Repeat("[@this,@this]|", 22)+"@this"),
				wantErr: "gjson path exceeds max pipe stages",
			},
			{
				name:    "gjson_bare_quote_pipe_bypass",
				script:  fmt.Sprintf(`v, ok = gjson(%q, %q)`, `{"\"": "0123456789abcdef"}`, `"`+"|"+strings.Repeat("[@this,@this]|", 22)+"@this"),
				wantErr: "gjson path exceeds max pipe stages",
			},
			{
				name:    "gjson_query_smuggled_pipe_bypass",
				script:  fmt.Sprintf(`v, ok = gjson('[{"a":"0123456789abcdef"}]', %q)`, "#("+strings.Repeat("[@this,@this]|", 22)+"@this==\"x\")"),
				wantErr: "gjson path exceeds max pipe stages",
			},
			{
				name:    "gjson_dot_pipe_bypass",
				script:  fmt.Sprintf(`v, ok = gjson('{"a":"0123456789abcdef"}', %q)`, strings.Repeat("[@this,@this].", 22)+"[@this,@this]"),
				wantErr: "gjson path exceeds max pipe stages",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := compareLegacyAndVM(t, tc.script)
				require.Empty(t, got.CompileErr)
				require.Contains(t, got.RunErr, tc.wantErr)
			})
		}

		// Mixed DAG + cycle in a map can hit either error first depending on Go map iteration order;
		// verify BOTH Legacy and VM reject cleanly without stack overflow or OOM.
		const dagPlusCycleSrc = `big = ["0123456789abcdef"]; for i = 0; i < 20; i += 1 { big = [big, big] }; cyc = {}; cyc["self"] = cyc; trigger(1, "high", dimension_tags={"a": big, "b": cyc})`
		for _, opt := range []arbiter.Opt{arbiter.WithEngineLegacy(), arbiter.WithEngineVM()} {
			res := runOracleBackend(dagPlusCycleSrc, opt)
			require.Empty(t, res.CompileErr)
			require.Contains(t, res.RunErr, "trigger dimension_tags")
			require.Empty(t, res.Triggers)
		}

		// gjson @pretty on 8000-deep JSON returns (nil, false) identically on Legacy and VM.
		deep8000 := strings.Repeat("[", 8000) + "1" + strings.Repeat("]", 8000)
		got := compareLegacyAndVM(t, fmt.Sprintf(`v, ok = gjson(%q, "@pretty"); printf("%%v:%%v", value_type(v), ok)`, deep8000))
		require.Empty(t, got.CompileErr+got.RunErr)
		assert.Equal(t, "nil:false", got.Stdout)

		// strfmt("%[1]s", x, x, ... 16 copies) skips unused container args and matches across Legacy and VM.
		got = compareLegacyAndVM(t, `
x = ["0123456789abcdef"]
for i = 0; i < 16; i += 1 { x = [x, x] }
s = strfmt("%[1]s", x, x, x, x, x, x, x, x, x, x, x, x, x, x, x, x)
printf("%d", len(s))
`)
		require.Empty(t, got.CompileErr+got.RunErr)
		assert.NotEmpty(t, got.Stdout)
	})
}

func TestArbiterPromotedBuiltinsConcurrentRace(t *testing.T) {
	const script = `
parts = str_split("  a , b , c  ", ",")
t = trim(parts[1])
s = strfmt("%s=%d", t, len(parts))
u, uok = url_parse("https://example.com:8443/p?k=v&k=v2")
d, dok = url_decode("hello+world%21")
ua = user_agent("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
delete(ua, "ua")
ts = time_now("ms")
sq, sok = sql_cover("SELECT * FROM users WHERE id = 123 AND name = 'bob'")
if !uok || !dok || !sok || ts <= 0 {
	exit()
}
printf("%s|%s|%s|%s|%s", s, u["port"], d, ua["browser"], sq)
`
	for _, eng := range []struct {
		name string
		opt  arbiter.Opt
	}{
		{"Legacy", arbiter.WithEngineLegacy()},
		{"VM", arbiter.WithEngineVM()},
	} {
		t.Run(eng.name, func(t *testing.T) {
			compiled, err := arbiter.Compile("race.p", script, eng.opt)
			require.NoError(t, err)

			const want = "b=3|8443|hello world!|Chrome|SELECT * FROM users WHERE id = ? AND name = ?"
			var wg sync.WaitGroup
			for g := 0; g < 8; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; i < 40; i++ {
						var out bytes.Buffer
						assert.NoError(t, compiled.Run(arbiter.WithStdout(&out)))
						assert.Equal(t, want, out.String())
					}
				}()
			}
			wg.Wait()
		})
	}
}

func TestArbiterGrokGuardAndStaticPrecompileOracleParity(t *testing.T) {
	t.Run("static_dynamic_zero_capture_and_extra_patterns", func(t *testing.T) {
		script := `
r1, ok1 = grok("123", "%{INT:x:int}")
r2, ok2 = grok("123", "%{MY:x:int}", {"MY": "[0-9]+"})
r3, ok3 = grok("abc", "%{MY:x}", {"MY": "[0-9]+", "MY": "[a-z]+"})
r4, ok4 = grok("123", "%{INT:x}", {"UNUSED": "a", "UNUSED": 999})
r5, ok5 = grok("hello 42", "hello [0-9]+")
r6, ok6 = grok("nope", "hello [0-9]+")
dyn = "%{WORD:w}"
r7, ok7 = grok("alpha", dyn)
r8, ok8 = grok("  hi  ", "%{WORD:w}", {}, false)
r9, ok9 = grok("2001:db8::1 - frank [15/Jun/2026:13:55:36 -0700] \"GET /ok HTTP/1.1\" 200 42", "%{COMMONAPACHELOG}")
if false {
	bad, badok = grok("x", "%{DOES_NOT_EXIST}")
}
printf("%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v",
	r1, ok1, r2, ok2, r3, ok3, r4, ok4, r5, ok5, r6, ok6, r7, ok7, r8, ok8, r9["clientip"], ok9)
`
		got := compareLegacyAndVM(t, script)
		require.Empty(t, got.CompileErr)
		require.Empty(t, got.RunErr)
		assert.Contains(t, got.Stdout, "2001:db8::1|true")
	})

	t.Run("duplicate_key_non_string_override_in_extra_patterns", func(t *testing.T) {
		// {"MY": "[0-9]+", "MY": 123} leaves MY as non-string at runtime, so
		// "%{MY:x}" must fail with missing pattern identically on Legacy and VM.
		script := `r, ok = grok("123", "%{MY:x}", {"MY": "[0-9]+", "MY": 123})`
		got := compareLegacyAndVM(t, script)
		require.Empty(t, got.CompileErr)
		assert.Contains(t, got.RunErr, "no pattern found")
	})

	t.Run("oversized_grok_input_guard_parity", func(t *testing.T) {
		const maxCap = 4 << 20

		// Build a 4 MiB string inside script via exponential doubling (2^22 = 4 MiB).
		exactScript := `
s = "a"
for i = 0; i < 22; i += 1 {
	s = s + s
}
r, ok = grok(s, "^%{WORD:w}")
printf("%d|%v", len(r["w"]), ok)
`
		gotExact := compareLegacyAndVM(t, exactScript)
		require.Empty(t, gotExact.CompileErr)
		require.Empty(t, gotExact.RunErr)
		assert.Equal(t, fmt.Sprintf("%d|true", maxCap), gotExact.Stdout)

		// 4 MiB + 1 byte must be rejected identically on Legacy and VM.
		overScript := `
s = "a"
for i = 0; i < 22; i += 1 {
	s = s + s
}
r, ok = grok(s + "b", "%{COMMONAPACHELOG}")
`
		gotOver := compareLegacyAndVM(t, overScript)
		require.Empty(t, gotOver.CompileErr)
		assert.Contains(t, gotOver.RunErr, "grok input exceeds max size")

		// Oversized input with invalid pattern must reject identically on Legacy and VM.
		overBadPat := `
s = "a"
for i = 0; i < 22; i += 1 {
	s = s + s
}
r, ok = grok(s + "b", "%{NONEXISTENT_PAT}")
`
		gotOverBad := compareLegacyAndVM(t, overBadPat)
		require.Empty(t, gotOverBad.CompileErr)
		assert.Contains(t, gotOverBad.RunErr, "grok input exceeds max size")
	})

	t.Run("runeach_typed_duplicate_optional_and_large_capture_parity", func(t *testing.T) {
		script := `
r1, ok1 = grok("42 3.25 true hi nope", "^%{INT:i:int} %{NUMBER:f:float} %{WORD:b:bool} %{WORD:s:str} %{WORD:bad:int}$")
r2, ok2 = grok("onlykey", "^%{WORD:k}(?:=%{INT:opt_n:int})?$")
r3, ok3 = grok("b=987", "^(?:a=(?P<v>[a-z]+)|b=(?P<v>[0-9]+))$")
r4, ok4 = grok("b=987", "^(?:a=%{WORD:v}|b=%{INT:v:int})$")
r5, ok5 = grok(" pad | 7 ", "^%{DATA:raw}\\|%{DATA:num:int}$", {}, false)
r6, ok6 = grok(" pad | 7 ", "^%{DATA:raw}\\|%{DATA:num:int}$", {}, true)
dynExtra = {"D": "[0-9]+"}
r7, ok7 = grok("x=55", "x=%{D:n:int}", dynExtra)
r8, ok8 = grok("1 2 3 4 5 6 7 8 9 10 11 12 13 14", "%{INT:f1:int} %{INT:f2:int} %{INT:f3:int} %{INT:f4:int} %{INT:f5:int} %{INT:f6:int} %{INT:f7:int} %{INT:f8:int} %{INT:f9:int} %{INT:f10:int} %{INT:f11:int} %{INT:f12:int} %{INT:f13:int} %{INT:f14:int}")
printf("%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v",
	r1, ok1, r2, ok2, r3, ok3, r4, ok4, r5, ok5, r6, ok6, r7, ok7, len(r8), ok8)
`
		got := compareLegacyAndVM(t, script)
		require.Empty(t, got.CompileErr)
		require.Empty(t, got.RunErr)
		assert.Contains(t, got.Stdout, "|14|true")
	})
}
