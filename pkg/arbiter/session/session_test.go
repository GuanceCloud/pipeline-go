// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package session

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/contract"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type storeBackend struct {
	name      string
	store     state.SnapshotableStore
	mockRedis *state.MockRedisClient
	clock     *execctx.VirtualClock
}

func runWithBothStores(t *testing.T, baseTime time.Time, fn func(t *testing.T, b storeBackend)) {
	t.Helper()
	t.Run("MemoryStore", func(t *testing.T) {
		clock := execctx.NewVirtualClock(baseTime)
		fn(t, storeBackend{
			name:  "MemoryStore",
			store: state.NewMemoryStore(state.WithClock(clock)),
			clock: clock,
		})
	})
	t.Run("RedisStore", func(t *testing.T) {
		clock := execctx.NewVirtualClock(baseTime)
		mockRedis := state.NewMockRedisClient(state.WithMockClock(clock))
		fn(t, storeBackend{
			name:      "RedisStore",
			store:     state.NewRedisStore(mockRedis, state.WithRedisClock(clock)),
			mockRedis: mockRedis,
			clock:     clock,
		})
	})
}

func mustParseAndValidateYAML(t *testing.T, rawYAML string) *contract.Contract {
	t.Helper()
	c, err := contract.ParseYAML([]byte(rawYAML))
	require.NoError(t, err)
	report := contract.ValidateContract(c)
	require.True(t, report.Valid, "contract validation failed: %+v", report.Issues)
	return c
}

func newBaseExecCtx(c *contract.Contract, clock execctx.Clock, partKey, execID, entityID string) *execctx.Context {
	return &execctx.Context{
		WorkspaceUUID: "wksp_test_001",
		RuleID:        c.ID,
		RuleVersion:   c.Version,
		StateEpoch:    c.StateEpoch,
		TenantEpoch:   1,
		PartitionKey:  partKey,
		ExecutionID:   execID,
		Profile:       c.Execution.Profile,
		EntityID:      entityID,
		EventTimeMS:   clock.Now().UnixMilli(),
		Clock:         clock,
	}
}

func renewLeaseIfNeeded(t *testing.T, ctx context.Context, store state.StateStore, lease *state.Lease, ttl time.Duration, clock execctx.Clock) *state.Lease {
	t.Helper()
	nowMS := clock.Now().UnixMilli()
	if nowMS+ttl.Milliseconds()/2 >= lease.ExpiresAtMS {
		renewed, ok, err := store.RenewLease(ctx, lease, ttl)
		require.NoError(t, err)
		require.True(t, ok, "expected lease renewal to succeed")
		return renewed
	}
	return lease
}

// ============================================================================
// 1. State CRUD, Read-Your-Writes, CAS, 50x Concurrent Idempotent Commit, Fencing
// ============================================================================

const crudContractYAML = `
id: rule_state_crud_cas
version: 2
state_epoch: 1
execution:
  profile: detect
  trigger: event
  interval: 1m
state:
  ttl: 24h
  ttl_mode: sliding
  max_keys: 5000
  max_bytes: 1048576
outputs:
  signals:
    risk_escalated:
      cooldown: 10m
      stage: 1
      max_hops: 1
`

