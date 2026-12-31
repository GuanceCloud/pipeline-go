// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package replay

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"sort"
	"strings"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
)

// OutputKind identifies whether a detection output originated from trigger() or signal_emit().
type OutputKind string

const (
	OutputKindTrigger OutputKind = "trigger"
	OutputKindSignal  OutputKind = "signal"
)

// OutputItem is a normalized, JSON-serializable detection output (trigger or signal)
// used for Baseline-vs-Candidate comparison.
type OutputItem struct {
	Kind               OutputKind        `json:"kind"`
	StepIndex          int               `json:"step_index"`
	ExecutionID        string            `json:"execution_id"`
	EventTimeMS        int64             `json:"event_time_ms"`
	Ordinal            int               `json:"ordinal"`
	MatchKey           string            `json:"match_key"`
	Name               string            `json:"name,omitempty"`
	Severity           string            `json:"severity,omitempty"`
	Stage              uint8             `json:"stage,omitempty"`
	EntityID           string            `json:"entity_id,omitempty"`
	Result             any               `json:"result,omitempty"`
	DimensionTags      map[string]string `json:"dimension_tags,omitempty"`
	Payload            map[string]any    `json:"payload,omitempty"`
	CheckWorkspaceUUID string            `json:"check_workspace_uuid,omitempty"`
}

// MatchedOutput pairs an identical Baseline and Candidate detection output.
type MatchedOutput struct {
	StepIndex   int        `json:"step_index"`
	ExecutionID string     `json:"execution_id"`
	MatchKey    string     `json:"match_key"`
	Baseline    OutputItem `json:"baseline"`
	Candidate   OutputItem `json:"candidate"`
}

// ChangedOutput pairs a Baseline and Candidate detection output sharing the same
// step and match key whose severity/status, result, stage, or payload differs.
type ChangedOutput struct {
	StepIndex     int        `json:"step_index"`
	ExecutionID   string     `json:"execution_id"`
	MatchKey      string     `json:"match_key"`
	ChangedFields []string   `json:"changed_fields"`
	Baseline      OutputItem `json:"baseline"`
	Candidate     OutputItem `json:"candidate"`
}

// OutputSummary aggregates total trigger/signal counts and diff classifications.
type OutputSummary struct {
	BaselineTriggers  int `json:"baseline_triggers"`
	CandidateTriggers int `json:"candidate_triggers"`
	BaselineSignals   int `json:"baseline_signals"`
	CandidateSignals  int `json:"candidate_signals"`
	BaselineTotal     int `json:"baseline_total"`
	CandidateTotal    int `json:"candidate_total"`
	MatchedCount      int `json:"matched_count"`
	ChangedCount      int `json:"changed_count"`
	AddedCount        int `json:"added_count"`
	RemovedCount      int `json:"removed_count"`
}

// CostDelta reports Candidate minus Baseline resource cost differences.
type CostDelta struct {
	TotalDurationDeltaMS float64 `json:"total_duration_delta_ms"`
	P95DurationDeltaMS   float64 `json:"p95_duration_delta_ms"`
	DQLCallsDelta        int64   `json:"dql_calls_delta"`
	StateMutationsDelta  int     `json:"state_mutations_delta"`
	PeakStateKeysDelta   int     `json:"peak_state_keys_delta"`
	PeakStateBytesDelta  int64   `json:"peak_state_bytes_delta"`
}

// CostComparison compares Baseline vs Candidate execution latency, DQL, and state costs.
type CostComparison struct {
	Baseline  CostMetrics `json:"baseline"`
	Candidate CostMetrics `json:"candidate"`
	Delta     CostDelta   `json:"delta"`
}

// CompareRequest configures a side-by-side Baseline vs Candidate historical replay diff.
type CompareRequest struct {
	WorkspaceUUID        string                   `json:"workspace_uuid,omitempty"`
	Mode                 string                   `json:"mode,omitempty"`
	RuleID               string                   `json:"rule_id,omitempty"`
	PartitionKey         string                   `json:"partition_key,omitempty"`
	Profile              execctx.ExecutionProfile `json:"profile,omitempty"`
	Baseline             RuleSpec                 `json:"baseline"`
	Candidate            RuleSpec                 `json:"candidate"`
	Steps                []Step                   `json:"steps"`
	InitialSnapshot      *state.PartitionSnapshot `json:"initial_snapshot,omitempty"`
	Limits               Limits                   `json:"limits,omitempty"`
	StopOnError          bool                     `json:"stop_on_error,omitempty"`
	SortByEventTime      bool                     `json:"sort_by_event_time,omitempty"`
	IncludeStepDetails   bool                     `json:"include_step_details,omitempty"`
	IncludeFinalSnapshot bool                     `json:"include_final_snapshot,omitempty"`
	DQLFactory           DQLClientFactory         `json:"-"`
	ProgramCache         *arbiter.ProgramCache    `json:"-"`
}

