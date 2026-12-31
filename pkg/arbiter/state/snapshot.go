// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package state

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
)

const (
	// SnapshotSchemaVersion is the current wire schema version for PartitionSnapshot.
	SnapshotSchemaVersion = 2

	// DefaultMaxSnapshotBytes caps compressed and decompressed snapshot payloads (128 MiB).
	DefaultMaxSnapshotBytes int64 = 128 * 1024 * 1024
)

// ExecutionReceipt captures a committed execution's idempotency receipt and transactional
// outbox for durable snapshot export/import and crash recovery.
type ExecutionReceipt struct {
	ExecutionID          string         `json:"execution_id"`
	CanonicalExecutionID string         `json:"canonical_execution_id,omitempty"`
	CommittedAtMS        int64          `json:"committed_at_ms"`
	RetainUntilMS        int64          `json:"retain_until_ms"`
	WatermarkMS          int64          `json:"watermark_ms,omitempty"`
	Cursor               string         `json:"cursor,omitempty"`
	CommitRevision       uint64         `json:"commit_revision,omitempty"`
	FilteredOrdinals     map[int]bool   `json:"filtered_ordinals,omitempty"`
	WrittenKeys          int            `json:"written_keys"`
	CommittedOutbox      []OutboxItem   `json:"committed_outbox,omitempty"`
	Deliveries           []DeliveryItem `json:"deliveries,omitempty"`
}

// Clone returns a deep copy of ExecutionReceipt.
func (r ExecutionReceipt) Clone() ExecutionReceipt {
	cp := r
	if len(r.FilteredOrdinals) > 0 {
		cp.FilteredOrdinals = cloneIntBoolMap(r.FilteredOrdinals)
	} else {
		cp.FilteredOrdinals = nil
	}
	cp.CommittedOutbox = cloneOutbox(r.CommittedOutbox)
	if len(r.Deliveries) > 0 {
		cp.Deliveries = make([]DeliveryItem, len(r.Deliveries))
		for i := range r.Deliveries {
			cp.Deliveries[i] = r.Deliveries[i].Clone()
		}
	} else {
		cp.Deliveries = nil
	}
	return cp
}

// DedupEntry captures a committed dedup-key idempotency pointer/receipt for snapshot export/import.
type DedupEntry struct {
	DedupKey             string       `json:"dedup_key"`
	CanonicalExecutionID string       `json:"canonical_execution_id,omitempty"`
	CommittedAtMS        int64        `json:"committed_at_ms"`
	RetainUntilMS        int64        `json:"retain_until_ms"`
	FilteredOrdinals     map[int]bool `json:"filtered_ordinals,omitempty"`
	WrittenKeys          int          `json:"written_keys"`
	CommittedOutbox      []OutboxItem `json:"committed_outbox,omitempty"`
}

// Clone returns a deep copy of DedupEntry.
func (d DedupEntry) Clone() DedupEntry {
	cp := d
	if len(d.FilteredOrdinals) > 0 {
		cp.FilteredOrdinals = cloneIntBoolMap(d.FilteredOrdinals)
	} else {
		cp.FilteredOrdinals = nil
	}
	cp.CommittedOutbox = cloneOutbox(d.CommittedOutbox)
	return cp
}

// CooldownEntry captures an active signal/alert cooldown deadline for snapshot export/import.
type CooldownEntry struct {
	RuleID      string `json:"rule_id"`
	DimKey      string `json:"dim_key"`
	ExpiresAtMS int64  `json:"expires_at_ms"`
}

// KeyVersionEntry preserves monotonic per-key version high-water marks across snapshots
// so deleted or expired keys never reset versions (preventing CAS ABA after recovery).
type KeyVersionEntry struct {
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
	Version   uint64 `json:"version"`
}

// PartitionSnapshot captures the complete durable state of a single partition at a point in time,
// integrity-protected by a canonical SHA-256 digest.
type PartitionSnapshot struct {
	SchemaVersion      int                     `json:"schema_version"`
	Partition          PartitionKey            `json:"partition"`
	RecoveryGeneration uint64                  `json:"recovery_generation,omitempty"`
	FenceToken         uint64                  `json:"fence_token"`
	CommitRevision     uint64                  `json:"commit_revision,omitempty"`
	LifecycleState     PartitionLifecycleState `json:"lifecycle_state,omitempty"`
	WatermarkMS        int64                   `json:"watermark_ms"`
	Cursor             string                  `json:"cursor,omitempty"`
	Records            []Record                `json:"records"`
	Executions         []ExecutionReceipt      `json:"executions,omitempty"`
	Dedups             []DedupEntry            `json:"dedups,omitempty"`
	Cooldowns          []CooldownEntry         `json:"cooldowns,omitempty"`
	KeyVersions        []KeyVersionEntry       `json:"key_versions,omitempty"`
	Deliveries         []DeliveryItem          `json:"deliveries,omitempty"`
	CreatedAtMS        int64                   `json:"created_at_ms"`
	SHA256             string                  `json:"sha256"`
}

// ComputeSHA256 computes the canonical hex-encoded SHA-256 digest of the snapshot payload
// (excluding the SHA256 field itself, with all collections canonically ordered).
func (s *PartitionSnapshot) ComputeSHA256() (string, error) {
	if s == nil {
		return "", ErrCorruptedSnapshot
	}
	cp := *s
	cp.SHA256 = ""
	if len(s.Records) > 0 {
		recs := make([]Record, len(s.Records))
		for i := range s.Records {
			recs[i] = *s.Records[i].Clone()
		}
		sort.Slice(recs, func(i, j int) bool {
			if recs[i].Namespace != recs[j].Namespace {
				return recs[i].Namespace < recs[j].Namespace
			}
			return recs[i].Key < recs[j].Key
		})
		cp.Records = recs
	} else {
		cp.Records = []Record{}
	}

	if len(s.Executions) > 0 {
		execs := make([]ExecutionReceipt, len(s.Executions))
		for i := range s.Executions {
			execs[i] = s.Executions[i].Clone()
		}
		sort.Slice(execs, func(i, j int) bool {
			return execs[i].ExecutionID < execs[j].ExecutionID
		})
		cp.Executions = execs
	} else {
		cp.Executions = nil
	}

	if len(s.Dedups) > 0 {
		dedups := make([]DedupEntry, len(s.Dedups))
		for i := range s.Dedups {
			dedups[i] = s.Dedups[i].Clone()
		}
		sort.Slice(dedups, func(i, j int) bool {
			return dedups[i].DedupKey < dedups[j].DedupKey
		})
		cp.Dedups = dedups
	} else {
		cp.Dedups = nil
	}

	if len(s.Cooldowns) > 0 {
		cds := make([]CooldownEntry, len(s.Cooldowns))
		copy(cds, s.Cooldowns)
		sort.Slice(cds, func(i, j int) bool {
			if cds[i].RuleID != cds[j].RuleID {
				return cds[i].RuleID < cds[j].RuleID
			}
			return cds[i].DimKey < cds[j].DimKey
		})
		cp.Cooldowns = cds
	} else {
		cp.Cooldowns = nil
	}

	if len(s.KeyVersions) > 0 {
		kvs := make([]KeyVersionEntry, len(s.KeyVersions))
		copy(kvs, s.KeyVersions)
		sort.Slice(kvs, func(i, j int) bool {
			if kvs[i].Namespace != kvs[j].Namespace {
				return kvs[i].Namespace < kvs[j].Namespace
			}
			return kvs[i].Key < kvs[j].Key
		})
		cp.KeyVersions = kvs
	} else {
		cp.KeyVersions = nil
	}

	if len(s.Deliveries) > 0 {
		dels := make([]DeliveryItem, len(s.Deliveries))
		for i := range s.Deliveries {
			dels[i] = s.Deliveries[i].Clone()
		}
		sort.Slice(dels, func(i, j int) bool {
			return dels[i].DeliveryID < dels[j].DeliveryID
		})
		cp.Deliveries = dels
	} else {
		cp.Deliveries = nil
	}

	payload, err := json.Marshal(&cp)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// VerifySHA256 recomputes the snapshot's canonical SHA-256 digest and returns
// ErrCorruptedSnapshot if the stored SHA256 is missing or does not match.
func (s *PartitionSnapshot) VerifySHA256() error {
	if s == nil || s.SHA256 == "" || (s.SchemaVersion != 1 && s.SchemaVersion != SnapshotSchemaVersion) {
		return ErrCorruptedSnapshot
	}
	expected, err := s.ComputeSHA256()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrCorruptedSnapshot, err)
	}
	got := strings.ToLower(strings.TrimSpace(s.SHA256))
	if subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
		return fmt.Errorf("%w: sha256 mismatch (got %s, expected %s)", ErrCorruptedSnapshot, s.SHA256, expected)
	}
	return nil
}

