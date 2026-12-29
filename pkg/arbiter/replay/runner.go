// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package replay provides Arbiter's zero-side-effect historical replay runner
// and Baseline-vs-Candidate rule diff engine.
package replay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter"
	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/contract"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/token"
)

const (
	// DefaultMaxSteps caps the number of historical steps replayed per run to prevent DoS.
	DefaultMaxSteps = 10_000
	// DefaultFuel is the default per-step VM instruction fuel budget.
	DefaultFuel int64 = 10_000_000
	// DefaultMaxCallDepth is the default per-step VM call stack depth limit.
	DefaultMaxCallDepth = 64
	// DefaultMaxMemoryBytes is the default per-step VM memory budget (64 MiB).
	DefaultMaxMemoryBytes int64 = 64 << 20
	// DefaultStepTimeout is the default wall-clock timeout enforced per step.
	DefaultStepTimeout = 30 * time.Second

	defaultMaxCapturedStdoutBytes = 64 << 10
	maxCapturedSignalsPerStep     = 4096

	pSignalCapture runtimev2.TaskP = "P_REPLAY_SIGNAL_CAPTURE"
)

var (
	// ErrInvalidProfile indicates an execution profile other than replay or shadow was requested.
	ErrInvalidProfile = errors.New("arbiter replay: execution profile must be replay or shadow")
	// ErrMaxStepsExceeded indicates the step slice exceeds the configured MaxSteps DoS cap.
	ErrMaxStepsExceeded = errors.New("arbiter replay: step count exceeds maximum allowed steps")
	// ErrEmptyScript indicates a rule has neither source Script nor precompiled CompiledScript.
	ErrEmptyScript = errors.New("arbiter replay: rule script is empty")
	// ErrInvalidStep indicates a step has malformed parameters (e.g. invalid time_range).
	ErrInvalidStep = errors.New("arbiter replay: invalid replay step")
	// ErrInvalidLimits indicates negative or invalid sandbox resource limits.
	ErrInvalidLimits = errors.New("arbiter replay: invalid sandbox limits")
	// ErrCompileFailed wraps script or contract compilation failures under the isolated profile.
	ErrCompileFailed = errors.New("arbiter replay: script compile failed")
)

// Limits configures hard resource, timeout, and DoS bounds for historical replay.
type Limits struct {
	Fuel           int64              `json:"fuel,omitempty"`
	MaxCallDepth   int                `json:"max_call_depth,omitempty"`
	MaxMemoryBytes int64              `json:"max_memory_bytes,omitempty"`
	StepTimeoutMS  int64              `json:"step_timeout_ms,omitempty"`
	StepTimeout    time.Duration      `json:"-"`
	TotalTimeoutMS int64              `json:"total_timeout_ms,omitempty"`
	TotalTimeout   time.Duration      `json:"-"`
	MaxSteps       int                `json:"max_steps,omitempty"`
	StateQuota     *state.QuotaConfig `json:"state_quota,omitempty"`
}

type normalizedLimits struct {
	fuel           int64
	maxCallDepth   int
	maxMemoryBytes int64
	stepTimeout    time.Duration
	totalTimeout   time.Duration
	maxSteps       int
	stateQuota     state.QuotaConfig
}

func (l Limits) mergeDefaults(def Limits) Limits {
	out := l
	if out.Fuel == 0 {
		out.Fuel = def.Fuel
	}
	if out.MaxCallDepth == 0 {
		out.MaxCallDepth = def.MaxCallDepth
	}
	if out.MaxMemoryBytes == 0 {
		out.MaxMemoryBytes = def.MaxMemoryBytes
	}
	if out.StepTimeout == 0 && out.StepTimeoutMS == 0 {
		out.StepTimeout = def.StepTimeout
		out.StepTimeoutMS = def.StepTimeoutMS
	}
	if out.TotalTimeout == 0 && out.TotalTimeoutMS == 0 {
		out.TotalTimeout = def.TotalTimeout
		out.TotalTimeoutMS = def.TotalTimeoutMS
	}
	if out.MaxSteps == 0 {
		out.MaxSteps = def.MaxSteps
	}
	if out.StateQuota == nil && def.StateQuota != nil {
		q := *def.StateQuota
		out.StateQuota = &q
	}
	return out
}

func (l Limits) normalize() (normalizedLimits, error) {
	if l.Fuel < 0 {
		return normalizedLimits{}, fmt.Errorf("%w: fuel (%d) must be non-negative", ErrInvalidLimits, l.Fuel)
	}
	if l.MaxCallDepth < 0 {
		return normalizedLimits{}, fmt.Errorf("%w: max_call_depth (%d) must be non-negative", ErrInvalidLimits, l.MaxCallDepth)
	}
	if l.MaxMemoryBytes < 0 {
		return normalizedLimits{}, fmt.Errorf("%w: max_memory_bytes (%d) must be non-negative", ErrInvalidLimits, l.MaxMemoryBytes)
	}
	if l.StepTimeout < 0 || l.StepTimeoutMS < 0 {
		return normalizedLimits{}, fmt.Errorf("%w: step timeout must be non-negative", ErrInvalidLimits)
	}
	if l.TotalTimeout < 0 || l.TotalTimeoutMS < 0 {
		return normalizedLimits{}, fmt.Errorf("%w: total timeout must be non-negative", ErrInvalidLimits)
	}
	if l.MaxSteps < 0 {
		return normalizedLimits{}, fmt.Errorf("%w: max_steps (%d) must be non-negative", ErrInvalidLimits, l.MaxSteps)
	}

	nl := normalizedLimits{
		fuel:           l.Fuel,
		maxCallDepth:   l.MaxCallDepth,
		maxMemoryBytes: l.MaxMemoryBytes,
		stepTimeout:    l.StepTimeout,
		totalTimeout:   l.TotalTimeout,
		maxSteps:       l.MaxSteps,
		stateQuota:     state.DefaultQuotaConfig(),
	}
	if nl.fuel == 0 {
		nl.fuel = DefaultFuel
	}
	if nl.maxCallDepth == 0 {
		nl.maxCallDepth = DefaultMaxCallDepth
	}
	if nl.maxMemoryBytes == 0 {
		nl.maxMemoryBytes = DefaultMaxMemoryBytes
	}
	if nl.stepTimeout == 0 {
		if l.StepTimeoutMS > 0 {
			nl.stepTimeout = time.Duration(l.StepTimeoutMS) * time.Millisecond
		} else {
			nl.stepTimeout = DefaultStepTimeout
		}
	}
	if nl.totalTimeout == 0 && l.TotalTimeoutMS > 0 {
		nl.totalTimeout = time.Duration(l.TotalTimeoutMS) * time.Millisecond
	}
	if nl.maxSteps == 0 {
		nl.maxSteps = DefaultMaxSteps
	}
	if l.StateQuota != nil {
		nl.stateQuota = contract.ShrinkQuota(nl.stateQuota, *l.StateQuota)
	}
	return nl, nil
}

// RuleSpec describes a rule version (script + optional contract + metadata) to replay.
type RuleSpec struct {
	Name        string                   `json:"name,omitempty"`
	RuleID      string                   `json:"rule_id,omitempty"`
	RuleVersion uint64                   `json:"rule_version,omitempty"`
	StateEpoch  uint64                   `json:"state_epoch,omitempty"`
	Script      string                   `json:"script"`
	Contract    *contract.Contract       `json:"contract,omitempty"`
	Compiled    *arbiter.CompiledScript  `json:"-"`
	Funcs       map[string]*runtimev2.Fn `json:"-"`
	LanguageABI parser.LanguageABI       `json:"-"`
}

