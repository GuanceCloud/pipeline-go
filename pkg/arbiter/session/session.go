// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package session provides Arbiter's unified DecisionSession bridging execution
// context, declarative rule contracts, pluggable StateStore (Memory / Redis+Lua /
// Object Storage snapshots), pure-Go ModelKV statistical kernel, bounded windows,
// atomic signal cooldowns, and isolated replay/shadow side-effect recording.
package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/contract"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/modeling"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
)

const (
	nsWindowPrefix    = "win:"
	nsModelPrefix     = "model:"
	nsPeerModelPrefix = "peer_model:"

	maxPendingSignals  = 4096
	maxRecordedEffects = 4096
)

var (
	// ErrSessionAborted indicates the session was aborted due to runtime error or external cancellation.
	ErrSessionAborted = errors.New("arbiter session: execution aborted")
	// ErrIncompleteExecution indicates an incomplete DQL execution cannot commit a completed execution receipt.
	ErrIncompleteExecution = errors.New("arbiter session: incomplete execution cannot commit")
)

// SignalRecord captures a structured signal emitted via signal_emit().
type SignalRecord struct {
	SignalID    string         `json:"signal_id"`
	OutputID    string         `json:"output_id"`
	Ordinal     int            `json:"-"`
	SignalName  string         `json:"signal_name"`
	Severity    string         `json:"severity"`
	Stage       uint8          `json:"stage"`
	RuleID      string         `json:"rule_id"`
	RuleVersion uint64         `json:"rule_version"`
	ExecutionID string         `json:"execution_id"`
	EntityID    string         `json:"entity_id,omitempty"`
	EventTimeMS int64          `json:"event_time_ms"`
	Payload     map[string]any `json:"payload,omitempty"`
	Suppressed  bool           `json:"suppressed,omitempty"`
}

// TriggerRecord captures a trigger output staged via trigger() onto the unified outbox.
type TriggerRecord struct {
	OutputID           string            `json:"output_id"`
	Ordinal            int               `json:"-"`
	Result             any               `json:"result"`
	Status             string            `json:"status"`
	DimensionTags      map[string]string `json:"dimension_tags"`
	RelatedData        map[string]any    `json:"related_data,omitempty"`
	CheckWorkspaceUUID string            `json:"check_workspace_uuid,omitempty"`
	Suppressed         bool              `json:"suppressed,omitempty"`
}

// RecordedSideEffect captures an intercepted external action in replay/shadow/debug mode.
type RecordedSideEffect struct {
	FuncName string         `json:"func_name"`
	Target   string         `json:"target,omitempty"`
	Action   string         `json:"action"` // recorded | denied
	Payload  map[string]any `json:"payload,omitempty"`
}

// CommitOutcome reports the full result of committing a DecisionSession.
type CommitOutcome struct {
	CommitResult        *state.CommitResult  `json:"commit_result,omitempty"`
	EmittedSignals      []SignalRecord       `json:"emitted_signals,omitempty"`
	RecoveredSignals    []SignalRecord       `json:"recovered_signals,omitempty"`
	SuppressedSignals   []SignalRecord       `json:"suppressed_signals,omitempty"`
	EmittedTriggers     []TriggerRecord      `json:"emitted_triggers,omitempty"`
	RecoveredTriggers   []TriggerRecord      `json:"recovered_triggers,omitempty"`
	SuppressedTriggers  []TriggerRecord      `json:"suppressed_triggers,omitempty"`
	RecordedSideEffects []RecordedSideEffect `json:"recorded_side_effects,omitempty"`
	IsolatedMutations   []state.Mutation     `json:"isolated_mutations,omitempty"`
}

// CommitOptions configures an atomic DecisionSession commit with CAS fencing and Option C outbox options.
type CommitOptions struct {
	Lease                *state.Lease
	NextWatermarkMS      int64
	NextCursor           string
	AdvanceCheckpoint    bool
	ExpectedWatermarkMS  int64
	HasExpectedWatermark bool
	ExpectedRevision     uint64
	HasExpectedRevision  bool
	RequireReadySentinel bool
	ExecutionRetainMS    int64
	EnsureCallbackOutbox bool
	OutboxMaxItemBytes   int
}

// SessionOption configures a DecisionSession.
type SessionOption func(*DecisionSession)

// WithSnapshotManager enables asynchronous object-storage snapshotting on commit.
func WithSnapshotManager(mgr *state.SnapshotManager) SessionOption {
	return func(s *DecisionSession) {
		s.snapshotMgr = mgr
	}
}

// WithQuota shrinks the effective StateTxn / commit quota configuration.
func WithQuota(q state.QuotaConfig) SessionOption {
	return func(s *DecisionSession) {
		qCopy := q
		s.customQuota = &qCopy
	}
}

// WithTenantQuota configures the tenant-level quota ceiling (clamped below store ceiling).
func WithTenantQuota(q state.QuotaConfig) SessionOption {
	return func(s *DecisionSession) {
		qCopy := q
		s.tenantQuota = &qCopy
	}
}

// WithStoreQuota configures the store-level quota ceiling passed into ClampQuota.
func WithStoreQuota(q state.QuotaConfig) SessionOption {
	return func(s *DecisionSession) {
		qCopy := q
		s.storeQuota = &qCopy
	}
}

// WithHopCount sets the incoming signal hop count enforced against contract max_hops.
func WithHopCount(hopCount int) SessionOption {
	return func(s *DecisionSession) {
		if hopCount < 0 {
			hopCount = 0
		}
		s.hopCount = hopCount
		s.hasHopCount = true
	}
}

// WithOutboxMaxItemBytes overrides the per-outbox-item size cap (defaults to DefaultMaxOutboxItemBytes).
func WithOutboxMaxItemBytes(maxBytes int) SessionOption {
	return func(s *DecisionSession) {
		s.outboxMaxItemBytes = maxBytes
	}
}

// WithRequireDurableStore rejects nil or MemoryStore backends when true.
func WithRequireDurableStore(require bool) SessionOption {
	return func(s *DecisionSession) {
		s.requireDurableStore = require
	}
}

// DecisionSession orchestrates all stateful, window, statistical modeling,
// trigger, and signal operations for a single Arbiter script execution.
type DecisionSession struct {
	mu                  sync.Mutex
	execCtx             *execctx.Context
	contract            *contract.Contract
	store               state.StateStore
	txn                 *state.StateTxn
	engine              *modeling.Engine
	snapshotMgr         *state.SnapshotManager
	quota               state.QuotaConfig
	storeQuota          *state.QuotaConfig
	tenantQuota         *state.QuotaConfig
	customQuota         *state.QuotaConfig
	requireDurableStore bool
	outboxMaxItemBytes  int
	allowedLatenessMS   int64
	hopCount            int
	hasHopCount         bool

	// Immutable identity fields snapshotted at New() so mutating execCtx later
	// cannot redirect commits or escalate execution privileges.
	partition     state.PartitionKey
	profile       execctx.ExecutionProfile
	workspaceID   string
	ruleID        string
	ruleVersion   uint64
	stateEpoch    uint64
	executionID   string
	dedupKey      string
	namespace     string
	stateReadOnly bool

	modelSpecs     map[string]modeling.ModelSpec
	modelTimezones map[string]map[string]*time.Location
	modelGates     map[string]*contract.GateSpec

	outputOrdinal   int
	pendingSignals  []SignalRecord
	pendingTriggers []TriggerRecord
	cooldownIntents []state.CooldownIntent
	recordedEffects []RecordedSideEffect

	aborted             bool
	abortReason         string
	dqlIncomplete       bool
	dqlIncompleteReason string
}

func profileAllowedOverride(contractProfile, execProfile execctx.ExecutionProfile) bool {
	if contractProfile == "" || contractProfile == execProfile {
		return true
	}
	switch contractProfile {
	case execctx.ProfileDetect:
		return execProfile == execctx.ProfileJudge ||
			execProfile == execctx.ProfileReplay ||
			execProfile == execctx.ProfileShadow
	case execctx.ProfileReplay, execctx.ProfileShadow:
		return execProfile == execctx.ProfileJudge
	case execctx.ProfileJudge, execctx.ProfileLegacy:
		return false
	default:
		return false
	}
}

