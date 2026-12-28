// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

// Package debug provides opt-in, on-demand static inspection, Grok NFA auditing,
// sandboxed execution debugging/profiling/tracing, Legacy-vs-VM and A/B script
// comparison, and full 120-builtin Engine & Web Playground wiring for Guance Cloud
// Pipeline and Arbiter scripts.
//
// Everything in this package is strictly opt-in and imposes zero overhead on
// production Run / RunBatch execution paths.
package debug

import (
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/lang"
	dffunc "github.com/GuanceCloud/pipeline-go/pkg/arbiter/df-func"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/logging"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/request"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/pipeline-go/ptinput/refertable"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/inspect"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

const (
	// DefaultFuel is the default deterministic VM instruction/loop budget.
	DefaultFuel int64 = 100_000
	// MaxAllowedFuel is the hard upper bound on caller-requested fuel.
	MaxAllowedFuel int64 = 1_000_000

	// DefaultMaxStringBytes bounds VM string allocations in sandboxed runs (1 MiB).
	DefaultMaxStringBytes = 1 << 20
	// MaxAllowedStringBytes is the hard upper bound on caller-requested string budget (16 MiB).
	MaxAllowedStringBytes = 16 << 20

	// DefaultMaxSteps bounds recorded ExecutionTrace steps in sandboxed runs.
	DefaultMaxSteps = 2_000
	// MaxAllowedSteps is the hard upper bound on caller-requested max steps.
	MaxAllowedSteps = 5_000

	// DefaultMaxCallDepth bounds VM call recursion depth.
	DefaultMaxCallDepth = 64
	// MaxAllowedCallDepth is the hard upper bound on caller-requested call depth.
	MaxAllowedCallDepth = 256

	// DefaultSlowThresholdNs flags builtins whose max single-call duration meets or exceeds 100 us.
	DefaultSlowThresholdNs int64 = 100_000
	// DefaultProfileTopN limits BuiltinProfile entries returned by default.
	DefaultProfileTopN = 20

	maxCapturedTriggers  = 256
	defaultScriptName    = "main.p"
	defaultTraceValueCap = 4096
	defaultLegacyTimeout = 500 * time.Millisecond
	maxBatchCompareCases = 128
)

// FieldDiff, FieldEntry, and FieldChange alias platypus/pkg/inspect's JSON diff
// types so debug API responses and Engine/Playground responses share one schema.
type (
	FieldDiff   = inspect.FieldDiff
	FieldEntry  = inspect.FieldEntry
	FieldChange = inspect.FieldChange
)

// Diagnostic describes a syntax or compile-time error with 1-based source coordinates.
type Diagnostic struct {
	Line    int    `json:"line"`
	Col     int    `json:"col"`
	Message string `json:"message"`
	Source  string `json:"source"` // "parser" or "compiler"
}

// GrokAuditEntry records static Grok NFA audit metrics for a single grok() call.
type GrokAuditEntry struct {
	Script                string            `json:"script,omitempty"`
	Line                  int               `json:"line"`
	Col                   int               `json:"col"`
	Target                string            `json:"target,omitempty"`
	Pattern               string            `json:"pattern"`
	Expanded              string            `json:"expanded,omitempty"`
	ExpandedBytes         int               `json:"expanded_bytes,omitempty"`
	Valid                 bool              `json:"valid"`
	DynamicExtraPatterns  bool              `json:"dynamic_extra_patterns,omitempty"`
	CompileError          string            `json:"compile_error,omitempty"`
	NumInst               int               `json:"num_inst"`
	NumCaptureGroups      int               `json:"num_capture_groups,omitempty"`
	NamedCaptures         int               `json:"named_captures,omitempty"`
	AnchoredStart         bool              `json:"anchored_start"`
	AnchoredEnd           bool              `json:"anchored_end,omitempty"`
	WildcardCount         int               `json:"wildcard_count"`
	MaxBitStateInputBytes int               `json:"max_bitstate_input_bytes"`
	Risk                  string            `json:"risk"` // "low", "medium", "high", "critical"
	Warnings              []string          `json:"warnings,omitempty"`
	Suggestions           []string          `json:"suggestions,omitempty"`
	MatchNames            []string          `json:"match_names,omitempty"`
	TypedVars             map[string]string `json:"typed_vars,omitempty"`
}

// InspectRequest configures InspectPipeline and InspectArbiter.
type InspectRequest struct {
	Name          string             `json:"name,omitempty"`
	Script        string             `json:"script"`
	Wave1         *bool              `json:"wave1,omitempty"`
	LanguageABI   parser.LanguageABI `json:"language_abi,omitempty"`
	IncludeDisasm *bool              `json:"include_disasm,omitempty"` // nil defaults to true on Inspect*
	IncludeSSA    *bool              `json:"include_ssa,omitempty"`    // nil defaults to true on Inspect*
	ExtraPatterns map[string]string  `json:"extra_patterns,omitempty"`
	Scripts       map[string]string  `json:"scripts,omitempty"` // companion scripts for Pipeline use()
}

// InspectReport holds the static pre-publish inspection result for a script.
type InspectReport struct {
	OK             bool             `json:"ok"`
	Profile        string           `json:"profile"` // "pipeline" or "arbiter"
	LanguageABI    int              `json:"language_abi"`
	MinLanguageABI int              `json:"min_language_abi"`
	InputKeys      []string         `json:"input_keys,omitempty"`
	OutputKeys     []string         `json:"output_keys,omitempty"`
	Effects        string           `json:"effects"`
	InstCountNoOpt int              `json:"inst_count_no_opt,omitempty"`
	InstCountOpt   int              `json:"inst_count_opt,omitempty"`
	SavedInsts     int              `json:"saved_insts,omitempty"`
	SavedPct       float64          `json:"saved_pct,omitempty"`
	DisasmNoOpt    string           `json:"disasm_no_opt,omitempty"`
	DisasmOpt      string           `json:"disasm_opt,omitempty"`
	SSAIR          string           `json:"ssa_ir,omitempty"`
	Diagnostics    []Diagnostic     `json:"diagnostics,omitempty"`
	GrokAudit      []GrokAuditEntry `json:"grok_audit,omitempty"`
}

// BuiltinProfile summarizes runtime invocation counts and timings for one builtin,
// extracted from ExecutionTrace builtin events (zero production overhead).
type BuiltinProfile struct {
	Name    string `json:"name"`
	Calls   int    `json:"calls"`
	TotalNs int64  `json:"total_ns"`
	MaxNs   int64  `json:"max_ns"`
	AvgNs   int64  `json:"avg_ns"`
	Slow    bool   `json:"slow,omitempty"`
}

// SubPointSnapshot is a JSON-serializable view of a sub-point emitted by create_point().
type SubPointSnapshot struct {
	Category    string            `json:"category,omitempty"`
	Measurement string            `json:"measurement,omitempty"`
	TimeNs      int64             `json:"time_ns,omitempty"`
	Tags        map[string]string `json:"tags,omitempty"`
	Fields      map[string]any    `json:"fields,omitempty"`
}

// PushLogEntry captures one push_log() invocation during an Arbiter debug run.
type PushLogEntry struct {
	Index string `json:"index,omitempty"`
	Data  any    `json:"data"`
}

// CompareDiff describes a single structured difference in Legacy-vs-VM or script A/B comparison.
type CompareDiff struct {
	Scope  string `json:"scope"` // "error", "dropped", "measurement", "time", "tag", "field", "sub_point", "trigger", "push_log", "stdout", "options"
	Key    string `json:"key,omitempty"`
	Left   any    `json:"left,omitempty"`
	Right  any    `json:"right,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// LegacyCompareResult summarizes Legacy AST vs Register VM parity on the same input.
type LegacyCompareResult struct {
	ParityOK         bool          `json:"parity_ok"`
	Diffs            []CompareDiff `json:"diffs,omitempty"`
	FieldDiff        *FieldDiff    `json:"field_diff,omitempty"`
	LegacyDurationNs int64         `json:"legacy_duration_ns"`
	VMDurationNs     int64         `json:"vm_duration_ns"`
	LegacyError      string        `json:"legacy_error,omitempty"`
	VMError          string        `json:"vm_error,omitempty"`
	SkippedReason    string        `json:"skipped_reason,omitempty"`
}

// ScriptCompareResult summarizes baseline (old) vs candidate (new) script execution on the same input.
type ScriptCompareResult struct {
	Matched       bool          `json:"matched"`
	Diffs         []CompareDiff `json:"diffs,omitempty"`
	FieldDiff     *FieldDiff    `json:"field_diff,omitempty"`
	OldDurationNs int64         `json:"old_duration_ns"`
	NewDurationNs int64         `json:"new_duration_ns"`
	OldError      string        `json:"old_error,omitempty"`
	NewError      string        `json:"new_error,omitempty"`
}

// PipelineInput defines the initial point payload for DebugRunPipeline.
type PipelineInput struct {
	Measurement string            `json:"measurement,omitempty"`
	Category    point.Category    `json:"category,omitempty"`
	Tags        map[string]string `json:"tags,omitempty"`
	Fields      map[string]any    `json:"fields,omitempty"`
	TimeNs      int64             `json:"time_ns,omitempty"`
}

// PipelineDebugRequest configures DebugRunPipeline.
type PipelineDebugRequest struct {
	Name                 string             `json:"name,omitempty"`
	Script               string             `json:"script"`
	Scripts              map[string]string  `json:"scripts,omitempty"`
	Wave1                *bool              `json:"wave1,omitempty"`
	LanguageABI          parser.LanguageABI `json:"language_abi,omitempty"`
	Input                PipelineInput      `json:"input"`
	LogOption            *lang.LogOption    `json:"log_option,omitempty"`
	DisableStatusMapping bool               `json:"disable_status_mapping,omitempty"`
	ExtraPatterns        map[string]string  `json:"extra_patterns,omitempty"`

	// Sandbox limits (all bounded by safe defaults).
	Fuel                 int64 `json:"fuel,omitempty"`
	MaxStringBytes       int   `json:"max_string_bytes,omitempty"`
	MaxSteps             int   `json:"max_steps,omitempty"`
	MaxCallDepth         int   `json:"max_call_depth,omitempty"`
	AllowOutboundNetwork bool  `json:"allow_outbound_network,omitempty"`

	// Profiling, tracing, and static artifact options.
	SlowThresholdNs int64 `json:"slow_threshold_ns,omitempty"`
	ProfileTopN     int   `json:"profile_top_n,omitempty"`
	CaptureTrace    bool  `json:"capture_trace,omitempty"`
	SnapshotLocals  bool  `json:"snapshot_locals,omitempty"`
	IncludeDisasm   bool  `json:"include_disasm,omitempty"`
	IncludeSSA      bool  `json:"include_ssa,omitempty"`

	// Optional A/B comparisons.
	CompareLegacy bool   `json:"compare_legacy,omitempty"`
	CompareScript string `json:"compare_script,omitempty"`

	// Optional Go-caller enrichment dependencies (not serialized to JSON).
	IPDB     ipdb.IPdb                `json:"-"`
	RefTable refertable.PlReferTables `json:"-"`
}

// PipelineDebugResult is the unified JSON-serializable debug report for a Pipeline run.
type PipelineDebugResult struct {
	OK             bool                 `json:"ok"`
	Inspect        InspectReport        `json:"inspect"`
	Measurement    string               `json:"measurement,omitempty"`
	TimeNs         int64                `json:"time_ns,omitempty"`
	Tags           map[string]string    `json:"tags,omitempty"`
	Fields         map[string]any       `json:"fields,omitempty"`
	Dropped        bool                 `json:"dropped,omitempty"`
	SubPoints      []SubPointSnapshot   `json:"sub_points,omitempty"`
	Diff           *FieldDiff           `json:"diff,omitempty"`
	DurationNs     int64                `json:"duration_ns"`
	FuelLimit      int64                `json:"fuel_limit"`
	FuelUsed       int64                `json:"fuel_used"`
	TraceTruncated bool                 `json:"trace_truncated,omitempty"`
	BuiltinProfile []BuiltinProfile     `json:"builtin_profile,omitempty"`
	Trace          *vm.ExecutionTrace   `json:"trace,omitempty"`
	LegacyCompare  *LegacyCompareResult `json:"legacy_compare,omitempty"`
	ScriptCompare  *ScriptCompareResult `json:"script_compare,omitempty"`
	Error          string               `json:"error,omitempty"`
}

// ArbiterDebugRequest configures DebugRunArbiter.
type ArbiterDebugRequest struct {
	Name          string             `json:"name,omitempty"`
	Script        string             `json:"script"`
	Wave1         *bool              `json:"wave1,omitempty"`
	LanguageABI   parser.LanguageABI `json:"language_abi,omitempty"`
	ExtraPatterns map[string]string  `json:"extra_patterns,omitempty"`

	// Sandbox limits (all bounded by safe defaults).
	Fuel                 int64 `json:"fuel,omitempty"`
	MaxStringBytes       int   `json:"max_string_bytes,omitempty"`
	MaxSteps             int   `json:"max_steps,omitempty"`
	MaxCallDepth         int   `json:"max_call_depth,omitempty"`
	AllowOutboundNetwork bool  `json:"allow_outbound_network,omitempty"`

	// Mock / custom runtime dependencies for Arbiter execution.
	DQLMocks     map[string]map[string]any `json:"dql_mocks,omitempty"`
	DQLTimeRange []int64                   `json:"dql_time_range,omitempty"`
	DQLClient    dql.DQL                   `json:"-"`
	HTTPClient   request.HTTPCli           `json:"-"`
	LogWriter    logging.Writer            `json:"-"`
	DFCall       dffunc.DFCall             `json:"-"`
	IPDB         ipdb.IPdb                 `json:"-"`

	// Profiling, tracing, and static artifact options.
	SlowThresholdNs int64 `json:"slow_threshold_ns,omitempty"`
	ProfileTopN     int   `json:"profile_top_n,omitempty"`
	CaptureTrace    bool  `json:"capture_trace,omitempty"`
	SnapshotLocals  bool  `json:"snapshot_locals,omitempty"`
	IncludeDisasm   bool  `json:"include_disasm,omitempty"`
	IncludeSSA      bool  `json:"include_ssa,omitempty"`

	// Optional A/B comparisons.
	CompareLegacy bool   `json:"compare_legacy,omitempty"`
	CompareScript string `json:"compare_script,omitempty"`
}

// ArbiterDebugResult is the unified JSON-serializable debug report for an Arbiter run.
type ArbiterDebugResult struct {
	OK                bool                 `json:"ok"`
	Inspect           InspectReport        `json:"inspect"`
	Triggers          []trigger.Data       `json:"triggers,omitempty"`
	TriggersTruncated bool                 `json:"triggers_truncated,omitempty"`
	PushLogs          []PushLogEntry       `json:"push_logs,omitempty"`
	PushLogsTruncated bool                 `json:"push_logs_truncated,omitempty"`
	Stdout            string               `json:"stdout,omitempty"`
	Options           *opt.Option          `json:"options,omitempty"`
	DurationNs        int64                `json:"duration_ns"`
	FuelLimit         int64                `json:"fuel_limit"`
	FuelUsed          int64                `json:"fuel_used"`
	TraceTruncated    bool                 `json:"trace_truncated,omitempty"`
	BuiltinProfile    []BuiltinProfile     `json:"builtin_profile,omitempty"`
	Trace             *vm.ExecutionTrace   `json:"trace,omitempty"`
	LegacyCompare     *LegacyCompareResult `json:"legacy_compare,omitempty"`
	ScriptCompare     *ScriptCompareResult `json:"script_compare,omitempty"`
	Error             string               `json:"error,omitempty"`
}

// ArbiterBatchCase defines one input case for Arbiter batch A/B script comparison.
type ArbiterBatchCase struct {
	DQLMocks     map[string]map[string]any `json:"dql_mocks,omitempty"`
	DQLTimeRange []int64                   `json:"dql_time_range,omitempty"`
	DQLClient    dql.DQL                   `json:"-"`
}

// BatchCompareRequest configures DebugBatchCompare for Pipeline or Arbiter rule upgrades.
type BatchCompareRequest struct {
	Profile              string             `json:"profile,omitempty"` // "pipeline" (default) or "arbiter"
	OldScript            string             `json:"old_script"`
	NewScript            string             `json:"new_script"`
	Wave1                *bool              `json:"wave1,omitempty"`
	LanguageABI          parser.LanguageABI `json:"language_abi,omitempty"`
	Inputs               []PipelineInput    `json:"inputs,omitempty"`
	ArbiterRuns          []ArbiterBatchCase `json:"arbiter_runs,omitempty"`
	Fuel                 int64              `json:"fuel,omitempty"`
	MaxStringBytes       int                `json:"max_string_bytes,omitempty"`
	MaxSteps             int                `json:"max_steps,omitempty"`
	DisableStatusMapping bool               `json:"disable_status_mapping,omitempty"`
	LogOption            *lang.LogOption    `json:"log_option,omitempty"`
}

// BatchCompareCase summarizes one input case in BatchCompareResult.
type BatchCompareCase struct {
	Index   int                 `json:"index"`
	Compare ScriptCompareResult `json:"compare"`
}

// BatchCompareResult summarizes old_script vs new_script regression diffs over a batch.
type BatchCompareResult struct {
	OK         bool               `json:"ok"`
	Profile    string             `json:"profile"`
	TotalCases int                `json:"total_cases"`
	Matches    int                `json:"matches"`
	Mismatches int                `json:"mismatches"`
	Cases      []BatchCompareCase `json:"cases,omitempty"`
	Error      string             `json:"error,omitempty"`
}

// ExtractBuiltinProfile aggregates per-builtin call counts, total/max/avg durations,
// and slow flags from ExecutionTrace builtin steps. Results are sorted by TotalNs DESC,
// MaxNs DESC, Calls DESC, Name ASC and capped to topN (when topN > 0).
func ExtractBuiltinProfile(trace *vm.ExecutionTrace, slowThresholdNs int64, topN int) []BuiltinProfile {
	if trace == nil || len(trace.Steps) == 0 {
		return nil
	}
	if slowThresholdNs <= 0 {
		slowThresholdNs = DefaultSlowThresholdNs
	}

	agg := make(map[string]*BuiltinProfile, 8)
	for i := range trace.Steps {
		b := trace.Steps[i].Builtin
		if b == nil || b.Name == "" {
			continue
		}
		dur := b.DurationNS
		if dur < 0 {
			dur = 0
		}
		entry, ok := agg[b.Name]
		if !ok {
			entry = &BuiltinProfile{Name: b.Name}
			agg[b.Name] = entry
		}
		entry.Calls++
		entry.TotalNs += dur
		if dur > entry.MaxNs {
			entry.MaxNs = dur
		}
	}
	if len(agg) == 0 {
		return nil
	}

	out := make([]BuiltinProfile, 0, len(agg))
	for _, entry := range agg {
		if entry.Calls > 0 {
			entry.AvgNs = entry.TotalNs / int64(entry.Calls)
		}
		entry.Slow = entry.MaxNs >= slowThresholdNs
		out = append(out, *entry)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].TotalNs != out[j].TotalNs {
			return out[i].TotalNs > out[j].TotalNs
		}
		if out[i].MaxNs != out[j].MaxNs {
			return out[i].MaxNs > out[j].MaxNs
		}
		if out[i].Calls != out[j].Calls {
			return out[i].Calls > out[j].Calls
		}
		return out[i].Name < out[j].Name
	})

	if topN > 0 && len(out) > topN {
		out = out[:topN]
	}
	return out
}

func resolveABI(abi parser.LanguageABI, wave1 *bool) parser.LanguageABI {
	if abi >= parser.LanguageABILegacy {
		return abi
	}
	if wave1 != nil {
		if *wave1 {
			return parser.LanguageABIWave1
		}
		return parser.LanguageABILegacy
	}
	return parser.LanguageABIWave1
}

func boolOrDefault(v *bool, def bool) bool {
	if v == nil {
		return def
	}
	return *v
}

func scriptNameOrDefault(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return defaultScriptName
	}
	return name
}

func clampFuel(requested int64) int64 {
	if requested <= 0 {
		return DefaultFuel
	}
	if requested > MaxAllowedFuel {
		return MaxAllowedFuel
	}
	return requested
}

func clampMaxStringBytes(requested int) int {
	if requested <= 0 {
		return DefaultMaxStringBytes
	}
	if requested > MaxAllowedStringBytes {
		return MaxAllowedStringBytes
	}
	return requested
}

func clampMaxSteps(requested int) int {
	if requested <= 0 {
		return DefaultMaxSteps
	}
	if requested > MaxAllowedSteps {
		return MaxAllowedSteps
	}
	return requested
}

func clampMaxCallDepth(requested int) int {
	if requested <= 0 {
		return DefaultMaxCallDepth
	}
	if requested > MaxAllowedCallDepth {
		return MaxAllowedCallDepth
	}
	return requested
}

func clampSlowThreshold(requested int64) int64 {
	if requested <= 0 {
		return DefaultSlowThresholdNs
	}
	return requested
}

func clampProfileTopN(requested int) int {
	if requested <= 0 {
		return DefaultProfileTopN
	}
	return requested
}

func computeFuelUsed(fuelLimit int64, trace *vm.ExecutionTrace, execErr error) int64 {
	if fuelLimit <= 0 {
		return 0
	}
	if errors.Is(execErr, vm.ErrFuelExhausted) || (execErr != nil && strings.Contains(execErr.Error(), vm.ErrFuelExhausted.Error())) {
		return fuelLimit
	}
	if trace == nil || len(trace.Steps) == 0 {
		return 0
	}
	for i := len(trace.Steps) - 1; i >= 0; i-- {
		if trace.Steps[i].FuelRemaining != nil {
			used := fuelLimit - *trace.Steps[i].FuelRemaining
			if used < 0 {
				return 0
			}
			return used
		}
	}
	return 0
}

func isSandboxLimitError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, vm.ErrFuelExhausted) ||
		errors.Is(err, vm.ErrMemoryLimitExceeded) ||
		errors.Is(err, vm.ErrCallDepthExceeded) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, vm.ErrFuelExhausted.Error()) ||
		strings.Contains(msg, vm.ErrMemoryLimitExceeded.Error()) ||
		strings.Contains(msg, vm.ErrCallDepthExceeded.Error())
}

func diagnosticsFromPlErrors(errs []*errchain.PlError, source string) []Diagnostic {
	if len(errs) == 0 {
		return nil
	}
	out := make([]Diagnostic, 0, len(errs))
	for _, pe := range errs {
		if pe == nil {
			continue
		}
		d := Diagnostic{
			Message: pe.Err,
			Source:  source,
		}
		if len(pe.PosChain) > 0 {
			d.Line = pe.PosChain[0].Ln
			d.Col = pe.PosChain[0].Col
		}
		if d.Message == "" {
			d.Message = pe.Error()
		}
		out = append(out, d)
	}
	return out
}

func diagnosticFromError(err error, source string) Diagnostic {
	if err == nil {
		return Diagnostic{Source: source}
	}
	var plErr *errchain.PlError
	if errors.As(err, &plErr) && plErr != nil {
		d := Diagnostic{
			Message: plErr.Err,
			Source:  source,
		}
		if len(plErr.PosChain) > 0 {
			d.Line = plErr.PosChain[0].Ln
			d.Col = plErr.PosChain[0].Col
		}
		if d.Message == "" {
			d.Message = plErr.Error()
		}
		return d
	}
	return Diagnostic{
		Message: err.Error(),
		Source:  source,
	}
}

func copySortedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	cp := make([]string, len(in))
	copy(cp, in)
	sort.Strings(cp)
	return cp
}

type deadlineSignal struct {
	deadline time.Time
}

func (d *deadlineSignal) ExitSignal() bool {
	return time.Now().After(d.deadline)
}
