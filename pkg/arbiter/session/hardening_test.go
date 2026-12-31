// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package session

import (
	"context"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/contract"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHardening_P0_03_CrossPartitionLeaseAndImmutableIdentity(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))

	partA := state.PartitionKey{WorkspaceUUID: "ws_A", RuleID: "rule_1", PartitionKey: "p_a", StateEpoch: 1}
	partB := state.PartitionKey{WorkspaceUUID: "ws_B", RuleID: "rule_1", PartitionKey: "p_b", StateEpoch: 1}

	leaseB, err := store.AcquireLease(ctx, partB, "worker-b", time.Minute, clk.Now().UnixMilli())
	require.NoError(t, err)

	ecA := &execctx.Context{
		WorkspaceUUID: partA.WorkspaceUUID,
		RuleID:        partA.RuleID,
		StateEpoch:    partA.StateEpoch,
		PartitionKey:  partA.PartitionKey,
		ExecutionID:   "exec-cross-part",
		Profile:       execctx.ProfileDetect,
		Clock:         clk,
	}
	sessA, err := New(ecA, nil, store)
	require.NoError(t, err)
	_, err = sessA.StatePut(ctx, "k", "from_A", nil)
	require.NoError(t, err)

	// Attempting to commit workspace A's session with workspace B's lease MUST fail with ErrFenced.
	_, err = sessA.Commit(ctx, leaseB, clk.Now().UnixMilli(), "cur", true)
	require.ErrorIs(t, err, state.ErrFenced)

	// Workspace B must remain completely untouched.
	_, err = store.Get(ctx, partB, ecA.Namespace(), "k", clk.Now().UnixMilli())
	require.ErrorIs(t, err, state.ErrKeyNotFound)

	// Mutating execCtx after session.New() must NOT redirect commit partition or escalate profile.
	ecA.WorkspaceUUID = partB.WorkspaceUUID
	ecA.PartitionKey = partB.PartitionKey
	_, err = sessA.Commit(ctx, leaseB, clk.Now().UnixMilli(), "cur", true)
	require.ErrorIs(t, err, state.ErrFenced)

	// Committing with the original partition A lease still works.
	leaseA, err := store.AcquireLease(ctx, partA, "worker-a", time.Minute, clk.Now().UnixMilli())
	require.NoError(t, err)
	out, err := sessA.Commit(ctx, leaseA, clk.Now().UnixMilli(), "cur-a", true)
	require.NoError(t, err)
	assert.Equal(t, 1, out.CommitResult.WrittenKeys)
}

