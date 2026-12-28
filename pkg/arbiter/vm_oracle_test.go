package arbiter

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"testing/synctest"

	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/require"
)

type fixture struct{ ipdb.IPdb }

func (fixture) Geo(ip string) (*ipdb.IPdbRecord, error) {
	if ip == "114.114.114.114" {
		return &ipdb.IPdbRecord{City: "Ji'an", Country: "CN", Region: "Jiangxi", Isp: "chinanet"}, nil
	}
	return nil, nil
}
func (fixture) Call(name string, kw map[string]any) map[string]any {
	return map[string]any{"name": name, "kwargs": kw, "ok": kw["arg_1"] != nil}
}
func (fixture) Request(method, url string, _ map[string]any, _ any) (map[string]any, error) {
	if url == "http://localhost:80/test" {
		return nil, errors.New("blocked")
	}
	return map[string]any{"headers": map[string]any{"Date": "today", "Content-Type": "application/json"}, "status_code": 200, "body": "ok"}, nil
}
func (fixture) TimeRange() []int64 { return []int64{1672531500000, 1672532100000} }
func (fixture) Query(_ token.LnColPos, _, _ string, _, _, _ int64, _ []any, _, _ bool, _ ...string) (map[string]any, error) {
	return map[string]any{"status_code": 200, "series": []any{[]any{
		map[string]any{"columns": map[string]any{"time": float64(1744866108991), "message": `{"event":"DENY 10.1.2.3"}`}, "tags": map[string]any{"host": "172.16.241.111"}},
		map[string]any{"columns": map[string]any{"time": float64(1744866103991), "message": `{"event":"ALLOW 10.2.3.4"}`}, "tags": map[string]any{"host": "172.16.241.111"}},
	}}}, nil
}

type oracleResult struct {
	Stdout             string
	Triggers           []trigger.Data
	Logs               []any
	Options            opt.Option
	CompileErr, RunErr string
}

func (r *oracleResult) Push(index string, data any) (map[string]any, error) {
	r.Logs = append(r.Logs, index, data)
	return map[string]any{"ok": true, "accepted": int64(1), "error": ""}, nil
}

func observe(src string, backend Opt, extra ...Opt) oracleResult {
	var r oracleResult
	var buf bytes.Buffer
	tr := trigger.NewTr()
	s, err := Compile("oracle.p", src, backend)
	if err != nil {
		r.CompileErr = err.Error()
		return r
	}
	opts := []Opt{WithStdout(&buf), WithTrigger(tr), WithOptions(&r.Options), WithLogWriter(&r), WithDQLClient(fixture{}), func(c *Config) {
		c.Private[funcs.PGeoIPDB] = fixture{}
		c.Private[funcs.PHTTPClient] = fixture{}
		c.Private[funcs.PCallFunc] = fixture{}
	}}
	if err = s.Run(append(opts, extra...)...); err != nil {
		r.RunErr = err.Error()
	}
	r.Stdout = buf.String()
	r.Triggers = tr.Result()
	return r
}

func compareEngines(t *testing.T, src string, extra ...Opt) oracleResult {
	t.Helper()
	legacy := observe(src, WithEngineLegacy(), extra...)
	got := observe(src, WithEngineVM(), extra...)
	require.Equal(t, legacy, got, src)
	return got
}

func TestVMOracleBuiltins(t *testing.T) {
	reg := funcs.BuildArbiterVMRegistry(funcs.Funcs)
	require.Same(t, reg, funcs.BuildArbiterVMRegistry(funcs.Funcs))
	require.Equal(t, 44, reg.Len())
	for name := range funcs.Funcs {
		spec, ok := reg.Lookup(name)
		require.True(t, ok)
		require.NotEqual(t, spec.Invoke == nil, spec.RawInvoke == nil)
		examples := funcs.FnExps[name]
		require.NotEmpty(t, examples.Progs, name)
		for i, tc := range examples.Progs {
			t.Run(fmt.Sprintf("%s/%d", name, i), func(t *testing.T) {
				// Freeze time for time_now and timestamped log payloads.
				synctest.Test(t, func(t *testing.T) {
					got := compareEngines(t, tc.Script)
					require.Empty(t, got.CompileErr)
					require.Empty(t, got.RunErr)
				})
			})
		}
	}
}

const detectionRule = `
r = dql("L::auth", limit=1000)
host = dql_series_first(r,"host")
messages = dql_series_get(r,"message")
hits = 0
for msg in messages[0] {
 if valid_json(msg) {
  event, ok = gjson(msg,"event")
  m, parsed = grok(event,"%{WORD:action} %{IP:ip}")
  if parsed && lowercase(m["action"]) == "deny" && cidr(m["ip"], "10.0.0.0/8") {
   hits += 1
  }
 }
}
if hits > 0 {
 trigger(hits,"high",dimension_tags={"host":host})
 push_log({"fields":{"hits":hits}}, index="security")
 printf("%s:%d",host,hits)
}
`

