// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDebugRunPipeline_FullFeaturesAndLegacyParity(t *testing.T) {
	fixedTime := time.Date(2026, 3, 15, 10, 0, 0, 0, time.UTC).UnixNano()

	script := `if grok(_, "^%{IPV4:client_ip} %{WORD:method} %{NOTSPACE:path} %{INT:status_code:int}$") {
    if status_code >= 500 {
        add_key(level, "error")
    } else {
        add_key(level, "info")
    }
    strfmt(summary, "%s %s (%d)", method, path, status_code)
    set_tag(service, "checkout")
    set_measurement("access_log")
}
user_agent(ua, prefix="ua_")
kv_split(attrs, include_keys=["env", "region"])
drop_key(secret)
create_point("audit_event", tags={"src": "pipeline"}, fields={"code": status_code})
`

	res := DebugRunPipeline(PipelineDebugRequest{
		Name:   "checkout.p",
		Script: script,
		Input: PipelineInput{
			Measurement: "raw_log",
			Category:    point.Logging,
			TimeNs:      fixedTime,
			Tags:        map[string]string{"host": "web-01"},
			Fields: map[string]any{
				"message": "198.51.100.12 POST /pay 503",
				"ua":      "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
				"attrs":   "env=prod region=us-east-1 ignored=1",
				"secret":  "do-not-keep",
			},
		},
		DisableStatusMapping: true,
		CaptureTrace:         true,
		IncludeDisasm:        true,
		IncludeSSA:           true,
		CompareLegacy:        true,
		SlowThresholdNs:      1, // ensure slow flag triggers cleanly on at least one builtin
	})

	require.True(t, res.OK, "error=%s inspect=%+v", res.Error, res.Inspect)
	assert.True(t, res.Inspect.OK)
	assert.NotEmpty(t, res.Inspect.DisasmOpt)
	assert.NotEmpty(t, res.Inspect.SSAIR)
	assert.Len(t, res.Inspect.GrokAudit, 1)

	// Final point state
	assert.Equal(t, "access_log", res.Measurement)
	assert.Equal(t, fixedTime, res.TimeNs)
	assert.False(t, res.Dropped)
	assert.Equal(t, "checkout", res.Tags["service"])
	assert.Equal(t, "web-01", res.Tags["host"])
	assert.Equal(t, "198.51.100.12", res.Fields["client_ip"])
	assert.Equal(t, "POST", res.Fields["method"])
	assert.Equal(t, int64(503), res.Fields["status_code"])
	assert.Equal(t, "error", res.Fields["level"])
	assert.Equal(t, "POST /pay (503)", res.Fields["summary"])
	assert.Equal(t, "prod", res.Fields["env"])
	assert.Equal(t, "us-east-1", res.Fields["region"])
	assert.Equal(t, "Chrome", res.Fields["ua_browser"])
	_, hasSecret := res.Fields["secret"]
	assert.False(t, hasSecret)
	_, hasIgnored := res.Fields["ignored"]
	assert.False(t, hasIgnored)

	// Sub-point emitted via create_point()
	require.Len(t, res.SubPoints, 1)
	assert.Equal(t, "audit_event", res.SubPoints[0].Measurement)
	assert.Equal(t, "pipeline", res.SubPoints[0].Tags["src"])
	assert.Equal(t, int64(503), res.SubPoints[0].Fields["code"])

	// Field diff: added & removed captured
	require.NotNil(t, res.Diff)
	assert.Contains(t, res.Diff.Added, "client_ip")
	assert.Contains(t, res.Diff.Added, "ua_browser")
	assert.Contains(t, res.Diff.Added, "env")
	assert.Contains(t, res.Diff.Removed, "secret")

	// Builtin Profiling TopN
	require.NotEmpty(t, res.BuiltinProfile)
	profileByName := map[string]BuiltinProfile{}
	hasSlow := false
	for _, bp := range res.BuiltinProfile {
		profileByName[bp.Name] = bp
		if bp.Slow {
			hasSlow = true
		}
	}
	assert.Equal(t, 1, profileByName["grok"].Calls)
	assert.Equal(t, 1, profileByName["user_agent"].Calls)
	assert.Equal(t, 1, profileByName["kv_split"].Calls)
	assert.True(t, hasSlow, "expected slow flag when SlowThresholdNs=1")
	// Verify descending TotalNs ordering.
	for i := 1; i < len(res.BuiltinProfile); i++ {
		assert.GreaterOrEqual(t, res.BuiltinProfile[i-1].TotalNs, res.BuiltinProfile[i].TotalNs)
	}

	// ExecutionTrace captured
	require.NotNil(t, res.Trace)
	assert.Greater(t, len(res.Trace.Steps), 0)
	assert.Equal(t, DefaultFuel, res.FuelLimit)
	assert.GreaterOrEqual(t, res.FuelUsed, int64(0))

	// Legacy vs VM parity: 0 diffs!
	require.NotNil(t, res.LegacyCompare)
	assert.True(t, res.LegacyCompare.ParityOK, "legacy diffs: %+v, legErr=%s vmErr=%s",
		res.LegacyCompare.Diffs, res.LegacyCompare.LegacyError, res.LegacyCompare.VMError)
	assert.Empty(t, res.LegacyCompare.Diffs)

	// JSON serialization sanity check
	raw, err := json.Marshal(res)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"builtin_profile"`)
	assert.Contains(t, string(raw), `"legacy_compare"`)
}

func TestDebugRunPipeline_DropAndProfileWithoutTrace(t *testing.T) {
	res := DebugRunPipeline(PipelineDebugRequest{
		Script: `add_key(seen, true)