// Step represents a single historical execution point in a replay sequence.
type Step struct {
	ExecutionID  string                    `json:"execution_id,omitempty"`
	DedupKey     string                    `json:"dedup_key,omitempty"`
	PartitionKey string                    `json:"partition_key,omitempty"`
	TimeRange    []int64                   `json:"time_range,omitempty"`
	EventTimeMS  int64                     `json:"event_time_ms,omitempty"`
	NowMS        int64                     `json:"now_ms,omitempty"`
	WatermarkMS  int64                     `json:"watermark_ms,omitempty"`
	EntityType   string                    `json:"entity_type,omitempty"`
	EntityID     string                    `json:"entity_id,omitempty"`
	PeerGroups   []string                  `json:"peer_groups,omitempty"`
	EventID      string                    `json:"event_id,omitempty"`
	HopCount     int                       `json:"hop_count,omitempty"`
	Input        map[string]any            `json:"input,omitempty"`
	DQLFixtures  map[string]map[string]any `json:"dql_fixtures,omitempty"`
	DQLClient    dql.DQL                   `json:"-"`
}

// DQLClientFactory constructs a read-only or mocked dql.DQL client for a single historical step.
type DQLClientFactory func(ctx context.Context, step Step, stepIndex int) (dql.DQL, error)

// RunRequest configures a single isolated historical replay run.
type RunRequest struct {
	WorkspaceUUID        string                   `json:"workspace_uuid,omitempty"`
	Mode                 string                   `json:"mode,omitempty"`
	RuleID               string                   `json:"rule_id,omitempty"`
	PartitionKey         string                   `json:"partition_key,omitempty"`
	Profile              execctx.ExecutionProfile `json:"profile,omitempty"`
	Rule                 RuleSpec                 `json:"rule"`
	Steps                []Step                   `json:"steps"`
	InitialSnapshot      *state.PartitionSnapshot `json:"initial_snapshot,omitempty"`
	Limits               Limits                   `json:"limits,omitempty"`
	StopOnError          bool                     `json:"stop_on_error,omitempty"`
	SortByEventTime      bool                     `json:"sort_by_event_time,omitempty"`
	IncludeFinalSnapshot bool                     `json:"include_final_snapshot,omitempty"`
	DQLFactory           DQLClientFactory         `json:"-"`
	ProgramCache         *arbiter.ProgramCache    `json:"-"`
}

// CapturedTrigger records a trigger() call intercepted under ProfileReplay or ProfileShadow.
type CapturedTrigger struct {
	Ordinal            int               `json:"ordinal"`
	Result             any               `json:"result"`
	Status             string            `json:"status"`
	DimensionTags      map[string]string `json:"dimension_tags,omitempty"`
	RelatedData        map[string]any    `json:"related_data,omitempty"`
	CheckWorkspaceUUID string            `json:"check_workspace_uuid,omitempty"`
}

// StepResult captures all zero-side-effect observations for a single replayed step.
type StepResult struct {
	StepIndex           int                          `json:"step_index"`
	ExecutionID         string                       `json:"execution_id"`
	PartitionKey        string                       `json:"partition_key"`
	EventTimeMS         int64                        `json:"event_time_ms"`
	NowMS               int64                        `json:"now_ms"`
	DurationMS          float64                      `json:"duration_ms"`
	DQLCalls            int64                        `json:"dql_calls"`
	Triggers            []CapturedTrigger            `json:"triggers,omitempty"`
	Signals             []session.SignalRecord       `json:"signals,omitempty"`
	RecordedSideEffects []session.RecordedSideEffect `json:"recorded_side_effects,omitempty"`
	IsolatedMutations   []state.Mutation             `json:"isolated_mutations,omitempty"`
	Stdout              string                       `json:"stdout,omitempty"`
	StdoutTruncated     bool                         `json:"stdout_truncated,omitempty"`
	Incomplete          bool                         `json:"incomplete,omitempty"`
	Aborted             bool                         `json:"aborted,omitempty"`
	TimedOut            bool                         `json:"timed_out,omitempty"`
	Error               string                       `json:"error,omitempty"`
	ActiveStateKeys     int                          `json:"active_state_keys"`
	ActiveStateBytes    int64                        `json:"active_state_bytes"`
}

// RuleBinding captures the immutable identity, version, profile, and contract binding of a replayed rule.
type RuleBinding struct {
	Name           string                   `json:"name,omitempty"`
	RuleID         string                   `json:"rule_id"`
	RuleVersion    uint64                   `json:"rule_version"`
	StateEpoch     uint64                   `json:"state_epoch"`
	Profile        execctx.ExecutionProfile `json:"profile"`
	ContractDigest string                   `json:"contract_digest,omitempty"`
	ScriptSHA256   string                   `json:"script_sha256,omitempty"`
}

// CostMetrics summarizes latency, DQL, and state resource costs for a replay run.
type CostMetrics struct {
	TotalDurationMS     float64 `json:"total_duration_ms"`
	AvgDurationMS       float64 `json:"avg_duration_ms"`
	P50DurationMS       float64 `json:"p50_duration_ms"`
	P95DurationMS       float64 `json:"p95_duration_ms"`
	MaxDurationMS       float64 `json:"max_duration_ms"`
	TotalDQLCalls       int64   `json:"total_dql_calls"`
	TotalStateMutations int     `json:"total_state_mutations"`
	PeakStateKeys       int     `json:"peak_state_keys"`
	PeakStateBytes      int64   `json:"peak_state_bytes"`
}

// StateSummary describes isolated state footprint at the end of a replay run.
type StateSummary struct {
	ActiveKeys     int            `json:"active_keys"`
	ActiveBytes    int64          `json:"active_bytes"`
	PeakKeys       int            `json:"peak_keys"`
	PeakBytes      int64          `json:"peak_bytes"`
	TotalMutations int            `json:"total_mutations"`
	TotalPuts      int            `json:"total_puts"`
	TotalDeletes   int            `json:"total_deletes"`
	WatermarkMS    int64          `json:"watermark_ms"`
	Partitions     int            `json:"partitions"`
	NamespaceKeys  map[string]int `json:"namespace_keys,omitempty"`
}

// StepError captures a single step failure within a replay run.
type StepError struct {
	StepIndex   int    `json:"step_index"`
	ExecutionID string `json:"execution_id,omitempty"`
	EventTimeMS int64  `json:"event_time_ms,omitempty"`
	Message     string `json:"message"`
	TimedOut    bool   `json:"timed_out,omitempty"`
}

// RunResult aggregates all step outputs, side effects, cost metrics, and final state
// from an isolated historical replay run.
type RunResult struct {
	Binding         RuleBinding              `json:"binding"`
	Profile         execctx.ExecutionProfile `json:"profile"`
	TotalSteps      int                      `json:"total_steps"`
	ExecutedSteps   int                      `json:"executed_steps"`
	TotalTriggers   int                      `json:"total_triggers"`
	TotalSignals    int                      `json:"total_signals"`
	ErrorCount      int                      `json:"error_count"`
	IncompleteSteps int                      `json:"incomplete_steps"`
	Errors          []StepError              `json:"errors,omitempty"`
	Steps           []StepResult             `json:"steps,omitempty"`
	Cost            CostMetrics              `json:"cost"`
	FinalState      StateSummary             `json:"final_state"`
	FinalSnapshot   *state.PartitionSnapshot `json:"final_snapshot,omitempty"`
}

