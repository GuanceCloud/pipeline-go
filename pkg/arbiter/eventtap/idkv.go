// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package eventtap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
)

const (
	defaultEntityMode      = "idkv"
	defaultEntityRuleID    = "__entity_profiles__"
	defaultEntityNamespace = "entity:profile"
	defaultEntityOwner     = "eventtap-idkv"
	defaultEntityLeaseTTL  = 15 * time.Second

	defaultDispatcherOwner    = "eventtap-dispatcher"
	defaultDispatcherLeaseTTL = 30 * time.Second
	defaultDispatcherWorkers  = 4
	partitionLockStripes      = 256
)

var (
	// ErrEntityNotFound may be returned by custom EntityResolver implementations
	// when an entity profile is absent (Dispatcher treats both (nil, nil) and
	// ErrEntityNotFound as a normal cache miss without incrementing enrich errors).
	ErrEntityNotFound = errors.New("arbiter eventtap: entity profile not found")
)

// EntityProfile holds enriched IDKV entity identity, peer group membership,
// dynamic risk score, and arbitrary entity attributes.
type EntityProfile struct {
	EntityID    string         `json:"entity_id"`
	EntityType  string         `json:"entity_type"`
	PeerGroups  []string       `json:"peer_groups,omitempty"`
	RiskScore   float64        `json:"risk_score"`
	Attributes  map[string]any `json:"attributes,omitempty"`
	UpdatedAtMS int64          `json:"updated_at_ms,omitempty"`
}

// Clone returns a deep copy of EntityProfile safe for concurrent use.
func (p *EntityProfile) Clone() *EntityProfile {
	if p == nil {
		return nil
	}
	cp := *p
	if p.PeerGroups != nil {
		cp.PeerGroups = append([]string(nil), p.PeerGroups...)
	}
	if p.Attributes != nil {
		cp.Attributes = cloneAnyMap(p.Attributes, 0)
	}
	return &cp
}

// EntityResolver resolves IDKV entity profiles and risk scores for event enrichment.
// Implementations should return (nil, nil) or (nil, ErrEntityNotFound) when the entity
// has no stored profile, reserving non-nil errors for backend/validation failures.
type EntityResolver interface {
	Resolve(ctx context.Context, workspaceUUID, entityType, entityID string) (*EntityProfile, error)
}

type entityMapKey struct {
	workspaceUUID string
	entityType    string
	entityID      string
}

// MemoryEntityResolver is a thread-safe in-memory reference implementation of EntityResolver.
type MemoryEntityResolver struct {
	mu       sync.RWMutex
	profiles map[entityMapKey]*EntityProfile
	clock    execctx.Clock
}

var _ EntityResolver = (*MemoryEntityResolver)(nil)

// NewMemoryEntityResolver creates an empty thread-safe MemoryEntityResolver.
func NewMemoryEntityResolver() *MemoryEntityResolver {
	return &MemoryEntityResolver{
		profiles: make(map[entityMapKey]*EntityProfile),
		clock:    execctx.RealClock{},
	}
}

// SetClock sets a deterministic clock used to stamp UpdatedAtMS on writes.
func (r *MemoryEntityResolver) SetClock(clk execctx.Clock) {
	if clk == nil {
		return
	}
	r.mu.Lock()
	r.clock = clk
	r.mu.Unlock()
}

// Resolve looks up an EntityProfile by (workspaceUUID, entityType, entityID).
// Returns (nil, nil) if no profile exists.
func (r *MemoryEntityResolver) Resolve(ctx context.Context, workspaceUUID, entityType, entityID string) (*EntityProfile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if entityID == "" {
		return nil, nil
	}
	r.mu.RLock()
	p := r.profiles[entityMapKey{
		workspaceUUID: workspaceUUID,
		entityType:    entityType,
		entityID:      entityID,
	}]
	r.mu.RUnlock()
	if p == nil {
		return nil, nil
	}
	return p.Clone(), nil
}

// Upsert inserts or replaces an EntityProfile in memory.
func (r *MemoryEntityResolver) Upsert(workspaceUUID string, profile EntityProfile) error {
	if profile.EntityID == "" {
		return errors.New("eventtap memory entity resolver: entity_id must not be empty")
	}
	cp := profile.Clone()
	r.mu.Lock()
	if cp.UpdatedAtMS <= 0 && r.clock != nil {
		cp.UpdatedAtMS = r.clock.Now().UnixMilli()
	}
	r.profiles[entityMapKey{
		workspaceUUID: workspaceUUID,
		entityType:    cp.EntityType,
		entityID:      cp.EntityID,
	}] = cp
	r.mu.Unlock()
	return nil
}

// UpdateRiskScore updates (or initializes) an entity's RiskScore while preserving its PeerGroups and Attributes.
func (r *MemoryEntityResolver) UpdateRiskScore(workspaceUUID, entityType, entityID string, riskScore float64) error {
	if entityID == "" {
		return errors.New("eventtap memory entity resolver: entity_id must not be empty")
	}
	if math.IsNaN(riskScore) || math.IsInf(riskScore, 0) {
		return errors.New("eventtap memory entity resolver: risk_score must be finite")
	}
	k := entityMapKey{
		workspaceUUID: workspaceUUID,
		entityType:    entityType,
		entityID:      entityID,
	}
	r.mu.Lock()
	nowMS := int64(0)
	if r.clock != nil {
		nowMS = r.clock.Now().UnixMilli()
	}
	if cur, ok := r.profiles[k]; ok {
		next := cur.Clone()
		next.RiskScore = riskScore
		next.UpdatedAtMS = nowMS
		r.profiles[k] = next
	} else {
		r.profiles[k] = &EntityProfile{
			EntityID:    entityID,
			EntityType:  entityType,
			RiskScore:   riskScore,
			UpdatedAtMS: nowMS,
		}
	}
	r.mu.Unlock()
	return nil
}

// Delete removes an EntityProfile from memory.
func (r *MemoryEntityResolver) Delete(workspaceUUID, entityType, entityID string) {
	r.mu.Lock()
	delete(r.profiles, entityMapKey{
		workspaceUUID: workspaceUUID,
		entityType:    entityType,
		entityID:      entityID,
	})
	r.mu.Unlock()
}

