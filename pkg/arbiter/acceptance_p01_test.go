// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package arbiter_test

import (
	"bytes"
	"compress/gzip"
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
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type acceptanceCancelSignal struct {
	flag atomic.Bool
}

func (s *acceptanceCancelSignal) ExitSignal() bool { return s.flag.Load() }

type acceptanceIncompleteDQL struct {
	resp map[string]any
	err  error
}

func (d *acceptanceIncompleteDQL) TimeRange() []int64 { return []int64{1000, 2000} }

func (d *acceptanceIncompleteDQL) Query(_ token.LnColPos, _, _ string, _, _, _ int64, _ []any, _, _ bool, _ ...string) (map[string]any, error) {
	return d.resp, d.err
}

// TestAcceptance_01_ProfileAndCacheIsolation verifies Test 1 (Profile & Cache Isolation):
//   - Same script compiled/executed under Detect, Judge, and Replay sharing one ProgramCache
//     cannot escalate across Profiles or poison ProgramCache.
//   - WithFuncs(nil) enforces strict deny-all.
//   - ProfileDetect blocks push_log, http_request, and call_func (even with WithFuncs(funcs.Funcs)).
func TestAcceptance_01_ProfileAndCacheIsolation(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC))
	mockRedis := state.NewMockRedisClient(state.WithMockClock(clk))
	redisStore := state.NewRedisStore(mockRedis, state.WithRedisClock(clk))
	cache := arbiter.NewProgramCache(32)

	c := &contract.Contract{
		ID:         "acc_profile_iso",
		Version:    1,
		StateEpoch: 1,
		Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
		Outputs: contract.OutputSpec{
			Signals: map[string]contract.SignalSpec{
				"alert_sig": {Cooldown: "10m", Stage: 1, MaxHops: 1},
			},
		},
		Models: map[string]contract.ModelSpec{
			"m": {
				Entity:   "user",
				Features: map[string]contract.FeatureSpec{"x": {Type: "numeric_stats"}},
			},
		},
	}

	part := state.PartitionKey{
		WorkspaceUUID: "ws_acc_1",
		Mode:          "siem",
		RuleID:        c.ID,
		PartitionKey:  "__rule__",
		StateEpoch:    1,
	}
	require.NoError(t, redisStore.SetLifecycleState(ctx, part, state.PartitionReady, 1))

	mutatingScript := `
state_put("prod_k", "written")
model_eval_update("m", {"x": 10.0})
signal_emit("alert_sig", "high", {"k": "v"})
`

	// 1. Run under ProfileDetect -> compiles into shared ProgramCache and stages mutations.
	lease, err := redisStore.AcquireLease(ctx, part, "w1", time.Minute, clk.Now().UnixMilli())
	require.NoError(t, err)
	defer func() { _ = redisStore.ReleaseLease(ctx, lease) }()

	ecDetect := &execctx.Context{
		WorkspaceUUID: part.WorkspaceUUID, Mode: part.Mode, RuleID: c.ID, RuleVersion: c.Version,
		StateEpoch: 1, PartitionKey: part.PartitionKey, ExecutionID: "exec-det-1",
		Profile: execctx.ProfileDetect, EntityID: "alice", Clock: clk,
	}
	sessDetect, err := session.New(ecDetect, c, redisStore)
	require.NoError(t, err)
	require.NoError(t, arbiter.Run("shared.p", mutatingScript,
		arbiter.WithEngineVM(),
		arbiter.WithProgramCache(cache),
		arbiter.WithProfile(execctx.ProfileDetect),
		arbiter.WithSession(sessDetect),
		arbiter.WithContractDigest(c.Digest()),
	))
	assert.Equal(t, 1, cache.Len())
	_, err = sessDetect.CommitWithOptions(ctx, session.CommitOptions{
		Lease: lease, NextWatermarkMS: 1000, AdvanceCheckpoint: true, RequireReadySentinel: true,
	})
	require.NoError(t, err)

	// 2. Run the EXACT SAME script under ProfileJudge sharing the SAME ProgramCache ->
	// MUST NOT hit Detect cache entry; Judge rejects state_put, model_eval_update, and signal_emit.
	ecJudge := &execctx.Context{
		WorkspaceUUID: part.WorkspaceUUID, Mode: part.Mode, RuleID: c.ID, RuleVersion: c.Version,
		StateEpoch: 1, PartitionKey: part.PartitionKey, ExecutionID: "exec-judge-1",
		Profile: execctx.ProfileJudge, EntityID: "alice", Clock: clk,
	}
	sessJudge, err := session.New(ecJudge, &contract.Contract{
		ID: c.ID, Version: 1, StateEpoch: 1, Execution: contract.ExecutionSpec{Profile: execctx.ProfileJudge},
	}, redisStore)
	require.NoError(t, err)
	err = arbiter.Run("shared.p", mutatingScript,
		arbiter.WithEngineVM(),
		arbiter.WithProgramCache(cache),
		arbiter.WithProfile(execctx.ProfileJudge),
		arbiter.WithSession(sessJudge),
	)
	require.Error(t, err, "ProfileJudge must reject state_put/model_eval_update/signal_emit even when cached from Detect")

	for _, forbiddenInJudge := range []string{
		`state_put("k", 1)`,
		`signal_emit("alert_sig", "high", {})`,
		`model_eval_update("m", {"x": 1.0})`,
	} {
		err = arbiter.Run("judge_each.p", forbiddenInJudge,
			arbiter.WithEngineVM(),
			arbiter.WithProgramCache(cache),
			arbiter.WithProfile(execctx.ProfileJudge),
		)
		require.Error(t, err, "Judge must reject %s", forbiddenInJudge)
	}

	// 3. Run the EXACT SAME script under ProfileReplay sharing the SAME ProgramCache ->
	// executes as dry-run and writes ZERO mutations to production RedisStore.
	ecReplay := &execctx.Context{
		WorkspaceUUID: part.WorkspaceUUID, Mode: part.Mode, RuleID: c.ID, RuleVersion: c.Version,
		StateEpoch: 1, PartitionKey: part.PartitionKey, ExecutionID: "exec-replay-1",
		Profile: execctx.ProfileReplay, EntityID: "bob", Clock: clk,
	}
	sessReplay, err := session.New(ecReplay, c, redisStore)
	require.NoError(t, err)
	require.NoError(t, arbiter.Run("shared.p", mutatingScript,
		arbiter.WithEngineVM(),
		arbiter.WithProgramCache(cache),
		arbiter.WithProfile(execctx.ProfileReplay),
		arbiter.WithSession(sessReplay),
		arbiter.WithContractDigest(c.Digest()),
	))
	replayOut, err := sessReplay.CommitWithOptions(ctx, session.CommitOptions{
		Lease: lease, NextWatermarkMS: 2000, AdvanceCheckpoint: true,
	})
	require.NoError(t, err)
	assert.Empty(t, replayOut.EmittedSignals)
	assert.NotEmpty(t, replayOut.RecordedSideEffects)
	// Confirm Replay did NOT write bob's model state to Redis.
	_, err = redisStore.Get(ctx, part, "model:m", "3:bob:__meta", clk.Now().UnixMilli())
	assert.ErrorIs(t, err, state.ErrKeyNotFound)

	// 4. Common pure script compiled under Detect/Judge/Replay populates 3 distinct cache entries (no cache poisoning),
	// and a precompiled Detect script cannot be run with a Judge session.
	pureScript := `v = lowercase("ABC")`
	cache.Clear()
	for _, prof := range []execctx.ExecutionProfile{execctx.ProfileDetect, execctx.ProfileJudge, execctx.ProfileReplay} {
		require.NoError(t, arbiter.Run("pure.p", pureScript,
			arbiter.WithEngineVM(),
			arbiter.WithProgramCache(cache),
			arbiter.WithProfile(prof),
		))
	}
	assert.Equal(t, 3, cache.Len(), "each profile must maintain its own isolated cache entry")

	compiledDetect, err := arbiter.Compile("pure.p", pureScript,
		arbiter.WithEngineVM(),
		arbiter.WithProfile(execctx.ProfileDetect),
	)
	require.NoError(t, err)
	err = compiledDetect.Run(arbiter.WithSession(sessJudge))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "compiled for profile")

	// 5. WithFuncs(nil) enforces strict deny-all (both unprofiled and profiled).
	for _, opts := range [][]arbiter.Opt{
		{arbiter.WithEngineVM(), arbiter.WithFuncs(nil)},
		{arbiter.WithEngineVM(), arbiter.WithProfile(execctx.ProfileDetect), arbiter.WithFuncs(nil)},
		{arbiter.WithEngineLegacy(), arbiter.WithFuncs(nil)},
	} {
		err = arbiter.Run("deny_all.p", `v = lowercase("ABC")`, opts...)
		require.Error(t, err, "WithFuncs(nil) must deny all functions")
	}

	// 6. ProfileDetect blocks push_log, http_request, and call_func even if WithFuncs(funcs.Funcs) is passed.
	for _, blocked := range []string{
		`push_log("idx", {"fields":{"a":1}})`,
		`http_request("GET", "https://example.com")`,
		`call_func("fn", {"k":1})`,
	} {
		err = arbiter.Run("detect_blocked.p", blocked,
			arbiter.WithEngineVM(),
			arbiter.WithProgramCache(cache),
			arbiter.WithProfile(execctx.ProfileDetect),
			arbiter.WithFuncs(funcs.Funcs),
		)
		require.Error(t, err, "Detect must block %s even with WithFuncs(funcs.Funcs)", blocked)
	}
}

