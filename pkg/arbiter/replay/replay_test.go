// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package replay_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter"
	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/contract"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/replay"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockDQLFunc struct {
	timeRange []int64
	fn        func(ctx context.Context, q string) (map[string]any, error)
}

func (m *mockDQLFunc) TimeRange() []int64 { return m.timeRange }

func (m *mockDQLFunc) Query(_ token.LnColPos, q, _ string, _, _, _ int64, _ []any, _, _ bool, _ ...string) (map[string]any, error) {
	return m.fn(context.Background(), q)
}

func (m *mockDQLFunc) QueryContext(ctx context.Context, _ token.LnColPos, q, _ string, _, _, _ int64, _ []any, _, _ bool, _ ...string) (map[string]any, error) {
	return m.fn(ctx, q)
}

type mockViewDQL struct {
	timeRange []int64
	viewCalls atomic.Int64
	val       float64
}

func (m *mockViewDQL) TimeRange() []int64 { return m.timeRange }

func (m *mockViewDQL) Query(_ token.LnColPos, _, _ string, _, _, _ int64, _ []any, _, _ bool, _ ...string) (map[string]any, error) {
	return map[string]any{"status_code": 200, "series": []any{}}, nil
}

func (m *mockViewDQL) QueryView(ctx context.Context, _ dql.QueryRequest) (*dql.QueryView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.viewCalls.Add(1)
	col := dql.NewFloat64Column("score", 1)
	col.Floats[0] = m.val
	col.SetValid(0)
	sv := dql.NewSeriesView("events", map[string]string{"host": "h1"}, 1, []dql.Column{col})
	return &dql.QueryView{
		Series:     []*dql.SeriesView{sv},
		StatusCode: 200,
	}, nil
}

// TestReplayMultiStepStatefulWindowAndKV verifies multi-step stateful KV (state_put/get/del + TTL),
// sliding sum & exact-distinct windows, event dedup, late-data dropping, virtual clock fidelity,
// and final state summary/snapshot export.
func TestReplayMultiStepStatefulWindowAndKV(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC).UnixMilli()
	const minMS = int64(60 * 1000)

	c := &contract.Contract{
		ID:         "rule_stateful_bf",
		Version:    3,
		StateEpoch: 1,
		Execution: contract.ExecutionSpec{
			Profile:         execctx.ProfileDetect,
			AllowedLateness: "5m",
		},
		State: contract.StateSpec{
			TTL:      "15m",
			TTLMode:  "fixed",
			MaxKeys:  100,
			MaxBytes: 1 << 20,
		},
		Windows: map[string]contract.WindowSpec{
			"fail_sum": {
				Type:       "sum",
				Duration:   "10m",
				Resolution: "5m",
				DedupBy:    "event_id",
			},
			"uniq_ips": {
				Type:       "exact_distinct",
				Duration:   "10m",
				MaxMembers: 64,
			},
		},
		Outputs: contract.OutputSpec{
			Signals: map[string]contract.SignalSpec{
				"bf_detected": {Cooldown: "1m", Stage: 2, MaxHops: 2},
			},
		},
	}

	script := `
ec = exec_context()
inp = ec["input"]
now_ms = time_now("ms")
tr = dql_timerange_get()

cur = state_get("attempts")
prev = 0
if cur["exists"] {
    prev = cur["value"]
}
next_val = prev + inp["delta"]
if inp["delete_key"] == true {
    state_del("attempts")
} else {
    state_put("attempts", next_val)
}

s = win_sum("fail_sum", ec["entity_id"], inp["delta"], ec["event_id"])
u = win_uniq("uniq_ips", ec["entity_id"], inp["ip"])

printf("now=%d tr0=%d prev=%d sum=%.0f uniq=%d", now_ms, tr[0], prev, s, u)

if s >= 5 && u >= 2 {
    signal_emit("bf_detected", "high", {"sum": s, "uniq": u, "ip": inp["ip"]})
    trigger(s, "high", {"user": ec["entity_id"]}, {"uniq_ips": u})
}
`

	steps := []replay.Step{
		{
			ExecutionID: "s0",
			EventID:     "e1",
			EntityID:    "alice",
			TimeRange:   []int64{t0 - 5*minMS, t0},
			EventTimeMS: t0,
			Input:       map[string]any{"delta": 2, "ip": "10.0.0.1", "delete_key": false},
		},
		{
			ExecutionID: "s1",
			EventID:     "e2",
			EntityID:    "alice",
			TimeRange:   []int64{t0 - 3*minMS, t0 + 2*minMS},
			EventTimeMS: t0 + 2*minMS,
			Input:       map[string]any{"delta": 3, "ip": "10.0.0.2", "delete_key": false},
		},
		{
			// Duplicate event_id "e2" and duplicate IP -> sum stays 5, uniq stays 2.
			ExecutionID: "s2",
			EventID:     "e2",
			EntityID:    "alice",
			TimeRange:   []int64{t0 - 2*minMS, t0 + 3*minMS},
			EventTimeMS: t0 + 3*minMS,
			Input:       map[string]any{"delta": 3, "ip": "10.0.0.2", "delete_key": false},
		},
		{
			// T+11m: e1 (T+0m, bucket 0) and 10.0.0.1 age out of 10m window; e2 (T+2m) remains.
			ExecutionID: "s3",
			EventID:     "e3",
			EntityID:    "alice",
			TimeRange:   []int64{t0 + 6*minMS, t0 + 11*minMS},
			EventTimeMS: t0 + 11*minMS,
			Input:       map[string]any{"delta": 1, "ip": "10.0.0.3", "delete_key": false},
		},
		{
			// T+20m: fixed 15m TTL on "attempts" (created at T+0m) has expired -> prev resets to 0.
			// Also test state_del.
			ExecutionID: "s4",
			EventID:     "e4",
			EntityID:    "alice",
			TimeRange:   []int64{t0 + 15*minMS, t0 + 20*minMS},
			EventTimeMS: t0 + 20*minMS,
			Input:       map[string]any{"delta": 1, "ip": "10.0.0.4", "delete_key": true},
		},
		{
			// Late out-of-order event at T+10m while watermark is T+20m (10m late > 5m allowed_lateness):
			// win_sum & win_uniq drop late update and return current window value at watermark.
			ExecutionID: "s5-late",
			EventID:     "e5-late",
			EntityID:    "alice",
			TimeRange:   []int64{t0 + 5*minMS, t0 + 10*minMS},
			EventTimeMS: t0 + 10*minMS,
			NowMS:       t0 + 20*minMS,
			Input:       map[string]any{"delta": 50, "ip": "10.0.0.99", "delete_key": false},
		},
	}

	res, err := replay.Run(ctx, replay.RunRequest{
		WorkspaceUUID: "ws-replay-1",
		Mode:          "siem",
		Profile:       execctx.ProfileReplay,
		Rule: replay.RuleSpec{
			Name:     "stateful_bf.p",
			Script:   script,
			Contract: c,
		},
		Steps:                steps,
		IncludeFinalSnapshot: true,
	})
	require.NoError(t, err)
	require.NotNil(t, res)

	assert.Equal(t, execctx.ProfileReplay, res.Profile)
	assert.Equal(t, 6, res.TotalSteps)
	assert.Equal(t, 6, res.ExecutedSteps)
	assert.Equal(t, 0, res.ErrorCount)
	assert.Equal(t, 0, res.IncompleteSteps)
	assert.Equal(t, c.Digest(), res.Binding.ContractDigest)
	assert.Equal(t, uint64(3), res.Binding.RuleVersion)
	assert.NotEmpty(t, res.Binding.ScriptSHA256)

	// Step 0: prev=0, sum=2, uniq=1 -> no alert.
	assert.Equal(t, fmt.Sprintf("now=%d tr0=%d prev=0 sum=2 uniq=1", t0, t0-5*minMS), res.Steps[0].Stdout)
	assert.Empty(t, res.Steps[0].Triggers)
	assert.Empty(t, res.Steps[0].Signals)

	// Step 1: prev=2, sum=5, uniq=2 -> fires trigger + signal (with full severity & stage captured!).
	assert.Equal(t, fmt.Sprintf("now=%d tr0=%d prev=2 sum=5 uniq=2", t0+2*minMS, t0-3*minMS), res.Steps[1].Stdout)
	require.Len(t, res.Steps[1].Triggers, 1)
	assert.Equal(t, "high", res.Steps[1].Triggers[0].Status)
	assert.Equal(t, float64(5), res.Steps[1].Triggers[0].Result)
	assert.Equal(t, map[string]string{"user": "alice"}, res.Steps[1].Triggers[0].DimensionTags)
	require.Len(t, res.Steps[1].Signals, 1)
	assert.Equal(t, "bf_detected", res.Steps[1].Signals[0].SignalName)
	assert.Equal(t, "high", res.Steps[1].Signals[0].Severity)
	assert.Equal(t, uint8(2), res.Steps[1].Signals[0].Stage)
	assert.Equal(t, "alice", res.Steps[1].Signals[0].EntityID)

	// Step 2: dedup keeps sum=5, uniq=2; prev=5 (from step 1 state_put).
	assert.Equal(t, fmt.Sprintf("now=%d tr0=%d prev=5 sum=5 uniq=2", t0+3*minMS, t0-2*minMS), res.Steps[2].Stdout)
	require.Len(t, res.Steps[2].Triggers, 1)
	require.Len(t, res.Steps[2].Signals, 1)

	// Step 3 (T+11m): bucket T+0m expired, so sum = 3 + 1 = 4 (Wait: 10m window / 5m res = 2 buckets: [T+5m..T+10m) and [T+10m..T+15m),
	// so T+2m (bucket 0) also aged out -> sum=1! And 10.0.0.1 aged out while 10.0.0.2 (T+3m, 8m ago) + 10.0.0.3 remain -> uniq=2).
	assert.Equal(t, fmt.Sprintf("now=%d tr0=%d prev=8 sum=1 uniq=2", t0+11*minMS, t0+6*minMS), res.Steps[3].Stdout)
	assert.Empty(t, res.Steps[3].Triggers)

	// Step 4 (T+20m): fixed 15m TTL expired "attempts" -> prev=0!
	assert.Equal(t, fmt.Sprintf("now=%d tr0=%d prev=0 sum=1 uniq=2", t0+20*minMS, t0+15*minMS), res.Steps[4].Stdout)
	assert.Empty(t, res.Steps[4].Triggers)

	// Step 5 (late event T+10m < watermark T+20m - 5m): delta=50 and IP 10.0.0.99 dropped by lateness guard -> sum stays 1, uniq stays 2!
	assert.Equal(t, fmt.Sprintf("now=%d tr0=%d prev=0 sum=1 uniq=2", t0+20*minMS, t0+5*minMS), res.Steps[5].Stdout)
	assert.Empty(t, res.Steps[5].Triggers)

	// Verify state summary and final snapshot integrity.
	assert.Equal(t, 2, res.TotalTriggers)
	assert.Equal(t, 2, res.TotalSignals)
	assert.GreaterOrEqual(t, res.FinalState.PeakKeys, 3)
	assert.Greater(t, res.FinalState.PeakBytes, int64(0))
	assert.Greater(t, res.FinalState.TotalMutations, 0)
	assert.Equal(t, 1, res.FinalState.TotalDeletes)
	assert.Equal(t, t0+20*minMS, res.FinalState.WatermarkMS)
	require.NotNil(t, res.FinalSnapshot)
	require.NoError(t, res.FinalSnapshot.VerifySHA256())
}