func TestSession_StateCRUD_CAS_And_IdempotentCommit(t *testing.T) {
	baseTime := time.Date(2026, 3, 15, 10, 0, 0, 0, time.UTC)
	c := mustParseAndValidateYAML(t, crudContractYAML)

	runWithBothStores(t, baseTime, func(t *testing.T, b storeBackend) {
		ctx := context.Background()
		clock := b.clock
		store := b.store

		part := state.PartitionKey{
			WorkspaceUUID: "wksp_test_001",
			RuleID:        c.ID,
			PartitionKey:  "acct-shard-0",
			StateEpoch:    c.StateEpoch,
		}
		lease, err := store.AcquireLease(ctx, part, "worker-1", 5*time.Minute, clock.Now().UnixMilli())
		require.NoError(t, err)
		require.Equal(t, uint64(1), lease.FenceToken)

		// --- Phase A: StateGet miss -> StatePut -> RYW StateGet -> Commit ---
		ec1 := newBaseExecCtx(c, clock, part.PartitionKey, "exec-crud-1", "acct:alice")
		s1, err := New(ec1, c, store)
		require.NoError(t, err)

		_, err = s1.StateGet(ctx, "acct:alice:risk")
		require.ErrorIs(t, err, state.ErrKeyNotFound)

		v1, err := s1.StatePut(ctx, "acct:alice:risk", map[string]any{"level": "low", "score": 0.15}, nil)
		require.NoError(t, err)
		require.Equal(t, uint64(1), v1)

		// Read-Your-Writes before commit.
		rywRec, err := s1.StateGet(ctx, "acct:alice:risk")
		require.NoError(t, err)
		require.Equal(t, uint64(1), rywRec.Version)
		rywVal, err := DecodeStateValue(rywRec)
		require.NoError(t, err)
		require.Equal(t, map[string]any{"level": "low", "score": 0.15}, rywVal)

		out1, err := s1.Commit(ctx, lease, clock.Now().UnixMilli(), "cur-1", true)
		require.NoError(t, err)
		require.NotNil(t, out1.CommitResult)
		assert.False(t, out1.CommitResult.AlreadyCommitted)
		assert.Equal(t, 1, out1.CommitResult.WrittenKeys)

		// --- Phase B: Next session reads persisted value -> CAS update (expectedVersion) -> Commit ---
		clock.Advance(2 * time.Second)
		ec2 := newBaseExecCtx(c, clock, part.PartitionKey, "exec-crud-2", "acct:alice")
		s2, err := New(ec2, c, store)
		require.NoError(t, err)

		persisted1, err := s2.StateGet(ctx, "acct:alice:risk")
		require.NoError(t, err)
		require.Equal(t, uint64(1), persisted1.Version)
		val1, err := DecodeStateValue(persisted1)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"level": "low", "score": 0.15}, val1)

		expectedV1 := persisted1.Version
		v2, err := s2.StatePut(ctx, "acct:alice:risk", map[string]any{"level": "high", "score": 0.92}, &expectedV1)
		require.NoError(t, err)
		require.Equal(t, uint64(2), v2)

		// Read-Your-Writes after CAS update.
		rywRec2, err := s2.StateGet(ctx, "acct:alice:risk")
		require.NoError(t, err)
		assert.Equal(t, uint64(2), rywRec2.Version)
		rywVal2, err := DecodeStateValue(rywRec2)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"level": "high", "score": 0.92}, rywVal2)

		out2, err := s2.Commit(ctx, lease, clock.Now().UnixMilli(), "cur-2", true)
		require.NoError(t, err)
		assert.False(t, out2.CommitResult.AlreadyCommitted)

		// --- Phase C: Verify persisted v2 on next session + CAS conflict rejection + StateDel ---
		clock.Advance(2 * time.Second)
		ec3 := newBaseExecCtx(c, clock, part.PartitionKey, "exec-crud-3", "acct:alice")
		s3, err := New(ec3, c, store)
		require.NoError(t, err)

		persisted2, err := s3.StateGet(ctx, "acct:alice:risk")
		require.NoError(t, err)
		assert.Equal(t, uint64(2), persisted2.Version)
		val2, err := DecodeStateValue(persisted2)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"level": "high", "score": 0.92}, val2)

		// Stale expectedVersion (1 instead of 2) must fail Commit with state.ErrCASConflict.
		staleVer := uint64(1)
		_, err = s3.StatePut(ctx, "acct:alice:risk", map[string]any{"level": "stale"}, &staleVer)
		require.NoError(t, err)
		_, err = s3.Commit(ctx, lease, clock.Now().UnixMilli(), "cur-3-fail", true)
		require.ErrorIs(t, err, state.ErrCASConflict)

		// Confirm CAS failure left version 2 intact, then test StateDel.
		ec3Del := newBaseExecCtx(c, clock, part.PartitionKey, "exec-crud-3-del", "acct:alice")
		s3Del, err := New(ec3Del, c, store)
		require.NoError(t, err)
		stillV2, err := s3Del.StateGet(ctx, "acct:alice:risk")
		require.NoError(t, err)
		assert.Equal(t, uint64(2), stillV2.Version)

		require.NoError(t, s3Del.StateDel(ctx, "acct:alice:risk"))
		_, err = s3Del.StateGet(ctx, "acct:alice:risk")
		require.ErrorIs(t, err, state.ErrKeyNotFound)
		_, err = s3Del.Commit(ctx, lease, clock.Now().UnixMilli(), "cur-3-del", true)
		require.NoError(t, err)

		ec3Check := newBaseExecCtx(c, clock, part.PartitionKey, "exec-crud-3-check", "acct:alice")
		s3Check, err := New(ec3Check, c, store)
		require.NoError(t, err)
		_, err = s3Check.StateGet(ctx, "acct:alice:risk")
		require.ErrorIs(t, err, state.ErrKeyNotFound)

		// --- Phase D: 50x concurrent duplicate ExecutionID commits ---
		clock.Advance(2 * time.Second)
		const concurrency = 50
		const dupExecID = "exec-concurrent-dup-50"

		var (
			wg              sync.WaitGroup
			startCh         = make(chan struct{})
			freshCount      atomic.Int32
			alreadyCount    atomic.Int32
			emittedSignals  atomic.Int32
			suppressedCount atomic.Int32
			errMu           sync.Mutex
			commitErrs      []error
		)

		for i := 0; i < concurrency; i++ {
			wg.Add(1)
			go func(workerIdx int) {
				defer wg.Done()
				ec := newBaseExecCtx(c, clock, part.PartitionKey, dupExecID, "acct:bob")
				sess, err := New(ec, c, store)
				if err != nil {
					errMu.Lock()
					commitErrs = append(commitErrs, err)
					errMu.Unlock()
					return
				}
				if _, err := sess.StatePut(ctx, "idem:winner", int64(workerIdx), nil); err != nil {
					errMu.Lock()
					commitErrs = append(commitErrs, err)
					errMu.Unlock()
					return
				}
				if _, err := sess.EmitSignal(ctx, "risk_escalated", "high", map[string]any{"worker": workerIdx}); err != nil {
					errMu.Lock()
					commitErrs = append(commitErrs, err)
					errMu.Unlock()
					return
				}

				<-startCh
				out, err := sess.Commit(ctx, lease.Clone(), clock.Now().UnixMilli(), "cur-idem", true)
				if err != nil {
					errMu.Lock()
					commitErrs = append(commitErrs, err)
					errMu.Unlock()
					return
				}
				if out.CommitResult.AlreadyCommitted {
					alreadyCount.Add(1)
				} else {
					freshCount.Add(1)
				}
				emittedSignals.Add(int32(len(out.EmittedSignals)))
				suppressedCount.Add(int32(len(out.SuppressedSignals)))
			}(i)
		}

		close(startCh)
		wg.Wait()

		require.Empty(t, commitErrs, "unexpected errors in concurrent duplicate commits")
		assert.Equal(t, int32(1), freshCount.Load(), "exactly 1 commit must succeed as fresh")
		assert.Equal(t, int32(concurrency-1), alreadyCount.Load(), "remaining 49 commits must report AlreadyCommitted")
		assert.Equal(t, int32(1), emittedSignals.Load(), "zero duplicate signals allowed")
		assert.Equal(t, int32(0), suppressedCount.Load(), "duplicate execution retries must not emit suppressed signals")

		committed, err := store.CheckExecution(ctx, part, dupExecID)
		require.NoError(t, err)
		assert.True(t, committed)

		winnerRec, err := store.Get(ctx, part, ec1.Namespace(), "idem:winner", clock.Now().UnixMilli())
		require.NoError(t, err)
		assert.Equal(t, uint64(1), winnerRec.Version, "key must have been committed exactly once")

		// --- Phase E: Stale lease (FenceToken superseded by another worker) -> state.ErrFenced ---
		clock.Advance(6 * time.Minute) // Expire worker-1's 5m lease.
		lease2, err := store.AcquireLease(ctx, part, "worker-2", 5*time.Minute, clock.Now().UnixMilli())
		require.NoError(t, err)
		require.Greater(t, lease2.FenceToken, lease.FenceToken)

		ecStale := newBaseExecCtx(c, clock, part.PartitionKey, "exec-stale-worker-1", "acct:carol")
		sStale, err := New(ecStale, c, store)
		require.NoError(t, err)
		_, err = sStale.StatePut(ctx, "fenced:should_not_exist", "zombie-write", nil)
		require.NoError(t, err)
		_, err = sStale.EmitSignal(ctx, "risk_escalated", "high", map[string]any{"src": "zombie"})
		require.NoError(t, err)

		_, err = sStale.Commit(ctx, lease, clock.Now().UnixMilli(), "cur-zombie", true)
		require.ErrorIs(t, err, state.ErrFenced)

		// Verify zombie write never touched backing store, while worker-2's active lease commits cleanly.
		_, err = store.Get(ctx, part, ecStale.Namespace(), "fenced:should_not_exist", clock.Now().UnixMilli())
		require.ErrorIs(t, err, state.ErrKeyNotFound)

		ecActive := newBaseExecCtx(c, clock, part.PartitionKey, "exec-active-worker-2", "acct:carol")
		sActive, err := New(ecActive, c, store)
		require.NoError(t, err)
		_, err = sActive.StatePut(ctx, "fenced:active_write", "ok", nil)
		require.NoError(t, err)
		outActive, err := sActive.Commit(ctx, lease2, clock.Now().UnixMilli(), "cur-worker2", true)
		require.NoError(t, err)
		assert.False(t, outActive.CommitResult.AlreadyCommitted)
	})
}