// New creates a new DecisionSession for a single script execution.
func New(ec *execctx.Context, c *contract.Contract, store state.StateStore, opts ...SessionOption) (*DecisionSession, error) {
	if ec == nil {
		return nil, errors.New("arbiter session: nil execution context")
	}

	if c != nil {
		if report := contract.ValidateContract(c); !report.Valid {
			if len(report.Issues) > 0 {
				return nil, fmt.Errorf("arbiter session: invalid contract (%s): %s", report.Issues[0].Code, report.Issues[0].Message)
			}
			return nil, errors.New("arbiter session: invalid contract")
		}
		if c.ID != "" && ec.RuleID != "" && ec.RuleID != c.ID {
			return nil, fmt.Errorf("arbiter session: context rule_id %q does not match contract id %q", ec.RuleID, c.ID)
		}
		if c.StateEpoch > 0 && ec.StateEpoch > 0 && ec.StateEpoch != c.StateEpoch {
			return nil, fmt.Errorf("arbiter session: context state_epoch %d does not match contract state_epoch %d", ec.StateEpoch, c.StateEpoch)
		}
	}

	if ec.Profile == "" {
		if c != nil && c.Execution.Profile != "" {
			ec.Profile = c.Execution.Profile
		} else {
			ec.Profile = execctx.ProfileDetect
		}
	}
	if !ec.Profile.Valid() {
		return nil, fmt.Errorf("arbiter session: invalid execution profile %q", ec.Profile)
	}
	if c != nil && c.Execution.Profile != "" && !profileAllowedOverride(c.Execution.Profile, ec.Profile) {
		return nil, fmt.Errorf("arbiter session: execution profile %q cannot escalate contract profile %q", ec.Profile, c.Execution.Profile)
	}

	if ec.SideEffectPolicy == (execctx.SideEffectPolicy{}) {
		ec.SideEffectPolicy = execctx.DefaultSideEffectPolicy(ec.Profile)
	}
	if ec.StateEpoch == 0 && c != nil && c.StateEpoch > 0 {
		ec.StateEpoch = c.StateEpoch
	}
	if ec.StateEpoch == 0 {
		ec.StateEpoch = 1
	}
	if ec.RuleID == "" && c != nil {
		ec.RuleID = c.ID
	}
	if ec.PartitionKey == "" {
		ec.PartitionKey = "__rule__"
	}

	part := state.PartitionKeyFromContext(ec)
	s := &DecisionSession{
		execCtx:            ec,
		contract:           c,
		store:              store,
		engine:             modeling.NewEngine(),
		quota:              state.DefaultQuotaConfig(),
		outboxMaxItemBytes: state.DefaultMaxOutboxItemBytes,
		partition:          part,
		profile:            ec.Profile,
		workspaceID:        ec.WorkspaceUUID,
		ruleID:             ec.RuleID,
		ruleVersion:        ec.RuleVersion,
		stateEpoch:         ec.StateEpoch,
		executionID:        ec.ExecutionID,
		dedupKey:           ec.DedupKey,
		namespace:          ec.Namespace(),
		modelSpecs:         make(map[string]modeling.ModelSpec),
		modelTimezones:     make(map[string]map[string]*time.Location),
		modelGates:         make(map[string]*contract.GateSpec),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}

	if store == nil {
		if s.profile == execctx.ProfileDetect || s.requireDurableStore {
			return nil, errors.New("arbiter session: state store must not be nil for detect profile")
		}
		store = state.NewMemoryStore(state.WithClock(ec.Clock))
		s.store = store
	} else if s.requireDurableStore {
		if _, isMem := store.(*state.MemoryStore); isMem {
			return nil, errors.New("arbiter session: durable state store required (MemoryStore forbidden)")
		}
	}

	if !s.hasHopCount && ec.Input != nil {
		if hc, ok := parseHopCount(ec.Input["hop_count"]); ok {
			s.hopCount = hc
		}
	}

	storeQ := state.DefaultQuotaConfig()
	if s.storeQuota != nil {
		storeQ = *s.storeQuota
	}
	s.quota = contract.ClampQuota(storeQ, s.tenantQuota, c)
	if s.customQuota != nil {
		s.quota = contract.ShrinkQuota(s.quota, *s.customQuota)
	}

	if c != nil {
		if c.State.Writable != nil && !*c.State.Writable {
			s.stateReadOnly = true
		}
		if c.Execution.AllowedLateness != "" {
			latMS, err := contract.ParseDurationMS(c.Execution.AllowedLateness)
			if err != nil || latMS < 0 {
				return nil, fmt.Errorf("arbiter session: invalid allowed_lateness %q", c.Execution.AllowedLateness)
			}
			s.allowedLatenessMS = latMS
		}
		refTSMS := ec.EffectiveEventTimeMS()
		for mname, cm := range c.Models {
			ms, err := BuildModelSpecWithTime(mname, cm, refTSMS)
			if err != nil {
				return nil, err
			}
			s.modelSpecs[mname] = ms
			if cm.Gate != nil {
				gCopy := *cm.Gate
				if cm.Gate.AllowUpdate != nil {
					v := *cm.Gate.AllowUpdate
					gCopy.AllowUpdate = &v
				}
				if cm.Gate.MaxAnomalyScore != nil {
					v := *cm.Gate.MaxAnomalyScore
					gCopy.MaxAnomalyScore = &v
				}
				s.modelGates[mname] = &gCopy
			}
			for fname, cf := range cm.Features {
				if cf.TzOffsetMins == nil && cf.Timezone != "" {
					loc, err := time.LoadLocation(cf.Timezone)
					if err != nil {
						return nil, fmt.Errorf("model %q feature %q load timezone %q: %w", mname, fname, cf.Timezone, err)
					}
					if s.modelTimezones[mname] == nil {
						s.modelTimezones[mname] = make(map[string]*time.Location)
					}
					s.modelTimezones[mname][fname] = loc
				}
			}
		}
	}

	txnOpts := []state.StateTxnOption{
		state.WithTxnProfile(s.profile),
		state.WithTxnQuota(s.quota),
	}
	if s.profile != execctx.ProfileDetect && !s.profile.IsIsolated() {
		txnOpts = append(txnOpts, state.WithTxnReadOnly(true))
	}
	s.txn = state.NewStateTxn(store, s.partition, ec.NowMS(), txnOpts...)
	return s, nil
}

// Context returns the execution context.
func (s *DecisionSession) Context() *execctx.Context { return s.execCtx }

// Profile returns the immutable execution profile snapshotted when the session was created.
func (s *DecisionSession) Profile() execctx.ExecutionProfile { return s.profile }

// Partition returns the immutable PartitionKey snapshotted when the session was created.
func (s *DecisionSession) Partition() state.PartitionKey { return s.partition }

// Contract returns the active rule contract, if any.
func (s *DecisionSession) Contract() *contract.Contract { return s.contract }

// Txn returns the underlying StateTxn.
func (s *DecisionSession) Txn() *state.StateTxn { return s.txn }

// Abort marks the session as aborted so it can never commit partial state.
func (s *DecisionSession) Abort(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.aborted = true
	s.abortReason = reason
}

// IsAborted reports whether the session has been aborted.
func (s *DecisionSession) IsAborted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.aborted
}

// MarkDQLIncomplete marks the execution as incomplete so Commit refuses to write a
// completed execution receipt or advance the watermark.
func (s *DecisionSession) MarkDQLIncomplete(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dqlIncomplete = true
	s.dqlIncompleteReason = reason
}

// IsDQLIncomplete reports whether any DQL query in this session was marked incomplete.
func (s *DecisionSession) IsDQLIncomplete() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dqlIncomplete
}

// RecordSideEffect records an intercepted external side effect (e.g. push_log,
// http_request, call_func, trigger) in isolated or policy-enforced execution modes.
func (s *DecisionSession) RecordSideEffect(funcName, target string, action execctx.SideEffectAction, payload map[string]any) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.recordedEffects) >= maxRecordedEffects {
		return
	}
	s.recordedEffects = append(s.recordedEffects, RecordedSideEffect{
		FuncName: funcName,
		Target:   target,
		Action:   string(action),
		Payload:  deepCopyMap(payload, 0),
	})
}

func (s *DecisionSession) canMutateState() bool {
	return s.profile == execctx.ProfileDetect || s.profile.IsIsolated()
}

// StateGet reads a persistent state record from the rule namespace.
func (s *DecisionSession) StateGet(ctx context.Context, key string) (*state.Record, error) {
	if key == "" {
		return nil, errors.New("state_get: key must not be empty")
	}
	if !utf8.ValidString(key) {
		return nil, errors.New("state_get: key must be valid UTF-8")
	}
	return s.txn.Get(ctx, s.namespace, key)
}

// StatePut writes or CAS-updates a persistent state value in the rule namespace.
func (s *DecisionSession) StatePut(ctx context.Context, key string, value any, expectedVersion *uint64) (uint64, error) {
	if key == "" {
		return 0, errors.New("state_put: key must not be empty")
	}
	if !utf8.ValidString(key) {
		return 0, errors.New("state_put: key must be valid UTF-8")
	}
	if !s.canMutateState() || s.stateReadOnly {
		return 0, state.ErrReadOnly
	}
	raw, valueType, err := encodeStateValue(value)
	if err != nil {
		return 0, err
	}
	ttlMode, ttlMS, err := s.defaultStateTTL()
	if err != nil {
		return 0, err
	}
	if expectedVersion != nil {
		if err := s.txn.PutCAS(s.namespace, key, *expectedVersion, raw, valueType, ttlMode, ttlMS); err != nil {
			return 0, err
		}
	} else {
		if err := s.txn.Put(s.namespace, key, raw, valueType, ttlMode, ttlMS); err != nil {
			return 0, err
		}
	}
	rec, err := s.txn.Get(ctx, s.namespace, key)
	if err != nil {
		return 0, err
	}
	return rec.Version, nil
}

// StateDel deletes a persistent state key in the rule namespace.
func (s *DecisionSession) StateDel(ctx context.Context, key string) error {
	if key == "" {
		return errors.New("state_del: key must not be empty")
	}
	if !utf8.ValidString(key) {
		return errors.New("state_del: key must be valid UTF-8")
	}
	if !s.canMutateState() || s.stateReadOnly {
		return state.ErrReadOnly
	}
	return s.txn.Delete(s.namespace, key)
}

