// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package state

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type nonConditionalSnapshotStore struct {
	inner SnapshotStore
}

func (s *nonConditionalSnapshotStore) Put(ctx context.Context, objectKey string, data []byte) error {
	return s.inner.Put(ctx, objectKey, data)
}
func (s *nonConditionalSnapshotStore) Get(ctx context.Context, objectKey string) ([]byte, error) {
	return s.inner.Get(ctx, objectKey)
}
func (s *nonConditionalSnapshotStore) Delete(ctx context.Context, objectKey string) error {
	return s.inner.Delete(ctx, objectKey)
}
func (s *nonConditionalSnapshotStore) List(ctx context.Context, prefix string) ([]string, error) {
	return s.inner.List(ctx, prefix)
}

type storeHarness struct {
	name  string
	store SnapshotableStore
	clock *execctx.VirtualClock
	wipe  func()
}

func makeHarnesses(t *testing.T, quota QuotaConfig) []storeHarness {
	t.Helper()
	memClock := execctx.NewVirtualClock(time.UnixMilli(100_000))
	mem := NewMemoryStore(WithQuota(quota), WithClock(memClock))

	redisClock := execctx.NewVirtualClock(time.UnixMilli(100_000))
	mockRedis := NewMockRedisClient(WithMockClock(redisClock))
	redisStore := NewRedisStore(mockRedis, WithRedisQuota(quota), WithRedisClock(redisClock))
	harnesses := []storeHarness{
		{
			name:  "MemoryStore",
			store: mem,
			clock: memClock,
			wipe:  mem.Reset,
		},
		{
			name:  "RedisStore",
			store: redisStore,
			clock: redisClock,
			wipe:  mockRedis.FlushAll,
		},
	}
	if addr := os.Getenv("ARBITER_TEST_REDIS_ADDR"); addr != "" {
		liveCli := newLiveRESP2Client(t, addr)
		prefix := uniqueTestRedisPrefix("conf")
		t.Cleanup(func() { liveCli.WipePrefix(t, prefix) })
		liveStore := NewRedisStore(liveCli, WithRedisQuota(quota), WithRedisKeyPrefix(prefix))
		harnesses = append(harnesses, storeHarness{
			name:  "LiveRedis7",
			store: liveStore,
			wipe:  func() { liveCli.WipePrefix(t, prefix) },
		})
	}
	return harnesses
}

func testPartition(id string) PartitionKey {
	return PartitionKey{
		WorkspaceUUID: "wksp_prod_01",
		RuleID:        "rule_detect_01",
		PartitionKey:  id,
		StateEpoch:    1,
	}
}

func TestConformance_ConcurrentDuplicateExecutionID(t *testing.T) {
	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			part := testPartition("p-dedup")
			nowMS := time.Now().UnixMilli()

			lease, err := h.store.AcquireLease(ctx, part, "worker-1", 30*time.Second, nowMS)
			require.NoError(t, err)

			const workers = 100
			var committedCount atomic.Int64
			var alreadyCount atomic.Int64
			var errCount atomic.Int64

			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(workers)
			for i := 0; i < workers; i++ {
				go func(idx int) {
					defer wg.Done()
					<-start
					res, err := h.store.Commit(ctx, CommitRequest{
						Lease:       lease,
						ExecutionID: "exec-dup-001",
						DedupKey:    "dedup-key-001",
						Mutations: []Mutation{
							{
								Kind:      OpCAS,
								Namespace: "rule:r1",
								Key:       "counter",
								Value:     []byte(fmt.Sprintf("v-%d", idx)),
								ValueType: "string",
								TTLMode:   TTLNone,
							},
						},
						Cooldowns: []CooldownIntent{
							{RuleID: "r1", DimKey: "host=a", KeepaliveSec: 60, TriggerMS: nowMS, Ordinal: 0},
							{RuleID: "r1", DimKey: "host=a", KeepaliveSec: 60, TriggerMS: nowMS, Ordinal: 1},
						},
						NextWatermarkMS:   nowMS + 500,
						NextCursor:        "cur-1",
						AdvanceCheckpoint: true,
						NowMS:             nowMS,
						ExecutionRetainMS: 60_000,
					})
					if err != nil {
						errCount.Add(1)
						return
					}
					if res.AlreadyCommitted {
						alreadyCount.Add(1)
					} else {
						committedCount.Add(1)
					}
					assert.False(t, res.FilteredOrdinals[0])
					assert.True(t, res.FilteredOrdinals[1])
				}(i)
			}
			close(start)
			wg.Wait()

			assert.Zero(t, errCount.Load(), "no goroutine should fail with CAS or storage error")
			assert.Equal(t, int64(1), committedCount.Load(), "execution_id must commit exactly once")
			assert.Equal(t, int64(workers-1), alreadyCount.Load(), "remaining 99 calls must report AlreadyCommitted")

			seen, err := h.store.CheckExecution(ctx, part, "exec-dup-001")
			require.NoError(t, err)
			assert.True(t, seen)

			rec, err := h.store.Get(ctx, part, "rule:r1", "counter", nowMS)
			require.NoError(t, err)
			assert.Equal(t, uint64(1), rec.Version)

			// A different execution_id with the same DedupKey must also be idempotent.
			dedupRes, err := h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "exec-dup-002",
				DedupKey:    "dedup-key-001",
				NowMS:       nowMS + 100,
			})
			require.NoError(t, err)
			assert.True(t, dedupRes.AlreadyCommitted)
		})
	}
}

func TestConformance_FenceRejectionAndLeaseLifecycle(t *testing.T) {
	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			part := testPartition("p-fence")
			t0 := int64(100_000)
			if h.clock != nil {
				h.clock.Set(time.UnixMilli(t0))
			}

			// Worker A acquires lease (fence = 1, expires at 105_000).
			leaseA, err := h.store.AcquireLease(ctx, part, "worker-A", 5*time.Second, t0)
			require.NoError(t, err)
			assert.Equal(t, uint64(1), leaseA.FenceToken)
			assert.Equal(t, t0+5000, leaseA.ExpiresAtMS)

			// Worker B cannot steal live lease (advance server clock by 2000ms).
			if h.clock != nil {
				h.clock.Set(time.UnixMilli(t0 + 2000))
			}
			_, err = h.store.AcquireLease(ctx, part, "worker-B", 5*time.Second, t0+2000)
			require.ErrorIs(t, err, ErrFenced)

			// Worker A renews lease at t0+3000 -> returns freshly allocated *Lease with expiry t0+8000;
			// original leaseA pointer MUST remain unmodified (eliminates P1-04 in-place mutation race).
			if h.clock != nil {
				h.clock.Set(time.UnixMilli(t0 + 3000))
			}
			renewedA, ok, err := h.store.RenewLease(ctx, leaseA, 5*time.Second)
			require.NoError(t, err)
			assert.True(t, ok)
			require.NotNil(t, renewedA)
			assert.NotSame(t, leaseA, renewedA)
			assert.Equal(t, t0+5000, leaseA.ExpiresAtMS, "original *Lease must not be mutated in place")
			assert.Equal(t, t0+8000, renewedA.ExpiresAtMS)

			// Advance mock/server clock to expiry (t0+8000). Stale Worker A cannot renew or commit.
			if h.clock != nil {
				h.clock.Set(time.UnixMilli(t0 + 8000))
			}
			_, ok, err = h.store.RenewLease(ctx, renewedA, 5*time.Second)
			require.NoError(t, err)
			assert.False(t, ok)

			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       renewedA,
				ExecutionID: "exec-stale-1",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns", Key: "k", Value: []byte("stale")},
				},
				NowMS: t0 + 8000,
			})
			require.ErrorIs(t, err, ErrFenced)

			// Worker B acquires lease after expiry -> monotonic fence = 2.
			leaseB, err := h.store.AcquireLease(ctx, part, "worker-B", 5*time.Second, t0+8000)
			require.NoError(t, err)
			assert.Equal(t, uint64(2), leaseB.FenceToken)

			// Stale Worker A still rejected on Commit and ReleaseLease.
			if h.clock != nil {
				h.clock.Set(time.UnixMilli(t0 + 8100))
			}
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       renewedA,
				ExecutionID: "exec-stale-2",
				NowMS:       t0 + 8100,
			})
			require.ErrorIs(t, err, ErrFenced)
			require.ErrorIs(t, h.store.ReleaseLease(ctx, renewedA), ErrFenced)

			// Worker B commits and advances checkpoint.
			res, err := h.store.Commit(ctx, CommitRequest{
				Lease:       leaseB,
				ExecutionID: "exec-b-1",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns", Key: "k", Value: []byte("from-B")},
				},
				NextWatermarkMS:   t0 + 8100,
				NextCursor:        "offset-42",
				AdvanceCheckpoint: true,
				NowMS:             t0 + 8100,
			})
			require.NoError(t, err)
			assert.False(t, res.AlreadyCommitted)

			// Worker B releases lease -> Worker C acquires immediately with fence = 3 and sees checkpoint.
			require.NoError(t, h.store.ReleaseLease(ctx, leaseB))
			if h.clock != nil {
				h.clock.Set(time.UnixMilli(t0 + 8200))
			}
			leaseC, err := h.store.AcquireLease(ctx, part, "worker-C", 5*time.Second, t0+8200)
			require.NoError(t, err)
			assert.Equal(t, uint64(3), leaseC.FenceToken)
			assert.Equal(t, t0+8100, leaseC.WatermarkMS)
			assert.Equal(t, "offset-42", leaseC.Cursor)
		})
	}
}

func TestConformance_CASConflictFullRollback(t *testing.T) {
	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			part := testPartition("p-cas")
			nowMS := int64(200_000)

			lease, err := h.store.AcquireLease(ctx, part, "w1", 30*time.Second, nowMS)
			require.NoError(t, err)

			// Seed initial keys k1 and k2 (both version 1).
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "seed",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns", Key: "k1", Value: []byte("orig-1")},
					{Kind: OpPut, Namespace: "ns", Key: "k2", Value: []byte("orig-2")},
				},
				NextWatermarkMS:   1000,
				NextCursor:        "c1",
				AdvanceCheckpoint: true,
				NowMS:             nowMS,
			})
			require.NoError(t, err)

			// Attempt multi-key commit where the LAST mutation fails CAS.
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "failed-cas-exec",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns", Key: "k1", Value: []byte("mutated-1")},
					{Kind: OpPut, Namespace: "ns", Key: "k3", Value: []byte("brand-new")},
					{Kind: OpCAS, Namespace: "ns", Key: "k2", ExpectedVersion: 99, Value: []byte("should-fail")},
				},
				Cooldowns: []CooldownIntent{
					{RuleID: "r1", DimKey: "d1", KeepaliveSec: 60, TriggerMS: nowMS + 10, Ordinal: 0},
				},
				NextWatermarkMS:   9999,
				NextCursor:        "c-bad",
				AdvanceCheckpoint: true,
				NowMS:             nowMS + 10,
			})
			require.ErrorIs(t, err, ErrCASConflict)

			// Verify ZERO partial writes!
			r1, err := h.store.Get(ctx, part, "ns", "k1", nowMS+20)
			require.NoError(t, err)
			assert.Equal(t, []byte("orig-1"), r1.Value)
			assert.Equal(t, uint64(1), r1.Version)

			r2, err := h.store.Get(ctx, part, "ns", "k2", nowMS+20)
			require.NoError(t, err)
			assert.Equal(t, []byte("orig-2"), r2.Value)
			assert.Equal(t, uint64(1), r2.Version)

			_, err = h.store.Get(ctx, part, "ns", "k3", nowMS+20)
			require.ErrorIs(t, err, ErrKeyNotFound)

			// Execution ID must NOT be marked committed.
			seen, err := h.store.CheckExecution(ctx, part, "failed-cas-exec")
			require.NoError(t, err)
			assert.False(t, seen)

			// Checkpoint must NOT have advanced.
			snap, err := h.store.ExportPartition(ctx, part, nowMS+20)
			require.NoError(t, err)
			assert.Equal(t, int64(1000), snap.WatermarkMS)
			assert.Equal(t, "c1", snap.Cursor)

			// Cooldown must NOT have been recorded during failed commit.
			res, err := h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "after-rollback",
				Cooldowns: []CooldownIntent{
					{RuleID: "r1", DimKey: "d1", KeepaliveSec: 60, TriggerMS: nowMS + 20, Ordinal: 0},
				},
				NowMS: nowMS + 20,
			})
			require.NoError(t, err)
			assert.False(t, res.FilteredOrdinals[0], "cooldown from rolled-back commit must not persist")
		})
	}
}