drop()
`,
		Input: PipelineInput{
			Fields: map[string]any{"message": "drop me"},
		},
		CaptureTrace: false,
	})
	require.True(t, res.OK)
	assert.True(t, res.Dropped)
	assert.Nil(t, res.Trace, "Trace should be nil when CaptureTrace=false")
	require.NotEmpty(t, res.BuiltinProfile, "BuiltinProfile must still be extracted even when CaptureTrace=false")
}

func TestDebugRunPipeline_CompareScriptAndBatchCompare(t *testing.T) {
	oldScript := `add_key(tier, "v1")
add_key(score, 10)
`
	newScript := `add_key(tier, "v2")
add_key(score, 10)
add_key(extra, true)
`
	res := DebugRunPipeline(PipelineDebugRequest{
		Script:               oldScript,
		CompareScript:        newScript,
		DisableStatusMapping: true,
		Input:                PipelineInput{Fields: map[string]any{"message": "hello"}},
	})
	require.True(t, res.OK)
	require.NotNil(t, res.ScriptCompare)
	assert.False(t, res.ScriptCompare.Matched)
	require.NotNil(t, res.ScriptCompare.FieldDiff)
	assert.Equal(t, "v1", res.ScriptCompare.FieldDiff.Modified["tier"].Before)
	assert.Equal(t, "v2", res.ScriptCompare.FieldDiff.Modified["tier"].After)
	assert.Equal(t, true, res.ScriptCompare.FieldDiff.Added["extra"].Value)

	// Batch compare: one matching case, one differing case
	condOld := `if code >= 500 { add_key(level, "error") } else { add_key(level, "info") }`
	condNew := `if code >= 400 { add_key(level, "error") } else { add_key(level, "info") }`
	batch := DebugBatchCompare(BatchCompareRequest{
		Profile:              "pipeline",
		OldScript:            condOld,
		NewScript:            condNew,
		DisableStatusMapping: true,
		Inputs: []PipelineInput{
			{Fields: map[string]any{"code": 200}},
			{Fields: map[string]any{"code": 404}},
			{Fields: map[string]any{"code": 503}},
		},
	})
	require.True(t, batch.OK, "error=%s", batch.Error)
	assert.Equal(t, 3, batch.TotalCases)
	assert.Equal(t, 2, batch.Matches)
	assert.Equal(t, 1, batch.Mismatches)
	assert.True(t, batch.Cases[0].Compare.Matched)
	assert.False(t, batch.Cases[1].Compare.Matched)
	assert.True(t, batch.Cases[2].Compare.Matched)
}

func TestDebugRunPipeline_SandboxDoSProtection(t *testing.T) {
	t.Run("fuel_limit_infinite_loop_and_legacy_skip", func(t *testing.T) {
		res := DebugRunPipeline(PipelineDebugRequest{
			Script: `i = 0