// WinSum reads or optionally increments (when delta != 0) a bounded sum window view.
func (s *DecisionSession) WinSum(ctx context.Context, viewName, entityKey string, delta float64, eventID string) (float64, error) {
	wspec, durMS, resMS, err := s.resolveWindowSpec(viewName, "sum")
	if err != nil {
		return 0, err
	}
	if entityKey == "" {
		entityKey = s.resolveWindowEntityKey(wspec)
	}
	if entityKey == "" {
		return 0, fmt.Errorf("win_sum %q: entity key is empty", viewName)
	}
	if !utf8.ValidString(entityKey) {
		return 0, fmt.Errorf("win_sum %q: entity key must be valid UTF-8", viewName)
	}
	if eventID == "" {
		resolved, err := s.resolveWindowDedupID(viewName, wspec, delta != 0)
		if err != nil {
			return 0, err
		}
		eventID = resolved
	}
	if !utf8.ValidString(eventID) {
		return 0, fmt.Errorf("win_sum %q: event_id must be valid UTF-8", viewName)
	}

	ns := nsWindowPrefix + viewName
	rec, err := s.txn.Get(ctx, ns, entityKey)
	if err != nil && !errors.Is(err, state.ErrKeyNotFound) {
		return 0, err
	}

	var ws *state.SumWindowState
	if rec != nil {
		ws = &state.SumWindowState{}
		if err := ws.UnmarshalBinary(rec.Value); err != nil {
			return 0, fmt.Errorf("win_sum %q decode: %w", viewName, err)
		}
	} else {
		numBuckets := int(contract.CeilDiv(durMS, resMS))
		if numBuckets <= 0 {
			numBuckets = 1
		}
		ws = state.NewSumWindowState(resMS, numBuckets)
	}

	nowMS := s.execCtx.EffectiveEventTimeMS()
	if delta != 0 {
		if !s.canMutateState() {
			return 0, state.ErrReadOnly
		}
		if s.execCtx.WatermarkMS > 0 && nowMS < s.execCtx.WatermarkMS-s.allowedLatenessMS {
			refMS := s.execCtx.WatermarkMS
			if nowMS > refMS {
				refMS = nowMS
			}
			return ws.Sum(refMS, durMS), nil
		}
		_, sum := ws.Add(eventID, delta, nowMS, durMS, 0)
		raw, err := ws.MarshalBinary()
		if err != nil {
			return 0, err
		}
		if err := s.txn.Put(ns, entityKey, raw, "win_sum", state.TTLSliding, durMS); err != nil {
			return 0, err
		}
		return sum, nil
	}
	return ws.Sum(nowMS, durMS), nil
}

// WinUniq reads or optionally adds a member (when member != "") into a bounded exact distinct window view.
func (s *DecisionSession) WinUniq(ctx context.Context, viewName, entityKey, member string) (int64, error) {
	wspec, durMS, _, err := s.resolveWindowSpec(viewName, "exact_distinct")
	if err != nil {
		return 0, err
	}
	if entityKey == "" {
		entityKey = s.resolveWindowEntityKey(wspec)
	}
	if entityKey == "" {
		return 0, fmt.Errorf("win_uniq %q: entity key is empty", viewName)
	}
	if !utf8.ValidString(entityKey) || !utf8.ValidString(member) {
		return 0, fmt.Errorf("win_uniq %q: entity key and member must be valid UTF-8", viewName)
	}

	ns := nsWindowPrefix + viewName
	rec, err := s.txn.Get(ctx, ns, entityKey)
	if err != nil && !errors.Is(err, state.ErrKeyNotFound) {
		return 0, err
	}

	maxMembers := wspec.MaxMembers
	if maxMembers <= 0 {
		maxMembers = state.DefaultMaxDistinctMembers
	}

	var wd *state.ExactDistinctWindowState
	if rec != nil {
		wd = &state.ExactDistinctWindowState{}
		if err := wd.UnmarshalBinary(rec.Value); err != nil {
			return 0, fmt.Errorf("win_uniq %q decode: %w", viewName, err)
		}
		wd.MaxMembers = maxMembers
	} else {
		wd = state.NewExactDistinctWindowState(maxMembers)
	}

	nowMS := s.execCtx.EffectiveEventTimeMS()
	if member != "" {
		if !s.canMutateState() {
			return 0, state.ErrReadOnly
		}
		if s.execCtx.WatermarkMS > 0 && nowMS < s.execCtx.WatermarkMS-s.allowedLatenessMS {
			refMS := s.execCtx.WatermarkMS
			if nowMS > refMS {
				refMS = nowMS
			}
			return wd.Count(refMS, durMS), nil
		}
		cnt, err := wd.Add(member, nowMS, durMS)
		if err != nil {
			return 0, err
		}
		raw, err := wd.MarshalBinary()
		if err != nil {
			return 0, err
		}
		if err := s.txn.Put(ns, entityKey, raw, "win_uniq", state.TTLSliding, durMS); err != nil {
			return 0, err
		}
		return cnt, nil
	}
	return wd.Count(nowMS, durMS), nil
}

// ModelEval evaluates a behavioral model in strictly read-only mode (safe in detect/judge/replay/shadow).
func (s *DecisionSession) ModelEval(ctx context.Context, modelName string, rawObs map[string]any, entityKey string) (*modeling.EvalResult, error) {
	eventTSMS := s.execCtx.EffectiveEventTimeMS()
	mspec, err := s.getModelSpecAt(modelName, eventTSMS)
	if err != nil {
		return nil, err
	}
	if entityKey == "" {
		entityKey = s.resolveModelEntityKey(modelName)
	}
	if entityKey == "" {
		return nil, fmt.Errorf("model_eval %q: entity key is empty", modelName)
	}
	if !utf8.ValidString(entityKey) {
		return nil, fmt.Errorf("model_eval %q: entity key must be valid UTF-8", modelName)
	}

	obsMap, _, err := ConvertObservations(mspec, rawObs)
	if err != nil {
		return nil, err
	}

	entity, err := s.loadEntityState(ctx, modelName, mspec, entityKey, nil)
	if err != nil {
		return nil, err
	}
	fallbacks := s.resolvePeerFallbacks(modelName, mspec)
	peers, err := s.buildPeerLookup(ctx, modelName, mspec, fallbacks)
	if err != nil {
		return nil, err
	}

	return s.engine.Evaluate(mspec, entity, modeling.EvalRequest{
		EntityKey:    entityKey,
		Observations: obsMap,
		FallbackKeys: fallbacks,
		EventTSMS:    eventTSMS,
	}, peers)
}

// ModelEvalUpdate evaluates a behavioral model BEFORE updating and applies the unified
// 8-rule fail-closed UpdateGate (with WindowOnly protection). Forbidden in judge profile.
func (s *DecisionSession) ModelEvalUpdate(ctx context.Context, modelName string, rawObs map[string]any, entityKey string) (*modeling.EvalResult, error) {
	if !s.canMutateState() {
		return nil, fmt.Errorf("model_eval_update %q: %w", modelName, state.ErrReadOnly)
	}
	eventTSMS := s.execCtx.EffectiveEventTimeMS()
	mspec, err := s.getModelSpecAt(modelName, eventTSMS)
	if err != nil {
		return nil, err
	}
	if entityKey == "" {
		entityKey = s.resolveModelEntityKey(modelName)
	}
	if entityKey == "" {
		return nil, fmt.Errorf("model_eval_update %q: entity key is empty", modelName)
	}
	if !utf8.ValidString(entityKey) {
		return nil, fmt.Errorf("model_eval_update %q: entity key must be valid UTF-8", modelName)
	}

	obsMap, opMap, err := ConvertObservations(mspec, rawObs)
	if err != nil {
		return nil, err
	}

	entity, err := s.loadEntityState(ctx, modelName, mspec, entityKey, nil)
	if err != nil {
		return nil, err
	}
	fallbacks := s.resolvePeerFallbacks(modelName, mspec)
	peers, err := s.buildPeerLookup(ctx, modelName, mspec, fallbacks)
	if err != nil {
		return nil, err
	}

	// Enforce explicit GateSpec readonly / block / allow_update=false policies before any baseline update.
	if gate := s.modelGates[modelName]; gate != nil {
		mode := strings.ToLower(strings.TrimSpace(gate.Mode))
		disallowed := (gate.AllowUpdate != nil && !*gate.AllowUpdate) ||
			mode == "readonly" || mode == "block"
		if disallowed {
			res, err := s.engine.Evaluate(mspec, entity, modeling.EvalRequest{
				EntityKey:    entityKey,
				Observations: obsMap,
				FallbackKeys: fallbacks,
				EventTSMS:    eventTSMS,
			}, peers)
			if err != nil {
				return nil, err
			}
			res.Learning = "blocked"
			res.Gated = true
			return res, nil
		}
	}

	nowMS := s.execCtx.NowMS()
	updated, res, err := s.engine.EvalAndUpdate(mspec, entity, modeling.EvalUpdateRequest{
		EntityKey:    entityKey,
		Observations: obsMap,
		Ops:          opMap,
		FallbackKeys: fallbacks,
		EventTSMS:    eventTSMS,
		NowMS:        nowMS,
	}, peers)
	if err != nil {
		return nil, err
	}

	if updated != nil && (res.Learning == "applied" || res.Learning == "window_only") {
		if err := s.saveEntityState(ctx, modelName, updated); err != nil {
			return nil, err
		}
	}
	return res, nil
}

