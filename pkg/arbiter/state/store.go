// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package state provides Arbiter's pluggable hot-state storage abstraction,
// atomic fencing/CAS/cooldown commit semantics, bounded window accumulators,
// and asynchronous object-storage snapshotting without MySQL or SQLite coupling.
package state

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
)

// Sentinel errors returned by StateStore, StateTxn, window engines, and SnapshotManager.
var (
	ErrKeyNotFound        = errors.New("arbiter state: key not found")
	ErrFenced             = errors.New("arbiter state: lease fenced or expired")
	ErrCASConflict        = errors.New("arbiter state: compare-and-swap version conflict")
	ErrAlreadyCommitted   = errors.New("arbiter state: execution already committed")
	ErrQuotaExceeded      = errors.New("arbiter state: partition quota exceeded")
	ErrValueTooLarge      = errors.New("arbiter state: value exceeds maximum allowed size")
	ErrKeyTooLarge        = errors.New("arbiter state: key exceeds maximum allowed size")
	ErrStorageUnavailable = errors.New("arbiter state: storage backend unavailable")
	ErrReadOnly           = errors.New("arbiter state: transaction is read-only")
	ErrCorruptedSnapshot  = errors.New("arbiter state: corrupted snapshot or checksum mismatch")
	ErrStaleSnapshot      = errors.New("arbiter state: snapshot is older than current partition state")
	ErrInvalidArgument    = errors.New("arbiter state: invalid argument")
	ErrPartitionBlocked   = errors.New("arbiter state: partition lifecycle state is not READY")
	ErrWatermarkConflict  = errors.New("arbiter state: expected watermark mismatch")
	ErrRevisionConflict   = errors.New("arbiter state: expected commit revision mismatch")
)

const (
	// DefaultExecutionRetainMS is the default retention window (24 hours) for committed execution IDs.
	DefaultExecutionRetainMS int64 = 24 * 60 * 60 * 1000

	// maxSafeLuaInt is the largest exact integer representable in Lua 5.1 IEEE-754 double (2^53 - 1).
	maxSafeLuaInt  int64  = (1 << 53) - 1
	maxSafeLuaUint uint64 = (1 << 53) - 1

	// MaxValueTypeBytes caps the byte length of Record.ValueType and OutboxItem.Kind.
	MaxValueTypeBytes = 256
)

// TTLMode defines how expiration timestamps evolve when a key is overwritten.
type TTLMode string

const (
	// TTLNone disables expiration for the record.
	TTLNone TTLMode = "none"
	// TTLFixed preserves the original expiration timestamp across overwrites until expired.
	TTLFixed TTLMode = "fixed"
	// TTLSliding refreshes the expiration timestamp on every write.
	TTLSliding TTLMode = "sliding"
)

// ParseTTLMode strictly parses a TTLMode string (case-insensitive), rejecting unknown values.
func ParseTTLMode(raw string) (TTLMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "none":
		return TTLNone, nil
	case "fixed":
		return TTLFixed, nil
	case "sliding":
		return TTLSliding, nil
	default:
		return "", fmt.Errorf("%w: unsupported ttl_mode %q", ErrInvalidArgument, raw)
	}
}

// Valid reports whether m is empty or one of the canonical TTL modes (case-insensitive).
func (m TTLMode) Valid() bool {
	_, err := ParseTTLMode(string(m))
	return err == nil
}

// Normalize returns a canonical TTLMode, defaulting empty/unknown values to TTLNone.
func (m TTLMode) Normalize() TTLMode {
	parsed, err := ParseTTLMode(string(m))
	if err != nil {
		return TTLNone
	}
	return parsed
}

// QuotaConfig defines strict resource bounds per key/value and per state partition.
type QuotaConfig struct {
	MaxKeyBytes          int   `json:"max_key_bytes"`
	MaxValueBytes        int   `json:"max_value_bytes"`
	MaxKeysPerPartition  int   `json:"max_keys_per_partition"`
	MaxBytesPerPartition int64 `json:"max_bytes_per_partition"`
}

// DefaultQuotaConfig returns conservative default production quota limits
// sized to keep single-partition Redis Lua snapshot exports responsive.
func DefaultQuotaConfig() QuotaConfig {
	return QuotaConfig{
		MaxKeyBytes:          512,
		MaxValueBytes:        65536,
		MaxKeysPerPartition:  10000,
		MaxBytesPerPartition: 16 * 1024 * 1024,
	}
}

func normalizeQuota(q QuotaConfig) QuotaConfig {
	def := DefaultQuotaConfig()
	if q.MaxKeyBytes <= 0 {
		q.MaxKeyBytes = def.MaxKeyBytes
	}
	if q.MaxValueBytes <= 0 {
		q.MaxValueBytes = def.MaxValueBytes
	}
	if q.MaxKeysPerPartition <= 0 {
		q.MaxKeysPerPartition = def.MaxKeysPerPartition
	}
	if q.MaxBytesPerPartition <= 0 {
		q.MaxBytesPerPartition = def.MaxBytesPerPartition
	}
	return q
}

