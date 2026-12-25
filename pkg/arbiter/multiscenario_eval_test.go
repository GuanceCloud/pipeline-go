// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package arbiter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp"
	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp/testserver"
	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/request"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func buildAuthSIEMDQLPayload(rowsPerSeries int) []byte {
	type seriesObj struct {
		Name    string            `json:"name"`
		Tags    map[string]string `json:"tags"`
		Columns []string          `json:"columns"`
		Values  [][]any           `json:"values"`
	}
	type contentObj struct {
		Series []seriesObj `json:"Series"`
	}
	makeRows := func(host string, externalFail bool) [][]any {
		rows := make([][]any, 0, rowsPerSeries)
		for i := 0; i < rowsPerSeries; i++ {
			ts := int64(1744866100000 + i*1000)
			var msg string
			if externalFail && i%3 == 0 {
				msg = fmt.Sprintf(`{"raw":"SSH_FAIL user=root ip=114.114.114.114 code=401","xml":"<evt><sev>high</sev></evt>","host":"%s"}`, host)
			} else if i%3 == 1 {
				msg = fmt.Sprintf(`{"raw":"SSH_FAIL user=ops ip=10.0.1.%d code=403","xml":"<evt><sev>low</sev></evt>","host":"%s"}`, (i%200)+1, host)
			} else {
				msg = fmt.Sprintf(`{"raw":"SSH_OK user=alice ip=192.168.1.%d code=200","xml":"<evt><sev>info</sev></evt>","host":"%s"}`, (i%200)+1, host)
			}
			rows = append(rows, []any{ts, msg})
		}
		return rows
	}
	payload := map[string]any{
		"content": []contentObj{
			{
				Series: []seriesObj{
					{
						Name:    "auth_logs",
						Tags:    map[string]string{"host": "edge-gw-01", "env": "prod"},
						Columns: []string{"time", "message"},
						Values:  makeRows("edge-gw-01", true),
					},
					{
						Name:    "auth_logs",
						Tags:    map[string]string{"host": "internal-02", "env": "prod"},
						Columns: []string{"time", "message"},
						Values:  makeRows("internal-02", false),
					},
				},
			},
		},
	}
	b, _ := json.Marshal(payload)
	return b
}

const evalMultiStepSIEMRule = `
r = dql("L::auth_logs", limit=500)
primary_host = dql_series_first(r, "host")
series_msgs = dql_series_get(r, "message")

ext_fails = 0
int_fails = 0
high_xml = 0
actors = []

for group in series_msgs {
	for msg in group {
		if !valid_json(msg) {
			continue
		}
		raw, ok_raw = gjson(msg, "raw")
		if !ok_raw {
			continue
		}
		parsed, matched = grok(
			raw,
			"%{AUTH_ACT:action} user=%{WORD:user} ip=%{IP:src_ip} code=%{INT:code:int}",
			extra_patterns={"AUTH_ACT": "SSH_[A-Z]+"},
		)
		if !matched {
			continue
		}
		if parsed["action"] == "SSH_FAIL" && parsed["code"] >= 400 {
			ip = parsed["src_ip"]
			if cidr(ip, "10.0.0.0/8") || cidr(ip, "192.168.0.0/16") {
				int_fails += 1
			} else {
				ext_fails += 1
				geo = geoip(ip)
				norm_user, _ = replace(parsed["user"], "^root$", "privileged_root")
				actors = append(actors, str_join([norm_user, geo["country"]], "@"))
			}
			xml_doc, ok_xml = gjson(msg, "xml")
			if ok_xml {
				sev, found = xml_query(xml_doc, "/evt/sev")
				if found && sev == "high" {
					high_xml += 1
				}
			}
		}
	}
}

summary = str_join(actors, ",")
encoded = b64enc(summary)
decoded, dec_ok = b64dec(encoded)
digest = hash(decoded, "sha256")

if ext_fails > 0 {
	trigger(
		ext_fails,
		"critical",
		dimension_tags={"host": primary_host, "high_xml": high_xml},
		related_data={"int_fails": int_fails, "dec_ok": dec_ok, "digest": digest},
	)
	push_log({"fields": {"host": primary_host, "ext_fails": ext_fails, "int_fails": int_fails}}, index="siem_alerts")
}
printf("%s|%d|%d|%d|%v|%s", primary_host, ext_fails, int_fails, high_xml, dec_ok, decoded)
`