// ModelDrift computes PSI / JSD / Wasserstein-1 distribution drift between two entities or peer groups.
func (s *DecisionSession) ModelDrift(ctx context.Context, driftName, leftOverride, rightOverride string) (*modeling.DriftResult, error) {
	if s.contract == nil || s.contract.Drifts == nil {
		return nil, fmt.Errorf("model_drift %q: no drifts declared in contract", driftName)
	}
	dspec, ok := s.contract.Drifts[driftName]
	if !ok {
		return nil, fmt.Errorf("model_drift %q: undeclared drift", driftName)
	}
	mspec, err := s.getModelSpecAt(dspec.Model, s.execCtx.EffectiveEventTimeMS())
	if err != nil {
		return nil, err
	}

	leftKey, leftPeer := leftOverride, strings.HasPrefix(leftOverride, "peer:")
	if leftKey == "" {
		leftKey, leftPeer = s.resolveDriftEntityRef(dspec.Model, dspec.Left)
	}
	rightKey, rightPeer := rightOverride, strings.HasPrefix(rightOverride, "peer:")
	if rightKey == "" {
		rightKey, rightPeer = s.resolveDriftEntityRef(dspec.Model, dspec.Right)
	}
	if leftKey == "" || rightKey == "" {
		return &modeling.DriftResult{Status: "incompatible", Features: map[string]*modeling.FeatureDrift{}}, nil
	}

	left, err := s.loadDriftEntityState(ctx, dspec.Model, mspec, leftKey, leftPeer, dspec.Features)
	if err != nil {
		return nil, err
	}
	right, err := s.loadDriftEntityState(ctx, dspec.Model, mspec, rightKey, rightPeer, dspec.Features)
	if err != nil {
		return nil, err
	}
	res, err := modeling.ComputeDrift(mspec, left, right, dspec.Features, dspec.MinSamples)
	if err != nil {
		return nil, err
	}
	if res != nil && res.Status != "incompatible" && len(res.Features) > 0 {
		allInsufficient := true
		for _, fd := range res.Features {
			if fd != nil && fd.Status != "insufficient_samples" {
				allInsufficient = false
				break
			}
		}
		if allInsufficient {
			res.Status = "insufficient_samples"
		}
	}
	return res, nil
}