// effectiveQuota returns the element-wise minimum of storeQuota and an optional request quota.
func effectiveQuota(storeQuota QuotaConfig, reqQuota *QuotaConfig) QuotaConfig {
	q := normalizeQuota(storeQuota)
	if reqQuota == nil {
		return q
	}
	if reqQuota.MaxKeyBytes > 0 && reqQuota.MaxKeyBytes < q.MaxKeyBytes {
		q.MaxKeyBytes = reqQuota.MaxKeyBytes
	}
	if reqQuota.MaxValueBytes > 0 && reqQuota.MaxValueBytes < q.MaxValueBytes {
		q.MaxValueBytes = reqQuota.MaxValueBytes
	}
	if reqQuota.MaxKeysPerPartition > 0 && reqQuota.MaxKeysPerPartition < q.MaxKeysPerPartition {
		q.MaxKeysPerPartition = reqQuota.MaxKeysPerPartition
	}
	if reqQuota.MaxBytesPerPartition > 0 && reqQuota.MaxBytesPerPartition < q.MaxBytesPerPartition {
		q.MaxBytesPerPartition = reqQuota.MaxBytesPerPartition
	}
	return q
}

func recordByteSize(namespace, key string, value []byte, valueType ...string) int64 {
	n := int64(len(namespace)) + int64(len(key)) + int64(len(value))
	for _, vt := range valueType {
		n += int64(len(vt))
	}
	return n
}

func checkedAddInt64(a, b int64) (int64, bool) {
	if b > 0 && a > math.MaxInt64-b {
		return 0, false
	}
	if b < 0 && a < math.MinInt64-b {
		return 0, false
	}
	return a + b, true
}

func checkedAddSafeLuaNonNeg(a, b int64) (int64, bool) {
	if a < 0 || b < 0 || a > maxSafeLuaInt || b > maxSafeLuaInt {
		return 0, false
	}
	sum, ok := checkedAddInt64(a, b)
	if !ok || sum < 0 || sum > maxSafeLuaInt {
		return 0, false
	}
	return sum, true
}

func checkedMulSafeLuaNonNeg(a, b int64) (int64, bool) {
	if a < 0 || b < 0 {
		return 0, false
	}
	if a == 0 || b == 0 {
		return 0, true
	}
	if a > maxSafeLuaInt/b {
		return 0, false
	}
	return a * b, true
}

func validateSafeNonNegInt64(name string, v int64) error {
	if v < 0 || v > maxSafeLuaInt {
		return fmt.Errorf("%w: %s (%d) out of safe range [0, %d]", ErrInvalidArgument, name, v, maxSafeLuaInt)
	}
	return nil
}

func validateSafeSignedInt64(name string, v int64) error {
	if v < -maxSafeLuaInt || v > maxSafeLuaInt {
		return fmt.Errorf("%w: %s (%d) out of safe range [%d, %d]", ErrInvalidArgument, name, v, -maxSafeLuaInt, maxSafeLuaInt)
	}
	return nil
}

func validateSafeUint64(name string, v uint64) error {
	if v > maxSafeLuaUint {
		return fmt.Errorf("%w: %s (%d) exceeds safe integer max %d", ErrInvalidArgument, name, v, maxSafeLuaUint)
	}
	return nil
}

func validateUTF8Identity(name, s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: %s contains invalid UTF-8", ErrInvalidArgument, name)
	}
	return nil
}

func checkedComputeExpiresAtMS(mode TTLMode, ttlMS, explicitExpiresAtMS, nowMS int64, existing *Record) (int64, error) {
	if err := validateSafeNonNegInt64("now_ms", nowMS); err != nil {
		return 0, err
	}
	if err := validateSafeNonNegInt64("ttl_ms", ttlMS); err != nil {
		return 0, err
	}
	if err := validateSafeNonNegInt64("expires_at_ms", explicitExpiresAtMS); err != nil {
		return 0, err
	}
	parsedMode, err := ParseTTLMode(string(mode))
	if err != nil {
		return 0, err
	}
	switch parsedMode {
	case TTLFixed:
		if existing != nil && !existing.IsExpired(nowMS) && existing.ExpiresAtMS > 0 {
			if err := validateSafeNonNegInt64("existing expires_at_ms", existing.ExpiresAtMS); err != nil {
				return 0, err
			}
			return existing.ExpiresAtMS, nil
		}
		if explicitExpiresAtMS > 0 {
			return explicitExpiresAtMS, nil
		}
		if ttlMS > 0 {
			exp, ok := checkedAddSafeLuaNonNeg(nowMS, ttlMS)
			if !ok {
				return 0, fmt.Errorf("%w: fixed ttl overflow (now_ms=%d, ttl_ms=%d)", ErrInvalidArgument, nowMS, ttlMS)
			}
			return exp, nil
		}
		return 0, nil
	case TTLSliding:
		if ttlMS > 0 {
			exp, ok := checkedAddSafeLuaNonNeg(nowMS, ttlMS)
			if !ok {
				return 0, fmt.Errorf("%w: sliding ttl overflow (now_ms=%d, ttl_ms=%d)", ErrInvalidArgument, nowMS, ttlMS)
			}
			return exp, nil
		}
		if explicitExpiresAtMS > 0 {
			return explicitExpiresAtMS, nil
		}
		return 0, nil
	default:
		return 0, nil
	}
}