const evalWave1SIEMRule = `
fn classify_fail(ip str, code int, threshold int = 400) -> str {
	if code < threshold {
		return "ignore"
	}
	if cidr(ip, "10.0.0.0/8") || cidr(ip, "192.168.0.0/16") {
		return "internal"
	}
	return "external"
}

r = dql("L::auth_logs", limit=500)
primary_host = dql_series_first(r, "host") ?? "unknown"
series_msgs = dql_series_get(r, "message")

ext_fails = 0
int_fails = 0
for _, group in series_msgs {
	for _, msg in group {
		if !valid_json(msg) {
			continue
		}
		raw, ok = gjson(msg, "raw")
		if !ok {
			continue
		}
		m, parsed = grok(raw, "%{WORD:action} user=%{WORD:user} ip=%{IP:ip} code=%{INT:code:int}")
		if !parsed || m["action"] not in ["SSH_FAIL"] {
			continue
		}
		kind = classify_fail(m["ip"], m["code"])
		if kind == "external" {
			ext_fails += 1
		} elif kind == "internal" {
			int_fails += 1
		}
	}
}

score = ext_fails * 3 + int_fails
while score < 10 {
	score += 1
}
trigger(score, "high", dimension_tags={"host": primary_host})
printf("%s:%d:%d:%d", primary_host, ext_fails, int_fails, score)
`

const evalWave1LegacyEquivRule = `
r = dql("L::auth_logs", limit=500)
primary_host = dql_series_first(r, "host")
if primary_host == nil {
	primary_host = "unknown"
}
series_msgs = dql_series_get(r, "message")

ext_fails = 0
int_fails = 0
for group in series_msgs {
	for msg in group {
		if !valid_json(msg) {
			continue
		}
		raw, ok = gjson(msg, "raw")
		if !ok {
			continue
		}
		m, parsed = grok(raw, "%{WORD:action} user=%{WORD:user} ip=%{IP:ip} code=%{INT:code:int}")
		if !parsed || !(m["action"] in ["SSH_FAIL"]) {
			continue
		}
		if m["code"] >= 400 {
			if cidr(m["ip"], "10.0.0.0/8") || cidr(m["ip"], "192.168.0.0/16") {
				int_fails += 1
			} else {
				ext_fails += 1
			}
		}
	}
}

score = ext_fails * 3 + int_fails
for ; score < 10; {
	score += 1
}
trigger(score, "high", dimension_tags={"host": primary_host})
printf("%s:%d:%d:%d", primary_host, ext_fails, int_fails, score)
`

func TestArbiterEval_S1_MultiStepDQLSeriesViewAndGrokParity(t *testing.T) {
	serveDQL(t, buildAuthSIEMDQLPayload(12))
	kodoCli := dql.NewDQLKodo("http://fixture.invalid", "ws-eval", nil)

	// Verify 4-way parity: {Legacy, VM} x {SeriesView, LegacyRows}.
	legView := observe(evalMultiStepSIEMRule, WithEngineLegacy(), WithDQLClient(kodoCli))
	vmView := observe(evalMultiStepSIEMRule, WithEngineVM(), WithDQLClient(kodoCli))
	legRows := observe(evalMultiStepSIEMRule, WithEngineLegacy(), WithDQLClient(rowsOnly{kodoCli}))
	vmRows := observe(evalMultiStepSIEMRule, WithEngineVM(), WithDQLClient(rowsOnly{kodoCli}))

	require.Empty(t, legView.CompileErr)
	require.Empty(t, legView.RunErr)
	require.Equal(t, legView, vmView, "Legacy vs VM parity on columnar SeriesView")
	require.Equal(t, legView, legRows, "SeriesView vs LegacyRows parity on Legacy")
	require.Equal(t, legView, vmRows, "SeriesView vs LegacyRows parity on VM")

	assert.Equal(t, "edge-gw-01|4|8|4|true|privileged_root@CN,privileged_root@CN,privileged_root@CN,privileged_root@CN", vmView.Stdout)
	require.Len(t, vmView.Triggers, 1)
	assert.Equal(t, "critical", vmView.Triggers[0].Status)
	assert.Equal(t, int64(4), vmView.Triggers[0].Result)
	require.Len(t, vmView.Logs, 2)
	assert.Equal(t, "siem_alerts", vmView.Logs[0])
}

func TestArbiterEval_S1_Wave1DetectionRuleParity(t *testing.T) {
	serveDQL(t, buildAuthSIEMDQLPayload(12))
	kodoCli := dql.NewDQLKodo("http://fixture.invalid", "ws-eval", nil)

	legacyRes := observe(evalWave1LegacyEquivRule, WithEngineLegacy(), WithDQLClient(kodoCli))
	require.Empty(t, legacyRes.CompileErr)
	require.Empty(t, legacyRes.RunErr)

	var out bytes.Buffer
	tr := trigger.NewTr()
	compiled, err := Compile("wave1_siem.p", evalWave1SIEMRule, WithEngineVM(), WithWave1())
	require.NoError(t, err)
	require.NoError(t, compiled.Run(WithStdout(&out), WithTrigger(tr), WithDQLClient(kodoCli)))

	assert.Equal(t, legacyRes.Stdout, out.String())
	assert.Equal(t, "edge-gw-01:4:8:20", out.String())
	assert.Equal(t, legacyRes.Triggers, tr.Result())
}