// EmitSignal buffers a structured signal with atomic cooldown intent or records it in isolated profiles.
func (s *DecisionSession) EmitSignal(ctx context.Context, signalName, severity string, payload map[string]any) (*SignalRecord, error) {
	if signalName == "" {
		return nil, errors.New("signal_emit: signal_name must not be empty")
	}
	if !utf8.ValidString(signalName) {
		return nil, errors.New("signal_emit: signal_name must be valid UTF-8")
	}
	if !s.canMutateState() {
		return nil, fmt.Errorf("signal_emit %q: %w", signalName, state.ErrReadOnly)
	}

	var sigSpec contract.SignalSpec
	if s.contract != nil {
		var declared bool
		if s.contract.Outputs.Signals != nil {
			sigSpec, declared = s.contract.Outputs.Signals[signalName]
		}
		if !declared {
			return nil, fmt.Errorf("signal_emit %q: undeclared signal in contract", signalName)
		}
	}

	stage := sigSpec.Stage
	if stage == 0 {
		stage = 1
	}

	effectiveMaxHops := sigSpec.MaxHops
	if effectiveMaxHops == 0 || effectiveMaxHops > contract.MaxSignalHops {
		effectiveMaxHops = contract.MaxSignalHops
	}
	if uint64(s.hopCount)+1 > uint64(effectiveMaxHops) {
		return nil, fmt.Errorf("signal_emit %q: hop count %d + 1 exceeds max_hops %d", signalName, s.hopCount, effectiveMaxHops)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	ordinal := s.nextOutputOrdinalLocked()

	epochStr := strconv.FormatUint(s.stateEpoch, 10)
	ordStr := strconv.Itoa(ordinal)
	outputID := deterministicID("out", s.workspaceID, s.ruleID, s.partition.PartitionKey, epochStr, s.executionID, signalName, ordStr)
	signalID := deterministicID("sig", s.workspaceID, s.ruleID, s.partition.PartitionKey, epochStr, s.executionID, signalName, ordStr)

	payloadCopy := deepCopyMap(payload, 0)

	rec := SignalRecord{
		SignalID:    signalID,
		OutputID:    outputID,
		Ordinal:     ordinal,
		SignalName:  signalName,
		Severity:    severity,
		Stage:       stage,
		RuleID:      s.ruleID,
		RuleVersion: s.ruleVersion,
		ExecutionID: s.executionID,
		EntityID:    s.execCtx.EntityID,
		EventTimeMS: s.execCtx.EffectiveEventTimeMS(),
		Payload:     payloadCopy,
	}

	if s.execCtx.SideEffectPolicy.SignalEmit == execctx.SideEffectDeny {
		if len(s.recordedEffects) < maxRecordedEffects {
			s.recordedEffects = append(s.recordedEffects, RecordedSideEffect{
				FuncName: "signal_emit",
				Target:   signalName,
				Action:   string(execctx.SideEffectDeny),
				Payload:  payloadCopy,
			})
		}
		return nil, fmt.Errorf("signal_emit %q denied by side-effect policy", signalName)
	}

	if s.profile.IsIsolated() || s.execCtx.SideEffectPolicy.SignalEmit == execctx.SideEffectRecord {
		if len(s.recordedEffects) < maxRecordedEffects {
			s.recordedEffects = append(s.recordedEffects, RecordedSideEffect{
				FuncName: "signal_emit",
				Target:   signalName,
				Action:   string(execctx.SideEffectRecord),
				Payload:  payloadCopy,
			})
		}
		return &rec, nil
	}

	if len(s.pendingSignals)+len(s.pendingTriggers) >= maxPendingSignals {
		return nil, fmt.Errorf("signal_emit %q: pending output limit (%d) exceeded", signalName, maxPendingSignals)
	}
	s.pendingSignals = append(s.pendingSignals, rec)

	if sigSpec.Cooldown != "" {
		cdMS, err := contract.ParseDurationMS(sigSpec.Cooldown)
		if err != nil {
			return nil, fmt.Errorf("signal_emit %q cooldown: %w", signalName, err)
		}
		if cdMS > 0 {
			dimKey := signalCooldownDimKey(signalName, s.execCtx.EntityID, payloadCopy)
			s.cooldownIntents = append(s.cooldownIntents, state.CooldownIntent{
				RuleID:       s.ruleID,
				DimKey:       dimKey,
				KeepaliveSec: contract.CeilDiv(cdMS, 1000),
				TriggerMS:    s.execCtx.EffectiveEventTimeMS(),
				Ordinal:      ordinal,
			})
		}
	}

	return &rec, nil
}

func (s *DecisionSession) nextOutputOrdinalLocked() int {
	ord := s.outputOrdinal
	s.outputOrdinal++
	return ord
}

// StageTrigger buffers a trigger output onto the unified session ordinal space and
// atomic commit outbox without writing to standalone *trigger.Trigger.
func (s *DecisionSession) StageTrigger(
	ctx context.Context,
	result any,
	status string,
	dimTags map[string]any,
	relatedData map[string]any,
	checkWorkspaceUUID string,
) (*TriggerRecord, error) {
	return s.StageTriggerWithKeepalive(ctx, result, status, dimTags, relatedData, checkWorkspaceUUID, 0)
}

// StageTriggerWithKeepalive buffers a trigger output onto the unified session
// ordinal space with an optional cooldown keepalive in seconds.
func (s *DecisionSession) StageTriggerWithKeepalive(
	ctx context.Context,
	result any,
	status string,
	dimTags map[string]any,
	relatedData map[string]any,
	checkWorkspaceUUID string,
	keepaliveSec int64,
) (*TriggerRecord, error) {
	if !s.canMutateState() {
		return nil, fmt.Errorf("trigger: %w", state.ErrReadOnly)
	}

	data, _, err := trigger.BuildData(result, status, dimTags, relatedData, checkWorkspaceUUID)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	ordinal := s.nextOutputOrdinalLocked()
	epochStr := strconv.FormatUint(s.stateEpoch, 10)
	ordStr := strconv.Itoa(ordinal)
	outputID := deterministicID("trg", s.workspaceID, s.ruleID, s.partition.PartitionKey, epochStr, s.executionID, status, ordStr)

	rec := TriggerRecord{
		OutputID:           outputID,
		Ordinal:            ordinal,
		Result:             data.Result,
		Status:             data.Status,
		DimensionTags:      data.DimensionTags,
		RelatedData:        data.RelatedData,
		CheckWorkspaceUUID: data.CheckWorkspaceUUID,
	}

	payloadSummary := map[string]any{
		"result":               data.Result,
		"status":               data.Status,
		"dimension_tags":       data.DimensionTags,
		"related_data":         data.RelatedData,
		"check_workspace_uuid": data.CheckWorkspaceUUID,
	}

	if s.execCtx.SideEffectPolicy.SignalEmit == execctx.SideEffectDeny {
		if len(s.recordedEffects) < maxRecordedEffects {
			s.recordedEffects = append(s.recordedEffects, RecordedSideEffect{
				FuncName: "trigger",
				Target:   status,
				Action:   string(execctx.SideEffectDeny),
				Payload:  payloadSummary,
			})
		}
		return nil, fmt.Errorf("trigger denied by side-effect policy (profile=%s)", s.profile)
	}

	if s.profile.IsIsolated() || s.execCtx.SideEffectPolicy.SignalEmit == execctx.SideEffectRecord {
		if len(s.recordedEffects) < maxRecordedEffects {
			s.recordedEffects = append(s.recordedEffects, RecordedSideEffect{
				FuncName: "trigger",
				Target:   status,
				Action:   string(execctx.SideEffectRecord),
				Payload:  payloadSummary,
			})
		}
		return &rec, nil
	}

	if len(s.pendingSignals)+len(s.pendingTriggers) >= maxPendingSignals {
		return nil, fmt.Errorf("trigger: pending output limit (%d) exceeded", maxPendingSignals)
	}
	s.pendingTriggers = append(s.pendingTriggers, rec)

	if keepaliveSec > 0 {
		s.cooldownIntents = append(s.cooldownIntents, state.CooldownIntent{
			RuleID:       s.ruleID,
			DimKey:       triggerCooldownDimKey(status, data.DimensionTags),
			KeepaliveSec: keepaliveSec,
			TriggerMS:    s.execCtx.EffectiveEventTimeMS(),
			Ordinal:      ordinal,
		})
	}
	return &rec, nil
}

// SavePeerEntity persists a computed peer/rollup EntityState directly into the peer namespace
// of the current session transaction.
func (s *DecisionSession) SavePeerEntity(ctx context.Context, modelName string, peer *modeling.EntityState) error {
	if !s.canMutateState() {
		return fmt.Errorf("save peer entity %q: %w", modelName, state.ErrReadOnly)
	}
	if peer == nil || peer.Meta == nil || peer.Meta.EntityKey == "" {
		return errors.New("save peer entity: missing entity key")
	}
	if !utf8.ValidString(peer.Meta.EntityKey) {
		return errors.New("save peer entity: entity key must be valid UTF-8")
	}
	peerCopy := peer.Clone()
	peerCopy.Meta.IsRollup = true
	return s.saveEntityStateToNS(ctx, nsPeerModelPrefix+modelName, modelName, peerCopy)
}

type hashedRollupCandidate struct {
	key string
	h1  uint64
	h2  uint64
}

func matchesPeerTargetPrefix(entityKey, targetKey string) bool {
	if targetKey == "" {
		return false
	}
	if entityKey == targetKey {
		return true
	}
	if strings.HasSuffix(targetKey, ":") || strings.HasSuffix(targetKey, "/") {
		return strings.HasPrefix(entityKey, targetKey)
	}
	return strings.HasPrefix(entityKey, targetKey+":") || strings.HasPrefix(entityKey, targetKey+"/")
}

func validateRollupKey(k string) error {
	if len(k) == 0 || len(k) > modeling.MaxEntityKeyBytes {
		return fmt.Errorf("entity_key length (%d) must be in 1..=%d", len(k), modeling.MaxEntityKeyBytes)
	}
	if strings.IndexByte(k, 0) >= 0 {
		return errors.New("entity_key must not contain NUL byte")
	}
	if !utf8.ValidString(k) {
		return errors.New("entity_key must be valid UTF-8")
	}
	return nil
}

// entityHasEligibleRollupSamples reports whether ent carries at least one
// spec-compatible feature with clean baseline observations (> 0) among the
// requested feature set. Entities with zero clean samples (e.g. uninitialized
// shells, tainted-only window_only entities, or entities lacking all requested
// FeatureNames) must not inflate EligibleMembers/MinMembers or occupy
// MaxMembers sampling slots.
func entityHasEligibleRollupSamples(ent *modeling.EntityState, spec modeling.ModelSpec, featureFilter map[string]struct{}) bool {
	if ent == nil || ent.Meta == nil || ent.Meta.EntityKey == "" || ent.Meta.IsRollup {
		return false
	}
	for fname, st := range ent.Features {
		if st == nil {
			continue
		}
		if featureFilter != nil {
			if _, ok := featureFilter[fname]; !ok {
				continue
			}
		}
		fspec, declared := spec.SpecFor(fname)
		if spec.StrictSchema && !declared {
			continue
		}
		if declared && fspec.Type != "" && fspec.Type != st.Type() {
			continue
		}
		if st.SampleCount() > 0 {
			return true
		}
	}
	return false
}

// ComputeAndSavePeerRollup aggregates member entities in the partition using modeling.Engine.ComputePeerRollup
// (capped at N_max=4000 via deterministic unbiased Murmur3 hash-ordered sampling) and stages the
// resulting peer rollup into the peer namespace of StateTxn.
func (s *DecisionSession) ComputeAndSavePeerRollup(ctx context.Context, modelName, targetPeerKey string, memberKeys []string, opts modeling.PeerRollupOptions) (*modeling.PeerRollupReport, error) {
	if !s.canMutateState() {
		return nil, fmt.Errorf("compute peer rollup %q: %w", modelName, state.ErrReadOnly)
	}
	mspec, err := s.getModelSpecAt(modelName, s.execCtx.EffectiveEventTimeMS())
	if err != nil {
		return nil, err
	}
	trimmedTarget := strings.TrimSpace(targetPeerKey)
	peerKey := normalizePeerKey(trimmedTarget)
	if peerKey == "" {
		return nil, errors.New("compute peer rollup: target peer key must not be empty")
	}
	if err := validateRollupKey(peerKey); err != nil {
		return nil, fmt.Errorf("compute peer rollup: target peer key: %w", err)
	}

	// Validate rollup bounds up front so invalid options fail closed before storage reads.
	maxMembers := modeling.DefaultRollupMaxMembers
	if opts.MaxMembers < 0 {
		return nil, fmt.Errorf("compute peer rollup: rollup max_members (%d) must be >= 0", opts.MaxMembers)
	}
	if opts.MaxMembers > 0 {
		if opts.MaxMembers > modeling.DefaultRollupMaxMembers {
			return nil, fmt.Errorf("compute peer rollup: rollup max_members (%d) exceeds deterministic cap %d", opts.MaxMembers, modeling.DefaultRollupMaxMembers)
		}
		maxMembers = opts.MaxMembers
	}
	minMembers := modeling.DefaultRollupMinMembers
	if opts.MinMembers != 0 {
		if opts.MinMembers < modeling.DefaultRollupMinMembers {
			return nil, fmt.Errorf("compute peer rollup: rollup min_members (%d) must be >= %d", opts.MinMembers, modeling.DefaultRollupMinMembers)
		}
		minMembers = opts.MinMembers
	}
	if minMembers > maxMembers {
		return nil, fmt.Errorf("compute peer rollup: rollup min_members (%d) cannot exceed max_members (%d)", minMembers, maxMembers)
	}
	if opts.ExcludeEntityKey != "" {
		if err := validateRollupKey(opts.ExcludeEntityKey); err != nil {
			return nil, fmt.Errorf("compute peer rollup: exclude_entity_key: %w", err)
		}
	}

	var featureFilter map[string]struct{}
	if len(opts.FeatureNames) > 0 {
		featureFilter = make(map[string]struct{}, len(opts.FeatureNames))
		for _, fn := range opts.FeatureNames {
			if len(fn) == 0 || len(fn) > modeling.MaxFeatureNameBytes || !utf8.ValidString(fn) {
				return nil, fmt.Errorf("compute peer rollup: invalid feature name %q", fn)
			}
			featureFilter[fn] = struct{}{}
		}
	}

	// Enforce zero self-inclusion bias: exclude explicit ExcludeEntityKey and,
	// when the contract declares fallback.exclude_current_entity, also exclude
	// the session's current entity key.
	var excludeCurrentKey string
	if mspec.PeerFallback != nil && mspec.PeerFallback.ExcludeCurrentEntity {
		if cur := s.resolveModelEntityKey(modelName); cur != "" {
			excludeCurrentKey = cur
			if opts.ExcludeEntityKey == "" {
				opts.ExcludeEntityKey = cur
			}
		}
	}

	// Deduplicate, apply ALL exclusion filters (target prefixes, ExcludeEntityKey,
	// ExcludeCurrentEntity, ExcludePrefixes), and sort by deterministic Murmur3
	// hash order BEFORE loading from storage. This guarantees:
	//   1. Zero lexicographic prefix bias when capping at maxMembers
	//   2. Identical member selection to modeling.Engine.ComputePeerRollup over all entities
	//   3. Bounded storage reads (<= maxMembers+1 existing eligible entities)
	//   4. Excluded/duplicate keys never consume cap slots or inflate MinMembers.
	seen := make(map[string]struct{}, len(memberKeys))
	candidates := make([]hashedRollupCandidate, 0, len(memberKeys))
	for _, mk := range memberKeys {
		if mk == "" {
			continue
		}
		if matchesPeerTargetPrefix(mk, peerKey) || matchesPeerTargetPrefix(mk, trimmedTarget) {
			continue
		}
		if opts.ExcludeEntityKey != "" && mk == opts.ExcludeEntityKey {
			continue
		}
		if excludeCurrentKey != "" && mk == excludeCurrentKey {
			continue
		}
		excludedByPrefix := false
		for _, pfx := range opts.ExcludePrefixes {
			if pfx != "" && strings.HasPrefix(mk, pfx) {
				excludedByPrefix = true
				break
			}
		}
		if excludedByPrefix {
			continue
		}
		if _, dup := seen[mk]; dup {
			continue
		}
		seen[mk] = struct{}{}
		h1, h2 := modeling.Murmur3X64_128([]byte(mk), modeling.PeerRollupHashSeed)
		candidates = append(candidates, hashedRollupCandidate{
			key: mk,
			h1:  h1,
			h2:  h2,
		})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].h1 != candidates[j].h1 {
			return candidates[i].h1 < candidates[j].h1
		}
		if candidates[i].h2 != candidates[j].h2 {
			return candidates[i].h2 < candidates[j].h2
		}
		return candidates[i].key < candidates[j].key
	})

	loadLimit := maxMembers + 1
	if loadLimit > len(candidates) {
		loadLimit = len(candidates)
	}

	members := make([]*modeling.EntityState, 0, loadLimit)
	for _, cand := range candidates {
		ent, err := s.loadEntityState(ctx, modelName, mspec, cand.key, opts.FeatureNames)
		if err != nil {
			return nil, err
		}
		if ent == nil {
			continue
		}
		if err := ent.Validate(); err != nil {
			return nil, fmt.Errorf("compute peer rollup %q member %q invalid: %w", modelName, cand.key, err)
		}
		if !entityHasEligibleRollupSamples(ent, mspec, featureFilter) {
			continue
		}
		members = append(members, ent)
		if len(members) > maxMembers {
			break
		}
	}
	if opts.NowMS == 0 {
		opts.NowMS = s.execCtx.NowMS()
	}
	rollup, report, err := s.engine.ComputePeerRollup(mspec, peerKey, members, &opts)
	if err != nil {
		return nil, err
	}
	if err := s.saveEntityStateToNS(ctx, nsPeerModelPrefix+modelName, modelName, rollup); err != nil {
		return nil, err
	}
	return report, nil
}