func TestConformance_QuotaEnforcement(t *testing.T) {
	smallQuota := QuotaConfig{
		MaxKeyBytes:          16,
		MaxValueBytes:        32,
		MaxKeysPerPartition:  2,
		MaxBytesPerPartition: 48,
	}
	for _, h := range makeHarnesses(t, smallQuota) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			part := testPartition("p-quota")
			nowMS := int64(300_000)

			lease, err := h.store.AcquireLease(ctx, part, "w1", 30*time.Second, nowMS)
			require.NoError(t, err)

			// 1. Key too large -> ErrKeyTooLarge.
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "q-key-big",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns", Key: strings.Repeat("k", 17), Value: []byte("x")},
				},
				NowMS: nowMS,
			})
			require.ErrorIs(t, err, ErrKeyTooLarge)

			// 2. Value too large -> ErrValueTooLarge.
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "q-val-big",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns", Key: "k1", Value: bytes.Repeat([]byte("a"), 33)},
				},
				NowMS: nowMS,
			})
			require.ErrorIs(t, err, ErrValueTooLarge)

			// 3. Fill up to MaxKeysPerPartition=2 (each record: len("n")+len("k1")+10 = 13 bytes; total 26 <= 48).
			res, err := h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "q-fill-2",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "n", Key: "k1", Value: bytes.Repeat([]byte("a"), 10), TTLMode: TTLFixed, TTLMS: 1000},
					{Kind: OpPut, Namespace: "n", Key: "k2", Value: bytes.Repeat([]byte("b"), 10)},
				},
				NowMS: nowMS,
			})
			require.NoError(t, err)
			assert.Equal(t, 2, res.ActiveKeys)
			assert.Equal(t, int64(26), res.ActiveBytes)

			// 4. Adding a 3rd key exceeds MaxKeysPerPartition -> ErrQuotaExceeded with rollback.
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "q-3rd-key",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "n", Key: "k2", Value: []byte("mut")},
					{Kind: OpPut, Namespace: "n", Key: "k3", Value: []byte("v3")},
				},
				NowMS: nowMS + 100,
			})
			require.ErrorIs(t, err, ErrQuotaExceeded)
			r2, err := h.store.Get(ctx, part, "n", "k2", nowMS+100)
			require.NoError(t, err)
			assert.Equal(t, bytes.Repeat([]byte("b"), 10), r2.Value, "quota rollback must preserve k2")

			// 5. Overwriting k2 with 32 bytes makes total = 13 + (1+2+32=35) = 48 (allowed);
			// wait: test exceeding MaxBytesPerPartition=48 with 2 keys!
			// First update k1 to 20 bytes (total = 23 + 13 = 36), then try updating k2 to 26 bytes (23 + 29 = 52 > 48).
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "q-bytes-exceed",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "n", Key: "k1", Value: bytes.Repeat([]byte("a"), 22), TTLMode: TTLFixed, TTLMS: 1000},
					{Kind: OpPut, Namespace: "n", Key: "k2", Value: bytes.Repeat([]byte("b"), 22)},
				},
				NowMS: nowMS + 200,
			})
			require.ErrorIs(t, err, ErrQuotaExceeded)

			// 6. After k1 expires at nowMS+1000, inserting k3 succeeds because expired keys are reclaimed!
			res, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "q-after-expiry",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "n", Key: "k3", Value: []byte("fresh")},
				},
				NowMS: nowMS + 1000,
			})
			require.NoError(t, err)
			assert.Equal(t, 2, res.ActiveKeys)

			// 7. Atomic delete + insert at exact MaxKeysPerPartition=2 succeeds!
			res, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "q-atomic-swap",
				Mutations: []Mutation{
					{Kind: OpDelete, Namespace: "n", Key: "k2"},
					{Kind: OpPut, Namespace: "n", Key: "k4", Value: []byte("swap")},
				},
				NowMS: nowMS + 1100,
			})
			require.NoError(t, err)
			assert.Equal(t, 2, res.ActiveKeys)
			_, err = h.store.Get(ctx, part, "n", "k2", nowMS+1100)
			require.ErrorIs(t, err, ErrKeyNotFound)
			r4, err := h.store.Get(ctx, part, "n", "k4", nowMS+1100)
			require.NoError(t, err)
			assert.Equal(t, []byte("swap"), r4.Value)
		})
	}
}

func TestConformance_FixedVsSlidingTTLAndBinarySafety(t *testing.T) {
	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			part := testPartition("p-ttl")
			t0 := int64(500_000)

			lease, err := h.store.AcquireLease(ctx, part, "w1", 120*time.Second, t0)
			require.NoError(t, err)

			binaryPayload := []byte{0x00, 0x01, '|', ':', 0xff, 0xfe, 'a', 'b'}

			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "ttl-1",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns:sub", Key: "fixed", Value: []byte("f1"), ValueType: "text|v1", TTLMode: TTLFixed, TTLMS: 5000},
					{Kind: OpPut, Namespace: "ns:sub", Key: "sliding", Value: []byte("s1"), ValueType: "text", TTLMode: TTLSliding, TTLMS: 5000},
					{Kind: OpPut, Namespace: "ns:sub", Key: "perm", Value: binaryPayload, ValueType: "bin", TTLMode: TTLNone},
				},
				NowMS: t0,
			})
			require.NoError(t, err)

			// Overwrite both at t0+3000:
			// - TTLFixed MUST preserve original expiry t0+5000.
			// - TTLSliding MUST refresh expiry to t0+8000.
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "ttl-2",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns:sub", Key: "fixed", Value: []byte("f2"), ValueType: "text|v2", TTLMode: TTLFixed, TTLMS: 5000},
					{Kind: OpPut, Namespace: "ns:sub", Key: "sliding", Value: []byte("s2"), ValueType: "text", TTLMode: TTLSliding, TTLMS: 5000},
				},
				NowMS: t0 + 3000,
			})
			require.NoError(t, err)

			recFixed, err := h.store.Get(ctx, part, "ns:sub", "fixed", t0+4999)
			require.NoError(t, err)
			assert.Equal(t, []byte("f2"), recFixed.Value)
			assert.Equal(t, "text|v2", recFixed.ValueType)
			assert.Equal(t, uint64(2), recFixed.Version)
			assert.Equal(t, t0+5000, recFixed.ExpiresAtMS)

			// At t0+5000: fixed is expired, sliding & perm are still alive!
			_, err = h.store.Get(ctx, part, "ns:sub", "fixed", t0+5000)
			require.ErrorIs(t, err, ErrKeyNotFound)

			mget, err := h.store.MGet(ctx, part, "ns:sub", []string{"fixed", "sliding", "perm", "missing"}, t0+5000)
			require.NoError(t, err)
			assert.Len(t, mget, 2)
			assert.NotContains(t, mget, "fixed")
			assert.Equal(t, []byte("s2"), mget["sliding"].Value)
			assert.Equal(t, t0+8000, mget["sliding"].ExpiresAtMS)
			assert.Equal(t, binaryPayload, mget["perm"].Value)

			// Overwriting expired fixed key advances its monotonic per-key version (3, never resets to 1: P0-12 ABA prevention)
			// and sets a fresh expiry window.
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "ttl-3",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns:sub", Key: "fixed", Value: []byte("f3"), TTLMode: TTLFixed, TTLMS: 5000},
				},
				NowMS: t0 + 6000,
			})
			require.NoError(t, err)
			recFixed3, err := h.store.Get(ctx, part, "ns:sub", "fixed", t0+6500)
			require.NoError(t, err)
			assert.Equal(t, uint64(3), recFixed3.Version)
			assert.Equal(t, t0+11000, recFixed3.ExpiresAtMS)

			// At t0+8000: sliding expires, perm remains forever.
			_, err = h.store.Get(ctx, part, "ns:sub", "sliding", t0+8000)
			require.ErrorIs(t, err, ErrKeyNotFound)
			recPerm, err := h.store.Get(ctx, part, "ns:sub", "perm", t0+999_999_999)
			require.NoError(t, err)
			assert.Equal(t, binaryPayload, recPerm.Value)
		})
	}
}

func TestConformance_AtomicCooldownSuppression(t *testing.T) {
	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			part := testPartition("p-cd")
			t0 := int64(600_000)

			lease, err := h.store.AcquireLease(ctx, part, "w1", 120*time.Second, t0)
			require.NoError(t, err)

			// Commit 1: ordinal 0 passes, ordinal 1 (same rule+dim in same commit) suppressed,
			// ordinal 2 (different dim) passes, ordinal 3 (keepalive=0) passes.
			res1, err := h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "cd-1",
				Cooldowns: []CooldownIntent{
					{RuleID: "r1", DimKey: "host=a", KeepaliveSec: 60, TriggerMS: t0, Ordinal: 0},
					{RuleID: "r1", DimKey: "host=a", KeepaliveSec: 60, TriggerMS: t0, Ordinal: 1},
					{RuleID: "r1", DimKey: "host=b", KeepaliveSec: 60, TriggerMS: t0, Ordinal: 2},
					{RuleID: "r1", DimKey: "host=c", KeepaliveSec: 0, TriggerMS: t0, Ordinal: 3},
				},
				NowMS: t0,
			})
			require.NoError(t, err)
			assert.False(t, res1.FilteredOrdinals[0])
			assert.True(t, res1.FilteredOrdinals[1])
			assert.False(t, res1.FilteredOrdinals[2])
			assert.False(t, res1.FilteredOrdinals[3])

			// Commit 2 at t0+30s: both host=a and host=b are suppressed; host=c (keepalive=0) passes.
			res2, err := h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "cd-2",
				Cooldowns: []CooldownIntent{
					{RuleID: "r1", DimKey: "host=a", KeepaliveSec: 60, TriggerMS: t0 + 30_000, Ordinal: 0},
					{RuleID: "r1", DimKey: "host=b", KeepaliveSec: 60, TriggerMS: t0 + 30_000, Ordinal: 1},
					{RuleID: "r1", DimKey: "host=c", KeepaliveSec: 0, TriggerMS: t0 + 30_000, Ordinal: 2},
				},
				NowMS: t0 + 30_000,
			})
			require.NoError(t, err)
			assert.True(t, res2.FilteredOrdinals[0])
			assert.True(t, res2.FilteredOrdinals[1])
			assert.False(t, res2.FilteredOrdinals[2])

			// Commit 3 at t0+60s: cooldown expired -> host=a passes again!
			res3, err := h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "cd-3",
				Cooldowns: []CooldownIntent{
					{RuleID: "r1", DimKey: "host=a", KeepaliveSec: 60, TriggerMS: t0 + 60_000, Ordinal: 0},
				},
				NowMS: t0 + 60_000,
			})
			require.NoError(t, err)
			assert.False(t, res3.FilteredOrdinals[0])
		})
	}
}

func TestConformance_SnapshotSaveWipeRestoreAndCorruption(t *testing.T) {
	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			part := testPartition("p-snap")
			t0 := int64(700_000)

			lease, err := h.store.AcquireLease(ctx, part, "w1", 30*time.Second, t0)
			require.NoError(t, err)

			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "snap-commit-1",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns1", Key: "alpha", Value: []byte("hello"), ValueType: "string", TTLMode: TTLNone},
					{Kind: OpPut, Namespace: "ns1", Key: "beta", Value: []byte("live-ttl"), ValueType: "string", TTLMode: TTLFixed, TTLMS: 20_000},
					{Kind: OpPut, Namespace: "ns2", Key: "ephemeral", Value: []byte("will-expire"), ValueType: "string", TTLMode: TTLFixed, TTLMS: 1000},
				},
				NextWatermarkMS:   t0 + 500,
				NextCursor:        "cursor-xyz",
				AdvanceCheckpoint: true,
				NowMS:             t0,
			})
			require.NoError(t, err)

			objStore := NewMemorySnapshotStore()
			mgr := NewSnapshotManager(h.store, objStore)

			// Save at t0+2000 (ephemeral is already expired and excluded from snapshot).
			saved, err := mgr.SavePartition(ctx, part, t0+2000)
			require.NoError(t, err)
			assert.Equal(t, SnapshotSchemaVersion, saved.SchemaVersion)
			assert.Equal(t, uint64(1), saved.FenceToken)
			assert.Equal(t, t0+500, saved.WatermarkMS)
			assert.Equal(t, "cursor-xyz", saved.Cursor)
			assert.Len(t, saved.Records, 2)
			assert.NotEmpty(t, saved.SHA256)

			// Simulate Redis restart / total volatile state loss!
			h.wipe()
			_, err = h.store.Get(ctx, part, "ns1", "alpha", t0+3000)
			require.ErrorIs(t, err, ErrKeyNotFound)

			// Restore from object storage!
			restored, err := mgr.RestorePartition(ctx, part, t0+3000)
			require.NoError(t, err)
			assert.Equal(t, saved.SHA256, restored.SHA256)

			// Verify records, watermark, cursor, and monotonic fence token after restore!
			rAlpha, err := h.store.Get(ctx, part, "ns1", "alpha", t0+3000)
			require.NoError(t, err)
			assert.Equal(t, []byte("hello"), rAlpha.Value)
			assert.Equal(t, uint64(1), rAlpha.Version)

			rBeta, err := h.store.Get(ctx, part, "ns1", "beta", t0+3000)
			require.NoError(t, err)
			assert.Equal(t, []byte("live-ttl"), rBeta.Value)
			assert.Equal(t, t0+20_000, rBeta.ExpiresAtMS)

			newLease, err := h.store.AcquireLease(ctx, part, "w2", 30*time.Second, t0+3000)
			require.NoError(t, err)
			assert.Equal(t, uint64(2), newLease.FenceToken, "fence token must strictly exceed restored snapshot token")
			assert.Equal(t, uint64(1), newLease.RecoveryGeneration, "recovery generation must increment monotonically on restore")
			assert.Equal(t, t0+500, newLease.WatermarkMS)
			assert.Equal(t, "cursor-xyz", newLease.Cursor)

			// Importing over an active unexpired lease MUST fail closed with ErrFenced!
			_, err = mgr.RestorePartition(ctx, part, t0+3500)
			require.ErrorIs(t, err, ErrFenced)

			// Locate the stored generation-ordered snapshot object and tamper with it -> must reject with ErrCorruptedSnapshot!
			listed, err := objStore.List(ctx, mgr.PartitionPrefix(part)+"/gen_")
			require.NoError(t, err)
			require.Len(t, listed, 1)
			genObjKey := listed[0]

			h.wipe()
			tampered := *saved
			tampered.WatermarkMS = 999_999_999
			tamperedJSON, err := json.Marshal(&tampered)
			require.NoError(t, err)
			var gzBuf bytes.Buffer
			gzw := gzip.NewWriter(&gzBuf)
			_, err = gzw.Write(tamperedJSON)
			require.NoError(t, err)
			require.NoError(t, gzw.Close())
			require.NoError(t, objStore.Put(ctx, genObjKey, gzBuf.Bytes()))

			_, err = mgr.RestorePartition(ctx, part, t0+4000)
			require.ErrorIs(t, err, ErrCorruptedSnapshot)

			// Corrupt gzip bytes -> must also return ErrCorruptedSnapshot!
			require.NoError(t, objStore.Put(ctx, genObjKey, []byte("not-valid-gzip-bytes")))
			_, err = mgr.RestorePartition(ctx, part, t0+4000)
			require.ErrorIs(t, err, ErrCorruptedSnapshot)
		})
	}
}