func TestHardening_P0_05_StrictProfileContractAndWritableGuard(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))

	t.Run("invalid_contract_rejected_in_New", func(t *testing.T) {
		badContract := &contract.Contract{
			ID:        "bad",
			Execution: contract.ExecutionSpec{Profile: execctx.ProfileDetect},
			State:     contract.StateSpec{TTL: "1h", TTLMode: "absolute"},
		}
		ec := &execctx.Context{WorkspaceUUID: "ws", RuleID: "bad", Profile: execctx.ProfileDetect, Clock: clk}
		_, err := New(ec, badContract, store)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "INVALID_STATE_TTL_MODE")
	})

	t.Run("invalid_profile_rejected_in_New", func(t *testing.T) {
		ec := &execctx.Context{WorkspaceUUID: "ws", RuleID: "r", Profile: execctx.ExecutionProfile("detcet"), Clock: clk}
		_, err := New(ec, nil, store)
		require.Error(t, err)
	})

	t.Run("judge_contract_cannot_escalate_to_detect", func(t *testing.T) {
		judgeContract := &contract.Contract{
			ID:        "judge_only",
			Execution: contract.ExecutionSpec{Profile: execctx.ProfileJudge},
		}
		ec := &execctx.Context{WorkspaceUUID: "ws", RuleID: "judge_only", Profile: execctx.ProfileDetect, Clock: clk}
		_, err := New(ec, judgeContract, store)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot escalate")
	})

	t.Run("state_writable_false_rejects_StatePut_and_StateDel", func(t *testing.T) {
		roContract := &contract.Contract{
			ID:        "ro_state",
			Execution: contract.ExecutionSpec{Profile: execctx.ProfileDetect},
			State: contract.StateSpec{
				TTL:      "1h",
				TTLMode:  "fixed",
				Writable: contract.BoolPtr(false),
			},
		}
		ec := &execctx.Context{WorkspaceUUID: "ws", RuleID: "ro_state", Profile: execctx.ProfileDetect, Clock: clk}
		sess, err := New(ec, roContract, store)
		require.NoError(t, err)

		_, err = sess.StatePut(ctx, "k", "v", nil)
		require.ErrorIs(t, err, state.ErrReadOnly)
		err = sess.StateDel(ctx, "k")
		require.ErrorIs(t, err, state.ErrReadOnly)
	})

	t.Run("legacy_profile_cannot_commit_to_production_store", func(t *testing.T) {
		ec := &execctx.Context{
			WorkspaceUUID: "ws",
			RuleID:        "legacy_rule",
			StateEpoch:    1,
			PartitionKey:  "p",
			ExecutionID:   "exec-legacy",
			Profile:       execctx.ProfileLegacy,
			Clock:         clk,
		}
		sess, err := New(ec, nil, store)
		require.NoError(t, err)

		_, err = sess.StatePut(ctx, "k", "v", nil)
		require.ErrorIs(t, err, state.ErrReadOnly)

		lease, err := store.AcquireLease(ctx, state.PartitionKeyFromContext(ec), "w", time.Minute, clk.Now().UnixMilli())
		require.NoError(t, err)
		_, err = sess.Commit(ctx, lease, clk.Now().UnixMilli(), "c", true)
		require.ErrorIs(t, err, state.ErrReadOnly)
	})
}

func TestHardening_P0_14_SessionAbortBlocksCommit(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))

	ec := &execctx.Context{
		WorkspaceUUID: "ws", RuleID: "r", StateEpoch: 1, PartitionKey: "p",
		ExecutionID: "exec-abort", Profile: execctx.ProfileDetect, Clock: clk,
	}
	sess, err := New(ec, nil, store)
	require.NoError(t, err)
	_, err = sess.StatePut(ctx, "k", "partial", nil)
	require.NoError(t, err)

	sess.Abort("cancelled")
	assert.True(t, sess.IsAborted())
	sess.Discard()

	lease, err := store.AcquireLease(ctx, state.PartitionKeyFromContext(ec), "w", time.Minute, clk.Now().UnixMilli())
	require.NoError(t, err)
	_, err = sess.Commit(ctx, lease, clk.Now().UnixMilli(), "cur", true)
	require.ErrorIs(t, err, ErrSessionAborted)

	recorded, err := store.CheckExecution(ctx, state.PartitionKeyFromContext(ec), "exec-abort")
	require.NoError(t, err)
	assert.False(t, recorded)
}

func TestHardening_P1_16_DecodeStateValueInt64PrecisionAndMalformedJSON(t *testing.T) {
	const bigInt int64 = 9007199254740993 // 2^53 + 1, loses precision in float64!

	raw, vt, err := encodeStateValue(map[string]any{
		"id":     bigInt,
		"nested": map[string]any{"seq": bigInt},
		"list":   []any{bigInt, 1.5},
	})
	require.NoError(t, err)
	rec := &state.Record{Value: raw, ValueType: vt}

	decoded, err := DecodeStateValue(rec)
	require.NoError(t, err)
	m := decoded.(map[string]any)
	assert.Equal(t, bigInt, m["id"])
	assert.Equal(t, bigInt, m["nested"].(map[string]any)["seq"])
	assert.Equal(t, bigInt, m["list"].([]any)[0])
	assert.Equal(t, 1.5, m["list"].([]any)[1])

	// Malformed JSON must return an error rather than falling back to string.
	_, err = DecodeStateValue(&state.Record{Value: []byte(`{"broken":`), ValueType: "json"})
	require.Error(t, err)
}

