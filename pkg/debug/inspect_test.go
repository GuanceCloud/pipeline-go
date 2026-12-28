// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInspectPipeline_ValidAndMetadata(t *testing.T) {
	src := `# Pipeline script with real Guance Cloud builtins
if grok(_, "^%{IPV4:client_ip} %{WORD:method} %{INT:status:int}$") {
    add_key(level, "info")
    set_tag(service, "edge-gw")
    user_agent(ua, prefix="ua_")
    kv_split(attrs, include_keys=["env"])
    pt_kvs_set("processed", true)
}
# Constant folding opportunity for optimizer
x = 10 + 20 + 30
add_key(const_sum, x)
`
	rep := InspectPipeline(InspectRequest{
		Name:   "access.p",
		Script: src,
	})

	require.True(t, rep.OK, "expected OK, diagnostics: %+v", rep.Diagnostics)
	assert.Equal(t, "pipeline", rep.Profile)
	assert.Equal(t, 1, rep.MinLanguageABI)
	assert.Empty(t, rep.Diagnostics)
	assert.NotEmpty(t, rep.Effects)
	assert.Contains(t, rep.InputKeys, "message")
	assert.NotEmpty(t, rep.OutputKeys)
	assert.NotEmpty(t, rep.DisasmNoOpt)
	assert.NotEmpty(t, rep.DisasmOpt)
	assert.Greater(t, rep.InstCountNoOpt, 0)
	assert.Greater(t, rep.InstCountOpt, 0)
	assert.GreaterOrEqual(t, rep.InstCountNoOpt, rep.InstCountOpt)
	assert.NotEmpty(t, rep.SSAIR)
	assert.Contains(t, rep.SSAIR, "SSA Program:")

	// Anchored IPV4 grok audit should be valid and low risk.
	require.Len(t, rep.GrokAudit, 1)
	g := rep.GrokAudit[0]
	assert.True(t, g.Valid)
	assert.Equal(t, 2, g.Line)
	assert.Greater(t, g.Col, 0)
	assert.True(t, g.AnchoredStart)
	assert.Equal(t, 0, g.WildcardCount)
	assert.Greater(t, g.NumInst, 0)
	assert.Greater(t, g.MaxBitStateInputBytes, 0)
	assert.Equal(t, "low", g.Risk)
	assert.ElementsMatch(t, []string{"client_ip", "method", "status"}, g.MatchNames)
	assert.Equal(t, "int", g.TypedVars["status"])

	// Report must serialize cleanly to JSON.
	raw, err := json.Marshal(rep)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"grok_audit"`)
}

func TestInspectPipeline_Wave1MinLanguageABI(t *testing.T) {
	src := `fn double(n int) -> int {
    return n * 2
}
v = latency ?? 10
add_key(doubled, double(v))
`
	rep := InspectPipeline(InspectRequest{Script: src})
	require.True(t, rep.OK, "diagnostics: %+v", rep.Diagnostics)
	assert.Equal(t, 2, rep.MinLanguageABI)

	// Reject Wave 1 when wave1=false (Legacy ABI).
	wave1False := false
	repLegacy := InspectPipeline(InspectRequest{
		Script: src,
		Wave1:  &wave1False,
	})
	assert.False(t, repLegacy.OK)
	require.NotEmpty(t, repLegacy.Diagnostics)
	assert.Equal(t, "parser", repLegacy.Diagnostics[0].Source)
}

func TestInspectPipeline_MultiErrorSyntaxDiagnostics(t *testing.T) {
	src := `a = 10 +