// CompareReport is a JSON-serializable side-by-side Baseline vs Candidate replay diff report.
type CompareReport struct {
	Profile                  execctx.ExecutionProfile `json:"profile"`
	TotalSteps               int                      `json:"total_steps"`
	BaselineBinding          RuleBinding              `json:"baseline_binding"`
	CandidateBinding         RuleBinding              `json:"candidate_binding"`
	Summary                  OutputSummary            `json:"summary"`
	AddedOutputs             []OutputItem             `json:"added_outputs,omitempty"`
	RemovedOutputs           []OutputItem             `json:"removed_outputs,omitempty"`
	MatchedOutputs           []MatchedOutput          `json:"matched_outputs,omitempty"`
	ChangedOutputs           []ChangedOutput          `json:"changed_outputs,omitempty"`
	BaselineErrors           []StepError              `json:"baseline_errors,omitempty"`
	CandidateErrors          []StepError              `json:"candidate_errors,omitempty"`
	BaselineIncompleteSteps  int                      `json:"baseline_incomplete_steps"`
	CandidateIncompleteSteps int                      `json:"candidate_incomplete_steps"`
	IncompleteSteps          int                      `json:"incomplete_steps"`
	Cost                     CostComparison           `json:"cost"`
	BaselineState            StateSummary             `json:"baseline_state"`
	CandidateState           StateSummary             `json:"candidate_state"`
	BaselineRun              *RunResult               `json:"baseline_run,omitempty"`
	CandidateRun             *RunResult               `json:"candidate_run,omitempty"`
}

// Compare runs Baseline and Candidate rules over the exact same historical steps and
// initial state snapshot in isolated zero-side-effect sandboxes and returns a structured diff report.
func Compare(ctx context.Context, req CompareRequest) (*CompareReport, error) {
	return NewRunner().Compare(ctx, req)
}

// Compare runs Baseline and Candidate rules over the exact same historical steps and
// initial state snapshot using this Runner's defaults and ProgramCache.
func (r *Runner) Compare(ctx context.Context, req CompareRequest) (*CompareReport, error) {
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

	// Pre-compile both rules up front so a forbidden builtin or syntax error in Candidate
	// fails fast before running Baseline across thousands of historical steps.
	cache := req.ProgramCache
	if cache == nil {
		cache = r.cache
	}
	baseRule := req.Baseline
	baseID := resolveRunIdentity(req.WorkspaceUUID, req.Mode, req.RuleID, req.PartitionKey, baseRule, req.InitialSnapshot)
	baseCompiled, _, err := compileRule(baseID.scriptName, baseRule, profile, cache)
	if err != nil {
		return nil, fmt.Errorf("baseline compile: %w", err)
	}
	baseRule.Compiled = baseCompiled

	candRule := req.Candidate
	candID := resolveRunIdentity(req.WorkspaceUUID, req.Mode, req.RuleID, req.PartitionKey, candRule, req.InitialSnapshot)
	candCompiled, _, err := compileRule(candID.scriptName, candRule, profile, cache)
	if err != nil {
		return nil, fmt.Errorf("candidate compile: %w", err)
	}
	candRule.Compiled = candCompiled

	compareCtx := ctx
	var compareCancel context.CancelFunc
	if limits.totalTimeout > 0 {
		compareCtx, compareCancel = context.WithTimeout(ctx, limits.totalTimeout)
		defer compareCancel()
	}

	// Prepare steps once so Baseline and Candidate observe the exact same step ordering.
	steps := prepareSteps(req.Steps, req.SortByEventTime)

	// Per-run limits clear TotalTimeout because compareCtx already carries the combined deadline.
	perRunLimits := req.Limits.mergeDefaults(r.defaultLimits)
	perRunLimits.TotalTimeout = 0
	perRunLimits.TotalTimeoutMS = 0

	baselineRes, err := r.Run(compareCtx, RunRequest{
		WorkspaceUUID:        req.WorkspaceUUID,
		Mode:                 req.Mode,
		RuleID:               req.RuleID,
		PartitionKey:         req.PartitionKey,
		Profile:              profile,
		Rule:                 baseRule,
		Steps:                steps,
		InitialSnapshot:      req.InitialSnapshot,
		Limits:               perRunLimits,
		StopOnError:          req.StopOnError,
		SortByEventTime:      false,
		IncludeFinalSnapshot: req.IncludeFinalSnapshot,
		DQLFactory:           req.DQLFactory,
		ProgramCache:         req.ProgramCache,
	})
	if err != nil {
		return nil, fmt.Errorf("baseline replay: %w", err)
	}

	if err := compareCtx.Err(); err != nil {
		return nil, err
	}

	candidateRes, err := r.Run(compareCtx, RunRequest{
		WorkspaceUUID:        req.WorkspaceUUID,
		Mode:                 req.Mode,
		RuleID:               req.RuleID,
		PartitionKey:         req.PartitionKey,
		Profile:              profile,
		Rule:                 candRule,
		Steps:                steps,
		InitialSnapshot:      req.InitialSnapshot,
		Limits:               perRunLimits,
		StopOnError:          req.StopOnError,
		SortByEventTime:      false,
		IncludeFinalSnapshot: req.IncludeFinalSnapshot,
		DQLFactory:           req.DQLFactory,
		ProgramCache:         req.ProgramCache,
	})
	if err != nil {
		return nil, fmt.Errorf("candidate replay: %w", err)
	}

	report := DiffRuns(baselineRes, candidateRes)
	if req.IncludeStepDetails {
		report.BaselineRun = baselineRes
		report.CandidateRun = candidateRes
	}
	return report, nil
}