func TestHardening_P1_18_And_P1_21_WindowCeilDivAndDedupBy(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))

	c := &contract.Contract{
		ID:         "win_dedup",
		StateEpoch: 1,
		Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
		Windows: map[string]contract.WindowSpec{
			"sum_7m": {
				Type:       "sum",
				Duration:   "7m",
				Resolution: "5m", // ceilDiv(7m, 5m) == 2 buckets (NOT floor 1!)
				DedupBy:    "request_id",
				GroupBy:    "src_ip",
			},
		},
	}

	// Write event 1 at 12:00 (bucket 0) with request_id="req-1".
	ec1 := &execctx.Context{
		WorkspaceUUID: "ws", RuleID: c.ID, StateEpoch: 1, PartitionKey: "p",
		ExecutionID: "e1", Profile: execctx.ProfileDetect, EventID: "evt-1",
		EventTimeMS: clk.Now().UnixMilli(), Clock: clk,
		Input: map[string]any{"src_ip": "1.2.3.4", "request_id": "req-1"},
	}
	sess1, err := New(ec1, c, store)
	require.NoError(t, err)
	sum, err := sess1.WinSum(ctx, "sum_7m", "", 5.0, "")
	require.NoError(t, err)
	assert.Equal(t, 5.0, sum)

	// Duplicate request_id="req-1" with DIFFERENT EventID="evt-2" must deduplicate!
	ec1.EventID = "evt-2"
	sum, err = sess1.WinSum(ctx, "sum_7m", "", 5.0, "")
	require.NoError(t, err)
	assert.Equal(t, 5.0, sum, "dedup_by request_id must deduplicate even when EventID differs")

	// Advance 5m into next bucket with new request_id="req-2": because numBuckets=ceilDiv(7m,5m)=2,
	// previous bucket MUST be retained (sum == 8.0, NOT 3.0!).
	clk.Advance(5 * time.Minute)
	ec1.EventTimeMS = clk.Now().UnixMilli()
	ec1.Input["request_id"] = "req-2"
	sum, err = sess1.WinSum(ctx, "sum_7m", "", 3.0, "")
	require.NoError(t, err)
	assert.Equal(t, 8.0, sum, "7m/5m window must allocate 2 buckets via ceilDiv so bucket 0 survives")

	// Missing required dedup_by field on write must fail closed.
	delete(ec1.Input, "request_id")
	_, err = sess1.WinSum(ctx, "sum_7m", "", 1.0, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing required dedup_by")
}