func TestVMOracleRules(t *testing.T) {
	result := compareEngines(t, detectionRule)
	require.Empty(t, result.CompileErr)
	require.Empty(t, result.RunErr)
	require.Equal(t, "172.16.241.111:1", result.Stdout)
	require.Len(t, result.Triggers, 1)
	require.Len(t, result.Logs, 2)
	for i, src := range []string{
		`s = cast(typ="int", val="9007199254740993"); a = format_int(base=16,val=s); b,ok=parse_int(a,16); printf("%d:%v",b,ok)`,
		`x,ok=grok(pattern="%{INT:x:int}",input="123",trim_space=false); y,k=grok("123","%{X:y}",extra_patterns={"X":"[0-9]+"}); printf("%v %v %v %v",x,y,ok,k)`,
		`x,ok=match("hello","hello",1); printf("%v,%v",x[0][0],x[0])`,
		`v,ok=xml_query("<root/>","/root/missing"); printf("[%s] %v",v,ok)`,
		`v,ok=gjson("{}","missing");printf("%s %v ",value_type(v),ok);v,ok=gjson('{"x":1',"x");printf("%s %v ",value_type(v),ok);v,ok=gjson('{"x":null}',"x");printf("%s %v",value_type(v),ok)`,
		`trigger(result="ok",status="critical",dimension_tags={"str":"value","int":12,"float":1.25,"bool":true,"nil":nil},related_data={})`,
		`m={"a":1,"b":2}; n=m;delete(n,"a"); printf("%v",m)`,
		`s=str_join(["x",1,"","y"],":"); a=uppercase(s); b=lowercase(a); c=hash(b,"sha256"); d=b64enc(c); e,ok=b64dec(d);printf("%s:%v",e,ok)`,
		`a,b=load_json("bad");c,d=replace("a","[","b");e,f=b64dec("zzz");g,h=parse_int("999999999999999999999",10);printf("%v", [a,b,c,d,e,f,g,h])`,
		`r={"series":[[],[{"tags":{"a":"tag"},"columns":{"a":nil}},{"columns":{"a":"column"}}]]}; f=dql_series_first(r,"a");printf("%v",f)`,
		`s,ok=sql_cover("SELECT * FROM t WHERE a = 'a\\' secret ' -- '");printf("%s %v",s,ok)`,
		`r=dql("cpu");h=dql_series_first(r,"host");trigger(h,"critical");printf("%s",h);exit();printf("unreachable")`,
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			got := compareEngines(t, src)
			require.Empty(t, got.CompileErr)
			require.Empty(t, got.RunErr)
		})
	}
}
func TestVMOracleErrors(t *testing.T) {
	for i, src := range []string{
		`v=len(1)`, `x=lowercase(nil)`, `a=cast("1",1)`, `a=uppercase()`, `exit(1)`, `a=hash("a",bad="x")`,
		`a=cast(val=1,val=2)`, `a=cast(val=1,"int")`, `printf(format="x")`, `a=lowercase("a","b")`,
		`a,b=match("a","[")`, `a,b=grok("a","%{UNKNOWN:x}")`, `v=gjson("{}","x")`,
		`a=unknown()`, `v=dql_series_get(nil,"a")`, `a,b=parse_int("1","10")`,
		`a=format_int(35,-1)`, `a=format_int(35,0)`, `a=format_int(35,1)`, `a=format_int(35,37)`,
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			got := compareEngines(t, src)
			require.NotEmpty(t, got.CompileErr+got.RunErr, src)
		})
	}
}

const waveRule = `
fn score(events, limit int = 2) -> int {
 total = 0
 for i,event in events {
  if event not in ["allow","skip"] {total += i}
 }
 while total < limit { total += 1 }
 return total
}
events = nil ?? ["skip","deny","block"]
risk = score(events)
if risk >= 2 {trigger(risk,"high")}
printf("%d",risk)
`