for ; i >= 0; i = i + 1 {
    x = i
}`,
			Fuel:          500,
			CompareLegacy: true,
			CaptureTrace:  true,
		})
		assert.False(t, res.OK)
		assert.Contains(t, res.Error, vm.ErrFuelExhausted.Error())
		assert.Equal(t, int64(500), res.FuelLimit)
		assert.Equal(t, int64(500), res.FuelUsed)
		require.NotNil(t, res.LegacyCompare)
		assert.Contains(t, res.LegacyCompare.SkippedReason, "sandbox resource limit")
	})

	t.Run("max_string_bytes_dos", func(t *testing.T) {
		res := DebugRunPipeline(PipelineDebugRequest{
			Script: `s = "aaaaaaaaaa"
i = 0
while i < 30 {
    s = s + s
    i += 1
}`,
			MaxStringBytes: 4096,
		})
		assert.False(t, res.OK)
		assert.Contains(t, res.Error, vm.ErrMemoryLimitExceeded.Error())
	})

	t.Run("max_steps_truncation", func(t *testing.T) {
		res := DebugRunPipeline(PipelineDebugRequest{
			Script: `sum = 0
i = 0
while i < 100 {
    sum += i
    i += 1
}
add_key(sum, sum)`,
			MaxSteps:     25,
			CaptureTrace: true,
		})
		require.True(t, res.OK, "err=%s", res.Error)
		require.NotNil(t, res.Trace)
		assert.True(t, res.Trace.Truncated)
		assert.Len(t, res.Trace.Steps, 25)
		assert.Greater(t, res.Trace.TotalSteps, 25)
	})

	t.Run("outbound_network_blocked_by_default", func(t *testing.T) {
		var hits atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("should-never-reach"))
		}))
		defer ts.Close()

		res := DebugRunPipeline(PipelineDebugRequest{
			Script:        `r = http_request("GET", "` + ts.URL + `")`,
			CompareLegacy: true,
		})
		assert.False(t, res.OK)
		assert.Contains(t, res.Error, "outbound network disabled")
		assert.Equal(t, int32(0), hits.Load(), "sandbox MUST NOT contact outbound HTTP servers")
		require.NotNil(t, res.LegacyCompare)
		assert.True(t, res.LegacyCompare.ParityOK, "both VM and Legacy should block outbound network identically")
	})

	t.Run("cyclic_container_json_safe", func(t *testing.T) {
		m := map[string]any{"k": "v"}
		m["self"] = m
		res := DebugRunPipeline(PipelineDebugRequest{
			Script: `add_key(ok, true)`,
			Input:  PipelineInput{Fields: map[string]any{"cyc": m}},
		})
		require.True(t, res.OK, "err=%s", res.Error)
		_, err := json.Marshal(res)
		require.NoError(t, err)
	})
}

func TestDebugRunArbiter_FullFeaturesAndLegacyParity(t *testing.T) {
	script := `tr = dql_timerange_get()
resp = dql("L::re(.*):(client_ip, service, failed_logins) [5m]")
ips = dql_series_get(resp, "client_ip")
svcs = dql_series_get(resp, "service")
fails = dql_series_get(resp, "failed_logins")