// PartitionLifecycleState represents the 4-state cold-recovery lifecycle of a partition.
type PartitionLifecycleState string

const (
	PartitionUninitialized PartitionLifecycleState = "UNINITIALIZED"
	PartitionHydrating     PartitionLifecycleState = "HYDRATING"
	PartitionReady         PartitionLifecycleState = "READY"
	PartitionBlocked       PartitionLifecycleState = "BLOCKED"
)

// PartitionKey uniquely identifies an isolated state partition and epoch.
type PartitionKey struct {
	WorkspaceUUID string `json:"workspace_uuid"`
	Mode          string `json:"mode,omitempty"` // e.g. "siem" | "cspm" | "siem_monitor" | "aba"
	RuleID        string `json:"rule_id"`
	PartitionKey  string `json:"partition_key"`
	StateEpoch    uint64 `json:"state_epoch"`
}

// PartitionKeyFromContext derives a PartitionKey from an execctx.Context.
func PartitionKeyFromContext(c *execctx.Context) PartitionKey {
	if c == nil {
		return PartitionKey{}
	}
	return PartitionKey{
		WorkspaceUUID: c.WorkspaceUUID,
		Mode:          c.Mode,
		RuleID:        c.RuleID,
		PartitionKey:  c.PartitionKey,
		StateEpoch:    c.StateEpoch,
	}
}

// HashTag returns a Redis Cluster hash tag "{ws:mode:rule:part:epoch}" with safe normalization
// so special characters (including '{', '}', ':', whitespace, and control bytes) cannot
// split cluster hash slots or cause cross-partition collisions.
func (p PartitionKey) HashTag() string {
	var b strings.Builder
	b.Grow(len(p.WorkspaceUUID) + len(p.Mode) + len(p.RuleID) + len(p.PartitionKey) + 28)
	b.WriteByte('{')
	writeSanitizedTagSegment(&b, p.WorkspaceUUID)
	b.WriteByte(':')
	writeSanitizedTagSegment(&b, p.Mode)
	b.WriteByte(':')
	writeSanitizedTagSegment(&b, p.RuleID)
	b.WriteByte(':')
	writeSanitizedTagSegment(&b, p.PartitionKey)
	b.WriteByte(':')
	b.WriteString(strconv.FormatUint(p.StateEpoch, 10))
	b.WriteByte('}')
	return b.String()
}

// String returns the canonical HashTag string representation of the PartitionKey.
func (p PartitionKey) String() string {
	return p.HashTag()
}

func writeSanitizedTagSegment(b *strings.Builder, s string) {
	const hexDigits = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&0x0F])
	}
}

// Lease represents an exclusive, fenced ownership claim on a partition.
type Lease struct {
	Partition          PartitionKey `json:"partition"`
	FenceToken         uint64       `json:"fence_token"`
	RecoveryGeneration uint64       `json:"recovery_generation,omitempty"`
	Owner              string       `json:"owner"`
	ExpiresAtMS        int64        `json:"expires_at_ms"`
	WatermarkMS        int64        `json:"watermark_ms"`
	Cursor             string       `json:"cursor"`
}

// Clone returns a shallow copy of the Lease.
func (l *Lease) Clone() *Lease {
	if l == nil {
		return nil
	}
	cp := *l
	return &cp
}

// Record represents a versioned state entry stored within a partition namespace.
type Record struct {
	Namespace   string  `json:"namespace"`
	Key         string  `json:"key"`
	Value       []byte  `json:"value"`
	ValueType   string  `json:"value_type,omitempty"`
	Version     uint64  `json:"version"`
	TTLMode     TTLMode `json:"ttl_mode"`
	ExpiresAtMS int64   `json:"expires_at_ms"`
	UpdatedAtMS int64   `json:"updated_at_ms"`
}

// IsExpired reports whether the record has expired at nowMS.
func (r *Record) IsExpired(nowMS int64) bool {
	if r == nil {
		return true
	}
	return r.ExpiresAtMS > 0 && nowMS >= r.ExpiresAtMS
}

// Clone returns a deep copy of the Record.
func (r *Record) Clone() *Record {
	if r == nil {
		return nil
	}
	cp := *r
	if r.Value != nil {
		cp.Value = make([]byte, len(r.Value))
		copy(cp.Value, r.Value)
	}
	return &cp
}

// OpKind identifies the mutation operation type.
type OpKind string

const (
	OpPut    OpKind = "put"
	OpCAS    OpKind = "cas"
	OpDelete OpKind = "delete"
)

// Mutation describes a single atomic state write, CAS update, or deletion.
type Mutation struct {
	Kind               OpKind  `json:"kind"`
	Namespace          string  `json:"namespace"`
	Key                string  `json:"key"`
	ExpectedVersion    uint64  `json:"expected_version,omitempty"`
	HasExpectedVersion bool    `json:"has_expected_version,omitempty"`
	Value              []byte  `json:"value,omitempty"`
	ValueType          string  `json:"value_type,omitempty"`
	TTLMode            TTLMode `json:"ttl_mode,omitempty"`
	TTLMS              int64   `json:"ttl_ms,omitempty"`
	ExpiresAtMS        int64   `json:"expires_at_ms,omitempty"`
}