func TestVMWaveAndCache(t *testing.T) {
	cache := NewProgramCache(8)
	for _, choice := range []Opt{WithEngineLegacy(), WithEngineVM(), WithWave1()} {
		require.NoError(t, Run("cache", `x=1`, WithProgramCache(cache), choice))
	}
	require.Equal(t, 3, cache.Len())
	require.Error(t, Run("wave", waveRule))
	require.Error(t, Run("wave", waveRule, WithWave1(), WithEngineLegacy()))
	var out bytes.Buffer
	tr := trigger.NewTr()
	p, err := Compile("wave", waveRule, WithWave1())
	require.NoError(t, err)
	require.Equal(t, vm.ProfileArbiterV2, p.script.Program.Profile)
	require.NoError(t, p.Run(WithStdout(&out), WithTrigger(tr)))
	require.Equal(t, "3", out.String())
	require.Len(t, tr.Result(), 1)
	fns := maps.Clone(funcs.Funcs)
	fns["ns.read"] = &runtimev2.Fn{CallCheck: func(*runtimev2.Task, *ast.CallExpr) *errchain.PlError { return nil }, Call: func(ctx *runtimev2.Task, _ *ast.CallExpr) *errchain.PlError {
		x, _ := ctx.PValue("sentinel")
		ctx.Regs.ReturnAppend(runtimev2.V{T: ast.String, V: x})
		return nil
	}}
	out.Reset()
	require.NoError(t, Run("namespace", `x=ns.read(); printf("%s",x)`, WithFuncs(fns), WithWave1(), WithStdout(&out), func(c *Config) { c.Private["sentinel"] = "found" }))
	require.Equal(t, "found", out.String())
}

func TestWaveExpressionsInBridge(t *testing.T) {
	const src = `
fn risk(v) { return v ?? "high" }
trigger(risk(nil),status=risk("critical"))
printf("%s/%d/%v",risk("yes"),nil ?? 7, "deny" not in ["ok"])
a,b=xml_query("<root/>",risk("/root/missing"))
printf(":%v",b)
`
	var out bytes.Buffer
	tr := trigger.NewTr()
	require.NoError(t, Run("wave", src, WithWave1(), WithTrigger(tr), WithStdout(&out)))
	require.Equal(t, "yes/7/true:false", out.String())
	require.Len(t, tr.Result(), 1)
	require.Equal(t, "critical", tr.Result()[0].Status)
}

func TestVMOracleBoundaries(t *testing.T) {
	for i, src := range []string{
		`m,ok=match("abc","[0-9]+");printf("%v:%v:%v",m,ok,value_type(m))`,
		`m,ok=grok("abc","%{INT:x}");printf("%v:%v:%v",m,ok,value_type(m)); s,k=dump_json(m);printf("%s",s)`,
		`r={"series":[[],[{"columns":{"a":1}}]]};a=dql_series_get(r,"a");printf("%v",a);printf("%v",a)`,
		`a,b=len("a")`, `a=uppercase(parse_int("1",10))`, `a=len(lowercase())`,
		`x=cast("1.5","int"); y=cast("false","bool");z=cast("1.3","float");v=cast(1.25,"str");printf("%v",[x,y,z,v])`,
		`x=cast(typ="float",val="1.5"); y=cast(typ="bool",val=1); z=cast("hi","int"); printf("%v",[x,y,z])`,
		`foo=123;v=lowercase(foo)`, `v=gjson("a","b")`,
		`r,ok=grok("123","%{INT:x:int}"); t=value_type(r["x"]);printf("%s",t)`,
		`a,b,c,d=parse_int("35",10),b64dec("!!!");printf("%v",[a,b,c,d])`,
		`v=dql("M::cpu"); x=dql_series_first(v,"host"); trigger(x,"high",related_data=v)`,
		`r,ok=parse_duration("15s"); dt,k=parse_date("2024-01-01T12:00:00Z");printf("%v",[r,ok,dt,k])`,
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) { compareEngines(t, src) })
	}
}

type failingWriter struct{}

func (failingWriter) Push(string, any) (map[string]any, error) {
	return nil, errors.New("kodo unavailable")
}

func TestVMOracleHostFailures(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		setup        Opt
	}{
		{"missing_writer", `push_log({"fields":{"message":"alert"}})`, func(c *Config) { delete(c.Private, funcs.PLogWriter) }},
		{"writer_error", `result=push_log({"fields":{"message":"risk detected"}});printf("%v",result)`, WithLogWriter(failingWriter{})},
		{"stdout", `printf("hello")`, WithStdout((*bytes.Buffer)(nil))},
		{"options", `setopt(1)`, WithOptions(nil)},
		{"dql_timerange", `v=dql_timerange_get()`, WithDQLClient(nil)},
		{"dql", `v=dql("cpu")`, WithDQLClient(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := compareEngines(t, tc.source, tc.setup)
			require.Empty(t, got.CompileErr)
			switch tc.name {
			case "writer_error":
				require.JSONEq(t, `{"accepted":0,"error":"kodo unavailable","ok":false}`, got.Stdout)
			case "stdout":
				require.Empty(t, got.RunErr)
			default:
				require.NotEmpty(t, got.RunErr)
			}
		})
	}
}