// TestCompareBaselineVsCandidateDiffAndCosts verifies added, removed, matched, changed alerts
// (both triggers and signals), multiset order independence, latency/DQL/state cost metrics,
// rule version & contract digest bindings, and direct JSON serialization of CompareReport.
func TestCompareBaselineVsCandidateDiffAndCosts(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC).UnixMilli()

	baseContract := &contract.Contract{
		ID:         "rule_anomaly_diff",
		Version:    1,
		StateEpoch: 1,
		Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
		Outputs: contract.OutputSpec{
			Signals: map[string]contract.SignalSpec{
				"anomaly_sig": {Stage: 1, MaxHops: 1},
			},
		},
	}
	candContract := &contract.Contract{
		ID:         "rule_anomaly_diff",
		Version:    2,
		StateEpoch: 1,
		Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
		State:      contract.StateSpec{MaxKeys: 500, MaxBytes: 1 << 20},
		Outputs: contract.OutputSpec{
			Signals: map[string]contract.SignalSpec{
				"anomaly_sig": {Stage: 1, MaxHops: 2},
			},
		},
	}

	// Baseline: 1 DQL call per step, threshold score >= 50 (medium if <80 else high).
	baselineScript := `
ec = exec_context()
inp = ec["input"]
r = dql("L::auth_logs")
score = inp["score"]
host = inp["host"]

if inp["multi"] == true {
    trigger(10, "low", {"host": "a"})
    trigger(20, "low", {"host": "b"})
    exit()
}

if score >= 80 {
    trigger(score, "high", {"host": host}, {"reason": "high_score"})
    signal_emit("anomaly_sig", "high", {"score": score, "host": host})
} elif score >= 50 {
    trigger(score, "medium", {"host": host}, {"reason": "mid_score"})
    signal_emit("anomaly_sig", "medium", {"score": score, "host": host})
}
`

	// Candidate: 2 DQL calls per step, writes KV tracking state,
	// upgrades step1 severity medium->high + payload, removes step2 (threshold raises noise filter on allowlisted host),
	// adds step3 detection (lower threshold on privileged host), reorders step4 triggers (still exact match!).
	candidateScript := `
ec = exec_context()
inp = ec["input"]
r1 = dql("L::auth_logs")
r2 = dql("L::enrichment")
score = inp["score"]
host = inp["host"]

state_put("seen:" + host, score)
state_put("extra:" + host, "tracked")

if inp["multi"] == true {
    trigger(20, "low", {"host": "b"})
    trigger(10, "low", {"host": "a"})
    exit()
}

if inp["allowlist"] == true {
    exit()
}

if score >= 80 {
    trigger(score, "high", {"host": host}, {"reason": "high_score"})
    signal_emit("anomaly_sig", "high", {"score": score, "host": host})
} elif score >= 60 {
    trigger(score, "high", {"host": host}, {"reason": "upgraded_by_candidate"})
    signal_emit("anomaly_sig", "critical", {"score": score, "host": host, "upgraded": true})
} elif inp["privileged"] == true && score >= 30 {
    trigger(score, "medium", {"host": host}, {"reason": "privileged_alert"})
    signal_emit("anomaly_sig", "medium", {"score": score, "host": host})
}
`

	steps := []replay.Step{
		// Step 0: Matched (score=95 -> both fire high trigger + high signal identically)
		{
			ExecutionID: "exec-0",
			EntityID:    "u0",
			TimeRange:   []int64{t0, t0 + 60000},
			EventTimeMS: t0 + 60000,
			Input:       map[string]any{"score": 95, "host": "web-01", "allowlist": false, "privileged": false, "multi": false},
			DQLFixtures: map[string]map[string]any{"*": {"status_code": 200, "series": []any{}}},
		},
		// Step 1: Changed (score=65 -> baseline medium vs candidate high/critical + payload change)
		{
			ExecutionID: "exec-1",
			EntityID:    "u1",
			TimeRange:   []int64{t0 + 60000, t0 + 120000},
			EventTimeMS: t0 + 120000,
			Input:       map[string]any{"score": 65, "host": "web-02", "allowlist": false, "privileged": false, "multi": false},
			DQLFixtures: map[string]map[string]any{"*": {"status_code": 200, "series": []any{}}},
		},
		// Step 2: Removed (score=55, allowlist=true -> baseline fires medium, candidate suppresses)
		{
			ExecutionID: "exec-2",
			EntityID:    "u2",
			TimeRange:   []int64{t0 + 120000, t0 + 180000},
			EventTimeMS: t0 + 180000,
			Input:       map[string]any{"score": 55, "host": "scanner-01", "allowlist": true, "privileged": false, "multi": false},
			DQLFixtures: map[string]map[string]any{"*": {"status_code": 200, "series": []any{}}},
		},
		// Step 3: Added (score=35, privileged=true -> baseline silent, candidate fires)
		{
			ExecutionID: "exec-3",
			EntityID:    "u3",
			TimeRange:   []int64{t0 + 180000, t0 + 240000},
			EventTimeMS: t0 + 240000,
			Input:       map[string]any{"score": 35, "host": "prod-db-01", "allowlist": false, "privileged": true, "multi": false},
			DQLFixtures: map[string]map[string]any{"*": {"status_code": 200, "series": []any{}}},
		},
		// Step 4: Matched despite reversed trigger order (host=a and host=b swapped)
		{
			ExecutionID: "exec-4",
			EntityID:    "u4",
			TimeRange:   []int64{t0 + 240000, t0 + 300000},
			EventTimeMS: t0 + 300000,
			Input:       map[string]any{"score": 0, "host": "multi", "allowlist": false, "privileged": false, "multi": true},
			DQLFixtures: map[string]map[string]any{"*": {"status_code": 200, "series": []any{}}},
		},
	}

	report, err := replay.Compare(ctx, replay.CompareRequest{
		WorkspaceUUID: "ws-diff-1",
		Mode:          "siem",
		Profile:       execctx.ProfileReplay,
		Baseline: replay.RuleSpec{
			Name:     "baseline_v1.p",
			Script:   baselineScript,
			Contract: baseContract,
		},
		Candidate: replay.RuleSpec{
			Name:     "candidate_v2.p",
			Script:   candidateScript,
			Contract: candContract,
		},
		Steps:              steps,
		IncludeStepDetails: true,
	})
	require.NoError(t, err)
	require.NotNil(t, report)

	// Rule bindings & contract digests.
	assert.Equal(t, uint64(1), report.BaselineBinding.RuleVersion)
	assert.Equal(t, uint64(2), report.CandidateBinding.RuleVersion)
	assert.Equal(t, baseContract.Digest(), report.BaselineBinding.ContractDigest)
	assert.Equal(t, candContract.Digest(), report.CandidateBinding.ContractDigest)
	assert.NotEqual(t, report.BaselineBinding.ContractDigest, report.CandidateBinding.ContractDigest)
	assert.NotEqual(t, report.BaselineBinding.ScriptSHA256, report.CandidateBinding.ScriptSHA256)

	// Diff counts:
	// Baseline outputs: step0 (2) + step1 (2) + step2 (2) + step3 (0) + step4 (2) = 8 (5 triggers, 3 signals)
	// Candidate outputs: step0 (2) + step1 (2) + step2 (0) + step3 (2) + step4 (2) = 8 (5 triggers, 3 signals)
	// Matched: step0 (2) + step4 (2) = 4
	// Changed: step1 (2) = 2
	// Removed: step2 (2) = 2
	// Added: step3 (2) = 2
	assert.Equal(t, 5, report.Summary.BaselineTriggers)
	assert.Equal(t, 5, report.Summary.CandidateTriggers)
	assert.Equal(t, 3, report.Summary.BaselineSignals)
	assert.Equal(t, 3, report.Summary.CandidateSignals)
	assert.Equal(t, 8, report.Summary.BaselineTotal)
	assert.Equal(t, 8, report.Summary.CandidateTotal)
	assert.Equal(t, 4, report.Summary.MatchedCount)
	assert.Equal(t, 2, report.Summary.ChangedCount)
	assert.Equal(t, 2, report.Summary.RemovedCount)
	assert.Equal(t, 2, report.Summary.AddedCount)

	// Conservation invariants.
	assert.Equal(t, report.Summary.BaselineTotal,
		len(report.MatchedOutputs)+len(report.ChangedOutputs)+len(report.RemovedOutputs))
	assert.Equal(t, report.Summary.CandidateTotal,
		len(report.MatchedOutputs)+len(report.ChangedOutputs)+len(report.AddedOutputs))

	// Inspect ChangedOutputs fields.
	require.Len(t, report.ChangedOutputs, 2)
	changedByKind := map[replay.OutputKind]replay.ChangedOutput{}
	for _, ch := range report.ChangedOutputs {
		assert.Equal(t, 1, ch.StepIndex)
		changedByKind[ch.Baseline.Kind] = ch
	}
	assert.ElementsMatch(t, []string{"severity", "payload"}, changedByKind[replay.OutputKindTrigger].ChangedFields)
	assert.Equal(t, "medium", changedByKind[replay.OutputKindTrigger].Baseline.Severity)
	assert.Equal(t, "high", changedByKind[replay.OutputKindTrigger].Candidate.Severity)
	assert.ElementsMatch(t, []string{"severity", "payload"}, changedByKind[replay.OutputKindSignal].ChangedFields)
	assert.Equal(t, "medium", changedByKind[replay.OutputKindSignal].Baseline.Severity)
	assert.Equal(t, "critical", changedByKind[replay.OutputKindSignal].Candidate.Severity)

	// Verify Added and Removed step indices.
	for _, item := range report.RemovedOutputs {
		assert.Equal(t, 2, item.StepIndex)
	}
	for _, item := range report.AddedOutputs {
		assert.Equal(t, 3, item.StepIndex)
	}

	// Cost comparison.
	assert.Equal(t, int64(5), report.Cost.Baseline.TotalDQLCalls)
	assert.Equal(t, int64(10), report.Cost.Candidate.TotalDQLCalls)
	assert.Equal(t, int64(5), report.Cost.Delta.DQLCallsDelta)
	assert.Equal(t, 0, report.Cost.Baseline.TotalStateMutations)
	assert.Equal(t, 10, report.Cost.Candidate.TotalStateMutations)
	assert.Equal(t, 10, report.Cost.Delta.StateMutationsDelta)
	assert.Equal(t, 0, report.Cost.Baseline.PeakStateKeys)
	assert.Equal(t, 10, report.Cost.Candidate.PeakStateKeys)
	assert.Equal(t, 10, report.Cost.Delta.PeakStateKeysDelta)
	assert.Greater(t, report.Cost.Candidate.PeakStateBytes, int64(0))
	assert.Equal(t, report.Cost.Candidate.PeakStateBytes, report.Cost.Delta.PeakStateBytesDelta)
	assert.GreaterOrEqual(t, report.Cost.Baseline.P95DurationMS, report.Cost.Baseline.P50DurationMS)
	assert.GreaterOrEqual(t, report.Cost.Candidate.P95DurationMS, report.Cost.Candidate.P50DurationMS)
	assert.Empty(t, report.BaselineErrors)
	assert.Empty(t, report.CandidateErrors)
	assert.Equal(t, 0, report.IncompleteSteps)

	// JSON round-trip directly suitable for HTTP API responses.
	raw, err := json.Marshal(report)
	require.NoError(t, err)
	var decoded replay.CompareReport
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.Equal(t, report.Summary, decoded.Summary)
	assert.Equal(t, report.BaselineBinding, decoded.BaselineBinding)
	assert.Equal(t, report.CandidateBinding, decoded.CandidateBinding)
	assert.Equal(t, report.Cost.Delta.DQLCallsDelta, decoded.Cost.Delta.DQLCallsDelta)
	assert.Equal(t, len(report.ChangedOutputs), len(decoded.ChangedOutputs))
}