// DiffRuns computes a structured CompareReport from two completed RunResults.
func DiffRuns(baseline, candidate *RunResult) *CompareReport {
	report := &CompareReport{}
	if baseline == nil && candidate == nil {
		return report
	}
	if baseline == nil {
		baseline = &RunResult{}
	}
	if candidate == nil {
		candidate = &RunResult{}
	}

	report.Profile = candidate.Profile
	if report.Profile == "" {
		report.Profile = baseline.Profile
	}
	report.TotalSteps = max(baseline.TotalSteps, candidate.TotalSteps)
	report.BaselineBinding = baseline.Binding
	report.CandidateBinding = candidate.Binding
	report.BaselineErrors = append([]StepError(nil), baseline.Errors...)
	report.CandidateErrors = append([]StepError(nil), candidate.Errors...)
	report.BaselineIncompleteSteps = baseline.IncompleteSteps
	report.CandidateIncompleteSteps = candidate.IncompleteSteps
	report.BaselineState = baseline.FinalState
	report.CandidateState = candidate.FinalState
	report.Cost = CostComparison{
		Baseline:  baseline.Cost,
		Candidate: candidate.Cost,
		Delta: CostDelta{
			TotalDurationDeltaMS: candidate.Cost.TotalDurationMS - baseline.Cost.TotalDurationMS,
			P95DurationDeltaMS:   candidate.Cost.P95DurationMS - baseline.Cost.P95DurationMS,
			DQLCallsDelta:        candidate.Cost.TotalDQLCalls - baseline.Cost.TotalDQLCalls,
			StateMutationsDelta:  candidate.Cost.TotalStateMutations - baseline.Cost.TotalStateMutations,
			PeakStateKeysDelta:   candidate.Cost.PeakStateKeys - baseline.Cost.PeakStateKeys,
			PeakStateBytesDelta:  candidate.Cost.PeakStateBytes - baseline.Cost.PeakStateBytes,
		},
	}

	baseByStep := make(map[int]StepResult, len(baseline.Steps))
	candByStep := make(map[int]StepResult, len(candidate.Steps))
	stepIdxSet := make(map[int]struct{}, max(len(baseline.Steps), len(candidate.Steps)))
	for _, s := range baseline.Steps {
		baseByStep[s.StepIndex] = s
		stepIdxSet[s.StepIndex] = struct{}{}
	}
	for _, s := range candidate.Steps {
		candByStep[s.StepIndex] = s
		stepIdxSet[s.StepIndex] = struct{}{}
	}

	stepIndices := make([]int, 0, len(stepIdxSet))
	for idx := range stepIdxSet {
		stepIndices = append(stepIndices, idx)
	}
	sort.Ints(stepIndices)

	for _, stepIdx := range stepIndices {
		bStep, hasB := baseByStep[stepIdx]
		cStep, hasC := candByStep[stepIdx]
		if (hasB && bStep.Incomplete) || (hasC && cStep.Incomplete) {
			report.IncompleteSteps++
		}

		var bItems, cItems []OutputItem
		if hasB {
			bItems = extractStepOutputItems(bStep)
		}
		if hasC {
			cItems = extractStepOutputItems(cStep)
		}

		matched, changed, added, removed := diffStepOutputs(bItems, cItems)
		report.MatchedOutputs = append(report.MatchedOutputs, matched...)
		report.ChangedOutputs = append(report.ChangedOutputs, changed...)
		report.AddedOutputs = append(report.AddedOutputs, added...)
		report.RemovedOutputs = append(report.RemovedOutputs, removed...)
	}

	report.Summary = OutputSummary{
		BaselineTriggers:  baseline.TotalTriggers,
		CandidateTriggers: candidate.TotalTriggers,
		BaselineSignals:   baseline.TotalSignals,
		CandidateSignals:  candidate.TotalSignals,
		BaselineTotal:     baseline.TotalTriggers + baseline.TotalSignals,
		CandidateTotal:    candidate.TotalTriggers + candidate.TotalSignals,
		MatchedCount:      len(report.MatchedOutputs),
		ChangedCount:      len(report.ChangedOutputs),
		AddedCount:        len(report.AddedOutputs),
		RemovedCount:      len(report.RemovedOutputs),
	}

	return report
}