// ValidateSnapshot performs comprehensive structural, integrity, UTF-8, deduplication,
// version/TTL validity, and quota validation on snap before importing into any StateStore.
func ValidateSnapshot(snap *PartitionSnapshot, quota QuotaConfig, nowMS int64) error {
	if snap == nil {
		return ErrCorruptedSnapshot
	}
	if snap.SchemaVersion != 1 && snap.SchemaVersion != SnapshotSchemaVersion {
		return fmt.Errorf("%w: unsupported snapshot schema version %d", ErrCorruptedSnapshot, snap.SchemaVersion)
	}
	if snap.SHA256 != "" {
		if err := snap.VerifySHA256(); err != nil {
			return err
		}
	}
	if !utf8.ValidString(snap.Partition.WorkspaceUUID) ||
		!utf8.ValidString(snap.Partition.Mode) ||
		!utf8.ValidString(snap.Partition.RuleID) ||
		!utf8.ValidString(snap.Partition.PartitionKey) ||
		!utf8.ValidString(snap.Cursor) {
		return fmt.Errorf("%w: snapshot identity or cursor contains invalid UTF-8", ErrCorruptedSnapshot)
	}
	if err := validateSafeUint64("snapshot fence_token", snap.FenceToken); err != nil {
		return fmt.Errorf("%w: %v", ErrCorruptedSnapshot, err)
	}
	if err := validateSafeUint64("snapshot recovery_generation", snap.RecoveryGeneration); err != nil {
		return fmt.Errorf("%w: %v", ErrCorruptedSnapshot, err)
	}
	if err := validateSafeUint64("snapshot commit_revision", snap.CommitRevision); err != nil {
		return fmt.Errorf("%w: %v", ErrCorruptedSnapshot, err)
	}
	if err := validateSafeSignedInt64("snapshot watermark_ms", snap.WatermarkMS); err != nil {
		return fmt.Errorf("%w: %v", ErrCorruptedSnapshot, err)
	}
	if err := validateSafeNonNegInt64("snapshot created_at_ms", snap.CreatedAtMS); err != nil {
		return fmt.Errorf("%w: %v", ErrCorruptedSnapshot, err)
	}

	q := normalizeQuota(quota)

	// Validate Records: no duplicate (ns, key), valid UTF-8, versions, TTLs, and quota bounds.
	seenRecs := make(map[stateMapKey]struct{}, len(snap.Records))
	var liveKeys int
	var liveBytes int64
	for i := range snap.Records {
		rec := &snap.Records[i]
		if !utf8.ValidString(rec.Namespace) || !utf8.ValidString(rec.Key) || !utf8.ValidString(rec.ValueType) {
			return fmt.Errorf("%w: record %d contains invalid UTF-8 identity", ErrCorruptedSnapshot, i)
		}
		if len(rec.Namespace) > q.MaxKeyBytes || len(rec.Key) > q.MaxKeyBytes {
			return ErrKeyTooLarge
		}
		if len(rec.ValueType) > MaxValueTypeBytes {
			return ErrValueTooLarge
		}
		if len(rec.Value) > q.MaxValueBytes {
			return ErrValueTooLarge
		}
		mk := stateMapKey{ns: rec.Namespace, key: rec.Key}
		if _, dup := seenRecs[mk]; dup {
			return fmt.Errorf("%w: duplicate record (%q, %q)", ErrCorruptedSnapshot, rec.Namespace, rec.Key)
		}
		seenRecs[mk] = struct{}{}

		if rec.Version == 0 || rec.Version > maxSafeLuaUint {
			return fmt.Errorf("%w: invalid record version %d for (%q, %q)", ErrCorruptedSnapshot, rec.Version, rec.Namespace, rec.Key)
		}
		mode, err := ParseTTLMode(string(rec.TTLMode))
		if err != nil {
			return fmt.Errorf("%w: invalid record ttl_mode %q", ErrCorruptedSnapshot, rec.TTLMode)
		}
		if rec.ExpiresAtMS < 0 || rec.ExpiresAtMS > maxSafeLuaInt {
			return fmt.Errorf("%w: invalid record expires_at_ms %d", ErrCorruptedSnapshot, rec.ExpiresAtMS)
		}
		if mode == TTLNone && rec.ExpiresAtMS > 0 {
			return fmt.Errorf("%w: record with ttl_mode=none cannot have expires_at_ms=%d", ErrCorruptedSnapshot, rec.ExpiresAtMS)
		}
		if rec.UpdatedAtMS < 0 || rec.UpdatedAtMS > maxSafeLuaInt {
			return fmt.Errorf("%w: invalid record updated_at_ms %d", ErrCorruptedSnapshot, rec.UpdatedAtMS)
		}
		if !rec.IsExpired(nowMS) {
			liveKeys++
			liveBytes += recordByteSize(rec.Namespace, rec.Key, rec.Value, rec.ValueType)
		}
	}
	if liveKeys > q.MaxKeysPerPartition || liveBytes > q.MaxBytesPerPartition {
		return ErrQuotaExceeded
	}

	// Validate Executions.
	seenExecs := make(map[string]struct{}, len(snap.Executions))
	for i := range snap.Executions {
		ex := &snap.Executions[i]
		if ex.ExecutionID == "" || !utf8.ValidString(ex.ExecutionID) {
			return fmt.Errorf("%w: invalid execution_id at index %d", ErrCorruptedSnapshot, i)
		}
		if len(ex.ExecutionID) > q.MaxKeyBytes {
			return ErrKeyTooLarge
		}
		if _, dup := seenExecs[ex.ExecutionID]; dup {
			return fmt.Errorf("%w: duplicate execution_id %q", ErrCorruptedSnapshot, ex.ExecutionID)
		}
		seenExecs[ex.ExecutionID] = struct{}{}
		if err := validateReceiptFields(ex.CommittedAtMS, ex.RetainUntilMS, ex.WrittenKeys, ex.CommittedOutbox, q); err != nil {
			return err
		}
	}

	// Validate Dedups.
	seenDedups := make(map[string]struct{}, len(snap.Dedups))
	for i := range snap.Dedups {
		dd := &snap.Dedups[i]
		if dd.DedupKey == "" || !utf8.ValidString(dd.DedupKey) {
			return fmt.Errorf("%w: invalid dedup_key at index %d", ErrCorruptedSnapshot, i)
		}
		if len(dd.DedupKey) > q.MaxKeyBytes {
			return ErrKeyTooLarge
		}
		if _, dup := seenDedups[dd.DedupKey]; dup {
			return fmt.Errorf("%w: duplicate dedup_key %q", ErrCorruptedSnapshot, dd.DedupKey)
		}
		seenDedups[dd.DedupKey] = struct{}{}
		if err := validateReceiptFields(dd.CommittedAtMS, dd.RetainUntilMS, dd.WrittenKeys, dd.CommittedOutbox, q); err != nil {
			return err
		}
	}

	// Validate Cooldowns.
	seenCDs := make(map[cooldownMapKey]struct{}, len(snap.Cooldowns))
	for i := range snap.Cooldowns {
		cd := &snap.Cooldowns[i]
		if !utf8.ValidString(cd.RuleID) || !utf8.ValidString(cd.DimKey) {
			return fmt.Errorf("%w: cooldown %d contains invalid UTF-8", ErrCorruptedSnapshot, i)
		}
		if len(cd.RuleID) > q.MaxKeyBytes || len(cd.DimKey) > q.MaxKeyBytes {
			return ErrKeyTooLarge
		}
		ck := cooldownMapKey{ruleID: cd.RuleID, dimKey: cd.DimKey}
		if _, dup := seenCDs[ck]; dup {
			return fmt.Errorf("%w: duplicate cooldown (%q, %q)", ErrCorruptedSnapshot, cd.RuleID, cd.DimKey)
		}
		seenCDs[ck] = struct{}{}
		if cd.ExpiresAtMS < 0 || cd.ExpiresAtMS > maxSafeLuaInt {
			return fmt.Errorf("%w: invalid cooldown expires_at_ms %d", ErrCorruptedSnapshot, cd.ExpiresAtMS)
		}
	}

	// Validate KeyVersions.
	seenKVs := make(map[stateMapKey]struct{}, len(snap.KeyVersions))
	for i := range snap.KeyVersions {
		kv := &snap.KeyVersions[i]
		if !utf8.ValidString(kv.Namespace) || !utf8.ValidString(kv.Key) {
			return fmt.Errorf("%w: key_version %d contains invalid UTF-8", ErrCorruptedSnapshot, i)
		}
		if len(kv.Namespace) > q.MaxKeyBytes || len(kv.Key) > q.MaxKeyBytes {
			return ErrKeyTooLarge
		}
		mk := stateMapKey{ns: kv.Namespace, key: kv.Key}
		if _, dup := seenKVs[mk]; dup {
			return fmt.Errorf("%w: duplicate key_version (%q, %q)", ErrCorruptedSnapshot, kv.Namespace, kv.Key)
		}
		seenKVs[mk] = struct{}{}
		if kv.Version == 0 || kv.Version > maxSafeLuaUint {
			return fmt.Errorf("%w: invalid key_version %d", ErrCorruptedSnapshot, kv.Version)
		}
	}

	// Validate Deliveries.
	seenDeliveries := make(map[string]struct{}, len(snap.Deliveries))
	for i := range snap.Deliveries {
		d := &snap.Deliveries[i]
		if d.DeliveryID == "" || !utf8.ValidString(d.DeliveryID) {
			return fmt.Errorf("%w: invalid delivery_id at index %d", ErrCorruptedSnapshot, i)
		}
		if len(d.DeliveryID) > q.MaxKeyBytes {
			return ErrKeyTooLarge
		}
		if _, dup := seenDeliveries[d.DeliveryID]; dup {
			return fmt.Errorf("%w: duplicate delivery_id %q", ErrCorruptedSnapshot, d.DeliveryID)
		}
		seenDeliveries[d.DeliveryID] = struct{}{}
		if !utf8.ValidString(d.ExecutionID) || !utf8.ValidString(d.Kind) || !utf8.ValidString(d.Owner) || !utf8.ValidString(d.ClaimToken) || !utf8.ValidString(d.LastError) {
			return fmt.Errorf("%w: delivery %q contains invalid UTF-8", ErrCorruptedSnapshot, d.DeliveryID)
		}
		if len(d.Kind) > MaxValueTypeBytes {
			return ErrValueTooLarge
		}
		if len(d.Payload) > DefaultMaxOutboxItemBytes {
			return ErrValueTooLarge
		}
		if _, err := ParseDeliveryStatus(string(d.Status)); err != nil {
			return fmt.Errorf("%w: %v", ErrCorruptedSnapshot, err)
		}
		if d.AttemptCount < 0 ||
			d.ClaimExpiresMS < 0 || d.ClaimExpiresMS > maxSafeLuaInt ||
			d.NextAttemptMS < 0 || d.NextAttemptMS > maxSafeLuaInt ||
			d.DeliveredAtMS < 0 || d.DeliveredAtMS > maxSafeLuaInt ||
			d.CreatedAtMS < 0 || d.CreatedAtMS > maxSafeLuaInt ||
			d.UpdatedAtMS < 0 || d.UpdatedAtMS > maxSafeLuaInt {
			return fmt.Errorf("%w: delivery %q has invalid numeric field", ErrCorruptedSnapshot, d.DeliveryID)
		}
	}

	return nil
}

