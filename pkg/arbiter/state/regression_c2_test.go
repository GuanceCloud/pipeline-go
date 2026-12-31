// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package state

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type probeHookEpochStore struct {
	*MemorySnapshotStore
	onBumpEpoch func()
}

func (h *probeHookEpochStore) PutIfMatch(ctx context.Context, objectKey string, data []byte, expectedETag string) (string, bool, error) {
	if strings.HasSuffix(objectKey, "/recovery_epoch.json") && h.onBumpEpoch != nil {
		h.onBumpEpoch()
	}
	return h.MemorySnapshotStore.PutIfMatch(ctx, objectKey, data, expectedETag)
}

func TestRegression_HydratePartitionNoPrematureReadyBeforeBumpRecoveryEpoch(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.UnixMilli(1_766_900_000_000))
	part := PartitionKey{WorkspaceUUID: "ws1", Mode: "siem", RuleID: "r-premature-ready", PartitionKey: "p1", StateEpoch: 1}

	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			var sawReadyEarly atomic.Bool
			var earlyGen atomic.Uint64
			obj := &probeHookEpochStore{MemorySnapshotStore: NewMemorySnapshotStore()}
			mgr := NewSnapshotManager(h.store, obj, WithSnapshotClock(clk), WithRequireConditionalStore(true))

			_, _, err := mgr.HydratePartition(ctx, part, clk.Now().UnixMilli())
			require.NoError(t, err)
			_, err = mgr.SavePartition(ctx, part, clk.Now().UnixMilli())
			require.NoError(t, err)

			// Wipe #1 -> recovery_epoch becomes 2.
			h.wipe()
			_, _, err = mgr.HydratePartition(ctx, part, clk.Now().UnixMilli())
			require.NoError(t, err)

			// Wipe #2 -> HydratePartition must NOT expose lifecycle_state=READY with stale recovery_generation
			// before BumpRecoveryEpoch completes.
			h.wipe()
			lcStore := h.store.(PartitionLifecycleStore)
			obj.onBumpEpoch = func() {
				st, gen, gErr := lcStore.GetLifecycleState(ctx, part)
				if gErr == nil && st == PartitionReady {
					sawReadyEarly.Store(true)
					earlyGen.Store(gen)
				}
			}

			st, _, err := mgr.HydratePartition(ctx, part, clk.Now().UnixMilli())
			require.NoError(t, err)
			assert.Equal(t, PartitionReady, st)
			assert.False(t, sawReadyEarly.Load(),
				"HydratePartition exposed READY with stale recovery_generation=%d before BumpRecoveryEpoch completed",
				earlyGen.Load())
		})
	}
}

func TestRegression_DoubleWipeMonotonicRecoveryGenWhenSnapshotGenExceedsEpoch(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.UnixMilli(1_766_900_000_000))
	part := PartitionKey{WorkspaceUUID: "ws1", Mode: "siem", RuleID: "r-double-wipe-gen", PartitionKey: "p1", StateEpoch: 1}

	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			obj := NewMemorySnapshotStore()
			mgr := NewSnapshotManager(h.store, obj, WithSnapshotClock(clk), WithRequireConditionalStore(true))

			st, _, err := mgr.HydratePartition(ctx, part, clk.Now().UnixMilli())
			require.NoError(t, err)
			require.Equal(t, PartitionReady, st)

			l1, err := h.store.AcquireLease(ctx, part, "w1", time.Minute, clk.Now().UnixMilli())
			require.NoError(t, err)
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease: l1, ExecutionID: "e1", NextWatermarkMS: 100, AdvanceCheckpoint: true,
				RequireReadySentinel: true, NowMS: clk.Now().UnixMilli(),
			})
			require.NoError(t, err)
			require.NoError(t, h.store.ReleaseLease(ctx, l1))

			// Simulate prior ImportPartition calls elevating snapshot RecoveryGeneration above recovery_epoch.
			snap0, err := mgr.SavePartition(ctx, part, clk.Now().UnixMilli())
			require.NoError(t, err)
			require.NoError(t, h.store.ImportPartition(ctx, snap0, clk.Now().UnixMilli()))
			require.NoError(t, h.store.ImportPartition(ctx, snap0, clk.Now().UnixMilli()))
			_, err = mgr.SavePartition(ctx, part, clk.Now().UnixMilli())
			require.NoError(t, err)

			// Wipe #1
			h.wipe()
			st1, _, err := mgr.HydratePartition(ctx, part, clk.Now().UnixMilli())
			require.NoError(t, err)
			require.Equal(t, PartitionReady, st1)
			lw1, err := h.store.AcquireLease(ctx, part, "w-wipe1", time.Minute, clk.Now().UnixMilli())
			require.NoError(t, err)
			require.NoError(t, h.store.ReleaseLease(ctx, lw1))

			// Wipe #2 restoring the same snapshot -> RecoveryGeneration must strictly increase.
			h.wipe()
			st2, _, err := mgr.HydratePartition(ctx, part, clk.Now().UnixMilli())
			require.NoError(t, err)
			require.Equal(t, PartitionReady, st2)
			lw2, err := h.store.AcquireLease(ctx, part, "w-wipe2", time.Minute, clk.Now().UnixMilli())
			require.NoError(t, err)
			assert.Greater(t, lw2.RecoveryGeneration, lw1.RecoveryGeneration,
				"RecoveryGeneration must strictly increase across consecutive Redis wipes restoring the same snapshot")
		})
	}
}