// Len returns the number of stored EntityProfiles.
func (r *MemoryEntityResolver) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.profiles)
}

// EntityResolverOption configures a StateStoreEntityResolver.
type EntityResolverOption func(*StateStoreEntityResolver)

// WithEntityResolverClock attaches a deterministic clock for reads, writes, and TTL calculation.
func WithEntityResolverClock(clock execctx.Clock) EntityResolverOption {
	return func(r *StateStoreEntityResolver) {
		if clock != nil {
			r.clock = clock
		}
	}
}

// WithEntityResolverNamespace overrides the state namespace (defaults to "entity:profile").
func WithEntityResolverNamespace(ns string) EntityResolverOption {
	return func(r *StateStoreEntityResolver) {
		if ns != "" {
			r.namespace = ns
		}
	}
}

// WithEntityResolverPartitionMeta overrides the Mode, RuleID, and StateEpoch used for StateStore partitions.
func WithEntityResolverPartitionMeta(mode, ruleID string, stateEpoch uint64) EntityResolverOption {
	return func(r *StateStoreEntityResolver) {
		if mode != "" {
			r.mode = mode
		}
		if ruleID != "" {
			r.ruleID = ruleID
		}
		if stateEpoch > 0 {
			r.stateEpoch = stateEpoch
		}
	}
}

// WithEntityResolverOwner sets the lease owner name used during StateStore commits.
func WithEntityResolverOwner(owner string) EntityResolverOption {
	return func(r *StateStoreEntityResolver) {
		if owner != "" {
			r.owner = owner
		}
	}
}

// WithEntityResolverLeaseTTL configures lease duration for StateStore entity profile mutations.
func WithEntityResolverLeaseTTL(ttl time.Duration) EntityResolverOption {
	return func(r *StateStoreEntityResolver) {
		if ttl > 0 {
			r.leaseTTL = ttl
		}
	}
}

// WithEntityResolverTTL configures optional expiration mode and duration for stored entity profiles.
func WithEntityResolverTTL(mode state.TTLMode, ttl time.Duration) EntityResolverOption {
	return func(r *StateStoreEntityResolver) {
		r.ttlMode = mode
		if ttl > 0 {
			r.ttlMS = ttl.Milliseconds()
		} else {
			r.ttlMS = 0
		}
	}
}

// StateStoreEntityResolver persists and resolves IDKV EntityProfiles directly in Arbiter's
// pluggable state.StateStore (MemoryStore or RedisStore) with zero additional infrastructure.
type StateStoreEntityResolver struct {
	store      state.StateStore
	clock      execctx.Clock
	mode       string
	ruleID     string
	stateEpoch uint64
	namespace  string
	owner      string
	leaseTTL   time.Duration
	ttlMode    state.TTLMode
	ttlMS      int64

	writeSeq atomic.Uint64
	stripes  [partitionLockStripes]sync.Mutex
}

var _ EntityResolver = (*StateStoreEntityResolver)(nil)