// RunnerOption configures a reusable replay Runner.
type RunnerOption func(*Runner)

// WithProgramCache attaches a shared bounded ProgramCache to the Runner.
func WithProgramCache(cache *arbiter.ProgramCache) RunnerOption {
	return func(r *Runner) {
		r.cache = cache
	}
}

// WithDefaultLimits sets default sandbox limits merged into each Run/Compare request.
func WithDefaultLimits(limits Limits) RunnerOption {
	return func(r *Runner) {
		r.defaultLimits = limits
	}
}

// WithDQLFactory sets a default DQLClientFactory used when requests do not specify one.
func WithDQLFactory(factory DQLClientFactory) RunnerOption {
	return func(r *Runner) {
		r.dqlFactory = factory
	}
}

// Runner executes zero-side-effect historical replays and rule comparisons.
// Runner is safe for concurrent use by multiple goroutines.
type Runner struct {
	cache         *arbiter.ProgramCache
	defaultLimits Limits
	dqlFactory    DQLClientFactory
}

// NewRunner creates a new Runner with optional shared cache, default limits, and DQL factory.
func NewRunner(opts ...RunnerOption) *Runner {
	r := &Runner{}
	for _, o := range opts {
		if o != nil {
			o(r)
		}
	}
	return r
}

// SnapshotFromStore exports a point-in-time PartitionSnapshot from any SnapshotableStore
// without mutating it, suitable for passing as RunRequest.InitialSnapshot or CompareRequest.InitialSnapshot.
func SnapshotFromStore(ctx context.Context, store state.SnapshotableStore, key state.PartitionKey, nowMS int64) (*state.PartitionSnapshot, error) {
	if store == nil {
		return nil, errors.New("arbiter replay: snapshot store is nil")
	}
	return store.ExportPartition(ctx, key, nowMS)
}

// Run executes a single isolated historical replay using a default Runner.
func Run(ctx context.Context, req RunRequest) (*RunResult, error) {
	return NewRunner().Run(ctx, req)
}