func extractStepOutputItems(sr StepResult) []OutputItem {
	total := len(sr.Triggers) + len(sr.Signals)
	if total == 0 {
		return nil
	}
	items := make([]OutputItem, 0, total)
	for _, tr := range sr.Triggers {
		items = append(items, OutputItem{
			Kind:               OutputKindTrigger,
			StepIndex:          sr.StepIndex,
			ExecutionID:        sr.ExecutionID,
			EventTimeMS:        sr.EventTimeMS,
			Ordinal:            tr.Ordinal,
			MatchKey:           triggerMatchKey(tr),
			Severity:           tr.Status,
			Result:             deepCopyAny(tr.Result, 0),
			DimensionTags:      maps.Clone(tr.DimensionTags),
			Payload:            deepCopyMapAny(tr.RelatedData, 0),
			CheckWorkspaceUUID: tr.CheckWorkspaceUUID,
		})
	}
	for _, sig := range sr.Signals {
		items = append(items, OutputItem{
			Kind:        OutputKindSignal,
			StepIndex:   sr.StepIndex,
			ExecutionID: sr.ExecutionID,
			EventTimeMS: sr.EventTimeMS,
			Ordinal:     sig.Ordinal,
			MatchKey:    signalMatchKey(sig),
			Name:        sig.SignalName,
			Severity:    sig.Severity,
			Stage:       sig.Stage,
			EntityID:    sig.EntityID,
			Payload:     deepCopyMapAny(sig.Payload, 0),
		})
	}
	return items
}