func validateReceiptFields(committedAtMS, retainUntilMS int64, writtenKeys int, outbox []OutboxItem, q QuotaConfig) error {
	if committedAtMS < 0 || committedAtMS > maxSafeLuaInt {
		return fmt.Errorf("%w: invalid receipt committed_at_ms %d", ErrCorruptedSnapshot, committedAtMS)
	}
	if retainUntilMS < 0 || retainUntilMS > maxSafeLuaInt {
		return fmt.Errorf("%w: invalid receipt retain_until_ms %d", ErrCorruptedSnapshot, retainUntilMS)
	}
	if writtenKeys < 0 {
		return fmt.Errorf("%w: negative receipt written_keys %d", ErrCorruptedSnapshot, writtenKeys)
	}
	for _, item := range outbox {
		if !utf8.ValidString(item.OutputID) || !utf8.ValidString(item.Kind) {
			return fmt.Errorf("%w: outbox item contains invalid UTF-8", ErrCorruptedSnapshot)
		}
		if len(item.OutputID) > q.MaxKeyBytes {
			return ErrKeyTooLarge
		}
		if len(item.Kind) > MaxValueTypeBytes || len(item.Payload) > DefaultMaxOutboxItemBytes {
			return ErrValueTooLarge
		}
	}
	return nil
}

// SnapshotStore abstracts durable object storage (S3, OSS, MinIO, local disk, or memory)
// for asynchronous partition snapshots.
type SnapshotStore interface {
	Put(ctx context.Context, objectKey string, data []byte) error
	Get(ctx context.Context, objectKey string) ([]byte, error)
	Delete(ctx context.Context, objectKey string) error
	List(ctx context.Context, prefix string) ([]string, error)
}

// ConditionalSnapshotStore is an extension of SnapshotStore supporting native opaque ETag
// compare-and-swap object writes (e.g., S3 ETag If-Match / If-None-Match: *).
type ConditionalSnapshotStore interface {
	SnapshotStore
	GetWithVersion(ctx context.Context, objectKey string) (data []byte, etag string, err error)
	PutIfMatch(ctx context.Context, objectKey string, data []byte, expectedETag string) (newETag string, matched bool, err error)
	PutIfNotExists(ctx context.Context, objectKey string, data []byte) (newETag string, created bool, err error)
}

type memorySnapshotObject struct {
	data []byte
	etag string
}

// MemorySnapshotStore is an in-memory SnapshotStore for tests and standalone prototypes.
type MemorySnapshotStore struct {
	mu      sync.RWMutex
	seq     uint64
	objects map[string]memorySnapshotObject
}

var (
	_ SnapshotStore            = (*MemorySnapshotStore)(nil)
	_ ConditionalSnapshotStore = (*MemorySnapshotStore)(nil)
)

// NewMemorySnapshotStore returns an initialized MemorySnapshotStore.
func NewMemorySnapshotStore() *MemorySnapshotStore {
	return &MemorySnapshotStore{
		objects: make(map[string]memorySnapshotObject),
	}
}

func (m *MemorySnapshotStore) nextETagLocked(data []byte) string {
	m.seq++
	sum := sha256.Sum256(data)
	return fmt.Sprintf("\"%d-%x\"", m.seq, sum[:8])
}