type evalErrGeoDB struct{}

func (evalErrGeoDB) Init(string, map[string]string) {}
func (evalErrGeoDB) Geo(string) (*ipdb.IPdbRecord, error) {
	return nil, errors.New("geo lookup failed")
}
func (evalErrGeoDB) GeoWithChecker(string, ipdb.CheckData) (*ipdb.IPdbRecord, error) {
	return nil, errors.New("geo lookup failed")
}
func (evalErrGeoDB) SearchIsp(string) string { return "" }

type evalNilRecordGeoDB struct{}

func (evalNilRecordGeoDB) Init(string, map[string]string)       {}
func (evalNilRecordGeoDB) Geo(string) (*ipdb.IPdbRecord, error) { return nil, nil }
func (evalNilRecordGeoDB) GeoWithChecker(string, ipdb.CheckData) (*ipdb.IPdbRecord, error) {
	return nil, nil
}
func (evalNilRecordGeoDB) SearchIsp(string) string { return "" }

func TestArbiterEval_S1_Tier1FastPathEdgeCaseParity(t *testing.T) {
	for i, src := range []string{
		`a = [1, 2]; b = a; c = append(a, 3, nil, "x"); printf("%v|%v|%v", a, b, c)`,
		`a = [1]; b = append(a); printf("%v", b)`,
		`m, _ = match("abc", "zzz"); b = append(m); j, _ = dump_json(b); printf("%s|%d|%s", j, len(b), value_type(b))`,
		`m, _ = match("abc", "zzz"); b = append(m, 1); j, _ = dump_json(b); printf("%s|%d|%s", j, len(b), value_type(b))`,
		`g1 = geoip(ip="114.114.114.114"); g2 = geoip("127.0.0.1"); printf("%s|%s", g1["country"], g2["isp"])`,
		`v, ok = xml_query(xpath="/root/item", input="<root><item>val</item></root>"); printf("%s:%v", v, ok)`,
		`v, ok = xml_query("<broken", "/root"); printf("[%s]:%v", v, ok)`,
	} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			got := compareEngines(t, src)
			require.Empty(t, got.CompileErr)
			require.Empty(t, got.RunErr)
		})
	}

	// Missing, typed-nil, erroring, and nil-record GeoIP DB parity.
	got := compareEngines(t, `g = geoip("1.2.3.4"); printf("%v", g)`, func(c *Config) {
		delete(c.Private, funcs.PGeoIPDB)
	})
	require.Empty(t, got.CompileErr)
	require.Empty(t, got.RunErr)
	assert.Equal(t, "{}", got.Stdout)

	got = compareEngines(t, `g = geoip("1.2.3.4"); j, _ = dump_json(g); printf("%s|%d|%s|%v", j, len(g), value_type(g), g["city"])`, func(c *Config) {
		c.Private[funcs.PGeoIPDB] = evalErrGeoDB{}
	})
	require.Empty(t, got.CompileErr)
	require.Empty(t, got.RunErr)
	assert.Equal(t, "null\n|0|map|<nil>", got.Stdout)

	got = compareEngines(t, `g = geoip("1.2.3.4"); j, _ = dump_json(g); printf("%s", j)`, func(c *Config) {
		c.Private[funcs.PGeoIPDB] = evalNilRecordGeoDB{}
	})
	require.Empty(t, got.CompileErr)
	require.Empty(t, got.RunErr)
	assert.Contains(t, got.Stdout, `"isp":"unknown"`)

	got = compareEngines(t, `g = geoip("1.2.3.4"); printf("%v", g)`, func(c *Config) {
		var typedNilDB *evalErrGeoDB
		c.Private[funcs.PGeoIPDB] = typedNilDB
	})
	require.Empty(t, got.CompileErr)
	require.Empty(t, got.RunErr)
	assert.Equal(t, "{}", got.Stdout)

	// Invalid arg types parity.
	for i, badSrc := range []string{
		`x = append("not_a_list", 1)`,
		`g = geoip(123)`,
		`v, ok = xml_query(123, "/a")`,
	} {
		t.Run("err_"+strconv.Itoa(i), func(t *testing.T) {
			res := compareEngines(t, badSrc)
			require.NotEmpty(t, res.CompileErr+res.RunErr)
		})
	}
}

// buildLargeStringExpr builds a Platypus expression that synthesizes a string
// of ~repeatCount * len(chunk) bytes without embedding a multi-megabyte literal
// in source code.
func buildLargeStringExpr(varName string, chunkSize, doubles int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s = \"%s\"\n", varName, strings.Repeat("a", chunkSize))
	for range doubles {
		fmt.Fprintf(&sb, "%s = %s + %s\n", varName, varName, varName)
	}
	return sb.String()
}

