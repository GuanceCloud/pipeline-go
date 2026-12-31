// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package state

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
)

type cooldownMapKey struct {
	ruleID string
	dimKey string
}

type execReceipt struct {
	CanonicalExecutionID string
	CommittedAtMS        int64
	RetainUntilMS        int64
	WatermarkMS          int64
	Cursor               string
	CommitRevision       uint64
	FilteredOrdinals     map[int]bool
	WrittenKeys          int
	CommittedOutbox      []OutboxItem
	DeliveryIDs          []string
}

type memoryDedupPtr struct {
	RetainUntilMS        int64
	CanonicalExecutionID string
}

type memoryPartition struct {
	key              PartitionKey
	fenceToken       uint64
	recoveryGen      uint64
	commitRevision   uint64
	lifecycleState   PartitionLifecycleState
	leaseOwner       string
	leaseExpiresAtMS int64
	watermarkMS      int64
	cursor           string

	records    map[stateMapKey]*Record
	verSeq     map[stateMapKey]uint64
	executions map[string]execReceipt
	dedups     map[string]memoryDedupPtr
	cooldowns  map[cooldownMapKey]int64
	deliveries map[string]*DeliveryItem

	activeKeys  int
	activeBytes int64
}

func newMemoryPartition(key PartitionKey) *memoryPartition {
	return &memoryPartition{
		key:        key,
		records:    make(map[stateMapKey]*Record),
		verSeq:     make(map[stateMapKey]uint64),
		executions: make(map[string]execReceipt),
		dedups:     make(map[string]memoryDedupPtr),
		cooldowns:  make(map[cooldownMapKey]int64),
		deliveries: make(map[string]*DeliveryItem),
	}
}

func (p *memoryPartition) isEmpty() bool {
	return p.fenceToken == 0 &&
		p.commitRevision == 0 &&
		p.lifecycleState == "" &&
		p.watermarkMS == 0 &&
		p.cursor == "" &&
		p.leaseOwner == "" &&
		len(p.records) == 0 &&
		len(p.executions) == 0 &&
		len(p.dedups) == 0 &&
		len(p.cooldowns) == 0 &&
		len(p.deliveries) == 0
}

func (p *memoryPartition) countLive(nowMS int64) (int, int64) {
	var keys int
	var bytes int64
	for _, rec := range p.records {
		if rec.IsExpired(nowMS) {
			continue
		}
		keys++
		bytes += recordByteSize(rec.Namespace, rec.Key, rec.Value, rec.ValueType)
	}
	return keys, bytes
}

func (p *memoryPartition) hasActiveDelivery(deliveryIDs []string) bool {
	for _, did := range deliveryIDs {
		if d, ok := p.deliveries[did]; ok && d.Status.IsActive() {
			return true
		}
	}
	return false
}

func (p *memoryPartition) purgeExpired(nowMS, cdNowMS, leaseNowMS int64) {
	for k, rec := range p.records {
		if rec.IsExpired(nowMS) {
			if rec.Version > p.verSeq[k] {
				p.verSeq[k] = rec.Version
			}
			delete(p.records, k)
		}
	}
	p.activeKeys, p.activeBytes = p.countLive(nowMS)

	deferUntil := nowMS
	if leaseNowMS > deferUntil {
		deferUntil = leaseNowMS
	}
	deferUntil += 60_000

	protectedExecs := make(map[string]bool)
	for id, rec := range p.executions {
		if nowMS >= rec.RetainUntilMS {
			if p.hasActiveDelivery(rec.DeliveryIDs) {
				protectedExecs[id] = true
				rec.RetainUntilMS = deferUntil
				p.executions[id] = rec
				continue
			}
			for _, did := range rec.DeliveryIDs {
				if d, ok := p.deliveries[did]; ok && d.Status == DeliveryDelivered {
					delete(p.deliveries, did)
				}
			}
			delete(p.executions, id)
		}
	}
	for dk, ptr := range p.dedups {
		if nowMS >= ptr.RetainUntilMS {
			if protectedExecs[ptr.CanonicalExecutionID] {
				ptr.RetainUntilMS = deferUntil
				p.dedups[dk] = ptr
				continue
			}
			if rec, ok := p.executions[ptr.CanonicalExecutionID]; ok && p.hasActiveDelivery(rec.DeliveryIDs) {
				ptr.RetainUntilMS = deferUntil
				p.dedups[dk] = ptr
				continue
			}
			delete(p.dedups, dk)
		}
	}
	for ck, exp := range p.cooldowns {
		if cdNowMS >= exp {
			delete(p.cooldowns, ck)
		}
	}
}

// MemoryStoreOption configures a MemoryStore.
type MemoryStoreOption func(*MemoryStore)

// WithClock attaches an execctx.Clock for deterministic timekeeping.
func WithClock(clock execctx.Clock) MemoryStoreOption {
	return func(s *MemoryStore) {
		s.clock = clock
	}
}

// WithQuota configures per-key and per-partition resource quotas.
func WithQuota(quota QuotaConfig) MemoryStoreOption {
	return func(s *MemoryStore) {
		s.quota = normalizeQuota(quota)
	}
}

// MemoryStore is a thread-safe, in-memory implementation of SnapshotableStore with
// full atomic commit, fencing, CAS rollback, cooldown suppression, TTL, and quota support.
type MemoryStore struct {
	mu         sync.RWMutex
	clock      execctx.Clock
	quota      QuotaConfig
	partitions map[string]*memoryPartition
}

var (
	_ SnapshotableStore       = (*MemoryStore)(nil)
	_ DeliveryStore           = (*MemoryStore)(nil)
	_ PartitionLifecycleStore = (*MemoryStore)(nil)
)