func TestRedisHashTagNormalizationAndCrossSlotValidation(t *testing.T) {
	pk := PartitionKey{
		WorkspaceUUID: "ws:{1}/a",
		RuleID:        "rule:2}b",
		PartitionKey:  "part 3%c",
		StateEpoch:    7,
	}
	tag := pk.HashTag()
	assert.True(t, strings.HasPrefix(tag, "{"))
	assert.True(t, strings.HasSuffix(tag, "}"))
	inner := tag[1 : len(tag)-1]
	assert.NotContains(t, inner, "{")
	assert.NotContains(t, inner, "}")

	extracted, ok := ExtractRedisHashTag("arbiter:" + tag + ":meta")
	require.True(t, ok)
	assert.Equal(t, inner, extracted)

	// Distinct partition tuples containing colons must never collide.
	pk1 := PartitionKey{WorkspaceUUID: "a:b", RuleID: "c", PartitionKey: "d", StateEpoch: 1}
	pk2 := PartitionKey{WorkspaceUUID: "a", RuleID: "b:c", PartitionKey: "d", StateEpoch: 1}
	assert.NotEqual(t, pk1.HashTag(), pk2.HashTag())

	// MockRedisClient must reject CROSSSLOT keys or keys without hash tags.
	mock := NewMockRedisClient()
	ctx := context.Background()
	_, err := mock.Eval(ctx, LuaGetState, []string{"arbiter:{slotA}:data", "arbiter:{slotB}:ttl", "arbiter:{slotA}:meta"}, "f", "1000")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CROSSSLOT")

	_, err = mock.Eval(ctx, LuaAcquireLease, []string{"arbiter:no-tag:meta"}, "w1", "1000", "1000")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CROSSSLOT")
}

func TestStateTxn_ReadYourWritesSortingQuotasAndProfiles(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	part := testPartition("p-txn")
	nowMS := int64(100_000)

	lease, err := store.AcquireLease(ctx, part, "w1", 30*time.Second, nowMS)
	require.NoError(t, err)
	_, err = store.Commit(ctx, CommitRequest{
		Lease:       lease,
		ExecutionID: "seed-txn",
		Mutations: []Mutation{
			{Kind: OpPut, Namespace: "nsB", Key: "existing", Value: []byte("base")},
			{Kind: OpPut, Namespace: "nsA", Key: "toDelete", Value: []byte("bye")},
		},
		NowMS: nowMS,
	})
	require.NoError(t, err)

	// 1. Standard detect mode: Read-Your-Writes, optimistic CAS on read keys, sorted BuildPlan.
	txn := NewStateTxn(store, part, nowMS+10,
		WithTxnProfile(execctx.ProfileDetect),
		WithTxnQuota(QuotaConfig{MaxKeyBytes: 16, MaxValueBytes: 16}),
	)

	// Eager quota checks.
	require.ErrorIs(t, txn.Put("nsA", strings.Repeat("x", 17), []byte("ok"), "s", TTLNone, 0), ErrKeyTooLarge)
	require.ErrorIs(t, txn.Put("nsA", "k", bytes.Repeat([]byte("v"), 17), "s", TTLNone, 0), ErrValueTooLarge)

	// Read then modify existing key -> emits OpCAS with ExpectedVersion=1.
	got, err := txn.Get(ctx, "nsB", "existing")
	require.NoError(t, err)
	assert.Equal(t, []byte("base"), got.Value)

	require.NoError(t, txn.Put("nsB", "existing", []byte("updated"), "string", TTLNone, 0))
	require.NoError(t, txn.Put("nsA", "z-key", []byte("z"), "string", TTLNone, 0))
	require.NoError(t, txn.Put("nsA", "a-key", []byte("a"), "string", TTLNone, 0))

	// Read-Your-Writes via Get & MGet.
	gotAfter, err := txn.Get(ctx, "nsB", "existing")
	require.NoError(t, err)
	assert.Equal(t, []byte("updated"), gotAfter.Value)
	assert.Equal(t, uint64(2), gotAfter.Version)

	mres, err := txn.MGet(ctx, "nsA", []string{"a-key", "toDelete", "missing"})
	require.NoError(t, err)
	assert.Len(t, mres, 2)
	assert.Equal(t, []byte("a"), mres["a-key"].Value)
	assert.Equal(t, []byte("bye"), mres["toDelete"].Value)

	// Delete a previously read key -> Read-Your-Writes returns ErrKeyNotFound and BuildPlan carries ExpectedVersion=1.
	require.NoError(t, txn.Delete("nsA", "toDelete"))
	_, err = txn.Get(ctx, "nsA", "toDelete")
	require.ErrorIs(t, err, ErrKeyNotFound)

	plan, err := txn.BuildPlan()
	require.NoError(t, err)
	require.Len(t, plan, 4)
	assert.Equal(t, "nsA", plan[0].Namespace)
	assert.Equal(t, "a-key", plan[0].Key)
	assert.Equal(t, OpPut, plan[0].Kind)

	assert.Equal(t, "nsA", plan[1].Namespace)
	assert.Equal(t, "toDelete", plan[1].Key)
	assert.Equal(t, OpDelete, plan[1].Kind)
	assert.Equal(t, uint64(1), plan[1].ExpectedVersion)

	assert.Equal(t, "nsA", plan[2].Namespace)
	assert.Equal(t, "z-key", plan[2].Key)
	assert.Equal(t, OpPut, plan[2].Kind)

	assert.Equal(t, "nsB", plan[3].Namespace)
	assert.Equal(t, "existing", plan[3].Key)
	assert.Equal(t, OpCAS, plan[3].Kind)
	assert.Equal(t, uint64(1), plan[3].ExpectedVersion)

	// Reset clears staged reads/writes.
	txn.Reset()
	emptyPlan, err := txn.BuildPlan()
	require.NoError(t, err)
	assert.Empty(t, emptyPlan)

	// 2. Judge profile -> ReadOnly mode rejects Put and Delete.
	judgeTxn := NewStateTxn(store, part, nowMS+20, WithTxnProfile(execctx.ProfileJudge))
	assert.True(t, judgeTxn.ReadOnly)
	assert.False(t, judgeTxn.Isolated)
	rec, err := judgeTxn.Get(ctx, "nsB", "existing")
	require.NoError(t, err)
	assert.Equal(t, []byte("base"), rec.Value)
	require.ErrorIs(t, judgeTxn.Put("nsB", "existing", []byte("nope"), "s", TTLNone, 0), ErrReadOnly)
	require.ErrorIs(t, judgeTxn.Delete("nsB", "existing"), ErrReadOnly)

	// 3. Replay / Shadow profile -> Isolated CoW mode supports Read-Your-Writes without producing prod mutations.
	for _, prof := range []execctx.ExecutionProfile{execctx.ProfileReplay, execctx.ProfileShadow} {
		isoTxn := NewStateTxn(store, part, nowMS+30, WithTxnProfile(prof))
		assert.False(t, isoTxn.ReadOnly)
		assert.True(t, isoTxn.Isolated)

		require.NoError(t, isoTxn.Put("nsB", "existing", []byte("sandboxed"), "s", TTLNone, 0))
		gotIso, err := isoTxn.Get(ctx, "nsB", "existing")
		require.NoError(t, err)
		assert.Equal(t, []byte("sandboxed"), gotIso.Value)

		prodPlan, err := isoTxn.BuildPlan()
		require.NoError(t, err)
		assert.Empty(t, prodPlan, "isolated BuildPlan must emit zero production mutations")
		assert.Len(t, isoTxn.IsolatedMutations(), 1, "IsolatedMutations exposes CoW mutations for diff/audit")

		// Backing store remains completely untouched.
		prodRec, err := store.Get(ctx, part, "nsB", "existing", nowMS+30)
		require.NoError(t, err)
		assert.Equal(t, []byte("base"), prodRec.Value)
	}
}

func TestSumWindowState_DivEuclidDedupNegativeAndExpiry(t *testing.T) {
	// Verify divEuclid matches Rust i64::div_euclid across all sign combinations.
	assert.Equal(t, int64(1), divEuclid(7, 4))
	assert.Equal(t, int64(-2), divEuclid(-7, 4))
	assert.Equal(t, int64(-2), divEuclid(-8, 4))
	assert.Equal(t, int64(-1), divEuclid(-1, 300_000))
	assert.Equal(t, int64(0), divEuclid(0, 300_000))
	assert.Equal(t, int64(2), divEuclid(-7, -4))
	assert.Equal(t, int64(-1), divEuclid(7, -4))

	// Hard cap NumBuckets <= 288.
	capped := NewSumWindowState(DefaultSumBucketMS, 9999)
	assert.Equal(t, MaxSumBuckets, capped.NumBuckets)

	// Negative timestamps + event-ID deduplication + bucket expiry.
	w := NewSumWindowState(60_000, 10) // 1-minute buckets
	winMS := int64(300_000)            // 5-minute window (5 buckets)

	added, sum := w.Add("ev-neg-1", 10.5, -120_001, winMS, 4) // bucket -3
	assert.True(t, added)
	assert.InDelta(t, 10.5, sum, 1e-9)

	// Duplicate event ID must be ignored!
	added, sum = w.Add("ev-neg-1", 10.5, -120_001, winMS, 4)
	assert.False(t, added)
	assert.InDelta(t, 10.5, sum, 1e-9)

	added, sum = w.Add("ev-neg-2", 4.5, -1, winMS, 4) // bucket -1
	assert.True(t, added)
	assert.InDelta(t, 15.0, sum, 1e-9)

	// At nowMS = 60_000 (bucket 1), window covers buckets [-3, 1]: both -3 and -1 are live.
	assert.InDelta(t, 15.0, w.Sum(60_000, winMS), 1e-9)

	// At nowMS = 120_000 (bucket 2), window covers buckets [-2, 2]: bucket -3 has expired!
	assert.InDelta(t, 4.5, w.Sum(120_000, winMS), 1e-9)

	// Prune drops bucket -3 permanently and adds new events verifying maxDedupEntries cap.
	w.Prune(120_000, winMS)
	assert.NotContains(t, w.Buckets, int64(-3))

	for i := 0; i < 6; i++ {
		ok, _ := w.Add(fmt.Sprintf("ev-%d", i), 1.0, 120_000+int64(i)*1000, winMS, 3)
		assert.True(t, ok)
	}
	assert.LessOrEqual(t, len(w.SeenEvents), 3, "SeenEvents must respect maxDedupEntries cap")

	// MarshalBinary / UnmarshalBinary round-trip (<= 64 KiB).
	bin, err := w.MarshalBinary()
	require.NoError(t, err)
	assert.LessOrEqual(t, len(bin), MaxWindowEncodedBytes)

	var decoded SumWindowState
	require.NoError(t, decoded.UnmarshalBinary(bin))
	assert.InDelta(t, w.Sum(125_000, winMS), decoded.Sum(125_000, winMS), 1e-9)
}

func TestExactDistinctWindowState_ExpiryAndHardQuotaStop(t *testing.T) {
	def := NewExactDistinctWindowState(0)
	assert.Equal(t, DefaultMaxDistinctMembers, def.MaxMembers)

	w := NewExactDistinctWindowState(3)
	winMS := int64(10_000)

	n, err := w.Add("u1", 1000, winMS)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)

	n, err = w.Add("u2", 2000, winMS)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n)

	n, err = w.Add("u3", 3000, winMS)
	require.NoError(t, err)
	assert.Equal(t, int64(3), n)

	// Refreshing an existing member at capacity must succeed.
	n, err = w.Add("u2", 4000, winMS)
	require.NoError(t, err)
	assert.Equal(t, int64(3), n)

	// Adding a 4th distinct member while all 3 are live MUST return ErrQuotaExceeded!
	n, err = w.Add("u4", 5000, winMS)
	require.ErrorIs(t, err, ErrQuotaExceeded)
	assert.Equal(t, int64(3), n)
	assert.NotContains(t, w.Members, "u4")

	// At t=11_000, u1 (lastSeen=1000) has expired (11000 - 1000 >= 10000), freeing 1 slot!
	assert.Equal(t, int64(2), w.Count(11_000, winMS))
	n, err = w.Add("u4", 11_000, winMS)
	require.NoError(t, err)
	assert.Equal(t, int64(3), n)
	assert.NotContains(t, w.Members, "u1")

	// MarshalBinary / UnmarshalBinary round-trip.
	bin, err := w.MarshalBinary()
	require.NoError(t, err)
	assert.LessOrEqual(t, len(bin), MaxWindowEncodedBytes)

	var decoded ExactDistinctWindowState
	require.NoError(t, decoded.UnmarshalBinary(bin))
	assert.Equal(t, int64(3), decoded.Count(11_500, winMS))
}

func TestSnapshotManager_AsyncDebounceAndRestore(t *testing.T) {
	ctx := context.Background()
	objStore := NewMemorySnapshotStore()

	// SnapshotManager async debounced ScheduleSave + Close flush into MemorySnapshotStore.
	vclock := execctx.NewVirtualClock(time.UnixMilli(900_000))
	memStore := NewMemoryStore(WithClock(vclock))
	part := testPartition("p-async")

	lease, err := memStore.AcquireLease(ctx, part, "w1", 30*time.Second, 0)
	require.NoError(t, err)
	_, err = memStore.Commit(ctx, CommitRequest{
		Lease:       lease,
		ExecutionID: "async-1",
		Mutations: []Mutation{
			{Kind: OpPut, Namespace: "ns", Key: "k1", Value: []byte("durable-async")},
		},
		NextWatermarkMS:   900_500,
		NextCursor:        "cur-async",
		AdvanceCheckpoint: true,
	})
	require.NoError(t, err)

	var asyncErr atomic.Value
	mgr := NewSnapshotManager(memStore, objStore,
		WithSnapshotClock(vclock),
		WithSnapshotDebounce(25*time.Millisecond),
		WithSnapshotErrorHandler(func(_ PartitionKey, err error) {
			asyncErr.Store(err)
		}),
	)

	// Rapidly schedule multiple saves; debounce coalesces them and Close flushes cleanly.
	for i := 0; i < 10; i++ {
		mgr.ScheduleSave(part)
	}
	require.NoError(t, mgr.Close(ctx))
	require.NoError(t, mgr.Close(ctx), "Close must be idempotent")
	assert.Nil(t, asyncErr.Load())

	keys, err := objStore.List(ctx, "arbiter/snapshots/")
	require.NoError(t, err)
	require.Len(t, keys, 2, "expected immutable generation object + latest.manifest.json")
	assert.Contains(t, keys, mgr.ManifestKey(part))

	// Wipe hot store and restore from snapshot store.
	memStore.Reset()
	restored, err := mgr.RestorePartition(ctx, part, 901_000)
	require.NoError(t, err)
	assert.Equal(t, int64(900_500), restored.WatermarkMS)

	rec, err := memStore.Get(ctx, part, "ns", "k1", 901_000)
	require.NoError(t, err)
	assert.Equal(t, []byte("durable-async"), rec.Value)

	// Delete objects and verify ErrKeyNotFound.
	for _, k := range keys {
		require.NoError(t, objStore.Delete(ctx, k))
		_, err = objStore.Get(ctx, k)
		require.ErrorIs(t, err, ErrKeyNotFound)
	}
}