func TestHardening_P1_22_StrictSignalsOrdinalAndDeterministicIDs(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))

	// Contract with EMPTY Outputs.Signals must reject any signal_emit.
	emptySigContract := &contract.Contract{
		ID:        "no_sigs",
		Execution: contract.ExecutionSpec{Profile: execctx.ProfileDetect},
	}
	ec := &execctx.Context{
		WorkspaceUUID: "ws1", RuleID: "no_sigs", StateEpoch: 1, PartitionKey: "p1",
		ExecutionID: "e1", Profile: execctx.ProfileDetect, Clock: clk,
	}
	sess, err := New(ec, emptySigContract, store)
	require.NoError(t, err)
	_, err = sess.EmitSignal(ctx, "anything", "high", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "undeclared signal")

	// Replay mode monotonic ordinal across repeated EmitSignal calls & workspace-scoped IDs.
	sigContract := &contract.Contract{
		ID:        "with_sigs",
		Execution: contract.ExecutionSpec{Profile: execctx.ProfileDetect},
		Outputs: contract.OutputSpec{
			Signals: map[string]contract.SignalSpec{
				"alert": {Cooldown: "500ms", Stage: 1, MaxHops: 1},
			},
		},
	}
	replayEC := &execctx.Context{
		WorkspaceUUID: "ws1", RuleID: "with_sigs", StateEpoch: 1, PartitionKey: "p1",
		ExecutionID: "e1", Profile: execctx.ProfileReplay, Clock: clk,
	}
	replaySess, err := New(replayEC, sigContract, store)
	require.NoError(t, err)
	s0, err := replaySess.EmitSignal(ctx, "alert", "high", nil)
	require.NoError(t, err)
	s1, err := replaySess.EmitSignal(ctx, "alert", "high", nil)
	require.NoError(t, err)
	assert.NotEqual(t, s0.SignalID, s1.SignalID, "replay signals must have monotonically incrementing ordinals")
	assert.NotEqual(t, s0.OutputID, s1.OutputID)

	// Different workspace with identical execution_id must produce different deterministic IDs.
	replayEC2 := *replayEC
	replayEC2.WorkspaceUUID = "ws2"
	replaySess2, err := New(&replayEC2, sigContract, store)
	require.NoError(t, err)
	sOtherWS, err := replaySess2.EmitSignal(ctx, "alert", "high", nil)
	require.NoError(t, err)
	assert.NotEqual(t, s0.SignalID, sOtherWS.SignalID)

	// 500ms cooldown must round up to 1s (not truncate to 0).
	detectEC := *replayEC
	detectEC.Profile = execctx.ProfileDetect
	detectEC.SideEffectPolicy = execctx.SideEffectPolicy{}
	detectSess, err := New(&detectEC, sigContract, store)
	require.NoError(t, err)
	_, err = detectSess.EmitSignal(ctx, "alert", "high", nil)
	require.NoError(t, err)
	require.Len(t, detectSess.cooldownIntents, 1)
	assert.Equal(t, int64(1), detectSess.cooldownIntents[0].KeepaliveSec)
}

func TestHardening_P1_10_ContractMaxKeysEnforcedOnCommit(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))

	c := &contract.Contract{
		ID:         "quota_1key",
		StateEpoch: 1,
		Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
		State: contract.StateSpec{
			TTL:     "1h",
			TTLMode: "fixed",
			MaxKeys: 1,
		},
	}
	part := state.PartitionKey{WorkspaceUUID: "ws", RuleID: c.ID, PartitionKey: "p", StateEpoch: 1}
	lease, err := store.AcquireLease(ctx, part, "w", time.Minute, clk.Now().UnixMilli())
	require.NoError(t, err)

	// First key commits cleanly.
	ec1 := &execctx.Context{
		WorkspaceUUID: "ws", RuleID: c.ID, StateEpoch: 1, PartitionKey: "p",
		ExecutionID: "e1", Profile: execctx.ProfileDetect, Clock: clk,
	}
	s1, err := New(ec1, c, store)
	require.NoError(t, err)
	_, err = s1.StatePut(ctx, "k1", "v1", nil)
	require.NoError(t, err)
	_, err = s1.Commit(ctx, lease, clk.Now().UnixMilli(), "c1", true)
	require.NoError(t, err)

	// Second distinct key in next session MUST hit ErrQuotaExceeded via EffectiveQuota!
	ec2 := *ec1
	ec2.ExecutionID = "e2"
	s2, err := New(&ec2, c, store)
	require.NoError(t, err)
	_, err = s2.StatePut(ctx, "k2", "v2", nil)
	require.NoError(t, err)
	_, err = s2.Commit(ctx, lease, clk.Now().UnixMilli(), "c2", true)
	require.ErrorIs(t, err, state.ErrQuotaExceeded)
}