func TestVMOracleExtraBuiltins(t *testing.T) {
	for i, src := range []string{
		`printf("%v,%v,%v,%v",time_now("s"),time_now("ms"),time_now("us"),time_now("ns"))`,
		`printf("%s %s",format_int(35,2),format_int(35,36))`,
		`a,k=grok("123","%{INT:x:int}");b,l=grok("123","%{INT:x}");c,m=grok("123","%{INT:x:float}");printf("%T %T %T",a["x"],b["x"],c["x"])`,
		`a,k=grok("123","%{MY}",{"MY":"%{INT:x:int}"});b,l=grok("123","%{MY}",{"MY":"%{INT:x}"});c,m=grok("123","%{MY}",{"MY":"%{INT:x:float}"});printf("%T %T %T",a["x"],b["x"],c["x"])`,
		`a,k=grok("123-456","%{A:a:int}-%{B:b}",{"A":"[0-9]+","B":"[0-9]+"});b,l=grok("123-456","%{A:a:int}-%{B:b}",{"B":"[0-9]+","A":"[0-9]+"});printf("%v %v",a,b)`,
		`v=dql("M::cpu limit 3 slimit 3",workspace_uuid="abc");printf("%v",v)`,
		`r={"series":[[{"columns":{"a":true,"b":12,"c":1.25,"d":"abc","e":[1],"f":{"k":2}}}]]};for key in ["a","b","c","d","e","f"] {v=dql_series_first(r,key);printf("%v",v)}`,
		`sql_cover("SELECT * FROM users WHERE id = 42 AND name = 'alice'")`,
		`sql_cover("SELECT * FROM paths WHERE p = 'C:\\\\temp\\\\' AND n = 1")`,
		`sql_cover("SELECT * FROM notes WHERE body = 'it\\'s ok'")`,
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				result := compareEngines(t, src)
				require.Empty(t, result.CompileErr)
				require.Empty(t, result.RunErr)
			})
		})
	}
}

func TestVMOracleSeriesFirst(t *testing.T) {
	for i, series := range []string{
		`{}`,
		`{"series":[[{"columns":{"time":1}},{"columns":{"host":"later-host"}}]]}`,
		`{"series":[[{"columns":{"host":nil}}]]}`,
		`{"series":[["bad-point"],[{"columns":{"host":"later"}}]]}`,
		`{"series":[[],[{"tags":{"host":"h"}}]]}`,
		`{"series":[[{"columns":{"host":"col"},"tags":{"host":"tag"}}],[{"tags":{"host":"tag"}}]]}`,
		`{"series":[[{"columns":{"time":1},"tags":{"host":"tag"}}]]}`,
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			result := compareEngines(t, `r=`+series+`;v=dql_series_first(r,"host");all=dql_series_get(r,"host");printf("%v %v",v,all)`)
			require.Empty(t, result.CompileErr)
			require.Empty(t, result.RunErr)
		})
	}
}

func TestVMRegistryOverride(t *testing.T) {
	cache := NewProgramCache(4)
	custom := maps.Clone(funcs.Funcs)
	for _, val := range []int64{9, 17} {
		custom["len"] = &runtimev2.Fn{CallCheck: funcs.FnLenCheck, Call: func(ctx *runtimev2.Task, _ *ast.CallExpr) *errchain.PlError {
			ctx.Regs.ReturnAppend(runtimev2.V{T: ast.Int, V: val})
			return nil
		}}
		var out bytes.Buffer
		require.NoError(t, Run("override", `n=len("a");printf("%d",n)`, WithFuncs(custom), WithProgramCache(cache), WithStdout(&out)))
		require.Equal(t, fmt.Sprint(val), out.String())
	}
	require.Equal(t, 2, cache.Len())
}

const cidrScoringWaveRule = `
fn score_cidr(ip str, a int, b int, c int, d int, n int) -> int {
    sum = 0
    i = 0
    while i < n {
        ok = cidr(ip, "10.0.0.0/8")
        inv = (a * b + c * d) * (a + b) - (c - d) * (a * 3 + b * 2)
        if ok {
            sum = sum + inv + i * 3 - 1
        }
        i = i + 1
    }
    return sum
}
res = score_cidr("10.1.2.3", 7, 11, 13, 17, 128)
printf("%d", res)
`