func TestArbiterEval_S2_AdversarialBuiltinDoSAndParity(t *testing.T) {
	t.Run("replace_expansion_bomb_rejected_both_engines", func(t *testing.T) {
		src := buildLargeStringExpr("repl", 1024, 7) + // 128 KiB replacement
			`src = "` + strings.Repeat("a", 150) + `"
out, ok = replace(src, "a", repl)
printf("%d:%v", len(out), ok)`
		for _, opt := range []struct {
			name string
			opt  Opt
		}{{"Legacy", WithEngineLegacy()}, {"VM", WithEngineVM()}} {
			t.Run(opt.name, func(t *testing.T) {
				start := time.Now()
				res := observe(src, opt.opt)
				assert.Less(t, time.Since(start), 3*time.Second)
				require.Empty(t, res.CompileErr)
				require.Contains(t, res.RunErr, "replace output exceeds max size")
			})
		}
	})

	t.Run("replace_zero_width_1byte_bypass_rejected_both_engines", func(t *testing.T) {
		// 1024 * 2^13 = 8 MiB; 8 MiB + 1 MiB = 9 MiB -> zero-width "" -> "X" expands to 18 MiB + 1 > 16 MiB.
		src := buildLargeStringExpr("base", 1024, 10) + // 1 MiB
			buildLargeStringExpr("src", 1024, 13) + // 8 MiB
			`src = src + base
out, ok = replace(src, "", "X")
printf("%d:%v", len(out), ok)`
		for _, opt := range []struct {
			name string
			opt  Opt
		}{{"Legacy", WithEngineLegacy()}, {"VM", WithEngineVM()}} {
			t.Run(opt.name, func(t *testing.T) {
				res := observe(src, opt.opt)
				require.Empty(t, res.CompileErr)
				require.Contains(t, res.RunErr, "replace output exceeds max size")
			})
		}
	})

	t.Run("replace_backref_bomb_rejected_both_engines", func(t *testing.T) {
		// 1 MiB matched by ".*" expanded 1000x via "$0" and brace-wrapped "${x$0$0...}"
		// -> 1 GiB > 16 MiB, rejected incrementally before allocating 1 GiB.
		for _, tc := range []struct {
			name string
			repl string
		}{
			{"direct_dollar_zero", strings.Repeat("$0", 1000)},
			{"brace_wrapped_bypass", "${x" + strings.Repeat("$0", 1000) + "}"},
		} {
			src := buildLargeStringExpr("src", 1024, 10) +
				`repl = "` + tc.repl + `"
out, ok = replace(src, ".*", repl)
printf("%d:%v", len(out), ok)`
			for _, opt := range []struct {
				name string
				opt  Opt
			}{{"Legacy", WithEngineLegacy()}, {"VM", WithEngineVM()}} {
				t.Run(tc.name+"_"+opt.name, func(t *testing.T) {
					start := time.Now()
					res := observe(src, opt.opt)
					assert.Less(t, time.Since(start), 3*time.Second)
					require.Empty(t, res.CompileErr)
					require.Contains(t, res.RunErr, "replace output exceeds max size")
				})
			}
		}
	})

	t.Run("b64enc_oversized_output_rejected_both_engines", func(t *testing.T) {
		// 1024 * 2^13 = 8 MiB; 8 MiB + 4 MiB + 1 MiB = 13 MiB -> EncodedLen > 17 MiB > 16 MiB.
		src := buildLargeStringExpr("m1", 1024, 10) +
			`m4 = m1 + m1 + m1 + m1
m13 = m4 + m4 + m4 + m1
out = b64enc(m13)
printf("%d", len(out))`
		for _, opt := range []struct {
			name string
			opt  Opt
		}{{"Legacy", WithEngineLegacy()}, {"VM", WithEngineVM()}} {
			t.Run(opt.name, func(t *testing.T) {
				res := observe(src, opt.opt)
				require.Empty(t, res.CompileErr)
				require.Contains(t, res.RunErr, "b64enc output exceeds max size")
			})
		}
	})

	t.Run("b64dec_oversized_output_rejected_both_engines", func(t *testing.T) {
		// 24 MiB of "AAAA" -> DecodedLen = 18 MiB > 16 MiB.
		src := buildLargeStringExpr("m8", 1024, 13) +
			`m24 = m8 + m8 + m8
out, ok = b64dec(m24)
printf("%d:%v", len(out), ok)`
		for _, opt := range []struct {
			name string
			opt  Opt
		}{{"Legacy", WithEngineLegacy()}, {"VM", WithEngineVM()}} {
			t.Run(opt.name, func(t *testing.T) {
				res := observe(src, opt.opt)
				require.Empty(t, res.CompileErr)
				require.Contains(t, res.RunErr, "b64dec output exceeds max size")
			})
		}
	})

	t.Run("xml_query_oversized_input_rejected_both_engines", func(t *testing.T) {
		// > 4 MiB XML document rejected before xmlquery.Parse.
		src := buildLargeStringExpr("m4", 1024, 12) +
			`doc = "<a><b>" + m4 + "x</b></a>"
out, ok = xml_query(doc, "/a/b")
printf("%d:%v", len(out), ok)`
		for _, opt := range []struct {
			name string
			opt  Opt
		}{{"Legacy", WithEngineLegacy()}, {"VM", WithEngineVM()}} {
			t.Run(opt.name, func(t *testing.T) {
				start := time.Now()
				res := observe(src, opt.opt)
				assert.Less(t, time.Since(start), 2*time.Second)
				require.Empty(t, res.CompileErr)
				require.Contains(t, res.RunErr, "xml_query input exceeds max size")
			})
		}
	})

	t.Run("str_join_amplification_and_huge_sep_parity", func(t *testing.T) {
		// Repeated 1 MiB strings totaling 17 MiB > 16 MiB.
		srcListBomb := buildLargeStringExpr("m1", 1024, 10) + `
items = []
for i = 0; i < 17; i += 1 {
	items = append(items, m1)
}
out = str_join(items, "")
printf("%d", len(out))`
		for _, opt := range []struct {
			name string
			opt  Opt
		}{{"Legacy", WithEngineLegacy()}, {"VM", WithEngineVM()}} {
			t.Run("list_bomb_"+opt.name, func(t *testing.T) {
				res := observe(srcListBomb, opt.opt)
				require.Empty(t, res.CompileErr)
				require.Contains(t, res.RunErr, "str_join output exceeds max size")
			})
		}

		// Two strings with > 16 MiB separator.
		srcSepBomb := buildLargeStringExpr("m8", 1024, 13) + `
sep = m8 + m8 + "x"
out = str_join(["", ""], sep)
printf("%d", len(out))`
		for _, opt := range []struct {
			name string
			opt  Opt
		}{{"Legacy", WithEngineLegacy()}, {"VM", WithEngineVM()}} {
			t.Run("sep_bomb_"+opt.name, func(t *testing.T) {
				res := observe(srcSepBomb, opt.opt)
				require.Empty(t, res.CompileErr)
				require.Contains(t, res.RunErr, "str_join output exceeds max size")
			})
		}

		// Single element with huge unused separator succeeds identically on both engines.
		srcSingleSafe := buildLargeStringExpr("m8", 1024, 13) + `
sep = m8 + m8 + "x"
out = str_join(["ok", 42], sep)
printf("%s", out)`
		got := compareEngines(t, srcSingleSafe)
		require.Empty(t, got.CompileErr)
		require.Empty(t, got.RunErr)
		assert.Equal(t, "ok", got.Stdout)
	})

	t.Run("grok_billion_laughs_and_wave1_bombs_rejected", func(t *testing.T) {
		var extraEntries []string
		extraEntries = append(extraEntries, `"P00": "abcdefgh"`)
		for i := 1; i <= 24; i++ {
			extraEntries = append(extraEntries, fmt.Sprintf(`"P%02d": "%%{P%02d}%%{P%02d}"`, i, i-1, i-1))
		}
		bombSrc := fmt.Sprintf(`m, ok = grok("abcdefgh", "%%{P24:x}", extra_patterns={%s})`, strings.Join(extraEntries, ", "))
		for _, opt := range []struct {
			name string
			opt  Opt
		}{{"Legacy", WithEngineLegacy()}, {"VM", WithEngineVM()}} {
			t.Run("grok_bomb_"+opt.name, func(t *testing.T) {
				start := time.Now()
				res := observe(bombSrc, opt.opt)
				assert.Less(t, time.Since(start), 2*time.Second)
				require.NotEmpty(t, res.CompileErr+res.RunErr)
			})
		}

		deepSrc := "x = " + strings.Repeat("(", 1200) + "1" + strings.Repeat(")", 1200)
		_, err := Compile("deep.p", deepSrc, WithEngineVM(), WithWave1())
		require.Error(t, err)

		var expDef strings.Builder
		expDef.WriteString("fn f0(a = 1) { return a }\n")
		for i := 1; i <= 22; i++ {
			fmt.Fprintf(&expDef, "fn f%d(a = f%d() + f%d()) { return a }\n", i, i-1, i-1)
		}
		expDef.WriteString("x = f22()\n")
		start := time.Now()
		_, err = Compile("expdef.p", expDef.String(), WithEngineVM(), WithWave1())
		assert.Less(t, time.Since(start), 2*time.Second)
		require.Error(t, err)
	})

	t.Run("logical_non_bool_lhs_no_side_effect_parity", func(t *testing.T) {
		// Verify aligned platypus runtimev2 & VM short-circuit fail-fast parity:
		// `1 && side_effect()` must fail on LHS without invoking trigger/printf.
		src := `
r = 1 && valid_json("{}")
trigger(1, "should_not_fire")
`
		res := compareEngines(t, src)
		require.Empty(t, res.CompileErr)
		require.Contains(t, res.RunErr, "unsupported operand type for &&: int")
		assert.Empty(t, res.Triggers)
	})
}