// NewStateStoreEntityResolver creates an EntityResolver backed by store (RedisStore or MemoryStore).
func NewStateStoreEntityResolver(store state.StateStore, opts ...EntityResolverOption) *StateStoreEntityResolver {
	r := &StateStoreEntityResolver{
		store:      store,
		clock:      execctx.RealClock{},
		mode:       defaultEntityMode,
		ruleID:     defaultEntityRuleID,
		stateEpoch: 1,
		namespace:  defaultEntityNamespace,
		owner:      defaultEntityOwner,
		leaseTTL:   defaultEntityLeaseTTL,
		ttlMode:    state.TTLNone,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

func (r *StateStoreEntityResolver) partitionKey(workspaceUUID, entityType string) state.PartitionKey {
	pk := entityType
	if pk == "" {
		pk = "__default__"
	}
	return state.PartitionKey{
		WorkspaceUUID: workspaceUUID,
		Mode:          r.mode,
		RuleID:        r.ruleID,
		PartitionKey:  pk,
		StateEpoch:    r.stateEpoch,
	}
}

func entityStateKey(entityType, entityID string) string {
	return entityType + ":" + entityID
}

func (r *StateStoreEntityResolver) stripeFor(part state.PartitionKey) *sync.Mutex {
	return &r.stripes[stripeIndex(part.HashTag())]
}

// Resolve reads an EntityProfile from the backing StateStore.
// Returns (nil, nil) if the entity profile does not exist or has expired.
func (r *StateStoreEntityResolver) Resolve(ctx context.Context, workspaceUUID, entityType, entityID string) (*EntityProfile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.store == nil {
		return nil, state.ErrStorageUnavailable
	}
	if entityID == "" {
		return nil, nil
	}
	part := r.partitionKey(workspaceUUID, entityType)
	nowMS := r.clock.Now().UnixMilli()
	rec, err := r.store.Get(ctx, part, r.namespace, entityStateKey(entityType, entityID), nowMS)
	if err != nil {
		if errors.Is(err, state.ErrKeyNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if rec == nil || rec.IsExpired(nowMS) {
		return nil, nil
	}
	var profile EntityProfile
	dec := json.NewDecoder(bytes.NewReader(rec.Value))
	dec.UseNumber()
	if err := dec.Decode(&profile); err != nil {
		return nil, fmt.Errorf("eventtap state entity resolver decode %q: %w", entityID, err)
	}
	if profile.Attributes != nil {
		profile.Attributes = normalizePlatypusMap(profile.Attributes)
	}
	return &profile, nil
}

// Upsert atomically persists an EntityProfile into StateStore using a fenced partition commit.
func (r *StateStoreEntityResolver) Upsert(ctx context.Context, workspaceUUID string, profile EntityProfile) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.store == nil {
		return state.ErrStorageUnavailable
	}
	if profile.EntityID == "" {
		return errors.New("eventtap state entity resolver: entity_id must not be empty")
	}
	if math.IsNaN(profile.RiskScore) || math.IsInf(profile.RiskScore, 0) {
		return errors.New("eventtap state entity resolver: risk_score must be finite")
	}

	cp := profile.Clone()
	nowMS := r.clock.Now().UnixMilli()
	if cp.UpdatedAtMS <= 0 {
		cp.UpdatedAtMS = nowMS
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		return fmt.Errorf("eventtap state entity resolver marshal: %w", err)
	}

	part := r.partitionKey(workspaceUUID, cp.EntityType)
	mu := r.stripeFor(part)
	mu.Lock()
	defer mu.Unlock()

	return r.commitMutationLocked(ctx, part, nowMS, state.Mutation{
		Kind:      state.OpPut,
		Namespace: r.namespace,
		Key:       entityStateKey(cp.EntityType, cp.EntityID),
		Value:     raw,
		ValueType: "entity_profile",
		TTLMode:   r.ttlMode,
		TTLMS:     r.ttlMS,
	})
}

// UpdateRiskScore atomically reads the current EntityProfile (if any), updates its RiskScore,
// and commits it back to StateStore while preserving PeerGroups and Attributes.
func (r *StateStoreEntityResolver) UpdateRiskScore(ctx context.Context, workspaceUUID, entityType, entityID string, riskScore float64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.store == nil {
		return state.ErrStorageUnavailable
	}
	if entityID == "" {
		return errors.New("eventtap state entity resolver: entity_id must not be empty")
	}
	if math.IsNaN(riskScore) || math.IsInf(riskScore, 0) {
		return errors.New("eventtap state entity resolver: risk_score must be finite")
	}

	part := r.partitionKey(workspaceUUID, entityType)
	mu := r.stripeFor(part)
	mu.Lock()
	defer mu.Unlock()

	nowMS := r.clock.Now().UnixMilli()
	lease, err := r.store.AcquireLease(ctx, part, r.owner, r.leaseTTL, nowMS)
	if err != nil {
		return err
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = r.store.ReleaseLease(releaseCtx, lease)
	}()

	sk := entityStateKey(entityType, entityID)

	var profile EntityProfile
	var hasExpected bool
	var expectedVer uint64

	rec, err := r.store.Get(ctx, part, r.namespace, sk, nowMS)
	if err != nil {
		if !errors.Is(err, state.ErrKeyNotFound) {
			return err
		}
		profile = EntityProfile{
			EntityID:   entityID,
			EntityType: entityType,
		}
	} else if rec != nil && !rec.IsExpired(nowMS) {
		dec := json.NewDecoder(bytes.NewReader(rec.Value))
		dec.UseNumber()
		if err := dec.Decode(&profile); err != nil {
			return fmt.Errorf("eventtap state entity resolver decode %q: %w", entityID, err)
		}
		if profile.Attributes != nil {
			profile.Attributes = normalizePlatypusMap(profile.Attributes)
		}
		hasExpected = true
		expectedVer = rec.Version
	} else {
		profile = EntityProfile{
			EntityID:   entityID,
			EntityType: entityType,
		}
	}

	profile.RiskScore = riskScore
	profile.UpdatedAtMS = nowMS

	raw, err := json.Marshal(&profile)
	if err != nil {
		return fmt.Errorf("eventtap state entity resolver marshal: %w", err)
	}

	mut := state.Mutation{
		Kind:      state.OpPut,
		Namespace: r.namespace,
		Key:       sk,
		Value:     raw,
		ValueType: "entity_profile",
		TTLMode:   r.ttlMode,
		TTLMS:     r.ttlMS,
	}
	if hasExpected {
		mut.Kind = state.OpCAS
		mut.ExpectedVersion = expectedVer
		mut.HasExpectedVersion = true
	}
	seq := r.writeSeq.Add(1)
	execID := fmt.Sprintf("idkv:%s:%d:%d", r.owner, nowMS, seq)
	_, err = r.store.Commit(ctx, state.CommitRequest{
		Lease:       lease,
		ExecutionID: execID,
		Mutations:   []state.Mutation{mut},
		NowMS:       nowMS,
	})
	return err
}

// Delete removes an EntityProfile from StateStore via a fenced commit.
func (r *StateStoreEntityResolver) Delete(ctx context.Context, workspaceUUID, entityType, entityID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.store == nil {
		return state.ErrStorageUnavailable
	}
	if entityID == "" {
		return nil
	}
	part := r.partitionKey(workspaceUUID, entityType)
	mu := r.stripeFor(part)
	mu.Lock()
	defer mu.Unlock()

	nowMS := r.clock.Now().UnixMilli()
	return r.commitMutationLocked(ctx, part, nowMS, state.Mutation{
		Kind:      state.OpDelete,
		Namespace: r.namespace,
		Key:       entityStateKey(entityType, entityID),
	})
}

func (r *StateStoreEntityResolver) commitMutationLocked(ctx context.Context, part state.PartitionKey, nowMS int64, mut state.Mutation) error {
	lease, err := r.store.AcquireLease(ctx, part, r.owner, r.leaseTTL, nowMS)
	if err != nil {
		return err
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = r.store.ReleaseLease(releaseCtx, lease)
	}()

	seq := r.writeSeq.Add(1)
	execID := fmt.Sprintf("idkv:%s:%d:%d", r.owner, nowMS, seq)
	_, err = r.store.Commit(ctx, state.CommitRequest{
		Lease:       lease,
		ExecutionID: execID,
		Mutations:   []state.Mutation{mut},
		NowMS:       nowMS,
	})
	return err
}

var anonymousExecSeq atomic.Uint64

// BuildExecContext builds an *execctx.Context populated with event metadata,
// IDKV EntityProfile enrichment (EntityID, PeerGroups, risk score, attributes),
// normalized Platypus-safe Input, and ProfileDetect (unless overridden by sub/contract),
// ready to pass directly into session.New and arbiter.Run.
func BuildExecContext(ev Event, sub Subscription, profile *EntityProfile, clock execctx.Clock) *execctx.Context {
	if clock == nil {
		clock = execctx.RealClock{}
	}
	nowMS := clock.Now().UnixMilli()

	ws := ev.WorkspaceUUID
	if ws == "" {
		ws = sub.WorkspaceUUID
	}
	mode := sub.Mode
	if mode == "" {
		mode = "siem"
	}
	ruleID := sub.RuleID
	if ruleID == "" {
		if sub.Contract != nil && sub.Contract.ID != "" {
			ruleID = sub.Contract.ID
		} else {
			ruleID = sub.ID
		}
	}
	ruleVer := sub.RuleVersion
	if ruleVer == 0 && sub.Contract != nil {
		ruleVer = sub.Contract.Version
	}
	stateEpoch := sub.StateEpoch
	if stateEpoch == 0 {
		if sub.Contract != nil && sub.Contract.StateEpoch > 0 {
			stateEpoch = sub.Contract.StateEpoch
		} else {
			stateEpoch = 1
		}
	}

	prof := sub.Profile
	if prof == "" {
		if sub.Contract != nil && sub.Contract.Execution.Profile != "" {
			prof = sub.Contract.Execution.Profile
		} else {
			prof = execctx.ProfileDetect
		}
	}

	partKey := ResolvePartitionKey(ev, sub)

	eventTimeMS := ev.EventTimeMS
	if eventTimeMS <= 0 {
		if ev.IngestTimeMS > 0 {
			eventTimeMS = ev.IngestTimeMS
		} else {
			eventTimeMS = nowMS
		}
	}

	entityType := ev.EntityType
	entityID := ev.EntityID
	var peerGroups []string
	if profile != nil {
		if entityType == "" {
			entityType = profile.EntityType
		}
		if entityID == "" {
			entityID = profile.EntityID
		}
		if len(profile.PeerGroups) > 0 {
			peerGroups = append([]string(nil), profile.PeerGroups...)
		}
	}

	execID, dedupKey := buildExecutionIdentity(ws, ruleID, partKey, stateEpoch, ev.EventID, nowMS)

	input := make(map[string]any, len(ev.Tags)+len(ev.Fields)+10)
	// Flatten tags first, then fields (so typed fields win over string tags and
	// contract window group_by/dedup_by lookups work directly on top-level Input).
	tagsMap := make(map[string]any, len(ev.Tags))
	for k, v := range ev.Tags {
		tagsMap[k] = v
		input[k] = v
	}
	fieldsMap := make(map[string]any, len(ev.Fields))
	for k, v := range ev.Fields {
		nv := normalizePlatypusValue(v)
		fieldsMap[k] = nv
		input[k] = nv
	}

	input["event_id"] = ev.EventID
	input["source"] = ev.Source
	input["event_time_ms"] = eventTimeMS
	input["ingest_time_ms"] = ev.IngestTimeMS
	input["subscription_id"] = sub.ID
	input["tags"] = tagsMap
	input["fields"] = fieldsMap

	if profile != nil {
		peerAny := make([]any, len(profile.PeerGroups))
		for i, pg := range profile.PeerGroups {
			peerAny[i] = pg
		}
		attrs := normalizePlatypusMap(profile.Attributes)
		input["entity"] = map[string]any{
			"entity_id":     entityID,
			"entity_type":   entityType,
			"peer_groups":   peerAny,
			"risk_score":    profile.RiskScore,
			"attributes":    attrs,
			"updated_at_ms": profile.UpdatedAtMS,
		}
		input["entity_risk_score"] = profile.RiskScore
		input["entity_attributes"] = cloneAnyMap(attrs, 0)
	}

	return &execctx.Context{
		WorkspaceUUID:    ws,
		Mode:             mode,
		RuleID:           ruleID,
		RuleVersion:      ruleVer,
		StateEpoch:       stateEpoch,
		TenantEpoch:      sub.TenantEpoch,
		PartitionKey:     partKey,
		ExecutionID:      execID,
		DedupKey:         dedupKey,
		Profile:          prof,
		SideEffectPolicy: execctx.DefaultSideEffectPolicy(prof),
		Window: execctx.TimeWindow{
			StartMS: eventTimeMS,
			EndMS:   eventTimeMS,
		},
		WatermarkMS: eventTimeMS,
		EntityType:  entityType,
		EntityID:    entityID,
		PeerGroups:  peerGroups,
		EventID:     ev.EventID,
		EventTimeMS: eventTimeMS,
		Input:       input,
		Clock:       clock,
	}
}

func buildExecutionIdentity(ws, ruleID, partKey string, stateEpoch uint64, eventID string, nowMS int64) (execID, dedupKey string) {
	if eventID != "" {
		h := sha256.New()
		_, _ = fmt.Fprintf(h, "%d:%s|%d:%s|%d:%s|%d|%d:%s",
			len(ws), ws, len(ruleID), ruleID, len(partKey), partKey, stateEpoch, len(eventID), eventID)
		digest := hex.EncodeToString(h.Sum(nil))[:24]
		return "tap_" + digest, "evt_" + digest
	}
	seq := anonymousExecSeq.Add(1)
	return fmt.Sprintf("tap_%d_%d", nowMS, seq), ""
}

// SubmitOutcome describes the per-subscription intake outcome of Dispatcher.Submit.
type SubmitOutcome string

const (
	SubmitAccepted            SubmitOutcome = "accepted"
	SubmitFilteredOut         SubmitOutcome = "filtered_out"
	SubmitDedupDropped        SubmitOutcome = "dedup_dropped"
	SubmitLateDropped         SubmitOutcome = "late_dropped"
	SubmitBackpressureDropped SubmitOutcome = "backpressure_dropped"
	SubmitClosed              SubmitOutcome = "closed"
)

// SubscriptionSubmitResult reports intake routing status for a single matched subscription.
type SubscriptionSubmitResult struct {
	SubscriptionID string         `json:"subscription_id"`
	Outcome        SubmitOutcome  `json:"outcome"`
	Lateness       LatenessStatus `json:"lateness,omitempty"`
	WatermarkMS    int64          `json:"watermark_ms,omitempty"`
	Err            error          `json:"-"`
}

// SubmitResult summarizes the pre-filter, dedup, watermark, and queue intake outcome for an Event.
type SubmitResult struct {
	EventID             string                     `json:"event_id"`
	Matched             int                        `json:"matched"`
	Accepted            int                        `json:"accepted"`
	DedupDropped        int                        `json:"dedup_dropped"`
	LateDropped         int                        `json:"late_dropped"`
	BackpressureDropped int                        `json:"backpressure_dropped"`
	FilteredOut         bool                       `json:"filtered_out"`
	Subscriptions       []SubscriptionSubmitResult `json:"subscriptions,omitempty"`
}

// DispatchResult reports the complete execution and atomic commit outcome for one matched event-rule dispatch.
type DispatchResult struct {
	EventID        string                 `json:"event_id"`
	SubscriptionID string                 `json:"subscription_id"`
	RuleID         string                 `json:"rule_id"`
	ExecutionID    string                 `json:"execution_id"`
	Partition      state.PartitionKey     `json:"partition"`
	Lateness       LatenessStatus         `json:"lateness,omitempty"`
	WatermarkMS    int64                  `json:"watermark_ms"`
	EntityProfile  *EntityProfile         `json:"entity_profile,omitempty"`
	Outcome        *session.CommitOutcome `json:"outcome,omitempty"`
	EnrichErr      error                  `json:"-"`
	Err            error                  `json:"-"`
}

// DispatcherConfig configures an end-to-end event-driven Arbiter Dispatcher.
type DispatcherConfig struct {
	Store                state.StateStore
	EntityResolver       EntityResolver
	ProgramCache         *arbiter.ProgramCache
	Clock                execctx.Clock
	Owner                string
	LeaseTTL             time.Duration
	WorkerCount          int
	QueueCapacity        int
	BackpressurePolicy   BackpressurePolicy
	EnqueueTimeout       time.Duration
	DedupCapacity        int
	DedupTTL             time.Duration
	AllowedLatenessMS    int64
	DisableDedup         bool
	DisableWatermark     bool
	RequireReadySentinel bool
	StrictEntityEnrich   bool
	SessionOptions       []session.SessionOption
	ArbiterOptions       []arbiter.Opt
	OnResult             func(DispatchResult)
}

type dispatchTask struct {
	event       Event
	sub         *CompiledSubscription
	partition   state.PartitionKey
	wmPartKey   string
	lateness    LatenessStatus
	watermarkMS int64
}

type ctxCancelSignal struct {
	ctx context.Context
}

func (s ctxCancelSignal) ExitSignal() bool {
	return s.ctx != nil && s.ctx.Err() != nil
}

// Dispatcher connects pre-filter routing, event-ID deduplication, late-data watermark
// gating, bounded backpressure queueing, IDKV entity enrichment, and atomic
// DecisionSession + arbiter.Run execution.
type Dispatcher struct {
	router               *Router
	dedup                *EventDeduplicator
	watermark            *WatermarkGuard
	queue                *BackpressureQueue[dispatchTask]
	store                state.StateStore
	entityResolver       EntityResolver
	programCache         *arbiter.ProgramCache
	clock                execctx.Clock
	owner                string
	leaseTTL             time.Duration
	workerCount          int
	requireReadySentinel bool
	strictEntityEnrich   bool
	sessionOpts          []session.SessionOption
	arbiterOpts          []arbiter.Opt
	onResult             func(DispatchResult)

	stats   atomicStats
	stripes [partitionLockStripes]sync.Mutex

	lifecycleMu  sync.Mutex
	started      bool
	closed       bool
	workerCtx    context.Context
	workerCancel context.CancelFunc
	workersWG    sync.WaitGroup
}

// NewDispatcher constructs an end-to-end event tap Dispatcher.
func NewDispatcher(cfg DispatcherConfig) (*Dispatcher, error) {
	if cfg.BackpressurePolicy != "" && !cfg.BackpressurePolicy.Valid() {
		return nil, fmt.Errorf("eventtap dispatcher: invalid backpressure policy %q", cfg.BackpressurePolicy)
	}
	if cfg.AllowedLatenessMS < 0 {
		return nil, errors.New("eventtap dispatcher: allowed_lateness_ms must be >= 0")
	}

	clk := cfg.Clock
	if clk == nil {
		clk = execctx.RealClock{}
	}
	st := cfg.Store
	if st == nil {
		st = state.NewMemoryStore(state.WithClock(clk))
	}
	cache := cfg.ProgramCache
	if cache == nil {
		cache = arbiter.NewProgramCache(256)
	}
	owner := cfg.Owner
	if owner == "" {
		owner = defaultDispatcherOwner
	}
	leaseTTL := cfg.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = defaultDispatcherLeaseTTL
	}
	workers := cfg.WorkerCount
	if workers <= 0 {
		workers = defaultDispatcherWorkers
	}
	policy := cfg.BackpressurePolicy
	if policy == "" {
		policy = BackpressureDrop
	}

	var dedup *EventDeduplicator
	if !cfg.DisableDedup {
		dedupTTL := cfg.DedupTTL
		if dedupTTL == 0 {
			dedupTTL = defaultDedupTTL
		}
		dedup = NewEventDeduplicator(DedupConfig{
			Capacity: cfg.DedupCapacity,
			TTL:      dedupTTL,
			Clock:    clk,
		})
	}

	var wm *WatermarkGuard
	if !cfg.DisableWatermark {
		wm = NewWatermarkGuard(cfg.AllowedLatenessMS, WithWatermarkClock(clk))
	}

	q := NewBackpressureQueue[dispatchTask](QueueConfig{
		Capacity:       cfg.QueueCapacity,
		Policy:         policy,
		EnqueueTimeout: cfg.EnqueueTimeout,
	})

	return &Dispatcher{
		router:               NewRouter(),
		dedup:                dedup,
		watermark:            wm,
		queue:                q,
		store:                st,
		entityResolver:       cfg.EntityResolver,
		programCache:         cache,
		clock:                clk,
		owner:                owner,
		leaseTTL:             leaseTTL,
		workerCount:          workers,
		requireReadySentinel: cfg.RequireReadySentinel,
		strictEntityEnrich:   cfg.StrictEntityEnrich,
		sessionOpts:          append([]session.SessionOption(nil), cfg.SessionOptions...),
		arbiterOpts:          append([]arbiter.Opt(nil), cfg.ArbiterOptions...),
		onResult:             cfg.OnResult,
	}, nil
}

// RegisterSubscription validates and registers an executable subscription in the Dispatcher.
func (d *Dispatcher) RegisterSubscription(sub Subscription) error {
	if strings.TrimSpace(sub.Script) == "" {
		return fmt.Errorf("eventtap dispatcher: subscription %q script must not be empty", sub.ID)
	}
	return d.router.Register(sub)
}

// UnregisterSubscription removes a subscription by ID.
func (d *Dispatcher) UnregisterSubscription(subID string) bool {
	return d.router.Unregister(subID)
}

// ReplaceSubscriptions atomically replaces all active subscriptions.
func (d *Dispatcher) ReplaceSubscriptions(subs []Subscription) error {
	for _, sub := range subs {
		if strings.TrimSpace(sub.Script) == "" {
			return fmt.Errorf("eventtap dispatcher: subscription %q script must not be empty", sub.ID)
		}
	}
	return d.router.ReplaceAll(subs)
}

// Router returns the underlying pre-filter Router.
func (d *Dispatcher) Router() *Router { return d.router }

// Watermark returns the Dispatcher's per-partition WatermarkGuard (nil if disabled).
func (d *Dispatcher) Watermark() *WatermarkGuard { return d.watermark }

// Deduplicator returns the Dispatcher's EventDeduplicator (nil if disabled).
func (d *Dispatcher) Deduplicator() *EventDeduplicator { return d.dedup }

// RestoreCheckpoint initializes the Dispatcher's WatermarkGuard from a previously persisted checkpoint.
func (d *Dispatcher) RestoreCheckpoint(part state.PartitionKey, watermarkMS int64, cursor string) {
	if d.watermark == nil {
		return
	}
	d.watermark.RestoreCheckpoint(PartitionCheckpoint{
		PartitionKey:         part.HashTag(),
		WatermarkMS:          watermarkMS,
		Cursor:               cursor,
		CommittedWatermarkMS: watermarkMS,
		CommittedCursor:      cursor,
	})
}

// Stats returns a lock-free snapshot of pipeline and execution metrics.
func (d *Dispatcher) Stats() Stats {
	return d.stats.snapshot(d.queue.Len(), d.queue.Cap())
}

// Start launches the background worker pool draining the bounded backpressure queue.
// Calling Start multiple times is a safe no-op.
func (d *Dispatcher) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	d.lifecycleMu.Lock()
	if d.started || d.closed {
		d.lifecycleMu.Unlock()
		return
	}
	d.started = true
	d.workerCtx, d.workerCancel = context.WithCancel(ctx)
	wctx := d.workerCtx
	d.workersWG.Add(d.workerCount)
	d.lifecycleMu.Unlock()

	for i := 0; i < d.workerCount; i++ {
		go func() {
			defer d.workersWG.Done()
			for task := range d.queue.Chan() {
				res := d.executeTask(wctx, task)
				if d.onResult != nil {
					d.onResult(res)
				}
			}
		}()
	}
}

// Close stops accepting new events, drains all buffered items, and waits for all workers to finish.
func (d *Dispatcher) Close() {
	d.lifecycleMu.Lock()
	d.closed = true
	cancel := d.workerCancel
	d.lifecycleMu.Unlock()

	d.queue.Close()
	d.workersWG.Wait()
	if cancel != nil {
		cancel()
	}
}

// Shutdown closes intake and waits for buffered items to finish draining up to ctx.Done().
// If ctx expires before workers finish, in-flight executions are canceled and discarded cleanly.
func (d *Dispatcher) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	d.lifecycleMu.Lock()
	d.closed = true
	cancel := d.workerCancel
	d.lifecycleMu.Unlock()

	d.queue.Close()

	done := make(chan struct{})
	go func() {
		d.workersWG.Wait()
		close(done)
	}()

	select {
	case <-done:
		if cancel != nil {
			cancel()
		}
		return nil
	case <-ctx.Done():
		if cancel != nil {
			cancel()
		}
		<-done
		return ctx.Err()
	}
}