// TestAcceptance_02_CacheHitAndVirtualClock verifies Test 2 (Cache Hit & Virtual Clock):
//   - Repeated executions under the same Profile + Contract digest + Registry compile once and hit ProgramCache.
//   - time_now and parse_date (yearless default year) strictly honor injected VirtualClock across Legacy and VM.
func TestAcceptance_02_CacheHitAndVirtualClock(t *testing.T) {
	clk := execctx.NewVirtualClock(time.Date(2031, 5, 14, 9, 30, 0, 0, time.UTC))
	cache := arbiter.NewProgramCache(16)

	c := &contract.Contract{
		ID:         "acc_cache_clk",
		Version:    1,
		StateEpoch: 1,
		Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
	}

	// Build a controlled registry tracking compile-time CallCheck invocations to prove compile count == 1.
	var checkCalls atomic.Int32
	baseFuncs := funcs.FuncsForProfile(execctx.ProfileDetect)
	trackedTimeNow := *baseFuncs["time_now"]
	origCheck := trackedTimeNow.CallCheck
	trackedTimeNow.CallCheck = func(task *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		checkCalls.Add(1)
		if origCheck != nil {
			return origCheck(task, expr)
		}
		return nil
	}
	baseFuncs["time_now"] = &trackedTimeNow

	script := `
ms = time_now("ms")
sec = time_now("s")
pd, ok = parse_date("14 May 19:11:40.164", "Asia/Shanghai")
printf("%d|%d|%d|%v", ms, sec, pd, ok)
`
	shanghaiLoc, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)

	// 1. Run 10 sequential + 16 concurrent VM executions under identical Profile + ContractDigest + Registry.
	runVM := func() string {
		var out bytes.Buffer
		runErr := arbiter.Run("clk_cache.p", script,
			arbiter.WithEngineVM(),
			arbiter.WithProgramCache(cache),
			arbiter.WithProfile(execctx.ProfileDetect),
			arbiter.WithFuncs(baseFuncs),
			arbiter.WithContractDigest(c.Digest()),
			arbiter.WithClock(clk),
			arbiter.WithStdout(&out),
		)
		require.NoError(t, runErr)
		return out.String()
	}

	expected2031 := func() string {
		wantPD := time.Date(2031, 5, 14, 19, 11, 40, 164000000, shanghaiLoc).UnixNano()
		return fmt.Sprintf("%d|%d|%d|true", clk.Now().UnixMilli(), clk.Now().Unix(), wantPD)
	}()

	for i := 0; i < 10; i++ {
		assert.Equal(t, expected2031, runVM())
	}
	assert.Equal(t, 1, cache.Len())
	// script has 2 time_now() call sites, so 1 compilation invokes CallCheck twice.
	assert.Equal(t, int32(2), checkCalls.Load(), "ProgramCache must compile once and hit on repeated executions")

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.Equal(t, expected2031, runVM())
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, cache.Len())
	assert.Equal(t, int32(2), checkCalls.Load())

	// 2. Compare VM and Legacy engines with VirtualClock, then advance VirtualClock into 2032 ->
	// cached VM and Legacy programs both dynamically follow the advanced clock.
	runEngine := func(legacy bool) string {
		var out bytes.Buffer
		opts := []arbiter.Opt{
			arbiter.WithProgramCache(cache),
			arbiter.WithProfile(execctx.ProfileDetect),
			arbiter.WithFuncs(baseFuncs),
			arbiter.WithContractDigest(c.Digest()),
			arbiter.WithClock(clk),
			arbiter.WithStdout(&out),
		}
		if legacy {
			opts = append(opts, arbiter.WithEngineLegacy())
		} else {
			opts = append(opts, arbiter.WithEngineVM())
		}
		require.NoError(t, arbiter.Run("clk_cache.p", script, opts...))
		return out.String()
	}

	assert.Equal(t, expected2031, runEngine(true), "Legacy engine must match VirtualClock in 2031")
	assert.Equal(t, expected2031, runEngine(false), "VM engine must match VirtualClock in 2031")
	assert.Equal(t, 2, cache.Len(), "Legacy and VM maintain separate cache entries")
	assert.Equal(t, int32(4), checkCalls.Load(), "each engine compiled exactly once")

	clk.Set(time.Date(2032, 8, 20, 18, 45, 10, 0, time.UTC))
	wantPD2032 := time.Date(2032, 5, 14, 19, 11, 40, 164000000, shanghaiLoc).UnixNano()
	expected2032 := fmt.Sprintf("%d|%d|%d|true", clk.Now().UnixMilli(), clk.Now().Unix(), wantPD2032)

	assert.Equal(t, expected2032, runEngine(true), "cached Legacy engine must honor updated VirtualClock")
	assert.Equal(t, expected2032, runEngine(false), "cached VM engine must honor updated VirtualClock")
	assert.Equal(t, int32(4), checkCalls.Load(), "advancing VirtualClock must still hit ProgramCache")
}