// CooldownIntent requests atomic alert/signal cooldown checking and recording during Commit.
type CooldownIntent struct {
	RuleID       string `json:"rule_id"`
	DimKey       string `json:"dim_key"`
	KeepaliveSec int64  `json:"keepalive_sec"`
	TriggerMS    int64  `json:"trigger_ms"`
	Ordinal      int    `json:"ordinal"`
}

// OutboxItem represents an atomic, idempotency-protected output (e.g., security signal)
// stored inside the partition's execution receipt so retries recover un-suppressed outputs.
type OutboxItem struct {
	OutputID string `json:"output_id"`
	Kind     string `json:"kind"`
	Payload  []byte `json:"payload,omitempty"`
	Ordinal  int    `json:"ordinal"`
}

// Clone returns a deep copy of OutboxItem.
func (o OutboxItem) Clone() OutboxItem {
	cp := o
	if o.Payload != nil {
		cp.Payload = make([]byte, len(o.Payload))
		copy(cp.Payload, o.Payload)
	}
	return cp
}

func cloneOutbox(src []OutboxItem) []OutboxItem {
	if len(src) == 0 {
		return nil
	}
	dst := make([]OutboxItem, len(src))
	for i := range src {
		dst[i] = src[i].Clone()
	}
	return dst
}

// CommitRequest bundles a fenced, idempotent, atomic single-partition commit.
type CommitRequest struct {
	Lease                *Lease           `json:"lease"`
	ExecutionID          string           `json:"execution_id"`
	DedupKey             string           `json:"dedup_key,omitempty"`
	Mutations            []Mutation       `json:"mutations,omitempty"`
	Cooldowns            []CooldownIntent `json:"cooldowns,omitempty"`
	Outbox               []OutboxItem     `json:"outbox,omitempty"`
	EffectiveQuota       *QuotaConfig     `json:"effective_quota,omitempty"`
	NextWatermarkMS      int64            `json:"next_watermark_ms,omitempty"`
	NextCursor           string           `json:"next_cursor,omitempty"`
	AdvanceCheckpoint    bool             `json:"advance_checkpoint,omitempty"`
	ExpectedWatermarkMS  int64            `json:"expected_watermark_ms,omitempty"`
	HasExpectedWatermark bool             `json:"has_expected_watermark,omitempty"`
	ExpectedRevision     uint64           `json:"expected_revision,omitempty"`
	HasExpectedRevision  bool             `json:"has_expected_revision,omitempty"`
	RequireReadySentinel bool             `json:"require_ready_sentinel,omitempty"`
	NowMS                int64            `json:"now_ms"`
	CooldownNowMS        int64            `json:"cooldown_now_ms,omitempty"`
	ExecutionRetainMS    int64            `json:"execution_retain_ms,omitempty"`
	EnsureCallbackOutbox bool             `json:"ensure_callback_outbox,omitempty"`
	OutboxMaxItemBytes   int              `json:"outbox_max_item_bytes,omitempty"`
}

// CommitResult reports the outcome of an atomic partition Commit.
type CommitResult struct {
	AlreadyCommitted     bool         `json:"already_committed"`
	CanonicalExecutionID string       `json:"canonical_execution_id,omitempty"`
	CommitRevision       uint64       `json:"commit_revision,omitempty"`
	WatermarkMS          int64        `json:"watermark_ms"`
	Cursor               string       `json:"cursor,omitempty"`
	FilteredOrdinals     map[int]bool `json:"filtered_ordinals,omitempty"`
	CommittedOutbox      []OutboxItem `json:"committed_outbox,omitempty"`
	CommittedAtMS        int64        `json:"committed_at_ms"`
	WrittenKeys          int          `json:"written_keys"`
	ActiveKeys           int          `json:"active_keys"`
	ActiveBytes          int64        `json:"active_bytes"`
}

// StateStore defines Arbiter's pluggable hot-state storage contract.
type StateStore interface {
	AcquireLease(ctx context.Context, key PartitionKey, owner string, ttl time.Duration, nowMS int64) (*Lease, error)
	RenewLease(ctx context.Context, lease *Lease, ttl time.Duration) (*Lease, bool, error)
	ReleaseLease(ctx context.Context, lease *Lease) error
	CheckExecution(ctx context.Context, key PartitionKey, executionID string) (bool, error)
	Get(ctx context.Context, key PartitionKey, namespace, stateKey string, nowMS int64) (*Record, error)
	MGet(ctx context.Context, key PartitionKey, namespace string, stateKeys []string, nowMS int64) (map[string]*Record, error)
	Commit(ctx context.Context, req CommitRequest) (*CommitResult, error)
}

// PartitionLifecycleStore is an optional StateStore extension managing the 4-state
// cold-recovery lifecycle sentinel (UNINITIALIZED -> HYDRATING -> READY / BLOCKED).
type PartitionLifecycleStore interface {
	GetLifecycleState(ctx context.Context, key PartitionKey) (PartitionLifecycleState, uint64, error)
	SetLifecycleState(ctx context.Context, key PartitionKey, state PartitionLifecycleState, recoveryGen uint64) error
}