// Run replays req.Steps against req.Rule in an isolated, zero-side-effect sandbox.
// Each run hydrates its own fresh MemoryStore from a deep copy of req.InitialSnapshot,
// enforces ProfileReplay or ProfileShadow, drives a deterministic VirtualClock, and
// captures all triggers, signals, recorded side effects, isolated state mutations,
// latency/DQL costs, and final state summary.
func (r *Runner) Run(ctx context.Context, req RunRequest) (*RunResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	profile, err := resolveIsolatedProfile(req.Profile)
	if err != nil {
		return nil, err
	}

	limits, err := req.Limits.mergeDefaults(r.defaultLimits).normalize()
	if err != nil {
		return nil, err
	}

	if len(req.Steps) > limits.maxSteps {
		return nil, fmt.Errorf("%w: got %d, max %d", ErrMaxStepsExceeded, len(req.Steps), limits.maxSteps)
	}
	if err := validateSteps(req.Steps); err != nil {
		return nil, err
	}

	var runCancel context.CancelFunc
	runCtx := ctx
	if limits.totalTimeout > 0 {
		runCtx, runCancel = context.WithTimeout(ctx, limits.totalTimeout)
		defer runCancel()
	}

	cache := req.ProgramCache
	if cache == nil {
		cache = r.cache
	}
	dqlFactory := req.DQLFactory
	if dqlFactory == nil {
		dqlFactory = r.dqlFactory
	}

	id := resolveRunIdentity(req.WorkspaceUUID, req.Mode, req.RuleID, req.PartitionKey, req.Rule, req.InitialSnapshot)
	compiled, contractDigest, err := compileRule(id.scriptName, req.Rule, profile, cache)
	if err != nil {
		return nil, err
	}

	steps := prepareSteps(req.Steps, req.SortByEventTime)

	// Initialize virtual clock from first step or initial snapshot.
	initNowMS := initialClockMS(steps, req.InitialSnapshot)
	clk := execctx.NewVirtualClock(time.UnixMilli(initNowMS).UTC())

	effectiveQuota := contract.ClampQuota(limits.stateQuota, nil, req.Rule.Contract)
	isoStore := state.NewMemoryStore(state.WithClock(clk), state.WithQuota(effectiveQuota))

	partTrack := make(map[string]*partitionTracker)
	primaryPart := state.PartitionKey{
		WorkspaceUUID: id.workspaceUUID,
		Mode:          id.mode,
		RuleID:        id.ruleID,
		PartitionKey:  id.partitionKey,
		StateEpoch:    id.stateEpoch,
	}
	partTrack[primaryPart.HashTag()] = &partitionTracker{key: primaryPart}

	if req.InitialSnapshot != nil {
		snapCopy := cloneSnapshot(req.InitialSnapshot)
		if err := isoStore.ImportPartition(runCtx, snapCopy, initNowMS); err != nil {
			return nil, fmt.Errorf("arbiter replay: hydrate initial snapshot: %w", err)
		}
		if snapCopy.Partition == primaryPart {
			pt := partTrack[primaryPart.HashTag()]
			pt.watermarkMS = snapCopy.WatermarkMS
			if exported, expErr := isoStore.ExportPartition(runCtx, primaryPart, initNowMS); expErr == nil {
				pt.activeKeys, pt.activeBytes = countSnapshotLive(exported, initNowMS)
			}
		}
	}

	binding := RuleBinding{
		Name:           req.Rule.Name,
		RuleID:         id.ruleID,
		RuleVersion:    id.ruleVersion,
		StateEpoch:     id.stateEpoch,
		Profile:        profile,
		ContractDigest: contractDigest,
		ScriptSHA256:   sha256Hex(req.Rule.Script),
	}

	res := &RunResult{
		Binding:    binding,
		Profile:    profile,
		TotalSteps: len(steps),
		Steps:      make([]StepResult, 0, len(steps)),
	}

	var (
		peakKeys    int
		peakBytes   int64
		totalMuts   int
		totalPuts   int
		totalDels   int
		totalDQL    int64
		durationsMS = make([]float64, 0, len(steps))
		lastNowMS   = initNowMS
	)
	updatePeak := func() (int, int64) {
		var keys int
		var bytes int64
		for _, pt := range partTrack {
			keys += pt.activeKeys
			bytes += pt.activeBytes
		}
		if keys > peakKeys {
			peakKeys = keys
		}
		if bytes > peakBytes {
			peakBytes = bytes
		}
		return keys, bytes
	}
	updatePeak()

	for i, step := range steps {
		if err := runCtx.Err(); err != nil {
			r.finalizeRunResult(context.Background(), res, isoStore, partTrack, primaryPart, lastNowMS, durationsMS, totalDQL, totalMuts, totalPuts, totalDels, peakKeys, peakBytes, req.IncludeFinalSnapshot)
			return res, err
		}

		nowMS, eventTimeMS := resolveStepTimestamps(step, lastNowMS)
		lastNowMS = nowMS
		clk.Set(time.UnixMilli(nowMS).UTC())

		stepPartKey := id.partitionKey
		if step.PartitionKey != "" {
			stepPartKey = step.PartitionKey
		}
		part := state.PartitionKey{
			WorkspaceUUID: id.workspaceUUID,
			Mode:          id.mode,
			RuleID:        id.ruleID,
			PartitionKey:  stepPartKey,
			StateEpoch:    id.stateEpoch,
		}
		partTag := part.HashTag()
		pt := partTrack[partTag]
		if pt == nil {
			pt = &partitionTracker{key: part}
			if exported, expErr := isoStore.ExportPartition(runCtx, part, nowMS); expErr == nil {
				pt.watermarkMS = exported.WatermarkMS
				pt.activeKeys, pt.activeBytes = countSnapshotLive(exported, nowMS)
			}
			partTrack[partTag] = pt
		}

		execID := step.ExecutionID
		if execID == "" {
			execID = fmt.Sprintf("replay-step-%06d", i)
		}

		stepWatermark := step.WatermarkMS
		if stepWatermark == 0 {
			stepWatermark = pt.watermarkMS
		}

		window := resolveStepWindow(step, eventTimeMS)
		ec := &execctx.Context{
			WorkspaceUUID:    id.workspaceUUID,
			Mode:             id.mode,
			RuleID:           id.ruleID,
			RuleVersion:      id.ruleVersion,
			StateEpoch:       id.stateEpoch,
			PartitionKey:     stepPartKey,
			ExecutionID:      execID,
			DedupKey:         step.DedupKey,
			Profile:          profile,
			SideEffectPolicy: execctx.DefaultSideEffectPolicy(profile),
			Window:           window,
			WatermarkMS:      stepWatermark,
			EntityType:       step.EntityType,
			EntityID:         step.EntityID,
			PeerGroups:       append([]string(nil), step.PeerGroups...),
			EventID:          step.EventID,
			EventTimeMS:      eventTimeMS,
			Input:            deepCopyMapAny(step.Input, 0),
			Clock:            clk,
		}

		sessOpts := []session.SessionOption{
			session.WithStoreQuota(limits.stateQuota),
		}
		if step.HopCount > 0 {
			sessOpts = append(sessOpts, session.WithHopCount(step.HopCount))
		}
		sess, sessErr := session.New(ec, req.Rule.Contract, isoStore, sessOpts...)
		if sessErr != nil {
			sr := StepResult{
				StepIndex:    i,
				ExecutionID:  execID,
				PartitionKey: stepPartKey,
				EventTimeMS:  eventTimeMS,
				NowMS:        nowMS,
				Aborted:      true,
				Error:        sessErr.Error(),
			}
			sr.ActiveStateKeys, sr.ActiveStateBytes = updatePeak()
			res.Steps = append(res.Steps, sr)
			res.ExecutedSteps++
			res.ErrorCount++
			res.Errors = append(res.Errors, StepError{
				StepIndex:   i,
				ExecutionID: execID,
				EventTimeMS: eventTimeMS,
				Message:     sessErr.Error(),
			})
			durationsMS = append(durationsMS, 0)
			if req.StopOnError {
				break
			}
			continue
		}

		stepCtx, stepCancel := context.WithTimeout(runCtx, limits.stepTimeout)
		dqlCounter, dqlCli, dqlErr := resolveStepDQL(stepCtx, step, i, dqlFactory)
		if dqlErr != nil {
			stepCancel()
			if runCtx.Err() != nil {
				r.finalizeRunResult(context.Background(), res, isoStore, partTrack, primaryPart, lastNowMS, durationsMS, totalDQL, totalMuts, totalPuts, totalDels, peakKeys, peakBytes, req.IncludeFinalSnapshot)
				return res, runCtx.Err()
			}
			sr := StepResult{
				StepIndex:    i,
				ExecutionID:  execID,
				PartitionKey: stepPartKey,
				EventTimeMS:  eventTimeMS,
				NowMS:        nowMS,
				Aborted:      true,
				Error:        fmt.Sprintf("dql client factory: %v", dqlErr),
			}
			sr.ActiveStateKeys, sr.ActiveStateBytes = updatePeak()
			res.Steps = append(res.Steps, sr)
			res.ExecutedSteps++
			res.ErrorCount++
			res.Errors = append(res.Errors, StepError{
				StepIndex:   i,
				ExecutionID: execID,
				EventTimeMS: eventTimeMS,
				Message:     sr.Error,
			})
			durationsMS = append(durationsMS, 0)
			if req.StopOnError {
				break
			}
			continue
		}

		stdoutBuf := newLimitedBuffer(defaultMaxCapturedStdoutBytes)
		sigCollector := &signalCollector{}
		runOpts := []arbiter.Opt{
			arbiter.WithProfile(profile),
			arbiter.WithSession(sess),
			arbiter.WithClock(clk),
			arbiter.WithContext(stepCtx),
			arbiter.WithStdout(stdoutBuf),
			arbiter.WithOptions(opt.NewOption()),
			arbiter.WithExecutionBounds(limits.fuel, limits.maxCallDepth, limits.maxMemoryBytes),
			arbiter.WithErrorOnSignal(true),
			withRuntimeSignal(ctxSignal{ctx: stepCtx}),
			withSignalCollector(sigCollector),
		}
		if contractDigest != "" {
			runOpts = append(runOpts, arbiter.WithContractDigest(contractDigest))
		}
		if dqlCli != nil {
			runOpts = append(runOpts, arbiter.WithDQLClient(dqlCli))
		}

		stepStart := time.Now()
		execErr := compiled.Run(runOpts...)
		durationMS := float64(time.Since(stepStart).Nanoseconds()) / 1e6

		stepCtxErr := stepCtx.Err()
		parentCtxErr := runCtx.Err()
		stepCancel()

		var stepDQLCalls int64
		if dqlCounter != nil {
			stepDQLCalls = dqlCounter.Load()
		}
		totalDQL += stepDQLCalls
		durationsMS = append(durationsMS, durationMS)

		// If the parent context (or TotalTimeout) expired during this step, abort the whole run cleanly.
		if parentCtxErr != nil {
			r.finalizeRunResult(context.Background(), res, isoStore, partTrack, primaryPart, lastNowMS, durationsMS, totalDQL, totalMuts, totalPuts, totalDels, peakKeys, peakBytes, req.IncludeFinalSnapshot)
			return res, parentCtxErr
		}

		sr := StepResult{
			StepIndex:       i,
			ExecutionID:     execID,
			PartitionKey:    stepPartKey,
			EventTimeMS:     eventTimeMS,
			NowMS:           nowMS,
			DurationMS:      durationMS,
			DQLCalls:        stepDQLCalls,
			Stdout:          stdoutBuf.String(),
			StdoutTruncated: stdoutBuf.Truncated(),
			Incomplete:      sess.IsDQLIncomplete(),
		}

		if execErr == nil && stepCtxErr != nil {
			execErr = stepCtxErr
		}

		if execErr != nil {
			sr.Aborted = true
			sr.TimedOut = errors.Is(stepCtxErr, context.DeadlineExceeded) || errors.Is(execErr, context.DeadlineExceeded)
			sr.Error = execErr.Error()
			if sr.Incomplete {
				res.IncompleteSteps++
			}
			sr.ActiveStateKeys, sr.ActiveStateBytes = updatePeak()
			res.Steps = append(res.Steps, sr)
			res.ExecutedSteps++
			res.ErrorCount++
			res.Errors = append(res.Errors, StepError{
				StepIndex:   i,
				ExecutionID: execID,
				EventTimeMS: eventTimeMS,
				Message:     sr.Error,
				TimedOut:    sr.TimedOut,
			})
			if req.StopOnError {
				break
			}
			continue
		}

		outcome, commitErr := sess.Commit(runCtx, nil, 0, "", false)
		if commitErr != nil {
			sr.Aborted = true
			sr.Error = commitErr.Error()
			if sr.Incomplete {
				res.IncompleteSteps++
			}
			sr.ActiveStateKeys, sr.ActiveStateBytes = updatePeak()
			res.Steps = append(res.Steps, sr)
			res.ExecutedSteps++
			res.ErrorCount++
			res.Errors = append(res.Errors, StepError{
				StepIndex:   i,
				ExecutionID: execID,
				EventTimeMS: eventTimeMS,
				Message:     sr.Error,
			})
			if req.StopOnError {
				break
			}
			continue
		}

		triggers, signals := extractStepOutputs(outcome, sigCollector.snapshot(), ec, req.Rule.Contract)
		if outcome != nil {
			sr.RecordedSideEffects = outcome.RecordedSideEffects
			sr.IsolatedMutations = cloneMutations(outcome.IsolatedMutations)
		}

		if sr.Incomplete {
			// Fail-closed parity with production ProfileDetect: do not commit state
			// mutations, advance watermark, or emit outputs on DQL-incomplete steps.
			// RecordedSideEffects remain attached for analyst inspection.
			res.IncompleteSteps++
		} else {
			applyErr := applyIsolatedMutations(runCtx, isoStore, part, pt, i, outcome, &effectiveQuota, nowMS, eventTimeMS, stepWatermark)
			if applyErr != nil {
				sr.Aborted = true
				sr.Error = fmt.Sprintf("apply isolated state mutations: %v", applyErr)
				sr.ActiveStateKeys, sr.ActiveStateBytes = updatePeak()
				res.Steps = append(res.Steps, sr)
				res.ExecutedSteps++
				res.ErrorCount++
				res.Errors = append(res.Errors, StepError{
					StepIndex:   i,
					ExecutionID: execID,
					EventTimeMS: eventTimeMS,
					Message:     sr.Error,
				})
				if req.StopOnError {
					break
				}
				continue
			}
			sr.Triggers = triggers
			sr.Signals = signals
			for _, m := range sr.IsolatedMutations {
				totalMuts++
				if m.Kind == state.OpDelete {
					totalDels++
				} else {
					totalPuts++
				}
			}
		}

		res.TotalTriggers += len(sr.Triggers)
		res.TotalSignals += len(sr.Signals)
		sr.ActiveStateKeys, sr.ActiveStateBytes = updatePeak()
		res.Steps = append(res.Steps, sr)
		res.ExecutedSteps++
	}

	r.finalizeRunResult(runCtx, res, isoStore, partTrack, primaryPart, lastNowMS, durationsMS, totalDQL, totalMuts, totalPuts, totalDels, peakKeys, peakBytes, req.IncludeFinalSnapshot)
	return res, nil
}