if len(ips) > 0 && len(ips[0]) > 0 {
    ip = ips[0][0]
    svc = svcs[0][0]
    cnt = fails[0][0]
    if !cidr(ip, "10.0.0.0/8") && cnt >= 10 {
        msg = strfmt("alert %s from %s (%v)", svc, ip, cnt)
        printf("%s\n", msg)
        setopt(trigger_keepalive=300)
        push_log({"fields": {"summary": msg, "cnt": cnt}}, index="security")
        trigger(result=cnt, status="high", dimension_tags={"service": svc, "ip": ip}, related_data={"window": tr})
    }
}
`
	dqlMocks := map[string]map[string]any{
		"failed_logins": {
			"status_code": 200,
			"series": []any{
				[]any{
					map[string]any{
						"columns": map[string]any{
							"client_ip":     "203.0.113.55",
							"service":       "auth-api",
							"failed_logins": int64(25),
						},
					},
				},
			},
		},
	}

	res := DebugRunArbiter(ArbiterDebugRequest{
		Name:            "brute_force.p",
		Script:          script,
		DQLMocks:        dqlMocks,
		DQLTimeRange:    []int64{1700000000000, 1700000900000},
		CaptureTrace:    true,
		IncludeDisasm:   true,
		IncludeSSA:      true,
		CompareLegacy:   true,
		SlowThresholdNs: 1,
	})

	require.True(t, res.OK, "err=%s inspect=%+v", res.Error, res.Inspect)
	assert.Equal(t, "alert auth-api from 203.0.113.55 (25)\n", res.Stdout)
	require.Len(t, res.Triggers, 1)
	assert.Equal(t, "high", res.Triggers[0].Status)
	assert.Equal(t, int64(25), res.Triggers[0].Result)
	assert.Equal(t, "auth-api", res.Triggers[0].DimensionTags["service"])
	assert.Equal(t, "203.0.113.55", res.Triggers[0].DimensionTags["ip"])

	require.Len(t, res.PushLogs, 1)
	assert.Equal(t, "security", res.PushLogs[0].Index)
	require.NotNil(t, res.Options)
	assert.Equal(t, 300, res.Options.GetTriggerKeepalive())

	// Builtin Profiling TopN
	require.NotEmpty(t, res.BuiltinProfile)
	names := map[string]BuiltinProfile{}
	for _, bp := range res.BuiltinProfile {
		names[bp.Name] = bp
	}
	assert.Equal(t, 1, names["dql"].Calls)
	assert.Equal(t, 1, names["cidr"].Calls)
	assert.Equal(t, 1, names["trigger"].Calls)
	assert.Equal(t, 1, names["push_log"].Calls)

	// Trace captured
	require.NotNil(t, res.Trace)
	assert.Greater(t, len(res.Trace.Steps), 0)

	// Legacy parity: 0 diffs!
	require.NotNil(t, res.LegacyCompare)
	assert.True(t, res.LegacyCompare.ParityOK, "legacy diffs: %+v, legErr=%s vmErr=%s",
		res.LegacyCompare.Diffs, res.LegacyCompare.LegacyError, res.LegacyCompare.VMError)
	assert.Empty(t, res.LegacyCompare.Diffs)
}

func TestDebugRunArbiter_CompareScriptAndSandboxLimits(t *testing.T) {
	// CompareScript detects severity change.
	oldSrc := `trigger(result=1, status="medium")`
	newSrc := `trigger(result=1, status="critical")`

	res := DebugRunArbiter(ArbiterDebugRequest{
		Script:        oldSrc,
		CompareScript: newSrc,
	})
	require.True(t, res.OK)
	require.NotNil(t, res.ScriptCompare)
	assert.False(t, res.ScriptCompare.Matched)
	require.NotEmpty(t, res.ScriptCompare.Diffs)
	assert.Equal(t, "trigger", res.ScriptCompare.Diffs[0].Scope)

	// Batch Arbiter compare
	batch := DebugBatchCompare(BatchCompareRequest{
		Profile: "arbiter",
		OldScript: `r = dql("q")
vals = dql_series_get(r, "v")
if len(vals) > 0 && vals[0][0] >= 10 { trigger(result=vals[0][0], status="high") }`,
		NewScript: `r = dql("q")
vals = dql_series_get(r, "v")
if len(vals) > 0 && vals[0][0] >= 5 { trigger(result=vals[0][0], status="high") }`,
		ArbiterRuns: []ArbiterBatchCase{
			{DQLMocks: map[string]map[string]any{"*": {"series": []any{[]any{map[string]any{"columns": map[string]any{"v": int64(2)}}}}}}},
			{DQLMocks: map[string]map[string]any{"*": {"series": []any{[]any{map[string]any{"columns": map[string]any{"v": int64(7)}}}}}}},
			{DQLMocks: map[string]map[string]any{"*": {"series": []any{[]any{map[string]any{"columns": map[string]any{"v": int64(15)}}}}}}},
		},
	})
	require.True(t, batch.OK, "err=%s", batch.Error)
	assert.Equal(t, 3, batch.TotalCases)
	assert.Equal(t, 2, batch.Matches)
	assert.Equal(t, 1, batch.Mismatches)

	// Outbound HTTP blocked by default in Arbiter sandbox
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	httpRes := DebugRunArbiter(ArbiterDebugRequest{
		Script: `r = http_request("GET", "` + ts.URL + `")