func TestMemoryStore_VirtualClockExecutionRetention(t *testing.T) {
	ctx := context.Background()
	vc := execctx.NewVirtualClock(time.UnixMilli(1_000_000))
	stores := []struct {
		name  string
		store StateStore
	}{
		{"MemoryStore", NewMemoryStore(WithClock(vc))},
		{"RedisStore", NewRedisStore(NewMockRedisClient(), WithRedisClock(vc))},
	}

	for _, tc := range stores {
		t.Run(tc.name, func(t *testing.T) {
			vc.Set(time.UnixMilli(1_000_000))
			part := testPartition("p-vclock-" + tc.name)

			lease, err := tc.store.AcquireLease(ctx, part, "w1", 60*time.Second, 0)
			require.NoError(t, err)

			_, err = tc.store.Commit(ctx, CommitRequest{
				Lease:             lease,
				ExecutionID:       "exec-vc-1",
				ExecutionRetainMS: 5_000,
			})
			require.NoError(t, err)

			ok, err := tc.store.CheckExecution(ctx, part, "exec-vc-1")
			require.NoError(t, err)
			assert.True(t, ok)

			vc.Advance(5 * time.Second)
			ok, err = tc.store.CheckExecution(ctx, part, "exec-vc-1")
			require.NoError(t, err)
			assert.False(t, ok, "execution receipt should expire after VirtualClock advances past ExecutionRetainMS")
		})
	}
}

func TestRedisStore_NoWholeKeyPExpireAndDefensiveReconcile(t *testing.T) {
	ctx := context.Background()
	mock := NewMockRedisClient()
	rs := NewRedisStore(mock, WithRedisQuota(QuotaConfig{
		MaxKeyBytes:          64,
		MaxValueBytes:        256,
		MaxKeysPerPartition:  1,
		MaxBytesPerPartition: 512,
	}))
	part := testPartition("p-pttl")
	t0 := int64(2_000_000)

	lease, err := rs.AcquireLease(ctx, part, "w1", 60*time.Second, t0)
	require.NoError(t, err)

	// Commit TTL-bounded key + cooldown + execution receipt: data_key/ttl_key MUST remain persistent (-1)
	// so whole-key expiry can never desync meta_key.active_keys/active_bytes (P0-01).
	res, err := rs.Commit(ctx, CommitRequest{
		Lease:       lease,
		ExecutionID: "pttl-1",
		Mutations: []Mutation{
			{Kind: OpPut, Namespace: "ns", Key: "temp", Value: []byte("v"), TTLMode: TTLFixed, TTLMS: 15_000},
		},
		Cooldowns: []CooldownIntent{
			{RuleID: "r1", DimKey: "d1", KeepaliveSec: 30, TriggerMS: t0, Ordinal: 0},
		},
		NowMS:             t0,
		ExecutionRetainMS: 45_000,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, res.ActiveKeys)

	metaKey, dataKey, execKey, _, cdKey, ttlKey := rs.partitionKeys(part)
	assert.Equal(t, int64(-1), mock.KeyPTTL(metaKey))
	assert.Equal(t, int64(-1), mock.KeyPTTL(dataKey))
	assert.Equal(t, int64(-1), mock.KeyPTTL(ttlKey))
	assert.Equal(t, 1, mock.HashLen(execKey))
	assert.Equal(t, 1, mock.HashLen(cdKey))

	// Defensive reconciliation: if data_key disappears externally while active_keys=1,
	// next Commit resets active_keys=0/active_bytes=0 and succeeds under MaxKeysPerPartition=1!
	mock.DeleteKey(dataKey)
	res2, err := rs.Commit(ctx, CommitRequest{
		Lease:       lease,
		ExecutionID: "pttl-reconcile",
		Mutations: []Mutation{
			{Kind: OpPut, Namespace: "ns", Key: "fresh", Value: []byte("ok"), TTLMode: TTLNone},
		},
		NowMS: t0 + 1000,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, res2.ActiveKeys)
}


// ============================================================================
// P0 & P1 Red-Team Hardening Regression Tests
// ============================================================================

func TestHardening_P0_02_ReplayFutureClockReadNeverDeletesProdData(t *testing.T) {
	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			part := testPartition("p0-02-readonly")
			t0 := int64(1_000_000)

			lease, err := h.store.AcquireLease(ctx, part, "w1", 60*time.Second, t0)
			require.NoError(t, err)

			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "prod-seed",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns", Key: "k1", Value: []byte("prod-val"), TTLMode: TTLFixed, TTLMS: 3_600_000},
				},
				NowMS: t0,
			})
			require.NoError(t, err)

			// Replay/Shadow txn with virtual clock set 24h into the future MUST NOT delete prod record!
			replayTxn := NewStateTxn(h.store, part, t0+86_400_000, WithTxnProfile(execctx.ProfileReplay))
			_, err = replayTxn.Get(ctx, "ns", "k1")
			require.ErrorIs(t, err, ErrKeyNotFound)

			mres, err := replayTxn.MGet(ctx, "ns", []string{"k1"})
			require.NoError(t, err)
			assert.Empty(t, mres)

			// Production read at present time MUST still find k1 intact!
			prodRec, err := h.store.Get(ctx, part, "ns", "k1", t0+1000)
			require.NoError(t, err)
			assert.Equal(t, []byte("prod-val"), prodRec.Value)
			assert.Equal(t, uint64(1), prodRec.Version)
		})
	}
}

func TestHardening_P0_08_OverflowValidationBeforeWrite(t *testing.T) {
	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			part := testPartition("p0-08-overflow")
			t0 := int64(2_000_000)

			lease, err := h.store.AcquireLease(ctx, part, "w1", 60*time.Second, t0)
			require.NoError(t, err)

			// 1. ExecutionRetainMS = math.MaxInt64 must fail before mutating any state.
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:             lease,
				ExecutionID:       "ovf-retain",
				ExecutionRetainMS: math.MaxInt64,
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns", Key: "k1", Value: []byte("should-not-commit")},
				},
				NowMS: t0,
			})
			require.Error(t, err)
			_, err = h.store.Get(ctx, part, "ns", "k1", t0)
			require.ErrorIs(t, err, ErrKeyNotFound)

			// 2. Mutation TTLMS overflow must fail before mutating any earlier mutation.
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "ovf-ttl",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns", Key: "k1", Value: []byte("first")},
					{Kind: OpPut, Namespace: "ns", Key: "k2", Value: []byte("second"), TTLMode: TTLFixed, TTLMS: math.MaxInt64},
				},
				NowMS: t0,
			})
			require.Error(t, err)
			_, err = h.store.Get(ctx, part, "ns", "k1", t0)
			require.ErrorIs(t, err, ErrKeyNotFound)

			// 3. Cooldown KeepaliveSec overflow must fail before mutating state.
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "ovf-cd",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns", Key: "k1", Value: []byte("first")},
				},
				Cooldowns: []CooldownIntent{
					{RuleID: "r1", DimKey: "d1", KeepaliveSec: math.MaxInt64 / 2, TriggerMS: t0, Ordinal: 0},
				},
				NowMS: t0,
			})
			require.Error(t, err)
			_, err = h.store.Get(ctx, part, "ns", "k1", t0)
			require.ErrorIs(t, err, ErrKeyNotFound)
		})
	}
}

func TestHardening_P0_09_P0_10_SnapshotValidationAndFullRecovery(t *testing.T) {
	// 1. ValidateSnapshot unit checks.
	part := testPartition("p0-09-val")
	nowMS := int64(5_000_000)
	baseSnap := func() *PartitionSnapshot {
		return &PartitionSnapshot{
			SchemaVersion: SnapshotSchemaVersion,
			Partition:     part,
			FenceToken:    2,
			WatermarkMS:   nowMS,
			Records: []Record{
				{Namespace: "ns", Key: "k1", Value: []byte("v1"), Version: 1, TTLMode: TTLNone, UpdatedAtMS: nowMS},
			},
			CreatedAtMS: nowMS,
		}
	}

	require.ErrorIs(t, ValidateSnapshot(nil, DefaultQuotaConfig(), nowMS), ErrCorruptedSnapshot)

	badSchema := baseSnap()
	badSchema.SchemaVersion = 99
	require.ErrorIs(t, ValidateSnapshot(badSchema, DefaultQuotaConfig(), nowMS), ErrCorruptedSnapshot)

	badUTF8 := baseSnap()
	badUTF8.Records[0].Key = string([]byte{0xff, 0xfe})
	require.ErrorIs(t, ValidateSnapshot(badUTF8, DefaultQuotaConfig(), nowMS), ErrCorruptedSnapshot)

	dupKey := baseSnap()
	dupKey.Records = append(dupKey.Records, Record{
		Namespace: "ns", Key: "k1", Value: []byte("v2"), Version: 2, TTLMode: TTLNone, UpdatedAtMS: nowMS,
	})
	require.ErrorIs(t, ValidateSnapshot(dupKey, DefaultQuotaConfig(), nowMS), ErrCorruptedSnapshot)

	zeroVer := baseSnap()
	zeroVer.Records[0].Version = 0
	require.ErrorIs(t, ValidateSnapshot(zeroVer, DefaultQuotaConfig(), nowMS), ErrCorruptedSnapshot)

	badTTL := baseSnap()
	badTTL.Records[0].TTLMode = TTLNone
	badTTL.Records[0].ExpiresAtMS = nowMS + 1000
	require.ErrorIs(t, ValidateSnapshot(badTTL, DefaultQuotaConfig(), nowMS), ErrCorruptedSnapshot)

	overQuota := baseSnap()
	overQuota.Records = append(overQuota.Records, Record{
		Namespace: "ns", Key: "k2", Value: []byte("v2"), Version: 1, TTLMode: TTLNone, UpdatedAtMS: nowMS,
	})
	require.ErrorIs(t, ValidateSnapshot(overQuota, QuotaConfig{MaxKeyBytes: 64, MaxValueBytes: 64, MaxKeysPerPartition: 1, MaxBytesPerPartition: 1024}, nowMS), ErrQuotaExceeded)

	// Legacy schema v1 snapshot must still validate cleanly for rolling upgrades.
	v1Snap := baseSnap()
	v1Snap.SchemaVersion = 1
	v1Digest, err := v1Snap.ComputeSHA256()
	require.NoError(t, err)
	v1Snap.SHA256 = v1Digest
	require.NoError(t, ValidateSnapshot(v1Snap, DefaultQuotaConfig(), nowMS))

	// 2. Full conformance: Import rejection on active lease / stale watermark,
	// plus full execution/dedup/cooldown/outbox/RecoveryGeneration preservation!
	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			p := testPartition("p0-10-recovery")
			t0 := int64(6_000_000)

			lease1, err := h.store.AcquireLease(ctx, p, "w1", 60*time.Second, t0)
			require.NoError(t, err)

			sigPayload := []byte(`{"alert":"brute_force","bin":"\u0000"}`)
			res1, err := h.store.Commit(ctx, CommitRequest{
				Lease:       lease1,
				ExecutionID: "exec-survive-1",
				DedupKey:    "dedup-survive-1",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns", Key: "live", Value: []byte("val-1"), TTLMode: TTLNone},
					{Kind: OpPut, Namespace: "ns", Key: "temp-del", Value: []byte("bye"), TTLMode: TTLNone},
				},
				Cooldowns: []CooldownIntent{
					{RuleID: "r1", DimKey: "host=web1", KeepaliveSec: 3600, TriggerMS: t0, Ordinal: 0},
				},
				Outbox: []OutboxItem{
					{OutputID: "sig-001", Kind: "signal", Payload: sigPayload, Ordinal: 0},
				},
				NextWatermarkMS:   2000,
				NextCursor:        "cur-2000",
				AdvanceCheckpoint: true,
				NowMS:             t0,
				ExecutionRetainMS: 3_600_000,
			})
			require.NoError(t, err)
			require.Len(t, res1.CommittedOutbox, 1)

			// Delete temp-del so its version floor (1) is recorded for post-restore ABA safety.
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease1,
				ExecutionID: "exec-del-temp",
				Mutations: []Mutation{
					{Kind: OpDelete, Namespace: "ns", Key: "temp-del"},
				},
				NowMS: t0 + 100,
			})
			require.NoError(t, err)

			// Export snapshot at t0+200.
			snap, err := h.store.ExportPartition(ctx, p, t0+200)
			require.NoError(t, err)
			assert.Equal(t, SnapshotSchemaVersion, snap.SchemaVersion)
			assert.Len(t, snap.Executions, 2)
			assert.Len(t, snap.Dedups, 1)
			assert.Len(t, snap.Cooldowns, 1)

			// Active unexpired lease MUST block ImportPartition!
			require.ErrorIs(t, h.store.ImportPartition(ctx, snap, t0+300), ErrFenced)

			// Release lease, then importing an OLDER watermark snapshot MUST fail with ErrStaleSnapshot!
			require.NoError(t, h.store.ReleaseLease(ctx, lease1))
			staleSnap := *snap
			staleSnap.WatermarkMS = 1000
			staleSnap.SHA256 = ""
			require.ErrorIs(t, h.store.ImportPartition(ctx, &staleSnap, t0+350), ErrStaleSnapshot)

			// Simulate pre-crash lease acquired AFTER snapshot (fence=2, gen=0).
			preCrashLease, err := h.store.AcquireLease(ctx, p, "w-same", 60*time.Second, t0+400)
			require.NoError(t, err)
			assert.Equal(t, uint64(2), preCrashLease.FenceToken)
			assert.Equal(t, uint64(0), preCrashLease.RecoveryGeneration)

			// Total hot-store loss -> restore from snapshot!
			h.wipe()
			require.NoError(t, h.store.ImportPartition(ctx, snap, t0+500))

			// Same worker name re-acquires lease after restore -> fence=2 again, BUT RecoveryGeneration=1!
			postRestoreLease, err := h.store.AcquireLease(ctx, p, "w-same", 60*time.Second, t0+500)
			require.NoError(t, err)
			assert.Equal(t, uint64(2), postRestoreLease.FenceToken)
			assert.Equal(t, uint64(1), postRestoreLease.RecoveryGeneration)

			// Pre-crash zombie lease (SAME owner "w-same", SAME fence=2, OLD gen=0) MUST be fenced!
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       preCrashLease,
				ExecutionID: "zombie-1",
				NowMS:       t0 + 600,
			})
			require.ErrorIs(t, err, ErrFenced)
			_, okRenew, err := h.store.RenewLease(ctx, preCrashLease, 60*time.Second)
			require.NoError(t, err)
			assert.False(t, okRenew)

			// Retrying exec-survive-1 after restore MUST return AlreadyCommitted + preserved CommittedOutbox!
			retryExec, err := h.store.Commit(ctx, CommitRequest{
				Lease:       postRestoreLease,
				ExecutionID: "exec-survive-1",
				NowMS:       t0 + 600,
			})
			require.NoError(t, err)
			assert.True(t, retryExec.AlreadyCommitted)
			require.Len(t, retryExec.CommittedOutbox, 1)
			assert.Equal(t, "sig-001", retryExec.CommittedOutbox[0].OutputID)
			assert.Equal(t, sigPayload, retryExec.CommittedOutbox[0].Payload)

			// Retrying same DedupKey with a different execution ID MUST also return AlreadyCommitted + outbox!
			retryDedup, err := h.store.Commit(ctx, CommitRequest{
				Lease:       postRestoreLease,
				ExecutionID: "exec-new-id",
				DedupKey:    "dedup-survive-1",
				NowMS:       t0 + 600,
			})
			require.NoError(t, err)
			assert.True(t, retryDedup.AlreadyCommitted)
			require.Len(t, retryDedup.CommittedOutbox, 1)
			assert.Equal(t, sigPayload, retryDedup.CommittedOutbox[0].Payload)

			// Cooldown MUST still suppress alerts after restore!
			cdRes, err := h.store.Commit(ctx, CommitRequest{
				Lease:       postRestoreLease,
				ExecutionID: "exec-cd-check",
				Cooldowns: []CooldownIntent{
					{RuleID: "r1", DimKey: "host=web1", KeepaliveSec: 3600, TriggerMS: t0 + 700, Ordinal: 0},
				},
				Outbox: []OutboxItem{
					{OutputID: "suppressed-after-restore", Kind: "signal", Payload: []byte("x"), Ordinal: 0},
				},
				NowMS: t0 + 700,
			})
			require.NoError(t, err)
			assert.True(t, cdRes.FilteredOrdinals[0])
			assert.Empty(t, cdRes.CommittedOutbox)

			// Recreating temp-del after restore MUST get version 2 (never resets to 1: ABA safe across crash!).
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       postRestoreLease,
				ExecutionID: "exec-recreate-temp",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns", Key: "temp-del", Value: []byte("reborn")},
				},
				NowMS: t0 + 800,
			})
			require.NoError(t, err)
			reborn, err := h.store.Get(ctx, p, "ns", "temp-del", t0+800)
			require.NoError(t, err)
			assert.Equal(t, uint64(2), reborn.Version)
		})
	}
}