type evalPipeListener struct {
	once  sync.Once
	conns chan net.Conn
	done  chan struct{}
}

func (l *evalPipeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 20), Port: 80}
}
func (l *evalPipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}
func (l *evalPipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *evalPipeListener) dial(ctx context.Context) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-ctx.Done():
	case <-l.done:
	}
	_ = client.Close()
	_ = server.Close()
	return nil, net.ErrClosed
}

func TestArbiterEval_S3_HTTPRequestSchemeRedirectAndSSRF(t *testing.T) {
	defer request.SetTransport(nil)

	t.Run("scheme_and_redirect_bounds_e2e_parity", func(t *testing.T) {
		request.SetTransport(nil)
		baseURL := testserver.Serve(t, arbiterhttp.RequestTransport.Load(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ok":
				_, _ = io.WriteString(w, "ok-body")
			case "/redir-ok":
				http.Redirect(w, r, "/ok", http.StatusFound)
			case "/redir-file":
				http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
			case "/redir-loop":
				http.Redirect(w, r, "/redir-loop", http.StatusFound)
			}
		}))

		httpCli := request.NewHTTPClient(2 * time.Second)
		src := fmt.Sprintf(`
r_file = http_request("GET", "file:///etc/passwd")
r_gopher = http_request("GET", "gopher://127.0.0.1:6379/")
r_rfile = http_request("GET", "%s/redir-file")
r_loop = http_request("GET", "%s/redir-loop")
r_ok = http_request("GET", "%s/redir-ok")
printf("file=%%v|gopher=%%v|rfile=%%v|loop=%%v|ok=%%v:%%s",
	r_file["error"] != nil,
	r_gopher["error"] != nil,
	r_rfile["error"] != nil,
	r_loop["error"] != nil,
	r_ok["status_code"],
	r_ok["body"],
)
`, baseURL, baseURL, baseURL)

		got := compareEngines(t, src, WithHTTPClient(httpCli))
		require.Empty(t, got.CompileErr)
		require.Empty(t, got.RunErr)
		assert.Equal(t, "file=true|gopher=true|rfile=true|loop=true|ok=200:ok-body", got.Stdout)
	})

	t.Run("ssrf_redirect_blocked_e2e_parity", func(t *testing.T) {
		ln := &evalPipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
		srv := &httptest.Server{
			Listener: ln,
			Config: &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/ssrf":
						http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
					case "/ok":
						_, _ = io.WriteString(w, "public-ok")
					}
				}),
			},
		}
		srv.Start()
		t.Cleanup(srv.Close)

		hf := request.NewHostFilter(request.PrivateCIDRs(), nil, nil, nil, 0, 0)
		hf.SetLookupIP(func(_ context.Context, _, host string) ([]net.IP, error) {
			if host == "public.example.test" {
				return []net.IP{net.ParseIP("192.0.2.20")}, nil
			}
			return nil, fmt.Errorf("unexpected lookup %q", host)
		})
		dialer := request.NewFilteringDialer(hf)
		// Route validated public IP traffic to the in-memory fixture server without real sockets.
		tp := arbiterhttp.NewTransport()
		tp.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if blocked, bErr := hf.IsBlocked(host); blocked {
				return nil, bErr
			}
			if host == "public.example.test" {
				return ln.dial(ctx)
			}
			return dialer.DialContext(ctx, network, addr)
		}
		if old := arbiterhttp.RequestTransport.Swap(tp); old != nil {
			old.CloseIdleConnections()
		}

		httpCli := request.NewHTTPClient(2 * time.Second)
		src := `
r_direct = http_request("GET", "http://127.0.0.1/admin")
r_ssrf = http_request("GET", "http://public.example.test/ssrf")
r_ok = http_request("GET", "http://public.example.test/ok")
printf("direct=%v|ssrf=%v|ok=%v:%s",
	r_direct["error"] != nil,
	r_ssrf["error"] != nil,
	r_ok["status_code"],
	r_ok["body"],
)
`
		got := compareEngines(t, src, WithHTTPClient(httpCli))
		require.Empty(t, got.CompileErr)
		require.Empty(t, got.RunErr)
		assert.Equal(t, "direct=true|ssrf=true|ok=200:public-ok", got.Stdout)
	})
}

