// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package session

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/contract"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/modeling"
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

func TestHardening_P0_06_GateAllowUpdateFalseReadonlyAndZeroMaxScore(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))

	t.Run("allow_update_false_blocks_cold_baseline_mutations", func(t *testing.T) {
		store := state.NewMemoryStore(state.WithClock(clk))
		c := &contract.Contract{
			ID:         "gate_disallow",
			StateEpoch: 1,
			Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
			Models: map[string]contract.ModelSpec{
				"m": {
					Entity: "user",
					Gate: &contract.GateSpec{
						AllowUpdate: contract.BoolPtr(false),
						ColdBypass:  true,
					},
					Features: map[string]contract.FeatureSpec{
						"x": {Type: "numeric_stats"},
					},
				},
			},
		}
		ec := &execctx.Context{
			WorkspaceUUID: "ws", RuleID: "gate_disallow", StateEpoch: 1, PartitionKey: "p",
			ExecutionID: "e1", Profile: execctx.ProfileDetect, EntityID: "alice", Clock: clk,
		}
		sess, err := New(ec, c, store)
		require.NoError(t, err)

		res, err := sess.ModelEvalUpdate(ctx, "m", map[string]any{"x": 10.0}, "alice")
		require.NoError(t, err)
		assert.Equal(t, "blocked", res.Learning)
		assert.True(t, res.Gated)
		muts, err := sess.Txn().BuildPlan()
		require.NoError(t, err)
		assert.Empty(t, muts, "allow_update: false must stage ZERO baseline mutations")
	})

	t.Run("mode_readonly_blocks_baseline_mutations", func(t *testing.T) {
		store := state.NewMemoryStore(state.WithClock(clk))
		c := &contract.Contract{
			ID:         "gate_ro",
			StateEpoch: 1,
			Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
			Models: map[string]contract.ModelSpec{
				"m": {
					Entity: "user",
					Gate: &contract.GateSpec{
						Mode:       "readonly",
						ColdBypass: true,
					},
					Features: map[string]contract.FeatureSpec{
						"x": {Type: "numeric_stats"},
					},
				},
			},
		}
		ec := &execctx.Context{
			WorkspaceUUID: "ws", RuleID: "gate_ro", StateEpoch: 1, PartitionKey: "p",
			ExecutionID: "e1", Profile: execctx.ProfileDetect, EntityID: "alice", Clock: clk,
		}
		sess, err := New(ec, c, store)
		require.NoError(t, err)

		res, err := sess.ModelEvalUpdate(ctx, "m", map[string]any{"x": 10.0}, "alice")
		require.NoError(t, err)
		assert.Equal(t, "blocked", res.Learning)
		assert.True(t, res.Gated)
		muts, err := sess.Txn().BuildPlan()
		require.NoError(t, err)
		assert.Empty(t, muts, "mode: readonly must stage ZERO baseline mutations")
	})

	t.Run("explicit_zero_max_anomaly_score_honored", func(t *testing.T) {
		cm := contract.ModelSpec{
			Entity: "user",
			Gate: &contract.GateSpec{
				MaxAnomalyScore: contract.Float64Ptr(0.0),
			},
			Features: map[string]contract.FeatureSpec{
				"x": {Type: "numeric_stats"},
			},
		}
		ms, err := BuildModelSpec("m", cm)
		require.NoError(t, err)
		require.NotNil(t, ms.UpdateGate)
		assert.Equal(t, 0.0, ms.UpdateGate.MaxAnomalyScore, "explicit 0.0 must NOT be overwritten with 0.75")

		// Nil MaxAnomalyScore still defaults to 0.75.
		cmNil := contract.ModelSpec{
			Entity: "user",
			Gate:   &contract.GateSpec{},
			Features: map[string]contract.FeatureSpec{
				"x": {Type: "numeric_stats"},
			},
		}
		msNil, err := BuildModelSpec("m", cmNil)
		require.NoError(t, err)
		assert.Equal(t, 0.75, msNil.UpdateGate.MaxAnomalyScore)
	})
}