func TestHardening_P0_11_TransactionalOutboxRetryRecovery(t *testing.T) {
	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			part := testPartition("p0-11-outbox")
			t0 := int64(7_000_000)

			lease, err := h.store.AcquireLease(ctx, part, "w1", 60*time.Second, t0)
			require.NoError(t, err)

			binPayload := []byte{0x00, '|', ':', ',', 0xff, 'o', 'k'}
			req := CommitRequest{
				Lease:       lease,
				ExecutionID: "outbox-exec-1",
				DedupKey:    "outbox-dedup-1",
				Cooldowns: []CooldownIntent{
					{RuleID: "r1", DimKey: "dimA", KeepaliveSec: 60, TriggerMS: t0, Ordinal: 0},
					{RuleID: "r1", DimKey: "dimA", KeepaliveSec: 60, TriggerMS: t0, Ordinal: 1}, // suppressed
					{RuleID: "r1", DimKey: "dimB", KeepaliveSec: 60, TriggerMS: t0, Ordinal: 2},
				},
				Outbox: []OutboxItem{
					{OutputID: "o-0", Kind: "signal", Payload: binPayload, Ordinal: 0},
					{OutputID: "o-1", Kind: "signal", Payload: []byte("should-be-filtered"), Ordinal: 1},
					{OutputID: "o-2", Kind: "signal", Payload: []byte(`{"dim":"B"}`), Ordinal: 2},
				},
				NowMS: t0,
			}

			res1, err := h.store.Commit(ctx, req)
			require.NoError(t, err)
			assert.False(t, res1.AlreadyCommitted)
			require.Len(t, res1.CommittedOutbox, 2)
			assert.Equal(t, "o-0", res1.CommittedOutbox[0].OutputID)
			assert.Equal(t, binPayload, res1.CommittedOutbox[0].Payload)
			assert.Equal(t, "o-2", res1.CommittedOutbox[1].OutputID)
			assert.Equal(t, []byte(`{"dim":"B"}`), res1.CommittedOutbox[1].Payload)

			// Simulate lost response -> retry with same ExecutionID!
			resRetry, err := h.store.Commit(ctx, req)
			require.NoError(t, err)
			assert.True(t, resRetry.AlreadyCommitted)
			assert.Equal(t, res1.CommittedOutbox, resRetry.CommittedOutbox)
		})
	}
}

func TestHardening_P0_12_StateTxnCASCompressionCASDeleteAndABAPrevention(t *testing.T) {
	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			part := testPartition("p0-12-cas")
			t0 := int64(8_000_000)

			lease, err := h.store.AcquireLease(ctx, part, "w1", 60*time.Second, t0)
			require.NoError(t, err)

			// 1. Empty key: Put("x", 42) -> PutCAS("x", 99, 1) -> BuildPlan emits OpCAS(ExpectedVersion=0) -> Commit SUCCEEDS!
			txn1 := NewStateTxn(h.store, part, t0, WithTxnProfile(execctx.ProfileDetect))
			require.NoError(t, txn1.Put("ns", "x", []byte("42"), "int", TTLNone, 0))
			// Wrong overlay expected version MUST fail eagerly with ErrCASConflict!
			require.ErrorIs(t, txn1.PutCAS("ns", "x", 5, []byte("bad"), "int", TTLNone, 0), ErrCASConflict)
			// Matching overlay expected version (1) succeeds and advances overlay to 2.
			require.NoError(t, txn1.PutCAS("ns", "x", 1, []byte("99"), "int", TTLNone, 0))
			ryw, err := txn1.Get(ctx, "ns", "x")
			require.NoError(t, err)
			assert.Equal(t, uint64(2), ryw.Version)
			assert.Equal(t, []byte("99"), ryw.Value)

			plan1, err := txn1.BuildPlan()
			require.NoError(t, err)
			require.Len(t, plan1, 1)
			assert.Equal(t, OpCAS, plan1[0].Kind)
			assert.Equal(t, uint64(0), plan1[0].ExpectedVersion)

			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "cas-compress-1",
				Mutations:   plan1,
				NowMS:       t0,
			})
			require.NoError(t, err)

			persistedX, err := h.store.Get(ctx, part, "ns", "x", t0)
			require.NoError(t, err)
			assert.Equal(t, []byte("99"), persistedX.Value)
			assert.Equal(t, uint64(1), persistedX.Version)

			// 2. Delete-ABA prevention: Worker A reads x at v1; Worker B deletes & recreates x -> gets v2!
			// Worker A's stale OpCAS(expected=1) MUST fail with ErrCASConflict!
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "aba-del",
				Mutations: []Mutation{
					{Kind: OpDelete, Namespace: "ns", Key: "x"},
				},
				NowMS: t0 + 10,
			})
			require.NoError(t, err)

			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "aba-recreate",
				Mutations: []Mutation{
					{Kind: OpCAS, Namespace: "ns", Key: "x", ExpectedVersion: 0, Value: []byte("reborn")},
				},
				NowMS: t0 + 20,
			})
			require.NoError(t, err)

			rebornX, err := h.store.Get(ctx, part, "ns", "x", t0+20)
			require.NoError(t, err)
			assert.Equal(t, uint64(2), rebornX.Version, "recreated key after delete MUST NOT reset to v1")

			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "aba-stale-worker-a",
				Mutations: []Mutation{
					{Kind: OpCAS, Namespace: "ns", Key: "x", ExpectedVersion: 1, Value: []byte("stale-overwrite")},
				},
				NowMS: t0 + 30,
			})
			require.ErrorIs(t, err, ErrCASConflict)

			// 3. Explicit CAS-delete(expected=0): Worker A reads absent "ghost", then Delete("ghost").
			// Worker B creates "ghost" before Worker A commits -> Worker A MUST get ErrCASConflict!
			txnGhost := NewStateTxn(h.store, part, t0+40, WithTxnProfile(execctx.ProfileDetect))
			_, err = txnGhost.Get(ctx, "ns", "ghost")
			require.ErrorIs(t, err, ErrKeyNotFound)
			require.NoError(t, txnGhost.Delete("ns", "ghost"))
			ghostPlan, err := txnGhost.BuildPlan()
			require.NoError(t, err)
			require.Len(t, ghostPlan, 1)
			assert.Equal(t, OpDelete, ghostPlan[0].Kind)
			assert.True(t, ghostPlan[0].HasExpectedVersion)
			assert.Equal(t, uint64(0), ghostPlan[0].ExpectedVersion)

			// Concurrent Worker B creates "ghost".
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "ghost-create-b",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns", Key: "ghost", Value: []byte("created-by-b")},
				},
				NowMS: t0 + 45,
			})
			require.NoError(t, err)

			// Worker A's CAS-delete(expected=0) MUST fail closed!
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "ghost-del-a",
				Mutations:   ghostPlan,
				NowMS:       t0 + 50,
			})
			require.ErrorIs(t, err, ErrCASConflict)

			// Worker B's key MUST survive untouched!
			ghostRec, err := h.store.Get(ctx, part, "ns", "ghost", t0+50)
			require.NoError(t, err)
			assert.Equal(t, []byte("created-by-b"), ghostRec.Value)
		})
	}
}

type failingSnapshotStore struct {
	SnapshotStore
	mu              sync.Mutex
	failPutCount    int
	permanentPutErr error
	delayPutKey     string
	delayCh         chan struct{}
	onPutStarted    chan struct{}
}

func (f *failingSnapshotStore) Put(ctx context.Context, objectKey string, data []byte) error {
	f.mu.Lock()
	if f.delayPutKey != "" && strings.Contains(objectKey, f.delayPutKey) {
		ch := f.delayCh
		started := f.onPutStarted
		f.delayPutKey = ""
		f.mu.Unlock()
		if started != nil {
			close(started)
		}
		if ch != nil {
			<-ch
		}
		return f.SnapshotStore.Put(ctx, objectKey, data)
	}
	if f.permanentPutErr != nil {
		err := f.permanentPutErr
		f.mu.Unlock()
		return err
	}
	if f.failPutCount > 0 {
		f.failPutCount--
		f.mu.Unlock()
		return fmt.Errorf("%w: transient HTTP 500", ErrStorageUnavailable)
	}
	f.mu.Unlock()
	return f.SnapshotStore.Put(ctx, objectKey, data)
}