// TestAcceptance_03_EngineSandboxAndFailClosed verifies Test 3 engine/session sandbox guarantees:
//   - Fuel exhaustion, memory quota (O(N^2) append, large map, string doubling), SignalV2 cancellation
//     (distinct from exit()), host builtin panic, and incomplete DQL all abort DecisionSession
//     and produce zero Redis commits and unchanged watermark.
func TestAcceptance_03_EngineSandboxAndFailClosed(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC))
	mockRedis := state.NewMockRedisClient(state.WithMockClock(clk))
	redisStore := state.NewRedisStore(mockRedis, state.WithRedisClock(clk))

	part := state.PartitionKey{
		WorkspaceUUID: "ws_acc_3",
		Mode:          "siem",
		RuleID:        "acc_sandbox",
		PartitionKey:  "__rule__",
		StateEpoch:    1,
	}
	require.NoError(t, redisStore.SetLifecycleState(ctx, part, state.PartitionReady, 1))

	// Seed an initial committed watermark=1000 so we can assert it never advances on failure.
	initLease, err := redisStore.AcquireLease(ctx, part, "seed-w", time.Minute, clk.Now().UnixMilli())
	require.NoError(t, err)
	_, err = redisStore.Commit(ctx, state.CommitRequest{
		Lease:                initLease,
		ExecutionID:          "seed-wm",
		RequireReadySentinel: true,
		NextWatermarkMS:      1000,
		AdvanceCheckpoint:    true,
		NowMS:                clk.Now().UnixMilli(),
	})
	require.NoError(t, err)
	require.NoError(t, redisStore.ReleaseLease(ctx, initLease))

	customFuncs := funcs.FuncsForProfile(execctx.ProfileDetect)
	customFuncs["panic_builtin"] = &runtimev2.Fn{
		CallCheck: func(_ *runtimev2.Task, _ *ast.CallExpr) *errchain.PlError { return nil },
		Call: func(_ *runtimev2.Task, _ *ast.CallExpr) *errchain.PlError {
			panic("simulated host builtin crash")
		},
	}

	assertNoCommitAndUnchangedWM := func(t *testing.T, execID string, sess *session.DecisionSession) {
		t.Helper()
		lease, lerr := redisStore.AcquireLease(ctx, part, "w", time.Minute, clk.Now().UnixMilli())
		require.NoError(t, lerr)
		defer func() { _ = redisStore.ReleaseLease(ctx, lease) }()

		_, cerr := sess.CommitWithOptions(ctx, session.CommitOptions{
			Lease:                lease,
			NextWatermarkMS:      2000,
			AdvanceCheckpoint:    true,
			RequireReadySentinel: true,
			EnsureCallbackOutbox: true,
		})
		require.Error(t, cerr)

		_, gerr := redisStore.Get(ctx, part, "rule:"+part.RuleID, "partial_k", clk.Now().UnixMilli())
		require.ErrorIs(t, gerr, state.ErrKeyNotFound)

		rcpt, rerr := redisStore.LookupExecution(ctx, part, execID, "")
		require.NoError(t, rerr)
		assert.Nil(t, rcpt)

		exp, err2 := redisStore.ExportPartition(ctx, part, clk.Now().UnixMilli())
		require.NoError(t, err2)
		assert.Equal(t, int64(1000), exp.WatermarkMS)
	}

	cases := []struct {
		name         string
		script       string
		fuel         int64
		maxMemBytes  int64
		sig          *acceptanceCancelSignal
		triggerSig   bool
		dqlCli       dql.DQL
		wantCause    error
		wantIncomplete bool
	}{
		{
			name:      "fuel_exhaustion",
			script:    `state_put("partial_k", "v"); for ;; {}`,
			fuel:      500,
			wantCause: vm.ErrFuelExhausted,
		},
		{
			name: "o_n2_append_memory_quota",
			script: `
state_put("partial_k", "v")
a = [1]
for i = 0; i < 400; i += 1 {
    a = append(a, i)
}
`,
			fuel:        1_000_000,
			maxMemBytes: 32 << 10,
			wantCause:   vm.ErrMemoryLimitExceeded,
		},
		{
			name: "large_map_memory_quota",
			script: `
state_put("partial_k", "v")
m = {}
for i = 0; i < 1000; i += 1 {
    m["k" + format_int(i, 10)] = i
}
`,
			fuel:        1_000_000,
			maxMemBytes: 16 << 10,
			wantCause:   vm.ErrMemoryLimitExceeded,
		},
		{
			name: "string_doubling_memory_quota",
			script: `
state_put("partial_k", "v")
s = "0123456789abcdef"
for i = 0; i < 20; i += 1 {
    s = s + s
}
`,
			fuel:        1_000_000,
			maxMemBytes: 16 << 10,
			wantCause:   vm.ErrMemoryLimitExceeded,
		},
		{
			name:       "external_signal_v2_cancellation",
			script:     `state_put("partial_k", "v"); for ;; {}`,
			fuel:       10_000_000,
			sig:        &acceptanceCancelSignal{},
			triggerSig: true,
			wantCause:  arbiter.ErrCancelled,
		},
		{
			name:   "host_builtin_panic_recovered",
			script: `state_put("partial_k", "v"); panic_builtin()`,
			fuel:   100_000,
		},
		{
			name: "incomplete_dql_poisons_session",
			script: `
state_put("partial_k", "v")
r = dql("L::logging")
trigger(r, "high")
`,
			fuel:           100_000,
			dqlCli:         &acceptanceIncompleteDQL{err: errors.New("dql backend 503")},
			wantIncomplete: true,
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			execID := fmt.Sprintf("exec-fail-%d", idx)
			ec := &execctx.Context{
				WorkspaceUUID: part.WorkspaceUUID, Mode: part.Mode, RuleID: part.RuleID,
				StateEpoch: 1, PartitionKey: part.PartitionKey, ExecutionID: execID,
				Profile: execctx.ProfileDetect, Clock: clk,
			}
			sess, err := session.New(ec, nil, redisStore)
			require.NoError(t, err)

			opts := []arbiter.Opt{
				arbiter.WithEngineVM(),
				arbiter.WithProfile(execctx.ProfileDetect),
				arbiter.WithSession(sess),
				arbiter.WithContext(ctx),
				arbiter.WithExecutionBounds(tc.fuel, 32, tc.maxMemBytes),
				arbiter.WithErrorOnSignal(true),
			}
			if tc.name == "host_builtin_panic_recovered" {
				// Use unprofiled customFuncs only for synthetic panic builtin injection while preserving Session Detect profile checks.
				opts = []arbiter.Opt{
					arbiter.WithEngineVM(),
					arbiter.WithFuncs(customFuncs),
					arbiter.WithSession(sess),
					arbiter.WithContext(ctx),
					arbiter.WithExecutionBounds(tc.fuel, 32, tc.maxMemBytes),
					arbiter.WithErrorOnSignal(true),
				}
			}
			if tc.sig != nil {
				if tc.triggerSig {
					tc.sig.flag.Store(true)
				}
				opts = append(opts, func(cfg *arbiter.Config) { cfg.Signal = tc.sig })
			}
			if tc.dqlCli != nil {
				opts = append(opts, arbiter.WithDQLClient(tc.dqlCli))
			}

			var runErr error
			require.NotPanics(t, func() {
				runErr = arbiter.Run("sandbox_fail.p", tc.script, opts...)
			})
			if tc.wantIncomplete {
				assert.True(t, sess.IsDQLIncomplete())
				if runErr == nil {
					// Fail-closed: even if script swallowed DQL error, Commit must reject incomplete execution!
					assertNoCommitAndUnchangedWM(t, execID, sess)
					return
				}
			} else {
				require.Error(t, runErr)
				if tc.wantCause != nil {
					assert.True(t, errors.Is(runErr, tc.wantCause), "expected %v, got %v", tc.wantCause, runErr)
				}
			}
			assert.True(t, sess.IsAborted())
			assertNoCommitAndUnchangedWM(t, execID, sess)
		})
	}

	// Verify script exit() returns nil (distinct from external cancellation) and commits cleanly.
	ecExit := &execctx.Context{
		WorkspaceUUID: part.WorkspaceUUID, Mode: part.Mode, RuleID: part.RuleID,
		StateEpoch: 1, PartitionKey: part.PartitionKey, ExecutionID: "exec-exit-ok",
		Profile: execctx.ProfileDetect, Clock: clk,
	}
	sessExit, err := session.New(ecExit, nil, redisStore)
	require.NoError(t, err)
	sig := &acceptanceCancelSignal{}
	err = arbiter.Run("exit_ok.p", `state_put("clean_exit", "yes"); exit()`,
		arbiter.WithEngineVM(),
		arbiter.WithProfile(execctx.ProfileDetect),
		arbiter.WithSession(sessExit),
		arbiter.WithErrorOnSignal(true),
		func(cfg *arbiter.Config) { cfg.Signal = sig },
	)
	require.NoError(t, err)
	assert.False(t, sessExit.IsAborted())
}