// Submit runs ev through the zero-VM pre-filter router, event-ID deduplicator,
// per-partition watermark guard, and bounded backpressure queue for asynchronous execution.
func (d *Dispatcher) Submit(ctx context.Context, ev Event) (SubmitResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if d.queue.Closed() {
		return SubmitResult{EventID: ev.EventID}, ErrQueueClosed
	}

	d.stats.received.Add(1)
	matched := d.router.Match(ev)
	if len(matched) == 0 {
		d.stats.filteredOut.Add(1)
		return SubmitResult{
			EventID:     ev.EventID,
			FilteredOut: true,
		}, nil
	}

	nowMS := d.clock.Now().UnixMilli()
	eventTimeMS := effectiveEventTimeMS(ev, nowMS)
	evCopy := ev.Clone()

	res := SubmitResult{
		EventID:       ev.EventID,
		Matched:       len(matched),
		Subscriptions: make([]SubscriptionSubmitResult, 0, len(matched)),
	}
	var errs []error

	for _, cs := range matched {
		d.stats.matched.Add(1)
		subID := cs.Subscription.ID
		part := PartitionKeyFor(evCopy, cs.Subscription)
		wmPartKey := part.HashTag()
		dedupKey := eventDedupKey(part.WorkspaceUUID, subID, evCopy.EventID)

		// 1. Atomic event-ID dedup claim (rolled back if late-dropped or backpressure-dropped).
		claimedDedup := false
		if d.dedup != nil && evCopy.EventID != "" {
			if !d.dedup.Record(dedupKey, nowMS) {
				d.stats.dedupDropped.Add(1)
				res.DedupDropped++
				res.Subscriptions = append(res.Subscriptions, SubscriptionSubmitResult{
					SubscriptionID: subID,
					Outcome:        SubmitDedupDropped,
				})
				continue
			}
			claimedDedup = true
		}

		// 2. Peek watermark/lateness before enqueue so backpressure-dropped events
		// never prematurely advance the partition watermark.
		lateness := LatenessOnTime
		watermarkMS := eventTimeMS
		latOverride := int64(-1)
		if cs.HasCustomLateness {
			latOverride = cs.EffectiveLatenessMS
		}
		if d.watermark != nil {
			chk := d.watermark.CheckWithLateness(wmPartKey, eventTimeMS, latOverride)
			if chk.Status == LatenessLateDropped {
				// Record late-drop metric (does not move watermark) and release dedup claim.
				dec := d.watermark.RecordLateDropped(wmPartKey, eventTimeMS, latOverride)
				if claimedDedup {
					d.dedup.Remove(dedupKey)
				}
				d.stats.lateDropped.Add(1)
				res.LateDropped++
				res.Subscriptions = append(res.Subscriptions, SubscriptionSubmitResult{
					SubscriptionID: subID,
					Outcome:        SubmitLateDropped,
					Lateness:       dec.Status,
					WatermarkMS:    dec.WatermarkMS,
				})
				continue
			}
			lateness = chk.Status
			watermarkMS = chk.WatermarkMS
		}

		// 3. Enqueue onto bounded backpressure dispatch queue.
		task := dispatchTask{
			event:       evCopy,
			sub:         cs,
			partition:   part,
			wmPartKey:   wmPartKey,
			lateness:    lateness,
			watermarkMS: watermarkMS,
		}
		enqueued, qErr := d.queue.Enqueue(ctx, task)
		if !enqueued {
			if claimedDedup {
				d.dedup.Remove(dedupKey)
			}
			outcome := SubmitBackpressureDropped
			if errors.Is(qErr, ErrQueueClosed) {
				outcome = SubmitClosed
			} else {
				d.stats.backpressureDropped.Add(1)
				res.BackpressureDropped++
			}
			if qErr != nil {
				errs = append(errs, qErr)
			}
			res.Subscriptions = append(res.Subscriptions, SubscriptionSubmitResult{
				SubscriptionID: subID,
				Outcome:        outcome,
				Err:            qErr,
			})
			continue
		}

		// 4. Enqueue succeeded: advance observed watermark & record accepted lateness metrics.
		if d.watermark != nil {
			dec := d.watermark.RecordAccepted(wmPartKey, eventTimeMS, evCopy.Cursor, latOverride)
			lateness = dec.Status
			watermarkMS = dec.WatermarkMS
			if dec.Status == LatenessLateAccepted {
				d.stats.lateAccepted.Add(1)
			}
		}

		res.Accepted++
		res.Subscriptions = append(res.Subscriptions, SubscriptionSubmitResult{
			SubscriptionID: subID,
			Outcome:        SubmitAccepted,
			Lateness:       lateness,
			WatermarkMS:    watermarkMS,
		})
	}

	return res, errors.Join(errs...)
}