func TestHardening_P0_13_P2_04_P2_05_SnapshotOrderingRetryCloseGzipCapAndS3Pagination(t *testing.T) {
	ctx := context.Background()

	// 1. Out-of-order concurrent SavePartition: slow older save (wm=100) finishes AFTER newer save (wm=200).
	// RestorePartition MUST restore wm=200!
	t.Run("generation_ordering_prevents_stale_overwrite", func(t *testing.T) {
		mem := NewMemoryStore()
		part := testPartition("p0-13-order")
		t0 := int64(10_000_000)

		lease, err := mem.AcquireLease(ctx, part, "w1", 60*time.Second, t0)
		require.NoError(t, err)

		// Commit watermark=100.
		_, err = mem.Commit(ctx, CommitRequest{
			Lease:             lease,
			ExecutionID:       "wm-100",
			Mutations:         []Mutation{{Kind: OpPut, Namespace: "ns", Key: "k", Value: []byte("v100")}},
			NextWatermarkMS:   100,
			NextCursor:        "c100",
			AdvanceCheckpoint: true,
			NowMS:             t0,
		})
		require.NoError(t, err)

		releaseSlow := make(chan struct{})
		slowStarted := make(chan struct{})
		backing := NewMemorySnapshotStore()
		hookStore := &failingSnapshotStore{
			SnapshotStore: backing,
			delayPutKey:   "00000000000000000100",
			delayCh:       releaseSlow,
			onPutStarted:  slowStarted,
		}
		mgr := NewSnapshotManager(mem, hookStore)

		var slowErr error
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, slowErr = mgr.SavePartition(ctx, part, t0+10)
		}()
		<-slowStarted

		// While wm=100 upload is paused, advance state to watermark=200 and save fast!
		_, err = mem.Commit(ctx, CommitRequest{
			Lease:             lease,
			ExecutionID:       "wm-200",
			Mutations:         []Mutation{{Kind: OpPut, Namespace: "ns", Key: "k", Value: []byte("v200")}},
			NextWatermarkMS:   200,
			NextCursor:        "c200",
			AdvanceCheckpoint: true,
			NowMS:             t0 + 20,
		})
		require.NoError(t, err)

		_, err = mgr.SavePartition(ctx, part, t0+30)
		require.NoError(t, err)

		// Now let the older slow wm=100 upload finish LAST!
		close(releaseSlow)
		wg.Wait()
		require.NoError(t, slowErr)

		// Wipe and restore -> MUST get watermark=200, value="v200"!
		mem.Reset()
		restored, err := mgr.RestorePartition(ctx, part, t0+40)
		require.NoError(t, err)
		assert.Equal(t, int64(200), restored.WatermarkMS)
		assert.Equal(t, "c200", restored.Cursor)
		rec, err := mem.Get(ctx, part, "ns", "k", t0+40)
		require.NoError(t, err)
		assert.Equal(t, []byte("v200"), rec.Value)
	})

	// 2. Async retry succeeds on transient errors; permanent failure propagates from Close() to concurrent callers!
	t.Run("async_retry_and_close_error_propagation", func(t *testing.T) {
		mem := NewMemoryStore()
		part := testPartition("p0-13-retry")
		t0 := int64(11_000_000)
		lease, err := mem.AcquireLease(ctx, part, "w1", 60*time.Second, t0)
		require.NoError(t, err)
		_, err = mem.Commit(ctx, CommitRequest{
			Lease:       lease,
			ExecutionID: "e1",
			Mutations:   []Mutation{{Kind: OpPut, Namespace: "ns", Key: "k", Value: []byte("ok")}},
			NowMS:       t0,
		})
		require.NoError(t, err)

		// 2a. Transient failure (fails 2x then succeeds).
		transient := &failingSnapshotStore{SnapshotStore: NewMemorySnapshotStore(), failPutCount: 2}
		mgrOK := NewSnapshotManager(mem, transient,
			WithSnapshotDebounce(5*time.Millisecond),
			WithSnapshotRetry(3, 5*time.Millisecond),
		)
		mgrOK.ScheduleSave(part)
		require.NoError(t, mgrOK.Close(ctx))

		mem.Reset()
		_, err = mgrOK.RestorePartition(ctx, part, t0+100)
		require.NoError(t, err)

		// 2b. Permanent failure (HTTP 500) -> Close MUST return the error to ALL concurrent Close callers!
		permErr := errors.New("HTTP 500 permanent failure")
		permStore := &failingSnapshotStore{SnapshotStore: NewMemorySnapshotStore(), permanentPutErr: permErr}
		mgrFail := NewSnapshotManager(mem, permStore,
			WithSnapshotDebounce(5*time.Millisecond),
			WithSnapshotRetry(1, 5*time.Millisecond),
		)
		mgrFail.ScheduleSave(part)

		var errA, errB error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); errA = mgrFail.Close(ctx) }()
		go func() { defer wg.Done(); errB = mgrFail.Close(ctx) }()
		wg.Wait()
		require.ErrorIs(t, errA, permErr)
		require.ErrorIs(t, errB, permErr)
		require.ErrorIs(t, mgrFail.Close(ctx), permErr, "subsequent Close must also report final error")
	})

	// 3. Gzip decompression bomb cap (P2-04).
	t.Run("gzip_bomb_capped_by_limit_reader", func(t *testing.T) {
		mem := NewMemoryStore()
		objStore := NewMemorySnapshotStore()
		part := testPartition("p2-04-bomb")
		mgr := NewSnapshotManager(mem, objStore, WithMaxSnapshotBytes(1024))

		// Compress 64 KiB of zeroes into a tiny ~100-byte gzip payload!
		var gzBuf bytes.Buffer
		gzw := gzip.NewWriter(&gzBuf)
		_, err := gzw.Write(bytes.Repeat([]byte("A"), 64*1024))
		require.NoError(t, err)
		require.NoError(t, gzw.Close())
		require.Less(t, gzBuf.Len(), 512, "compressed bomb must be tiny")

		require.NoError(t, objStore.Put(ctx, mgr.ObjectKey(part), gzBuf.Bytes()))
		_, err = mgr.RestorePartition(ctx, part, 1000)
		require.ErrorIs(t, err, ErrCorruptedSnapshot)
	})

	// 4. Unambiguous path segment encoding ("" vs "_").
	t.Run("unambiguous_segments", func(t *testing.T) {
		mgr := NewSnapshotManager(NewMemoryStore(), NewMemorySnapshotStore())
		pEmpty := PartitionKey{WorkspaceUUID: "", RuleID: "r", PartitionKey: "p", StateEpoch: 1}
		pUnder := PartitionKey{WorkspaceUUID: "_", RuleID: "r", PartitionKey: "p", StateEpoch: 1}
		assert.NotEqual(t, mgr.PartitionPrefix(pEmpty), mgr.PartitionPrefix(pUnder))
	})
}

func TestHardening_P1_CheckpointEffectiveQuotaDecodeBoundsAndWindows(t *testing.T) {
	// 1. P1-07 (Atomic checkpoint) & P1-10 (EffectiveQuota) across all stores.
	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			part := testPartition("p1-cp-quota")
			t0 := int64(12_000_000)

			lease, err := h.store.AcquireLease(ctx, part, "w1", 60*time.Second, t0)
			require.NoError(t, err)

			// Advance checkpoint to (200, "B").
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:             lease,
				ExecutionID:       "cp-1",
				NextWatermarkMS:   200,
				NextCursor:        "B",
				AdvanceCheckpoint: true,
				NowMS:             t0,
			})
			require.NoError(t, err)

			// Stale checkpoint (100, "A") MUST NOT overwrite cursor "B"!
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:             lease,
				ExecutionID:       "cp-stale",
				NextWatermarkMS:   100,
				NextCursor:        "A",
				AdvanceCheckpoint: true,
				NowMS:             t0 + 10,
			})
			require.NoError(t, err)

			snap, err := h.store.ExportPartition(ctx, part, t0+20)
			require.NoError(t, err)
			assert.Equal(t, int64(200), snap.WatermarkMS)
			assert.Equal(t, "B", snap.Cursor, "stale watermark must NEVER overwrite cursor")

			// P1-10: EffectiveQuota restricts MaxKeysPerPartition to 1 even though store allows 50000!
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "eq-fail",
				EffectiveQuota: &QuotaConfig{
					MaxKeysPerPartition: 1,
				},
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns", Key: "k1", Value: []byte("1")},
					{Kind: OpPut, Namespace: "ns", Key: "k2", Value: []byte("2")},
				},
				NowMS: t0 + 30,
			})
			require.ErrorIs(t, err, ErrQuotaExceeded)
		})
	}

	// 2. P1-09: Subtraction-safe bounds check (no integer overflow panic on MaxInt length).
	t.Run("P1-09_subtraction_safe_decode", func(t *testing.T) {
		maliciousRec := fmt.Sprintf("1|none|0|100|%d|x|val", math.MaxInt)
		_, err := decodeRedisRecord("ns", "k", maliciousRec)
		require.ErrorIs(t, err, ErrStorageUnavailable)

		badSepRec := "1|none|0|100|3|abcXval"
		_, err = decodeRedisRecord("ns", "k", badSepRec)
		require.ErrorIs(t, err, ErrStorageUnavailable)

		maliciousField := fmt.Sprintf("%d:ns:key", math.MaxInt)
		_, _, err = decodeRedisField(maliciousField)
		require.ErrorIs(t, err, ErrStorageUnavailable)

		badSepField := "2:nsXkey"
		_, _, err = decodeRedisField(badSepField)
		require.ErrorIs(t, err, ErrStorageUnavailable)

		maliciousOutbox := fmt.Sprintf("1:0|%d|x|1|k|1|p|", math.MaxInt)
		_, err = decodeOutboxBlob(maliciousOutbox)
		require.ErrorIs(t, err, ErrStorageUnavailable)
	})

	// 3. P1-19 & P1-20: SumWindowState upper bound & deterministic Shewchuk summation + ExactDistinct future exclusion.
	t.Run("P1-19_P1-20_window_future_exclusion_and_shewchuk_determinism", func(t *testing.T) {
		w := NewSumWindowState(60_000, 10)
		winMS := int64(300_000)

		// Add buckets at 12:00 (1e16), 12:01 (1.0), 12:02 (-1e16), 12:10 (999.0 in future!).
		t1200 := int64(12 * 3600 * 1000)
		w.Add("e1", 1e16, t1200, winMS, 100)
		w.Add("e2", 1.0, t1200+60_000, winMS, 100)
		w.Add("e3", -1e16, t1200+120_000, winMS, 100)
		w.Add("e4", 999.0, t1200+600_000, winMS, 100) // future relative to 12:02!

		// Querying at 12:02 MUST exclude 12:10 future bucket AND compute exact 1.0 deterministically!
		// Wait: 12:10 pruned 12:00..12:02 if windowMS=5m; use windowMS=15m so all 4 buckets coexist!
		w2 := NewSumWindowState(60_000, 30)
		win15m := int64(15 * 60_000)
		w2.Add("e1", 1e16, t1200, win15m, 100)
		w2.Add("e2", 1.0, t1200+60_000, win15m, 100)
		w2.Add("e3", -1e16, t1200+120_000, win15m, 100)
		w2.Add("e4", 999.0, t1200+600_000, win15m, 100)

		for i := 0; i < 50; i++ {
			got := w2.Sum(t1200+120_000, win15m)
			assert.Equal(t, 1.0, got, "Shewchuk sorted sum must equal 1.0 deterministically and exclude future 12:10 bucket")
		}
		assert.Equal(t, 1000.0, w2.Sum(t1200+600_000, win15m))

		// ExactDistinctWindowState.Count excludes future members (lastSeenMS > nowMS).
		dw := NewExactDistinctWindowState(10)
		_, err := dw.Add("past", t1200, win15m)
		require.NoError(t, err)
		_, err = dw.Add("future", t1200+600_000, win15m)
		require.NoError(t, err)
		assert.Equal(t, int64(1), dw.Count(t1200+60_000, win15m), "future member must not be counted at earlier nowMS")
		assert.Equal(t, int64(2), dw.Count(t1200+600_000, win15m))
	})

	// 4. P0-05: Unknown & Legacy profiles fail closed as ReadOnly in WithTxnProfile.
	t.Run("P0-05_WithTxnProfile_fail_closed", func(t *testing.T) {
		store := NewMemoryStore()
		part := testPartition("p0-05-prof")
		for _, p := range []execctx.ExecutionProfile{execctx.ProfileJudge, execctx.ProfileLegacy, execctx.ExecutionProfile("detcet"), ""} {
			txn := NewStateTxn(store, part, 1000, WithTxnProfile(p))
			assert.True(t, txn.ReadOnly, "profile %q must fail closed as ReadOnly", p)
			assert.False(t, txn.Isolated)
			require.ErrorIs(t, txn.Put("ns", "k", []byte("v"), "s", TTLNone, 0), ErrReadOnly)
		}
	})
}


// ============================================================================
// Milestone 2 Hardening & Option C DeliveryStore Conformance Tests
// ============================================================================

func TestM2_PartitionKeyModeAndHashTags(t *testing.T) {
	ec := &execctx.Context{
		WorkspaceUUID: "ws-1",
		Mode:          "siem",
		RuleID:        "r-1",
		PartitionKey:  "p-1",
		StateEpoch:    2,
	}
	pk := PartitionKeyFromContext(ec)
	assert.Equal(t, "siem", pk.Mode)

	pkCSPM := pk
	pkCSPM.Mode = "cspm"
	pkEmpty := pk
	pkEmpty.Mode = ""
	assert.NotEqual(t, pk.HashTag(), pkCSPM.HashTag())
	assert.NotEqual(t, pk.HashTag(), pkEmpty.HashTag())
	assert.NotEqual(t, pkCSPM.HashTag(), pkEmpty.HashTag())

	// Colon separation prevents tuple collisions between Mode and RuleID.
	pkA := PartitionKey{WorkspaceUUID: "ws", Mode: "a:b", RuleID: "c", PartitionKey: "p", StateEpoch: 1}
	pkB := PartitionKey{WorkspaceUUID: "ws", Mode: "a", RuleID: "b:c", PartitionKey: "p", StateEpoch: 1}
	assert.NotEqual(t, pkA.HashTag(), pkB.HashTag())

	// All 12 Redis keys share the exact same single-slot HashTag.
	rs := NewRedisStore(NewMockRedisClient())
	allKeys := rs.allPartitionKeys(pk)
	require.Len(t, allKeys, 12)
	tag0, ok0 := ExtractRedisHashTag(allKeys[0])
	require.True(t, ok0)
	for _, k := range allKeys {
		tag, ok := ExtractRedisHashTag(k)
		require.True(t, ok, "key %s missing hash tag", k)
		assert.Equal(t, tag0, tag, "key %s must share same slot hash tag", k)
	}
}

func TestM2_ServerTimeDecouplingAndImmutableRenewLease(t *testing.T) {
	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			part := PartitionKey{WorkspaceUUID: "ws", Mode: "siem", RuleID: "r-time", PartitionKey: "p1", StateEpoch: 1}
			serverT0 := int64(1_000_000)
			h.clock.Set(time.UnixMilli(serverT0))

			// Acquire lease with 10s TTL -> expires at serverT0 + 10_000 (despite passed nowMS=1).
			lease, err := h.store.AcquireLease(ctx, part, "w1", 10*time.Second, 1)
			require.NoError(t, err)
			assert.Equal(t, serverT0+10_000, lease.ExpiresAtMS)

			// Commit with historical/future execCtx.NowMS() succeeds as long as server TIME < expires_at_ms!
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "exec-hist-1",
				Mutations: []Mutation{
					{Kind: OpPut, Namespace: "ns", Key: "k1", Value: []byte("ok")},
				},
				NowMS: serverT0 + 999_999_999,
			})
			require.NoError(t, err)

			// RenewLease returns a freshly allocated *Lease without mutating the input pointer (P1-04).
			h.clock.Set(time.UnixMilli(serverT0 + 5_000))
			origExp := lease.ExpiresAtMS
			renewed, ok, err := h.store.RenewLease(ctx, lease, 10*time.Second)
			require.NoError(t, err)
			assert.True(t, ok)
			require.NotNil(t, renewed)
			assert.NotSame(t, lease, renewed)
			assert.Equal(t, origExp, lease.ExpiresAtMS, "input *Lease must remain immutable")
			assert.Equal(t, serverT0+15_000, renewed.ExpiresAtMS)

			// Advance server clock past expiry; even with small CommitRequest.NowMS, Commit MUST fail with ErrFenced!
			h.clock.Set(time.UnixMilli(serverT0 + 15_000))
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:       renewed,
				ExecutionID: "exec-expired-server-time",
				NowMS:       100,
			})
			require.ErrorIs(t, err, ErrFenced)
		})
	}
}