if status == 500 {
    add_key(level, "error"
}
b = * 42
`
	wave1False := false
	rep := InspectPipeline(InspectRequest{
		Name:   "broken.p",
		Script: src,
		Wave1:  &wave1False,
	})
	assert.False(t, rep.OK)
	require.GreaterOrEqual(t, len(rep.Diagnostics), 2, "expected multi-error RD parser recovery, got %+v", rep.Diagnostics)
	for _, d := range rep.Diagnostics {
		assert.Equal(t, "parser", d.Source)
		assert.Greater(t, d.Line, 0)
		assert.NotEmpty(t, d.Message)
	}
}

func TestInspectPipeline_CompileErrorUnknownBuiltin(t *testing.T) {
	rep := InspectPipeline(InspectRequest{
		Script: `not_a_real_builtin(1, 2)`,
	})
	assert.False(t, rep.OK)
	require.Len(t, rep.Diagnostics, 1)
	assert.Equal(t, "compiler", rep.Diagnostics[0].Source)
	assert.Equal(t, 1, rep.Diagnostics[0].Line)
}

func TestInspectPipeline_CompanionScriptsUse(t *testing.T) {
	rep := InspectPipeline(InspectRequest{
		Name:   "main.p",
		Script: `use("child.p")`,
		Scripts: map[string]string{
			"child.p": `add_key(from_child, "ok")`,
		},
	})
	require.True(t, rep.OK, "diagnostics: %+v", rep.Diagnostics)
	assert.Contains(t, rep.OutputKeys, "from_child")
}

func TestInspectPipeline_GrokAudit_HighRiskAndAddPattern(t *testing.T) {
	src := `add_pattern("REQ_ID", "req-[a-z0-9]+")
add_pattern("COMPOSITE", "%{REQ_ID:req_id}:%{IPV6:src_ip}")

# Line 5: Unanchored IPV6 + multiple DATA wildcards -> high/critical NFA risk!
if grok(_, "%{COMPOSITE} %{DATA:a} %{DATA:b} %{DATA:c}") {
    add_key(bad_match, true)
}

if true {
    # Scoped inner add_pattern
    add_pattern("INNER_ONLY", "[A-Z]{3}")
    grok(_, "^%{INNER_ONLY:code}$")
}

# Line 16: INNER_ONLY is out of scope here, should report compile_error in Grok audit
grok(_, "^%{INNER_ONLY:leaked}$")
`
	rep := InspectPipeline(InspectRequest{
		Name:   "grok_audit.p",
		Script: src,
	})
	// Script itself fails compile because INNER_ONLY is out of scope on line 16,
	// yet static Grok audit still runs on all parsed grok() calls!
	assert.False(t, rep.OK)
	require.Len(t, rep.GrokAudit, 3)

	// Entry 0: high-risk unanchored IPV6 + DATA wildcards
	g0 := rep.GrokAudit[0]
	assert.True(t, g0.Valid, "compile_error: %s", g0.CompileError)
	assert.Equal(t, 5, g0.Line)
	assert.Greater(t, g0.Col, 0)
	assert.False(t, g0.AnchoredStart)
	assert.GreaterOrEqual(t, g0.WildcardCount, 3)
	assert.Greater(t, g0.NumInst, 100)
	assert.Greater(t, g0.MaxBitStateInputBytes, 0)
	assert.Contains(t, []string{"high", "critical"}, g0.Risk, "expected high/critical risk, got %+v", g0)
	assert.NotEmpty(t, g0.Warnings)
	assert.NotEmpty(t, g0.Suggestions)
	assert.Contains(t, g0.MatchNames, "req_id")
	assert.Contains(t, g0.MatchNames, "src_ip")

	// Entry 1: valid scoped INNER_ONLY, anchored -> low risk
	g1 := rep.GrokAudit[1]
	assert.True(t, g1.Valid, "compile_error: %s", g1.CompileError)
	assert.Equal(t, 12, g1.Line)
	assert.True(t, g1.AnchoredStart)
	assert.Equal(t, "low", g1.Risk)

	// Entry 2: out-of-scope INNER_ONLY -> invalid pattern error
	g2 := rep.GrokAudit[2]
	assert.False(t, g2.Valid)
	assert.Equal(t, 16, g2.Line)
	assert.NotEmpty(t, g2.CompileError)
}

func TestInspectArbiter_ValidAndExtraPatternsGrokAudit(t *testing.T) {
	src := `resp = dql("L::re(.*):(msg, ip) [5m]")
msgs = dql_series_get(resp, "msg")
if len(msgs) > 0 && len(msgs[0]) > 0 {
    m, ok = grok(msgs[0][0], "^%{AUDIT_TAG:tag} %{IPV4:ip}$", extra_patterns={"AUDIT_TAG": "sec-[0-9]+"})
    bad, ok2 = grok(msgs[0][0], "%{IPV6:ip6} %{DATA:x} %{DATA:y} %{DATA:z}")
    if ok && !cidr(m["ip"], "10.0.0.0/8") {
        trigger(result=m["tag"], status="high", dimension_tags={"ip": m["ip"]})
    }
}
`
	rep := InspectArbiter(InspectRequest{
		Name:   "sec_rule.p",
		Script: src,
	})
	require.True(t, rep.OK, "diagnostics: %+v", rep.Diagnostics)
	assert.Equal(t, "arbiter", rep.Profile)
	assert.Equal(t, 1, rep.MinLanguageABI)
	assert.Contains(t, rep.Effects, "network")
	assert.Contains(t, rep.Effects, "trigger")
	assert.NotEmpty(t, rep.DisasmNoOpt)
	assert.NotEmpty(t, rep.DisasmOpt)
	assert.NotEmpty(t, rep.SSAIR)

	require.Len(t, rep.GrokAudit, 2)
	// First grok() uses static extra_patterns={"AUDIT_TAG": ...} + anchored IPV4 -> valid & low risk!
	assert.True(t, rep.GrokAudit[0].Valid, "compile_error: %s", rep.GrokAudit[0].CompileError)
	assert.Equal(t, 4, rep.GrokAudit[0].Line)
	assert.True(t, rep.GrokAudit[0].AnchoredStart)
	assert.Equal(t, "low", rep.GrokAudit[0].Risk)
	assert.ElementsMatch(t, []string{"tag", "ip"}, rep.GrokAudit[0].MatchNames)

	// Second grok() uses unanchored IPV6 + 3 DATA wildcards -> high/critical risk!
	assert.True(t, rep.GrokAudit[1].Valid)
	assert.Equal(t, 5, rep.GrokAudit[1].Line)
	assert.False(t, rep.GrokAudit[1].AnchoredStart)
	assert.GreaterOrEqual(t, rep.GrokAudit[1].WildcardCount, 3)
	assert.Contains(t, []string{"high", "critical"}, rep.GrokAudit[1].Risk)
	assert.NotEmpty(t, rep.GrokAudit[1].Warnings)
	assert.NotEmpty(t, rep.GrokAudit[1].Suggestions)
}

func TestInspectArbiter_CallerExtraPatterns(t *testing.T) {
	rep := InspectArbiter(InspectRequest{
		Script:        `m, ok = grok("abc-123", "^%{MY_CUSTOM:tok}$")`,
		ExtraPatterns: map[string]string{"MY_CUSTOM": "[a-z]+-[0-9]+"},
	})
	require.Len(t, rep.GrokAudit, 1)
	assert.True(t, rep.GrokAudit[0].Valid, "compile_error: %s", rep.GrokAudit[0].CompileError)
	assert.Equal(t, "low", rep.GrokAudit[0].Risk)
	assert.Equal(t, []string{"tok"}, rep.GrokAudit[0].MatchNames)

	// Positional 3rd arg static extra_patterns map literal in Arbiter grok().
	repPos := InspectArbiter(InspectRequest{
		Script: `m, ok = grok("id-42", "^%{POS_PAT:id}$", {"POS_PAT": "id-[0-9]+"})`,
	})
	require.True(t, repPos.OK, "diagnostics: %+v", repPos.Diagnostics)
	require.Len(t, repPos.GrokAudit, 1)
	assert.True(t, repPos.GrokAudit[0].Valid, "compile_error: %s", repPos.GrokAudit[0].CompileError)
	assert.Equal(t, "low", repPos.GrokAudit[0].Risk)
	assert.Equal(t, []string{"id"}, repPos.GrokAudit[0].MatchNames)
}

func TestInspectPipeline_DisasmToggle(t *testing.T) {
	f := false
	rep := InspectPipeline(InspectRequest{
		Script:        `add_key(k, "v")`,
		IncludeDisasm: &f,
		IncludeSSA:    &f,
	})
	require.True(t, rep.OK)
	assert.Empty(t, rep.DisasmNoOpt)
	assert.Empty(t, rep.DisasmOpt)
	assert.Empty(t, rep.SSAIR)
	assert.Greater(t, rep.InstCountOpt, 0)
	assert.True(t, strings.Contains(rep.Effects, "write_point"))
}