printf("%v", r["error"])`,
	})
	require.True(t, httpRes.OK, "err=%s", httpRes.Error)
	assert.Contains(t, httpRes.Stdout, "outbound network disabled")
	assert.Equal(t, int32(0), hits.Load())

	// Fuel exhaustion DoS protection
	dosRes := DebugRunArbiter(ArbiterDebugRequest{
		Script: `i = 0
while true {
    i += 1
}`,
		Fuel: 300,
	})
	assert.False(t, dosRes.OK)
	assert.Contains(t, dosRes.Error, vm.ErrFuelExhausted.Error())
	assert.Equal(t, int64(300), dosRes.FuelUsed)
}

func TestExtractBuiltinProfile_SlowFlagAndTopN(t *testing.T) {
	trace := &vm.ExecutionTrace{
		Steps: []vm.TraceStep{
			{Event: vm.TraceEventBuiltin, Builtin: &vm.TraceBuiltinCall{Name: "grok", DurationNS: 150_000}},
			{Event: vm.TraceEventBuiltin, Builtin: &vm.TraceBuiltinCall{Name: "grok", DurationNS: 50_000}},
			{Event: vm.TraceEventBuiltin, Builtin: &vm.TraceBuiltinCall{Name: "add_key", DurationNS: 2_000}},
			{Event: vm.TraceEventBuiltin, Builtin: &vm.TraceBuiltinCall{Name: "user_agent", DurationNS: 120_000}},
			{Event: vm.TraceEventLine, Line: 1},
		},
	}

	profiles := ExtractBuiltinProfile(trace, DefaultSlowThresholdNs, 2)
	require.Len(t, profiles, 2)
	assert.Equal(t, "grok", profiles[0].Name)
	assert.Equal(t, 2, profiles[0].Calls)
	assert.Equal(t, int64(200_000), profiles[0].TotalNs)
	assert.Equal(t, int64(150_000), profiles[0].MaxNs)
	assert.Equal(t, int64(100_000), profiles[0].AvgNs)
	assert.True(t, profiles[0].Slow)

	assert.Equal(t, "user_agent", profiles[1].Name)
	assert.True(t, profiles[1].Slow)

	// With full TopN, add_key is NOT slow.
	all := ExtractBuiltinProfile(trace, DefaultSlowThresholdNs, 10)
	require.Len(t, all, 3)
	assert.Equal(t, "add_key", all[2].Name)
	assert.False(t, all[2].Slow)
}

func TestDebugRun_Wave1TraceLocalsAndLegacySkip(t *testing.T) {
	pipeRes := DebugRunPipeline(PipelineDebugRequest{
		Script: `fn sum_to(n int) -> int {
    acc = 0
    i = 1
    while i <= n {
        acc += i
        i += 1
    }
    return acc
}
total = sum_to(5)
add_key(total, total)
`,
		CaptureTrace:         true,
		SnapshotLocals:       true,
		CompareLegacy:        true,
		DisableStatusMapping: true,
	})
	require.True(t, pipeRes.OK, "err=%s", pipeRes.Error)
	assert.Equal(t, int64(15), pipeRes.Fields["total"])
	assert.Greater(t, pipeRes.FuelUsed, int64(0))
	require.NotNil(t, pipeRes.Trace)
	assert.NotEmpty(t, pipeRes.Trace.Steps)
	require.NotNil(t, pipeRes.LegacyCompare)
	assert.Contains(t, pipeRes.LegacyCompare.SkippedReason, "Wave 1")

	arbRes := DebugRunArbiter(ArbiterDebugRequest{
		Script: `fn risk(n int) -> str {
    if n >= 10 {
        return "high"
    }
    return "low"
}
trigger(result=12, status=risk(12))
`,
		CaptureTrace:  true,
		CompareLegacy: true,
	})
	require.True(t, arbRes.OK, "err=%s", arbRes.Error)
	require.Len(t, arbRes.Triggers, 1)
	assert.Equal(t, "high", arbRes.Triggers[0].Status)
	require.NotNil(t, arbRes.LegacyCompare)
	assert.Contains(t, arbRes.LegacyCompare.SkippedReason, "Wave 1")
}