func TestHardening_P01_SessionPhase2GuardsAndUnifiedOutbox(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))

	t.Run("detect_forbids_nil_store_and_require_durable_forbids_memory_store", func(t *testing.T) {
		ecDetect := &execctx.Context{
			WorkspaceUUID: "ws", RuleID: "r1", StateEpoch: 1, PartitionKey: "p",
			ExecutionID: "e1", Profile: execctx.ProfileDetect, Clock: clk,
		}
		_, err := New(ecDetect, nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "store must not be nil")

		ecReplay := *ecDetect
		ecReplay.Profile = execctx.ProfileReplay
		sessReplay, err := New(&ecReplay, nil, nil)
		require.NoError(t, err)
		require.NotNil(t, sessReplay)

		mem := state.NewMemoryStore(state.WithClock(clk))
		_, err = New(ecDetect, nil, mem, WithRequireDurableStore(true))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "durable state store required")
	})

	t.Run("tenant_and_contract_quota_can_only_shrink", func(t *testing.T) {
		store := state.NewMemoryStore(state.WithClock(clk))
		c := &contract.Contract{
			ID:        "q_shrink",
			Execution: contract.ExecutionSpec{Profile: execctx.ProfileDetect},
			State: contract.StateSpec{
				TTL:      "1h",
				TTLMode:  "fixed",
				MaxKeys:  500, // larger than tenant ceiling 1 -> clamped to 1!
				MaxBytes: 10 * 1024 * 1024,
			},
		}
		part := state.PartitionKey{WorkspaceUUID: "ws", RuleID: c.ID, PartitionKey: "p", StateEpoch: 1}
		lease, err := store.AcquireLease(ctx, part, "w", time.Minute, clk.Now().UnixMilli())
		require.NoError(t, err)

		ec := &execctx.Context{
			WorkspaceUUID: "ws", RuleID: c.ID, StateEpoch: 1, PartitionKey: "p",
			ExecutionID: "e1", Profile: execctx.ProfileDetect, Clock: clk,
		}
		sess, err := New(ec, c, store, WithTenantQuota(state.QuotaConfig{
			MaxKeysPerPartition: 1,
		}))
		require.NoError(t, err)
		_, err = sess.StatePut(ctx, "k1", "v1", nil)
		require.NoError(t, err)
		// Eager StateTxn buffer check or Commit rejects exceeding clamped MaxKeys=1.
		_, err = sess.StatePut(ctx, "k2", "v2", nil)
		if err != nil {
			require.ErrorIs(t, err, state.ErrQuotaExceeded)
		} else {
			_, err = sess.Commit(ctx, lease, clk.Now().UnixMilli(), "c1", true)
			require.ErrorIs(t, err, state.ErrQuotaExceeded)
		}

		// Commit 1st key, then 2nd session trying 2nd key must fail Commit with ErrQuotaExceeded.
		ec1 := *ec
		ec1.ExecutionID = "e1_single"
		sess1, err := New(&ec1, c, store, WithTenantQuota(state.QuotaConfig{MaxKeysPerPartition: 1}))
		require.NoError(t, err)
		_, err = sess1.StatePut(ctx, "k1", "v1", nil)
		require.NoError(t, err)
		_, err = sess1.Commit(ctx, lease, clk.Now().UnixMilli(), "c1", true)
		require.NoError(t, err)

		ec2 := *ec
		ec2.ExecutionID = "e2_exceed"
		sess2, err := New(&ec2, c, store, WithTenantQuota(state.QuotaConfig{MaxKeysPerPartition: 1}))
		require.NoError(t, err)
		_, err = sess2.StatePut(ctx, "k2", "v2", nil)
		require.NoError(t, err)
		_, err = sess2.Commit(ctx, lease, clk.Now().UnixMilli(), "c2", true)
		require.ErrorIs(t, err, state.ErrQuotaExceeded)
	})

	t.Run("allowed_lateness_enforced_in_win_sum_and_win_uniq", func(t *testing.T) {
		store := state.NewMemoryStore(state.WithClock(clk))
		c := &contract.Contract{
			ID:         "lateness_rule",
			StateEpoch: 1,
			Execution: contract.ExecutionSpec{
				Profile:         execctx.ProfileDetect,
				AllowedLateness: "1m",
			},
			Windows: map[string]contract.WindowSpec{
				"w_sum":  {Type: "sum", Duration: "10m", Resolution: "1m"},
				"w_uniq": {Type: "exact_distinct", Duration: "10m", MaxMembers: 100},
			},
		}
		wm := clk.Now().UnixMilli()

		// Event 2m older than watermark (exceeds 1m allowed lateness) must NOT mutate windows.
		ecLate := &execctx.Context{
			WorkspaceUUID: "ws", RuleID: c.ID, StateEpoch: 1, PartitionKey: "p",
			ExecutionID: "e_late", Profile: execctx.ProfileDetect, EntityID: "u1",
			EventID: "ev_late", WatermarkMS: wm, EventTimeMS: wm - int64(2*time.Minute/time.Millisecond), Clock: clk,
		}
		sLate, err := New(ecLate, c, store)
		require.NoError(t, err)
		sum, err := sLate.WinSum(ctx, "w_sum", "u1", 5.0, "ev_late")
		require.NoError(t, err)
		assert.Equal(t, 0.0, sum)
		cnt, err := sLate.WinUniq(ctx, "w_uniq", "u1", "m1")
		require.NoError(t, err)
		assert.Equal(t, int64(0), cnt)
		muts, err := sLate.Txn().BuildPlan()
		require.NoError(t, err)
		assert.Empty(t, muts, "late event beyond allowed_lateness must not mutate window state")

		// Event 30s behind watermark (within 1m allowed lateness) mutates cleanly.
		ecWithin := *ecLate
		ecWithin.ExecutionID = "e_within"
		ecWithin.EventID = "ev_within"
		ecWithin.EventTimeMS = wm - int64(30*time.Second/time.Millisecond)
		sWithin, err := New(&ecWithin, c, store)
		require.NoError(t, err)
		sum, err = sWithin.WinSum(ctx, "w_sum", "u1", 5.0, "ev_within")
		require.NoError(t, err)
		assert.Equal(t, 5.0, sum)
		cnt, err = sWithin.WinUniq(ctx, "w_uniq", "u1", "m1")
		require.NoError(t, err)
		assert.Equal(t, int64(1), cnt)
	})

	t.Run("max_hops_enforced_in_EmitSignal", func(t *testing.T) {
		store := state.NewMemoryStore(state.WithClock(clk))
		c := &contract.Contract{
			ID:        "hop_rule",
			Execution: contract.ExecutionSpec{Profile: execctx.ProfileDetect},
			Outputs: contract.OutputSpec{
				Signals: map[string]contract.SignalSpec{
					"s1": {MaxHops: 1},
				},
			},
		}
		ec := &execctx.Context{
			WorkspaceUUID: "ws", RuleID: c.ID, StateEpoch: 1, PartitionKey: "p",
			ExecutionID: "e_hop", Profile: execctx.ProfileDetect, Clock: clk,
			Input: map[string]any{"hop_count": 1},
		}
		sess, err := New(ec, c, store)
		require.NoError(t, err)
		_, err = sess.EmitSignal(ctx, "s1", "high", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "max_hops")

		ec0 := *ec
		ec0.Input = map[string]any{"hop_count": 0}
		sess0, err := New(&ec0, c, store)
		require.NoError(t, err)
		_, err = sess0.EmitSignal(ctx, "s1", "high", nil)
		require.NoError(t, err)
	})

	t.Run("unified_trigger_and_signal_ordinal_space_and_option_c_commit", func(t *testing.T) {
		mockRedis := state.NewMockRedisClient(state.WithMockClock(clk))
		redisStore := state.NewRedisStore(mockRedis, state.WithRedisClock(clk))
		c := &contract.Contract{
			ID:         "unified_outbox",
			StateEpoch: 1,
			Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
			Outputs: contract.OutputSpec{
				Signals: map[string]contract.SignalSpec{
					"sig_a": {Cooldown: "10m", Stage: 1, MaxHops: 1},
				},
			},
		}
		part := state.PartitionKey{WorkspaceUUID: "ws", Mode: "siem", RuleID: c.ID, PartitionKey: "p", StateEpoch: 1}
		require.NoError(t, redisStore.SetLifecycleState(ctx, part, state.PartitionReady, 1))
		lease, err := redisStore.AcquireLease(ctx, part, "w", time.Minute, clk.Now().UnixMilli())
		require.NoError(t, err)

		ec := &execctx.Context{
			WorkspaceUUID: "ws", Mode: "siem", RuleID: c.ID, StateEpoch: 1, PartitionKey: "p",
			ExecutionID: "exec_uni_1", DedupKey: "dedup_uni_1", Profile: execctx.ProfileDetect,
			EntityID: "alice", Clock: clk,
		}
		sess, err := New(ec, c, redisStore)
		require.NoError(t, err)

		t0, err := sess.StageTriggerWithKeepalive(ctx, int64(42), "high", map[string]any{"host": "h1"}, nil, "", 600)
		require.NoError(t, err)
		s1, err := sess.EmitSignal(ctx, "sig_a", "critical", map[string]any{"k": "v"})
		require.NoError(t, err)
		t2, err := sess.StageTriggerWithKeepalive(ctx, int64(43), "high", map[string]any{"host": "h1"}, nil, "", 600)
		require.NoError(t, err)

		assert.Equal(t, 0, t0.Ordinal)
		assert.Equal(t, 1, s1.Ordinal)
		assert.Equal(t, 2, t2.Ordinal)

		outcome, err := sess.CommitWithOptions(ctx, CommitOptions{
			Lease:                lease,
			NextWatermarkMS:      clk.Now().UnixMilli(),
			AdvanceCheckpoint:    true,
			HasExpectedWatermark: true,
			ExpectedWatermarkMS:  0,
			HasExpectedRevision:  true,
			ExpectedRevision:     0,
			RequireReadySentinel: true,
			EnsureCallbackOutbox: true,
		})
		require.NoError(t, err)
		require.NotNil(t, outcome.CommitResult)
		assert.Equal(t, "exec_uni_1", outcome.CommitResult.CanonicalExecutionID)
		assert.Equal(t, uint64(1), outcome.CommitResult.CommitRevision)
		require.Len(t, outcome.EmittedTriggers, 1)
		require.Len(t, outcome.SuppressedTriggers, 1)
		require.Len(t, outcome.EmittedSignals, 1)
		require.Len(t, outcome.CommitResult.CommittedOutbox, 2)
		assert.Equal(t, "trigger", outcome.CommitResult.CommittedOutbox[0].Kind)
		assert.Equal(t, "signal", outcome.CommitResult.CommittedOutbox[1].Kind)

		// Verify coalesced Option C DeliveryItem persisted and retry recovers both kinds.
		receipt, err := redisStore.LookupExecution(ctx, part, "exec_uni_1", "")
		require.NoError(t, err)
		require.NotNil(t, receipt)
		require.Len(t, receipt.Deliveries, 1)
		assert.Equal(t, state.DeliveryKindCallback, receipt.Deliveries[0].Kind)
		assert.Equal(t, state.DeliveryPending, receipt.Deliveries[0].Status)

		ecRetry := *ec
		ecRetry.ExecutionID = "exec_uni_1_retry"
		sessRetry, err := New(&ecRetry, c, redisStore)
		require.NoError(t, err)
		retryOut, err := sessRetry.CommitWithOptions(ctx, CommitOptions{
			Lease:                lease,
			EnsureCallbackOutbox: true,
		})
		require.NoError(t, err)
		assert.True(t, retryOut.CommitResult.AlreadyCommitted)
		assert.Len(t, retryOut.RecoveredTriggers, 1)
		assert.Len(t, retryOut.RecoveredSignals, 1)
	})
}