// ProcessSync synchronously executes an Event through pre-filtering, dedup, watermark
// guard, IDKV entity enrichment, arbiter.Run, and atomic DecisionSession commit.
func (d *Dispatcher) ProcessSync(ctx context.Context, ev Event) ([]DispatchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	d.stats.received.Add(1)
	matched := d.router.Match(ev)
	if len(matched) == 0 {
		d.stats.filteredOut.Add(1)
		return nil, nil
	}

	nowMS := d.clock.Now().UnixMilli()
	eventTimeMS := effectiveEventTimeMS(ev, nowMS)
	evCopy := ev.Clone()

	results := make([]DispatchResult, 0, len(matched))
	var errs []error

	for _, cs := range matched {
		d.stats.matched.Add(1)
		subID := cs.Subscription.ID
		part := PartitionKeyFor(evCopy, cs.Subscription)
		wmPartKey := part.HashTag()
		dedupKey := eventDedupKey(part.WorkspaceUUID, subID, evCopy.EventID)

		claimedDedup := false
		if d.dedup != nil && evCopy.EventID != "" {
			if !d.dedup.Record(dedupKey, nowMS) {
				d.stats.dedupDropped.Add(1)
				continue
			}
			claimedDedup = true
		}

		lateness := LatenessOnTime
		watermarkMS := eventTimeMS
		latOverride := int64(-1)
		if cs.HasCustomLateness {
			latOverride = cs.EffectiveLatenessMS
		}
		if d.watermark != nil {
			dec := d.watermark.ObserveWithLateness(wmPartKey, eventTimeMS, evCopy.Cursor, latOverride)
			lateness = dec.Status
			watermarkMS = dec.WatermarkMS
			if dec.Status == LatenessLateDropped {
				if claimedDedup {
					d.dedup.Remove(dedupKey)
				}
				d.stats.lateDropped.Add(1)
				continue
			}
			if dec.Status == LatenessLateAccepted {
				d.stats.lateAccepted.Add(1)
			}
		}

		res := d.executeTask(ctx, dispatchTask{
			event:       evCopy,
			sub:         cs,
			partition:   part,
			wmPartKey:   wmPartKey,
			lateness:    lateness,
			watermarkMS: watermarkMS,
		})
		if d.onResult != nil {
			d.onResult(res)
		}
		results = append(results, res)
		if res.Err != nil {
			errs = append(errs, res.Err)
		}
	}

	return results, errors.Join(errs...)
}