// TestAcceptance_04_FencingAndColdRecovery verifies Test 4 (Fencing & Cold Recovery):
//   - Lease expiry via server TIME advance fences stale worker (ErrFenced).
//   - Redis wipe + cold restore bumps recovery_epoch 1 -> 2 and fences pre-wipe lease.
//   - Consecutive double Redis wipe restoring the SAME snapshot bumps recovery_epoch 2 -> 3
//     and fences both pre-wipe leases.
func TestAcceptance_04_FencingAndColdRecovery(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC))
	mockRedis := state.NewMockRedisClient(state.WithMockClock(clk))
	redisStore := state.NewRedisStore(mockRedis, state.WithRedisClock(clk))
	objStore := state.NewMemorySnapshotStore()
	snapMgr := state.NewSnapshotManager(redisStore, objStore,
		state.WithSnapshotClock(clk),
		state.WithRequireConditionalStore(true),
	)

	part := state.PartitionKey{
		WorkspaceUUID: "ws_acc_4",
		Mode:          "siem",
		RuleID:        "acc_fence",
		PartitionKey:  "__rule__",
		StateEpoch:    1,
	}

	// 1. Hydrate brand-new partition (recovery_epoch = 1, lifecycle = READY).
	st, _, err := snapMgr.HydratePartition(ctx, part, clk.Now().UnixMilli())
	require.NoError(t, err)
	require.Equal(t, state.PartitionReady, st)

	runCommittedExec := func(lease *state.Lease, execID, key, val string, nextWM int64) error {
		ec := &execctx.Context{
			WorkspaceUUID: part.WorkspaceUUID, Mode: part.Mode, RuleID: part.RuleID,
			StateEpoch: 1, PartitionKey: part.PartitionKey, ExecutionID: execID,
			Profile: execctx.ProfileDetect, Clock: clk,
		}
		sess, serr := session.New(ec, nil, redisStore)
		if serr != nil {
			return serr
		}
		if rerr := arbiter.Run("fence.p", fmt.Sprintf(`state_put(%q, %q)`, key, val),
			arbiter.WithEngineVM(),
			arbiter.WithProfile(execctx.ProfileDetect),
			arbiter.WithSession(sess),
		); rerr != nil {
			return rerr
		}
		_, cerr := sess.CommitWithOptions(ctx, session.CommitOptions{
			Lease:                lease,
			NextWatermarkMS:      nextWM,
			AdvanceCheckpoint:    true,
			RequireReadySentinel: true,
		})
		return cerr
	}

	// Worker-1 acquires lease (10s TTL), commits wm=100, then clock advances past TTL.
	leaseW1, err := redisStore.AcquireLease(ctx, part, "worker-1", 10*time.Second, clk.Now().UnixMilli())
	require.NoError(t, err)
	assert.Equal(t, uint64(1), leaseW1.RecoveryGeneration)
	require.NoError(t, runCommittedExec(leaseW1, "exec-w1", "k", "v1", 100))

	clk.Advance(11 * time.Second) // Lease W1 expires per Redis server TIME!
	leaseW2, err := redisStore.AcquireLease(ctx, part, "worker-2", 60*time.Second, clk.Now().UnixMilli())
	require.NoError(t, err)
	assert.Greater(t, leaseW2.FenceToken, leaseW1.FenceToken)

	// Stale Worker-1 is fenced with ErrFenced and cannot write or advance watermark.
	err = runCommittedExec(leaseW1, "exec-w1-stale", "k", "stale", 999)
	require.ErrorIs(t, err, state.ErrFenced)
	exp1, err := redisStore.ExportPartition(ctx, part, clk.Now().UnixMilli())
	require.NoError(t, err)
	assert.Equal(t, int64(100), exp1.WatermarkMS)

	// Worker-2 commits wm=200 and saves snapshot.
	require.NoError(t, runCommittedExec(leaseW2, "exec-w2", "k", "v2", 200))
	_, err = snapMgr.SavePartition(ctx, part, clk.Now().UnixMilli())
	require.NoError(t, err)

	// 2. First Redis wipe + cold restore -> recovery_epoch bumps 1 -> 2.
	mockRedis.FlushAll()
	st2, snap2, err := snapMgr.HydratePartition(ctx, part, clk.Now().UnixMilli())
	require.NoError(t, err)
	require.Equal(t, state.PartitionReady, st2)
	require.NotNil(t, snap2)
	assert.Equal(t, int64(200), snap2.WatermarkMS)

	// Pre-wipe Worker-2 lease (even though TTL hasn't expired!) is fenced by recovery_epoch 1 != 2.
	err = runCommittedExec(leaseW2, "exec-w2-prewipe", "k", "stale-w2", 888)
	require.ErrorIs(t, err, state.ErrFenced)

	leaseW3, err := redisStore.AcquireLease(ctx, part, "worker-3", 60*time.Second, clk.Now().UnixMilli())
	require.NoError(t, err)
	assert.Equal(t, uint64(2), leaseW3.RecoveryGeneration)

	// 3. CONSECUTIVE DOUBLE Redis wipe restoring the SAME snapshot -> recovery_epoch bumps 2 -> 3!
	mockRedis.FlushAll()
	st3, snap3, err := snapMgr.HydratePartition(ctx, part, clk.Now().UnixMilli())
	require.NoError(t, err)
	require.Equal(t, state.PartitionReady, st3)
	require.NotNil(t, snap3)
	assert.Equal(t, int64(200), snap3.WatermarkMS)

	// Both leaseW2 (epoch 1) and leaseW3 (epoch 2) are fenced!
	err = runCommittedExec(leaseW2, "exec-w2-doublewipe", "k", "stale-w2", 777)
	require.ErrorIs(t, err, state.ErrFenced)
	err = runCommittedExec(leaseW3, "exec-w3-doublewipe", "k", "stale-w3", 777)
	require.ErrorIs(t, err, state.ErrFenced)

	leaseW4, err := redisStore.AcquireLease(ctx, part, "worker-4", 60*time.Second, clk.Now().UnixMilli())
	require.NoError(t, err)
	assert.Equal(t, uint64(3), leaseW4.RecoveryGeneration)
	require.NoError(t, runCommittedExec(leaseW4, "exec-w4-ok", "k", "v4", 300))

	rec, err := redisStore.Get(ctx, part, "rule:"+part.RuleID, "k", clk.Now().UnixMilli())
	require.NoError(t, err)
	assert.Equal(t, `"v4"`, string(rec.Value))
	expFinal, err := redisStore.ExportPartition(ctx, part, clk.Now().UnixMilli())
	require.NoError(t, err)
	assert.Equal(t, int64(300), expFinal.WatermarkMS)
}