// SnapshotableStore extends StateStore with consistent partition export/import for
// asynchronous object-storage snapshotting and cold-start / Redis-restart recovery.
type SnapshotableStore interface {
	StateStore
	ExportPartition(ctx context.Context, key PartitionKey, nowMS int64) (*PartitionSnapshot, error)
	ImportPartition(ctx context.Context, snap *PartitionSnapshot, nowMS int64) error
}

type stateMapKey struct {
	ns  string
	key string
}

type txnReadEntry struct {
	exists bool
	record *Record
}

type txnWriteEntry struct {
	deleted        bool
	baseExists     bool
	baseVersion    uint64
	hasBaseCAS     bool
	overlayVersion uint64
	value          []byte
	valueType      string
	ttlMode        TTLMode
	ttlMS          int64
	expiresAtMS    int64
}

// StateTxnOption configures a StateTxn instance.
type StateTxnOption func(*StateTxn)

// WithTxnQuota overrides the key/value size quota enforced eagerly by StateTxn.
func WithTxnQuota(q QuotaConfig) StateTxnOption {
	return func(t *StateTxn) {
		t.Quota = normalizeQuota(q)
	}
}

// WithTxnReadOnly toggles read-only mode (for judge executions where writes fail with ErrReadOnly).
func WithTxnReadOnly(ro bool) StateTxnOption {
	return func(t *StateTxn) {
		t.ReadOnly = ro
	}
}

// WithTxnIsolated toggles copy-on-write isolated sandbox mode (for replay/shadow executions).
func WithTxnIsolated(isolated bool) StateTxnOption {
	return func(t *StateTxn) {
		t.Isolated = isolated
	}
}

// WithTxnProfile configures ReadOnly / Isolated mode according to an execctx.ExecutionProfile.
// Only ProfileDetect permits production writes; Replay/Shadow use an isolated CoW overlay;
// Judge, Legacy, and unknown profiles fail closed as ReadOnly.
func WithTxnProfile(p execctx.ExecutionProfile) StateTxnOption {
	return func(t *StateTxn) {
		switch p {
		case execctx.ProfileDetect:
			t.ReadOnly = false
			t.Isolated = false
		case execctx.ProfileReplay, execctx.ProfileShadow:
			t.ReadOnly = false
			t.Isolated = true
		default:
			t.ReadOnly = true
			t.Isolated = false
		}
	}
}

// StateTxn is a script-phase Read-Your-Writes transaction buffer.
//
// In standard detect mode, reads are cached for optimistic CAS tracking and writes are
// buffered until BuildPlan() produces a canonically sorted mutation slice for Commit.
// In ReadOnly mode (ProfileJudge / unknown), Put/Delete immediately return ErrReadOnly.
// In Isolated mode (ProfileReplay / ProfileShadow), writes update only the local CoW
// overlay (supporting Read-Your-Writes within the script) while BuildPlan() returns no
// production mutations; callers can inspect sandboxed writes via IsolatedMutations().
type StateTxn struct {
	mu        sync.Mutex
	store     StateStore
	partition PartitionKey
	nowMS     int64

	Quota    QuotaConfig
	ReadOnly bool
	Isolated bool

	reads  map[stateMapKey]txnReadEntry
	writes map[stateMapKey]*txnWriteEntry
}

// NewStateTxn creates a new script-phase StateTxn backed by store for partition at nowMS.
func NewStateTxn(store StateStore, partition PartitionKey, nowMS int64, opts ...StateTxnOption) *StateTxn {
	t := &StateTxn{
		store:     store,
		partition: partition,
		nowMS:     nowMS,
		Quota:     DefaultQuotaConfig(),
		reads:     make(map[stateMapKey]txnReadEntry),
		writes:    make(map[stateMapKey]*txnWriteEntry),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(t)
		}
	}
	return t
}

// Partition returns the partition targeted by this transaction.
func (t *StateTxn) Partition() PartitionKey {
	return t.partition
}

// NowMS returns the logical timestamp associated with this transaction.
func (t *StateTxn) NowMS() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.nowMS
}

// Get reads a state record using Read-Your-Writes semantics over the backing StateStore.
func (t *StateTxn) Get(ctx context.Context, namespace, key string) (*Record, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if err := t.validateKeyLocked(namespace, key); err != nil {
		return nil, err
	}

	mk := stateMapKey{ns: namespace, key: key}
	if w, ok := t.writes[mk]; ok {
		if w.deleted {
			return nil, ErrKeyNotFound
		}
		return t.materializeWriteLocked(mk, w), nil
	}
	if r, ok := t.reads[mk]; ok {
		if !r.exists || r.record == nil || r.record.IsExpired(t.nowMS) {
			return nil, ErrKeyNotFound
		}
		return r.record.Clone(), nil
	}
	if t.store == nil {
		t.cacheReadLocked(mk, txnReadEntry{exists: false})
		return nil, ErrKeyNotFound
	}
	rec, err := t.store.Get(ctx, t.partition, namespace, key, t.nowMS)
	if err != nil {
		if errors.Is(err, ErrKeyNotFound) {
			t.cacheReadLocked(mk, txnReadEntry{exists: false})
			return nil, ErrKeyNotFound
		}
		return nil, err
	}
	if rec == nil || rec.IsExpired(t.nowMS) {
		t.cacheReadLocked(mk, txnReadEntry{exists: false})
		return nil, ErrKeyNotFound
	}
	t.cacheReadLocked(mk, txnReadEntry{exists: true, record: rec.Clone()})
	return rec.Clone(), nil
}

