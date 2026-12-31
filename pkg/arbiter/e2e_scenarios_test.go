// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package arbiter_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter"
	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/contract"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestE2E_SIEM24h_BruteForceAndSpray_WithRedisAndSnapshotRecovery(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))

	contractYAML := `
id: siem_auth_bruteforce_spray
version: 1
state_epoch: 1
execution:
  profile: detect
  trigger: scheduled_incremental
  interval: 1m
  allowed_lateness: 2m
state:
  ttl: 24h
  ttl_mode: fixed
windows:
  failed_by_account:
    type: sum
    duration: 24h
    resolution: 5m
    dedup_by: event_id
    group_by: account_id
  failed_accounts_by_ip:
    type: exact_distinct
    duration: 24h
    max_members: 2048
    group_by: source_ip
outputs:
  signals:
    brute_force_detected:
      cooldown: 1h
      stage: 1
      max_hops: 1
    password_spray_detected:
      cooldown: 1h
      stage: 1
      max_hops: 1
`
	c, err := contract.ParseYAML([]byte(contractYAML))
	require.NoError(t, err)

	script := `
ctx = exec_context()
ev = ctx["input"]

acct_fails = win_sum("failed_by_account", ev["account_id"], 1.0, ctx["event_id"])
if acct_fails >= 20.0 {
    signal_emit("brute_force_detected", "high", {
        "account_id": ev["account_id"],
        "failed_24h": acct_fails,
        "source_ip": ev["source_ip"]
    })
}

ip_targets = win_uniq("failed_accounts_by_ip", ev["source_ip"], ev["account_id"])
if ip_targets >= 20 {
    signal_emit("password_spray_detected", "critical", {
        "source_ip": ev["source_ip"],
        "distinct_accounts_24h": ip_targets
    })
}
`
	report := contract.CheckScript(c, script, funcs.FuncsForProfile(execctx.ProfileDetect))
	require.True(t, report.Valid, "contract static check failed: %+v", report.Issues)

	mockRedis := state.NewMockRedisClient(state.WithMockClock(clk))
	redisStore := state.NewRedisStore(mockRedis, state.WithRedisClock(clk))
	snapStore := state.NewMemorySnapshotStore()
	snapMgr := state.NewSnapshotManager(redisStore, snapStore, state.WithSnapshotClock(clk))

	part := state.PartitionKey{
		WorkspaceUUID: "ws_prod_001",
		RuleID:        c.ID,
		PartitionKey:  "__rule__",
		StateEpoch:    1,
	}

	runEvent := func(execID, eventID, accountID, sourceIP string) *session.CommitOutcome {
		lease, err := redisStore.AcquireLease(ctx, part, "worker-1", 30*time.Second, clk.Now().UnixMilli())
		require.NoError(t, err)
		defer func() { _ = redisStore.ReleaseLease(ctx, lease) }()

		ec := &execctx.Context{
			WorkspaceUUID: part.WorkspaceUUID,
			RuleID:        c.ID,
			RuleVersion:   c.Version,
			StateEpoch:    c.StateEpoch,
			PartitionKey:  part.PartitionKey,
			ExecutionID:   execID,
			Profile:       execctx.ProfileDetect,
			EventID:       eventID,
			EventTimeMS:   clk.Now().UnixMilli(),
			Clock:         clk,
			Input: map[string]any{
				"account_id": accountID,
				"source_ip":  sourceIP,
			},
		}
		sess, err := session.New(ec, c, redisStore)
		require.NoError(t, err)

		err = arbiter.Run("siem.p", script,
			arbiter.WithProfile(execctx.ProfileDetect),
			arbiter.WithSession(sess),
		)
		require.NoError(t, err)

		out, err := sess.Commit(ctx, lease, clk.Now().UnixMilli(), "cursor_"+execID, true)
		require.NoError(t, err)
		return out
	}

	// 1. 19 distinct failed logins -> 0 brute force alerts.
	for i := 1; i <= 19; i++ {
		clk.Advance(2 * time.Second)
		out := runEvent(fmt.Sprintf("exec_%d", i), fmt.Sprintf("evt_%d", i), "alice", "203.0.113.10")
		assert.Empty(t, out.EmittedSignals)
	}

	// 2. Duplicate event_id re-ingested 10 times -> still 19, 0 alerts!
	for r := 0; r < 10; r++ {
		clk.Advance(time.Second)
		out := runEvent(fmt.Sprintf("exec_dup_%d", r), "evt_19", "alice", "203.0.113.10")
		assert.Empty(t, out.EmittedSignals)
	}

	// 3. Persist async snapshot to Object Storage, then WIPE Redis completely (simulate Redis restart!).
	_, err = snapMgr.SavePartition(ctx, part, clk.Now().UnixMilli())
	require.NoError(t, err)
	mockRedis.FlushAll()

	// Verify Redis is completely empty before restore.
	_, err = redisStore.Get(ctx, part, "win:failed_by_account", "alice", clk.Now().UnixMilli())
	assert.ErrorIs(t, err, state.ErrKeyNotFound)

	// Restore partition from Object Storage snapshot (SHA-256 verified!).
	restored, err := snapMgr.RestorePartition(ctx, part, clk.Now().UnixMilli())
	require.NoError(t, err)
	assert.Greater(t, restored.WatermarkMS, int64(0))

	// 4. 20th failed login AFTER Redis restart recovery -> immediately hits 20 and fires brute_force_detected!
	clk.Advance(2 * time.Second)
	out20 := runEvent("exec_20", "evt_20", "alice", "203.0.113.10")
	require.Len(t, out20.EmittedSignals, 1)
	assert.Equal(t, "brute_force_detected", out20.EmittedSignals[0].SignalName)
	assert.Equal(t, "high", out20.EmittedSignals[0].Severity)
	assert.Equal(t, 20.0, out20.EmittedSignals[0].Payload["failed_24h"])

	// 5. 21st failed login within 1h cooldown -> atomically suppressed!
	clk.Advance(5 * time.Second)
	out21 := runEvent("exec_21", "evt_21", "alice", "203.0.113.10")
	assert.Empty(t, out21.EmittedSignals)
	require.Len(t, out21.SuppressedSignals, 1)

	// 6. Password spray across 19 more distinct accounts from same IP (total 20 distinct accounts).
	for i := 2; i <= 19; i++ {
		clk.Advance(time.Second)
		out := runEvent(fmt.Sprintf("spray_%d", i), fmt.Sprintf("sevt_%d", i), fmt.Sprintf("user_%d", i), "203.0.113.10")
		assert.Empty(t, out.EmittedSignals)
	}
	clk.Advance(time.Second)
	outSpray := runEvent("spray_20", "sevt_20", "user_20", "203.0.113.10")
	require.Len(t, outSpray.EmittedSignals, 1)
	assert.Equal(t, "password_spray_detected", outSpray.EmittedSignals[0].SignalName)
	assert.Equal(t, "critical", outSpray.EmittedSignals[0].Severity)
	assert.Equal(t, int64(20), outSpray.EmittedSignals[0].Payload["distinct_accounts_24h"])
}