// TestAcceptance_05_NoGhostSnapshotSelection verifies Test 5 (No Ghost Snapshot Selection):
//   - Unpublished higher-rank gen_* objects left behind by a manifest CAS failure are NEVER selected
//     on subsequent cold restore.
//   - Corrupt latest.manifest.json transitions partition to PartitionBlocked (fail closed).
func TestAcceptance_05_NoGhostSnapshotSelection(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC))
	mockRedis := state.NewMockRedisClient(state.WithMockClock(clk))
	redisStore := state.NewRedisStore(mockRedis, state.WithRedisClock(clk))
	objStore := state.NewMemorySnapshotStore()
	snapMgr := state.NewSnapshotManager(redisStore, objStore,
		state.WithSnapshotClock(clk),
		state.WithRequireConditionalStore(true),
	)

	part := state.PartitionKey{
		WorkspaceUUID: "ws_acc_5",
		Mode:          "siem",
		RuleID:        "acc_ghost",
		PartitionKey:  "__rule__",
		StateEpoch:    1,
	}

	st, _, err := snapMgr.HydratePartition(ctx, part, clk.Now().UnixMilli())
	require.NoError(t, err)
	require.Equal(t, state.PartitionReady, st)

	lease, err := redisStore.AcquireLease(ctx, part, "w1", time.Minute, clk.Now().UnixMilli())
	require.NoError(t, err)
	_, err = redisStore.Commit(ctx, state.CommitRequest{
		Lease:                lease,
		ExecutionID:          "snap-commit-1",
		Mutations:            []state.Mutation{{Kind: state.OpPut, Namespace: "rule:" + part.RuleID, Key: "truth", Value: []byte(`"committed"`)}},
		RequireReadySentinel: true,
		NextWatermarkMS:      500,
		NextCursor:           "cur-500",
		AdvanceCheckpoint:    true,
		NowMS:                clk.Now().UnixMilli(),
	})
	require.NoError(t, err)

	saved, err := snapMgr.SavePartition(ctx, part, clk.Now().UnixMilli())
	require.NoError(t, err)

	// Write a valid, SHA-256-checksummed higher-rank ghost gen_* snapshot object WITHOUT updating latest.manifest.json
	// (simulating manifest CAS failure after gen_* upload).
	ghost := *saved
	ghost.FenceToken = saved.FenceToken + 50
	ghost.WatermarkMS = 999999
	ghost.Cursor = "ghost-cursor"
	ghost.Records = []state.Record{
		{Namespace: "rule:" + part.RuleID, Key: "truth", Value: []byte(`"ghost"`), Version: 99, TTLMode: state.TTLNone, UpdatedAtMS: clk.Now().UnixMilli()},
	}
	digest, err := ghost.ComputeSHA256()
	require.NoError(t, err)
	ghost.SHA256 = digest
	rawGhost, err := json.Marshal(&ghost)
	require.NoError(t, err)
	var gz bytes.Buffer
	gzw := gzip.NewWriter(&gz)
	_, err = gzw.Write(rawGhost)
	require.NoError(t, err)
	require.NoError(t, gzw.Close())

	ghostKey := fmt.Sprintf("%s/gen_r%020d_f%020d_w%020d_t%020d_s%06d.json.gz",
		snapMgr.PartitionPrefix(part), ghost.RecoveryGeneration, ghost.FenceToken, ghost.WatermarkMS, clk.Now().UnixMilli(), 999)
	require.NoError(t, objStore.Put(ctx, ghostKey, gz.Bytes()))

	// Wipe Redis and restore -> MUST select committed wm=500 ("committed"), NEVER ghost wm=999999 ("ghost").
	mockRedis.FlushAll()
	stRestored, restored, err := snapMgr.HydratePartition(ctx, part, clk.Now().UnixMilli())
	require.NoError(t, err)
	assert.Equal(t, state.PartitionReady, stRestored)
	require.NotNil(t, restored)
	assert.Equal(t, int64(500), restored.WatermarkMS)
	assert.Equal(t, "cur-500", restored.Cursor)

	rec, err := redisStore.Get(ctx, part, "rule:"+part.RuleID, "truth", clk.Now().UnixMilli())
	require.NoError(t, err)
	assert.Equal(t, `"committed"`, string(rec.Value))

	// Corrupt manifest + Redis wipe -> transitions partition to BLOCKED and rejects subsequent commits!
	require.NoError(t, objStore.Put(ctx, snapMgr.ManifestKey(part), []byte("{corrupt-manifest")))
	mockRedis.FlushAll()

	stBlocked, _, err := snapMgr.HydratePartition(ctx, part, clk.Now().UnixMilli())
	require.ErrorIs(t, err, state.ErrCorruptedSnapshot)
	assert.Equal(t, state.PartitionBlocked, stBlocked)

	curLC, _, err := redisStore.GetLifecycleState(ctx, part)
	require.NoError(t, err)
	assert.Equal(t, state.PartitionBlocked, curLC)

	leaseBlocked, err := redisStore.AcquireLease(ctx, part, "w2", time.Minute, clk.Now().UnixMilli())
	require.NoError(t, err)
	_, err = redisStore.Commit(ctx, state.CommitRequest{
		Lease:                leaseBlocked,
		ExecutionID:          "exec-while-blocked",
		RequireReadySentinel: true,
		NowMS:                clk.Now().UnixMilli(),
	})
	require.ErrorIs(t, err, state.ErrPartitionBlocked)
}