func (m *MemorySnapshotStore) Put(ctx context.Context, objectKey string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	m.mu.Lock()
	m.objects[objectKey] = memorySnapshotObject{
		data: cp,
		etag: m.nextETagLocked(cp),
	}
	m.mu.Unlock()
	return nil
}

// GetWithVersion returns the stored payload and its opaque ETag.
func (m *MemorySnapshotStore) GetWithVersion(ctx context.Context, objectKey string) ([]byte, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	m.mu.RLock()
	entry, ok := m.objects[objectKey]
	m.mu.RUnlock()
	if !ok {
		return nil, "", ErrKeyNotFound
	}
	cp := make([]byte, len(entry.data))
	copy(cp, entry.data)
	return cp, entry.etag, nil
}

// PutIfMatch atomically writes data to objectKey only if its current ETag equals expectedETag.
func (m *MemorySnapshotStore) PutIfMatch(ctx context.Context, objectKey string, data []byte, expectedETag string) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if expectedETag == "" {
		return "", false, fmt.Errorf("%w: expectedETag must not be empty", ErrInvalidArgument)
	}
	cp := make([]byte, len(data))
	copy(cp, data)

	m.mu.Lock()
	defer m.mu.Unlock()
	cur, exists := m.objects[objectKey]
	if !exists || cur.etag != expectedETag {
		return "", false, nil
	}
	newETag := m.nextETagLocked(cp)
	m.objects[objectKey] = memorySnapshotObject{
		data: cp,
		etag: newETag,
	}
	return newETag, true, nil
}

// PutIfNotExists atomically writes data to objectKey only if it does not yet exist.
func (m *MemorySnapshotStore) PutIfNotExists(ctx context.Context, objectKey string, data []byte) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	cp := make([]byte, len(data))
	copy(cp, data)

	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.objects[objectKey]; exists {
		return "", false, nil
	}
	newETag := m.nextETagLocked(cp)
	m.objects[objectKey] = memorySnapshotObject{
		data: cp,
		etag: newETag,
	}
	return newETag, true, nil
}

func (m *MemorySnapshotStore) Get(ctx context.Context, objectKey string) ([]byte, error) {
	data, _, err := m.GetWithVersion(ctx, objectKey)
	return data, err
}

func (m *MemorySnapshotStore) Delete(ctx context.Context, objectKey string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.objects, objectKey)
	m.mu.Unlock()
	return nil
}

func (m *MemorySnapshotStore) List(ctx context.Context, prefix string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var keys []string
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys, nil
}