func TestE2E_JudgeProfile_ReadOnlyAndVirtualClockDeterminism(t *testing.T) {
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 24, 8, 30, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))

	ec := &execctx.Context{
		WorkspaceUUID: "ws_judge",
		RuleID:        "release_verify",
		StateEpoch:    1,
		PartitionKey:  "__rule__",
		ExecutionID:   "judge_1",
		Profile:       execctx.ProfileJudge,
		Clock:         clk,
	}
	sess, err := session.New(ec, nil, store)
	require.NoError(t, err)

	// 1. Judge profile forbids state_put, signal_emit, http_request at parse time!
	for _, forbidden := range []string{
		`state_put("k", 1)`,
		`signal_emit("s", "high", {})`,
		`http_request("GET", "https://example.com")`,
	} {
		err := arbiter.Run("bad_judge.p", forbidden,
			arbiter.WithProfile(execctx.ProfileJudge),
			arbiter.WithSession(sess),
		)
		assert.Error(t, err, "judge profile must reject: %s", forbidden)
	}

	// 2. Virtual clock determinism through time_now("ms") and exec_context().
	okScript := `
c = exec_context()
now_ms = time_now("ms")
if now_ms != c["now_ms"] {
    exit()
}
`
	err = arbiter.Run("ok_judge.p", okScript,
		arbiter.WithProfile(execctx.ProfileJudge),
		arbiter.WithSession(sess),
	)
	require.NoError(t, err)
}

type e2eContextExitSignal struct {
	ctx context.Context
}

func (s e2eContextExitSignal) ExitSignal() bool {
	return s.ctx != nil && s.ctx.Err() != nil
}