type partitionTracker struct {
	key         state.PartitionKey
	watermarkMS int64
	activeKeys  int
	activeBytes int64
}

func (r *Runner) finalizeRunResult(
	ctx context.Context,
	res *RunResult,
	isoStore *state.MemoryStore,
	partTrack map[string]*partitionTracker,
	primaryPart state.PartitionKey,
	finalNowMS int64,
	durationsMS []float64,
	totalDQL int64,
	totalMuts, totalPuts, totalDels int,
	peakKeys int,
	peakBytes int64,
	includeFinalSnapshot bool,
) {
	if ctx == nil || ctx.Err() != nil {
		ctx = context.Background()
	}

	var (
		finalKeys  int
		finalBytes int64
		maxWM      int64
		nsCounts   = make(map[string]int)
		primaryTag = primaryPart.HashTag()
	)
	for tag, pt := range partTrack {
		snap, err := isoStore.ExportPartition(ctx, pt.key, finalNowMS)
		if err != nil {
			continue
		}
		k, b := countSnapshotLive(snap, finalNowMS)
		finalKeys += k
		finalBytes += b
		if snap.WatermarkMS > maxWM {
			maxWM = snap.WatermarkMS
		}
		for i := range snap.Records {
			if !snap.Records[i].IsExpired(finalNowMS) {
				nsCounts[snap.Records[i].Namespace]++
			}
		}
		if includeFinalSnapshot && tag == primaryTag {
			res.FinalSnapshot = snap
		}
	}
	if finalKeys > peakKeys {
		peakKeys = finalKeys
	}
	if finalBytes > peakBytes {
		peakBytes = finalBytes
	}

	res.Cost = computeCostMetrics(durationsMS, totalDQL, totalMuts, peakKeys, peakBytes)
	res.FinalState = StateSummary{
		ActiveKeys:     finalKeys,
		ActiveBytes:    finalBytes,
		PeakKeys:       peakKeys,
		PeakBytes:      peakBytes,
		TotalMutations: totalMuts,
		TotalPuts:      totalPuts,
		TotalDeletes:   totalDels,
		WatermarkMS:    maxWM,
		Partitions:     len(partTrack),
	}
	if len(nsCounts) > 0 {
		res.FinalState.NamespaceKeys = nsCounts
	}
}

func applyIsolatedMutations(
	ctx context.Context,
	isoStore *state.MemoryStore,
	part state.PartitionKey,
	pt *partitionTracker,
	stepIndex int,
	outcome *session.CommitOutcome,
	quota *state.QuotaConfig,
	nowMS, eventTimeMS, stepWatermarkMS int64,
) error {
	var muts []state.Mutation
	if outcome != nil {
		muts = outcome.IsolatedMutations
	}

	nextWM := eventTimeMS
	if stepWatermarkMS > nextWM {
		nextWM = stepWatermarkMS
	}
	advanceWM := nextWM > pt.watermarkMS && nextWM > 0

	if len(muts) == 0 && !advanceWM {
		return nil
	}

	lease, err := isoStore.AcquireLease(ctx, part, "arbiter-replay-sandbox", time.Minute, nowMS)
	if err != nil {
		return err
	}
	defer func() {
		_ = isoStore.ReleaseLease(context.Background(), lease)
	}()

	commitRes, err := isoStore.Commit(ctx, state.CommitRequest{
		Lease:             lease,
		ExecutionID:       fmt.Sprintf("__replay_apply_%d", stepIndex),
		Mutations:         muts,
		EffectiveQuota:    quota,
		NextWatermarkMS:   nextWM,
		AdvanceCheckpoint: advanceWM,
		NowMS:             nowMS,
		CooldownNowMS:     eventTimeMS,
	})
	if err != nil {
		return err
	}
	pt.activeKeys = commitRes.ActiveKeys
	pt.activeBytes = commitRes.ActiveBytes
	if commitRes.WatermarkMS > pt.watermarkMS {
		pt.watermarkMS = commitRes.WatermarkMS
	}
	return nil
}

func resolveIsolatedProfile(p execctx.ExecutionProfile) (execctx.ExecutionProfile, error) {
	if p == "" {
		return execctx.ProfileReplay, nil
	}
	if p == execctx.ProfileReplay || p == execctx.ProfileShadow {
		return p, nil
	}
	return "", fmt.Errorf("%w: got %q", ErrInvalidProfile, p)
}

func validateSteps(steps []Step) error {
	for i, s := range steps {
		if len(s.TimeRange) != 0 && len(s.TimeRange) != 2 {
			return fmt.Errorf("%w: step %d time_range must have length 0 or 2, got %d", ErrInvalidStep, i, len(s.TimeRange))
		}
		if len(s.TimeRange) == 2 && s.TimeRange[0] > s.TimeRange[1] {
			return fmt.Errorf("%w: step %d time_range start (%d) > end (%d)", ErrInvalidStep, i, s.TimeRange[0], s.TimeRange[1])
		}
		if s.EventTimeMS < 0 || s.NowMS < 0 {
			return fmt.Errorf("%w: step %d timestamps must be non-negative", ErrInvalidStep, i)
		}
	}
	return nil
}