// TestReplayZeroSideEffectsAndCompileTimeBlocking verifies:
//   - http_request and call_func fail compile-time under ProfileReplay and ProfileShadow (even with WithFuncs(funcs.Funcs));
//   - non-isolated profiles (detect, legacy, judge) are rejected fail-closed;
//   - trigger, signal_emit, push_log record zero real side effects and leave caller's backing store untouched.
func TestReplayZeroSideEffectsAndCompileTimeBlocking(t *testing.T) {
	ctx := context.Background()
	nowMS := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC).UnixMilli()

	// 1. Forbidden external builtins fail compile-time under both ProfileReplay and ProfileShadow.
	for _, profile := range []execctx.ExecutionProfile{execctx.ProfileReplay, execctx.ProfileShadow} {
		for _, tc := range []struct {
			name   string
			script string
		}{
			{name: "http_request", script: `r = http_request("GET", "https://example.com")`},
			{name: "call_func", script: `r = call_func("danger_fn", {"k": "v"})`},
		} {
			t.Run(string(profile)+"_"+tc.name, func(t *testing.T) {
				_, err := replay.Run(ctx, replay.RunRequest{
					Profile: profile,
					Rule: replay.RuleSpec{
						Name:   tc.name + ".p",
						Script: tc.script,
						Funcs:  funcs.Funcs, // Attempt to pass full legacy funcs — MUST still be blocked!
					},
					Steps: []replay.Step{{ExecutionID: "s0", EventTimeMS: nowMS}},
				})
				require.Error(t, err)
				assert.True(t, errors.Is(err, replay.ErrCompileFailed), "expected ErrCompileFailed, got %v", err)

				// Compare must also fail fast at compile time without executing Baseline steps!
				var baselineDQLRan atomic.Int32
				_, cmpErr := replay.Compare(ctx, replay.CompareRequest{
					Profile: profile,
					Baseline: replay.RuleSpec{
						Name:   "ok.p",
						Script: `r = dql("L::ok"); trigger(1, "low")`,
					},
					Candidate: replay.RuleSpec{
						Name:   tc.name + ".p",
						Script: tc.script,
						Funcs:  funcs.Funcs,
					},
					Steps: []replay.Step{{ExecutionID: "s0", EventTimeMS: nowMS}},
					DQLFactory: func(_ context.Context, _ replay.Step, _ int) (dql.DQL, error) {
						baselineDQLRan.Add(1)
						return replay.NewFixtureDQLClient(nil, []int64{nowMS - 1000, nowMS}), nil
					},
				})
				require.Error(t, cmpErr)
				assert.True(t, errors.Is(cmpErr, replay.ErrCompileFailed))
				assert.Zero(t, baselineDQLRan.Load(), "Compare must reject uncompilable candidate before running baseline")
			})
		}
	}

	// 2. Non-isolated profiles are strictly rejected.
	for _, badProfile := range []execctx.ExecutionProfile{
		execctx.ProfileDetect,
		execctx.ProfileLegacy,
		execctx.ProfileJudge,
		execctx.ExecutionProfile("unknown"),
	} {
		_, err := replay.Run(ctx, replay.RunRequest{
			Profile: badProfile,
			Rule:    replay.RuleSpec{Script: `v = lowercase("A")`},
		})
		require.ErrorIs(t, err, replay.ErrInvalidProfile)

		_, err = replay.Compare(ctx, replay.CompareRequest{
			Profile:   badProfile,
			Baseline:  replay.RuleSpec{Script: `v = lowercase("A")`},
			Candidate: replay.RuleSpec{Script: `v = lowercase("A")`},
		})
		require.ErrorIs(t, err, replay.ErrInvalidProfile)
	}

	// 3. trigger(), signal_emit(), push_log(), and state_put() produce ZERO real side effects
	//    and ZERO mutations to caller's backing store or caller's step input maps.
	clk := execctx.NewVirtualClock(time.UnixMilli(nowMS).UTC())
	callerStore := state.NewMemoryStore(state.WithClock(clk))
	part := state.PartitionKey{
		WorkspaceUUID: "ws-prod",
		Mode:          "siem",
		RuleID:        "rule_zero_se",
		PartitionKey:  "__rule__",
		StateEpoch:    1,
	}
	lease, err := callerStore.AcquireLease(ctx, part, "prod-worker", time.Minute, nowMS)
	require.NoError(t, err)
	_, err = callerStore.Commit(ctx, state.CommitRequest{
		Lease:       lease,
		ExecutionID: "prod-seed",
		Mutations: []state.Mutation{
			{Kind: state.OpPut, Namespace: "rule:rule_zero_se", Key: "prod_key", Value: []byte(`"untouched"`), ValueType: "string"},
		},
		NextWatermarkMS:   nowMS,
		AdvanceCheckpoint: true,
		NowMS:             nowMS,
	})
	require.NoError(t, err)
	require.NoError(t, callerStore.ReleaseLease(ctx, lease))

	beforeSnap, err := replay.SnapshotFromStore(ctx, callerStore, part, nowMS)
	require.NoError(t, err)
	beforeSHA := beforeSnap.SHA256

	c := &contract.Contract{
		ID:         "rule_zero_se",
		Version:    1,
		StateEpoch: 1,
		Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
		Outputs: contract.OutputSpec{
			Signals: map[string]contract.SignalSpec{
				"audit_sig": {Stage: 1, MaxHops: 1},
			},
		},
	}

	sideEffectScript := `
ec = exec_context()
inp = ec["input"]
inp["mutated_in_script"] = "should_not_leak"

state_put("prod_key", "hijacked")
state_put("new_replay_key", 123)

pl = push_log({"fields": {"msg": "dryrun"}, "source": "arbiter"}, "audit-idx")
if pl["recorded"] != true || pl["accepted"] != 0 {
    exit()
}
signal_emit("audit_sig", "medium", {"from": "replay"})
trigger(1, "high", {"env": "prod"}, {"log_recorded": pl["recorded"]})
`

	stepInput := map[string]any{"orig": "keep"}
	for _, profile := range []execctx.ExecutionProfile{execctx.ProfileReplay, execctx.ProfileShadow} {
		res, runErr := replay.Run(ctx, replay.RunRequest{
			Profile:         profile,
			Rule:            replay.RuleSpec{Script: sideEffectScript, Contract: c},
			InitialSnapshot: beforeSnap,
			Steps: []replay.Step{
				{
					ExecutionID: "se-step-0",
					EntityID:    "e1",
					EventTimeMS: nowMS + 1000,
					Input:       stepInput,
				},
			},
		})
		require.NoError(t, runErr)
		require.Equal(t, 0, res.ErrorCount)
		require.Len(t, res.Steps, 1)

		st := res.Steps[0]
		require.Len(t, st.Triggers, 1)
		assert.Equal(t, "high", st.Triggers[0].Status)
		assert.Equal(t, true, st.Triggers[0].RelatedData["log_recorded"])
		require.Len(t, st.Signals, 1)
		assert.Equal(t, "audit_sig", st.Signals[0].SignalName)
		assert.Equal(t, "medium", st.Signals[0].Severity)
		// RecordedSideEffects includes push_log, signal_emit, trigger!
		var recordedFuncs []string
		for _, ef := range st.RecordedSideEffects {
			assert.Equal(t, string(execctx.SideEffectRecord), ef.Action)
			recordedFuncs = append(recordedFuncs, ef.FuncName)
		}
		assert.ElementsMatch(t, []string{"push_log", "signal_emit", "trigger"}, recordedFuncs)
		assert.Len(t, st.IsolatedMutations, 2)

		// Verify caller's step input map was NOT mutated.
		assert.Equal(t, map[string]any{"orig": "keep"}, stepInput)
	}

	// Verify caller's backing store & initial snapshot are 100% unchanged!
	afterSnap, err := replay.SnapshotFromStore(ctx, callerStore, part, nowMS)
	require.NoError(t, err)
	assert.Equal(t, beforeSHA, afterSnap.SHA256)
	rec, err := callerStore.Get(ctx, part, "rule:rule_zero_se", "prod_key", nowMS)
	require.NoError(t, err)
	assert.Equal(t, `"untouched"`, string(rec.Value))
	_, err = callerStore.Get(ctx, part, "rule:rule_zero_se", "new_replay_key", nowMS)
	assert.ErrorIs(t, err, state.ErrKeyNotFound)
	require.NoError(t, beforeSnap.VerifySHA256())
}

