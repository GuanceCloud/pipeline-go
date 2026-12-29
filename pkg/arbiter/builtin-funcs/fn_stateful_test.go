// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/contract"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestStatefulContract(profile execctx.ExecutionProfile) *contract.Contract {
	c := &contract.Contract{
		ID:         "rule_login_guard",
		Version:    3,
		StateEpoch: 1,
		Execution: contract.ExecutionSpec{
			Profile: profile,
		},
		Windows: map[string]contract.WindowSpec{
			"login_fail_5m": {
				Type:       "sum",
				Duration:   "5m",
				Resolution: "1m",
				GroupBy:    "src_ip",
			},
			"src_ip_1h": {
				Type:       "exact_distinct",
				Duration:   "1h",
				MaxMembers: 128,
			},
		},
		Models: map[string]contract.ModelSpec{
			"user_behavior": {
				Entity: "user",
				Features: map[string]contract.FeatureSpec{
					"bytes_out": {
						Type:       "numeric_stats",
						Direction:  "upper",
						MinSamples: 3,
					},
					"country": {
						Type:          "category_freq",
						MinSamples:    3,
						MaxCategories: 32,
					},
				},
			},
		},
		Drifts: map[string]contract.DriftSpec{
			"dept_drift": {
				Model:      "user_behavior",
				Left:       "current_entity",
				Right:      "peer:dept:eng",
				Features:   []string{"bytes_out", "country"},
				MinSamples: 3,
			},
		},
		Outputs: contract.OutputSpec{
			Signals: map[string]contract.SignalSpec{
				"high_risk_login": {
					Cooldown: "5m",
					Stage:    2,
					MaxHops:  1,
				},
			},
		},
	}
	if profile != execctx.ProfileJudge {
		c.State = contract.StateSpec{
			TTL:      "24h",
			TTLMode:  "sliding",
			MaxKeys:  1000,
			MaxBytes: 1024 * 1024,
		}
		m := c.Models["user_behavior"]
		m.Gate = &contract.GateSpec{
			MaxAnomalyScore: contract.Float64Ptr(0.75),
		}
		c.Models["user_behavior"] = m
	}
	return c
}

func newTestSession(t *testing.T, profile execctx.ExecutionProfile, store state.StateStore, clk execctx.Clock) (*session.DecisionSession, *execctx.Context, *contract.Contract) {
	t.Helper()
	if clk == nil {
		clk = execctx.NewVirtualClock(time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC))
	}
	if store == nil {
		store = state.NewMemoryStore(state.WithClock(clk))
	}
	ec := &execctx.Context{
		WorkspaceUUID: "ws-001",
		RuleID:        "rule_login_guard",
		RuleVersion:   3,
		StateEpoch:    1,
		TenantEpoch:   2,
		PartitionKey:  "p-0",
		ExecutionID:   "exec-100",
		DedupKey:      "dedup-100",
		Profile:       profile,
		Window: execctx.TimeWindow{
			StartMS: clk.Now().Add(-5 * time.Minute).UnixMilli(),
			EndMS:   clk.Now().UnixMilli(),
		},
		WatermarkMS: clk.Now().UnixMilli(),
		EntityType:  "user",
		EntityID:    "alice",
		PeerGroups:  []string{"dept:eng"},
		EventID:     "evt-default",
		EventTimeMS: clk.Now().UnixMilli(),
		Input: map[string]any{
			"user":   "alice",
			"src_ip": "10.0.0.1",
		},
		Clock: clk,
	}
	c := newTestStatefulContract(profile)
	sess, err := session.New(ec, c, store)
	require.NoError(t, err)
	return sess, ec, c
}

func runScriptWithFuncs(t *testing.T, fns map[string]*runtimev2.Fn, script string, private map[runtimev2.TaskP]any) (string, error) {
	t.Helper()
	s, err := engine.ParseV2("test.p", script, fns)
	if err != nil {
		return "", err
	}
	if private == nil {
		private = map[runtimev2.TaskP]any{}
	}
	stdout := bytes.NewBuffer(nil)
	private[PStdout] = stdout
	if _, ok := private[POptions]; !ok {
		private[POptions] = &opt.Option{}
	}
	if _, ok := private[PTrigger]; !ok {
		private[PTrigger] = trigger.NewTr()
	}
	if runErr := s.Run(nil, runtimev2.WithPrivate(private)); runErr != nil {
		return stdout.String(), runErr
	}
	return stdout.String(), nil
}