func TestM2_CommitCASReadySentinelAndGCBatchCap(t *testing.T) {
	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			part := PartitionKey{WorkspaceUUID: "ws", Mode: "siem", RuleID: "r-cas", PartitionKey: "p1", StateEpoch: 1}
			t0 := int64(2_000_000)
			h.clock.Set(time.UnixMilli(t0))

			lease, err := h.store.AcquireLease(ctx, part, "w1", 60*time.Second, t0)
			require.NoError(t, err)

			// 1. UNINITIALIZED partition rejects RequireReadySentinel.
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:                lease,
				ExecutionID:          "e-not-ready",
				RequireReadySentinel: true,
				NowMS:                t0,
			})
			require.ErrorIs(t, err, ErrPartitionBlocked)

			// 2. HYDRATING still rejects, READY allows.
			lcStore := h.store.(PartitionLifecycleStore)
			require.NoError(t, lcStore.SetLifecycleState(ctx, part, PartitionHydrating, 0))
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:                lease,
				ExecutionID:          "e-hydrating",
				RequireReadySentinel: true,
				NowMS:                t0,
			})
			require.ErrorIs(t, err, ErrPartitionBlocked)

			require.NoError(t, lcStore.SetLifecycleState(ctx, part, PartitionReady, 0))

			// 3. ExpectedWatermarkMS / ExpectedRevision conflicts fail before writes.
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:                lease,
				ExecutionID:          "e-wm-conflict",
				HasExpectedWatermark: true,
				ExpectedWatermarkMS:  12345,
				RequireReadySentinel: true,
				NowMS:                t0,
			})
			require.ErrorIs(t, err, ErrWatermarkConflict)

			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:                lease,
				ExecutionID:          "e-rev-conflict",
				HasExpectedRevision:  true,
				ExpectedRevision:     99,
				RequireReadySentinel: true,
				NowMS:                t0,
			})
			require.ErrorIs(t, err, ErrRevisionConflict)

			// 4. Matching CAS succeeds and monotonically increments CommitRevision.
			res1, err := h.store.Commit(ctx, CommitRequest{
				Lease:                lease,
				ExecutionID:          "e-cas-1",
				Mutations:            []Mutation{{Kind: OpPut, Namespace: "ns", Key: "k1", Value: []byte("v1")}},
				HasExpectedWatermark: true,
				ExpectedWatermarkMS:  0,
				HasExpectedRevision:  true,
				ExpectedRevision:     0,
				RequireReadySentinel: true,
				NextWatermarkMS:      5000,
				NextCursor:           "cur-5000",
				AdvanceCheckpoint:    true,
				NowMS:                t0,
			})
			require.NoError(t, err)
			assert.Equal(t, "e-cas-1", res1.CanonicalExecutionID)
			assert.Equal(t, uint64(1), res1.CommitRevision)
			assert.Equal(t, int64(5000), res1.WatermarkMS)
			assert.Equal(t, "cur-5000", res1.Cursor)

			// Retrying same executionID with original ExpectedWatermark=0/ExpectedRevision=0 returns AlreadyCommitted!
			resRetry, err := h.store.Commit(ctx, CommitRequest{
				Lease:                lease,
				ExecutionID:          "e-cas-1",
				HasExpectedWatermark: true,
				ExpectedWatermarkMS:  0,
				HasExpectedRevision:  true,
				ExpectedRevision:     0,
				RequireReadySentinel: true,
				NowMS:                t0 + 100,
			})
			require.NoError(t, err)
			assert.True(t, resRetry.AlreadyCommitted)
			assert.Equal(t, "e-cas-1", resRetry.CanonicalExecutionID)
			assert.Equal(t, uint64(1), resRetry.CommitRevision)
			assert.Equal(t, int64(5000), resRetry.WatermarkMS)
			assert.Equal(t, "cur-5000", resRetry.Cursor)
		})
	}

	// Verify MAX_DATA_GC_BATCHES=16 constant is present in LuaAtomicCommit.
	assert.Contains(t, LuaAtomicCommit, "MAX_DATA_GC_BATCHES = 16")
}

func TestM2_DeliveryStoreLifecycleCoalescingAndOutboxCap(t *testing.T) {
	smallKVQuota := QuotaConfig{
		MaxKeyBytes:          64,
		MaxValueBytes:        64,
		MaxKeysPerPartition:  10,
		MaxBytesPerPartition: 256,
	}
	for _, h := range makeHarnesses(t, smallKVQuota) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			ds := h.store.(DeliveryStore)
			part := PartitionKey{WorkspaceUUID: "ws", Mode: "siem", RuleID: "r-dlv", PartitionKey: "p1", StateEpoch: 1}
			t0 := int64(3_000_000)
			h.clock.Set(time.UnixMilli(t0))

			lease, err := h.store.AcquireLease(ctx, part, "w1", 60*time.Second, t0)
			require.NoError(t, err)

			// 1. Outbox item > KV MaxValueBytes (64 B) & > KV MaxBytesPerPartition (256 B) SUCCEEDS under 2 MiB OutboxMaxItemBytes!
			largeJSON := []byte(fmt.Sprintf(`{"alert":"brute_force","pad":"%s"}`, strings.Repeat("x", 1024)))
			require.Greater(t, len(largeJSON), smallKVQuota.MaxValueBytes)
			require.Greater(t, int64(len(largeJSON)), smallKVQuota.MaxBytesPerPartition)

			res1, err := h.store.Commit(ctx, CommitRequest{
				Lease:       lease,
				ExecutionID: "exec-dlv-1",
				DedupKey:    "dedup-dlv-1",
				Cooldowns: []CooldownIntent{
					{RuleID: "r1", DimKey: "host=a", KeepaliveSec: 60, TriggerMS: t0, Ordinal: 0},
					{RuleID: "r1", DimKey: "host=a", KeepaliveSec: 60, TriggerMS: t0, Ordinal: 1}, // suppressed
					{RuleID: "r1", DimKey: "host=b", KeepaliveSec: 60, TriggerMS: t0, Ordinal: 2},
				},
				Outbox: []OutboxItem{
					{OutputID: "o-0", Kind: "signal", Payload: largeJSON, Ordinal: 0},
					{OutputID: "o-1", Kind: "signal", Payload: []byte(`{"suppressed":true}`), Ordinal: 1},
					{OutputID: "o-2", Kind: "trigger", Payload: []byte(`{"alert":"second"}`), Ordinal: 2},
				},
				NextWatermarkMS:   1000,
				NextCursor:        "c1",
				AdvanceCheckpoint: true,
				NowMS:             t0,
			})
			require.NoError(t, err)
			require.Len(t, res1.CommittedOutbox, 2)

			// Outbox exceeding OutboxMaxItemBytes fails with ErrValueTooLarge.
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:              lease,
				ExecutionID:        "exec-dlv-toobig",
				OutboxMaxItemBytes: 128,
				Outbox: []OutboxItem{
					{OutputID: "o-big", Kind: "signal", Payload: largeJSON, Ordinal: 0},
				},
				NowMS: t0,
			})
			require.ErrorIs(t, err, ErrValueTooLarge)

			// 2. LookupExecution via executionID AND via dedupKey resolves canonical receipt + coalesced callback DeliveryItem!
			rcptByExec, err := ds.LookupExecution(ctx, part, "exec-dlv-1", "")
			require.NoError(t, err)
			require.NotNil(t, rcptByExec)
			assert.Equal(t, "exec-dlv-1", rcptByExec.CanonicalExecutionID)
			require.Len(t, rcptByExec.Deliveries, 1)

			rcptByDedup, err := ds.LookupExecution(ctx, part, "unknown-exec", "dedup-dlv-1")
			require.NoError(t, err)
			require.NotNil(t, rcptByDedup)
			assert.Equal(t, "exec-dlv-1", rcptByDedup.CanonicalExecutionID)
			require.Len(t, rcptByDedup.Deliveries, 1)

			dlv := rcptByDedup.Deliveries[0]
			assert.Equal(t, DeliveryKindCallback, dlv.Kind)
			assert.Equal(t, DeliveryPending, dlv.Status)
			assert.Equal(t, 0, dlv.OrdinalStart)
			assert.Equal(t, 2, dlv.OrdinalEnd)

			var coalesced struct {
				Results []json.RawMessage `json:"results"`
			}
			require.NoError(t, json.Unmarshal(dlv.Payload, &coalesced))
			require.Len(t, coalesced.Results, 2)

			// 3. EnsureCallbackOutbox creates an empty results: [] DeliveryItem when outputs are empty or all filtered.
			_, err = h.store.Commit(ctx, CommitRequest{
				Lease:                lease,
				ExecutionID:          "exec-dlv-empty",
				EnsureCallbackOutbox: true,
				Cooldowns: []CooldownIntent{
					{RuleID: "r1", DimKey: "host=a", KeepaliveSec: 60, TriggerMS: t0 + 100, Ordinal: 0},
				},
				Outbox: []OutboxItem{
					{OutputID: "o-filt", Kind: "signal", Payload: []byte(`{"x":1}`), Ordinal: 0},
				},
				NowMS: t0 + 100,
			})
			require.NoError(t, err)
			rcptEmpty, err := ds.LookupExecution(ctx, part, "exec-dlv-empty", "")
			require.NoError(t, err)
			require.NotNil(t, rcptEmpty)
			require.Len(t, rcptEmpty.Deliveries, 1)
			assert.Equal(t, []byte(`{"results":[]}`), rcptEmpty.Deliveries[0].Payload)

			// 4. ListDueDeliveries -> ClaimDelivery -> claim expiry re-surfaces -> RetryDelivery -> AckDelivery trims payload!
			due, err := ds.ListDueDeliveries(ctx, part, t0+100, 10)
			require.NoError(t, err)
			require.Len(t, due, 2)

			claim1, err := ds.ClaimDelivery(ctx, due[0], "cb-worker-1", 5*time.Second)
			require.NoError(t, err)
			assert.Equal(t, DeliverySending, claim1.Item.Status)
			assert.Equal(t, 1, claim1.Item.AttemptCount)

			// Active SENDING claim is NOT returned by ListDueDeliveries before claim expiry!
			dueDuringClaim, err := ds.ListDueDeliveries(ctx, part, t0+2000, 10)
			require.NoError(t, err)
			for _, ref := range dueDuringClaim {
				assert.NotEqual(t, claim1.Ref.DeliveryID, ref.DeliveryID)
			}

			// Concurrent claim while active fails with ErrDeliveryClaimConflict.
			_, err = ds.ClaimDelivery(ctx, due[0], "cb-worker-2", 5*time.Second)
			require.ErrorIs(t, err, ErrDeliveryClaimConflict)

			// Advance server clock past claim TTL -> zombie claim re-surfaces and worker-2 steals it!
			h.clock.Set(time.UnixMilli(t0 + 6000))
			dueAfterExpire, err := ds.ListDueDeliveries(ctx, part, t0+6000, 10)
			require.NoError(t, err)
			var foundExpired bool
			for _, ref := range dueAfterExpire {
				if ref.DeliveryID == claim1.Ref.DeliveryID {
					foundExpired = true
				}
			}
			assert.True(t, foundExpired, "expired SENDING claim must re-surface in ListDueDeliveries")

			claim2, err := ds.ClaimDelivery(ctx, due[0], "cb-worker-2", 5*time.Second)
			require.NoError(t, err)
			assert.Equal(t, 2, claim2.Item.AttemptCount)

			// Stale claim1 cannot Ack or Retry!
			require.ErrorIs(t, ds.AckDelivery(ctx, claim1), ErrDeliveryClaimConflict)
			require.ErrorIs(t, ds.RetryDelivery(ctx, claim1, t0+10_000, "stale"), ErrDeliveryClaimConflict)

			// RetryDelivery schedules at t0+20_000.
			require.NoError(t, ds.RetryDelivery(ctx, claim2, t0+20_000, "503 unavailable"))
			dueBeforeRetry, err := ds.ListDueDeliveries(ctx, part, t0+10_000, 10)
			require.NoError(t, err)
			for _, ref := range dueBeforeRetry {
				assert.NotEqual(t, claim2.Ref.DeliveryID, ref.DeliveryID)
			}

			h.clock.Set(time.UnixMilli(t0 + 20_000))
			dueAtRetry, err := ds.ListDueDeliveries(ctx, part, t0+20_000, 10)
			require.NoError(t, err)
			var foundRetry bool
			for _, ref := range dueAtRetry {
				if ref.DeliveryID == claim2.Ref.DeliveryID {
					foundRetry = true
				}
			}
			assert.True(t, foundRetry)

			claim3, err := ds.ClaimDelivery(ctx, due[0], "cb-worker-2", 5*time.Second)
			require.NoError(t, err)
			require.NoError(t, ds.AckDelivery(ctx, claim3))

			// AckDelivery trims Payload to empty while retaining DeliveredAtMS and removes from pending_delivery!
			afterAck, err := ds.LookupExecution(ctx, part, claim3.Ref.ExecutionID, "")
			require.NoError(t, err)
			require.Len(t, afterAck.Deliveries, 1)
			assert.Equal(t, DeliveryDelivered, afterAck.Deliveries[0].Status)
			assert.Empty(t, afterAck.Deliveries[0].Payload)
			assert.Greater(t, afterAck.Deliveries[0].DeliveredAtMS, int64(0))

			// DeadLetterDelivery on second delivery marks DEAD and removes from due list.
			claimEmpty, err := ds.ClaimDelivery(ctx, due[1], "cb-worker-2", 5*time.Second)
			require.NoError(t, err)
			require.NoError(t, ds.DeadLetterDelivery(ctx, claimEmpty, "budget exhausted"))

			dueFinal, err := ds.ListDueDeliveries(ctx, part, t0+100_000, 10)
			require.NoError(t, err)
			assert.Empty(t, dueFinal)

			afterDead, err := ds.LookupExecution(ctx, part, claimEmpty.Ref.ExecutionID, "")
			require.NoError(t, err)
			require.Len(t, afterDead.Deliveries, 1)
			assert.Equal(t, DeliveryDead, afterDead.Deliveries[0].Status)
			assert.Equal(t, "budget exhausted", afterDead.Deliveries[0].LastError)
		})
	}
}