// TestReplayInitialSnapshotHydrationAndBaselineCandidateIsolation verifies that Baseline and
// Candidate hydrate from deep-cloned isolated MemoryStores, evolve independently without state
// bleed, and respect StateEpoch bumps.
func TestReplayInitialSnapshotHydrationAndBaselineCandidateIsolation(t *testing.T) {
	ctx := context.Background()
	nowMS := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC).UnixMilli()
	clk := execctx.NewVirtualClock(time.UnixMilli(nowMS).UTC())

	prodStore := state.NewMemoryStore(state.WithClock(clk))
	part := state.PartitionKey{
		WorkspaceUUID: "ws-iso",
		Mode:          "siem",
		RuleID:        "rule_iso",
		PartitionKey:  "__rule__",
		StateEpoch:    1,
	}
	lease, err := prodStore.AcquireLease(ctx, part, "prod", time.Minute, nowMS)
	require.NoError(t, err)
	_, err = prodStore.Commit(ctx, state.CommitRequest{
		Lease:       lease,
		ExecutionID: "seed-1",
		Mutations: []state.Mutation{
			{Kind: state.OpPut, Namespace: "rule:rule_iso", Key: "seed_count", Value: []byte(`10`), ValueType: "int64"},
			{Kind: state.OpPut, Namespace: "rule:rule_iso", Key: "shared_flag", Value: []byte(`"prod"`), ValueType: "string"},
		},
		NextWatermarkMS:   nowMS,
		AdvanceCheckpoint: true,
		NowMS:             nowMS,
	})
	require.NoError(t, err)
	require.NoError(t, prodStore.ReleaseLease(ctx, lease))

	snap, err := replay.SnapshotFromStore(ctx, prodStore, part, nowMS)
	require.NoError(t, err)

	baseScript := `
cur = state_get("seed_count")
flag = state_get("shared_flag")
n = 0
if cur["exists"] { n = cur["value"] }
n = n + 1
state_put("seed_count", n)
state_put("baseline_only", true)
trigger(n, "low", {"flag": flag["value"]})
`
	candScript := `
cur = state_get("seed_count")
cand_saw_base = state_get("baseline_only")
n = 0
if cur["exists"] { n = cur["value"] }
n = n + 100
state_put("seed_count", n)
state_del("shared_flag")
state_put("candidate_only", true)
trigger(n, "high", {"saw_base": cand_saw_base["exists"]})
`

	steps := []replay.Step{
		{ExecutionID: "i0", EventTimeMS: nowMS + 1000},
		{ExecutionID: "i1", EventTimeMS: nowMS + 2000},
	}

	report, err := replay.Compare(ctx, replay.CompareRequest{
		InitialSnapshot:    snap,
		Baseline:           replay.RuleSpec{RuleVersion: 1, Script: baseScript},
		Candidate:          replay.RuleSpec{RuleVersion: 2, Script: candScript},
		Steps:              steps,
		IncludeStepDetails: true,
	})
	require.NoError(t, err)

	// Baseline sees seed 10 -> 11 -> 12 and flag == "prod" in both steps.
	require.Len(t, report.BaselineRun.Steps, 2)
	assert.Equal(t, int64(11), report.BaselineRun.Steps[0].Triggers[0].Result)
	assert.Equal(t, int64(12), report.BaselineRun.Steps[1].Triggers[0].Result)
	assert.Equal(t, "prod", report.BaselineRun.Steps[1].Triggers[0].DimensionTags["flag"])

	// Candidate sees seed 10 -> 110 -> 210 and NEVER sees "baseline_only".
	require.Len(t, report.CandidateRun.Steps, 2)
	assert.Equal(t, int64(110), report.CandidateRun.Steps[0].Triggers[0].Result)
	assert.Equal(t, int64(210), report.CandidateRun.Steps[1].Triggers[0].Result)
	assert.Equal(t, "false", report.CandidateRun.Steps[0].Triggers[0].DimensionTags["saw_base"])
	assert.Equal(t, "false", report.CandidateRun.Steps[1].Triggers[0].DimensionTags["saw_base"])

	// Candidate bumped StateEpoch=2 starts fresh without Epoch-1 records and reports only Epoch-2 state.
	epoch2Res, err := replay.Run(ctx, replay.RunRequest{
		InitialSnapshot: snap,
		Rule:            replay.RuleSpec{RuleVersion: 3, StateEpoch: 2, Script: baseScript},
		Steps:           steps[:1],
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), epoch2Res.Steps[0].Triggers[0].Result)
	assert.Equal(t, "null", epoch2Res.Steps[0].Triggers[0].DimensionTags["flag"])
	assert.Equal(t, 2, epoch2Res.FinalState.ActiveKeys, "Epoch-2 state must exclude untouched Epoch-1 snapshot keys")

	// Production store untouched.
	rec, err := prodStore.Get(ctx, part, "rule:rule_iso", "seed_count", nowMS)
	require.NoError(t, err)
	assert.Equal(t, "10", string(rec.Value))
	_, err = prodStore.Get(ctx, part, "rule:rule_iso", "shared_flag", nowMS)
	require.NoError(t, err)
}