func TestHardening_P0_07_RollingDistinctBatchAndStrictElementTypes(t *testing.T) {
	spec := modeling.ModelSpec{
		Name: "m",
		UpdateGate: &modeling.UpdateGateSpec{
			MaxAnomalyScore: 0.75,
		},
		Features: map[string]modeling.FeatureSpec{
			"res": {Type: modeling.PrimitiveRollingDistinct},
		},
	}

	// Multi-item batch rejected to prevent gate bypass.
	_, _, err := ConvertObservations(spec, map[string]any{
		"res": []any{"evil-1", "evil-2", "benign-last"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "multi-item rolling_distinct batch")

	// Non-string element inside []any rejected (no silent filtering).
	_, _, err = ConvertObservations(spec, map[string]any{
		"res": []any{"ok", 123},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "expects string")

	// Single-item list succeeds with exact single-item observation & op.
	obs, ops, err := ConvertObservations(spec, map[string]any{
		"res": []any{"single-item"},
	})
	require.NoError(t, err)
	assert.Equal(t, "single-item", obs["res"].Category)
	assert.Equal(t, modeling.OpObserveRollingDistinct, ops["res"].Kind)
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

func TestHardening_P1_13_StrictSchemaRejectsUndeclaredFeature(t *testing.T) {
	spec := modeling.ModelSpec{
		Name:         "strict_m",
		StrictSchema: true,
		Features: map[string]modeling.FeatureSpec{
			"declared": {Type: modeling.PrimitiveNumericStats},
		},
	}
	_, _, err := ConvertObservations(spec, map[string]any{
		"declared":   1.0,
		"undeclared": 2.0,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "undeclared")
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

	// toUint64 must reject float64 >= 2^64.
	_, err = toUint64(float64(math.MaxUint64)) // rounds to 2^64 in float64
	require.Error(t, err)
	_, err = toUint64(math.Ldexp(1, 64))
	require.Error(t, err)
	v, err := toUint64(float64(42))
	require.NoError(t, err)
	assert.Equal(t, uint64(42), v)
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

func TestHardening_P1_23_ModelKeyCollisionAndPeerNamespaceIsolation(t *testing.T) {
	// Length-prefixed keys cannot collide.
	assert.NotEqual(t, modelFeatureKey("a", "b:f:c"), modelFeatureKey("a:f:b", "c"))
	assert.NotEqual(t, modelMetaKey("a:__meta"), modelMetaKey("a"))

	// Normal entity named "peer:global" MUST NOT impersonate or collide with real peer rollup "peer:global".
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))
	c := &contract.Contract{
		ID:         "peer_iso",
		StateEpoch: 1,
		Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
		Models: map[string]contract.ModelSpec{
			"m": {
				Entity: "user",
				Fallback: &contract.FallbackSpec{
					Order: []string{"global"},
				},
				Features: map[string]contract.FeatureSpec{
					"x": {Type: "numeric_stats", MinSamples: 5},
				},
			},
		},
	}
	ec := &execctx.Context{
		WorkspaceUUID: "ws", RuleID: c.ID, StateEpoch: 1, PartitionKey: "p",
		ExecutionID: "e1", Profile: execctx.ProfileDetect, EntityID: "peer:global", Clock: clk,
	}
	sess, err := New(ec, c, store)
	require.NoError(t, err)

	// Attacker trains normal entity literally named "peer:global" with extreme values.
	for i := 0; i < 6; i++ {
		_, err := sess.ModelEvalUpdate(ctx, "m", map[string]any{"x": 999999.0 + float64(i)}, "peer:global")
		require.NoError(t, err)
	}

	// Brand-new entity evaluating with fallback=["global"] must NOT see the attacker's normal entity!
	res, err := sess.ModelEval(ctx, "m", map[string]any{"x": 999999.0}, "victim_cold")
	require.NoError(t, err)
	assert.Empty(t, res.FallbackUsed, "normal entity named 'peer:global' must never be loaded as peer rollup")
}

func TestHardening_P1_24_RollupDedupAndAtomicSaveEntity(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))
	c := &contract.Contract{
		ID:         "rollup_dedup",
		StateEpoch: 1,
		Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
		Models: map[string]contract.ModelSpec{
			"m": {
				Entity: "user",
				Features: map[string]contract.FeatureSpec{
					"x": {Type: "numeric_stats", MinSamples: 5},
				},
			},
		},
	}
	ec := &execctx.Context{
		WorkspaceUUID: "ws", RuleID: c.ID, StateEpoch: 1, PartitionKey: "p",
		ExecutionID: "e1", Profile: execctx.ProfileDetect, EntityID: "emp_1", Clock: clk,
	}
	sess, err := New(ec, c, store)
	require.NoError(t, err)
	for i := 0; i < 6; i++ {
		_, err := sess.ModelEvalUpdate(ctx, "m", map[string]any{"x": 10.0 + float64(i)}, "emp_1")
		require.NoError(t, err)
	}

	// Passing the same single member 5 times must NOT satisfy MinMembers=3!
	_, err = sess.ComputeAndSavePeerRollup(ctx, "m", "dept:eng", []string{"emp_1", "emp_1", "emp_1", "emp_1", "emp_1"}, modeling.PeerRollupOptions{
		MinMembers: 3,
	})
	require.ErrorIs(t, err, modeling.ErrInsufficientRollupMembers)

	// saveEntityStateToNS with a feature key exceeding MaxKeyBytes must leave ZERO meta writes in txn.
	sessTight, err := New(ec, c, store, WithQuota(state.QuotaConfig{
		MaxKeyBytes:   24,
		MaxValueBytes: 65536,
	}))
	require.NoError(t, err)
	ent := modeling.NewEntityState("u1")
	ns, err := modeling.NewNumericStatsState(nil)
	require.NoError(t, err)
	ent.Features["this_feature_name_is_way_longer_than_24_bytes"] = ns
	err = sessTight.saveEntityState(ctx, "m", ent)
	require.ErrorIs(t, err, state.ErrKeyTooLarge)
	muts, err := sessTight.Txn().BuildPlan()
	require.NoError(t, err)
	assert.Empty(t, muts, "failed saveEntityState must not leave partial meta-only writes in txn")
}

func TestHardening_P1_25_WeightZero_DSTTimezone_And_ColdDrift(t *testing.T) {
	// Weight = 0 preserved.
	cm := contract.ModelSpec{
		Entity: "user",
		Features: map[string]contract.FeatureSpec{
			"ignored": {Type: "numeric_stats", Weight: contract.Float64Ptr(0.0)},
			"periodic": {
				Type:     "periodic_profile",
				Cycle:    "weekly168",
				Timezone: "America/New_York",
			},
		},
	}

	// Summer (EDT = UTC-4 = -240 mins) vs Winter (EST = UTC-5 = -300 mins).
	summerMS := time.Date(2026, 7, 15, 15, 0, 0, 0, time.UTC).UnixMilli()
	winterMS := time.Date(2026, 1, 15, 15, 0, 0, 0, time.UTC).UnixMilli()

	msSummer, err := BuildModelSpecWithTime("m", cm, summerMS)
	require.NoError(t, err)
	require.NotNil(t, msSummer.Features["ignored"].Weight)
	assert.Equal(t, 0.0, *msSummer.Features["ignored"].Weight)
	require.NotNil(t, msSummer.Features["periodic"].TzOffsetMins)
	assert.Equal(t, int32(-240), *msSummer.Features["periodic"].TzOffsetMins)

	msWinter, err := BuildModelSpecWithTime("m", cm, winterMS)
	require.NoError(t, err)
	require.NotNil(t, msWinter.Features["periodic"].TzOffsetMins)
	assert.Equal(t, int32(-300), *msWinter.Features["periodic"].TzOffsetMins)

	// DriftResultToMap returns status="cold" when all features are insufficient_samples.
	driftRes := &modeling.DriftResult{
		Status: "stable",
		Features: map[string]*modeling.FeatureDrift{
			"f1": {FeatureName: "f1", Status: "insufficient_samples"},
			"f2": {FeatureName: "f2", Status: "insufficient_samples"},
		},
	}
	dm := DriftResultToMap(driftRes)
	assert.Equal(t, "cold", dm["status"])
	assert.Equal(t, "insufficient_samples", dm["drift_status"])
}

func TestPeerRollup_UnbiasedSampling_SelfExclusion_And_MemberValidity(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC))

	t.Run("unbiased_murmur3_sampling_eliminates_lexicographic_prefix_bias", func(t *testing.T) {
		store := state.NewMemoryStore(state.WithClock(clk))
		c := &contract.Contract{
			ID:         "rollup_unbiased",
			StateEpoch: 1,
			Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
			Models: map[string]contract.ModelSpec{
				"m": {
					Entity: "user",
					Features: map[string]contract.FeatureSpec{
						"x": {Type: "numeric_stats", MinSamples: 3},
					},
				},
			},
		}
		part := state.PartitionKey{WorkspaceUUID: "ws", RuleID: c.ID, PartitionKey: "p", StateEpoch: 1}
		lease, err := store.AcquireLease(ctx, part, "w", time.Hour, clk.Now().UnixMilli())
		require.NoError(t, err)

		// Seed 30 a_* entities (mean=10) and 30 z_* entities (mean=100).
		// Lexicographic pre-truncation at MaxMembers=20 would ONLY load a_00..a_20 (mean=10.0)!
		ecSeed := &execctx.Context{
			WorkspaceUUID: "ws", RuleID: c.ID, StateEpoch: 1, PartitionKey: "p",
			ExecutionID: "seed-unbiased", Profile: execctx.ProfileDetect, Clock: clk,
		}
		seedSess, err := New(ecSeed, c, store)
		require.NoError(t, err)

		allKeysAsc := make([]string, 0, 60)
		allEntities := make([]*modeling.EntityState, 0, 60)
		for i := 0; i < 30; i++ {
			kA := fmt.Sprintf("a_%02d", i)
			kZ := fmt.Sprintf("z_%02d", i)
			allKeysAsc = append(allKeysAsc, kA)
			_, err := seedSess.ModelEvalUpdate(ctx, "m", map[string]any{"x": 10.0}, kA)
			require.NoError(t, err)
			_, err = seedSess.ModelEvalUpdate(ctx, "m", map[string]any{"x": 100.0}, kZ)
			require.NoError(t, err)
		}
		for i := 0; i < 30; i++ {
			allKeysAsc = append(allKeysAsc, fmt.Sprintf("z_%02d", i))
		}
		_, err = seedSess.Commit(ctx, lease, clk.Now().UnixMilli(), "c-seed", true)
		require.NoError(t, err)

		// Load all 60 entities directly for reference engine ComputePeerRollup comparison.
		refEC := *ecSeed
		refEC.ExecutionID = "ref-load"
		refSess, err := New(&refEC, c, store)
		require.NoError(t, err)
		mspec, err := refSess.getModelSpecAt("m", clk.Now().UnixMilli())
		require.NoError(t, err)
		for _, k := range allKeysAsc {
			ent, err := refSess.loadEntityState(ctx, "m", mspec, k, nil)
			require.NoError(t, err)
			require.NotNil(t, ent)
			allEntities = append(allEntities, ent)
		}
		refRollup, refRep, err := modeling.NewEngine().ComputePeerRollup(mspec, "peer:dept:all", allEntities, &modeling.PeerRollupOptions{
			MaxMembers: 20,
			NowMS:      clk.Now().UnixMilli(),
		})
		require.NoError(t, err)
		require.True(t, refRep.Capped)
		refNS := refRollup.Features["x"].(*modeling.NumericStatsState)

		// Run session ComputeAndSavePeerRollup with ascending keys, reversed keys, and duplicated keys.
		allKeysDesc := make([]string, len(allKeysAsc))
		for i := range allKeysAsc {
			allKeysDesc[i] = allKeysAsc[len(allKeysAsc)-1-i]
		}
		allKeysWithDups := append(append([]string(nil), allKeysDesc...), allKeysAsc...)

		for idx, keys := range [][]string{allKeysAsc, allKeysDesc, allKeysWithDups} {
			runEC := *ecSeed
			runEC.ExecutionID = fmt.Sprintf("rollup-run-%d", idx)
			rSess, err := New(&runEC, c, store)
			require.NoError(t, err)
			rep, err := rSess.ComputeAndSavePeerRollup(ctx, "m", "dept:all", keys, modeling.PeerRollupOptions{
				MaxMembers: 20,
				NowMS:      clk.Now().UnixMilli(),
			})
			require.NoError(t, err)
			assert.True(t, rep.Capped)
			assert.Equal(t, 20, rep.IncludedMembers)

			saved, err := rSess.loadPeerEntityState(ctx, "m", mspec, "peer:dept:all", nil)
			require.NoError(t, err)
			require.NotNil(t, saved)
			gotNS := saved.Features["x"].(*modeling.NumericStatsState)

			// Must be unbiased (both a_* and z_* represented) AND identical to full-population engine rollup!
			assert.Greater(t, gotNS.Mean, 30.0, "must eliminate lexicographic a_* prefix bias (got mean=%.2f)", gotNS.Mean)
			assert.Less(t, gotNS.Mean, 80.0, "must stay balanced between a_* and z_* (got mean=%.2f)", gotNS.Mean)
			assert.Equal(t, refNS.Count, gotNS.Count)
			assert.InDelta(t, refNS.Mean, gotNS.Mean, 1e-12, "session rollup must match full-population Murmur3 sample bit-for-bit")
			assert.InDelta(t, refNS.M2, gotNS.M2, 1e-9, "session rollup M2 must match full-population Murmur3 sample bit-for-bit")
		}
	})

	t.Run("zero_self_inclusion_bias_explicit_and_contract_exclude_current_entity", func(t *testing.T) {
		store := state.NewMemoryStore(state.WithClock(clk))
		c := &contract.Contract{
			ID:         "rollup_self_excl",
			StateEpoch: 1,
			Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
			Models: map[string]contract.ModelSpec{
				"m": {
					Entity: "user",
					Fallback: &contract.FallbackSpec{
						Order:                []string{"dept"},
						ExcludeCurrentEntity: true,
					},
					Features: map[string]contract.FeatureSpec{
						"x": {Type: "numeric_stats", MinSamples: 3},
					},
				},
			},
		}
		part := state.PartitionKey{WorkspaceUUID: "ws", RuleID: c.ID, PartitionKey: "p", StateEpoch: 1}
		lease, err := store.AcquireLease(ctx, part, "w", time.Hour, clk.Now().UnixMilli())
		require.NoError(t, err)

		ecSeed := &execctx.Context{
			WorkspaceUUID: "ws", RuleID: c.ID, StateEpoch: 1, PartitionKey: "p",
			ExecutionID: "seed-excl", Profile: execctx.ProfileDetect, Clock: clk,
		}
		seedSess, err := New(ecSeed, c, store)
		require.NoError(t, err)
		for _, k := range []string{"emp_1", "emp_2", "emp_3", "emp_4"} {
			_, err := seedSess.ModelEvalUpdate(ctx, "m", map[string]any{"x": 10.0}, k)
			require.NoError(t, err)
		}
		// Extreme outlier entity whose self-inclusion would distort mean from 10.0 to ~200008.0.
		_, err = seedSess.ModelEvalUpdate(ctx, "m", map[string]any{"x": 1_000_000.0}, "emp_outlier")
		require.NoError(t, err)
		_, err = seedSess.Commit(ctx, lease, clk.Now().UnixMilli(), "c-seed", true)
		require.NoError(t, err)

		allMembers := []string{"emp_outlier", "emp_1", "emp_2", "emp_3", "emp_4"}

		// 1. Explicit ExcludeEntityKey excludes emp_outlier completely.
		ec1 := *ecSeed
		ec1.ExecutionID = "excl-explicit"
		s1, err := New(&ec1, c, store)
		require.NoError(t, err)
		rep1, err := s1.ComputeAndSavePeerRollup(ctx, "m", "dept:eng_explicit", allMembers, modeling.PeerRollupOptions{
			ExcludeEntityKey: "emp_outlier",
			NowMS:            clk.Now().UnixMilli(),
		})
		require.NoError(t, err)
		assert.Equal(t, 4, rep1.IncludedMembers)
		mspec, err := s1.getModelSpecAt("m", clk.Now().UnixMilli())
		require.NoError(t, err)
		peer1, err := s1.loadPeerEntityState(ctx, "m", mspec, "peer:dept:eng_explicit", nil)
		require.NoError(t, err)
		assert.InDelta(t, 10.0, peer1.Features["x"].(*modeling.NumericStatsState).Mean, 1e-12)

		// 2. Contract fallback.exclude_current_entity automatically excludes session's EntityID.
		ec2 := *ecSeed
		ec2.ExecutionID = "excl-auto-current"
		ec2.EntityID = "emp_outlier"
		s2, err := New(&ec2, c, store)
		require.NoError(t, err)
		rep2, err := s2.ComputeAndSavePeerRollup(ctx, "m", "dept:eng_loo", allMembers, modeling.PeerRollupOptions{
			NowMS: clk.Now().UnixMilli(),
		})
		require.NoError(t, err)
		assert.Equal(t, 4, rep2.IncludedMembers)
		peer2, err := s2.loadPeerEntityState(ctx, "m", mspec, "peer:dept:eng_loo", nil)
		require.NoError(t, err)
		assert.InDelta(t, 10.0, peer2.Features["x"].(*modeling.NumericStatsState).Mean, 1e-12)
	})

	t.Run("exclude_prefixes_and_target_prefix_filtered_before_max_members_cap", func(t *testing.T) {
		store := state.NewMemoryStore(state.WithClock(clk))
		c := &contract.Contract{
			ID:         "rollup_prefix_cap",
			StateEpoch: 1,
			Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
			Models: map[string]contract.ModelSpec{
				"m": {
					Entity: "user",
					Features: map[string]contract.FeatureSpec{
						"x": {Type: "numeric_stats", MinSamples: 3},
					},
				},
			},
		}
		part := state.PartitionKey{WorkspaceUUID: "ws", RuleID: c.ID, PartitionKey: "p", StateEpoch: 1}
		lease, err := store.AcquireLease(ctx, part, "w", time.Hour, clk.Now().UnixMilli())
		require.NoError(t, err)

		ecSeed := &execctx.Context{
			WorkspaceUUID: "ws", RuleID: c.ID, StateEpoch: 1, PartitionKey: "p",
			ExecutionID: "seed-pfx", Profile: execctx.ProfileDetect, Clock: clk,
		}
		seedSess, err := New(ecSeed, c, store)
		require.NoError(t, err)

		keys := make([]string, 0, 20)
		// 10 excluded service accounts + 1 target-prefix child key + 5 valid employees.
		for i := 0; i < 10; i++ {
			k := fmt.Sprintf("svc:bot_%02d", i)
			keys = append(keys, k)
			_, err := seedSess.ModelEvalUpdate(ctx, "m", map[string]any{"x": 9999.0}, k)
			require.NoError(t, err)
		}
		keys = append(keys, "dept:eng:sub", "peer:dept:eng:sub")
		_, err = seedSess.ModelEvalUpdate(ctx, "m", map[string]any{"x": 8888.0}, "dept:eng:sub")
		require.NoError(t, err)
		_, err = seedSess.ModelEvalUpdate(ctx, "m", map[string]any{"x": 8888.0}, "peer:dept:eng:sub")
		require.NoError(t, err)

		for i := 0; i < 5; i++ {
			k := fmt.Sprintf("z_emp_%02d", i)
			keys = append(keys, k)
			_, err := seedSess.ModelEvalUpdate(ctx, "m", map[string]any{"x": 20.0}, k)
			require.NoError(t, err)
		}
		_, err = seedSess.Commit(ctx, lease, clk.Now().UnixMilli(), "c-pfx", true)
		require.NoError(t, err)

		ecRun := *ecSeed
		ecRun.ExecutionID = "run-pfx"
		rSess, err := New(&ecRun, c, store)
		require.NoError(t, err)
		rep, err := rSess.ComputeAndSavePeerRollup(ctx, "m", "dept:eng", keys, modeling.PeerRollupOptions{
			MaxMembers:      4,
			MinMembers:      3,
			ExcludePrefixes: []string{"svc:"},
			NowMS:           clk.Now().UnixMilli(),
		})
		require.NoError(t, err)
		assert.True(t, rep.Capped)
		assert.Equal(t, 4, rep.IncludedMembers)

		mspec, err := rSess.getModelSpecAt("m", clk.Now().UnixMilli())
		require.NoError(t, err)
		peer, err := rSess.loadPeerEntityState(ctx, "m", mspec, "peer:dept:eng", nil)
		require.NoError(t, err)
		assert.InDelta(t, 20.0, peer.Features["x"].(*modeling.NumericStatsState).Mean, 1e-12)
	})

	t.Run("zero_sample_tainted_entities_excluded_and_invalid_bounds_fail_closed", func(t *testing.T) {
		store := state.NewMemoryStore(state.WithClock(clk))
		c := &contract.Contract{
			ID:         "rollup_validity",
			StateEpoch: 1,
			Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
			Models: map[string]contract.ModelSpec{
				"m": {
					Entity: "user",
					Fallback: &contract.FallbackSpec{
						Order: []string{"dept"},
					},
					Gate: &contract.GateSpec{
						MaxAnomalyScore: contract.Float64Ptr(0.50),
						ColdBypass:      true,
					},
					Features: map[string]contract.FeatureSpec{
						"bytes": {Type: "numeric_stats", MinSamples: 3},
						"res": {
							Type:         "rolling_distinct",
							Duration:     "1h",
							Resolution:   "15m",
							Exact:        16,
							P:            8,
							GateBehavior: "window_only",
						},
					},
				},
			},
		}
		part := state.PartitionKey{WorkspaceUUID: "ws", RuleID: c.ID, PartitionKey: "p", StateEpoch: 1}
		lease, err := store.AcquireLease(ctx, part, "w", time.Hour, clk.Now().UnixMilli())
		require.NoError(t, err)

		// Seed 2 clean entities + 3 empty/zero-sample entities persisted with 0 observations.
		ecSeed := &execctx.Context{
			WorkspaceUUID: "ws", RuleID: c.ID, StateEpoch: 1, PartitionKey: "p",
			ExecutionID: "seed-valid", Profile: execctx.ProfileDetect, Clock: clk,
		}
		seedSess, err := New(ecSeed, c, store)
		require.NoError(t, err)
		for _, k := range []string{"clean_1", "clean_2"} {
			_, err := seedSess.ModelEvalUpdate(ctx, "m", map[string]any{"bytes": 50.0}, k)
			require.NoError(t, err)
		}
		// Persist 3 entities whose only feature is a zero-sample RollingDistinct (tainted-only bucket).
		for _, k := range []string{"tainted_1", "tainted_2", "tainted_3"} {
			ent := modeling.NewEntityState(k)
			rd, err := modeling.NewRollingDistinctState(900, 4, 16, 8, nil)
			require.NoError(t, err)
			require.NoError(t, rd.ObserveTainted("evil:target", clk.Now().UnixMilli()))
			require.Equal(t, uint64(0), rd.SampleCount(), "tainted-only rolling_distinct must have 0 clean samples")
			ent.Features["res"] = rd
			ent.Meta.Version = 1
			mspec, err := seedSess.getModelSpecAt("m", clk.Now().UnixMilli())
			require.NoError(t, err)
			ent.SyncMeta(mspec)
			require.NoError(t, seedSess.saveEntityState(ctx, "m", ent))
		}
		_, err = seedSess.Commit(ctx, lease, clk.Now().UnixMilli(), "c-valid-1", true)
		require.NoError(t, err)

		// Invalid bounds fail closed immediately.
		ecCheck := *ecSeed
		ecCheck.ExecutionID = "check-bounds"
		chkSess, err := New(&ecCheck, c, store)
		require.NoError(t, err)
		_, err = chkSess.ComputeAndSavePeerRollup(ctx, "m", "dept:sec", []string{"clean_1", "clean_2"}, modeling.PeerRollupOptions{MaxMembers: -1})
		require.Error(t, err)
		_, err = chkSess.ComputeAndSavePeerRollup(ctx, "m", "dept:sec", []string{"clean_1", "clean_2"}, modeling.PeerRollupOptions{MaxMembers: modeling.DefaultRollupMaxMembers + 1})
		require.Error(t, err)
		_, err = chkSess.ComputeAndSavePeerRollup(ctx, "m", "dept:sec", []string{"clean_1", "clean_2"}, modeling.PeerRollupOptions{MinMembers: 2})
		require.Error(t, err)
		_, err = chkSess.ComputeAndSavePeerRollup(ctx, "m", "dept:sec", []string{"clean_1", "clean_2"}, modeling.PeerRollupOptions{MinMembers: 5, MaxMembers: 4})
		require.Error(t, err)

		// 2 clean + 3 tainted-only entities must NOT satisfy MinMembers=3!
		_, err = chkSess.ComputeAndSavePeerRollup(ctx, "m", "dept:sec",
			[]string{"clean_1", "clean_2", "tainted_1", "tainted_2", "tainted_3"},
			modeling.PeerRollupOptions{MinMembers: 3, NowMS: clk.Now().UnixMilli()},
		)
		require.ErrorIs(t, err, modeling.ErrInsufficientRollupMembers)

		// Add a 3rd clean entity -> rollup now succeeds with exactly 3 included clean members!
		ecAdd := *ecSeed
		ecAdd.ExecutionID = "seed-valid-3"
		addSess, err := New(&ecAdd, c, store)
		require.NoError(t, err)
		_, err = addSess.ModelEvalUpdate(ctx, "m", map[string]any{"bytes": 50.0}, "clean_3")
		require.NoError(t, err)
		_, err = addSess.Commit(ctx, lease, clk.Now().UnixMilli(), "c-valid-2", true)
		require.NoError(t, err)

		ecFinal := *ecSeed
		ecFinal.ExecutionID = "rollup-valid-3"
		finSess, err := New(&ecFinal, c, store)
		require.NoError(t, err)
		rep, err := finSess.ComputeAndSavePeerRollup(ctx, "m", "dept:sec",
			[]string{"clean_1", "clean_2", "clean_3", "tainted_1", "tainted_2", "tainted_3"},
			modeling.PeerRollupOptions{MinMembers: 3, NowMS: clk.Now().UnixMilli()},
		)
		require.NoError(t, err)
		assert.Equal(t, 3, rep.EligibleMembers)
		assert.Equal(t, 3, rep.IncludedMembers)
	})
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

	t.Run("gate_mode_block_and_missing_manifest_feature_error", func(t *testing.T) {
		store := state.NewMemoryStore(state.WithClock(clk))
		c := &contract.Contract{
			ID:         "gate_block",
			StateEpoch: 1,
			Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
			Models: map[string]contract.ModelSpec{
				"m": {
					Entity: "user",
					Gate:   &contract.GateSpec{Mode: "block", ColdBypass: true},
					Features: map[string]contract.FeatureSpec{
						"x": {Type: "numeric_stats"},
					},
				},
			},
		}
		ec := &execctx.Context{
			WorkspaceUUID: "ws", RuleID: c.ID, StateEpoch: 1, PartitionKey: "p",
			ExecutionID: "e_blk", Profile: execctx.ProfileDetect, EntityID: "alice", Clock: clk,
		}
		sess, err := New(ec, c, store)
		require.NoError(t, err)
		res, err := sess.ModelEvalUpdate(ctx, "m", map[string]any{"x": 10.0}, "alice")
		require.NoError(t, err)
		assert.Equal(t, "blocked", res.Learning)
		assert.True(t, res.Gated)
		muts, err := sess.Txn().BuildPlan()
		require.NoError(t, err)
		assert.Empty(t, muts)

		// Missing manifest feature returns explicit error instead of silently continuing.
		part := state.PartitionKeyFromContext(ec)
		lease, err := store.AcquireLease(ctx, part, "w", time.Minute, clk.Now().UnixMilli())
		require.NoError(t, err)
		metaBlob := []byte(`{"entity_key":"alice","feature_manifest":{"x":{"type":"numeric_stats"}}}`)
		_, err = store.Commit(ctx, state.CommitRequest{
			Lease:       lease,
			ExecutionID: "seed_corrupt_meta",
			Mutations: []state.Mutation{
				{Kind: state.OpPut, Namespace: "model:m", Key: modelMetaKey("alice"), Value: metaBlob, ValueType: "model_meta"},
			},
			NowMS: clk.Now().UnixMilli(),
		})
		require.NoError(t, err)

		ecLoad := *ec
		ecLoad.ExecutionID = "e_load_corrupt"
		sessLoad, err := New(&ecLoad, c, store)
		require.NoError(t, err)
		_, err = sessLoad.ModelEval(ctx, "m", map[string]any{"x": 10.0}, "alice")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing feature state")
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