// NewMemoryStore creates a new in-memory SnapshotableStore.
func NewMemoryStore(opts ...MemoryStoreOption) *MemoryStore {
	s := &MemoryStore{
		quota:      DefaultQuotaConfig(),
		partitions: make(map[string]*memoryPartition),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (s *MemoryStore) resolveNowMS(nowMS int64) int64 {
	if nowMS > 0 {
		return nowMS
	}
	if s.clock != nil {
		return s.clock.Now().UnixMilli()
	}
	return time.Now().UnixMilli()
}

func (s *MemoryStore) resolveLeaseNowMS() int64 {
	if s.clock != nil {
		return s.clock.Now().UnixMilli()
	}
	return time.Now().UnixMilli()
}

func (s *MemoryStore) getOrCreatePartitionLocked(key PartitionKey) *memoryPartition {
	tag := key.HashTag()
	p, ok := s.partitions[tag]
	if !ok {
		p = newMemoryPartition(key)
		s.partitions[tag] = p
	}
	return p
}

// Reset wipes all partitions in memory (useful for simulating a volatile state loss / restart).
func (s *MemoryStore) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.partitions = make(map[string]*memoryPartition)
}

// GetLifecycleState returns the partition's current lifecycle state and recovery generation.
func (s *MemoryStore) GetLifecycleState(ctx context.Context, key PartitionKey) (PartitionLifecycleState, uint64, error) {
	if err := ctx.Err(); err != nil {
		return PartitionUninitialized, 0, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.partitions[key.HashTag()]
	if !ok || p.lifecycleState == "" {
		return PartitionUninitialized, 0, nil
	}
	return p.lifecycleState, p.recoveryGen, nil
}

// SetLifecycleState sets the partition's lifecycle state and monotonically raises recoveryGen if > 0.
func (s *MemoryStore) SetLifecycleState(ctx context.Context, key PartitionKey, st PartitionLifecycleState, recoveryGen uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.getOrCreatePartitionLocked(key)
	p.lifecycleState = st
	if recoveryGen > p.recoveryGen {
		p.recoveryGen = recoveryGen
	}
	return nil
}

// AcquireLease acquires an exclusive, monotonically fenced lease on key.
// Lease expiry and fencing always use the store's server/wall clock, decoupled from execCtx.NowMS().
func (s *MemoryStore) AcquireLease(ctx context.Context, key PartitionKey, owner string, ttl time.Duration, _ int64) (*Lease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ttlMS, err := validateLeaseParams(owner, ttl)
	if err != nil {
		return nil, err
	}
	leaseNowMS := s.resolveLeaseNowMS()
	nextExp, ok := checkedAddSafeLuaNonNeg(leaseNowMS, ttlMS)
	if !ok {
		return nil, fmt.Errorf("%w: lease expiration overflow", ErrInvalidArgument)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	p := s.getOrCreatePartitionLocked(key)
	if p.leaseOwner != "" && leaseNowMS < p.leaseExpiresAtMS {
		return nil, ErrFenced
	}
	if p.fenceToken >= maxSafeLuaUint {
		return nil, fmt.Errorf("%w: fence token overflow", ErrInvalidArgument)
	}
	p.fenceToken++
	p.leaseOwner = owner
	p.leaseExpiresAtMS = nextExp

	return &Lease{
		Partition:          key,
		FenceToken:         p.fenceToken,
		RecoveryGeneration: p.recoveryGen,
		Owner:              owner,
		ExpiresAtMS:        p.leaseExpiresAtMS,
		WatermarkMS:        p.watermarkMS,
		Cursor:             p.cursor,
	}, nil
}

// RenewLease extends an active lease if the caller still holds the matching fence token
// and recovery generation. Returns a freshly allocated *Lease instead of mutating in place.
func (s *MemoryStore) RenewLease(ctx context.Context, lease *Lease, ttl time.Duration) (*Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if lease == nil {
		return nil, false, nil
	}
	ttlMS, err := validateLeaseParams(lease.Owner, ttl)
	if err != nil {
		return nil, false, err
	}
	leaseNowMS := s.resolveLeaseNowMS()
	nextExp, ok := checkedAddSafeLuaNonNeg(leaseNowMS, ttlMS)
	if !ok {
		return nil, false, fmt.Errorf("%w: lease renewal overflow", ErrInvalidArgument)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.partitions[lease.Partition.HashTag()]
	if !ok {
		return nil, false, nil
	}
	if p.leaseOwner != lease.Owner ||
		p.fenceToken != lease.FenceToken ||
		p.recoveryGen != lease.RecoveryGeneration ||
		leaseNowMS >= p.leaseExpiresAtMS {
		return nil, false, nil
	}
	if nextExp < p.leaseExpiresAtMS {
		nextExp = p.leaseExpiresAtMS
	}
	p.leaseExpiresAtMS = nextExp

	renewed := &Lease{
		Partition:          lease.Partition,
		FenceToken:         p.fenceToken,
		RecoveryGeneration: p.recoveryGen,
		Owner:              lease.Owner,
		ExpiresAtMS:        p.leaseExpiresAtMS,
		WatermarkMS:        p.watermarkMS,
		Cursor:             p.cursor,
	}
	return renewed, true, nil
}

// ReleaseLease releases an active lease if held by the caller, keeping the fence token monotonic.
func (s *MemoryStore) ReleaseLease(ctx context.Context, lease *Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if lease == nil {
		return ErrFenced
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.partitions[lease.Partition.HashTag()]
	if !ok || p.leaseOwner == "" {
		return nil
	}
	if p.leaseOwner != lease.Owner || p.fenceToken != lease.FenceToken || p.recoveryGen != lease.RecoveryGeneration {
		return ErrFenced
	}
	p.leaseOwner = ""
	p.leaseExpiresAtMS = 0
	return nil
}

// CheckExecution reports whether executionID has already been committed and retained in partition key.
// Always evaluates against the store's current clock (or real wall clock), never stale lastNowMS.
func (s *MemoryStore) CheckExecution(ctx context.Context, key PartitionKey, executionID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if executionID == "" {
		return false, nil
	}
	nowMS := s.resolveNowMS(0)

	s.mu.RLock()
	defer s.mu.RUnlock()

	p, ok := s.partitions[key.HashTag()]
	if !ok {
		return false, nil
	}
	rec, exists := p.executions[executionID]
	if !exists {
		return false, nil
	}
	if nowMS >= rec.RetainUntilMS {
		return false, nil
	}
	return true, nil
}

// Get retrieves a single live state record at nowMS without mutating partition state.
func (s *MemoryStore) Get(ctx context.Context, key PartitionKey, namespace, stateKey string, nowMS int64) (*Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	nowMS = s.resolveNowMS(nowMS)

	s.mu.RLock()
	defer s.mu.RUnlock()

	p, ok := s.partitions[key.HashTag()]
	if !ok {
		return nil, ErrKeyNotFound
	}
	rec, exists := p.records[stateMapKey{ns: namespace, key: stateKey}]
	if !exists || rec.IsExpired(nowMS) {
		return nil, ErrKeyNotFound
	}
	return rec.Clone(), nil
}

// MGet retrieves multiple live state records within namespace at nowMS without mutating state.
func (s *MemoryStore) MGet(ctx context.Context, key PartitionKey, namespace string, stateKeys []string, nowMS int64) (map[string]*Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	nowMS = s.resolveNowMS(nowMS)

	result := make(map[string]*Record, len(stateKeys))
	if len(stateKeys) == 0 {
		return result, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	p, ok := s.partitions[key.HashTag()]
	if !ok {
		return result, nil
	}
	for _, k := range stateKeys {
		rec, exists := p.records[stateMapKey{ns: namespace, key: k}]
		if !exists || rec.IsExpired(nowMS) {
			continue
		}
		result[k] = rec.Clone()
	}
	return result, nil
}

// Commit atomically verifies lease fencing, execution deduplication, per-key CAS versions,
// integer bounds, and partition quotas before applying mutations, cooldowns, outbox receipts,
// and checkpoint advancement. Any validation failure rolls back with zero partial side effects.
func (s *MemoryStore) Commit(ctx context.Context, req CommitRequest) (*CommitResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.Lease == nil {
		return nil, ErrFenced
	}
	leaseNowMS := s.resolveLeaseNowMS()
	nowMS := s.resolveNowMS(req.NowMS)
	if err := validateSafeNonNegInt64("now_ms", nowMS); err != nil {
		return nil, err
	}
	cdNowMS := req.CooldownNowMS
	if cdNowMS <= 0 {
		cdNowMS = nowMS
	}
	if err := validateSafeNonNegInt64("cooldown_now_ms", cdNowMS); err != nil {
		return nil, err
	}
	retainMS := req.ExecutionRetainMS
	if retainMS <= 0 {
		retainMS = DefaultExecutionRetainMS
	}
	retainUntilMS, ok := checkedAddSafeLuaNonNeg(nowMS, retainMS)
	if !ok {
		return nil, fmt.Errorf("%w: execution_retain_ms overflow", ErrInvalidArgument)
	}
	if err := validateSafeSignedInt64("next_watermark_ms", req.NextWatermarkMS); err != nil {
		return nil, err
	}
	if req.HasExpectedWatermark {
		if err := validateSafeSignedInt64("expected_watermark_ms", req.ExpectedWatermarkMS); err != nil {
			return nil, err
		}
	}
	if req.HasExpectedRevision {
		if err := validateSafeUint64("expected_revision", req.ExpectedRevision); err != nil {
			return nil, err
		}
	}
	if err := validateUTF8Identity("execution_id", req.ExecutionID); err != nil {
		return nil, err
	}
	if err := validateUTF8Identity("dedup_key", req.DedupKey); err != nil {
		return nil, err
	}
	if err := validateUTF8Identity("next_cursor", req.NextCursor); err != nil {
		return nil, err
	}

	canonicalExecID := req.ExecutionID
	if canonicalExecID == "" && req.DedupKey != "" {
		canonicalExecID = "dedup:" + req.DedupKey
	}
	if req.EnsureCallbackOutbox && canonicalExecID == "" {
		return nil, fmt.Errorf("%w: EnsureCallbackOutbox requires execution_id or dedup_key", ErrInvalidArgument)
	}

	outboxMaxItemBytes := req.OutboxMaxItemBytes
	if outboxMaxItemBytes <= 0 {
		outboxMaxItemBytes = DefaultMaxOutboxItemBytes
	}

	q := effectiveQuota(s.quota, req.EffectiveQuota)
	if len(canonicalExecID) > q.MaxKeyBytes || len(req.DedupKey) > q.MaxKeyBytes {
		return nil, ErrKeyTooLarge
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.partitions[req.Lease.Partition.HashTag()]
	if !ok {
		return nil, ErrFenced
	}

	// 1. Fence check: lease must match owner, fence token, and recovery generation, and be unexpired
	// against the store's server/wall clock (decoupled from execCtx.NowMS).
	if p.leaseOwner == "" ||
		p.leaseOwner != req.Lease.Owner ||
		p.fenceToken != req.Lease.FenceToken ||
		p.recoveryGen != req.Lease.RecoveryGeneration ||
		leaseNowMS >= p.leaseExpiresAtMS {
		return nil, ErrFenced
	}

	// 1b. READY sentinel enforcement when requested.
	if req.RequireReadySentinel && p.lifecycleState != PartitionReady {
		return nil, ErrPartitionBlocked
	}

	// 2. Execution / Dedup idempotency check (returns persisted CommittedOutbox & canonical ID on retry,
	// honoring active-delivery protection even past RetainUntilMS!).
	if canonicalExecID != "" {
		if rec, exists := p.executions[canonicalExecID]; exists && (nowMS < rec.RetainUntilMS || p.hasActiveDelivery(rec.DeliveryIDs)) {
			liveKeys, liveBytes := p.countLive(nowMS)
			return &CommitResult{
				AlreadyCommitted:     true,
				CanonicalExecutionID: canonicalExecID,
				CommitRevision:       rec.CommitRevision,
				WatermarkMS:          rec.WatermarkMS,
				Cursor:               rec.Cursor,
				FilteredOrdinals:     cloneIntBoolMap(rec.FilteredOrdinals),
				CommittedOutbox:      cloneOutbox(rec.CommittedOutbox),
				CommittedAtMS:        rec.CommittedAtMS,
				WrittenKeys:          rec.WrittenKeys,
				ActiveKeys:           liveKeys,
				ActiveBytes:          liveBytes,
			}, nil
		}
	}
	if req.DedupKey != "" {
		if ptr, exists := p.dedups[req.DedupKey]; exists {
			if rec, okExec := p.executions[ptr.CanonicalExecutionID]; okExec &&
				(nowMS < ptr.RetainUntilMS || nowMS < rec.RetainUntilMS || p.hasActiveDelivery(rec.DeliveryIDs)) {
				liveKeys, liveBytes := p.countLive(nowMS)
				return &CommitResult{
					AlreadyCommitted:     true,
					CanonicalExecutionID: ptr.CanonicalExecutionID,
					CommitRevision:       rec.CommitRevision,
					WatermarkMS:          rec.WatermarkMS,
					Cursor:               rec.Cursor,
					FilteredOrdinals:     cloneIntBoolMap(rec.FilteredOrdinals),
					CommittedOutbox:      cloneOutbox(rec.CommittedOutbox),
					CommittedAtMS:        rec.CommittedAtMS,
					WrittenKeys:          rec.WrittenKeys,
					ActiveKeys:           liveKeys,
					ActiveBytes:          liveBytes,
				}, nil
			}
		}
	}

	// 2b. Commit CAS checks (ExpectedWatermarkMS & ExpectedRevision).
	if req.HasExpectedWatermark && p.watermarkMS != req.ExpectedWatermarkMS {
		return nil, ErrWatermarkConflict
	}
	if req.HasExpectedRevision && p.commitRevision != req.ExpectedRevision {
		return nil, ErrRevisionConflict
	}
	if p.commitRevision >= maxSafeLuaUint {
		return nil, fmt.Errorf("%w: commit revision overflow", ErrInvalidArgument)
	}

	// 3. Dry-run stage: validate ALL mutations, CAS expectations, cooldowns, outbox, and quotas
	// without mutating partition p.
	liveKeys, liveBytes := p.countLive(nowMS)
	staged := make(map[stateMapKey]*Record, len(req.Mutations))
	stagedVer := make(map[stateMapKey]uint64, len(req.Mutations))

	getStaged := func(mk stateMapKey) (*Record, bool) {
		if rec, inStage := staged[mk]; inStage {
			return rec, rec != nil
		}
		if rec, exists := p.records[mk]; exists && !rec.IsExpired(nowMS) {
			return rec, true
		}
		return nil, false
	}

	getVerFloor := func(mk stateMapKey) uint64 {
		if v, ok := stagedVer[mk]; ok {
			return v
		}
		floor := p.verSeq[mk]
		if rec, exists := p.records[mk]; exists && rec.Version > floor {
			floor = rec.Version
		}
		return floor
	}

	for _, m := range req.Mutations {
		if err := validateUTF8Identity("namespace", m.Namespace); err != nil {
			return nil, err
		}
		if err := validateUTF8Identity("key", m.Key); err != nil {
			return nil, err
		}
		if err := validateUTF8Identity("value_type", m.ValueType); err != nil {
			return nil, err
		}
		if len(m.Key) > q.MaxKeyBytes || len(m.Namespace) > q.MaxKeyBytes {
			return nil, ErrKeyTooLarge
		}
		if len(m.ValueType) > MaxValueTypeBytes {
			return nil, ErrValueTooLarge
		}
		if err := validateSafeUint64("expected_version", m.ExpectedVersion); err != nil {
			return nil, err
		}

		mk := stateMapKey{ns: m.Namespace, key: m.Key}
		cur, exists := getStaged(mk)
		var curVer uint64
		if exists {
			curVer = cur.Version
		}
		verFloor := getVerFloor(mk)

		switch m.Kind {
		case OpPut, OpCAS:
			if len(m.Value) > q.MaxValueBytes {
				return nil, ErrValueTooLarge
			}
			if m.Kind == OpCAS && curVer != m.ExpectedVersion {
				return nil, ErrCASConflict
			}
			mode, err := ParseTTLMode(string(m.TTLMode))
			if err != nil {
				return nil, err
			}
			expMS, err := checkedComputeExpiresAtMS(mode, m.TTLMS, m.ExpiresAtMS, nowMS, cur)
			if err != nil {
				return nil, err
			}
			baseVer := curVer
			if verFloor > baseVer {
				baseVer = verFloor
			}
			if baseVer >= maxSafeLuaUint {
				return nil, fmt.Errorf("%w: record version overflow", ErrInvalidArgument)
			}
			nextVer := baseVer + 1

			valCopy := make([]byte, len(m.Value))
			copy(valCopy, m.Value)

			nextRec := &Record{
				Namespace:   m.Namespace,
				Key:         m.Key,
				Value:       valCopy,
				ValueType:   m.ValueType,
				Version:     nextVer,
				TTLMode:     mode,
				ExpiresAtMS: expMS,
				UpdatedAtMS: nowMS,
			}
			newSize := recordByteSize(m.Namespace, m.Key, valCopy, m.ValueType)
			if !exists {
				liveKeys++
				liveBytes += newSize
			} else {
				oldSize := recordByteSize(cur.Namespace, cur.Key, cur.Value, cur.ValueType)
				liveBytes += newSize - oldSize
			}
			staged[mk] = nextRec
			stagedVer[mk] = nextVer

		case OpDelete:
			if (m.HasExpectedVersion || m.ExpectedVersion > 0) && curVer != m.ExpectedVersion {
				return nil, ErrCASConflict
			}
			if exists {
				liveKeys--
				liveBytes -= recordByteSize(cur.Namespace, cur.Key, cur.Value, cur.ValueType)
			}
			if curVer > verFloor {
				verFloor = curVer
			}
			if verFloor > 0 {
				stagedVer[mk] = verFloor
			}
			staged[mk] = nil

		default:
			return nil, fmt.Errorf("%w: unsupported mutation kind %q", ErrInvalidArgument, m.Kind)
		}
	}

	if liveKeys > q.MaxKeysPerPartition || liveBytes > q.MaxBytesPerPartition {
		return nil, ErrQuotaExceeded
	}

	// Dry-run cooldown intents (check overflow, UTF-8, and suppression before any write).
	filtered := make(map[int]bool)
	stagedCooldowns := make(map[cooldownMapKey]int64, len(req.Cooldowns))
	for _, cd := range req.Cooldowns {
		if err := validateUTF8Identity("cooldown rule_id", cd.RuleID); err != nil {
			return nil, err
		}
		if err := validateUTF8Identity("cooldown dim_key", cd.DimKey); err != nil {
			return nil, err
		}
		if len(cd.RuleID) > q.MaxKeyBytes || len(cd.DimKey) > q.MaxKeyBytes {
			return nil, ErrKeyTooLarge
		}
		if cd.KeepaliveSec < 0 {
			return nil, fmt.Errorf("%w: negative cooldown keepalive_sec %d", ErrInvalidArgument, cd.KeepaliveSec)
		}
		if cd.KeepaliveSec == 0 {
			continue
		}
		trigMS := cd.TriggerMS
		if trigMS <= 0 {
			trigMS = cdNowMS
		}
		if err := validateSafeNonNegInt64("cooldown trigger_ms", trigMS); err != nil {
			return nil, err
		}
		keepaliveMS, ok := checkedMulSafeLuaNonNeg(cd.KeepaliveSec, 1000)
		if !ok {
			return nil, fmt.Errorf("%w: cooldown keepalive overflow", ErrInvalidArgument)
		}
		newExp, ok := checkedAddSafeLuaNonNeg(trigMS, keepaliveMS)
		if !ok {
			return nil, fmt.Errorf("%w: cooldown expiry overflow", ErrInvalidArgument)
		}
		ck := cooldownMapKey{ruleID: cd.RuleID, dimKey: cd.DimKey}
		curExp, inStage := stagedCooldowns[ck]
		if !inStage {
			curExp = p.cooldowns[ck]
		}
		if curExp > trigMS {
			filtered[cd.Ordinal] = true
			continue
		}
		stagedCooldowns[ck] = newExp
	}

	// Dry-run outbox items (validate bounds against independent OutboxMaxItemBytes & collect un-suppressed items).
	var committedOutbox []OutboxItem
	for _, item := range req.Outbox {
		if err := validateUTF8Identity("outbox output_id", item.OutputID); err != nil {
			return nil, err
		}
		if err := validateUTF8Identity("outbox kind", item.Kind); err != nil {
			return nil, err
		}
		if len(item.OutputID) > q.MaxKeyBytes {
			return nil, ErrKeyTooLarge
		}
		if len(item.Kind) > MaxValueTypeBytes || len(item.Payload) > outboxMaxItemBytes {
			return nil, ErrValueTooLarge
		}
		if !filtered[item.Ordinal] {
			committedOutbox = append(committedOutbox, item.Clone())
		}
	}

	var stagedDelivery *DeliveryItem
	if len(committedOutbox) > 0 || req.EnsureCallbackOutbox {
		if canonicalExecID == "" {
			return nil, fmt.Errorf("%w: outbox delivery requires execution_id or dedup_key", ErrInvalidArgument)
		}
		coalescedPayload, ordStart, ordEnd, err := buildCoalescedCallbackPayload(committedOutbox)
		if err != nil {
			return nil, err
		}
		if len(coalescedPayload) > outboxMaxItemBytes {
			return nil, ErrValueTooLarge
		}
		dlvID := deterministicCallbackDeliveryID(req.Lease.Partition, canonicalExecID)
		stagedDelivery = &DeliveryItem{
			DeliveryID:    dlvID,
			ExecutionID:   canonicalExecID,
			Kind:          DeliveryKindCallback,
			Status:        DeliveryPending,
			Payload:       coalescedPayload,
			OrdinalStart:  ordStart,
			OrdinalEnd:    ordEnd,
			AttemptCount:  0,
			NextAttemptMS: nowMS,
			CreatedAtMS:   nowMS,
			UpdatedAtMS:   nowMS,
		}
	}

	// 4. Commit phase (infallible): apply state mutations, cooldowns, outbox receipt, delivery, checkpoint.
	p.purgeExpired(nowMS, cdNowMS, leaseNowMS)
	for mk, rec := range staged {
		if rec == nil {
			delete(p.records, mk)
		} else {
			p.records[mk] = rec
		}
	}
	for mk, ver := range stagedVer {
		if ver > p.verSeq[mk] {
			p.verSeq[mk] = ver
		}
	}
	p.activeKeys = liveKeys
	p.activeBytes = liveBytes

	for ck, exp := range stagedCooldowns {
		p.cooldowns[ck] = exp
	}

	var deliveryIDs []string
	if stagedDelivery != nil {
		p.deliveries[stagedDelivery.DeliveryID] = stagedDelivery
		deliveryIDs = []string{stagedDelivery.DeliveryID}
	}

	nextRev := p.commitRevision + 1
	p.commitRevision = nextRev

	// Atomic checkpoint update (P1-07): only advance (watermark, cursor) together when NextWatermarkMS >= cur_wm.
	if req.AdvanceCheckpoint && req.NextWatermarkMS >= p.watermarkMS {
		p.watermarkMS = req.NextWatermarkMS
		p.cursor = req.NextCursor
	}

	receipt := execReceipt{
		CanonicalExecutionID: canonicalExecID,
		CommittedAtMS:        nowMS,
		RetainUntilMS:        retainUntilMS,
		WatermarkMS:          p.watermarkMS,
		Cursor:               p.cursor,
		CommitRevision:       nextRev,
		FilteredOrdinals:     cloneIntBoolMap(filtered),
		WrittenKeys:          len(staged),
		CommittedOutbox:      cloneOutbox(committedOutbox),
		DeliveryIDs:          deliveryIDs,
	}
	if canonicalExecID != "" {
		p.executions[canonicalExecID] = receipt
	}
	if req.DedupKey != "" {
		p.dedups[req.DedupKey] = memoryDedupPtr{
			RetainUntilMS:        retainUntilMS,
			CanonicalExecutionID: canonicalExecID,
		}
	}

	return &CommitResult{
		AlreadyCommitted:     false,
		CanonicalExecutionID: canonicalExecID,
		CommitRevision:       nextRev,
		WatermarkMS:          p.watermarkMS,
		Cursor:               p.cursor,
		FilteredOrdinals:     filtered,
		CommittedOutbox:      cloneOutbox(committedOutbox),
		CommittedAtMS:        nowMS,
		WrittenKeys:          len(staged),
		ActiveKeys:           p.activeKeys,
		ActiveBytes:          p.activeBytes,
	}, nil
}

// ExportPartition exports a consistent, canonically ordered PartitionSnapshot (schema v2)
// of all live records, executions, dedups, cooldowns, key version floors, recovery generation,
// fence token, watermark, and cursor for partition key at nowMS.
func (s *MemoryStore) ExportPartition(ctx context.Context, key PartitionKey, nowMS int64) (*PartitionSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	nowMS = s.resolveNowMS(nowMS)

	s.mu.RLock()
	defer s.mu.RUnlock()

	snap := &PartitionSnapshot{
		SchemaVersion: SnapshotSchemaVersion,
		Partition:     key,
		Records:       []Record{},
		CreatedAtMS:   nowMS,
	}

	if p, ok := s.partitions[key.HashTag()]; ok {
		snap.FenceToken = p.fenceToken
		snap.RecoveryGeneration = p.recoveryGen
		snap.CommitRevision = p.commitRevision
		snap.LifecycleState = p.lifecycleState
		snap.WatermarkMS = p.watermarkMS
		snap.Cursor = p.cursor

		recs := make([]Record, 0, len(p.records))
		for _, rec := range p.records {
			if rec.IsExpired(nowMS) {
				continue
			}
			recs = append(recs, *rec.Clone())
		}
		sort.Slice(recs, func(i, j int) bool {
			if recs[i].Namespace != recs[j].Namespace {
				return recs[i].Namespace < recs[j].Namespace
			}
			return recs[i].Key < recs[j].Key
		})
		snap.Records = recs

		protectedExecs := make(map[string]bool)
		var execs []ExecutionReceipt
		for id, r := range p.executions {
			hasActive := p.hasActiveDelivery(r.DeliveryIDs)
			if nowMS >= r.RetainUntilMS && !hasActive {
				continue
			}
			if hasActive {
				protectedExecs[id] = true
			}
			var delItems []DeliveryItem
			for _, did := range r.DeliveryIDs {
				if d, exists := p.deliveries[did]; exists {
					delItems = append(delItems, d.Clone())
				}
			}
			execs = append(execs, ExecutionReceipt{
				ExecutionID:          id,
				CanonicalExecutionID: id,
				CommittedAtMS:        r.CommittedAtMS,
				RetainUntilMS:        r.RetainUntilMS,
				WatermarkMS:          r.WatermarkMS,
				Cursor:               r.Cursor,
				CommitRevision:       r.CommitRevision,
				FilteredOrdinals:     cloneIntBoolMap(r.FilteredOrdinals),
				WrittenKeys:          r.WrittenKeys,
				CommittedOutbox:      cloneOutbox(r.CommittedOutbox),
				Deliveries:           delItems,
			})
		}
		sort.Slice(execs, func(i, j int) bool { return execs[i].ExecutionID < execs[j].ExecutionID })
		snap.Executions = execs

		var dedups []DedupEntry
		for dk, ptr := range p.dedups {
			if nowMS >= ptr.RetainUntilMS && !protectedExecs[ptr.CanonicalExecutionID] {
				continue
			}
			var entry DedupEntry
			entry.DedupKey = dk
			entry.CanonicalExecutionID = ptr.CanonicalExecutionID
			entry.RetainUntilMS = ptr.RetainUntilMS
			if er, okExec := p.executions[ptr.CanonicalExecutionID]; okExec {
				entry.CommittedAtMS = er.CommittedAtMS
				entry.FilteredOrdinals = cloneIntBoolMap(er.FilteredOrdinals)
				entry.WrittenKeys = er.WrittenKeys
				entry.CommittedOutbox = cloneOutbox(er.CommittedOutbox)
			}
			dedups = append(dedups, entry)
		}
		sort.Slice(dedups, func(i, j int) bool { return dedups[i].DedupKey < dedups[j].DedupKey })
		snap.Dedups = dedups

		var cds []CooldownEntry
		for ck, exp := range p.cooldowns {
			if nowMS >= exp {
				continue
			}
			cds = append(cds, CooldownEntry{
				RuleID:      ck.ruleID,
				DimKey:      ck.dimKey,
				ExpiresAtMS: exp,
			})
		}
		sort.Slice(cds, func(i, j int) bool {
			if cds[i].RuleID != cds[j].RuleID {
				return cds[i].RuleID < cds[j].RuleID
			}
			return cds[i].DimKey < cds[j].DimKey
		})
		snap.Cooldowns = cds

		if len(p.deliveries) > 0 {
			dels := make([]DeliveryItem, 0, len(p.deliveries))
			for _, d := range p.deliveries {
				dels = append(dels, d.Clone())
			}
			sort.Slice(dels, func(i, j int) bool { return dels[i].DeliveryID < dels[j].DeliveryID })
			snap.Deliveries = dels
		}

		verMap := make(map[stateMapKey]uint64, len(p.verSeq)+len(p.records))
		for mk, v := range p.verSeq {
			if v > 0 {
				verMap[mk] = v
			}
		}
		for mk, rec := range p.records {
			if rec.Version > verMap[mk] {
				verMap[mk] = rec.Version
			}
		}
		if len(verMap) > 0 {
			kvs := make([]KeyVersionEntry, 0, len(verMap))
			for mk, v := range verMap {
				kvs = append(kvs, KeyVersionEntry{
					Namespace: mk.ns,
					Key:       mk.key,
					Version:   v,
				})
			}
			sort.Slice(kvs, func(i, j int) bool {
				if kvs[i].Namespace != kvs[j].Namespace {
					return kvs[i].Namespace < kvs[j].Namespace
				}
				return kvs[i].Key < kvs[j].Key
			})
			snap.KeyVersions = kvs
		}
	}

	digest, err := snap.ComputeSHA256()
	if err != nil {
		return nil, err
	}
	snap.SHA256 = digest
	return snap, nil
}

// ImportPartition validates and restores partition metadata, live records, unexpired
// executions/dedups/cooldowns, deliveries, and monotonic key versions from a PartitionSnapshot.
// Refuses to overwrite an active unexpired lease or a newer watermark on a non-empty partition,
// and monotonically bumps RecoveryGeneration so pre-crash leases can never re-validate.
func (s *MemoryStore) ImportPartition(ctx context.Context, snap *PartitionSnapshot, nowMS int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	leaseNowMS := s.resolveLeaseNowMS()
	nowMS = s.resolveNowMS(nowMS)
	if err := validateSafeNonNegInt64("now_ms", nowMS); err != nil {
		return err
	}
	if err := ValidateSnapshot(snap, s.quota, nowMS); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tag := snap.Partition.HashTag()
	if existing, ok := s.partitions[tag]; ok && !existing.isEmpty() {
		if existing.leaseOwner != "" && leaseNowMS < existing.leaseExpiresAtMS {
			return ErrFenced
		}
		if existing.watermarkMS > snap.WatermarkMS {
			return ErrStaleSnapshot
		}
	}

	p := s.getOrCreatePartitionLocked(snap.Partition)
	nextGen := p.recoveryGen
	if snap.RecoveryGeneration > nextGen {
		nextGen = snap.RecoveryGeneration
	}
	if nextGen >= maxSafeLuaUint {
		return fmt.Errorf("%w: recovery generation overflow", ErrInvalidArgument)
	}
	p.recoveryGen = nextGen + 1

	if snap.FenceToken > p.fenceToken {
		p.fenceToken = snap.FenceToken
	}
	if snap.CommitRevision > p.commitRevision {
		p.commitRevision = snap.CommitRevision
	}
	if snap.LifecycleState != "" && p.lifecycleState != PartitionHydrating {
		p.lifecycleState = snap.LifecycleState
	}
	p.leaseOwner = ""
	p.leaseExpiresAtMS = 0
	p.watermarkMS = snap.WatermarkMS
	p.cursor = snap.Cursor

	p.records = make(map[stateMapKey]*Record, len(snap.Records))
	p.verSeq = make(map[stateMapKey]uint64, len(snap.Records)+len(snap.KeyVersions))
	p.executions = make(map[string]execReceipt, len(snap.Executions))
	p.dedups = make(map[string]memoryDedupPtr, len(snap.Dedups))
	p.cooldowns = make(map[cooldownMapKey]int64, len(snap.Cooldowns))
	p.deliveries = make(map[string]*DeliveryItem, len(snap.Deliveries))

	var activeKeys int
	var activeBytes int64
	for i := range snap.Records {
		rec := snap.Records[i].Clone()
		mk := stateMapKey{ns: rec.Namespace, key: rec.Key}
		if rec.Version > p.verSeq[mk] {
			p.verSeq[mk] = rec.Version
		}
		if rec.IsExpired(nowMS) {
			continue
		}
		rec.TTLMode = rec.TTLMode.Normalize()
		p.records[mk] = rec
		activeKeys++
		activeBytes += recordByteSize(rec.Namespace, rec.Key, rec.Value, rec.ValueType)
	}
	for _, kv := range snap.KeyVersions {
		mk := stateMapKey{ns: kv.Namespace, key: kv.Key}
		if kv.Version > p.verSeq[mk] {
			p.verSeq[mk] = kv.Version
		}
	}

	activeExecs := make(map[string]bool)
	execDeliveryIDs := make(map[string][]string)
	for i := range snap.Deliveries {
		d := snap.Deliveries[i].Clone()
		p.deliveries[d.DeliveryID] = &d
		if d.ExecutionID != "" {
			execDeliveryIDs[d.ExecutionID] = append(execDeliveryIDs[d.ExecutionID], d.DeliveryID)
			if d.Status.IsActive() {
				activeExecs[d.ExecutionID] = true
			}
		}
	}

	for _, ex := range snap.Executions {
		if nowMS >= ex.RetainUntilMS && !activeExecs[ex.ExecutionID] {
			continue
		}
		dids := execDeliveryIDs[ex.ExecutionID]
		if len(dids) == 0 && len(ex.Deliveries) > 0 {
			for i := range ex.Deliveries {
				dc := ex.Deliveries[i].Clone()
				p.deliveries[dc.DeliveryID] = &dc
				dids = append(dids, dc.DeliveryID)
			}
		}
		p.executions[ex.ExecutionID] = execReceipt{
			CanonicalExecutionID: ex.ExecutionID,
			CommittedAtMS:        ex.CommittedAtMS,
			RetainUntilMS:        ex.RetainUntilMS,
			WatermarkMS:          ex.WatermarkMS,
			Cursor:               ex.Cursor,
			CommitRevision:       ex.CommitRevision,
			FilteredOrdinals:     cloneIntBoolMap(ex.FilteredOrdinals),
			WrittenKeys:          ex.WrittenKeys,
			CommittedOutbox:      cloneOutbox(ex.CommittedOutbox),
			DeliveryIDs:          dids,
		}
	}
	for _, dd := range snap.Dedups {
		canonID := dd.CanonicalExecutionID
		if canonID == "" {
			canonID = "dedup:" + dd.DedupKey
			if _, exists := p.executions[canonID]; !exists && nowMS < dd.RetainUntilMS {
				p.executions[canonID] = execReceipt{
					CanonicalExecutionID: canonID,
					CommittedAtMS:        dd.CommittedAtMS,
					RetainUntilMS:        dd.RetainUntilMS,
					FilteredOrdinals:     cloneIntBoolMap(dd.FilteredOrdinals),
					WrittenKeys:          dd.WrittenKeys,
					CommittedOutbox:      cloneOutbox(dd.CommittedOutbox),
				}
			}
		}
		if nowMS >= dd.RetainUntilMS && !activeExecs[canonID] {
			continue
		}
		p.dedups[dd.DedupKey] = memoryDedupPtr{
			RetainUntilMS:        dd.RetainUntilMS,
			CanonicalExecutionID: canonID,
		}
	}
	for _, cd := range snap.Cooldowns {
		if nowMS >= cd.ExpiresAtMS {
			continue
		}
		p.cooldowns[cooldownMapKey{ruleID: cd.RuleID, dimKey: cd.DimKey}] = cd.ExpiresAtMS
	}

	p.activeKeys = activeKeys
	p.activeBytes = activeBytes
	return nil
}

// LookupExecution resolves executionID or dedupKey -> canonical execution receipt + live DeliveryItems.
// Returns (nil, nil) if neither has a live committed receipt.
func (s *MemoryStore) LookupExecution(ctx context.Context, key PartitionKey, executionID, dedupKey string) (*ExecutionReceipt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if executionID == "" && dedupKey == "" {
		return nil, nil
	}
	nowMS := s.resolveNowMS(0)

	s.mu.RLock()
	defer s.mu.RUnlock()

	p, ok := s.partitions[key.HashTag()]
	if !ok {
		return nil, nil
	}

	canonID := ""
	var rec execReceipt
	found := false

	if executionID != "" {
		if r, exists := p.executions[executionID]; exists && (nowMS < r.RetainUntilMS || p.hasActiveDelivery(r.DeliveryIDs)) {
			canonID = executionID
			rec = r
			found = true
		}
	}
	if !found && dedupKey != "" {
		if ptr, exists := p.dedups[dedupKey]; exists {
			if r, okExec := p.executions[ptr.CanonicalExecutionID]; okExec && (nowMS < ptr.RetainUntilMS || p.hasActiveDelivery(r.DeliveryIDs)) {
				canonID = ptr.CanonicalExecutionID
				rec = r
				found = true
			}
		}
	}
	if !found {
		return nil, nil
	}

	var deliveries []DeliveryItem
	for _, did := range rec.DeliveryIDs {
		if d, exists := p.deliveries[did]; exists {
			deliveries = append(deliveries, d.Clone())
		}
	}
	return &ExecutionReceipt{
		ExecutionID:          canonID,
		CanonicalExecutionID: canonID,
		CommittedAtMS:        rec.CommittedAtMS,
		RetainUntilMS:        rec.RetainUntilMS,
		WatermarkMS:          rec.WatermarkMS,
		Cursor:               rec.Cursor,
		CommitRevision:       rec.CommitRevision,
		FilteredOrdinals:     cloneIntBoolMap(rec.FilteredOrdinals),
		WrittenKeys:          rec.WrittenKeys,
		CommittedOutbox:      cloneOutbox(rec.CommittedOutbox),
		Deliveries:           deliveries,
	}, nil
}

// ClaimDelivery atomically claims a PENDING, RETRY, or claim-expired SENDING DeliveryItem.
func (s *MemoryStore) ClaimDelivery(ctx context.Context, ref DeliveryRef, owner string, ttl time.Duration) (*DeliveryClaim, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ref.DeliveryID == "" {
		return nil, fmt.Errorf("%w: delivery_id must not be empty", ErrInvalidArgument)
	}
	ttlMS, err := validateLeaseParams(owner, ttl)
	if err != nil {
		return nil, err
	}
	nowMS := s.resolveLeaseNowMS()
	claimExp, ok := checkedAddSafeLuaNonNeg(nowMS, ttlMS)
	if !ok {
		return nil, fmt.Errorf("%w: claim ttl overflow", ErrInvalidArgument)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.partitions[ref.Partition.HashTag()]
	if !ok {
		return nil, ErrDeliveryNotFound
	}
	d, exists := p.deliveries[ref.DeliveryID]
	if !exists {
		return nil, ErrDeliveryNotFound
	}
	if ref.ExecutionID != "" && d.ExecutionID != ref.ExecutionID {
		return nil, ErrDeliveryNotFound
	}
	switch d.Status {
	case DeliveryDelivered, DeliveryDead:
		return nil, ErrDeliveryInvalidState
	case DeliverySending:
		if nowMS < d.ClaimExpiresMS {
			return nil, ErrDeliveryClaimConflict
		}
	case DeliveryPending, DeliveryRetry:
	default:
		return nil, ErrDeliveryInvalidState
	}

	claimToken := randomHexBytes(16)
	d.Status = DeliverySending
	d.Owner = owner
	d.ClaimToken = claimToken
	d.ClaimExpiresMS = claimExp
	d.AttemptCount++
	d.UpdatedAtMS = nowMS

	claimRef := ref
	claimRef.ExecutionID = d.ExecutionID
	if claimRef.Mode == "" {
		claimRef.Mode = ref.Partition.Mode
	}
	if claimRef.Version <= 0 {
		claimRef.Version = 1
	}

	return &DeliveryClaim{
		Ref:         claimRef,
		Item:        d.Clone(),
		ClaimToken:  claimToken,
		Owner:       owner,
		ExpiresAtMS: claimExp,
	}, nil
}

// AckDelivery marks a claimed delivery as DELIVERED and trims its Payload to empty
// while retaining idempotency metadata.
func (s *MemoryStore) AckDelivery(ctx context.Context, claim *DeliveryClaim) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateDeliveryClaim(claim); err != nil {
		return err
	}
	nowMS := s.resolveLeaseNowMS()

	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.partitions[claim.Ref.Partition.HashTag()]
	if !ok {
		return ErrDeliveryNotFound
	}
	d, exists := p.deliveries[claim.Ref.DeliveryID]
	if !exists {
		return ErrDeliveryNotFound
	}
	if d.Status != DeliverySending {
		return ErrDeliveryInvalidState
	}
	if d.Owner != claim.Owner || d.ClaimToken != claim.ClaimToken {
		return ErrDeliveryClaimConflict
	}

	d.Status = DeliveryDelivered
	d.DeliveredAtMS = nowMS
	d.UpdatedAtMS = nowMS
	d.ClaimToken = ""
	d.ClaimExpiresMS = 0
	d.Payload = nil
	return nil
}

// RetryDelivery transitions a claimed delivery to RETRY scheduled at nextAttemptMS.
func (s *MemoryStore) RetryDelivery(ctx context.Context, claim *DeliveryClaim, nextAttemptMS int64, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateDeliveryClaim(claim); err != nil {
		return err
	}
	if err := validateSafeNonNegInt64("next_attempt_ms", nextAttemptMS); err != nil {
		return err
	}
	nowMS := s.resolveLeaseNowMS()

	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.partitions[claim.Ref.Partition.HashTag()]
	if !ok {
		return ErrDeliveryNotFound
	}
	d, exists := p.deliveries[claim.Ref.DeliveryID]
	if !exists {
		return ErrDeliveryNotFound
	}
	if d.Status != DeliverySending {
		return ErrDeliveryInvalidState
	}
	if d.Owner != claim.Owner || d.ClaimToken != claim.ClaimToken {
		return ErrDeliveryClaimConflict
	}

	d.Status = DeliveryRetry
	d.NextAttemptMS = nextAttemptMS
	d.LastError = truncateDeliveryError(reason)
	d.ClaimToken = ""
	d.ClaimExpiresMS = 0
	d.UpdatedAtMS = nowMS
	return nil
}

// DeadLetterDelivery permanently marks a claimed delivery as DEAD.
func (s *MemoryStore) DeadLetterDelivery(ctx context.Context, claim *DeliveryClaim, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateDeliveryClaim(claim); err != nil {
		return err
	}
	nowMS := s.resolveLeaseNowMS()

	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.partitions[claim.Ref.Partition.HashTag()]
	if !ok {
		return ErrDeliveryNotFound
	}
	d, exists := p.deliveries[claim.Ref.DeliveryID]
	if !exists {
		return ErrDeliveryNotFound
	}
	if d.Status != DeliverySending {
		return ErrDeliveryInvalidState
	}
	if d.Owner != claim.Owner || d.ClaimToken != claim.ClaimToken {
		return ErrDeliveryClaimConflict
	}

	d.Status = DeliveryDead
	d.LastError = truncateDeliveryError(reason)
	d.ClaimToken = ""
	d.ClaimExpiresMS = 0
	d.UpdatedAtMS = nowMS
	return nil
}

// ListDueDeliveries returns up to limit due PENDING, RETRY, or expired-SENDING deliveries.
func (s *MemoryStore) ListDueDeliveries(ctx context.Context, key PartitionKey, nowMS int64, limit int) ([]DeliveryRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if nowMS <= 0 {
		nowMS = s.resolveNowMS(0)
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	p, ok := s.partitions[key.HashTag()]
	if !ok || len(p.deliveries) == 0 {
		return nil, nil
	}

	type dueEntry struct {
		score int64
		ref   DeliveryRef
	}
	var due []dueEntry
	for _, d := range p.deliveries {
		var score int64
		switch d.Status {
		case DeliveryPending, DeliveryRetry:
			if d.NextAttemptMS > nowMS {
				continue
			}
			score = d.NextAttemptMS
		case DeliverySending:
			if d.ClaimExpiresMS > nowMS {
				continue
			}
			score = d.ClaimExpiresMS
		default:
			continue
		}
		due = append(due, dueEntry{
			score: score,
			ref: DeliveryRef{
				Partition:   key,
				ExecutionID: d.ExecutionID,
				DeliveryID:  d.DeliveryID,
				Mode:        key.Mode,
				Version:     1,
			},
		})
	}
	sort.Slice(due, func(i, j int) bool {
		if due[i].score != due[j].score {
			return due[i].score < due[j].score
		}
		return due[i].ref.DeliveryID < due[j].ref.DeliveryID
	})
	if len(due) > limit {
		due = due[:limit]
	}
	out := make([]DeliveryRef, len(due))
	for i := range due {
		out[i] = due[i].ref
	}
	return out, nil
}