func (d *Dispatcher) executeTask(ctx context.Context, task dispatchTask) DispatchResult {
	sub := task.sub.Subscription
	res := DispatchResult{
		EventID:        task.event.EventID,
		SubscriptionID: sub.ID,
		RuleID:         sub.RuleID,
		Partition:      task.partition,
		Lateness:       task.lateness,
		WatermarkMS:    task.watermarkMS,
	}

	if err := ctx.Err(); err != nil {
		d.stats.failed.Add(1)
		res.Err = err
		return res
	}

	// 1. Optional IDKV entity profile enrichment.
	var profile *EntityProfile
	if d.entityResolver != nil && !sub.DisableEntityEnrich && task.event.EntityID != "" {
		p, err := d.entityResolver.Resolve(ctx, task.partition.WorkspaceUUID, task.event.EntityType, task.event.EntityID)
		if err != nil && !errors.Is(err, ErrEntityNotFound) {
			d.stats.entityEnrichErrors.Add(1)
			res.EnrichErr = err
			if d.strictEntityEnrich {
				d.stats.failed.Add(1)
				res.Err = fmt.Errorf("eventtap entity enrich %q: %w", task.event.EntityID, err)
				return res
			}
		} else if p != nil {
			d.stats.entityEnriched.Add(1)
			profile = p
			res.EntityProfile = p.Clone()
		}
	}

	// 2. Build execution context ready for DecisionSession + arbiter.Run.
	ec := BuildExecContext(task.event, sub, profile, d.clock)
	ec.WatermarkMS = task.watermarkMS
	res.ExecutionID = ec.ExecutionID

	// 3. Serialize per-partition execution to avoid local lease contention across workers.
	part := state.PartitionKeyFromContext(ec)
	res.Partition = part
	if ec.Profile == execctx.ProfileDetect {
		mu := &d.stripes[stripeIndex(part.HashTag())]
		mu.Lock()
		defer mu.Unlock()
	}

	// 4. Acquire fenced partition lease for production detect commits.
	var lease *state.Lease
	if ec.Profile == execctx.ProfileDetect {
		var err error
		lease, err = d.store.AcquireLease(ctx, part, d.owner, d.leaseTTL, ec.NowMS())
		if err != nil {
			d.stats.failed.Add(1)
			res.Err = fmt.Errorf("eventtap acquire lease %s: %w", part.HashTag(), err)
			return res
		}
		defer func() {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			_ = d.store.ReleaseLease(releaseCtx, lease)
		}()
		// Ensure session sees at least the store's durable watermark.
		if lease.WatermarkMS > ec.WatermarkMS {
			ec.WatermarkMS = lease.WatermarkMS
		}
	}

	// 5. Create DecisionSession.
	sess, err := session.New(ec, sub.Contract, d.store, d.sessionOpts...)
	if err != nil {
		d.stats.failed.Add(1)
		res.Err = err
		return res
	}

	// 6. Execute script in Platypus register VM with cancellation & sandbox bounds.
	runOpts := make([]arbiter.Opt, 0, len(d.arbiterOpts)+8)
	runOpts = append(runOpts,
		arbiter.WithEngineVM(),
		arbiter.WithProgramCache(d.programCache),
		arbiter.WithProfile(ec.Profile),
		arbiter.WithSession(sess),
		arbiter.WithContext(ctx),
		arbiter.WithErrorOnSignal(true),
		func(cfg *arbiter.Config) {
			cfg.Signal = ctxCancelSignal{ctx: ctx}
		},
	)
	if sub.Contract != nil {
		runOpts = append(runOpts, arbiter.WithContractDigest(sub.Contract.Digest()))
	}
	if sub.Fuel > 0 || sub.MaxCallDepth > 0 || sub.MaxMemoryBytes > 0 {
		runOpts = append(runOpts, arbiter.WithExecutionBounds(sub.Fuel, sub.MaxCallDepth, sub.MaxMemoryBytes))
	}
	runOpts = append(runOpts, d.arbiterOpts...)

	if runErr := arbiter.Run(sub.ScriptName, sub.Script, runOpts...); runErr != nil {
		sess.Abort(runErr.Error())
		sess.Discard()
		d.stats.failed.Add(1)
		res.Err = runErr
		return res
	}
	if err := ctx.Err(); err != nil {
		sess.Abort(err.Error())
		sess.Discard()
		d.stats.failed.Add(1)
		res.Err = err
		return res
	}
	if sess.IsAborted() {
		sess.Discard()
		d.stats.failed.Add(1)
		res.Err = session.ErrSessionAborted
		return res
	}

	// 7. Atomically commit DecisionSession on success; discard on commit failure.
	nextWM := ec.WatermarkMS
	advanceCheckpoint := task.lateness == LatenessOnTime
	if lease != nil && nextWM < lease.WatermarkMS {
		nextWM = lease.WatermarkMS
		advanceCheckpoint = false
	}

	outcome, commitErr := sess.CommitWithOptions(ctx, session.CommitOptions{
		Lease:                lease,
		NextWatermarkMS:      nextWM,
		NextCursor:           task.event.Cursor,
		AdvanceCheckpoint:    advanceCheckpoint,
		RequireReadySentinel: d.requireReadySentinel,
	})
	if commitErr != nil {
		sess.Discard()
		d.stats.failed.Add(1)
		res.Err = commitErr
		return res
	}

	if d.watermark != nil && advanceCheckpoint {
		d.watermark.CommitCheckpoint(task.wmPartKey, nextWM, task.event.Cursor)
	}

	d.stats.executed.Add(1)
	if outcome != nil {
		d.stats.signalsEmitted.Add(uint64(len(outcome.EmittedSignals)))
		d.stats.triggersEmitted.Add(uint64(len(outcome.EmittedTriggers)))
	}
	res.Outcome = outcome
	res.WatermarkMS = nextWM
	return res
}