// MGet reads multiple state records within namespace using Read-Your-Writes semantics.
func (t *StateTxn) MGet(ctx context.Context, namespace string, keys []string) (map[string]*Record, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	q := normalizeQuota(t.Quota)
	if len(namespace) > q.MaxKeyBytes {
		return nil, ErrKeyTooLarge
	}
	if err := validateUTF8Identity("namespace", namespace); err != nil {
		return nil, err
	}

	result := make(map[string]*Record, len(keys))
	var toFetch []string
	seenFetch := make(map[string]struct{}, len(keys))

	for _, k := range keys {
		if len(k) > q.MaxKeyBytes {
			return nil, ErrKeyTooLarge
		}
		if err := validateUTF8Identity("key", k); err != nil {
			return nil, err
		}
		mk := stateMapKey{ns: namespace, key: k}
		if w, ok := t.writes[mk]; ok {
			if !w.deleted {
				result[k] = t.materializeWriteLocked(mk, w)
			}
			continue
		}
		if r, ok := t.reads[mk]; ok {
			if r.exists && r.record != nil && !r.record.IsExpired(t.nowMS) {
				result[k] = r.record.Clone()
			}
			continue
		}
		if _, dup := seenFetch[k]; !dup {
			seenFetch[k] = struct{}{}
			toFetch = append(toFetch, k)
		}
	}

	if len(toFetch) > 0 {
		if t.store == nil {
			for _, k := range toFetch {
				t.cacheReadLocked(stateMapKey{ns: namespace, key: k}, txnReadEntry{exists: false})
			}
		} else {
			fetched, err := t.store.MGet(ctx, t.partition, namespace, toFetch, t.nowMS)
			if err != nil {
				return nil, err
			}
			for _, k := range toFetch {
				mk := stateMapKey{ns: namespace, key: k}
				rec, ok := fetched[k]
				if !ok || rec == nil || rec.IsExpired(t.nowMS) {
					t.cacheReadLocked(mk, txnReadEntry{exists: false})
					continue
				}
				t.cacheReadLocked(mk, txnReadEntry{exists: true, record: rec.Clone()})
				result[k] = rec.Clone()
			}
		}
	}

	return result, nil
}

// Put buffers a state write, eagerly enforcing ReadOnly and key/value size quotas.
// If the key was previously read in this transaction, BuildPlan emits an OpCAS mutation
// guarded by the observed base version; otherwise it emits an unconditional OpPut.
func (t *StateTxn) Put(namespace, key string, value []byte, valueType string, ttlMode TTLMode, ttlMS int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.ReadOnly {
		return ErrReadOnly
	}
	if err := t.validateKeyValueLocked(namespace, key, value, valueType); err != nil {
		return err
	}
	parsedMode, err := ParseTTLMode(string(ttlMode))
	if err != nil {
		return err
	}
	mk := stateMapKey{ns: namespace, key: key}
	expMS, err := t.previewExpiresLocked(mk, parsedMode, ttlMS)
	if err != nil {
		return err
	}
	if err := t.checkWriteBufferQuotaLocked(mk, value, valueType); err != nil {
		return err
	}

	valCopy := make([]byte, len(value))
	copy(valCopy, value)

	entry := &txnWriteEntry{
		deleted:     false,
		value:       valCopy,
		valueType:   valueType,
		ttlMode:     parsedMode,
		ttlMS:       ttlMS,
		expiresAtMS: expMS,
	}
	if prev, ok := t.writes[mk]; ok {
		entry.baseExists = prev.baseExists
		entry.baseVersion = prev.baseVersion
		entry.hasBaseCAS = prev.hasBaseCAS
		if prev.deleted {
			entry.overlayVersion = 1
		} else {
			entry.overlayVersion = prev.overlayVersion + 1
		}
	} else if r, wasRead := t.reads[mk]; wasRead {
		entry.hasBaseCAS = true
		if r.exists && r.record != nil && !r.record.IsExpired(t.nowMS) {
			entry.baseExists = true
			entry.baseVersion = r.record.Version
			entry.overlayVersion = r.record.Version + 1
		} else {
			entry.baseExists = false
			entry.baseVersion = 0
			entry.overlayVersion = 1
		}
	} else {
		entry.baseExists = false
		entry.baseVersion = 0
		entry.hasBaseCAS = false
		entry.overlayVersion = 1
	}

	t.writes[mk] = entry
	return nil
}