func TestHardening_P0_04_WithFuncsCannotWidenProfile(t *testing.T) {
	// Regardless of option ordering, WithFuncs(funcs.Funcs) MUST NOT re-enable
	// forbidden functions in ProfileJudge or ProfileReplay.
	err := arbiter.Run("judge_widen_after.p", `state_put("k", 1)`,
		arbiter.WithProfile(execctx.ProfileJudge),
		arbiter.WithFuncs(funcs.Funcs),
	)
	require.Error(t, err)

	err = arbiter.Run("judge_widen_before.p", `http_request("GET", "https://example.com")`,
		arbiter.WithFuncs(funcs.Funcs),
		arbiter.WithProfile(execctx.ProfileJudge),
	)
	require.Error(t, err)

	err = arbiter.Run("replay_widen.p", `http_request("GET", "https://example.com")`,
		arbiter.WithProfile(execctx.ProfileReplay),
		arbiter.WithFuncs(funcs.Funcs),
	)
	require.Error(t, err)

	// WithFuncs CAN narrow a profile to a smaller subset.
	err = arbiter.Run("judge_narrow_ok.p", `v = lowercase("ABC")`,
		arbiter.WithProfile(execctx.ProfileJudge),
		arbiter.WithFuncs(map[string]*runtimev2.Fn{
			"lowercase": funcs.Funcs["lowercase"],
		}),
	)
	require.NoError(t, err)

	err = arbiter.Run("judge_narrow_blocks_unlisted.p", `v = uppercase("abc")`,
		arbiter.WithProfile(execctx.ProfileJudge),
		arbiter.WithFuncs(map[string]*runtimev2.Fn{
			"lowercase": funcs.Funcs["lowercase"],
		}),
	)
	require.Error(t, err)

	// Mismatch between WithProfile and WithSession profile must fail closed.
	clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))
	ec := &execctx.Context{
		WorkspaceUUID: "ws", RuleID: "r", StateEpoch: 1, PartitionKey: "p",
		ExecutionID: "e1", Profile: execctx.ProfileJudge, Clock: clk,
	}
	sess, err := session.New(ec, nil, store)
	require.NoError(t, err)

	err = arbiter.Run("mismatch.p", `v = lowercase("A")`,
		arbiter.WithSession(sess),
		arbiter.WithProfile(execctx.ProfileDetect),
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "profile mismatch")
	assert.True(t, sess.IsAborted())
}

func TestHardening_P0_14_RunErrorAndCancelSignalAbortSession(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))

	t.Run("runtime_error_aborts_and_discards_session", func(t *testing.T) {
		ec := &execctx.Context{
			WorkspaceUUID: "ws", RuleID: "r", StateEpoch: 1, PartitionKey: "p",
			ExecutionID: "e-err", Profile: execctx.ProfileDetect, Clock: clk,
		}
		sess, err := session.New(ec, nil, store)
		require.NoError(t, err)

		err = arbiter.Run("err.p", `
state_put("k", "partial")
state_put("", "boom")
`, arbiter.WithProfile(execctx.ProfileDetect), arbiter.WithSession(sess))
		require.Error(t, err)
		assert.True(t, sess.IsAborted())

		lease, err := store.AcquireLease(ctx, state.PartitionKeyFromContext(ec), "w", time.Minute, clk.Now().UnixMilli())
		require.NoError(t, err)
		_, err = sess.Commit(ctx, lease, clk.Now().UnixMilli(), "cur", true)
		require.ErrorIs(t, err, session.ErrSessionAborted)
	})

	t.Run("external_exit_signal_aborts_and_discards_session", func(t *testing.T) {
		ec := &execctx.Context{
			WorkspaceUUID: "ws", RuleID: "r", StateEpoch: 1, PartitionKey: "p2",
			ExecutionID: "e-cancel", Profile: execctx.ProfileDetect, Clock: clk,
		}
		sess, err := session.New(ec, nil, store)
		require.NoError(t, err)

		runCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		err = arbiter.Run("cancel.p", `
state_put("k", "partial")
for ;; {}
`,
			arbiter.WithProfile(execctx.ProfileDetect),
			arbiter.WithSession(sess),
			func(c *arbiter.Config) { c.Signal = e2eContextExitSignal{ctx: runCtx} },
		)
		require.ErrorIs(t, err, arbiter.ErrCancelled, "external exit signal with ErrorOnSignal must return ErrCancelled")
		assert.True(t, sess.IsAborted(), "external exit signal must mark session aborted")

		lease, err := store.AcquireLease(ctx, state.PartitionKeyFromContext(ec), "w", time.Minute, clk.Now().UnixMilli())
		require.NoError(t, err)
		_, err = sess.Commit(ctx, lease, clk.Now().UnixMilli(), "cur", true)
		require.ErrorIs(t, err, session.ErrSessionAborted)

		_, err = store.Get(ctx, state.PartitionKeyFromContext(ec), ec.Namespace(), "k", clk.Now().UnixMilli())
		require.ErrorIs(t, err, state.ErrKeyNotFound)
	})
}