// Commit atomically commits buffered state mutations, cooldowns, and watermark to StateStore.
// In isolated profiles (replay / shadow), zero production writes occur and recorded effects are returned.
func (s *DecisionSession) Commit(ctx context.Context, lease *state.Lease, nextWatermarkMS int64, nextCursor string, advanceCheckpoint bool) (*CommitOutcome, error) {
	return s.CommitWithOptions(ctx, CommitOptions{
		Lease:             lease,
		NextWatermarkMS:   nextWatermarkMS,
		NextCursor:        nextCursor,
		AdvanceCheckpoint: advanceCheckpoint,
	})
}

// CommitWithOptions atomically commits buffered state mutations, unified trigger/signal
// outbox items, cooldowns, CAS expectations, and Option C callback delivery items.
func (s *DecisionSession) CommitWithOptions(ctx context.Context, opts CommitOptions) (*CommitOutcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.aborted {
		return nil, fmt.Errorf("%w: %s", ErrSessionAborted, s.abortReason)
	}

	outcome := &CommitOutcome{
		RecordedSideEffects: append([]RecordedSideEffect(nil), s.recordedEffects...),
	}

	if s.profile.IsIsolated() {
		outcome.IsolatedMutations = s.txn.IsolatedMutations()
		return outcome, nil
	}
	if s.profile == execctx.ProfileJudge {
		return outcome, nil
	}
	if s.profile != execctx.ProfileDetect {
		return nil, fmt.Errorf("arbiter session commit: profile %q cannot commit to production store: %w", s.profile, state.ErrReadOnly)
	}

	if s.dqlIncomplete {
		return nil, fmt.Errorf("%w: %s", ErrIncompleteExecution, s.dqlIncompleteReason)
	}

	lease := opts.Lease
	if lease == nil || lease.Partition != s.partition || lease.Partition != s.txn.Partition() {
		return nil, fmt.Errorf("arbiter session commit: lease partition mismatch: %w", state.ErrFenced)
	}

	muts, err := s.txn.BuildPlan()
	if err != nil {
		return nil, err
	}

	// Defense-in-depth contract quota check before submitting batch.
	if s.quota.MaxKeysPerPartition > 0 {
		writeCount := 0
		var writeBytes int64
		for _, m := range muts {
			if m.Kind != state.OpDelete {
				writeCount++
				writeBytes += int64(len(m.Namespace) + len(m.Key) + len(m.Value) + len(m.ValueType))
			}
		}
		if writeCount > s.quota.MaxKeysPerPartition {
			return nil, state.ErrQuotaExceeded
		}
		if s.quota.MaxBytesPerPartition > 0 && writeBytes > s.quota.MaxBytesPerPartition {
			return nil, state.ErrQuotaExceeded
		}
	}

	var outbox []state.OutboxItem
	if totalOut := len(s.pendingSignals) + len(s.pendingTriggers); totalOut > 0 {
		outbox = make([]state.OutboxItem, 0, totalOut)
		for _, sig := range s.pendingSignals {
			payloadBytes, err := json.Marshal(sig)
			if err != nil {
				return nil, fmt.Errorf("arbiter session commit: marshal signal outbox %q: %w", sig.SignalName, err)
			}
			outbox = append(outbox, state.OutboxItem{
				OutputID: sig.OutputID,
				Kind:     "signal",
				Payload:  payloadBytes,
				Ordinal:  sig.Ordinal,
			})
		}
		for _, trg := range s.pendingTriggers {
			payloadBytes, err := json.Marshal(trg)
			if err != nil {
				return nil, fmt.Errorf("arbiter session commit: marshal trigger outbox: %w", err)
			}
			outbox = append(outbox, state.OutboxItem{
				OutputID: trg.OutputID,
				Kind:     "trigger",
				Payload:  payloadBytes,
				Ordinal:  trg.Ordinal,
			})
		}
		sort.Slice(outbox, func(i, j int) bool {
			return outbox[i].Ordinal < outbox[j].Ordinal
		})
	}

	outboxMaxItemBytes := opts.OutboxMaxItemBytes
	if outboxMaxItemBytes <= 0 {
		outboxMaxItemBytes = s.outboxMaxItemBytes
	}
	if outboxMaxItemBytes <= 0 {
		outboxMaxItemBytes = state.DefaultMaxOutboxItemBytes
	}

	quotaCopy := s.quota
	res, err := s.store.Commit(ctx, state.CommitRequest{
		Lease:                lease,
		ExecutionID:          s.executionID,
		DedupKey:             s.dedupKey,
		Mutations:            muts,
		Cooldowns:            s.cooldownIntents,
		Outbox:               outbox,
		EffectiveQuota:       &quotaCopy,
		NextWatermarkMS:      opts.NextWatermarkMS,
		NextCursor:           opts.NextCursor,
		AdvanceCheckpoint:    opts.AdvanceCheckpoint,
		ExpectedWatermarkMS:  opts.ExpectedWatermarkMS,
		HasExpectedWatermark: opts.HasExpectedWatermark,
		ExpectedRevision:     opts.ExpectedRevision,
		HasExpectedRevision:  opts.HasExpectedRevision,
		RequireReadySentinel: opts.RequireReadySentinel,
		NowMS:                s.execCtx.NowMS(),
		CooldownNowMS:        s.execCtx.EffectiveEventTimeMS(),
		ExecutionRetainMS:    opts.ExecutionRetainMS,
		EnsureCallbackOutbox: opts.EnsureCallbackOutbox,
		OutboxMaxItemBytes:   outboxMaxItemBytes,
	})
	if err != nil {
		return nil, err
	}
	outcome.CommitResult = res

	if !res.AlreadyCommitted {
		for _, sig := range s.pendingSignals {
			if res.FilteredOrdinals[sig.Ordinal] {
				sig.Suppressed = true
				outcome.SuppressedSignals = append(outcome.SuppressedSignals, sig)
			} else {
				outcome.EmittedSignals = append(outcome.EmittedSignals, sig)
			}
		}
		for _, trg := range s.pendingTriggers {
			if res.FilteredOrdinals[trg.Ordinal] {
				trg.Suppressed = true
				outcome.SuppressedTriggers = append(outcome.SuppressedTriggers, trg)
			} else {
				outcome.EmittedTriggers = append(outcome.EmittedTriggers, trg)
			}
		}
		if s.snapshotMgr != nil && (len(muts) > 0 || len(s.cooldownIntents) > 0 || len(outbox) > 0 || opts.EnsureCallbackOutbox || opts.AdvanceCheckpoint) {
			s.snapshotMgr.ScheduleSave(s.partition)
		}
	} else if len(res.CommittedOutbox) > 0 {
		for _, item := range res.CommittedOutbox {
			switch item.Kind {
			case "signal":
				var sig SignalRecord
				if err := json.Unmarshal(item.Payload, &sig); err == nil {
					outcome.RecoveredSignals = append(outcome.RecoveredSignals, sig)
				}
			case "trigger":
				var trg TriggerRecord
				if err := json.Unmarshal(item.Payload, &trg); err == nil {
					outcome.RecoveredTriggers = append(outcome.RecoveredTriggers, trg)
				}
			}
		}
	}

	return outcome, nil
}

// Discard drops all uncommitted in-memory state mutations, pending signals, and pending triggers.
func (s *DecisionSession) Discard() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.txn.Reset()
	s.pendingSignals = nil
	s.pendingTriggers = nil
	s.cooldownIntents = nil
	s.recordedEffects = nil
	s.outputOrdinal = 0
}

func (s *DecisionSession) defaultStateTTL() (state.TTLMode, int64, error) {
	if s.contract == nil || s.contract.State.TTL == "" {
		return state.TTLNone, 0, nil
	}
	ms, err := contract.ParseDurationMS(s.contract.State.TTL)
	if err != nil {
		return state.TTLNone, 0, err
	}
	if s.contract.State.TTLMode == "" {
		return state.TTLFixed, ms, nil
	}
	normalized, err := contract.ParseTTLMode(s.contract.State.TTLMode)
	if err != nil {
		return state.TTLNone, 0, err
	}
	return state.TTLMode(normalized), ms, nil
}