// PutCAS buffers an explicit compare-and-swap state write with caller-specified expectedVersion.
// When the key has already been modified earlier in this transaction, expectedVersion is
// validated eagerly against the transaction's overlayVersion (returning ErrCASConflict on
// mismatch) while preserving the store-level baseVersion in BuildPlan so compressed
// intra-transaction Put + PutCAS commits cleanly against the backing store.
func (t *StateTxn) PutCAS(namespace, key string, expectedVersion uint64, value []byte, valueType string, ttlMode TTLMode, ttlMS int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.ReadOnly {
		return ErrReadOnly
	}
	if err := validateSafeUint64("expected_version", expectedVersion); err != nil {
		return err
	}
	if err := t.validateKeyValueLocked(namespace, key, value, valueType); err != nil {
		return err
	}
	parsedMode, err := ParseTTLMode(string(ttlMode))
	if err != nil {
		return err
	}
	mk := stateMapKey{ns: namespace, key: key}

	var baseExists bool
	var baseVer uint64
	var nextOverlayVer uint64

	if prev, ok := t.writes[mk]; ok {
		if expectedVersion != prev.overlayVersion {
			return ErrCASConflict
		}
		baseExists = prev.baseExists
		baseVer = prev.baseVersion
		if prev.deleted {
			nextOverlayVer = 1
		} else {
			nextOverlayVer = prev.overlayVersion + 1
		}
	} else {
		// First write to this key in the transaction: preserve caller's explicit
		// expectedVersion for atomic verification at Commit time.
		baseExists = expectedVersion > 0
		baseVer = expectedVersion
		nextOverlayVer = expectedVersion + 1
	}

	expMS, err := t.previewExpiresLocked(mk, parsedMode, ttlMS)
	if err != nil {
		return err
	}
	if err := t.checkWriteBufferQuotaLocked(mk, value, valueType); err != nil {
		return err
	}

	valCopy := make([]byte, len(value))
	copy(valCopy, value)

	t.writes[mk] = &txnWriteEntry{
		deleted:        false,
		baseExists:     baseExists,
		baseVersion:    baseVer,
		hasBaseCAS:     true,
		overlayVersion: nextOverlayVer,
		value:          valCopy,
		valueType:      valueType,
		ttlMode:        parsedMode,
		ttlMS:          ttlMS,
		expiresAtMS:    expMS,
	}
	return nil
}

// Delete buffers a state deletion, eagerly enforcing ReadOnly and key size quotas.
// If the key was previously read (even as absent, baseVersion=0) or CAS-written in this
// transaction, BuildPlan emits a CAS-guarded OpDelete with HasExpectedVersion=true so a
// concurrently created or updated key cannot be silently clobbered.
func (t *StateTxn) Delete(namespace, key string) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.ReadOnly {
		return ErrReadOnly
	}
	if err := t.validateKeyLocked(namespace, key); err != nil {
		return err
	}
	mk := stateMapKey{ns: namespace, key: key}
	entry := &txnWriteEntry{
		deleted:        true,
		overlayVersion: 0,
	}
	if prev, ok := t.writes[mk]; ok {
		entry.baseExists = prev.baseExists
		entry.baseVersion = prev.baseVersion
		entry.hasBaseCAS = prev.hasBaseCAS
	} else if r, wasRead := t.reads[mk]; wasRead {
		entry.hasBaseCAS = true
		if r.exists && r.record != nil && !r.record.IsExpired(t.nowMS) {
			entry.baseExists = true
			entry.baseVersion = r.record.Version
		} else {
			entry.baseExists = false
			entry.baseVersion = 0
		}
	}
	t.writes[mk] = entry
	return nil
}

// BuildPlan produces a canonically sorted slice of mutations (ordered by Namespace, then Key)
// ready for StateStore.Commit.
//
// In Isolated (CoW) mode, BuildPlan returns nil, nil so sandboxed replay/shadow writes can
// never accidentally commit to production storage; use IsolatedMutations() to inspect them.
func (t *StateTxn) BuildPlan() ([]Mutation, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.ReadOnly {
		if len(t.writes) > 0 {
			return nil, ErrReadOnly
		}
		return nil, nil
	}
	if t.Isolated {
		return nil, nil
	}
	return t.buildMutationsLocked(), nil
}

// IsolatedMutations returns the canonically sorted mutations buffered in this transaction,
// including when operating in Isolated (replay/shadow) CoW mode.
func (t *StateTxn) IsolatedMutations() []Mutation {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buildMutationsLocked()
}

// Reset clears all buffered reads and writes so the transaction can be reused cleanly.
func (t *StateTxn) Reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	clear(t.reads)
	clear(t.writes)
}

func (t *StateTxn) cacheReadLocked(mk stateMapKey, entry txnReadEntry) {
	q := normalizeQuota(t.Quota)
	maxReads := q.MaxKeysPerPartition * 2
	if maxReads < DefaultQuotaConfig().MaxKeysPerPartition {
		maxReads = DefaultQuotaConfig().MaxKeysPerPartition
	}
	if _, exists := t.reads[mk]; !exists && len(t.reads) >= maxReads {
		return
	}
	t.reads[mk] = entry
}