func randomHexBytes(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// SnapshotManagerOption configures a SnapshotManager.
type SnapshotManagerOption func(*SnapshotManager)

// WithSnapshotClock attaches a clock used by async background flushes.
func WithSnapshotClock(clock execctx.Clock) SnapshotManagerOption {
	return func(m *SnapshotManager) {
		m.clock = clock
	}
}

// WithSnapshotDebounce sets the debounce delay for coalescing ScheduleSave calls.
func WithSnapshotDebounce(d time.Duration) SnapshotManagerOption {
	return func(m *SnapshotManager) {
		if d > 0 {
			m.debounce = d
		}
	}
}

// WithSnapshotKeyPrefix sets the object-storage path prefix (default "arbiter/snapshots").
func WithSnapshotKeyPrefix(prefix string) SnapshotManagerOption {
	return func(m *SnapshotManager) {
		if prefix != "" {
			m.keyPrefix = strings.Trim(prefix, "/")
		}
	}
}

// WithSnapshotErrorHandler registers a callback invoked when an async background flush fails.
func WithSnapshotErrorHandler(fn func(PartitionKey, error)) SnapshotManagerOption {
	return func(m *SnapshotManager) {
		m.onError = fn
	}
}

// WithMaxSnapshotBytes overrides the compressed and decompressed snapshot size limit.
func WithMaxSnapshotBytes(maxBytes int64) SnapshotManagerOption {
	return func(m *SnapshotManager) {
		if maxBytes > 0 {
			m.maxSnapshotBytes = maxBytes
		}
	}
}

// WithSnapshotRetry configures retry count and initial backoff for failed async snapshot saves.
func WithSnapshotRetry(maxRetries int, baseBackoff time.Duration) SnapshotManagerOption {
	return func(m *SnapshotManager) {
		if maxRetries >= 0 {
			m.maxRetries = maxRetries
		}
		if baseBackoff > 0 {
			m.retryBackoff = baseBackoff
		}
	}
}

// WithRequireConditionalStore forbids blind-PUT fallback when the underlying SnapshotStore
// does not implement ConditionalSnapshotStore (required in production R1 deployments).
func WithRequireConditionalStore(require bool) SnapshotManagerOption {
	return func(m *SnapshotManager) {
		m.requireConditionalStore = require
	}
}

// PartitionIdentity is the authoritative bootstrap marker stored at identity.json
// under a partition prefix to distinguish brand-new partitions from wiped ones.
type PartitionIdentity struct {
	SchemaVersion   int          `json:"schema_version"`
	Partition       PartitionKey `json:"partition"`
	InitializedAtMS int64        `json:"initialized_at_ms"`
	RecoveryEpoch   uint64       `json:"recovery_epoch"`
}

// RecoveryEpochRecord externalizes the strictly monotonic cold-recovery epoch in
// Object Storage (recovery_epoch.json) via native ETag CAS so consecutive Redis
// wipes restoring the same snapshot always advance recovery_generation.
type RecoveryEpochRecord struct {
	SchemaVersion int          `json:"schema_version"`
	Partition     PartitionKey `json:"partition"`
	RecoveryEpoch uint64       `json:"recovery_epoch"`
	UpdatedAtMS   int64        `json:"updated_at_ms"`
}

type snapshotManifest struct {
	SchemaVersion      int          `json:"schema_version"`
	Partition          PartitionKey `json:"partition"`
	RecoveryGeneration uint64       `json:"recovery_generation"`
	FenceToken         uint64       `json:"fence_token"`
	WatermarkMS        int64        `json:"watermark_ms"`
	CreatedAtMS        int64        `json:"created_at_ms"`
	Seq                uint64       `json:"seq"`
	ObjectKey          string       `json:"object_key"`
	SHA256             string       `json:"sha256"`
}

type snapshotRank struct {
	recoveryGen uint64
	fenceToken  uint64
	watermarkMS int64
	createdAtMS int64
	seq         uint64
}

func (a snapshotRank) compare(b snapshotRank) int {
	if a.recoveryGen != b.recoveryGen {
		if a.recoveryGen < b.recoveryGen {
			return -1
		}
		return 1
	}
	if a.fenceToken != b.fenceToken {
		if a.fenceToken < b.fenceToken {
			return -1
		}
		return 1
	}
	if a.watermarkMS != b.watermarkMS {
		if a.watermarkMS < b.watermarkMS {
			return -1
		}
		return 1
	}
	if a.createdAtMS != b.createdAtMS {
		if a.createdAtMS < b.createdAtMS {
			return -1
		}
		return 1
	}
	if a.seq != b.seq {
		if a.seq < b.seq {
			return -1
		}
		return 1
	}
	return 0
}

type pendingSave struct {
	key      PartitionKey
	attempts int
}

// SnapshotManager coordinates synchronous and debounced asynchronous snapshotting
// between a SnapshotableStore (hot state) and a SnapshotStore (durable object storage).
//
// Durability & RPO Guarantee (Honest Non-Zero RPO Boundary):
// Snapshots are persisted asynchronously after debounce/flush intervals, NOT synchronously
// on every Redis Commit. Commits performed between the most recent uploaded snapshot
// (recorded in latest.manifest.json) and a total volatile Redis failure are outside the
// snapshot RPO window and require upstream task re-execution or synchronous flush to recover.
type SnapshotManager struct {
	state                   SnapshotableStore
	store                   SnapshotStore
	clock                   execctx.Clock
	debounce                time.Duration
	keyPrefix               string
	onError                 func(PartitionKey, error)
	maxSnapshotBytes        int64
	maxRetries              int
	retryBackoff            time.Duration
	requireConditionalStore bool

	nextSeq atomic.Uint64

	manifestMu sync.Mutex

	mu            sync.Mutex
	pending       map[string]*pendingSave
	notifyCh      chan struct{}
	stopCh        chan struct{}
	closeDone     chan struct{}
	closeCtx      context.Context
	closeErr      error
	workerStarted bool
	closed        bool
	wg            sync.WaitGroup
}

// NewSnapshotManager constructs a SnapshotManager binding hot state to durable object storage.
func NewSnapshotManager(state SnapshotableStore, store SnapshotStore, opts ...SnapshotManagerOption) *SnapshotManager {
	m := &SnapshotManager{
		state:            state,
		store:            store,
		debounce:         100 * time.Millisecond,
		keyPrefix:        "arbiter/snapshots",
		maxSnapshotBytes: DefaultMaxSnapshotBytes,
		maxRetries:       3,
		retryBackoff:     20 * time.Millisecond,
		pending:          make(map[string]*pendingSave),
		notifyCh:         make(chan struct{}, 1),
		stopCh:           make(chan struct{}),
		closeDone:        make(chan struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

func (m *SnapshotManager) nowMS() int64 {
	if m.clock != nil {
		return m.clock.Now().UnixMilli()
	}
	return time.Now().UnixMilli()
}

func encodeSnapshotPathSegment(s string) string {
	switch s {
	case "":
		return "~empty"
	case ".":
		return "%2E"
	case "..":
		return "%2E%2E"
	}
	var b strings.Builder
	writeSanitizedTagSegment(&b, s)
	return b.String()
}

// PartitionPrefix returns the deterministic object-storage directory prefix for partition key.
func (m *SnapshotManager) PartitionPrefix(key PartitionKey) string {
	return path.Join(
		m.keyPrefix,
		encodeSnapshotPathSegment(key.WorkspaceUUID),
		encodeSnapshotPathSegment(key.Mode),
		encodeSnapshotPathSegment(key.RuleID),
		encodeSnapshotPathSegment(key.PartitionKey),
		"epoch-"+strconv.FormatUint(key.StateEpoch, 10),
	)
}

// ObjectKey returns the deterministic legacy/latest snapshot object-storage path for partition key.
func (m *SnapshotManager) ObjectKey(key PartitionKey) string {
	return path.Join(m.PartitionPrefix(key), "latest.json.gz")
}

// ManifestKey returns the latest-generation manifest pointer key for partition key.
func (m *SnapshotManager) ManifestKey(key PartitionKey) string {
	return path.Join(m.PartitionPrefix(key), "latest.manifest.json")
}

// IdentityKey returns the authoritative bootstrap identity marker key for partition key.
func (m *SnapshotManager) IdentityKey(key PartitionKey) string {
	return path.Join(m.PartitionPrefix(key), "identity.json")
}

// RecoveryEpochKey returns the externalized recovery epoch CAS object key for partition key.
func (m *SnapshotManager) RecoveryEpochKey(key PartitionKey) string {
	return path.Join(m.PartitionPrefix(key), "recovery_epoch.json")
}

func (m *SnapshotManager) generationObjectKey(key PartitionKey, rank snapshotRank) string {
	wmU := uint64(0)
	if rank.watermarkMS > 0 {
		wmU = uint64(rank.watermarkMS)
	}
	createdU := uint64(0)
	if rank.createdAtMS > 0 {
		createdU = uint64(rank.createdAtMS)
	}
	name := fmt.Sprintf("gen_%020d_%020d_%020d_%020d_%020d.json.gz",
		rank.recoveryGen,
		rank.fenceToken,
		wmU,
		createdU,
		rank.seq,
	)
	return path.Join(m.PartitionPrefix(key), name)
}

func (m *SnapshotManager) generationObjectKeyUnique(key PartitionKey, rank snapshotRank, sha256Hex string) string {
	wmU := uint64(0)
	if rank.watermarkMS > 0 {
		wmU = uint64(rank.watermarkMS)
	}
	createdU := uint64(0)
	if rank.createdAtMS > 0 {
		createdU = uint64(rank.createdAtMS)
	}
	digestTag := sha256Hex
	if len(digestTag) > 12 {
		digestTag = digestTag[:12]
	}
	if digestTag == "" {
		digestTag = "000000000000"
	}
	name := fmt.Sprintf("gen_%020d_%020d_%020d_%020d_%020d_%s_%s.json.gz",
		rank.recoveryGen,
		rank.fenceToken,
		wmU,
		createdU,
		rank.seq,
		digestTag,
		randomHexBytes(4),
	)
	return path.Join(m.PartitionPrefix(key), name)
}

// SavePartition exports partition key from the hot SnapshotableStore, computes SHA-256,
// compresses JSON with gzip, writes an immutable generation-ordered object, and updates
// the partition's latest manifest only if no newer snapshot has been persisted.
func (m *SnapshotManager) SavePartition(ctx context.Context, key PartitionKey, nowMS int64) (*PartitionSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.state == nil || m.store == nil {
		return nil, ErrStorageUnavailable
	}
	if m.requireConditionalStore {
		if _, ok := m.store.(ConditionalSnapshotStore); !ok {
			return nil, fmt.Errorf("%w: ConditionalSnapshotStore required", ErrStorageUnavailable)
		}
	}
	if nowMS <= 0 {
		nowMS = m.nowMS()
	}
	snap, err := m.state.ExportPartition(ctx, key, nowMS)
	if err != nil {
		return nil, err
	}
	snap.SchemaVersion = SnapshotSchemaVersion
	digest, err := snap.ComputeSHA256()
	if err != nil {
		return nil, err
	}
	snap.SHA256 = digest

	rawJSON, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	if int64(len(rawJSON)) > m.maxSnapshotBytes {
		return nil, fmt.Errorf("%w: snapshot JSON size %d exceeds max %d", ErrValueTooLarge, len(rawJSON), m.maxSnapshotBytes)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(rawJSON); err != nil {
		_ = gz.Close()
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}

	seq := m.nextSeq.Add(1)
	rank := snapshotRank{
		recoveryGen: snap.RecoveryGeneration,
		fenceToken:  snap.FenceToken,
		watermarkMS: snap.WatermarkMS,
		createdAtMS: snap.CreatedAtMS,
		seq:         seq,
	}
	genKey := m.generationObjectKeyUnique(key, rank, snap.SHA256)

	// 1. Write the immutable generation-ordered snapshot payload first (never overwriting an existing object).
	if condStore, hasCAS := m.store.(ConditionalSnapshotStore); hasCAS {
		_, created, putErr := condStore.PutIfNotExists(ctx, genKey, buf.Bytes())
		if putErr != nil {
			return nil, putErr
		}
		if !created {
			return nil, fmt.Errorf("%w: snapshot object %s already exists", ErrCASConflict, genKey)
		}
	} else {
		if err := m.store.Put(ctx, genKey, buf.Bytes()); err != nil {
			return nil, err
		}
	}

	// 2. Advance the latest manifest pointer monotonically (never downgrade to an older generation).
	newManifest := snapshotManifest{
		SchemaVersion:      snap.SchemaVersion,
		Partition:          snap.Partition,
		RecoveryGeneration: snap.RecoveryGeneration,
		FenceToken:         snap.FenceToken,
		WatermarkMS:        snap.WatermarkMS,
		CreatedAtMS:        snap.CreatedAtMS,
		Seq:                seq,
		ObjectKey:          genKey,
		SHA256:             snap.SHA256,
	}
	if err := m.updateManifestMonotonic(ctx, key, newManifest); err != nil {
		return nil, err
	}
	return snap, nil
}

func (m *SnapshotManager) updateManifestMonotonic(ctx context.Context, key PartitionKey, candidate snapshotManifest) error {
	manifestKey := m.ManifestKey(key)
	candRank := snapshotRank{
		recoveryGen: candidate.RecoveryGeneration,
		fenceToken:  candidate.FenceToken,
		watermarkMS: candidate.WatermarkMS,
		createdAtMS: candidate.CreatedAtMS,
		seq:         candidate.Seq,
	}
	encoded, err := json.Marshal(&candidate)
	if err != nil {
		return err
	}

	m.manifestMu.Lock()
	defer m.manifestMu.Unlock()

	condStore, hasCAS := m.store.(ConditionalSnapshotStore)
	if m.requireConditionalStore && !hasCAS {
		return fmt.Errorf("%w: ConditionalSnapshotStore required for manifest update", ErrStorageUnavailable)
	}

	for attempt := 0; attempt < 8; attempt++ {
		var curBytes []byte
		var curETag string
		var err error
		if hasCAS {
			curBytes, curETag, err = condStore.GetWithVersion(ctx, manifestKey)
		} else {
			curBytes, err = m.store.Get(ctx, manifestKey)
		}
		if err != nil && !errors.Is(err, ErrKeyNotFound) {
			return err
		}
		if err == nil {
			var cur snapshotManifest
			if unmarshalErr := json.Unmarshal(curBytes, &cur); unmarshalErr != nil || cur.ObjectKey == "" {
				// Forbid overwriting a corrupt manifest.
				return fmt.Errorf("%w: refusing to overwrite corrupt manifest %s", ErrCorruptedSnapshot, manifestKey)
			}
			curRank := snapshotRank{
				recoveryGen: cur.RecoveryGeneration,
				fenceToken:  cur.FenceToken,
				watermarkMS: cur.WatermarkMS,
				createdAtMS: cur.CreatedAtMS,
				seq:         cur.Seq,
			}
			cmp := curRank.compare(candRank)
			if cmp > 0 {
				// A strictly newer snapshot is already recorded; do not downgrade manifest.
				return nil
			}
			if cmp == 0 {
				if cur.SHA256 == candidate.SHA256 && cur.ObjectKey == candidate.ObjectKey {
					return nil
				}
				// Forbid overwriting a same-rank manifest with a different object.
				return fmt.Errorf("%w: same-rank manifest conflict for %s", ErrCASConflict, manifestKey)
			}
			if hasCAS {
				_, matched, putErr := condStore.PutIfMatch(ctx, manifestKey, encoded, curETag)
				if putErr != nil {
					return putErr
				}
				if matched {
					return nil
				}
				continue
			}
			return m.store.Put(ctx, manifestKey, encoded)
		}

		// Manifest does not yet exist.
		if hasCAS {
			_, created, putErr := condStore.PutIfNotExists(ctx, manifestKey, encoded)
			if putErr != nil {
				return putErr
			}
			if created {
				return nil
			}
			continue
		}
		return m.store.Put(ctx, manifestKey, encoded)
	}
	return fmt.Errorf("%w: manifest CAS contention for %s", ErrStorageUnavailable, manifestKey)
}

func (m *SnapshotManager) resolveLatestSnapshotObject(ctx context.Context, key PartitionKey) (objectKey string, expectedSHA string, err error) {
	prefix := m.PartitionPrefix(key) + "/"
	manifestKey := m.ManifestKey(key)

	var manifestBytes []byte
	if condStore, hasCAS := m.store.(ConditionalSnapshotStore); hasCAS {
		manifestBytes, _, err = condStore.GetWithVersion(ctx, manifestKey)
	} else {
		manifestBytes, err = m.store.Get(ctx, manifestKey)
	}
	if err == nil {
		var mf snapshotManifest
		if err := json.Unmarshal(manifestBytes, &mf); err != nil {
			return "", "", fmt.Errorf("%w: invalid snapshot manifest JSON: %v", ErrCorruptedSnapshot, err)
		}
		if mf.ObjectKey == "" || !strings.HasPrefix(mf.ObjectKey, prefix) {
			return "", "", fmt.Errorf("%w: manifest object_key %q outside partition prefix %q", ErrCorruptedSnapshot, mf.ObjectKey, prefix)
		}
		return mf.ObjectKey, mf.SHA256, nil
	}
	if !errors.Is(err, ErrKeyNotFound) {
		return "", "", err
	}

	// If authoritative identity.json exists while latest.manifest.json is missing, fail closed
	// rather than falling back to legacy latest.json.gz or scanning candidate objects.
	if _, idErr := m.store.Get(ctx, m.IdentityKey(key)); idErr == nil {
		return "", "", fmt.Errorf("%w: missing manifest %s for initialized partition", ErrKeyNotFound, manifestKey)
	} else if !errors.Is(idErr, ErrKeyNotFound) {
		return "", "", idErr
	}

	// Fallback exclusively for legacy latest.json.gz snapshots (no List() candidate scan).
	return m.ObjectKey(key), "", nil
}

// BumpRecoveryEpoch atomically increments and persists the external recovery_epoch.json
// marker in Object Storage using native ETag CAS (PutIfNotExists / PutIfMatch).
func (m *SnapshotManager) BumpRecoveryEpoch(ctx context.Context, key PartitionKey, nowMS int64) (uint64, error) {
	return m.bumpRecoveryEpochWithFloor(ctx, key, nowMS, 0)
}

func (m *SnapshotManager) bumpRecoveryEpochWithFloor(ctx context.Context, key PartitionKey, nowMS int64, minFloor uint64) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if m.store == nil {
		return 0, ErrStorageUnavailable
	}
	if nowMS <= 0 {
		nowMS = m.nowMS()
	}
	condStore, hasCAS := m.store.(ConditionalSnapshotStore)
	if m.requireConditionalStore && !hasCAS {
		return 0, fmt.Errorf("%w: ConditionalSnapshotStore required for recovery_epoch", ErrStorageUnavailable)
	}
	epochKey := m.RecoveryEpochKey(key)

	for attempt := 0; attempt < 8; attempt++ {
		var curBytes []byte
		var curETag string
		var err error
		if hasCAS {
			curBytes, curETag, err = condStore.GetWithVersion(ctx, epochKey)
		} else {
			curBytes, err = m.store.Get(ctx, epochKey)
		}
		if err != nil && !errors.Is(err, ErrKeyNotFound) {
			return 0, err
		}

		baseEpoch := minFloor
		if err == nil {
			var cur RecoveryEpochRecord
			if unmarshalErr := json.Unmarshal(curBytes, &cur); unmarshalErr != nil {
				return 0, fmt.Errorf("%w: invalid recovery_epoch.json: %v", ErrCorruptedSnapshot, unmarshalErr)
			}
			if cur.Partition.HashTag() != key.HashTag() {
				return 0, fmt.Errorf("%w: recovery_epoch partition mismatch", ErrCorruptedSnapshot)
			}
			if cur.RecoveryEpoch > baseEpoch {
				baseEpoch = cur.RecoveryEpoch
			}
		}
		if baseEpoch >= maxSafeLuaUint {
			return 0, fmt.Errorf("%w: recovery_epoch overflow", ErrInvalidArgument)
		}
		nextEpoch := baseEpoch + 1

		rec := RecoveryEpochRecord{
			SchemaVersion: SnapshotSchemaVersion,
			Partition:     key,
			RecoveryEpoch: nextEpoch,
			UpdatedAtMS:   nowMS,
		}
		encoded, marshalErr := json.Marshal(&rec)
		if marshalErr != nil {
			return 0, marshalErr
		}

		if err == nil {
			if hasCAS {
				_, matched, putErr := condStore.PutIfMatch(ctx, epochKey, encoded, curETag)
				if putErr != nil {
					return 0, putErr
				}
				if matched {
					return nextEpoch, nil
				}
				continue
			}
			if putErr := m.store.Put(ctx, epochKey, encoded); putErr != nil {
				return 0, putErr
			}
			return nextEpoch, nil
		}

		if hasCAS {
			_, created, putErr := condStore.PutIfNotExists(ctx, epochKey, encoded)
			if putErr != nil {
				return 0, putErr
			}
			if created {
				return nextEpoch, nil
			}
			continue
		}
		if putErr := m.store.Put(ctx, epochKey, encoded); putErr != nil {
			return 0, putErr
		}
		return nextEpoch, nil
	}
	return 0, fmt.Errorf("%w: recovery_epoch CAS contention for %s", ErrStorageUnavailable, epochKey)
}

func isAuthoritativeBlockError(err error) bool {
	return errors.Is(err, ErrCorruptedSnapshot) ||
		errors.Is(err, ErrKeyNotFound) ||
		errors.Is(err, ErrStaleSnapshot) ||
		errors.Is(err, ErrQuotaExceeded) ||
		errors.Is(err, ErrKeyTooLarge) ||
		errors.Is(err, ErrValueTooLarge)
}

// HydratePartition executes the 4-state cold-recovery state machine:
// UNINITIALIZED -> HYDRATING -> READY / BLOCKED.
func (m *SnapshotManager) HydratePartition(ctx context.Context, key PartitionKey, nowMS int64) (PartitionLifecycleState, *PartitionSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return PartitionBlocked, nil, err
	}
	if m.state == nil || m.store == nil {
		return PartitionBlocked, nil, ErrStorageUnavailable
	}
	if nowMS <= 0 {
		nowMS = m.nowMS()
	}

	lcStore, hasLC := m.state.(PartitionLifecycleStore)
	setBlocked := func(cause error) (PartitionLifecycleState, *PartitionSnapshot, error) {
		if hasLC && isAuthoritativeBlockError(cause) {
			curSt, _, gErr := lcStore.GetLifecycleState(ctx, key)
			if gErr == nil && curSt != PartitionReady {
				_ = lcStore.SetLifecycleState(ctx, key, PartitionBlocked, 0)
			}
		}
		return PartitionBlocked, nil, cause
	}

	condStore, hasCAS := m.store.(ConditionalSnapshotStore)
	if m.requireConditionalStore && !hasCAS {
		return setBlocked(fmt.Errorf("%w: ConditionalSnapshotStore required for hydration", ErrStorageUnavailable))
	}

	if hasLC {
		curState, _, err := lcStore.GetLifecycleState(ctx, key)
		if err != nil {
			return setBlocked(err)
		}
		if curState == PartitionReady {
			return PartitionReady, nil, nil
		}
		if err := lcStore.SetLifecycleState(ctx, key, PartitionHydrating, 0); err != nil {
			return setBlocked(err)
		}
	}

	identityKey := m.IdentityKey(key)
	var idBytes []byte
	var idErr error
	if hasCAS {
		idBytes, _, idErr = condStore.GetWithVersion(ctx, identityKey)
	} else {
		idBytes, idErr = m.store.Get(ctx, identityKey)
	}
	if idErr != nil && !errors.Is(idErr, ErrKeyNotFound) {
		return setBlocked(idErr)
	}

	if errors.Is(idErr, ErrKeyNotFound) {
		// Check whether latest.manifest.json exists unexpectedly without identity.json.
		_, mfErr := m.store.Get(ctx, m.ManifestKey(key))
		if mfErr == nil {
			return setBlocked(fmt.Errorf("%w: manifest exists without authoritative identity.json", ErrCorruptedSnapshot))
		}
		if !errors.Is(mfErr, ErrKeyNotFound) {
			return setBlocked(mfErr)
		}

		// Brand-new partition: allocate initial recovery epoch and write identity.json via PutIfNotExists.
		epoch, err := m.BumpRecoveryEpoch(ctx, key, nowMS)
		if err != nil {
			return setBlocked(err)
		}
		idRec := PartitionIdentity{
			SchemaVersion:   SnapshotSchemaVersion,
			Partition:       key,
			InitializedAtMS: nowMS,
			RecoveryEpoch:   epoch,
		}
		encodedID, err := json.Marshal(&idRec)
		if err != nil {
			return setBlocked(err)
		}
		if hasCAS {
			_, created, putErr := condStore.PutIfNotExists(ctx, identityKey, encodedID)
			if putErr != nil {
				return setBlocked(putErr)
			}
			if !created {
				existingBytes, _, getErr := condStore.GetWithVersion(ctx, identityKey)
				if getErr != nil {
					return setBlocked(getErr)
				}
				var existingID PartitionIdentity
				if err := json.Unmarshal(existingBytes, &existingID); err != nil || existingID.Partition.HashTag() != key.HashTag() {
					return setBlocked(fmt.Errorf("%w: concurrent identity.json mismatch", ErrCorruptedSnapshot))
				}
			}
		} else {
			if err := m.store.Put(ctx, identityKey, encodedID); err != nil {
				return setBlocked(err)
			}
		}
		if hasLC {
			if err := lcStore.SetLifecycleState(ctx, key, PartitionReady, epoch); err != nil {
				return setBlocked(err)
			}
		}
		return PartitionReady, nil, nil
	}

	// Authoritative identity.json exists -> verify identity and restore from latest.manifest.json.
	var idRec PartitionIdentity
	if err := json.Unmarshal(idBytes, &idRec); err != nil {
		return setBlocked(fmt.Errorf("%w: invalid identity.json: %v", ErrCorruptedSnapshot, err))
	}
	if idRec.Partition.HashTag() != key.HashTag() {
		return setBlocked(fmt.Errorf("%w: identity.json partition %s mismatches target %s", ErrCorruptedSnapshot, idRec.Partition.HashTag(), key.HashTag()))
	}

	snap, err := m.loadVerifiedSnapshot(ctx, key)
	if err != nil {
		return setBlocked(err)
	}

	// Keep lifecycle_state=HYDRATING during ImportPartition (set above) so READY is never
	// exposed before BumpRecoveryEpoch finishes and updates recovery_generation atomically.
	if err := m.state.ImportPartition(ctx, snap, nowMS); err != nil {
		return setBlocked(err)
	}

	epoch, err := m.bumpRecoveryEpochWithFloor(ctx, key, nowMS, snap.RecoveryGeneration)
	if err != nil {
		return setBlocked(err)
	}
	if hasLC {
		if err := lcStore.SetLifecycleState(ctx, key, PartitionReady, epoch); err != nil {
			return setBlocked(err)
		}
	}
	return PartitionReady, snap, nil
}

func (m *SnapshotManager) loadVerifiedSnapshot(ctx context.Context, key PartitionKey) (*PartitionSnapshot, error) {
	objKey, expectedSHA, err := m.resolveLatestSnapshotObject(ctx, key)
	if err != nil {
		return nil, err
	}

	gzData, err := m.store.Get(ctx, objKey)
	if err != nil {
		return nil, err
	}
	if int64(len(gzData)) > m.maxSnapshotBytes {
		return nil, fmt.Errorf("%w: compressed snapshot size %d exceeds max %d", ErrCorruptedSnapshot, len(gzData), m.maxSnapshotBytes)
	}

	gr, err := gzip.NewReader(bytes.NewReader(gzData))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid gzip header: %v", ErrCorruptedSnapshot, err)
	}
	rawJSON, readErr := io.ReadAll(io.LimitReader(gr, m.maxSnapshotBytes+1))
	if int64(len(rawJSON)) > m.maxSnapshotBytes {
		_ = gr.Close()
		return nil, fmt.Errorf("%w: decompressed snapshot exceeds max size %d bytes", ErrCorruptedSnapshot, m.maxSnapshotBytes)
	}
	closeErr := gr.Close()
	if readErr != nil {
		return nil, fmt.Errorf("%w: corrupt gzip stream: %v", ErrCorruptedSnapshot, readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("%w: corrupt gzip trailer: %v", ErrCorruptedSnapshot, closeErr)
	}

	var snap PartitionSnapshot
	if err := json.Unmarshal(rawJSON, &snap); err != nil {
		return nil, fmt.Errorf("%w: invalid snapshot JSON: %v", ErrCorruptedSnapshot, err)
	}
	if err := snap.VerifySHA256(); err != nil {
		return nil, err
	}
	if expectedSHA != "" && subtle.ConstantTimeCompare([]byte(strings.ToLower(snap.SHA256)), []byte(strings.ToLower(expectedSHA))) != 1 {
		return nil, fmt.Errorf("%w: snapshot sha256 %s does not match manifest %s", ErrCorruptedSnapshot, snap.SHA256, expectedSHA)
	}
	if snap.Partition.HashTag() != key.HashTag() {
		return nil, fmt.Errorf("%w: snapshot partition %s does not match target %s", ErrCorruptedSnapshot, snap.Partition.HashTag(), key.HashTag())
	}
	return &snap, nil
}

// RestorePartition loads the latest generation-ordered snapshot from SnapshotStore,
// enforces decompression size bounds, verifies gzip integrity, JSON schema, SHA-256
// digest, and partition identity, and imports it into SnapshotableStore.
func (m *SnapshotManager) RestorePartition(ctx context.Context, key PartitionKey, nowMS int64) (*PartitionSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.state == nil || m.store == nil {
		return nil, ErrStorageUnavailable
	}
	if m.requireConditionalStore {
		if _, ok := m.store.(ConditionalSnapshotStore); !ok {
			return nil, fmt.Errorf("%w: ConditionalSnapshotStore required", ErrStorageUnavailable)
		}
	}
	if nowMS <= 0 {
		nowMS = m.nowMS()
	}

	snap, err := m.loadVerifiedSnapshot(ctx, key)
	if err != nil {
		return nil, err
	}
	if err := m.state.ImportPartition(ctx, snap, nowMS); err != nil {
		return nil, err
	}
	return snap, nil
}

// ScheduleSave queues partition key for asynchronous debounced background snapshotting.
// Multiple ScheduleSave calls for the same partition within the debounce window are coalesced.
func (m *SnapshotManager) ScheduleSave(key PartitionKey) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.pending[key.HashTag()] = &pendingSave{key: key, attempts: 0}
	if !m.workerStarted {
		m.workerStarted = true
		m.wg.Add(1)
		go m.runWorker()
	}
	m.mu.Unlock()

	select {
	case m.notifyCh <- struct{}{}:
	default:
	}
}

func (m *SnapshotManager) retryDelay(attempt int) time.Duration {
	if m.retryBackoff <= 0 {
		return 0
	}
	shift := attempt
	if shift > 6 {
		shift = 6
	}
	d := m.retryBackoff << shift
	const maxBackoff = 2 * time.Second
	if d > maxBackoff {
		d = maxBackoff
	}
	return d
}

func (m *SnapshotManager) runWorker() {
	defer m.wg.Done()
	defer close(m.closeDone)

	finishOnClose := func() {
		m.mu.Lock()
		flushCtx := m.closeCtx
		m.mu.Unlock()
		if flushCtx == nil {
			flushCtx = context.Background()
		}
		err := m.flushPendingFinal(flushCtx)
		m.mu.Lock()
		m.closeErr = err
		m.mu.Unlock()
	}

	for {
		select {
		case <-m.stopCh:
			finishOnClose()
			return
		case <-m.notifyCh:
			timer := time.NewTimer(m.debounce)
			select {
			case <-m.stopCh:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				finishOnClose()
				return
			case <-timer.C:
				m.flushPendingAsync()
			}
		}
	}
}

func (m *SnapshotManager) drainPending() []*pendingSave {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.pending) == 0 {
		return nil
	}
	items := make([]*pendingSave, 0, len(m.pending))
	for tag, ps := range m.pending {
		items = append(items, ps)
		delete(m.pending, tag)
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].key.HashTag() < items[j].key.HashTag()
	})
	return items
}