func prepareSteps(steps []Step, sortByEventTime bool) []Step {
	cp := make([]Step, len(steps))
	copy(cp, steps)
	if sortByEventTime && len(cp) > 1 {
		sort.SliceStable(cp, func(i, j int) bool {
			return stepSortTime(cp[i]) < stepSortTime(cp[j])
		})
	}
	return cp
}

func stepSortTime(s Step) int64 {
	if s.EventTimeMS > 0 {
		return s.EventTimeMS
	}
	if len(s.TimeRange) == 2 && s.TimeRange[1] > 0 {
		return s.TimeRange[1]
	}
	return s.NowMS
}

type runIdentity struct {
	workspaceUUID string
	mode          string
	ruleID        string
	ruleVersion   uint64
	stateEpoch    uint64
	partitionKey  string
	scriptName    string
}

func resolveRunIdentity(
	reqWS, reqMode, reqRuleID, reqPartKey string,
	rule RuleSpec,
	snap *state.PartitionSnapshot,
) runIdentity {
	ws := reqWS
	if ws == "" && snap != nil && snap.Partition.WorkspaceUUID != "" {
		ws = snap.Partition.WorkspaceUUID
	}
	if ws == "" {
		ws = "replay-ws"
	}

	mode := reqMode
	if mode == "" && snap != nil && snap.Partition.Mode != "" {
		mode = snap.Partition.Mode
	}
	if mode == "" {
		mode = "replay"
	}

	ruleID := rule.RuleID
	if ruleID == "" && rule.Contract != nil && rule.Contract.ID != "" {
		ruleID = rule.Contract.ID
	}
	if ruleID == "" && reqRuleID != "" {
		ruleID = reqRuleID
	}
	if ruleID == "" && snap != nil && snap.Partition.RuleID != "" {
		ruleID = snap.Partition.RuleID
	}
	if ruleID == "" {
		ruleID = "replay-rule"
	}

	partKey := reqPartKey
	if partKey == "" && snap != nil && snap.Partition.PartitionKey != "" {
		partKey = snap.Partition.PartitionKey
	}
	if partKey == "" {
		partKey = "__rule__"
	}

	ruleVer := rule.RuleVersion
	if ruleVer == 0 && rule.Contract != nil && rule.Contract.Version > 0 {
		ruleVer = rule.Contract.Version
	}

	epoch := rule.StateEpoch
	if epoch == 0 && rule.Contract != nil && rule.Contract.StateEpoch > 0 {
		epoch = rule.Contract.StateEpoch
	}
	if epoch == 0 && snap != nil && snap.Partition.StateEpoch > 0 {
		epoch = snap.Partition.StateEpoch
	}
	if epoch == 0 {
		epoch = 1
	}

	scriptName := rule.Name
	if scriptName == "" {
		scriptName = ruleID + ".p"
	}

	return runIdentity{
		workspaceUUID: ws,
		mode:          mode,
		ruleID:        ruleID,
		ruleVersion:   ruleVer,
		stateEpoch:    epoch,
		partitionKey:  partKey,
		scriptName:    scriptName,
	}
}

func initialClockMS(steps []Step, snap *state.PartitionSnapshot) int64 {
	if len(steps) > 0 {
		nowMS, _ := resolveStepTimestamps(steps[0], 0)
		if nowMS > 0 {
			return nowMS
		}
	}
	if snap != nil && snap.CreatedAtMS > 0 {
		return snap.CreatedAtMS
	}
	return time.Now().UTC().UnixMilli()
}

func resolveStepTimestamps(step Step, prevNowMS int64) (nowMS, eventTimeMS int64) {
	switch {
	case step.EventTimeMS > 0:
		eventTimeMS = step.EventTimeMS
	case len(step.TimeRange) == 2 && step.TimeRange[1] > 0:
		eventTimeMS = step.TimeRange[1]
	case step.NowMS > 0:
		eventTimeMS = step.NowMS
	case prevNowMS > 0:
		eventTimeMS = prevNowMS
	default:
		eventTimeMS = time.Now().UTC().UnixMilli()
	}

	if step.NowMS > 0 {
		nowMS = step.NowMS
	} else {
		nowMS = eventTimeMS
	}
	return nowMS, eventTimeMS
}

func resolveStepWindow(step Step, eventTimeMS int64) execctx.TimeWindow {
	if len(step.TimeRange) == 2 {
		return execctx.TimeWindow{
			StartMS: step.TimeRange[0],
			EndMS:   step.TimeRange[1],
		}
	}
	return execctx.TimeWindow{
		StartMS: eventTimeMS,
		EndMS:   eventTimeMS,
	}
}

var wrappedSignalFnCache sync.Map // map[*runtimev2.Fn]*runtimev2.Fn

func wrapSignalEmitFn(orig *runtimev2.Fn) *runtimev2.Fn {
	if orig == nil || orig.Call == nil {
		return orig
	}
	if cached, ok := wrappedSignalFnCache.Load(orig); ok {
		return cached.(*runtimev2.Fn)
	}
	origCall := orig.Call
	cp := *orig
	cp.Call = func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		if err := origCall(ctx, expr); err != nil {
			return err
		}
		if ctx == nil {
			return nil
		}
		v, ok := ctx.PValue(pSignalCapture)
		if !ok || v == nil {
			return nil
		}
		collector, ok := v.(*signalCollector)
		if !ok || collector == nil {
			return nil
		}
		var meta signalMeta
		if n := len(ctx.Regs.Val); n > 0 {
			if m, ok := ctx.Regs.Val[n-1].V.(map[string]any); ok {
				meta.signalID, _ = m["signal_id"].(string)
				meta.outputID, _ = m["output_id"].(string)
				meta.signalName, _ = m["signal_name"].(string)
				meta.severity, _ = m["severity"].(string)
				if st, ok := m["stage"].(int64); ok && st >= 0 && st <= math.MaxUint8 {
					meta.stage = uint8(st)
				}
			}
		}
		collector.add(meta)
		return nil
	}
	actual, _ := wrappedSignalFnCache.LoadOrStore(orig, &cp)
	return actual.(*runtimev2.Fn)
}

func buildReplayFuncs(profile execctx.ExecutionProfile, custom map[string]*runtimev2.Fn) map[string]*runtimev2.Fn {
	upperBound := funcs.FuncsForProfile(profile)
	var fns map[string]*runtimev2.Fn
	if custom == nil {
		fns = upperBound
	} else {
		fns = make(map[string]*runtimev2.Fn, len(custom))
		for name, fn := range custom {
			if _, allowed := upperBound[name]; allowed {
				fns[name] = fn
			}
		}
	}
	if sigFn, ok := fns[funcs.FnSignalEmitDesc.Name]; ok && sigFn != nil {
		fns[funcs.FnSignalEmitDesc.Name] = wrapSignalEmitFn(sigFn)
	}
	return fns
}