type failingGetStore struct {
	state.StateStore
	getErr error
}

func (f *failingGetStore) Get(ctx context.Context, partition state.PartitionKey, namespace, key string, nowMS int64) (*state.Record, error) {
	return nil, f.getErr
}

func TestStatefulFuncsParamDefs(t *testing.T) {
	assert.Len(t, Funcs, 44)
	assert.Len(t, FnExps, 44)
	sf := StatefulFuncs()
	assert.Len(t, sf, 10)
	assert.Len(t, StatefulFnExps, 10)

	newNames := []string{
		"exec_context",
		"state_get",
		"state_put",
		"state_del",
		"win_sum",
		"win_uniq",
		"model_eval",
		"model_eval_update",
		"model_drift",
		"signal_emit",
	}
	for _, name := range newNames {
		assert.NotContains(t, Funcs, name, "unprofiled Legacy Funcs must NOT contain stateful function %s", name)
		fn, ok := sf[name]
		require.True(t, ok, "missing function %s in StatefulFuncs()", name)
		assert.NoError(t, runtimev2.CheckFnParamDef(fn.Desc.Params), "invalid param def for %s", name)
		_, hasExp := StatefulFnExps[name]
		assert.True(t, hasExp, "missing example %s in StatefulFnExps", name)
	}
}

func TestFnExecContext(t *testing.T) {
	sess, ec, _ := newTestSession(t, execctx.ProfileDetect, nil, nil)

	t.Run("from_PSession", func(t *testing.T) {
		out, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `
ec = exec_context()
printf("%s|%s|%d|%s|%s|%d", ec["workspace_uuid"], ec["rule_id"], ec["rule_version"], ec["profile"], ec["entity_id"], ec["now_ms"])
`, map[runtimev2.TaskP]any{PSession: sess})
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf("ws-001|rule_login_guard|3|detect|alice|%d", ec.NowMS()), out)
	})

	t.Run("fallback_to_PExecContext", func(t *testing.T) {
		out, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `
ec = exec_context()
printf("%s:%s", ec["rule_id"], ec["input"]["user"])
`, map[runtimev2.TaskP]any{PExecContext: ec})
		require.NoError(t, err)
		assert.Equal(t, "rule_login_guard:alice", out)
	})

	t.Run("missing_context_fails_closed", func(t *testing.T) {
		_, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `ec = exec_context()`, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing execution context")
	})
}