// TestReplayContextCancellationAndStepTimeout verifies clean context.Context cancellation
// (pre-cancelled, mid-replay, and mid-VM infinite loop) and isolated per-step timeouts.
func TestReplayContextCancellationAndStepTimeout(t *testing.T) {
	nowMS := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC).UnixMilli()

	// 1. Pre-cancelled context fails immediately.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := replay.Run(cancelledCtx, replay.RunRequest{
		Rule:  replay.RuleSpec{Script: `trigger(1, "low")`},
		Steps: []replay.Step{{ExecutionID: "s0", EventTimeMS: nowMS}},
	})
	require.ErrorIs(t, err, context.Canceled)

	// 2. Mid-replay cancellation stops cleanly after completed steps.
	midCtx, midCancel := context.WithCancel(context.Background())
	defer midCancel()
	midSteps := make([]replay.Step, 5)
	for i := range midSteps {
		midSteps[i] = replay.Step{ExecutionID: fmt.Sprintf("m%d", i), EventTimeMS: nowMS + int64(i)*1000}
	}
	midRes, err := replay.Run(midCtx, replay.RunRequest{
		Rule:  replay.RuleSpec{Script: `r = dql("L::x"); trigger(1, "low")`},
		Steps: midSteps,
		DQLFactory: func(_ context.Context, _ replay.Step, stepIndex int) (dql.DQL, error) {
			if stepIndex == 2 {
				midCancel()
				return nil, context.Canceled
			}
			return replay.NewFixtureDQLClient(nil, []int64{nowMS, nowMS + 1000}), nil
		},
	})
	require.ErrorIs(t, err, context.Canceled)
	require.NotNil(t, midRes)
	assert.Equal(t, 2, midRes.ExecutedSteps)
	assert.Equal(t, 2, midRes.TotalTriggers)

	// 3. Mid-VM infinite loop cancelled by parent context deadline.
	loopCtx, loopCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer loopCancel()
	_, err = replay.Run(loopCtx, replay.RunRequest{
		Rule:   replay.RuleSpec{Script: `for ;; {}`},
		Steps:  []replay.Step{{ExecutionID: "loop", EventTimeMS: nowMS}},
		Limits: replay.Limits{Fuel: 1_000_000_000, StepTimeout: 5 * time.Second},
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// 4. Per-step StepTimeout aborts only the slow step and rolls back its state; next step runs cleanly.
	stepTimeoutScript := `
ec = exec_context()
inp = ec["input"]
if inp["hang"] == true {
    state_put("corrupt", "yes")
    for ;; {}
}
c = state_get("corrupt")
trigger(c["exists"], "low")
`
	res, err := replay.Run(context.Background(), replay.RunRequest{
		Rule: replay.RuleSpec{Script: stepTimeoutScript},
		Steps: []replay.Step{
			{ExecutionID: "t0-hang", EventTimeMS: nowMS, Input: map[string]any{"hang": true}},
			{ExecutionID: "t1-ok", EventTimeMS: nowMS + 1000, Input: map[string]any{"hang": false}},
		},
		Limits: replay.Limits{
			Fuel:        1_000_000_000,
			StepTimeout: 60 * time.Millisecond,
		},
	})
	require.NoError(t, err)
	require.Len(t, res.Steps, 2)
	assert.True(t, res.Steps[0].Aborted)
	assert.True(t, res.Steps[0].TimedOut)
	assert.NotEmpty(t, res.Steps[0].Error)
	assert.Equal(t, 1, res.ErrorCount)
	// Step 1 succeeds and sees ZERO leaked state from timed-out step 0!
	assert.False(t, res.Steps[1].Aborted)
	require.Len(t, res.Steps[1].Triggers, 1)
	assert.Equal(t, false, res.Steps[1].Triggers[0].Result)
}

// TestReplaySandboxLimitsDoSCapsAndIncompleteDQL verifies Fuel exhaustion rollback,
// MaxMemoryBytes isolation, MaxSteps DoS cap, input validation, incomplete DQL fail-closed
// accounting, and bounded stdout truncation.
func TestReplaySandboxLimitsDoSCapsAndIncompleteDQL(t *testing.T) {
	ctx := context.Background()
	nowMS := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC).UnixMilli()

	// 1. MaxSteps DoS cap.
	_, err := replay.Run(ctx, replay.RunRequest{
		Rule:   replay.RuleSpec{Script: `v = 1`},
		Steps:  make([]replay.Step, 5),
		Limits: replay.Limits{MaxSteps: 3},
	})
	require.ErrorIs(t, err, replay.ErrMaxStepsExceeded)

	_, err = replay.Compare(ctx, replay.CompareRequest{
		Baseline:  replay.RuleSpec{Script: `v = 1`},
		Candidate: replay.RuleSpec{Script: `v = 1`},
		Steps:     make([]replay.Step, 4),
		Limits:    replay.Limits{MaxSteps: 2},
	})
	require.ErrorIs(t, err, replay.ErrMaxStepsExceeded)

	// 2. Invalid limits / steps / empty script.
	_, err = replay.Run(ctx, replay.RunRequest{Rule: replay.RuleSpec{Script: ""}})
	require.ErrorIs(t, err, replay.ErrEmptyScript)

	_, err = replay.Run(ctx, replay.RunRequest{
		Rule:   replay.RuleSpec{Script: `v = 1`},
		Limits: replay.Limits{Fuel: -1},
	})
	require.ErrorIs(t, err, replay.ErrInvalidLimits)

	_, err = replay.Run(ctx, replay.RunRequest{
		Rule:  replay.RuleSpec{Script: `v = 1`},
		Steps: []replay.Step{{TimeRange: []int64{2000, 1000}}},
	})
	require.ErrorIs(t, err, replay.ErrInvalidStep)

	// 3. Fuel exhaustion rollback: step 0 puts "dirty" then burns fuel; step 1 sees "dirty" absent.
	fuelScript := `
ec = exec_context()
if ec["input"]["burn"] == true {
    state_put("dirty", "fuel_leak")
    for ;; {}
}
d = state_get("dirty")
trigger(d["exists"], "low")
`
	fuelRes, err := replay.Run(ctx, replay.RunRequest{
		Rule: replay.RuleSpec{Script: fuelScript},
		Steps: []replay.Step{
			{ExecutionID: "f0", EventTimeMS: nowMS, Input: map[string]any{"burn": true}},
			{ExecutionID: "f1", EventTimeMS: nowMS + 1000, Input: map[string]any{"burn": false}},
		},
		Limits: replay.Limits{Fuel: 500},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, fuelRes.ErrorCount)
	assert.True(t, fuelRes.Steps[0].Aborted)
	assert.False(t, fuelRes.Steps[1].Aborted)
	require.Len(t, fuelRes.Steps[1].Triggers, 1)
	assert.Equal(t, false, fuelRes.Steps[1].Triggers[0].Result)

	// 4. Memory limit isolation: string doubling hits MaxMemoryBytes and rolls back.
	memScript := `
ec = exec_context()
if ec["input"]["oom"] == true {
    state_put("oom_dirty", "leak")
    s = "0123456789abcdef"
    for i = 0; i < 20; i += 1 {
        s = s + s
    }
}
d = state_get("oom_dirty")
trigger(d["exists"], "low")
`
	memRes, err := replay.Run(ctx, replay.RunRequest{
		Rule: replay.RuleSpec{Script: memScript},
		Steps: []replay.Step{
			{ExecutionID: "m0", EventTimeMS: nowMS, Input: map[string]any{"oom": true}},
			{ExecutionID: "m1", EventTimeMS: nowMS + 1000, Input: map[string]any{"oom": false}},
		},
		Limits: replay.Limits{Fuel: 1_000_000, MaxMemoryBytes: 16 << 10},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, memRes.ErrorCount)
	assert.True(t, memRes.Steps[0].Aborted)
	require.Len(t, memRes.Steps[1].Triggers, 1)
	assert.Equal(t, false, memRes.Steps[1].Triggers[0].Result)

	// 5. Incomplete DQL fails closed: marks IncompleteSteps, does not commit mutations or emit outputs.
	incScript := `
r = dql("L::logs")
state_put("should_not_commit", "bad")
trigger(1, "high")
`
	cmpInc, err := replay.Compare(ctx, replay.CompareRequest{
		Baseline:  replay.RuleSpec{Script: incScript},
		Candidate: replay.RuleSpec{Script: incScript},
		Steps: []replay.Step{
			{
				ExecutionID: "inc-partial",
				EventTimeMS: nowMS,
				DQLFixtures: map[string]map[string]any{
					"*": {"status_code": 200, "partial": true, "series": []any{}},
				},
			},
			{
				ExecutionID: "inc-503",
				EventTimeMS: nowMS + 1000,
				DQLFixtures: map[string]map[string]any{
					"*": {"status_code": 503, "error_code": "backend_unavailable", "series": []any{}},
				},
			},
			{
				ExecutionID: "ok-after-inc",
				EventTimeMS: nowMS + 2000,
				DQLFixtures: map[string]map[string]any{
					"*": {"status_code": 200, "series": []any{}},
				},
			},
		},
		IncludeStepDetails: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, cmpInc.IncompleteSteps)
	assert.Equal(t, 2, cmpInc.BaselineIncompleteSteps)
	assert.Equal(t, 2, cmpInc.CandidateIncompleteSteps)
	assert.Equal(t, 1, cmpInc.Summary.BaselineTriggers, "only complete step 2 may emit trigger")
	assert.Equal(t, 1, cmpInc.Summary.CandidateTriggers)
	assert.True(t, cmpInc.BaselineRun.Steps[0].Incomplete)
	assert.NotEmpty(t, cmpInc.BaselineRun.Steps[0].RecordedSideEffects, "attempted side effects remain inspectable")
	assert.Equal(t, 1, cmpInc.BaselineState.TotalMutations, "incomplete steps must not commit mutations")

	// 6. Bounded stdout truncation prevents memory DoS from noisy printf scripts.
	noisyScript := `
chunk = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
for i = 0; i < 1200; i += 1 {
    printf("%s", chunk)
}
`
	noisyRes, err := replay.Run(ctx, replay.RunRequest{
		Rule:  replay.RuleSpec{Script: noisyScript},
		Steps: []replay.Step{{ExecutionID: "noisy", EventTimeMS: nowMS}},
	})
	require.NoError(t, err)
	assert.True(t, noisyRes.Steps[0].StdoutTruncated)
	assert.Equal(t, 64<<10, len(noisyRes.Steps[0].Stdout))
}

// TestReplayDQLViewProviderAndSortByEventTime verifies DQLViewProvider preservation through the
// DQL call counter and optional SortByEventTime ordering.
func TestReplayDQLViewProviderAndSortByEventTime(t *testing.T) {
	ctx := context.Background()
	nowMS := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC).UnixMilli()

	viewCli := &mockViewDQL{timeRange: []int64{nowMS - 60000, nowMS}, val: 42}
	script := `
r = dql("L::events")
v = dql_series_first(r, "score")
trigger(v, "medium", {"step_ts": time_now("ms")})
`
	res, err := replay.Run(ctx, replay.RunRequest{
		Rule: replay.RuleSpec{Script: script},
		Steps: []replay.Step{
			{ExecutionID: "late", EventTimeMS: nowMS + 2000, DQLClient: viewCli},
			{ExecutionID: "early", EventTimeMS: nowMS + 1000, DQLClient: viewCli},
		},
		SortByEventTime: true,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(2), res.Cost.TotalDQLCalls)
	assert.Equal(t, int64(2), viewCli.viewCalls.Load(), "counting wrapper must preserve DQLViewProvider")
	require.Len(t, res.Steps, 2)
	assert.Equal(t, "early", res.Steps[0].ExecutionID)
	assert.Equal(t, "late", res.Steps[1].ExecutionID)
	assert.Equal(t, float64(42), res.Steps[0].Triggers[0].Result)
}

// TestReplayConcurrentCompareRaceSafety verifies thread-safety and determinism when many goroutines
// share one Runner, ProgramCache, InitialSnapshot, and Steps slice under -race.
func TestReplayConcurrentCompareRaceSafety(t *testing.T) {
	ctx := context.Background()
	nowMS := time.Date(2026, 12, 29, 17, 0, 0, 0, time.UTC).UnixMilli()

	cache := arbiter.NewProgramCache(64)
	runner := replay.NewRunner(
		replay.WithProgramCache(cache),
		replay.WithDefaultLimits(replay.Limits{MaxSteps: 100, Fuel: 1_000_000}),
	)

	c := &contract.Contract{
		ID:         "rule_concurrent",
		Version:    1,
		StateEpoch: 1,
		Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
		Outputs: contract.OutputSpec{
			Signals: map[string]contract.SignalSpec{
				"conc_sig": {Stage: 1, MaxHops: 1},
			},
		},
	}

	snap := &state.PartitionSnapshot{
		SchemaVersion: state.SnapshotSchemaVersion,
		Partition: state.PartitionKey{
			WorkspaceUUID: "ws-conc",
			Mode:          "siem",
			RuleID:        "rule_concurrent",
			PartitionKey:  "__rule__",
			StateEpoch:    1,
		},
		Records: []state.Record{
			{
				Namespace:   "rule:rule_concurrent",
				Key:         "base",
				Value:       []byte(`5`),
				ValueType:   "int64",
				Version:     1,
				TTLMode:     state.TTLNone,
				UpdatedAtMS: nowMS,
			},
		},
		CreatedAtMS: nowMS,
	}
	digest, err := snap.ComputeSHA256()
	require.NoError(t, err)
	snap.SHA256 = digest

	baseScript := `
ec = exec_context()
b = state_get("base")
n = b["value"] + ec["input"]["x"]
state_put("base", n)
if n >= 7 {
    signal_emit("conc_sig", "medium", {"n": n})
    trigger(n, "medium", {"k": "v"})
}
`
	candScript := `
ec = exec_context()
b = state_get("base")
n = b["value"] + ec["input"]["x"]
state_put("base", n)
if n >= 6 {
    signal_emit("conc_sig", "high", {"n": n})
    trigger(n, "high", {"k": "v"})
}
`

	steps := []replay.Step{
		{ExecutionID: "c0", EntityID: "ent1", EventTimeMS: nowMS + 1000, Input: map[string]any{"x": 1}},
		{ExecutionID: "c1", EntityID: "ent1", EventTimeMS: nowMS + 2000, Input: map[string]any{"x": 1}},
	}

	// 1. Warm up once, then verify 16 concurrent goroutines share ProgramCache cleanly with zero races.
	warmRep, err := runner.Compare(ctx, replay.CompareRequest{
		InitialSnapshot: snap,
		Baseline:        replay.RuleSpec{RuleVersion: 1, Script: baseScript, Contract: c},
		Candidate:       replay.RuleSpec{RuleVersion: 2, Script: candScript, Contract: c},
		Steps:           steps,
	})
	require.NoError(t, err)
	require.NotNil(t, warmRep)

	const goroutines = 16
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	summaries := make([]replay.OutputSummary, goroutines)

	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rep, rerr := runner.Compare(ctx, replay.CompareRequest{
				InitialSnapshot: snap,
				Baseline:        replay.RuleSpec{RuleVersion: 1, Script: baseScript, Contract: c},
				Candidate:       replay.RuleSpec{RuleVersion: 2, Script: candScript, Contract: c},
				Steps:           steps,
			})
			if rerr != nil {
				errs <- rerr
				return
			}
			summaries[idx] = rep.Summary
		}(g)
	}
	wg.Wait()
	close(errs)

	for rerr := range errs {
		require.NoError(t, rerr)
	}
	want := replay.OutputSummary{
		BaselineTriggers:  1,
		CandidateTriggers: 2,
		BaselineSignals:   1,
		CandidateSignals:  2,
		BaselineTotal:     2,
		CandidateTotal:    4,
		MatchedCount:      0,
		ChangedCount:      2, // step 1: medium -> high
		AddedCount:        2, // step 0: candidate fires at n=6, baseline doesn't
		RemovedCount:      0,
	}
	assert.Equal(t, want, warmRep.Summary)
	for i := 0; i < goroutines; i++ {
		assert.Equal(t, want, summaries[i])
	}
	assert.Equal(t, 2, cache.Len(), "shared ProgramCache compiles baseline and candidate once each")
	assert.GreaterOrEqual(t, cache.Stats().Hits, uint64(goroutines*2), "concurrent runs must hit shared ProgramCache")
}

// TestReplaySignalNoDoubleEvalAndCandidateErrors verifies:
//   - signal_emit wrapper does not re-evaluate payload argument expressions;
//   - precompiled CompiledScript fallback still captures signals cleanly;
//   - Compare surfaces CandidateErrors and TotalTimeoutMS accurately.
func TestReplaySignalNoDoubleEvalAndCandidateErrors(t *testing.T) {
	ctx := context.Background()
	nowMS := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC).UnixMilli()

	c := &contract.Contract{
		ID:         "rule_sig_eval",
		Version:    1,
		StateEpoch: 1,
		Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
		Outputs: contract.OutputSpec{
			Signals: map[string]contract.SignalSpec{
				"s1": {Stage: 1, MaxHops: 2},
				"s2": {Stage: 2, MaxHops: 2},
			},
		},
	}

	// State-mutating expression passed as signal_emit payload must execute EXACTLY once!
	sigScript := `
signal_emit("s1", "low", {"v": state_put("eval_count", 1)})
signal_emit("s2", "critical", {"v": state_put("eval_count", 2)})
`
	res, err := replay.Run(ctx, replay.RunRequest{
		Rule:  replay.RuleSpec{Script: sigScript, Contract: c},
		Steps: []replay.Step{{ExecutionID: "se0", EntityID: "ent", EventTimeMS: nowMS}},
	})
	require.NoError(t, err)
	require.Len(t, res.Steps[0].Signals, 2)
	assert.Equal(t, "s1", res.Steps[0].Signals[0].SignalName)
	assert.Equal(t, "low", res.Steps[0].Signals[0].Severity)
	assert.Equal(t, uint8(1), res.Steps[0].Signals[0].Stage)
	assert.Equal(t, int64(1), res.Steps[0].Signals[0].Payload["v"])
	assert.Equal(t, "s2", res.Steps[0].Signals[1].SignalName)
	assert.Equal(t, "critical", res.Steps[0].Signals[1].Severity)
	assert.Equal(t, uint8(2), res.Steps[0].Signals[1].Stage)
	assert.Equal(t, int64(2), res.Steps[0].Signals[1].Payload["v"])

	// Precompiled script (without replay wrapper) still captures signals via RecordedSideEffects fallback.
	precompiled, err := arbiter.Compile("pre.p", `signal_emit("s2", "high", {"k": "v"})`,
		arbiter.WithEngineVM(),
		arbiter.WithProfile(execctx.ProfileReplay),
		arbiter.WithContractDigest(c.Digest()),
	)
	require.NoError(t, err)
	preRes, err := replay.Run(ctx, replay.RunRequest{
		Rule:  replay.RuleSpec{Compiled: precompiled, Contract: c},
		Steps: []replay.Step{{ExecutionID: "pre0", EntityID: "ent", EventTimeMS: nowMS}},
	})
	require.NoError(t, err)
	require.Len(t, preRes.Steps[0].Signals, 1)
	assert.Equal(t, "s2", preRes.Steps[0].Signals[0].SignalName)
	assert.Equal(t, uint8(2), preRes.Steps[0].Signals[0].Stage)

	// Candidate runtime error on step 1 surfaces in CandidateErrors and Baseline's output is reported as Removed.
	cmpErrs, err := replay.Compare(ctx, replay.CompareRequest{
		Baseline: replay.RuleSpec{
			Script: `trigger(1, "high", {"k": "v"})`,
		},
		Candidate: replay.RuleSpec{
			Script: `
ec = exec_context()
if ec["input"]["fail"] == true {
    r = dql("L::missing_client_causes_error")
}
trigger(1, "high", {"k": "v"})
`,
		},
		Steps: []replay.Step{
			{ExecutionID: "e0", TimeRange: []int64{nowMS - 1000, nowMS}, EventTimeMS: nowMS, Input: map[string]any{"fail": false}},
			{ExecutionID: "e1", TimeRange: []int64{nowMS, nowMS + 1000}, EventTimeMS: nowMS + 1000, Input: map[string]any{"fail": true}},
		},
	})
	require.NoError(t, err)
	assert.Empty(t, cmpErrs.BaselineErrors)
	require.Len(t, cmpErrs.CandidateErrors, 1)
	assert.Equal(t, 1, cmpErrs.CandidateErrors[0].StepIndex)
	assert.Equal(t, "e1", cmpErrs.CandidateErrors[0].ExecutionID)
	assert.Equal(t, 1, cmpErrs.IncompleteSteps)
	assert.Equal(t, 1, cmpErrs.Summary.MatchedCount)
	assert.Equal(t, 1, cmpErrs.Summary.RemovedCount)
	assert.Equal(t, 0, cmpErrs.Summary.AddedCount)

	// Compare TotalTimeoutMS expires cleanly on runaway candidate loop.
	_, toErr := replay.Compare(ctx, replay.CompareRequest{
		Baseline:  replay.RuleSpec{Script: `trigger(1, "low")`},
		Candidate: replay.RuleSpec{Script: `for ;; {}`},
		Steps:     []replay.Step{{ExecutionID: "to0", EventTimeMS: nowMS}},
		Limits:    replay.Limits{Fuel: 1_000_000_000, TotalTimeoutMS: 60, StepTimeoutMS: 5000},
	})
	require.ErrorIs(t, toErr, context.DeadlineExceeded)
}