func (s *DecisionSession) resolveWindowSpec(viewName, expectedType string) (contract.WindowSpec, int64, int64, error) {
	if s.contract == nil || s.contract.Windows == nil {
		return contract.WindowSpec{}, 0, 0, fmt.Errorf("window %q: no windows declared in contract", viewName)
	}
	ws, ok := s.contract.Windows[viewName]
	if !ok {
		return contract.WindowSpec{}, 0, 0, fmt.Errorf("window %q: undeclared view in contract", viewName)
	}
	if expectedType != "" && ws.Type != expectedType {
		return contract.WindowSpec{}, 0, 0, fmt.Errorf("window %q: expected type %q, got %q", viewName, expectedType, ws.Type)
	}
	durMS, err := contract.ParseDurationMS(ws.Duration)
	if err != nil || durMS <= 0 {
		return contract.WindowSpec{}, 0, 0, fmt.Errorf("window %q: invalid duration %q", viewName, ws.Duration)
	}
	var resMS int64
	if ws.Resolution != "" {
		resMS, err = contract.ParseDurationMS(ws.Resolution)
		if err != nil || resMS <= 0 {
			return contract.WindowSpec{}, 0, 0, fmt.Errorf("window %q: invalid resolution %q", viewName, ws.Resolution)
		}
	} else if expectedType == "sum" {
		// Default 5m resolution (or duration if shorter).
		resMS = 5 * 60 * 1000
		if durMS < resMS {
			resMS = durMS
		}
	}
	return ws, durMS, resMS, nil
}

func (s *DecisionSession) resolveWindowEntityKey(ws contract.WindowSpec) string {
	if ws.GroupBy != "" && s.execCtx.Input != nil {
		if v, ok := s.execCtx.Input[ws.GroupBy]; ok {
			if str, ok := v.(string); ok && str != "" {
				return str
			}
		}
	}
	return s.execCtx.EntityID
}

func (s *DecisionSession) resolveWindowDedupID(viewName string, ws contract.WindowSpec, requireOnWrite bool) (string, error) {
	if ws.DedupBy != "" {
		if s.execCtx.Input != nil {
			if v, ok := s.execCtx.Input[ws.DedupBy]; ok && v != nil {
				str, ok := v.(string)
				if !ok {
					if requireOnWrite {
						return "", fmt.Errorf("win_sum %q: dedup_by field %q must be string, got %T", viewName, ws.DedupBy, v)
					}
					return "", nil
				}
				if str != "" {
					return str, nil
				}
			}
		}
		if ws.DedupBy == "event_id" && s.execCtx.EventID != "" {
			return s.execCtx.EventID, nil
		}
		if requireOnWrite {
			return "", fmt.Errorf("win_sum %q: missing required dedup_by field %q", viewName, ws.DedupBy)
		}
		return "", nil
	}
	return s.execCtx.EventID, nil
}

func (s *DecisionSession) getModelSpec(modelName string) (modeling.ModelSpec, error) {
	ms, ok := s.modelSpecs[modelName]
	if !ok {
		return modeling.ModelSpec{}, fmt.Errorf("model %q: undeclared model in contract", modelName)
	}
	return ms, nil
}

func (s *DecisionSession) getModelSpecAt(modelName string, eventTimeMS int64) (modeling.ModelSpec, error) {
	ms, err := s.getModelSpec(modelName)
	if err != nil {
		return modeling.ModelSpec{}, err
	}
	tzMap := s.modelTimezones[modelName]
	if len(tzMap) == 0 {
		return ms, nil
	}
	featuresCopy := make(map[string]modeling.FeatureSpec, len(ms.Features))
	refTime := time.UnixMilli(eventTimeMS)
	for fname, fs := range ms.Features {
		if loc, ok := tzMap[fname]; ok && loc != nil {
			_, offsetSecs := refTime.In(loc).Zone()
			offMins := int32(offsetSecs / 60)
			fs.TzOffsetMins = &offMins
		}
		featuresCopy[fname] = fs
	}
	ms.Features = featuresCopy
	return ms, nil
}

func (s *DecisionSession) resolveModelEntityKey(modelName string) string {
	if s.execCtx.EntityID != "" {
		return s.execCtx.EntityID
	}
	if s.contract != nil && s.contract.Models != nil {
		if cm, ok := s.contract.Models[modelName]; ok && cm.Entity != "" && s.execCtx.Input != nil {
			if v, ok := s.execCtx.Input[cm.Entity]; ok {
				if str, ok := v.(string); ok && str != "" {
					return str
				}
			}
		}
	}
	return ""
}