// ============================================================================
// 2. SIEM 24h Incremental Windows, Dedup, Cooldown, and Incomplete DQL Watermark
// ============================================================================

const siem24hContractYAML = `
id: siem_auth_bruteforce_spray_24h
version: 1
state_epoch: 1
execution:
  profile: detect
  trigger: event
  interval: 1m
  allowed_lateness: 5m
state:
  ttl: 48h
  ttl_mode: sliding
  max_keys: 50000
  max_bytes: 67108864
windows:
  failed_logins_24h:
    type: sum
    duration: 24h
    resolution: 5m
    dedup_by: event_id
    group_by: src_ip
  spray_targets_24h:
    type: exact_distinct
    duration: 24h
    resolution: 5m
    max_members: 2048
    group_by: src_ip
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

func TestSession_SIEM24h_IncrementalWindows_Dedup_Cooldown(t *testing.T) {
	baseTime := time.Date(2026, 3, 16, 0, 0, 0, 0, time.UTC)
	c := mustParseAndValidateYAML(t, siem24hContractYAML)

	runWithBothStores(t, baseTime, func(t *testing.T, b storeBackend) {
		ctx := context.Background()
		clock := b.clock
		store := b.store

		part := state.PartitionKey{
			WorkspaceUUID: "wksp_test_001",
			RuleID:        c.ID,
			PartitionKey:  "ip-shard-0",
			StateEpoch:    c.StateEpoch,
		}
		const leaseTTL = 6 * time.Hour
		lease, err := store.AcquireLease(ctx, part, "siem-worker", leaseTTL, clock.Now().UnixMilli())
		require.NoError(t, err)

		const attackerIP = "203.0.113.55"
		execSeq := 0
		nextExec := func(ip, eventID string) *execctx.Context {
			execSeq++
			ec := newBaseExecCtx(c, clock, part.PartitionKey, fmt.Sprintf("siem-exec-%04d", execSeq), ip)
			ec.EventID = eventID
			ec.Input = map[string]any{"src_ip": ip}
			return ec
		}

		// --- 1. Ingest 19 unique failed logins across multiple 5m buckets -> no alert ---
		for i := 1; i <= 19; i++ {
			clock.Advance(10 * time.Minute)
			lease = renewLeaseIfNeeded(t, ctx, store, lease, leaseTTL, clock)

			ec := nextExec(attackerIP, fmt.Sprintf("ev-login-%02d", i))
			sess, err := New(ec, c, store)
			require.NoError(t, err)

			sum, err := sess.WinSum(ctx, "failed_logins_24h", "", 1.0, "")
			require.NoError(t, err)
			require.Equal(t, float64(i), sum)

			if sum >= 20 {
				_, err = sess.EmitSignal(ctx, "brute_force_detected", "high", map[string]any{"src_ip": attackerIP, "count": sum})
				require.NoError(t, err)
			}
			out, err := sess.Commit(ctx, lease, clock.Now().UnixMilli(), fmt.Sprintf("cur-bf-%02d", i), true)
			require.NoError(t, err)
			assert.Empty(t, out.EmittedSignals)
			assert.Empty(t, out.SuppressedSignals)
		}

		// --- 2. Ingest duplicate event_id 50 times -> sum MUST remain strictly 19 ---
		for dup := 1; dup <= 50; dup++ {
			clock.Advance(5 * time.Second)
			lease = renewLeaseIfNeeded(t, ctx, store, lease, leaseTTL, clock)

			ec := nextExec(attackerIP, "ev-login-10") // duplicate event_id!
			sess, err := New(ec, c, store)
			require.NoError(t, err)

			sum, err := sess.WinSum(ctx, "failed_logins_24h", "", 1.0, "")
			require.NoError(t, err)
			require.Equal(t, 19.0, sum, "duplicate event_id attempt #%d must be deduplicated", dup)

			out, err := sess.Commit(ctx, lease, clock.Now().UnixMilli(), fmt.Sprintf("cur-dup-%02d", dup), true)
			require.NoError(t, err)
			assert.Empty(t, out.EmittedSignals)
		}

		// --- 3. Ingest 20th unique failed login -> brute_force_detected emitted! ---
		clock.Advance(5 * time.Minute)
		lease = renewLeaseIfNeeded(t, ctx, store, lease, leaseTTL, clock)
		ec20 := nextExec(attackerIP, "ev-login-20")
		s20, err := New(ec20, c, store)
		require.NoError(t, err)

		sum20, err := s20.WinSum(ctx, "failed_logins_24h", "", 1.0, "")
		require.NoError(t, err)
		require.Equal(t, 20.0, sum20)

		_, err = s20.EmitSignal(ctx, "brute_force_detected", "high", map[string]any{"src_ip": attackerIP, "count": sum20})
		require.NoError(t, err)
		out20, err := s20.Commit(ctx, lease, clock.Now().UnixMilli(), "cur-bf-20", true)
		require.NoError(t, err)
		require.Len(t, out20.EmittedSignals, 1)
		assert.Equal(t, "brute_force_detected", out20.EmittedSignals[0].SignalName)
		assert.Equal(t, "high", out20.EmittedSignals[0].Severity)
		assert.False(t, out20.EmittedSignals[0].Suppressed)
		assert.Empty(t, out20.SuppressedSignals)

		// --- 4. Emit same signal again within 1h cooldown -> atomically suppressed ---
		clock.Advance(30 * time.Minute)
		lease = renewLeaseIfNeeded(t, ctx, store, lease, leaseTTL, clock)
		ec21 := nextExec(attackerIP, "ev-login-21")
		s21, err := New(ec21, c, store)
		require.NoError(t, err)

		sum21, err := s21.WinSum(ctx, "failed_logins_24h", "", 1.0, "")
		require.NoError(t, err)
		require.Equal(t, 21.0, sum21)

		_, err = s21.EmitSignal(ctx, "brute_force_detected", "high", map[string]any{"src_ip": attackerIP, "count": sum21})
		require.NoError(t, err)
		out21, err := s21.Commit(ctx, lease, clock.Now().UnixMilli(), "cur-bf-21", true)
		require.NoError(t, err)
		assert.Empty(t, out21.EmittedSignals, "signal within 1h cooldown must not emit")
		require.Len(t, out21.SuppressedSignals, 1, "signal within 1h cooldown must be atomically suppressed")
		assert.Equal(t, "brute_force_detected", out21.SuppressedSignals[0].SignalName)
		assert.True(t, out21.SuppressedSignals[0].Suppressed)

		// --- 5. Advance virtual clock past 1h cooldown -> emits again! ---
		clock.Advance(31 * time.Minute) // total +61m since emission at ec20
		lease = renewLeaseIfNeeded(t, ctx, store, lease, leaseTTL, clock)
		ec22 := nextExec(attackerIP, "ev-login-22")
		s22, err := New(ec22, c, store)
		require.NoError(t, err)

		sum22, err := s22.WinSum(ctx, "failed_logins_24h", "", 1.0, "")
		require.NoError(t, err)
		require.Equal(t, 22.0, sum22)

		_, err = s22.EmitSignal(ctx, "brute_force_detected", "high", map[string]any{"src_ip": attackerIP, "count": sum22})
		require.NoError(t, err)
		out22, err := s22.Commit(ctx, lease, clock.Now().UnixMilli(), "cur-bf-22", true)
		require.NoError(t, err)
		require.Len(t, out22.EmittedSignals, 1, "signal must emit again once 1h cooldown expires")
		assert.Equal(t, "brute_force_detected", out22.EmittedSignals[0].SignalName)
		assert.Empty(t, out22.SuppressedSignals)

		// --- 6. Exact distinct password spray: 19 accounts -> no spray; 20th -> password_spray_detected! ---
		const sprayIP = "198.51.100.77"
		for i := 1; i <= 19; i++ {
			clock.Advance(1 * time.Minute)
			lease = renewLeaseIfNeeded(t, ctx, store, lease, leaseTTL, clock)

			ec := nextExec(sprayIP, fmt.Sprintf("ev-spray-%02d", i))
			sess, err := New(ec, c, store)
			require.NoError(t, err)

			cnt, err := sess.WinUniq(ctx, "spray_targets_24h", "", fmt.Sprintf("acct-%02d", i))
			require.NoError(t, err)
			require.Equal(t, int64(i), cnt)

			if cnt >= 20 {
				_, err = sess.EmitSignal(ctx, "password_spray_detected", "critical", map[string]any{"src_ip": sprayIP, "distinct_accounts": cnt})
				require.NoError(t, err)
			}
			out, err := sess.Commit(ctx, lease, clock.Now().UnixMilli(), fmt.Sprintf("cur-sp-%02d", i), true)
			require.NoError(t, err)
			assert.Empty(t, out.EmittedSignals)
		}

		// Repeat an already-seen account -> exact distinct stays 19.
		clock.Advance(1 * time.Minute)
		lease = renewLeaseIfNeeded(t, ctx, store, lease, leaseTTL, clock)
		ecSprayDup := nextExec(sprayIP, "ev-spray-dup")
		sSprayDup, err := New(ecSprayDup, c, store)
		require.NoError(t, err)
		cntDup, err := sSprayDup.WinUniq(ctx, "spray_targets_24h", "", "acct-07")
		require.NoError(t, err)
		require.Equal(t, int64(19), cntDup)
		_, err = sSprayDup.Commit(ctx, lease, clock.Now().UnixMilli(), "cur-sp-dup", true)
		require.NoError(t, err)

		// 20th distinct account triggers password_spray_detected!
		clock.Advance(1 * time.Minute)
		lease = renewLeaseIfNeeded(t, ctx, store, lease, leaseTTL, clock)
		ecSpray20 := nextExec(sprayIP, "ev-spray-20")
		sSpray20, err := New(ecSpray20, c, store)
		require.NoError(t, err)
		cnt20, err := sSpray20.WinUniq(ctx, "spray_targets_24h", "", "acct-20")
		require.NoError(t, err)
		require.Equal(t, int64(20), cnt20)

		_, err = sSpray20.EmitSignal(ctx, "password_spray_detected", "critical", map[string]any{"src_ip": sprayIP, "distinct_accounts": cnt20})
		require.NoError(t, err)
		wmBeforePartial := clock.Now().UnixMilli()
		outSpray20, err := sSpray20.Commit(ctx, lease, wmBeforePartial, "cur-sp-20", true)
		require.NoError(t, err)
		require.Len(t, outSpray20.EmittedSignals, 1)
		assert.Equal(t, "password_spray_detected", outSpray20.EmittedSignals[0].SignalName)
		assert.Equal(t, "critical", outSpray20.EmittedSignals[0].Severity)

		// --- 7. MarkDQLIncomplete("partial") refuses Commit and does NOT poison ExecutionID ---
		clock.Advance(5 * time.Minute)
		lease = renewLeaseIfNeeded(t, ctx, store, lease, leaseTTL, clock)
		proposedWM := clock.Now().UnixMilli()
		require.Greater(t, proposedWM, wmBeforePartial)

		ecPartial := nextExec(sprayIP, "ev-dql-partial")
		sPartial, err := New(ecPartial, c, store)
		require.NoError(t, err)
		_, err = sPartial.StatePut(ctx, "dql:partial_note", "observed_partial", nil)
		require.NoError(t, err)
		sPartial.MarkDQLIncomplete("partial")

		// Incomplete DQL must fail closed on Commit without advancing watermark OR recording ExecutionID.
		outPartial, err := sPartial.Commit(ctx, lease, proposedWM, "cur-partial-should-not-advance", true)
		require.ErrorIs(t, err, ErrIncompleteExecution)
		assert.Nil(t, outPartial)

		// Verify partition watermark, cursor, state, and ExecutionID receipt all stayed clean.
		snapAfterPartial, err := store.ExportPartition(ctx, part, clock.Now().UnixMilli())
		require.NoError(t, err)
		assert.Equal(t, wmBeforePartial, snapAfterPartial.WatermarkMS, "MarkDQLIncomplete must prevent watermark advancement")
		assert.Equal(t, "cur-sp-20", snapAfterPartial.Cursor, "MarkDQLIncomplete must prevent cursor advancement")

		_, err = store.Get(ctx, part, ecPartial.Namespace(), "dql:partial_note", clock.Now().UnixMilli())
		require.ErrorIs(t, err, state.ErrKeyNotFound, "incomplete DQL must not persist partial state")

		recorded, err := store.CheckExecution(ctx, part, ecPartial.ExecutionID)
		require.NoError(t, err)
		assert.False(t, recorded, "incomplete DQL must not record a completed ExecutionID receipt")

		// Subsequent complete retry with the SAME ExecutionID succeeds and advances watermark cleanly!
		ecRetry := *ecPartial
		sComplete, err := New(&ecRetry, c, store)
		require.NoError(t, err)
		_, err = sComplete.StatePut(ctx, "dql:complete_note", "observed_complete", nil)
		require.NoError(t, err)
		outComplete, err := sComplete.Commit(ctx, lease, proposedWM, "cur-complete", true)
		require.NoError(t, err)
		assert.False(t, outComplete.CommitResult.AlreadyCommitted, "retry with same ExecutionID after incomplete DQL must execute cleanly")

		snapAfterComplete, err := store.ExportPartition(ctx, part, clock.Now().UnixMilli())
		require.NoError(t, err)
		assert.Equal(t, proposedWM, snapAfterComplete.WatermarkMS)
		assert.Equal(t, "cur-complete", snapAfterComplete.Cursor)

		noteRec, err := store.Get(ctx, part, ecRetry.Namespace(), "dql:complete_note", clock.Now().UnixMilli())
		require.NoError(t, err)
		noteVal, err := DecodeStateValue(noteRec)
		require.NoError(t, err)
		assert.Equal(t, "observed_complete", noteVal)
	})
}

// ============================================================================
// 3. Redis Restart + Object Storage Snapshot Recovery
// ============================================================================

const combinedRecoveryContractYAML = `
id: combined_siem_recovery
version: 3
state_epoch: 2
execution:
  profile: detect
  trigger: event
  interval: 1m
  allowed_lateness: 5m