func (m *SnapshotManager) requeueFailed(ps *pendingSave) {
	m.mu.Lock()
	tag := ps.key.HashTag()
	if existing, ok := m.pending[tag]; !ok {
		m.pending[tag] = ps
	} else if existing.attempts > ps.attempts {
		existing.attempts = ps.attempts
	}
	closed := m.closed
	m.mu.Unlock()

	if !closed {
		delay := m.retryDelay(ps.attempts)
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-m.stopCh:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return
			case <-timer.C:
			}
		}
		select {
		case m.notifyCh <- struct{}{}:
		default:
		}
	}
}

func (m *SnapshotManager) flushPendingAsync() {
	items := m.drainPending()
	for _, ps := range items {
		select {
		case <-m.stopCh:
			// Put remaining items back so finishOnClose flushes them with closeCtx.
			m.mu.Lock()
			if _, exists := m.pending[ps.key.HashTag()]; !exists {
				m.pending[ps.key.HashTag()] = ps
			}
			m.mu.Unlock()
			continue
		default:
		}
		if _, err := m.SavePartition(context.Background(), ps.key, m.nowMS()); err != nil {
			if m.onError != nil {
				m.onError(ps.key, err)
			}
			if ps.attempts < m.maxRetries {
				m.requeueFailed(&pendingSave{key: ps.key, attempts: ps.attempts + 1})
			} else {
				// Keep the failed partition pending so Close() retries/propagates failure
				// unless a newer successful save replaces it.
				m.mu.Lock()
				if _, exists := m.pending[ps.key.HashTag()]; !exists {
					m.pending[ps.key.HashTag()] = &pendingSave{key: ps.key, attempts: ps.attempts + 1}
				}
				m.mu.Unlock()
			}
		}
	}
}