func (t *StateTxn) validateKeyLocked(namespace, key string) error {
	q := normalizeQuota(t.Quota)
	if len(key) > q.MaxKeyBytes || len(namespace) > q.MaxKeyBytes {
		return ErrKeyTooLarge
	}
	if err := validateUTF8Identity("namespace", namespace); err != nil {
		return err
	}
	if err := validateUTF8Identity("key", key); err != nil {
		return err
	}
	return nil
}

func (t *StateTxn) validateKeyValueLocked(namespace, key string, value []byte, valueType string) error {
	if err := t.validateKeyLocked(namespace, key); err != nil {
		return err
	}
	q := normalizeQuota(t.Quota)
	if len(value) > q.MaxValueBytes {
		return ErrValueTooLarge
	}
	if len(valueType) > MaxValueTypeBytes {
		return ErrValueTooLarge
	}
	if err := validateUTF8Identity("value_type", valueType); err != nil {
		return err
	}
	return nil
}

func (t *StateTxn) checkWriteBufferQuotaLocked(mk stateMapKey, value []byte, valueType string) error {
	q := normalizeQuota(t.Quota)
	var liveKeys int
	var liveBytes int64
	for k, w := range t.writes {
		if k == mk || w.deleted {
			continue
		}
		liveKeys++
		liveBytes += recordByteSize(k.ns, k.key, w.value, w.valueType)
	}
	liveKeys++
	liveBytes += recordByteSize(mk.ns, mk.key, value, valueType)
	if liveKeys > q.MaxKeysPerPartition || liveBytes > q.MaxBytesPerPartition {
		return ErrQuotaExceeded
	}
	return nil
}

func (t *StateTxn) previewExpiresLocked(mk stateMapKey, mode TTLMode, ttlMS int64) (int64, error) {
	var base *Record
	if prev, ok := t.writes[mk]; ok {
		if !prev.deleted {
			base = &Record{
				Namespace:   mk.ns,
				Key:         mk.key,
				TTLMode:     prev.ttlMode,
				ExpiresAtMS: prev.expiresAtMS,
			}
		}
	} else if r, ok := t.reads[mk]; ok && r.exists && r.record != nil && !r.record.IsExpired(t.nowMS) {
		base = r.record
	}
	return checkedComputeExpiresAtMS(mode, ttlMS, 0, t.nowMS, base)
}

func (t *StateTxn) materializeWriteLocked(mk stateMapKey, w *txnWriteEntry) *Record {
	valCopy := make([]byte, len(w.value))
	copy(valCopy, w.value)
	return &Record{
		Namespace:   mk.ns,
		Key:         mk.key,
		Value:       valCopy,
		ValueType:   w.valueType,
		Version:     w.overlayVersion,
		TTLMode:     w.ttlMode,
		ExpiresAtMS: w.expiresAtMS,
		UpdatedAtMS: t.nowMS,
	}
}

func (t *StateTxn) buildMutationsLocked() []Mutation {
	if len(t.writes) == 0 {
		return nil
	}
	keys := make([]stateMapKey, 0, len(t.writes))
	for mk := range t.writes {
		keys = append(keys, mk)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].ns != keys[j].ns {
			return keys[i].ns < keys[j].ns
		}
		return keys[i].key < keys[j].key
	})

	plan := make([]Mutation, 0, len(keys))
	for _, mk := range keys {
		w := t.writes[mk]
		if w.deleted {
			m := Mutation{
				Kind:      OpDelete,
				Namespace: mk.ns,
				Key:       mk.key,
			}
			if w.hasBaseCAS {
				m.HasExpectedVersion = true
				m.ExpectedVersion = w.baseVersion
			}
			plan = append(plan, m)
			continue
		}
		valCopy := make([]byte, len(w.value))
		copy(valCopy, w.value)
		kind := OpPut
		var expVer uint64
		var hasExpVer bool
		if w.hasBaseCAS {
			kind = OpCAS
			expVer = w.baseVersion
			hasExpVer = true
		}
		plan = append(plan, Mutation{
			Kind:               kind,
			Namespace:          mk.ns,
			Key:                mk.key,
			ExpectedVersion:    expVer,
			HasExpectedVersion: hasExpVer,
			Value:              valCopy,
			ValueType:          w.valueType,
			TTLMode:            w.ttlMode,
			TTLMS:              w.ttlMS,
		})
	}
	return plan
}

func cloneIntBoolMap(src map[int]bool) map[int]bool {
	if len(src) == 0 {
		return map[int]bool{}
	}
	dst := make(map[int]bool, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func validateLeaseParams(owner string, ttl time.Duration) (int64, error) {
	if owner == "" {
		return 0, fmt.Errorf("%w: lease owner must not be empty", ErrInvalidArgument)
	}
	if err := validateUTF8Identity("lease owner", owner); err != nil {
		return 0, err
	}
	ttlMS := ttl.Milliseconds()
	if ttlMS <= 0 || ttlMS > maxSafeLuaInt {
		return 0, fmt.Errorf("%w: lease ttl (%d ms) must be positive and within safe bounds", ErrInvalidArgument, ttlMS)
	}
	return ttlMS, nil
}