state:
  ttl: 30d
  ttl_mode: sliding
  max_keys: 10000
  max_bytes: 16777216
windows:
  failed_logins_24h:
    type: sum
    duration: 24h
    resolution: 5m
    dedup_by: event_id
    group_by: src_ip
  spray_targets_24h:
    type: exact_distinct
    duration: 24h
    resolution: 5m
    max_members: 2048
    group_by: src_ip
outputs:
  signals:
    combined_alert:
      cooldown: 1h
      stage: 1
      max_hops: 1
`

func TestSession_RedisRestart_ObjectStorageSnapshotRecovery(t *testing.T) {
	ctx := context.Background()
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	startMonday := time.Date(2026, 3, 2, 10, 0, 0, 0, shanghai)

	c := mustParseAndValidateYAML(t, combinedRecoveryContractYAML)
	clock := execctx.NewVirtualClock(startMonday)

	mockRedis := state.NewMockRedisClient(state.WithMockClock(clock))
	redisStore := state.NewRedisStore(mockRedis, state.WithRedisClock(clock))

	snapStore := state.NewMemorySnapshotStore()
	snapMgr := state.NewSnapshotManager(
		redisStore,
		snapStore,
		state.WithSnapshotClock(clock),
		state.WithSnapshotDebounce(25*time.Millisecond),
	)
	defer func() {
		require.NoError(t, snapMgr.Close(ctx))
	}()

	part := state.PartitionKey{
		WorkspaceUUID: "wksp_prod_recovery",
		RuleID:        c.ID,
		PartitionKey:  "tenant-shard-7",
		StateEpoch:    c.StateEpoch,
	}
	const leaseTTL = 10 * 24 * time.Hour
	lease, err := redisStore.AcquireLease(ctx, part, "worker-pre-restart", leaseTTL, clock.Now().UnixMilli())
	require.NoError(t, err)

	execSeq := 0
	newSession := func(entityID, ip, eventID string) (*DecisionSession, *execctx.Context) {
		execSeq++
		ec := &execctx.Context{
			WorkspaceUUID: part.WorkspaceUUID,
			RuleID:        c.ID,
			RuleVersion:   c.Version,
			StateEpoch:    c.StateEpoch,
			TenantEpoch:   1,
			PartitionKey:  part.PartitionKey,
			ExecutionID:   fmt.Sprintf("rec-exec-%05d", execSeq),
			Profile:       execctx.ProfileDetect,
			EntityID:      entityID,
			EventID:       eventID,
			EventTimeMS:   clock.Now().UnixMilli(),
			Input:         map[string]any{"src_ip": ip, "employee_id": entityID},
			Clock:         clock,
		}
		sess, err := New(ec, c, redisStore, WithSnapshotManager(snapMgr))
		require.NoError(t, err)
		return sess, ec
	}

	// --- 1. Populate persistent KV + sum window (12 events) + exact_distinct window (6 accounts) ---
	var lastEC *execctx.Context
	for i := 1; i <= 12; i++ {
		clock.Advance(2 * time.Minute)
		lease = renewLeaseIfNeeded(t, ctx, redisStore, lease, leaseTTL, clock)

		sess, ec := newSession("10.0.0.99", "10.0.0.99", fmt.Sprintf("ev-fail-%02d", i))
		lastEC = ec
		sum, err := sess.WinSum(ctx, "failed_logins_24h", "10.0.0.99", 1.0, fmt.Sprintf("ev-fail-%02d", i))
		require.NoError(t, err)
		require.Equal(t, float64(i), sum)

		if i <= 6 {
			uniq, err := sess.WinUniq(ctx, "spray_targets_24h", "10.0.0.99", fmt.Sprintf("acct-%02d", i))
			require.NoError(t, err)
			require.Equal(t, int64(i), uniq)
		}
		if i == 12 {
			_, err = sess.StatePut(ctx, "case:incident-42", map[string]any{
				"status":   "investigating",
				"attempts": int64(12),
			}, nil)
			require.NoError(t, err)
			_, err = sess.StatePut(ctx, "case:incident-42:seq", int64(42), nil)
			require.NoError(t, err)
		}

		_, err = sess.Commit(ctx, lease, clock.Now().UnixMilli(), fmt.Sprintf("cur-final-%02d", i), true)
		require.NoError(t, err)
	}

	expectedWM := clock.Now().UnixMilli()
	const expectedCursor = "cur-final-12"

	// --- 2. Persist durable snapshot via SavePartition ---
	savedSnap, err := snapMgr.SavePartition(ctx, part, clock.Now().UnixMilli())
	require.NoError(t, err)
	require.NotNil(t, savedSnap)
	require.NoError(t, savedSnap.VerifySHA256())
	assert.Equal(t, expectedWM, savedSnap.WatermarkMS)
	assert.Equal(t, expectedCursor, savedSnap.Cursor)
	assert.NotEmpty(t, savedSnap.Records)

	listed, err := snapStore.List(ctx, "")
	require.NoError(t, err)
	require.NotEmpty(t, listed, "snapshot objects must exist in object store")
	hasSnapshotGzip := false
	for _, key := range listed {
		if len(key) > len(".json.gz") && key[len(key)-len(".json.gz"):] == ".json.gz" {
			hasSnapshotGzip = true
			break
		}
	}
	assert.True(t, hasSnapshotGzip, "snapshot gzip object must exist: %v", listed)

	// --- 3. Simulate full Redis restart / volatile memory wipe via FlushAll() ---
	mockRedis.FlushAll()

	// Verify Redis store is completely empty after wipe.
	_, err = redisStore.Get(ctx, part, lastEC.Namespace(), "case:incident-42", clock.Now().UnixMilli())
	require.ErrorIs(t, err, state.ErrKeyNotFound)

	emptySess, _ := newSession("emp_alice", "10.0.0.99", "empty-check")
	emptySum, err := emptySess.WinSum(ctx, "failed_logins_24h", "10.0.0.99", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 0.0, emptySum)
	emptyUniq, err := emptySess.WinUniq(ctx, "spray_targets_24h", "10.0.0.99", "")
	require.NoError(t, err)
	assert.Equal(t, int64(0), emptyUniq)

	emptyExport, err := redisStore.ExportPartition(ctx, part, clock.Now().UnixMilli())
	require.NoError(t, err)
	assert.Equal(t, int64(0), emptyExport.WatermarkMS)
	assert.Empty(t, emptyExport.Records)

	// --- 4. Restore partition from object storage snapshot ---
	restoredSnap, err := snapMgr.RestorePartition(ctx, part, clock.Now().UnixMilli())
	require.NoError(t, err)
	assert.Equal(t, savedSnap.SHA256, restoredSnap.SHA256)
	assert.Equal(t, expectedWM, restoredSnap.WatermarkMS)
	assert.Equal(t, expectedCursor, restoredSnap.Cursor)

	// --- 5. Acquire fresh lease and verify 100% survival of KV, windows, and watermark ---
	recoveredLease, err := redisStore.AcquireLease(ctx, part, "worker-post-recovery", leaseTTL, clock.Now().UnixMilli())
	require.NoError(t, err)
	assert.Equal(t, expectedWM, recoveredLease.WatermarkMS, "partition watermark must survive Redis restart")
	assert.Equal(t, expectedCursor, recoveredLease.Cursor, "partition cursor must survive Redis restart")
	assert.Greater(t, recoveredLease.FenceToken, savedSnap.FenceToken, "monotonic fence token must continue above snapshot fence token")

	clock.Advance(1 * time.Minute)
	postSess, _ := newSession("emp_alice", "10.0.0.99", "post-recovery-verify")

	// Persistent KV intact.
	kvRec, err := postSess.StateGet(ctx, "case:incident-42")
	require.NoError(t, err)
	kvVal, err := DecodeStateValue(kvRec)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"status": "investigating", "attempts": int64(12)}, kvVal)

	seqRec, err := postSess.StateGet(ctx, "case:incident-42:seq")
	require.NoError(t, err)
	seqVal, err := DecodeStateValue(seqRec)
	require.NoError(t, err)
	assert.Equal(t, int64(42), seqVal)

	// Sum window count AND dedup history intact.
	recSum, err := postSess.WinSum(ctx, "failed_logins_24h", "10.0.0.99", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 12.0, recSum)
	recSumDup, err := postSess.WinSum(ctx, "failed_logins_24h", "10.0.0.99", 1.0, "ev-fail-05")
	require.NoError(t, err)
	assert.Equal(t, 12.0, recSumDup, "window dedup set must survive snapshot restore")
	recSumNext, err := postSess.WinSum(ctx, "failed_logins_24h", "10.0.0.99", 1.0, "ev-fail-13")
	require.NoError(t, err)
	assert.Equal(t, 13.0, recSumNext)

	// Exact distinct window intact.
	recUniq, err := postSess.WinUniq(ctx, "spray_targets_24h", "10.0.0.99", "")
	require.NoError(t, err)
	assert.Equal(t, int64(6), recUniq)
	recUniqDup, err := postSess.WinUniq(ctx, "spray_targets_24h", "10.0.0.99", "acct-03")
	require.NoError(t, err)
	assert.Equal(t, int64(6), recUniqDup)
	recUniqNext, err := postSess.WinUniq(ctx, "spray_targets_24h", "10.0.0.99", "acct-07")
	require.NoError(t, err)
	assert.Equal(t, int64(7), recUniqNext)

	_, err = postSess.Commit(ctx, recoveredLease, clock.Now().UnixMilli(), "cur-post-recovery", true)
	require.NoError(t, err)
}

// ============================================================================
// 4. ProfileJudge Read-Only & ProfileReplay / ProfileShadow Zero Production Side Effects
// ============================================================================

func TestSession_JudgeReadOnly_And_ReplayShadowZeroProductionSideEffects(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	startMonday := time.Date(2026, 3, 2, 10, 0, 0, 0, shanghai)

	c := mustParseAndValidateYAML(t, combinedRecoveryContractYAML)

	runWithBothStores(t, startMonday, func(t *testing.T, b storeBackend) {
		ctx := context.Background()
		clock := b.clock
		store := b.store

		part := state.PartitionKey{
			WorkspaceUUID: "wksp_prod_isolation",
			RuleID:        c.ID,
			PartitionKey:  "iso-shard-0",
			StateEpoch:    c.StateEpoch,
		}
		const leaseTTL = 10 * 24 * time.Hour
		lease, err := store.AcquireLease(ctx, part, "prod-worker", leaseTTL, clock.Now().UnixMilli())
		require.NoError(t, err)

		// --- Seed production state via ProfileDetect ---
		ecSeed := &execctx.Context{
			WorkspaceUUID: part.WorkspaceUUID,
			RuleID:        c.ID,
			RuleVersion:   c.Version,
			StateEpoch:    c.StateEpoch,
			PartitionKey:  part.PartitionKey,
			ExecutionID:   "seed-exec-1",
			Profile:       execctx.ProfileDetect,
			EntityID:      "emp_bob",
			EventID:       "seed-ev-1",
			EventTimeMS:   clock.Now().UnixMilli(),
			Input:         map[string]any{"src_ip": "10.1.1.1", "employee_id": "emp_bob"},
			Clock:         clock,
		}
		seedSess, err := New(ecSeed, c, store)
		require.NoError(t, err)
		_, err = seedSess.StatePut(ctx, "prod:key", "prod-v1", nil)
		require.NoError(t, err)
		for k := 1; k <= 5; k++ {
			_, err = seedSess.WinSum(ctx, "failed_logins_24h", "10.1.1.1", 1.0, fmt.Sprintf("seed-win-%d", k))
			require.NoError(t, err)
		}
		_, err = seedSess.Commit(ctx, lease, clock.Now().UnixMilli(), "prod-cur-1", true)
		require.NoError(t, err)

		prodWM := clock.Now().UnixMilli()
		const prodCursor = "prod-cur-1"
		prodNamespace := fmt.Sprintf("rule:%s", c.ID)

		// --- Part 1: ProfileJudge enforces strict Read-Only ---
		clock.Advance(1 * time.Minute)
		judgeEC := &execctx.Context{
			WorkspaceUUID: part.WorkspaceUUID,
			RuleID:        c.ID,
			RuleVersion:   c.Version,
			StateEpoch:    c.StateEpoch,
			PartitionKey:  part.PartitionKey,
			ExecutionID:   "judge-exec-1",
			Profile:       execctx.ProfileJudge,
			EntityID:      "emp_bob",
			EventID:       "judge-ev-1",
			EventTimeMS:   clock.Now().UnixMilli(),
			Input:         map[string]any{"src_ip": "10.1.1.1", "employee_id": "emp_bob"},
			Clock:         clock,
		}
		judgeSess, err := New(judgeEC, c, store)
		require.NoError(t, err)

		// Reads succeed in ProfileJudge.
		jRec, err := judgeSess.StateGet(ctx, "prod:key")
		require.NoError(t, err)
		jVal, err := DecodeStateValue(jRec)
		require.NoError(t, err)
		assert.Equal(t, "prod-v1", jVal)

		jWin, err := judgeSess.WinSum(ctx, "failed_logins_24h", "10.1.1.1", 0, "")
		require.NoError(t, err)
		assert.Equal(t, 5.0, jWin)

		// All write/side-effect operations MUST fail with state.ErrReadOnly.
		_, err = judgeSess.StatePut(ctx, "prod:key", "tampered", nil)
		require.ErrorIs(t, err, state.ErrReadOnly)

		err = judgeSess.StateDel(ctx, "prod:key")
		require.ErrorIs(t, err, state.ErrReadOnly)

		_, err = judgeSess.WinSum(ctx, "failed_logins_24h", "10.1.1.1", 1.0, "judge-mut")
		require.ErrorIs(t, err, state.ErrReadOnly)

		_, err = judgeSess.WinUniq(ctx, "spray_targets_24h", "10.1.1.1", "acct-judge")
		require.ErrorIs(t, err, state.ErrReadOnly)

		_, err = judgeSess.EmitSignal(ctx, "combined_alert", "high", map[string]any{"src": "judge"})
		require.ErrorIs(t, err, state.ErrReadOnly)

		judgeOutcome, err := judgeSess.Commit(ctx, nil, clock.Now().UnixMilli(), "judge-cur", true)
		require.NoError(t, err)
		assert.Nil(t, judgeOutcome.CommitResult)
		assert.Empty(t, judgeOutcome.EmittedSignals)

		// --- Part 2: ProfileReplay & ProfileShadow isolated CoW sandbox with zero production side effects ---
		for _, prof := range []execctx.ExecutionProfile{execctx.ProfileReplay, execctx.ProfileShadow} {
			t.Run(string(prof), func(t *testing.T) {
				execID := fmt.Sprintf("iso-exec-%s", prof)
				isoEC := &execctx.Context{
					WorkspaceUUID: part.WorkspaceUUID,
					RuleID:        c.ID,
					RuleVersion:   c.Version,
					StateEpoch:    c.StateEpoch,
					PartitionKey:  part.PartitionKey,
					ExecutionID:   execID,
					Profile:       prof,
					EntityID:      "emp_bob",
					EventID:       "iso-ev-1",
					EventTimeMS:   clock.Now().UnixMilli(),
					Input:         map[string]any{"src_ip": "10.1.1.1", "employee_id": "emp_bob"},
					Clock:         clock,
				}
				isoSess, err := New(isoEC, c, store)
				require.NoError(t, err)

				// Reads production value first.
				recBefore, err := isoSess.StateGet(ctx, "prod:key")
				require.NoError(t, err)
				valBefore, err := DecodeStateValue(recBefore)
				require.NoError(t, err)
				assert.Equal(t, "prod-v1", valBefore)

				// Mutates existing key + inserts new key inside CoW sandbox.
				verOver, err := isoSess.StatePut(ctx, "prod:key", "sandbox-"+string(prof), nil)
				require.NoError(t, err)
				assert.Equal(t, uint64(2), verOver)

				verNew, err := isoSess.StatePut(ctx, "sandbox:only_key", "ephemeral", nil)
				require.NoError(t, err)
				assert.Equal(t, uint64(1), verNew)

				// Read-Your-Writes visible inside the isolated sandbox!
				rywOver, err := isoSess.StateGet(ctx, "prod:key")
				require.NoError(t, err)
				rywOverVal, err := DecodeStateValue(rywOver)
				require.NoError(t, err)
				assert.Equal(t, "sandbox-"+string(prof), rywOverVal)

				rywNew, err := isoSess.StateGet(ctx, "sandbox:only_key")
				require.NoError(t, err)
				rywNewVal, err := DecodeStateValue(rywNew)
				require.NoError(t, err)
				assert.Equal(t, "ephemeral", rywNewVal)

				// Window write inside sandbox visible via RYW.
				winInSandbox, err := isoSess.WinSum(ctx, "failed_logins_24h", "10.1.1.1", 4.0, "iso-win-ev")
				require.NoError(t, err)
				assert.Equal(t, 9.0, winInSandbox)
				winInSandboxRead, err := isoSess.WinSum(ctx, "failed_logins_24h", "10.1.1.1", 0, "")
				require.NoError(t, err)
				assert.Equal(t, 9.0, winInSandboxRead)

				// EmitSignal succeeds and is recorded (not emitted to production).
				sigRec, err := isoSess.EmitSignal(ctx, "combined_alert", "high", map[string]any{
					"profile": string(prof),
					"entity":  "emp_bob",
				})
				require.NoError(t, err)
				require.NotNil(t, sigRec)

				var evalsBeforeCommit int64
				if b.mockRedis != nil {
					evalsBeforeCommit = b.mockRedis.EvalCount()
				}

				// Commit even with a valid lease & advanceCheckpoint=true MUST write ZERO keys to backing StateStore!
				outcome, err := isoSess.Commit(ctx, lease, prodWM+60_000, "sandbox-cursor-"+string(prof), true)
				require.NoError(t, err)
				assert.Nil(t, outcome.CommitResult, "isolated commit must not call backing StateStore.Commit")
				assert.Empty(t, outcome.EmittedSignals, "isolated commit must emit zero production signals")
				assert.Empty(t, outcome.SuppressedSignals)

				if b.mockRedis != nil {
					assert.Equal(t, evalsBeforeCommit, b.mockRedis.EvalCount(), "isolated commit must issue zero Redis Eval calls")
				}

				// RecordedSideEffects captures the intercepted signal cleanly.
				require.Len(t, outcome.RecordedSideEffects, 1)
				assert.Equal(t, "signal_emit", outcome.RecordedSideEffects[0].FuncName)
				assert.Equal(t, "combined_alert", outcome.RecordedSideEffects[0].Target)
				assert.Equal(t, string(execctx.SideEffectRecord), outcome.RecordedSideEffects[0].Action)
				assert.Equal(t, string(prof), outcome.RecordedSideEffects[0].Payload["profile"])

				// IsolatedMutations reports all buffered sandbox mutations (KV + window).
				require.NotEmpty(t, outcome.IsolatedMutations)
				mutKeys := make(map[string]bool, len(outcome.IsolatedMutations))
				for _, m := range outcome.IsolatedMutations {
					mutKeys[m.Namespace+"|"+m.Key] = true
				}
				assert.True(t, mutKeys[prodNamespace+"|prod:key"])
				assert.True(t, mutKeys[prodNamespace+"|sandbox:only_key"])
				assert.True(t, mutKeys[nsWindowPrefix+"failed_logins_24h|10.1.1.1"])

				// Verify ZERO production mutations occurred in backing StateStore!
				prodRec, err := store.Get(ctx, part, prodNamespace, "prod:key", clock.Now().UnixMilli())
				require.NoError(t, err)
				assert.Equal(t, uint64(1), prodRec.Version, "production KV version must remain untouched")
				prodVal, err := DecodeStateValue(prodRec)
				require.NoError(t, err)
				assert.Equal(t, "prod-v1", prodVal, "production KV value must remain untouched")

				_, err = store.Get(ctx, part, prodNamespace, "sandbox:only_key", clock.Now().UnixMilli())
				require.ErrorIs(t, err, state.ErrKeyNotFound, "sandbox-only key must not exist in production store")

				execRecorded, err := store.CheckExecution(ctx, part, execID)
				require.NoError(t, err)
				assert.False(t, execRecorded, "isolated execution must not record production execution receipt")

				// Verify production window and watermark are 100% untouched.
				verifyEC := &execctx.Context{
					WorkspaceUUID: part.WorkspaceUUID,
					RuleID:        c.ID,
					RuleVersion:   c.Version,
					StateEpoch:    c.StateEpoch,
					PartitionKey:  part.PartitionKey,
					ExecutionID:   "verify-prod-after-" + string(prof),
					Profile:       execctx.ProfileJudge,
					EntityID:      "emp_bob",
					EventTimeMS:   clock.Now().UnixMilli(),
					Input:         map[string]any{"src_ip": "10.1.1.1", "employee_id": "emp_bob"},
					Clock:         clock,
				}
				verifySess, err := New(verifyEC, c, store)
				require.NoError(t, err)

				prodWin, err := verifySess.WinSum(ctx, "failed_logins_24h", "10.1.1.1", 0, "")
				require.NoError(t, err)
				assert.Equal(t, 5.0, prodWin, "production window must remain untouched at 5.0")

				prodSnap, err := store.ExportPartition(ctx, part, clock.Now().UnixMilli())
				require.NoError(t, err)
				assert.Equal(t, prodWM, prodSnap.WatermarkMS, "production watermark must remain untouched")
				assert.Equal(t, prodCursor, prodSnap.Cursor, "production cursor must remain untouched")
			})
		}
	})
}