func TestFnStateGetPutDelAndCAS(t *testing.T) {
	clk := execctx.NewVirtualClock(time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))
	sess, _, _ := newTestSession(t, execctx.ProfileDetect, store, clk)

	script := `
r0 = state_get("k_int")
v1 = state_put("k_int", 42)
r1 = state_get("k_int")
v2 = state_put("k_int", 99, v1)
r2 = state_get("k_int")

state_put("k_float", 3.5)
rf = state_get("k_float")
state_put("k_bool", true)
rb = state_get("k_bool")
state_put("k_str", "hello")
rs = state_get("k_str")
state_put("k_list", ["a", "b"])
rl = state_get("k_list")
state_put("k_map", {"risk": "high"})
rm = state_get("k_map")

deleted = state_del("k_int")
r3 = state_get("k_int")

printf("%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v|%v",
	r0["exists"], r0["value"] == nil,
	v1, r1["value"], v2, r2["value"],
	rf["value"], rb["value"], rs["value"], len(rl["value"]), rm["value"]["risk"],
	deleted)
if !r3["exists"] {
	printf("|gone")
}
if r1["expires_at_ms"] > 0 {
	printf("|ttl")
}
`
	out, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), script, map[runtimev2.TaskP]any{
		PSession: sess,
	})
	require.NoError(t, err)
	assert.Equal(t, "false|true|1|42|2|99|3.5|true|hello|2|high|true|gone|ttl", out)

	t.Run("cas_conflict_fails_closed_on_commit", func(t *testing.T) {
		ecSeed := &execctx.Context{
			WorkspaceUUID: "ws-001",
			RuleID:        "rule_login_guard",
			RuleVersion:   3,
			StateEpoch:    1,
			PartitionKey:  "p-cas",
			ExecutionID:   "exec-cas-1",
			Profile:       execctx.ProfileDetect,
			Clock:         clk,
		}
		c := newTestStatefulContract(execctx.ProfileDetect)
		part := state.PartitionKeyFromContext(ecSeed)
		lease, err := store.AcquireLease(context.Background(), part, "worker-cas", 60*time.Second, clk.Now().UnixMilli())
		require.NoError(t, err)

		// Commit initial version 1.
		seedSess, err := session.New(ecSeed, c, store)
		require.NoError(t, err)
		out, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `
v1 = state_put("cas_key", "v1")
printf("%d", v1)
`, map[runtimev2.TaskP]any{PSession: seedSess})
		require.NoError(t, err)
		assert.Equal(t, "1", out)
		_, err = seedSess.Commit(context.Background(), lease, clk.Now().UnixMilli(), "c1", true)
		require.NoError(t, err)

		// Attempt CAS write with stale expected_version=999 -> fails closed on Commit with ErrCASConflict.
		ecBad := *ecSeed
		ecBad.ExecutionID = "exec-cas-2"
		badSess, err := session.New(&ecBad, c, store)
		require.NoError(t, err)
		_, err = runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `
state_put("cas_key", "v2_stale", expected_version=999)
`, map[runtimev2.TaskP]any{PSession: badSess})
		require.NoError(t, err)
		_, err = badSess.Commit(context.Background(), lease, clk.Now().UnixMilli(), "c2", true)
		require.ErrorIs(t, err, state.ErrCASConflict)

		// Attempt CAS write with matching expected_version=1 -> succeeds and increments version to 2.
		ecGood := *ecSeed
		ecGood.ExecutionID = "exec-cas-3"
		goodSess, err := session.New(&ecGood, c, store)
		require.NoError(t, err)
		out, err = runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `
v2 = state_put("cas_key", "v2_ok", expected_version=1)
rec = state_get("cas_key")
printf("%d|%s", v2, rec["value"])
`, map[runtimev2.TaskP]any{PSession: goodSess})
		require.NoError(t, err)
		assert.Equal(t, "2|v2_ok", out)
		_, err = goodSess.Commit(context.Background(), lease, clk.Now().UnixMilli(), "c3", true)
		require.NoError(t, err)
	})

	t.Run("nil_value_rejected", func(t *testing.T) {
		sess2, _, _ := newTestSession(t, execctx.ProfileDetect, store, clk)
		_, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `
state_put("bad_key", nil)
`, map[runtimev2.TaskP]any{PSession: sess2})
		require.Error(t, err)
	})

	t.Run("missing_session_fails_closed", func(t *testing.T) {
		for _, script := range []string{
			`state_get("a")`,
			`state_put("a", 1)`,
			`state_del("a")`,
		} {
			_, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), script, nil)
			require.Error(t, err, "script %s should fail without session", script)
		}
	})
}

func TestFnStateGetFailClosedOnStorageUnavailable(t *testing.T) {
	clk := execctx.NewVirtualClock(time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC))
	base := state.NewMemoryStore(state.WithClock(clk))
	broken := &failingGetStore{
		StateStore: base,
		getErr:     state.ErrStorageUnavailable,
	}
	sess, _, _ := newTestSession(t, execctx.ProfileDetect, broken, clk)

	out, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `
rec = state_get("actor:alice")
printf("exists=%v", rec["exists"])
`, map[runtimev2.TaskP]any{PSession: sess})

	require.Error(t, err, "storage error must fail closed and NOT mask as exists=false")
	assert.Contains(t, err.Error(), state.ErrStorageUnavailable.Error())
	assert.Empty(t, out)
}