func TestM2_24hEvictionProtectionAndHeadOfLineGCSafety(t *testing.T) {
	for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
		t.Run(h.name, func(t *testing.T) {
			ctx := context.Background()
			ds := h.store.(DeliveryStore)
			part := PartitionKey{WorkspaceUUID: "ws", Mode: "siem", RuleID: "r-gc-prot", PartitionKey: "p1", StateEpoch: 1}
			t0 := int64(4_000_000)
			h.clock.Set(time.UnixMilli(t0))

			lease, err := h.store.AcquireLease(ctx, part, "w1", 120*time.Second, t0)
			require.NoError(t, err)

			// 140 protected executions (> AUX_GC_BATCH=128) with active PENDING deliveries + 20 unprotected executions.
			for i := 0; i < 140; i++ {
				_, err := h.store.Commit(ctx, CommitRequest{
					Lease:                lease,
					ExecutionID:          fmt.Sprintf("prot-%03d", i),
					DedupKey:             fmt.Sprintf("dprot-%03d", i),
					ExecutionRetainMS:    1_000,
					EnsureCallbackOutbox: true,
					NowMS:                t0,
				})
				require.NoError(t, err)
			}
			for i := 0; i < 20; i++ {
				_, err := h.store.Commit(ctx, CommitRequest{
					Lease:             lease,
					ExecutionID:       fmt.Sprintf("unprot-%03d", i),
					DedupKey:          fmt.Sprintf("dunprot-%03d", i),
					ExecutionRetainMS: 1_000,
					NowMS:             t0,
				})
				require.NoError(t, err)
			}

			// Advance past 1s retention and trigger two commits (exceeding 128 AUX_GC_BATCH across 2 passes).
			t1 := t0 + 5_000
			h.clock.Set(time.UnixMilli(t1))
			for g := 0; g < 2; g++ {
				_, err := h.store.Commit(ctx, CommitRequest{
					Lease:             lease,
					ExecutionID:       fmt.Sprintf("gc-trigger-%d", g),
					ExecutionRetainMS: 60_000,
					NowMS:             t1,
				})
				require.NoError(t, err)
			}

			// All 140 protected executions & their dedups MUST survive (no 24h eviction of active deliveries)!
			for i := 0; i < 140; i++ {
				rcpt, err := ds.LookupExecution(ctx, part, fmt.Sprintf("prot-%03d", i), "")
				require.NoError(t, err)
				require.NotNil(t, rcpt, "protected execution prot-%03d must survive GC", i)
				require.Len(t, rcpt.Deliveries, 1)

				rcptDedup, err := ds.LookupExecution(ctx, part, "", fmt.Sprintf("dprot-%03d", i))
				require.NoError(t, err)
				require.NotNil(t, rcptDedup, "protected dedup dprot-%03d must survive GC", i)
			}

			// Unprotected executions behind the 140 protected ones MUST be GC'd (proving no HoL ZSET starvation)!
			for i := 0; i < 20; i++ {
				rcpt, err := ds.LookupExecution(ctx, part, fmt.Sprintf("unprot-%03d", i), "")
				require.NoError(t, err)
				assert.Nil(t, rcpt, "expired unprotected unprot-%03d must not be starved behind protected entries", i)
			}
		})
	}
}

func TestM2_ConditionalSnapshotETagCAS_NoGhost_And_4StateHydration(t *testing.T) {
	ctx := context.Background()

	// 1. MemorySnapshotStore ETag CAS + conflict rejection.
	t.Run("memory_etag_cas", func(t *testing.T) {
		ms := NewMemorySnapshotStore()

		etag1, created, err := ms.PutIfNotExists(ctx, "m/test.json", []byte("v1"))
		require.NoError(t, err)
		assert.True(t, created)
		assert.NotEmpty(t, etag1)

		_, created2, err := ms.PutIfNotExists(ctx, "m/test.json", []byte("v1-dup"))
		require.NoError(t, err)
		assert.False(t, created2)

		_, matchedBad, err := ms.PutIfMatch(ctx, "m/test.json", []byte("v2"), "\"wrong\"")
		require.NoError(t, err)
		assert.False(t, matchedBad)

		etag2, matchedOK, err := ms.PutIfMatch(ctx, "m/test.json", []byte("v2"), etag1)
		require.NoError(t, err)
		assert.True(t, matchedOK)
		assert.NotEmpty(t, etag2)

		got, gotETag, err := ms.GetWithVersion(ctx, "m/test.json")
		require.NoError(t, err)
		assert.Equal(t, []byte("v2"), got)
		assert.Equal(t, etag2, gotETag)
	})

	// 2. RequireConditionalStore forbids blind-PUT fallback; corrupt/same-rank manifest overwrites forbidden;
	// No Ghost Snapshot Selection when unpublished gen_* exists; Deliveries restored & pending_delivery rebuilt!
	t.Run("no_ghost_snapshot_corrupt_manifest_and_deliveries_restore", func(t *testing.T) {
		part := PartitionKey{WorkspaceUUID: "ws", Mode: "siem", RuleID: "r-ghost", PartitionKey: "p1", StateEpoch: 1}
		t0 := int64(5_000_000)

		// Blind non-CAS store rejected when WithRequireConditionalStore(true).
		blindStore := &nonConditionalSnapshotStore{inner: NewMemorySnapshotStore()}
		strictBlindMgr := NewSnapshotManager(NewMemoryStore(), blindStore, WithRequireConditionalStore(true))
		_, err := strictBlindMgr.SavePartition(ctx, part, t0)
		require.ErrorIs(t, err, ErrStorageUnavailable)

		for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
			t.Run(h.name, func(t *testing.T) {
				h.clock.Set(time.UnixMilli(t0))
				objStore := NewMemorySnapshotStore()
				mgr := NewSnapshotManager(h.store, objStore, WithSnapshotClock(h.clock), WithRequireConditionalStore(true))

				lease, err := h.store.AcquireLease(ctx, part, "w1", 60*time.Second, t0)
				require.NoError(t, err)

				_, err = h.store.Commit(ctx, CommitRequest{
					Lease:                lease,
					ExecutionID:          "snap-dlv-1",
					Mutations:            []Mutation{{Kind: OpPut, Namespace: "ns", Key: "k", Value: []byte("committed-v1")}},
					EnsureCallbackOutbox: true,
					NextWatermarkMS:      100,
					NextCursor:           "c100",
					AdvanceCheckpoint:    true,
					NowMS:                t0,
				})
				require.NoError(t, err)

				saved1, err := mgr.SavePartition(ctx, part, t0+10)
				require.NoError(t, err)

				// Write an unpublished higher-rank gen_* ghost snapshot directly to objStore (simulating manifest CAS failure!).
				ghostSnap := *saved1
				ghostSnap.WatermarkMS = 999
				ghostSnap.Cursor = "ghost-999"
				ghostSnap.Records = []Record{{Namespace: "ns", Key: "k", Value: []byte("ghost"), Version: 99, TTLMode: TTLNone, UpdatedAtMS: t0 + 20}}
				ghostDigest, err := ghostSnap.ComputeSHA256()
				require.NoError(t, err)
				ghostSnap.SHA256 = ghostDigest
				ghostJSON, err := json.Marshal(&ghostSnap)
				require.NoError(t, err)
				var gzBuf bytes.Buffer
				gzw := gzip.NewWriter(&gzBuf)
				_, err = gzw.Write(ghostJSON)
				require.NoError(t, err)
				require.NoError(t, gzw.Close())
				ghostKey := mgr.generationObjectKey(part, snapshotRank{recoveryGen: 0, fenceToken: 99, watermarkMS: 999, createdAtMS: t0 + 20, seq: 999})
				require.NoError(t, objStore.Put(ctx, ghostKey, gzBuf.Bytes()))

				// Wipe hot store and restore -> MUST restore saved1 (wm=100), NEVER the ghost object!
				h.wipe()
				restored, err := mgr.RestorePartition(ctx, part, t0+30)
				require.NoError(t, err)
				assert.Equal(t, int64(100), restored.WatermarkMS)
				assert.Equal(t, "c100", restored.Cursor)
				rec, err := h.store.Get(ctx, part, "ns", "k", t0+30)
				require.NoError(t, err)
				assert.Equal(t, []byte("committed-v1"), rec.Value)

				// Verify Deliveries and pending_delivery ZSET were rebuilt on restore!
				ds := h.store.(DeliveryStore)
				due, err := ds.ListDueDeliveries(ctx, part, t0+30, 10)
				require.NoError(t, err)
				require.Len(t, due, 1)
				assert.Equal(t, "snap-dlv-1", due[0].ExecutionID)

				// Same-rank manifest overwrite MUST be rejected!
				err = mgr.updateManifestMonotonic(ctx, part, snapshotManifest{
					SchemaVersion:      SnapshotSchemaVersion,
					Partition:          part,
					RecoveryGeneration: saved1.RecoveryGeneration,
					FenceToken:         saved1.FenceToken,
					WatermarkMS:        saved1.WatermarkMS,
					CreatedAtMS:        saved1.CreatedAtMS,
					Seq:                1,
					ObjectKey:          mgr.PartitionPrefix(part) + "/gen_other.json.gz",
					SHA256:             "different",
				})
				require.ErrorIs(t, err, ErrCASConflict)

				// Corrupt manifest MUST NOT be overwritten!
				require.NoError(t, objStore.Put(ctx, mgr.ManifestKey(part), []byte("{corrupt")))
				_, err = mgr.SavePartition(ctx, part, t0+40)
				require.ErrorIs(t, err, ErrCorruptedSnapshot)
			})
		}
	})

	// 3. 4-State Cold Recovery + Consecutive Double Redis Wipe (recovery_epoch 1 -> 2 -> 3) + BLOCKED on missing/corrupt manifest!
	t.Run("4_state_hydration_and_double_wipe_recovery_epoch", func(t *testing.T) {
		part := PartitionKey{WorkspaceUUID: "ws", Mode: "siem", RuleID: "r-hydrate", PartitionKey: "p1", StateEpoch: 1}
		t0 := int64(6_000_000)

		for _, h := range makeHarnesses(t, DefaultQuotaConfig()) {
			t.Run(h.name, func(t *testing.T) {
				h.clock.Set(time.UnixMilli(t0))
				objStore := NewMemorySnapshotStore()
				mgr := NewSnapshotManager(h.store, objStore, WithSnapshotClock(h.clock), WithRequireConditionalStore(true))
				lcStore := h.store.(PartitionLifecycleStore)

				// Initially UNINITIALIZED.
				st0, _, err := lcStore.GetLifecycleState(ctx, part)
				require.NoError(t, err)
				assert.Equal(t, PartitionUninitialized, st0)

				// Brand-new partition hydration -> creates identity.json & recovery_epoch=1, sets READY.
				st1, snap1, err := mgr.HydratePartition(ctx, part, t0)
				require.NoError(t, err)
				assert.Equal(t, PartitionReady, st1)
				assert.Nil(t, snap1)

				lease1, err := h.store.AcquireLease(ctx, part, "w1", 60*time.Second, t0)
				require.NoError(t, err)
				assert.Equal(t, uint64(1), lease1.RecoveryGeneration)

				_, err = h.store.Commit(ctx, CommitRequest{
					Lease:                lease1,
					ExecutionID:          "e1",
					Mutations:            []Mutation{{Kind: OpPut, Namespace: "ns", Key: "k", Value: []byte("v1")}},
					RequireReadySentinel: true,
					NextWatermarkMS:      500,
					AdvanceCheckpoint:    true,
					NowMS:                t0,
				})
				require.NoError(t, err)
				_, err = mgr.SavePartition(ctx, part, t0+10)
				require.NoError(t, err)

				// Wipe 1 -> HydratePartition bumps recovery_epoch 1 -> 2.
				h.wipe()
				st2, snap2, err := mgr.HydratePartition(ctx, part, t0+20)
				require.NoError(t, err)
				assert.Equal(t, PartitionReady, st2)
				require.NotNil(t, snap2)

				lease2, err := h.store.AcquireLease(ctx, part, "w2", 60*time.Second, t0+20)
				require.NoError(t, err)
				assert.Equal(t, uint64(2), lease2.RecoveryGeneration)
				// Pre-wipe lease1 is fenced by recovery_generation 1 != 2.
				_, err = h.store.Commit(ctx, CommitRequest{Lease: lease1, ExecutionID: "z1", NowMS: t0 + 25})
				require.ErrorIs(t, err, ErrFenced)

				// Wipe 2 (CONSECUTIVE double Redis wipe restoring the SAME snapshot!) -> bumps recovery_epoch 2 -> 3!
				h.wipe()
				st3, snap3, err := mgr.HydratePartition(ctx, part, t0+30)
				require.NoError(t, err)
				assert.Equal(t, PartitionReady, st3)
				require.NotNil(t, snap3)

				lease3, err := h.store.AcquireLease(ctx, part, "w3", 60*time.Second, t0+30)
				require.NoError(t, err)
				assert.Equal(t, uint64(3), lease3.RecoveryGeneration)
				// Both lease1 and lease2 are fenced by recovery_generation 3!
				_, err = h.store.Commit(ctx, CommitRequest{Lease: lease2, ExecutionID: "z2", NowMS: t0 + 35})
				require.ErrorIs(t, err, ErrFenced)

				// Wipe 3 + delete latest.manifest.json while identity.json still exists -> fails closed into BLOCKED!
				h.wipe()
				require.NoError(t, objStore.Delete(ctx, mgr.ManifestKey(part)))
				stBlocked, _, err := mgr.HydratePartition(ctx, part, t0+40)
				require.ErrorIs(t, err, ErrKeyNotFound)
				assert.Equal(t, PartitionBlocked, stBlocked)

				curLC, _, err := lcStore.GetLifecycleState(ctx, part)
				require.NoError(t, err)
				assert.Equal(t, PartitionBlocked, curLC)

				leaseBlocked, err := h.store.AcquireLease(ctx, part, "w4", 60*time.Second, t0+40)
				require.NoError(t, err)
				_, err = h.store.Commit(ctx, CommitRequest{
					Lease:                leaseBlocked,
					ExecutionID:          "blocked-write",
					RequireReadySentinel: true,
					NowMS:                t0 + 40,
				})
				require.ErrorIs(t, err, ErrPartitionBlocked)
			})
		}
	})
}