func TestRegression_CommitIdempotencyProtectsActiveDeliveryPastRetainUntil(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.UnixMilli(1_000_000))
	part := PartitionKey{WorkspaceUUID: "ws1", Mode: "siem", RuleID: "r-active-retain", PartitionKey: "p1", StateEpoch: 1}

	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			lcStore := h.store.(PartitionLifecycleStore)
			require.NoError(t, lcStore.SetLifecycleState(ctx, part, PartitionReady, 1))
			l, err := h.store.AcquireLease(ctx, part, "w1", time.Hour, clk.Now().UnixMilli())
			require.NoError(t, err)

			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:                l,
				ExecutionID:          "exec-active-1",
				ExecutionRetainMS:    10_000,
				EnsureCallbackOutbox: true,
				Outbox: []OutboxItem{
					{OutputID: "o1", Kind: "trigger", Payload: []byte(`{"result":1}`), Ordinal: 0},
				},
				NowMS: clk.Now().UnixMilli(),
			})
			require.NoError(t, err)

			// Advance past RetainUntilMS while delivery is still active (PENDING/RETRY/SENDING).
			clk.Advance(20_000 * time.Millisecond)

			ds := h.store.(DeliveryStore)
			rcpt, err := ds.LookupExecution(ctx, part, "exec-active-1", "")
			require.NoError(t, err)
			require.NotNil(t, rcpt, "LookupExecution must still find execution with active delivery past RetainUntilMS")

			// Re-committing the same ExecutionID must return AlreadyCommitted=true rather than
			// resetting the active DeliveryItem.
			resDup, err := h.store.Commit(ctx, CommitRequest{
				Lease:                l,
				ExecutionID:          "exec-active-1",
				ExecutionRetainMS:    10_000,
				EnsureCallbackOutbox: true,
				NowMS:                clk.Now().UnixMilli(),
			})
			require.NoError(t, err)
			assert.True(t, resDup.AlreadyCommitted, "Commit must honor active-delivery protection and return AlreadyCommitted=true")
		})
	}
}

func TestRegression_SameRankSavePartitionMustNotCorruptPublishedSnapshotObject(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.UnixMilli(1_766_900_000_000))
	part := PartitionKey{WorkspaceUUID: "ws1", Mode: "siem", RuleID: "r-samerank", PartitionKey: "p1", StateEpoch: 1}

	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			obj := NewMemorySnapshotStore()
			mgr1 := NewSnapshotManager(h.store, obj, WithSnapshotClock(clk), WithRequireConditionalStore(true))
			mgr2 := NewSnapshotManager(h.store, obj, WithSnapshotClock(clk), WithRequireConditionalStore(true))

			_, _, err := mgr1.HydratePartition(ctx, part, clk.Now().UnixMilli())
			require.NoError(t, err)
			l, err := h.store.AcquireLease(ctx, part, "w1", time.Minute, clk.Now().UnixMilli())
			require.NoError(t, err)
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease: l, ExecutionID: "e1", NextWatermarkMS: 100, AdvanceCheckpoint: true,
				RequireReadySentinel: true,
				Mutations:            []Mutation{{Kind: OpPut, Namespace: "ns", Key: "k", Value: []byte("v1")}},
				NowMS:                clk.Now().UnixMilli(),
			})
			require.NoError(t, err)

			// Save v1 via mgr1 (seq=1).
			_, err = mgr1.SavePartition(ctx, part, clk.Now().UnixMilli())
			require.NoError(t, err)

			// Mutate state without changing rank fields and save via mgr2 (also seq=1) at the same timestamp.
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease: l, ExecutionID: "e2", RequireReadySentinel: true,
				Mutations: []Mutation{{Kind: OpPut, Namespace: "ns", Key: "k", Value: []byte("v2")}},
				NowMS:     clk.Now().UnixMilli(),
			})
			require.NoError(t, err)
			_, err = mgr2.SavePartition(ctx, part, clk.Now().UnixMilli())
			require.ErrorIs(t, err, ErrCASConflict)

			// Existing published manifest/object must remain intact and restorable!
			h.wipe()
			snap, err := mgr1.RestorePartition(ctx, part, clk.Now().UnixMilli())
			require.NoError(t, err, "rejected same-rank SavePartition must not corrupt previously published gen_* object")
			assert.Equal(t, int64(100), snap.WatermarkMS)
		})
	}
}