func TestFnWindows(t *testing.T) {
	clk := execctx.NewVirtualClock(time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))
	sess, _, _ := newTestSession(t, execctx.ProfileDetect, store, clk)

	out, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `
s0 = win_sum("login_fail_5m")
s1 = win_sum("login_fail_5m", "10.0.0.1", 1, "e1")
s2 = win_sum("login_fail_5m", "10.0.0.1", 2.5, "e2")
s3 = win_sum("login_fail_5m", "10.0.0.1", 10, "e1")
s4 = win_sum("login_fail_5m", entity_key="10.0.0.1")

u0 = win_uniq("src_ip_1h")
u1 = win_uniq("src_ip_1h", "alice", "10.0.0.1")
u2 = win_uniq("src_ip_1h", "alice", "10.0.0.2")
u3 = win_uniq("src_ip_1h", "alice", "10.0.0.1")
u4 = win_uniq("src_ip_1h", entity_key="alice")

printf("%.1f|%.1f|%.1f|%.1f|%.1f|%d|%d|%d|%d|%d", s0, s1, s2, s3, s4, u0, u1, u2, u3, u4)
`, map[runtimev2.TaskP]any{PSession: sess})

	require.NoError(t, err)
	assert.Equal(t, "0.0|1.0|3.5|3.5|3.5|0|1|2|2|2", out)

	t.Run("missing_session_fails_closed", func(t *testing.T) {
		_, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `win_sum("login_fail_5m")`, nil)
		require.Error(t, err)
		_, err = runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `win_uniq("src_ip_1h")`, nil)
		require.Error(t, err)
	})
}

func TestFnModelsAndDrift(t *testing.T) {
	clk := execctx.NewVirtualClock(time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))
	sess, _, _ := newTestSession(t, execctx.ProfileDetect, store, clk)

	// Train alice and peer:dept:eng with >=5 normal samples, then evaluate anomaly & drift.
	script := `
cold = model_eval("user_behavior", {"bytes_out": 100.0, "country": "US"})

r1 = model_eval_update("user_behavior", {"bytes_out": 100.0, "country": "US"})
model_eval_update("user_behavior", {"bytes_out": 105.0, "country": "US"})
model_eval_update("user_behavior", {"bytes_out": 95.0, "country": "US"})
model_eval_update("user_behavior", {"bytes_out": 102.0, "country": "US"})
model_eval_update("user_behavior", {"bytes_out": 98.0, "country": "US"})
r6 = model_eval_update("user_behavior", {"bytes_out": 101.0, "country": "US"})

model_eval_update("user_behavior", {"bytes_out": 500.0, "country": "DE"}, entity_key="peer:dept:eng")
model_eval_update("user_behavior", {"bytes_out": 510.0, "country": "DE"}, entity_key="peer:dept:eng")
model_eval_update("user_behavior", {"bytes_out": 490.0, "country": "DE"}, entity_key="peer:dept:eng")
model_eval_update("user_behavior", {"bytes_out": 505.0, "country": "DE"}, entity_key="peer:dept:eng")
model_eval_update("user_behavior", {"bytes_out": 495.0, "country": "DE"}, entity_key="peer:dept:eng")

anom = model_eval("user_behavior", {"bytes_out": 10000.0, "country": "RU"})
gated = model_eval_update("user_behavior", {"bytes_out": 10000.0, "country": "RU"})
drift = model_drift("dept_drift")
drift_override = model_drift("dept_drift", left_entity="alice", right_entity="peer:dept:eng")

out = {
	"cold_status": cold["status"],
	"r1_learning": r1["learning"],
	"r6_status": r6["status"],
	"r6_maturity": r6["maturity"],
	"anom_score": anom["score"],
	"gated_flag": gated["gated"],
	"drift_status": drift["status"],
	"drift_score": drift["score"],
	"drift_override_status": drift_override["status"],
}
j, _ = dump_json(out)
printf("%s", j)
`
	out, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), script, map[runtimev2.TaskP]any{
		PSession: sess,
	})
	require.NoError(t, err)

	var res map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &res))
	assert.Equal(t, "cold", res["cold_status"])
	assert.Equal(t, "applied", res["r1_learning"])
	assert.Equal(t, "ok", res["r6_status"])
	assert.Equal(t, "mature", res["r6_maturity"])
	assert.Greater(t, res["anom_score"].(float64), 0.75)
	assert.Equal(t, true, res["gated_flag"])
	assert.Equal(t, "ok", res["drift_status"])
	assert.Greater(t, res["drift_score"].(float64), 0.0)
	assert.Equal(t, "ok", res["drift_override_status"])

	t.Run("missing_session_fails_closed", func(t *testing.T) {
		for _, s := range []string{
			`model_eval("user_behavior", {"bytes_out": 1})`,
			`model_eval_update("user_behavior", {"bytes_out": 1})`,
			`model_drift("dept_drift")`,
		} {
			_, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), s, nil)
			require.Error(t, err)
		}
	})
}