func compileRule(
	scriptName string,
	rule RuleSpec,
	profile execctx.ExecutionProfile,
	cache *arbiter.ProgramCache,
) (*arbiter.CompiledScript, string, error) {
	var contractDigest string
	if rule.Contract != nil {
		report := contract.ValidateContract(rule.Contract)
		if !report.Valid {
			msg := "invalid contract"
			if len(report.Issues) > 0 {
				msg = fmt.Sprintf("%s: %s", report.Issues[0].Code, report.Issues[0].Message)
			}
			return nil, "", fmt.Errorf("%w: %s", ErrCompileFailed, msg)
		}
		contractDigest = rule.Contract.Digest()
	}

	if rule.Compiled != nil {
		return rule.Compiled, contractDigest, nil
	}
	if strings.TrimSpace(rule.Script) == "" {
		return nil, "", ErrEmptyScript
	}

	fns := buildReplayFuncs(profile, rule.Funcs)
	compileOpts := []arbiter.Opt{
		arbiter.WithEngineVM(),
		arbiter.WithProfile(profile),
		arbiter.WithFuncs(fns),
	}
	if contractDigest != "" {
		compileOpts = append(compileOpts, arbiter.WithContractDigest(contractDigest))
	}
	if cache != nil {
		compileOpts = append(compileOpts, arbiter.WithProgramCache(cache))
	}
	if rule.LanguageABI > 0 {
		compileOpts = append(compileOpts, arbiter.WithLanguageABI(rule.LanguageABI))
	}

	compiled, err := arbiter.Compile(scriptName, rule.Script, compileOpts...)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrCompileFailed, err)
	}
	return compiled, contractDigest, nil
}

type signalMeta struct {
	signalID   string
	outputID   string
	signalName string
	severity   string
	stage      uint8
}

type signalCollector struct {
	mu      sync.Mutex
	records []signalMeta
}

func (c *signalCollector) add(m signalMeta) {
	c.mu.Lock()
	if len(c.records) < maxCapturedSignalsPerStep {
		c.records = append(c.records, m)
	}
	c.mu.Unlock()
}

func (c *signalCollector) snapshot() []signalMeta {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.records) == 0 {
		return nil
	}
	out := make([]signalMeta, len(c.records))
	copy(out, c.records)
	return out
}

func withSignalCollector(c *signalCollector) arbiter.Opt {
	return func(cfg *arbiter.Config) {
		if cfg.Private == nil {
			cfg.Private = map[runtimev2.TaskP]any{}
		}
		cfg.Private[pSignalCapture] = c
	}
}

type ctxSignal struct {
	ctx context.Context
}

func (s ctxSignal) ExitSignal() bool {
	return s.ctx != nil && s.ctx.Err() != nil
}

func withRuntimeSignal(sig runtimev2.Signal) arbiter.Opt {
	return func(cfg *arbiter.Config) {
		cfg.Signal = sig
	}
}

func extractStepOutputs(
	outcome *session.CommitOutcome,
	capturedMeta []signalMeta,
	ec *execctx.Context,
	c *contract.Contract,
) ([]CapturedTrigger, []session.SignalRecord) {
	if outcome == nil {
		return nil, nil
	}

	var (
		triggers   []CapturedTrigger
		signals    []session.SignalRecord
		triggerOrd int
		signalIdx  int
	)

	for _, ef := range outcome.RecordedSideEffects {
		if ef.Action != string(execctx.SideEffectRecord) {
			continue
		}
		switch ef.FuncName {
		case "trigger":
			res := ef.Payload["result"]
			status, _ := ef.Payload["status"].(string)
			dimTags, _ := ef.Payload["dimension_tags"].(map[string]any)
			relatedData, _ := ef.Payload["related_data"].(map[string]any)
			checkWSUUID, _ := ef.Payload["check_workspace_uuid"].(string)
			data, _, err := trigger.BuildData(res, status, dimTags, relatedData, checkWSUUID)
			if err != nil {
				continue
			}
			triggers = append(triggers, CapturedTrigger{
				Ordinal:            triggerOrd,
				Result:             data.Result,
				Status:             data.Status,
				DimensionTags:      data.DimensionTags,
				RelatedData:        data.RelatedData,
				CheckWorkspaceUUID: data.CheckWorkspaceUUID,
			})
			triggerOrd++

		case "signal_emit":
			sig := session.SignalRecord{
				Ordinal:     signalIdx,
				SignalName:  ef.Target,
				Stage:       1,
				RuleID:      ec.RuleID,
				RuleVersion: ec.RuleVersion,
				ExecutionID: ec.ExecutionID,
				EntityID:    ec.EntityID,
				EventTimeMS: ec.EffectiveEventTimeMS(),
				Payload:     deepCopyMapAny(ef.Payload, 0),
			}
			if c != nil && c.Outputs.Signals != nil {
				if spec, ok := c.Outputs.Signals[ef.Target]; ok && spec.Stage > 0 {
					sig.Stage = spec.Stage
				}
			}
			if signalIdx < len(capturedMeta) {
				m := capturedMeta[signalIdx]
				if m.signalID != "" {
					sig.SignalID = m.signalID
				}
				if m.outputID != "" {
					sig.OutputID = m.outputID
				}
				if m.signalName != "" {
					sig.SignalName = m.signalName
				}
				sig.Severity = m.severity
				if m.stage > 0 {
					sig.Stage = m.stage
				}
			}
			signals = append(signals, sig)
			signalIdx++
		}
	}

	return triggers, signals
}

// DQL wrappers & fixture client

type dqlContextQuerier interface {
	QueryContext(ctx context.Context, pos token.LnColPos, q, qTyp string, limit, offset, slimit int64, timeRange []any, alignTime, disableSampling bool, uuids ...string) (map[string]any, error)
}

type countingDQL struct {
	inner     dql.DQL
	timeRange []int64
	calls     atomic.Int64
}

func (c *countingDQL) TimeRange() []int64 {
	if c.inner != nil {
		if tr := c.inner.TimeRange(); len(tr) == 2 {
			return tr
		}
	}
	if len(c.timeRange) == 2 {
		return append([]int64(nil), c.timeRange...)
	}
	return nil
}

func (c *countingDQL) Query(pos token.LnColPos, q, qTyp string, limit, offset, slimit int64, timeRange []any, alignTime, disableSampling bool, uuids ...string) (map[string]any, error) {
	c.calls.Add(1)
	return c.inner.Query(pos, q, qTyp, limit, offset, slimit, timeRange, alignTime, disableSampling, uuids...)
}

func (c *countingDQL) QueryContext(ctx context.Context, pos token.LnColPos, q, qTyp string, limit, offset, slimit int64, timeRange []any, alignTime, disableSampling bool, uuids ...string) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.calls.Add(1)
	if cq, ok := c.inner.(dqlContextQuerier); ok {
		return cq.QueryContext(ctx, pos, q, qTyp, limit, offset, slimit, timeRange, alignTime, disableSampling, uuids...)
	}
	return c.inner.Query(pos, q, qTyp, limit, offset, slimit, timeRange, alignTime, disableSampling, uuids...)
}

type countingDQLWithView struct {
	*countingDQL
	provider dql.DQLViewProvider
}

func (c *countingDQLWithView) QueryView(ctx context.Context, req dql.QueryRequest) (*dql.QueryView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.calls.Add(1)
	return c.provider.QueryView(ctx, req)
}

func wrapCountingDQL(inner dql.DQL, fallbackTimeRange []int64) (*atomic.Int64, dql.DQL) {
	if inner == nil {
		return nil, nil
	}
	cd := &countingDQL{
		inner:     inner,
		timeRange: append([]int64(nil), fallbackTimeRange...),
	}
	if vp, ok := inner.(dql.DQLViewProvider); ok {
		return &cd.calls, &countingDQLWithView{countingDQL: cd, provider: vp}
	}
	return &cd.calls, cd
}

type fixtureDQLClient struct {
	fixtures  map[string]map[string]any
	timeRange []int64
}