func (s *DecisionSession) resolvePeerFallbacks(modelName string, mspec modeling.ModelSpec) []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(k string) {
		k = normalizePeerKey(k)
		if k == "" {
			return
		}
		if _, dup := seen[k]; !dup {
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	for _, pg := range s.execCtx.PeerGroups {
		add(pg)
	}
	if mspec.PeerFallback != nil {
		for _, ord := range mspec.PeerFallback.Order {
			// If order names an input attribute like "department", resolve input["department"] as "peer:department:<val>".
			if s.execCtx.Input != nil {
				if v, ok := s.execCtx.Input[ord]; ok {
					if sv, ok := v.(string); ok && sv != "" {
						add(ord + ":" + sv)
						continue
					}
				}
			}
			add(ord)
		}
	}
	return out
}

func (s *DecisionSession) resolveDriftEntityRef(modelName, ref string) (string, bool) {
	switch ref {
	case "current_entity":
		return s.resolveModelEntityKey(modelName), false
	case "department_peer", "peer":
		if len(s.execCtx.PeerGroups) > 0 {
			return normalizePeerKey(s.execCtx.PeerGroups[0]), true
		}
		if s.execCtx.Input != nil {
			if v, ok := s.execCtx.Input["department"]; ok {
				if sv, ok := v.(string); ok && sv != "" {
					return normalizePeerKey("department:" + sv), true
				}
			}
		}
		return normalizePeerKey("department"), true
	case "global", "global_peer":
		return normalizePeerKey("global"), true
	default:
		return ref, strings.HasPrefix(ref, "peer:")
	}
}

func (s *DecisionSession) buildPeerLookup(ctx context.Context, modelName string, mspec modeling.ModelSpec, fallbacks []string) (modeling.PeerLookup, error) {
	if len(fallbacks) == 0 {
		return nil, nil
	}
	cache := make(map[string]*modeling.EntityState, len(fallbacks))
	for _, fk := range fallbacks {
		ent, err := s.loadPeerEntityState(ctx, modelName, mspec, fk, nil)
		if err != nil {
			return nil, err
		}
		if ent != nil {
			cache[fk] = ent
		}
	}
	return func(peerKey string) *modeling.EntityState {
		return cache[peerKey]
	}, nil
}

func modelMetaKey(entityKey string) string {
	return fmt.Sprintf("%d:%s:__meta", len(entityKey), entityKey)
}

func modelFeatureKey(entityKey, fname string) string {
	return fmt.Sprintf("%d:%s:f:%s", len(entityKey), entityKey, fname)
}

func (s *DecisionSession) loadEntityState(ctx context.Context, modelName string, mspec modeling.ModelSpec, entityKey string, onlyFeatures []string) (*modeling.EntityState, error) {
	return s.loadEntityStateFromNS(ctx, nsModelPrefix+modelName, modelName, mspec, entityKey, onlyFeatures, false)
}

func (s *DecisionSession) loadPeerEntityState(ctx context.Context, modelName string, mspec modeling.ModelSpec, peerKey string, onlyFeatures []string) (*modeling.EntityState, error) {
	return s.loadEntityStateFromNS(ctx, nsPeerModelPrefix+modelName, modelName, mspec, peerKey, onlyFeatures, true)
}

func (s *DecisionSession) loadDriftEntityState(ctx context.Context, modelName string, mspec modeling.ModelSpec, key string, isPeer bool, onlyFeatures []string) (*modeling.EntityState, error) {
	if isPeer {
		ent, err := s.loadPeerEntityState(ctx, modelName, mspec, key, onlyFeatures)
		if err != nil || ent != nil {
			return ent, err
		}
		// Fallback to normal entity namespace only for explicit drift comparisons
		// where a caller trained a literal "peer:..." entity directly via model_eval_update.
		return s.loadEntityState(ctx, modelName, mspec, key, onlyFeatures)
	}
	return s.loadEntityState(ctx, modelName, mspec, key, onlyFeatures)
}

func (s *DecisionSession) loadEntityStateFromNS(ctx context.Context, ns, modelName string, mspec modeling.ModelSpec, entityKey string, onlyFeatures []string, expectRollup bool) (*modeling.EntityState, error) {
	metaRec, err := s.txn.Get(ctx, ns, modelMetaKey(entityKey))
	if errors.Is(err, state.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var meta modeling.EntityMeta
	if err := json.Unmarshal(metaRec.Value, &meta); err != nil {
		return nil, fmt.Errorf("decode entity meta %s/%s: %w", modelName, entityKey, err)
	}
	if meta.EntityKey != entityKey {
		return nil, fmt.Errorf("entity meta key mismatch for %s: expected %q, got %q", modelName, entityKey, meta.EntityKey)
	}
	if meta.IsRollup != expectRollup {
		return nil, fmt.Errorf("entity rollup flag mismatch for %s/%s: expected is_rollup=%v, got %v", modelName, entityKey, expectRollup, meta.IsRollup)
	}

	ent := &modeling.EntityState{
		Meta:     &meta,
		Features: make(map[string]modeling.FeatureState, len(meta.FeatureManifest)),
	}

	fnames := onlyFeatures
	if len(fnames) == 0 {
		fnames = make([]string, 0, len(meta.FeatureManifest))
		for fname := range meta.FeatureManifest {
			fnames = append(fnames, fname)
		}
		sort.Strings(fnames)
	}

	keys := make([]string, 0, len(fnames))
	for _, fname := range fnames {
		keys = append(keys, modelFeatureKey(entityKey, fname))
	}
	recs, err := s.txn.MGet(ctx, ns, keys)
	if err != nil {
		return nil, err
	}
	for _, fname := range fnames {
		rec, ok := recs[modelFeatureKey(entityKey, fname)]
		if !ok || rec == nil {
			if _, declared := meta.FeatureManifest[fname]; declared {
				return nil, fmt.Errorf("missing feature state %s/%s/%s declared in manifest", modelName, entityKey, fname)
			}
			continue
		}
		pt := modeling.PrimitiveType(rec.ValueType)
		manifestEntry, hasManifest := meta.FeatureManifest[fname]
		if !pt.Valid() {
			if hasManifest {
				pt = manifestEntry.Type
			} else if fs, ok := mspec.SpecFor(fname); ok {
				pt = fs.Type
			}
		} else if hasManifest && manifestEntry.Type != "" && manifestEntry.Type != pt {
			return nil, fmt.Errorf("feature type mismatch for %s/%s/%s: record=%q manifest=%q", modelName, entityKey, fname, pt, manifestEntry.Type)
		}
		st, err := modeling.DecodeFeature(pt, rec.Value)
		if err != nil {
			return nil, fmt.Errorf("decode feature %s/%s/%s: %w", modelName, entityKey, fname, err)
		}
		if st.Type() != pt {
			return nil, fmt.Errorf("decoded feature type mismatch for %s/%s/%s: expected %q, got %q", modelName, entityKey, fname, pt, st.Type())
		}
		ent.Features[fname] = st
	}
	return ent, nil
}

func (s *DecisionSession) saveEntityState(ctx context.Context, modelName string, ent *modeling.EntityState) error {
	return s.saveEntityStateToNS(ctx, nsModelPrefix+modelName, modelName, ent)
}

func (s *DecisionSession) saveEntityStateToNS(ctx context.Context, ns, modelName string, ent *modeling.EntityState) error {
	if ent == nil || ent.Meta == nil {
		return nil
	}
	if err := ent.Validate(); err != nil {
		return err
	}
	ttlMode, ttlMS, err := s.defaultStateTTL()
	if err != nil {
		return err
	}
	entityKey := ent.Meta.EntityKey
	if !utf8.ValidString(entityKey) {
		return fmt.Errorf("save entity %s: entity key must be valid UTF-8", modelName)
	}

	maxKeyBytes := s.quota.MaxKeyBytes
	if maxKeyBytes <= 0 {
		maxKeyBytes = state.DefaultQuotaConfig().MaxKeyBytes
	}
	maxValBytes := s.quota.MaxValueBytes
	if maxValBytes <= 0 {
		maxValBytes = state.DefaultQuotaConfig().MaxValueBytes
	}
	if len(ns) > maxKeyBytes {
		return state.ErrKeyTooLarge
	}

	// Pre-encode and validate ALL blobs (meta + every feature) before mutating s.txn
	// so any encoding or quota failure leaves zero partial meta-only writes in s.txn.
	metaKey := modelMetaKey(entityKey)
	if len(metaKey) > maxKeyBytes {
		return state.ErrKeyTooLarge
	}
	metaBytes, err := json.Marshal(ent.Meta)
	if err != nil {
		return fmt.Errorf("marshal entity meta %s/%s: %w", modelName, entityKey, err)
	}
	if len(metaBytes) > maxValBytes {
		return state.ErrValueTooLarge
	}

	fnames := make([]string, 0, len(ent.Features))
	for fname := range ent.Features {
		fnames = append(fnames, fname)
	}
	sort.Strings(fnames)

	type stagedFeature struct {
		key       string
		valueType string
		blob      []byte
	}
	staged := make([]stagedFeature, 0, len(fnames))
	for _, fname := range fnames {
		st := ent.Features[fname]
		if st == nil {
			continue
		}
		fk := modelFeatureKey(entityKey, fname)
		if len(fk) > maxKeyBytes {
			return state.ErrKeyTooLarge
		}
		blob, err := modeling.EncodeFeature(st)
		if err != nil {
			return fmt.Errorf("encode feature %s/%s/%s: %w", modelName, entityKey, fname, err)
		}
		if len(blob) > maxValBytes {
			return state.ErrValueTooLarge
		}
		staged = append(staged, stagedFeature{
			key:       fk,
			valueType: string(st.Type()),
			blob:      blob,
		})
	}

	if err := s.txn.Put(ns, metaKey, metaBytes, "model_meta", ttlMode, ttlMS); err != nil {
		return err
	}
	for _, sf := range staged {
		if err := s.txn.Put(ns, sf.key, sf.blob, sf.valueType, ttlMode, ttlMS); err != nil {
			return err
		}
	}
	return nil
}

func encodeStateValue(v any) ([]byte, string, error) {
	switch tv := v.(type) {
	case []byte:
		return tv, "bytes", nil
	case string:
		raw, err := json.Marshal(tv)
		return raw, "string", err
	case int64:
		raw, err := json.Marshal(tv)
		return raw, "int64", err
	case float64:
		raw, err := json.Marshal(tv)
		return raw, "float64", err
	case bool:
		raw, err := json.Marshal(tv)
		return raw, "bool", err
	default:
		raw, err := json.Marshal(tv)
		return raw, "json", err
	}
}

func decodeJSONStrict(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON data")
		}
		return err
	}
	return nil
}

// DecodeStateValue decodes a stored state.Record payload back into a Platypus-compatible Go value.
// Uses json.Decoder with UseNumber() to preserve full int64 precision in nested structures and
// returns an explicit error on malformed JSON instead of silently falling back to a string.
func DecodeStateValue(rec *state.Record) (any, error) {
	if rec == nil {
		return nil, nil
	}
	switch rec.ValueType {
	case "bytes":
		return string(rec.Value), nil
	case "int64":
		var v int64
		if err := decodeJSONStrict(rec.Value, &v); err != nil {
			return nil, fmt.Errorf("decode int64 state value: %w", err)
		}
		return v, nil
	case "float64":
		var v float64
		if err := decodeJSONStrict(rec.Value, &v); err != nil {
			return nil, fmt.Errorf("decode float64 state value: %w", err)
		}
		return v, nil
	case "bool":
		var v bool
		if err := decodeJSONStrict(rec.Value, &v); err != nil {
			return nil, fmt.Errorf("decode bool state value: %w", err)
		}
		return v, nil
	case "string":
		var v string
		if err := decodeJSONStrict(rec.Value, &v); err != nil {
			return nil, fmt.Errorf("decode string state value: %w", err)
		}
		return v, nil
	default:
		var out any
		if err := decodeJSONStrict(rec.Value, &out); err != nil {
			return nil, fmt.Errorf("decode json state value: %w", err)
		}
		return normalizePlatypusValue(out), nil
	}
}

const maxDeepCopyDepth = 64

func deepCopyMap(in map[string]any, depth int) map[string]any {
	if in == nil {
		return nil
	}
	if depth >= maxDeepCopyDepth {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = deepCopyAny(v, depth+1)
	}
	return out
}

func deepCopyAny(v any, depth int) any {
	if depth >= maxDeepCopyDepth {
		return nil
	}
	switch tv := v.(type) {
	case map[string]any:
		return deepCopyMap(tv, depth)
	case []any:
		cp := make([]any, len(tv))
		for i, elem := range tv {
			cp[i] = deepCopyAny(elem, depth+1)
		}
		return cp
	case []string:
		return append([]string(nil), tv...)
	case []byte:
		return append([]byte(nil), tv...)
	default:
		return v
	}
}

func deterministicID(prefix string, parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%d:%s|", len(p), p)
	}
	return prefix + "_" + hex.EncodeToString(h.Sum(nil))[:24]
}

func signalCooldownDimKey(signalName, entityID string, payload map[string]any) string {
	if entityID != "" {
		return signalName + ":" + entityID
	}
	for _, k := range []string{"account_id", "source_ip", "employee", "entity_id", "principal_id"} {
		if v, ok := payload[k]; ok {
			if s, ok := v.(string); ok && s != "" {
				return signalName + ":" + k + "=" + s
			}
		}
	}
	return signalName
}

func triggerCooldownDimKey(status string, dimTags map[string]string) string {
	if len(dimTags) == 0 {
		return "trigger:" + status
	}
	keys := make([]string, 0, len(dimTags))
	for k := range dimTags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("trigger:")
	b.WriteString(status)
	for _, k := range keys {
		b.WriteByte('|')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(dimTags[k])
	}
	raw := b.String()
	if len(raw) <= 256 {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	return "trigger:sha256:" + hex.EncodeToString(sum[:])
}

func parseHopCount(v any) (int, bool) {
	switch tv := v.(type) {
	case int:
		if tv < 0 {
			return 0, true
		}
		return tv, true
	case int64:
		if tv < 0 {
			return 0, true
		}
		return int(tv), true
	case float64:
		if tv < 0 {
			return 0, true
		}
		return int(tv), true
	case json.Number:
		if n, err := tv.Int64(); err == nil {
			if n < 0 {
				return 0, true
			}
			return int(n), true
		}
	}
	return 0, false
}