func TestFnSignalEmit(t *testing.T) {
	clk := execctx.NewVirtualClock(time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))
	sess, ec, _ := newTestSession(t, execctx.ProfileDetect, store, clk)

	out, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `
s1 = signal_emit("high_risk_login")
s2 = signal_emit("high_risk_login", "critical", {"reason": "impossible_travel"})
j, _ = dump_json([s1, s2])
printf("%s", j)
`, map[runtimev2.TaskP]any{PSession: sess})
	require.NoError(t, err)

	var sigs []map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &sigs))
	require.Len(t, sigs, 2)

	assert.Equal(t, "high_risk_login", sigs[0]["signal_name"])
	assert.Equal(t, "medium", sigs[0]["severity"])
	assert.Equal(t, float64(2), sigs[0]["stage"])
	assert.NotEmpty(t, sigs[0]["signal_id"])
	assert.NotEmpty(t, sigs[0]["output_id"])

	assert.Equal(t, "high_risk_login", sigs[1]["signal_name"])
	assert.Equal(t, "critical", sigs[1]["severity"])
	assert.Equal(t, float64(2), sigs[1]["stage"])
	assert.NotEqual(t, sigs[0]["signal_id"], sigs[1]["signal_id"])

	// Commit and verify cooldown suppresses the duplicate signal in same window.
	part := state.PartitionKeyFromContext(ec)
	lease, err := store.AcquireLease(context.Background(), part, "worker-1", 60*time.Second, ec.NowMS())
	require.NoError(t, err)
	outcome, err := sess.Commit(context.Background(), lease, ec.NowMS(), "c1", true)
	require.NoError(t, err)
	assert.Len(t, outcome.EmittedSignals, 1)
	assert.Len(t, outcome.SuppressedSignals, 1)

	t.Run("undeclared_signal_fails_closed", func(t *testing.T) {
		sess2, _, _ := newTestSession(t, execctx.ProfileDetect, store, clk)
		_, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `signal_emit("unknown_sig")`, map[runtimev2.TaskP]any{
			PSession: sess2,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "undeclared signal")
	})

	t.Run("missing_session_fails_closed", func(t *testing.T) {
		_, err := runScriptWithFuncs(t, FuncsForProfile(execctx.ProfileDetect), `signal_emit("high_risk_login")`, nil)
		require.Error(t, err)
	})
}