func TestE2E_P01_SIEMOptionsUnifiedTriggerSignalAndContextPropagation(t *testing.T) {
	clk := execctx.NewVirtualClock(time.Date(2031, 4, 15, 9, 30, 0, 0, time.UTC))

	// 1. Unprofiled WithEngineVM() + WithClock(clk) honors virtual clock for time_now & parse_date.
	var clkOut bytes.Buffer
	require.NoError(t, arbiter.Run("unprof_clk.p", `
ts = time_now("ms")
d, ok = parse_date("14 May 19:11:40.164", "UTC")
printf("%d|%d|%v", ts, d, ok)
`, arbiter.WithEngineVM(), arbiter.WithClock(clk), arbiter.WithStdout(&clkOut)))
	wantDate := time.Date(2031, 5, 14, 19, 11, 40, 164000000, time.UTC).UnixNano()
	assert.Equal(t, fmt.Sprintf("%d|%d|true", clk.Now().UnixMilli(), wantDate), clkOut.String())

	// 2. Unified trigger() + signal_emit() via arbiter.Run(WithEngineVM, WithProfile, WithSession, WithContext, WithContractDigest, WithExecutionBounds).
	ctxKey := struct{}{}
	runCtx := context.WithValue(context.Background(), ctxKey, "trace-p01")
	mockRedis := state.NewMockRedisClient(state.WithMockClock(clk))
	redisStore := state.NewRedisStore(mockRedis, state.WithRedisClock(clk))

	c := &contract.Contract{
		ID:         "siem_unified_e2e",
		Version:    1,
		StateEpoch: 1,
		Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
		Outputs: contract.OutputSpec{
			Signals: map[string]contract.SignalSpec{
				"risk_sig": {Cooldown: "10m", Stage: 1, MaxHops: 1},
			},
		},
	}
	part := state.PartitionKey{
		WorkspaceUUID: "ws_u", Mode: "siem", RuleID: c.ID, PartitionKey: "__rule__", StateEpoch: 1,
	}
	require.NoError(t, redisStore.SetLifecycleState(runCtx, part, state.PartitionReady, 1))
	lease, err := redisStore.AcquireLease(runCtx, part, "w1", time.Minute, clk.Now().UnixMilli())
	require.NoError(t, err)
	defer func() { _ = redisStore.ReleaseLease(runCtx, lease) }()

	ec := &execctx.Context{
		WorkspaceUUID: part.WorkspaceUUID,
		Mode:          part.Mode,
		RuleID:        c.ID,
		RuleVersion:   c.Version,
		StateEpoch:    c.StateEpoch,
		PartitionKey:  part.PartitionKey,
		ExecutionID:   "exec-e2e-uni-1",
		DedupKey:      "dedup-e2e-uni-1",
		Profile:       execctx.ProfileDetect,
		EntityID:      "alice",
		Clock:         clk,
	}
	sess, err := session.New(ec, c, redisStore)
	require.NoError(t, err)

	standaloneTr := trigger.NewTr()
	err = arbiter.Run("unified.p", `
state_put("k", "v")
trigger(100, "high", {"host": "h1"})
signal_emit("risk_sig", "critical", {"user": "alice"})
`,
		arbiter.WithEngineVM(),
		arbiter.WithProfile(execctx.ProfileDetect),
		arbiter.WithSession(sess),
		arbiter.WithContext(runCtx),
		arbiter.WithContractDigest(c.Digest()),
		arbiter.WithExecutionBounds(100000, 32, 8<<20),
		arbiter.WithErrorOnSignal(true),
		arbiter.WithTrigger(standaloneTr),
	)
	require.NoError(t, err)
	assert.Empty(t, standaloneTr.Result(), "Detect with PSession must not write to standalone Trigger")

	outcome, err := sess.CommitWithOptions(runCtx, session.CommitOptions{
		Lease:                lease,
		NextWatermarkMS:      clk.Now().UnixMilli(),
		AdvanceCheckpoint:    true,
		RequireReadySentinel: true,
		EnsureCallbackOutbox: true,
	})
	require.NoError(t, err)
	require.Len(t, outcome.EmittedTriggers, 1)
	require.Len(t, outcome.EmittedSignals, 1)
	require.Len(t, outcome.CommitResult.CommittedOutbox, 2)
	assert.Equal(t, "trigger", outcome.CommitResult.CommittedOutbox[0].Kind)
	assert.Equal(t, "signal", outcome.CommitResult.CommittedOutbox[1].Kind)

	receipt, err := redisStore.LookupExecution(runCtx, part, "exec-e2e-uni-1", "")
	require.NoError(t, err)
	require.NotNil(t, receipt)
	require.Len(t, receipt.Deliveries, 1)
	assert.Equal(t, state.DeliveryPending, receipt.Deliveries[0].Status)
	assert.Contains(t, string(receipt.Deliveries[0].Payload), `"results":[`)
}