const cidrScoringLegacyEquivRule = `
ip = "10.1.2.3"
a = 7
b = 11
c = 13
d = 17
n = 128
sum = 0
for i = 0; i < n; i += 1 {
    ok = cidr(ip, "10.0.0.0/8")
    inv = (a * b + c * d) * (a + b) - (c - d) * (a * 3 + b * 2)
    if ok {
        sum = sum + inv + i * 3 - 1
    }
}
printf("%d", sum)
`

func TestVMNoLocalMutationScoringLoopSSA(t *testing.T) {
	// 1. Audit Arbiter registry NoLocalMutation flags: all 40 Tier-1 Invoke builtins
	//    must be true; all 4 Tier-2 RawInvoke builtins and custom overrides must be false.
	reg := funcs.BuildArbiterVMRegistry(funcs.Funcs)
	tier1Count := 0
	tier2Count := 0
	for name := range funcs.Funcs {
		spec, ok := reg.Lookup(name)
		require.True(t, ok, name)
		if spec.Invoke != nil && spec.RawInvoke == nil {
			require.True(t, spec.NoLocalMutation, "Arbiter Tier-1 builtin %q should have NoLocalMutation=true", name)
			tier1Count++
		} else {
			require.False(t, spec.NoLocalMutation, "Arbiter Tier-2 builtin %q must keep NoLocalMutation=false", name)
			tier2Count++
		}
	}
	require.Equal(t, 40, tier1Count)
	require.Equal(t, 4, tier2Count)

	custom := maps.Clone(funcs.Funcs)
	custom["cidr"] = &runtimev2.Fn{
		CallCheck: funcs.FnCIDRCheck,
		Call:      funcs.FnCIDR,
	}
	customReg := funcs.BuildArbiterVMRegistry(custom)
	customSpec, ok := customReg.Lookup("cidr")
	require.True(t, ok)
	require.False(t, customSpec.NoLocalMutation, "caller-overridden builtin must keep NoLocalMutation=false")

	// 2. Verify cidr() inside a while i < n scoring loop unlocks LICM, CMP_LT_INT_JF,
	//    ADD_INT, MUL_INT, and eliminates return CHECK_TYPE with zero clobber barriers.
	compiled, err := Compile("cidr_score.p", cidrScoringWaveRule, WithEngineVM(), WithWave1())
	require.NoError(t, err)
	prog := compiled.script.Program
	require.NotNil(t, prog)

	ssaText := prog.DisassembleSSA()
	disasm := prog.Disassemble()
	fn1Idx := strings.Index(ssaText, `ssa fn #1 "score_cidr"`)
	require.GreaterOrEqual(t, fn1Idx, 0, "missing score_cidr in SSA dump:\n%s", ssaText)
	fn1SSA := ssaText[fn1Idx:]
	require.NotContains(t, fn1SSA, "; clob=[", "cidr() must not emit local ClobDefs:\n%s", fn1SSA)
	require.Contains(t, fn1SSA, "LICM(", "expected LICM pass on score_cidr:\n%s", fn1SSA)
	require.Contains(t, disasm, "CMP_LT_INT_JF", "expected CMP_LT_INT_JF:\n%s", disasm)
	require.Contains(t, disasm, "ADD_INT", "expected ADD_INT:\n%s", disasm)
	require.Contains(t, disasm, "MUL_INT", "expected MUL_INT:\n%s", disasm)

	// 3. Exact 0-diff parity between Wave 1 VM scoring loop, Legacy-syntax VM, and Legacy AST engine.
	legOut := observe(cidrScoringLegacyEquivRule, WithEngineLegacy())
	require.Empty(t, legOut.CompileErr+legOut.RunErr)
	vmLegacySyntaxOut := compareEngines(t, cidrScoringLegacyEquivRule)
	require.Equal(t, legOut, vmLegacySyntaxOut)

	var waveBuf bytes.Buffer
	require.NoError(t, compiled.Run(WithStdout(&waveBuf)))
	require.Equal(t, legOut.Stdout, waveBuf.String())

	// 4. Container-mutating NoLocalMutation builtin (delete) inside loop preserves Legacy/VM parity.
	deleteLoopRule := `
m = {"a": 10, "b": 20, "c": 30}
keys = ["a", "b", "c"]
sum = 0
for i = 0; i < 3; i += 1 {
    k = keys[i]
    if cidr("10.1.2.3", "10.0.0.0/8") {
        sum = sum + len(m) * 100 + m[k]
        delete(m, k)
    }
}
printf("%d:%d", sum, len(m))
`
	delOut := compareEngines(t, deleteLoopRule)
	require.Empty(t, delOut.CompileErr+delOut.RunErr)
	require.Equal(t, "660:0", delOut.Stdout)
}