// NewFixtureDQLClient creates a read-only offline DQL client backed by static query fixtures.
// Queries match exact query strings first, then fall back to the "*" key if present.
// Returned maps are deep-copied on every call so scripts cannot mutate shared fixtures.
func NewFixtureDQLClient(fixtures map[string]map[string]any, timeRange []int64) dql.DQL {
	copied := make(map[string]map[string]any, len(fixtures))
	for k, v := range fixtures {
		copied[k] = deepCopyMapAny(v, 0)
	}
	return &fixtureDQLClient{
		fixtures:  copied,
		timeRange: append([]int64(nil), timeRange...),
	}
}

func (f *fixtureDQLClient) TimeRange() []int64 {
	if len(f.timeRange) == 2 {
		return append([]int64(nil), f.timeRange...)
	}
	return nil
}

func (f *fixtureDQLClient) Query(_ token.LnColPos, q, _ string, _, _, _ int64, _ []any, _, _ bool, _ ...string) (map[string]any, error) {
	if resp, ok := f.fixtures[q]; ok {
		return deepCopyMapAny(resp, 0), nil
	}
	if resp, ok := f.fixtures["*"]; ok {
		return deepCopyMapAny(resp, 0), nil
	}
	return map[string]any{
		"status_code": 200,
		"series":      []any{},
	}, nil
}

type timeRangeOnlyDQLClient struct {
	timeRange []int64
}

func (c *timeRangeOnlyDQLClient) TimeRange() []int64 {
	if len(c.timeRange) == 2 {
		return append([]int64(nil), c.timeRange...)
	}
	return nil
}

func (c *timeRangeOnlyDQLClient) Query(_ token.LnColPos, _, _ string, _, _, _ int64, _ []any, _, _ bool, _ ...string) (map[string]any, error) {
	return nil, errors.New("arbiter replay: no DQL client or fixtures configured for step")
}

func resolveStepDQL(ctx context.Context, step Step, stepIndex int, factory DQLClientFactory) (*atomic.Int64, dql.DQL, error) {
	if step.DQLClient != nil {
		counter, wrapped := wrapCountingDQL(step.DQLClient, step.TimeRange)
		return counter, wrapped, nil
	}
	if factory != nil {
		cli, err := factory(ctx, step, stepIndex)
		if err != nil {
			return nil, nil, err
		}
		if cli != nil {
			counter, wrapped := wrapCountingDQL(cli, step.TimeRange)
			return counter, wrapped, nil
		}
	}
	if len(step.DQLFixtures) > 0 {
		counter, wrapped := wrapCountingDQL(NewFixtureDQLClient(step.DQLFixtures, step.TimeRange), step.TimeRange)
		return counter, wrapped, nil
	}
	if len(step.TimeRange) == 2 {
		counter, wrapped := wrapCountingDQL(&timeRangeOnlyDQLClient{timeRange: step.TimeRange}, step.TimeRange)
		return counter, wrapped, nil
	}
	return nil, nil, nil
}

// Bounded stdout buffer

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newLimitedBuffer(limit int) *limitedBuffer {
	return &limitedBuffer{limit: limit}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return len(p), nil
	}
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) String() string  { return b.buf.String() }
func (b *limitedBuffer) Truncated() bool { return b.truncated }

// Cost and snapshot helpers

func computeCostMetrics(durations []float64, totalDQL int64, totalMuts int, peakKeys int, peakBytes int64) CostMetrics {
	m := CostMetrics{
		TotalDQLCalls:       totalDQL,
		TotalStateMutations: totalMuts,
		PeakStateKeys:       peakKeys,
		PeakStateBytes:      peakBytes,
	}
	if len(durations) == 0 {
		return m
	}
	sorted := make([]float64, len(durations))
	var sum float64
	for i, d := range durations {
		sorted[i] = d
		sum += d
	}
	sort.Float64s(sorted)
	m.TotalDurationMS = sum
	m.AvgDurationMS = sum / float64(len(sorted))
	m.P50DurationMS = percentileSorted(sorted, 0.50)
	m.P95DurationMS = percentileSorted(sorted, 0.95)
	m.MaxDurationMS = sorted[len(sorted)-1]
	return m
}

func percentileSorted(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[n-1]
	}
	idx := int(math.Ceil(p*float64(n))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return sorted[idx]
}

func countSnapshotLive(snap *state.PartitionSnapshot, nowMS int64) (int, int64) {
	if snap == nil {
		return 0, 0
	}
	var keys int
	var totalBytes int64
	for i := range snap.Records {
		rec := &snap.Records[i]
		if rec.IsExpired(nowMS) {
			continue
		}
		keys++
		totalBytes += int64(len(rec.Namespace)) + int64(len(rec.Key)) + int64(len(rec.Value)) + int64(len(rec.ValueType))
	}
	return keys, totalBytes
}

func cloneSnapshot(snap *state.PartitionSnapshot) *state.PartitionSnapshot {
	if snap == nil {
		return nil
	}
	cp := *snap
	if snap.Records != nil {
		cp.Records = make([]state.Record, len(snap.Records))
		for i := range snap.Records {
			cp.Records[i] = *snap.Records[i].Clone()
		}
	}
	if snap.Executions != nil {
		cp.Executions = make([]state.ExecutionReceipt, len(snap.Executions))
		for i := range snap.Executions {
			cp.Executions[i] = snap.Executions[i].Clone()
		}
	}
	if snap.Dedups != nil {
		cp.Dedups = make([]state.DedupEntry, len(snap.Dedups))
		for i := range snap.Dedups {
			cp.Dedups[i] = snap.Dedups[i].Clone()
		}
	}
	if snap.Cooldowns != nil {
		cp.Cooldowns = append([]state.CooldownEntry(nil), snap.Cooldowns...)
	}
	if snap.KeyVersions != nil {
		cp.KeyVersions = append([]state.KeyVersionEntry(nil), snap.KeyVersions...)
	}
	if snap.Deliveries != nil {
		cp.Deliveries = make([]state.DeliveryItem, len(snap.Deliveries))
		for i := range snap.Deliveries {
			cp.Deliveries[i] = snap.Deliveries[i].Clone()
		}
	}
	return &cp
}

func cloneMutations(src []state.Mutation) []state.Mutation {
	if len(src) == 0 {
		return nil
	}
	dst := make([]state.Mutation, len(src))
	for i, m := range src {
		if m.Value != nil {
			valCopy := make([]byte, len(m.Value))
			copy(valCopy, m.Value)
			m.Value = valCopy
		}
		dst[i] = m
	}
	return dst
}

func sha256Hex(s string) string {
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

const maxDeepCopyDepth = 64

func deepCopyMapAny(src map[string]any, depth int) map[string]any {
	if src == nil {
		return nil
	}
	if depth >= maxDeepCopyDepth {
		return map[string]any{}
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = deepCopyAny(v, depth+1)
	}
	return dst
}

func deepCopyAny(v any, depth int) any {
	if depth >= maxDeepCopyDepth {
		return nil
	}
	switch tv := v.(type) {
	case map[string]any:
		return deepCopyMapAny(tv, depth)
	case map[string]string:
		return maps.Clone(tv)
	case []any:
		cp := make([]any, len(tv))
		for i, elem := range tv {
			cp[i] = deepCopyAny(elem, depth+1)
		}
		return cp
	case []string:
		return append([]string(nil), tv...)
	case []byte:
		cp := make([]byte, len(tv))
		copy(cp, tv)
		return cp
	default:
		return v
	}
}