func (m *SnapshotManager) flushPendingFinal(ctx context.Context) error {
	items := m.drainPending()
	var firstErr error
	for _, ps := range items {
		var saveErr error
		maxAttempts := m.maxRetries + 1
		if maxAttempts < 1 {
			maxAttempts = 1
		}
		for attempt := 0; attempt < maxAttempts; attempt++ {
			if err := ctx.Err(); err != nil {
				saveErr = err
				break
			}
			if _, err := m.SavePartition(ctx, ps.key, m.nowMS()); err != nil {
				saveErr = err
				if m.onError != nil {
					m.onError(ps.key, err)
				}
				if attempt+1 < maxAttempts {
					delay := m.retryDelay(attempt)
					if delay > 0 {
						timer := time.NewTimer(delay)
						select {
						case <-ctx.Done():
							if !timer.Stop() {
								select {
								case <-timer.C:
								default:
								}
							}
							saveErr = ctx.Err()
							attempt = maxAttempts // break retry loop
						case <-timer.C:
						}
					}
				}
			} else {
				saveErr = nil
				break
			}
		}
		if saveErr != nil && firstErr == nil {
			firstErr = saveErr
		}
	}
	return firstErr
}

// Close stops accepting new async saves, flushes any pending scheduled snapshots with
// bounded retries, and propagates any final flush error. Concurrent and repeated Close
// calls share the same completion signal and final error.
func (m *SnapshotManager) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	alreadyClosed := m.closed
	if !alreadyClosed {
		m.closed = true
		m.closeCtx = ctx
		started := m.workerStarted
		close(m.stopCh)
		if !started {
			m.mu.Unlock()
			err := m.flushPendingFinal(ctx)
			m.mu.Lock()
			m.closeErr = err
			close(m.closeDone)
			m.mu.Unlock()
			return err
		}
	}
	m.mu.Unlock()

	select {
	case <-m.closeDone:
		m.mu.Lock()
		err := m.closeErr
		m.mu.Unlock()
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