func TestFuncsForProfileIsolation(t *testing.T) {
	legacy := FuncsForProfile(execctx.ProfileLegacy)
	detect := FuncsForProfile(execctx.ProfileDetect)
	judge := FuncsForProfile(execctx.ProfileJudge)
	replay := FuncsForProfile(execctx.ProfileReplay)
	shadow := FuncsForProfile(execctx.ProfileShadow)
	unknown := FuncsForProfile(execctx.ExecutionProfile("unknown"))

	assert.Len(t, legacy, 44)
	assert.Len(t, detect, 51)
	assert.Len(t, judge, 46)
	assert.Len(t, replay, 52)
	assert.Len(t, shadow, 52)
	assert.Empty(t, unknown)

	// Detect must exclude push_log, http_request, and call_func at compile time.
	for _, denied := range []string{"push_log", "http_request", "call_func"} {
		assert.NotContains(t, detect, denied)
		_, err := engine.ParseV2("detect_denied.p", denied+`()`, detect)
		require.Error(t, err, "detect profile must reject %s", denied)
	}

	// Legacy must not expose any of the 10 new functions.
	newFuncs := []string{
		"exec_context", "state_get", "state_put", "state_del",
		"win_sum", "win_uniq",
		"model_eval", "model_eval_update", "model_drift",
		"signal_emit",
	}
	for _, name := range newFuncs {
		assert.NotContains(t, legacy, name)
		assert.Contains(t, detect, name)
		assert.Contains(t, replay, name)
		assert.Contains(t, shadow, name)
	}

	// Legacy parse rejects new stateful functions.
	_, err := engine.ParseV2("legacy_fail.p", `state_get("k")`, legacy)
	require.Error(t, err)
	_, err = engine.ParseV2("legacy_ok.p", `printf("%s", lowercase("OK"))`, legacy)
	require.NoError(t, err)

	// Judge must forbid mutating & external-action functions at parse time.
	judgeForbidden := []string{
		`state_put("k", 1)`,
		`state_del("k")`,
		`model_eval_update("user_behavior", {"bytes_out": 1})`,
		`signal_emit("high_risk_login")`,
		`http_request("GET", "http://example.com")`,
		`call_func("echo", {})`,
		`push_log({"fields": {"a": 1}})`,
		`trigger(1)`,
	}
	for _, script := range judgeForbidden {
		_, err := engine.ParseV2("judge_forbidden.p", script, judge)
		require.Error(t, err, "judge profile must reject: %s", script)
	}

	// Judge keeps read-only stateful/model/window functions and blocks runtime writes.
	judgeAllowed := []string{"exec_context", "state_get", "win_sum", "win_uniq", "model_eval", "model_drift"}
	for _, name := range judgeAllowed {
		assert.Contains(t, judge, name)
	}
	judgeSess, _, _ := newTestSession(t, execctx.ProfileJudge, nil, nil)
	out, err := runScriptWithFuncs(t, judge, `
ec = exec_context()
st = state_get("missing")
ws = win_sum("login_fail_5m")
wu = win_uniq("src_ip_1h")
me = model_eval("user_behavior", {"bytes_out": 100})
md = model_drift("dept_drift")
printf("%s|%v|%.0f|%d|%s|%s", ec["profile"], st["exists"], ws, wu, me["status"], md["drift_status"])
`, map[runtimev2.TaskP]any{PSession: judgeSess})
	require.NoError(t, err)
	assert.Equal(t, "judge|false|0|0|cold|stable", out)

	// Attempting window mutation in Judge fails closed with ErrReadOnly.
	_, err = runScriptWithFuncs(t, judge, `win_sum("login_fail_5m", "10.0.0.1", 1)`, map[runtimev2.TaskP]any{PSession: judgeSess})
	require.Error(t, err)
	assert.Contains(t, err.Error(), state.ErrReadOnly.Error())
	_, err = runScriptWithFuncs(t, judge, `win_uniq("src_ip_1h", "alice", "10.0.0.1")`, map[runtimev2.TaskP]any{PSession: judgeSess})
	require.Error(t, err)
	assert.Contains(t, err.Error(), state.ErrReadOnly.Error())

	// Replay and Shadow cannot parse/call http_request or call_func.
	for _, prof := range []execctx.ExecutionProfile{execctx.ProfileReplay, execctx.ProfileShadow} {
		pf := FuncsForProfile(prof)
		assert.NotContains(t, pf, "http_request")
		assert.NotContains(t, pf, "call_func")

		_, err := engine.ParseV2("iso_http.p", `http_request("GET", "http://example.com")`, pf)
		require.Error(t, err)
		_, err = engine.ParseV2("iso_call.p", `call_func("echo", {})`, pf)
		require.Error(t, err)

		// Isolated session allows state_put & signal_emit in sandbox without production commit.
		isoSess, _, _ := newTestSession(t, prof, nil, nil)
		out, err := runScriptWithFuncs(t, pf, `
v = state_put("sim_key", "sim_val")
sig = signal_emit("high_risk_login", "high", {"sim": true})
printf("%d|%s", v, sig["signal_name"])
`, map[runtimev2.TaskP]any{PSession: isoSess})
		require.NoError(t, err)
		assert.Equal(t, "1|high_risk_login", out)
	}

	// Immutability: mutating returned map must not affect future FuncsForProfile calls.
	delete(detect, "state_get")
	detectAgain := FuncsForProfile(execctx.ProfileDetect)
	assert.Len(t, detectAgain, 51)
	assert.Contains(t, detectAgain, "state_get")
}

func TestStatefulDocExamples(t *testing.T) {
	examples := []*FuncExample{
		cExecContext,
		cStateGet,
		cStatePut,
		cStateDel,
		cWinSum,
		cWinUniq,
		cModelEval,
		cModelEvalUpdate,
		cModelDrift,
		cSignalEmit,
	}
	detectFns := FuncsForProfile(execctx.ProfileDetect)
	for _, exp := range examples {
		t.Run(exp.FnName, func(t *testing.T) {
			for _, prog := range exp.Progs {
				sess, _, _ := newTestSession(t, execctx.ProfileDetect, nil, nil)
				out, err := runScriptWithFuncs(t, detectFns, prog.Script, map[runtimev2.TaskP]any{
					PSession: sess,
				})
				require.NoError(t, err)
				assert.Equal(t, prog.Stdout, out)
			}
		})
	}
}