func effectiveEventTimeMS(ev Event, fallbackNowMS int64) int64 {
	if ev.EventTimeMS > 0 {
		return ev.EventTimeMS
	}
	if ev.IngestTimeMS > 0 {
		return ev.IngestTimeMS
	}
	return fallbackNowMS
}

func eventDedupKey(ws, subID, eventID string) string {
	return ws + "\x00" + subID + "\x00" + eventID
}

func stripeIndex(key string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return h.Sum32() % partitionLockStripes
}

func normalizePlatypusMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = normalizePlatypusValue(v)
	}
	return out
}

func normalizePlatypusValue(v any) any {
	switch tv := v.(type) {
	case json.Number:
		s := tv.String()
		if !strings.ContainsAny(s, ".eE") {
			if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
				return iv
			}
		}
		if fv, err := tv.Float64(); err == nil {
			return fv
		}
		return s
	case int:
		return int64(tv)
	case int8:
		return int64(tv)
	case int16:
		return int64(tv)
	case int32:
		return int64(tv)
	case uint:
		if uint64(tv) > math.MaxInt64 {
			return float64(tv)
		}
		return int64(tv)
	case uint8:
		return int64(tv)
	case uint16:
		return int64(tv)
	case uint32:
		return int64(tv)
	case uint64:
		if tv > math.MaxInt64 {
			return float64(tv)
		}
		return int64(tv)
	case float32:
		return float64(tv)
	case map[string]any:
		return normalizePlatypusMap(tv)
	case map[string]string:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			out[k] = val
		}
		return out
	case []string:
		out := make([]any, len(tv))
		for i, s := range tv {
			out[i] = s
		}
		return out
	case []any:
		out := make([]any, len(tv))
		for i, elem := range tv {
			out[i] = normalizePlatypusValue(elem)
		}
		return out
	default:
		return v
	}
}