func triggerMatchKey(tr CapturedTrigger) string {
	var b strings.Builder
	b.WriteString("trigger|")
	if len(tr.DimensionTags) == 0 {
		b.WriteString("__default__")
	} else {
		keys := make([]string, 0, len(tr.DimensionTags))
		for k := range tr.DimensionTags {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for i, k := range keys {
			if i > 0 {
				b.WriteByte('&')
			}
			b.WriteString(url.QueryEscape(k))
			b.WriteByte('=')
			b.WriteString(url.QueryEscape(tr.DimensionTags[k]))
		}
	}
	if tr.CheckWorkspaceUUID != "" {
		b.WriteString("|ws=")
		b.WriteString(url.QueryEscape(tr.CheckWorkspaceUUID))
	}
	return b.String()
}

func signalMatchKey(sig session.SignalRecord) string {
	if sig.EntityID != "" {
		return "signal|" + sig.SignalName + "|entity=" + sig.EntityID
	}
	for _, k := range []string{"account_id", "source_ip", "employee", "entity_id", "principal_id", "host", "user"} {
		if v, ok := sig.Payload[k]; ok {
			if s, ok := v.(string); ok && s != "" {
				return "signal|" + sig.SignalName + "|" + k + "=" + s
			}
		}
	}
	return "signal|" + sig.SignalName
}

func diffStepOutputs(bItems, cItems []OutputItem) (
	matched []MatchedOutput,
	changed []ChangedOutput,
	added []OutputItem,
	removed []OutputItem,
) {
	if len(bItems) == 0 {
		if len(cItems) > 0 {
			added = append([]OutputItem(nil), cItems...)
		}
		return nil, nil, added, nil
	}
	if len(cItems) == 0 {
		removed = append([]OutputItem(nil), bItems...)
		return nil, nil, nil, removed
	}

	bByKey := make(map[string][]OutputItem)
	cByKey := make(map[string][]OutputItem)
	keySet := make(map[string]struct{})
	for _, item := range bItems {
		bByKey[item.MatchKey] = append(bByKey[item.MatchKey], item)
		keySet[item.MatchKey] = struct{}{}
	}
	for _, item := range cItems {
		cByKey[item.MatchKey] = append(cByKey[item.MatchKey], item)
		keySet[item.MatchKey] = struct{}{}
	}

	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, key := range keys {
		bl := bByKey[key]
		cl := cByKey[key]
		if len(bl) == 0 {
			added = append(added, cl...)
			continue
		}
		if len(cl) == 0 {
			removed = append(removed, bl...)
			continue
		}

		bUsed := make([]bool, len(bl))
		cUsed := make([]bool, len(cl))

		// Pass 1: pair exact matches first so reordering identical items never creates false diffs.
		for bi, bItem := range bl {
			for ci, cItem := range cl {
				if cUsed[ci] {
					continue
				}
				if len(diffOutputFields(bItem, cItem)) == 0 {
					bUsed[bi] = true
					cUsed[ci] = true
					matched = append(matched, MatchedOutput{
						StepIndex:   bItem.StepIndex,
						ExecutionID: bItem.ExecutionID,
						MatchKey:    key,
						Baseline:    bItem,
						Candidate:   cItem,
					})
					break
				}
			}
		}

		// Pass 2: pair remaining unmatched items sharing the same MatchKey as ChangedOutputs.
		var bRem, cRem []OutputItem
		for bi, item := range bl {
			if !bUsed[bi] {
				bRem = append(bRem, item)
			}
		}
		for ci, item := range cl {
			if !cUsed[ci] {
				cRem = append(cRem, item)
			}
		}

		pairCount := min(len(bRem), len(cRem))
		for i := 0; i < pairCount; i++ {
			bItem := bRem[i]
			cItem := cRem[i]
			changed = append(changed, ChangedOutput{
				StepIndex:     bItem.StepIndex,
				ExecutionID:   bItem.ExecutionID,
				MatchKey:      key,
				ChangedFields: diffOutputFields(bItem, cItem),
				Baseline:      bItem,
				Candidate:     cItem,
			})
		}
		if len(bRem) > pairCount {
			removed = append(removed, bRem[pairCount:]...)
		}
		if len(cRem) > pairCount {
			added = append(added, cRem[pairCount:]...)
		}
	}

	return matched, changed, added, removed
}

func diffOutputFields(a, b OutputItem) []string {
	var fields []string
	if a.Severity != b.Severity {
		fields = append(fields, "severity")
	}
	if a.Kind == OutputKindSignal && a.Stage != b.Stage {
		fields = append(fields, "stage")
	}
	if a.Kind == OutputKindTrigger && canonicalJSON(a.Result) != canonicalJSON(b.Result) {
		fields = append(fields, "result")
	}
	if canonicalStringMap(a.DimensionTags) != canonicalStringMap(b.DimensionTags) {
		fields = append(fields, "dimension_tags")
	}
	if canonicalAnyMap(a.Payload) != canonicalAnyMap(b.Payload) {
		fields = append(fields, "payload")
	}
	if a.CheckWorkspaceUUID != b.CheckWorkspaceUUID {
		fields = append(fields, "check_workspace_uuid")
	}
	return fields
}

func canonicalJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%#v", v)
	}
	return string(raw)
}

func canonicalStringMap(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	return canonicalJSON(m)
}

func canonicalAnyMap(m map[string]any) string {
	if len(m) == 0 {
		return "{}"
	}
	return canonicalJSON(m)
}