func TestArbiterEval_S4_ConcurrentProgramCacheAndPatternStorm(t *testing.T) {
	t.Run("program_cache_cold_compile_singleflight_coalescing", func(t *testing.T) {
		cache := NewProgramCache(16)
		var compiles atomic.Int64

		customFuncs := maps.Clone(funcs.Funcs)
		customFuncs["probe"] = &runtimev2.Fn{
			CallCheck: func(_ *runtimev2.Task, _ *ast.CallExpr) *errchain.PlError {
				compiles.Add(1)
				time.Sleep(15 * time.Millisecond)
				return nil
			},
			Call: func(ctx *runtimev2.Task, _ *ast.CallExpr) *errchain.PlError {
				ctx.Regs.ReturnAppend(runtimev2.V{V: "ok", T: ast.String})
				return nil
			},
		}

		const src = `v = probe(); printf("%s", v)`
		const workers = 32
		gate := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-gate
				var out bytes.Buffer
				err := Run("herd.p", src,
					WithEngineVM(),
					WithFuncs(customFuncs),
					WithProgramCache(cache),
					WithStdout(&out),
				)
				if err != nil {
					errCh <- err
					return
				}
				if out.String() != "ok" {
					errCh <- fmt.Errorf("unexpected output %q", out.String())
				}
			}()
		}
		close(gate)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			require.NoError(t, err)
		}
		assert.Equal(t, int64(1), compiles.Load(), "cold-compile thundering herd must coalesce to 1 compilation")
		assert.Equal(t, 1, cache.Len())
	})

	t.Run("program_cache_singleflight_panic_and_clear_mid_compile", func(t *testing.T) {
		// 1. Panic in CallCheck while 15 waiters are queued on the same key:
		// leader panics cleanly, waiters receive an error without hanging, and a
		// subsequent healthy compilation succeeds.
		cache := NewProgramCache(8)
		var shouldPanic atomic.Bool
		shouldPanic.Store(true)
		entered := make(chan struct{}, 1)
		release := make(chan struct{})

		panicFuncs := maps.Clone(funcs.Funcs)
		panicFuncs["boom"] = &runtimev2.Fn{
			CallCheck: func(_ *runtimev2.Task, _ *ast.CallExpr) *errchain.PlError {
				if shouldPanic.Load() {
					select {
					case entered <- struct{}{}:
					default:
					}
					<-release
					panic("synthetic compile panic")
				}
				return nil
			},
			Call: func(ctx *runtimev2.Task, _ *ast.CallExpr) *errchain.PlError {
				ctx.Regs.ReturnAppend(runtimev2.V{V: "recovered", T: ast.String})
				return nil
			},
		}

		const workers = 16
		var (
			wg        sync.WaitGroup
			panicked  atomic.Int64
			errored   atomic.Int64
			succeeded atomic.Int64
		)
		const panicSrc = `v = boom(); printf("%s", v)`
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil {
						panicked.Add(1)
					}
				}()
				err := Run("panic.p", panicSrc,
					WithEngineVM(),
					WithFuncs(panicFuncs),
					WithProgramCache(cache),
					WithStdout(io.Discard),
				)
				if err != nil {
					errored.Add(1)
				} else {
					succeeded.Add(1)
				}
			}()
		}
		<-entered
		time.Sleep(15 * time.Millisecond) // allow waiters to queue on inflight
		close(release)
		wg.Wait()

		assert.GreaterOrEqual(t, panicked.Load(), int64(1))
		assert.Equal(t, int64(workers), panicked.Load()+errored.Load())
		assert.Zero(t, succeeded.Load())
		assert.Zero(t, cache.Len())

		// Subsequent compile after panic must succeed and populate cache.
		shouldPanic.Store(false)
		var out bytes.Buffer
		require.NoError(t, Run("panic.p", panicSrc,
			WithEngineVM(),
			WithFuncs(panicFuncs),
			WithProgramCache(cache),
			WithStdout(&out),
		))
		assert.Equal(t, "recovered", out.String())
		assert.Equal(t, 1, cache.Len())

		// 2. Clear() called mid-compile must keep the cleared cache empty even
		// after the in-flight compilation completes.
		cache2 := NewProgramCache(8)
		inCompile := make(chan struct{})
		finishCompile := make(chan struct{})
		clearFuncs := maps.Clone(funcs.Funcs)
		clearFuncs["slow_check"] = &runtimev2.Fn{
			CallCheck: func(_ *runtimev2.Task, _ *ast.CallExpr) *errchain.PlError {
				close(inCompile)
				<-finishCompile
				return nil
			},
			Call: func(ctx *runtimev2.Task, _ *ast.CallExpr) *errchain.PlError {
				ctx.Regs.ReturnAppend(runtimev2.V{V: "ok", T: ast.String})
				return nil
			},
		}
		doneRun := make(chan error, 1)
		go func() {
			doneRun <- Run("clear.p", `v = slow_check(); printf("%s", v)`,
				WithEngineVM(),
				WithFuncs(clearFuncs),
				WithProgramCache(cache2),
				WithStdout(io.Discard),
			)
		}()
		<-inCompile
		cache2.Clear()
		close(finishCompile)
		require.NoError(t, <-doneRun)
		assert.Equal(t, 0, cache2.Len(), "compilation started before Clear() must not repopulate cleared cache")
	})

	t.Run("program_cache_and_sharded_lru_concurrent_churn_race", func(t *testing.T) {
		cache := NewProgramCache(8)
		const workers = 16
		const iters = 30
		var wg sync.WaitGroup
		errCh := make(chan error, workers*iters)

		for g := 0; g < workers; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; i < iters; i++ {
					patID := (id + i) % 12
					script := fmt.Sprintf(`
m, ok = grok("code=%d host=web-%d", "code=%%{INT:code:int} host=%%{DATA:host}")
r, rok = replace("val_%d_end", "val_([0-9]+)_end", "v${1}")
ms, mok = match("item-%d", "item-([0-9]+)", 1)
printf("%%v:%%v:%%s:%%v:%%s", ok, m["code"], r, rok && mok, ms[0][1])
`, patID, id, patID, patID)
					var out bytes.Buffer
					engineOpt := WithEngineVM()
					if (id+i)%3 == 0 {
						engineOpt = WithEngineLegacy()
					}
					if i == 15 && id%4 == 0 {
						cache.Clear()
					}
					err := Run("storm_"+strconv.Itoa(patID)+".p", script,
						engineOpt,
						WithProgramCache(cache),
						WithStdout(&out),
					)
					if err != nil {
						errCh <- err
						continue
					}
					want := fmt.Sprintf("true:%d:v%d:true:%d", patID, patID, patID)
					if out.String() != want {
						errCh <- fmt.Errorf("got %q want %q", out.String(), want)
					}
				}
			}(g)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			require.NoError(t, err)
		}
		assert.LessOrEqual(t, cache.Len(), 8)
	})
}

func BenchmarkArbiterEval_S1_MultiStepDQLGrok(b *testing.B) {
	serveDQL(b, buildAuthSIEMDQLPayload(120))
	kodoCli := dql.NewDQLKodo("http://fixture.invalid", "ws-bench", nil)

	for _, tc := range []struct {
		name   string
		engine Opt
		client dql.DQL
	}{
		{"LegacyRows", WithEngineLegacy(), rowsOnly{kodoCli}},
		{"LegacyView", WithEngineLegacy(), kodoCli},
		{"VMView", WithEngineVM(), kodoCli},
	} {
		b.Run(tc.name, func(b *testing.B) {
			compiled, err := Compile("siem_eval.p", evalMultiStepSIEMRule, tc.engine)
			if err != nil {
				b.Fatal(err)
			}
			opts := []Opt{
				WithStdout(io.Discard),
				WithDQLClient(tc.client),
				WithLogWriter(&logWriter{}),
				func(c *Config) {
					c.Private[funcs.PGeoIPDB] = fixture{}
					WithTrigger(trigger.NewTr())(c)
				},
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if err := compiled.Run(opts...); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkArbiterEval_S1_Wave1Detection(b *testing.B) {
	serveDQL(b, buildAuthSIEMDQLPayload(120))
	kodoCli := dql.NewDQLKodo("http://fixture.invalid", "ws-bench", nil)

	for _, tc := range []struct {
		name string
		src  string
		opts []Opt
	}{
		{"LegacyEquiv_View", evalWave1LegacyEquivRule, []Opt{WithEngineLegacy()}},
		{"VM_Wave1_View", evalWave1SIEMRule, []Opt{WithEngineVM(), WithWave1()}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			compiled, err := Compile("wave1_bench.p", tc.src, tc.opts...)
			if err != nil {
				b.Fatal(err)
			}
			runOpts := []Opt{
				WithStdout(io.Discard),
				WithDQLClient(kodoCli),
				func(c *Config) { WithTrigger(trigger.NewTr())(c) },
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if err := compiled.Run(runOpts...); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkArbiterEval_S4_ParallelCachedRun(b *testing.B) {
	cache := NewProgramCache(32)
	const src = `
m, ok = grok("code=401 ip=10.1.2.3", "code=%{INT:code:int} ip=%{IP:ip}")
if ok && cidr(m["ip"], "10.0.0.0/8") {
	r, _ = replace("deny_root", "root", "admin")
	_ = b64enc(r)
}
`
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := Run("par.p", src, WithEngineVM(), WithProgramCache(cache), WithStdout(io.Discard)); err != nil {
				b.Fatal(err)
			}
		}
	})
}
