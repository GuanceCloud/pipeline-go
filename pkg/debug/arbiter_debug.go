// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"fmt"
	"maps"
	"reflect"
	"strings"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	arbfuncs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	dffunc "github.com/GuanceCloud/pipeline-go/pkg/arbiter/df-func"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/logging"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/request"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	ptfuncs "github.com/GuanceCloud/pipeline-go/ptinput/funcs"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	plengine "github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

// DebugRunArbiter executes an Arbiter script on demand inside a Fuel/memory/step-bounded
// sandbox with mockable DQL, bounded trigger/push_log/stdout capture, and outbound
// network disabled by default.
func DebugRunArbiter(req ArbiterDebugRequest) ArbiterDebugResult {
	abi := resolveABI(req.LanguageABI, req.Wave1)
	name := scriptNameOrDefault(req.Name)
	fuelLimit := clampFuel(req.Fuel)
	maxStringBytes := clampMaxStringBytes(req.MaxStringBytes)
	maxSteps := clampMaxSteps(req.MaxSteps)
	if !req.CaptureTrace && req.MaxSteps <= 0 {
		maxSteps = MaxAllowedSteps
	}
	maxCallDepth := clampMaxCallDepth(req.MaxCallDepth)
	slowThresholdNs := clampSlowThreshold(req.SlowThresholdNs)
	topN := clampProfileTopN(req.ProfileTopN)

	incDisasm := req.IncludeDisasm
	incSSA := req.IncludeSSA
	inspect := InspectArbiter(InspectRequest{
		Name:          name,
		Script:        req.Script,
		LanguageABI:   abi,
		IncludeDisasm: &incDisasm,
		IncludeSSA:    &incSSA,
		ExtraPatterns: req.ExtraPatterns,
	})

	res := ArbiterDebugResult{
		Inspect:   inspect,
		FuelLimit: fuelLimit,
	}
	if !inspect.OK {
		if len(inspect.Diagnostics) > 0 {
			res.Error = inspect.Diagnostics[0].Message
		} else {
			res.Error = "arbiter script inspection failed"
		}
		return res
	}

	reg, regErr := arbiterRegistryWithExtraPatterns(req.ExtraPatterns)
	if regErr != nil {
		diag := diagnosticFromError(regErr, "grok_audit")
		res.Inspect.OK = false
		res.Inspect.Diagnostics = append(res.Inspect.Diagnostics, diag)
		res.Error = diag.Message
		return res
	}
	prog, compErr := compileArbiterProgramWithFuncs(name, req.Script, arbfuncs.Funcs, reg, abi, false, true)
	if compErr != nil {
		diag := diagnosticFromError(compErr, "compiler")
		res.Inspect.OK = false
		res.Inspect.Diagnostics = append(res.Inspect.Diagnostics, diag)
		res.Error = diag.Message
		return res
	}

	// Freeze a single default time range across VM / Legacy / CompareScript runs so
	// dql_timerange_get() stays deterministic during A/B comparison.
	effectiveTimeRange := req.DQLTimeRange
	if len(effectiveTimeRange) != 2 && req.DQLClient == nil {
		end := time.Now().UnixMilli()
		start := end - int64(15*time.Minute/time.Millisecond)
		effectiveTimeRange = []int64{start, end}
	}

	envCfg := arbiterRunEnvConfig{
		dqlClient:            req.DQLClient,
		dqlMocks:             req.DQLMocks,
		dqlTimeRange:         effectiveTimeRange,
		httpClient:           req.HTTPClient,
		logWriter:            req.LogWriter,
		dfCall:               req.DFCall,
		ipDB:                 req.IPDB,
		allowOutboundNetwork: req.AllowOutboundNetwork,
	}

	vmSnap, trace, vmErr := executeArbiterVM(
		prog, envCfg,
		fuelLimit, maxCallDepth, maxStringBytes, maxSteps,
		req.CaptureTrace, req.SnapshotLocals, true,
	)

	res.Triggers = vmSnap.triggers
	res.TriggersTruncated = vmSnap.triggersTruncated
	res.PushLogs = vmSnap.pushLogs
	res.PushLogsTruncated = vmSnap.pushLogsTruncated
	res.Stdout = vmSnap.stdout
	res.Options = vmSnap.options
	res.DurationNs = vmSnap.durationNs
	res.FuelUsed = computeFuelUsed(fuelLimit, trace, vmErr)
	res.TraceTruncated = trace != nil && trace.Truncated
	res.BuiltinProfile = ExtractBuiltinProfile(trace, slowThresholdNs, topN)
	if req.CaptureTrace {
		res.Trace = trace
	}
	if vmErr != nil {
		res.OK = false
		res.Error = vmErr.Error()
	} else {
		res.OK = true
	}

	if req.CompareLegacy {
		res.LegacyCompare = runArbiterLegacyCompare(
			name, req.Script, arbiterLegacyFuncsWithExtraPatterns(req.ExtraPatterns), inspect.MinLanguageABI,
			vmSnap, vmErr, envCfg,
		)
	}

	if strings.TrimSpace(req.CompareScript) != "" {
		res.ScriptCompare = runArbiterScriptCompare(
			name, req.CompareScript, req.ExtraPatterns, arbfuncs.Funcs, reg, abi,
			vmSnap, envCfg,
			fuelLimit, maxCallDepth, maxStringBytes,
		)
	}

	return res
}

type arbiterRunEnvConfig struct {
	dqlClient            dql.DQL
	dqlMocks             map[string]map[string]any
	dqlTimeRange         []int64
	httpClient           request.HTTPCli
	logWriter            logging.Writer
	dfCall               dffunc.DFCall
	ipDB                 ipdb.IPdb
	allowOutboundNetwork bool
}

type arbiterRunHandles struct {
	private map[runtimev2.TaskP]any
	tr      *trigger.Trigger
	logRec  *recordingLogWriter
	stdout  *boundedBuffer
	options *opt.Option
}

func newArbiterRunHandles(cfg arbiterRunEnvConfig) *arbiterRunHandles {
	tr := trigger.NewTr()
	logRec := newRecordingLogWriter(cfg.logWriter)
	stdout := newBoundedBuffer(maxCapturedStdoutBytes)
	options := opt.NewOption()

	dqlCli := cfg.dqlClient
	if dqlCli == nil {
		dqlCli = NewMockDQLClient(cfg.dqlMocks, cfg.dqlTimeRange)
	}

	httpCli := cfg.httpClient
	if httpCli == nil {
		if cfg.allowOutboundNetwork {
			httpCli = request.NewHTTPClient(10 * time.Second)
		} else {
			httpCli = blockedHTTPClient{}
		}
	}

	dfCli := cfg.dfCall
	if dfCli == nil {
		dfCli = blockedDFCall{}
	}

	priv := map[runtimev2.TaskP]any{
		arbfuncs.PDQLCli:     dqlCli,
		arbfuncs.PTrigger:    tr,
		arbfuncs.PLogWriter:  logRec,
		arbfuncs.PStdout:     stdout,
		arbfuncs.POptions:    options,
		arbfuncs.PHTTPClient: httpCli,
		arbfuncs.PCallFunc:   dfCli,
	}
	if cfg.ipDB != nil {
		priv[arbfuncs.PGeoIPDB] = cfg.ipDB
	}

	return &arbiterRunHandles{
		private: priv,
		tr:      tr,
		logRec:  logRec,
		stdout:  stdout,
		options: options,
	}
}

type arbiterSnapshot struct {
	triggers          []trigger.Data
	triggersTruncated bool
	pushLogs          []PushLogEntry
	pushLogsTruncated bool
	stdout            string
	options           *opt.Option
	durationNs        int64
	errStr            string
}

func snapshotArbiter(h *arbiterRunHandles, durationNs int64, runErr error) arbiterSnapshot {
	rawTrigs := h.tr.Result()
	var trigs []trigger.Data
	trigsTruncated := false
	if len(rawTrigs) > 0 {
		limit := len(rawTrigs)
		if limit > maxCapturedTriggers {
			limit = maxCapturedTriggers
			trigsTruncated = true
		}
		trigs = make([]trigger.Data, limit)
		for i := 0; i < limit; i++ {
			t := rawTrigs[i]
			trigs[i] = trigger.Data{
				Result:             sanitizeDebugValue(t.Result),
				Status:             t.Status,
				DimensionTags:      cloneStringMap(t.DimensionTags),
				RelatedData:        sanitizeDebugMap(t.RelatedData),
				CheckWorkspaceUUID: t.CheckWorkspaceUUID,
			}
		}
	}

	var optSnap *opt.Option
	if h.options != nil && h.options.GetTriggerKeepalive() != 0 {
		cp := *h.options
		optSnap = &cp
	}

	snap := arbiterSnapshot{
		triggers:          trigs,
		triggersTruncated: trigsTruncated,
		pushLogs:          h.logRec.Entries(),
		pushLogsTruncated: h.logRec.Truncated(),
		stdout:            h.stdout.String(),
		options:           optSnap,
		durationNs:        durationNs,
	}
	if runErr != nil {
		snap.errStr = runErr.Error()
	}
	return snap
}

func executeArbiterVM(
	prog *vm.Program,
	envCfg arbiterRunEnvConfig,
	fuelLimit int64,
	maxCallDepth int,
	maxStringBytes int,
	maxSteps int,
	captureLocals bool,
	snapshotLocals bool,
	withTrace bool,
) (snap arbiterSnapshot, trace *vm.ExecutionTrace, execErr error) {
	h := newArbiterRunHandles(envCfg)

	defer func() {
		if r := recover(); r != nil {
			execErr = fmt.Errorf("arbiter vm sandbox panic recovered: %v", r)
			snap = snapshotArbiter(h, snap.durationNs, execErr)
		}
	}()

	v := vm.Acquire()
	defer vm.Release(v)

	execOpts := vm.ExecOptions{
		Fuel:           fuelLimit,
		MaxCallDepth:   maxCallDepth,
		MaxStringBytes: maxStringBytes,
		PrivateV2:      h.private,
	}

	start := time.Now()
	if withTrace {
		trace, execErr = v.ExecuteTrace(prog, execOpts, vm.TraceOptions{
			MaxSteps:              maxSteps,
			CaptureLocals:         captureLocals,
			CaptureLocalsSnapshot: snapshotLocals,
			CaptureBuiltins:       true,
			CaptureTiming:         true,
			MaxValueBytes:         defaultTraceValueCap,
		})
	} else {
		execErr = v.Execute(prog, execOpts)
	}
	durNs := time.Since(start).Nanoseconds()
	if trace != nil && trace.DurationNS > 0 {
		durNs = trace.DurationNS
	}

	return snapshotArbiter(h, durNs, execErr), trace, execErr
}

func runArbiterLegacyCompare(
	name, src string,
	fns map[string]*runtimev2.Fn,
	minLanguageABI int,
	vmSnap arbiterSnapshot,
	vmErr error,
	envCfg arbiterRunEnvConfig,
) *LegacyCompareResult {
	cmp := &LegacyCompareResult{
		VMDurationNs: vmSnap.durationNs,
		VMError:      vmSnap.errStr,
	}
	if minLanguageABI > int(parser.LanguageABILegacy) {
		cmp.SkippedReason = "script uses Wave 1 syntax (min_language_abi=2), which is not supported by Legacy AST"
		return cmp
	}
	if isSandboxLimitError(vmErr) {
		cmp.SkippedReason = "skipped legacy AST execution because VM hit sandbox resource limit"
		return cmp
	}

	legacyScript, lErr := plengine.ParseV2(name, src, maps.Clone(fns))
	if lErr != nil {
		cmp.LegacyError = lErr.Error()
		cmp.Diffs = []CompareDiff{{
			Scope:  "error",
			Left:   lErr.Error(),
			Right:  vmSnap.errStr,
			Detail: "legacy arbiter compile failed while VM compiled cleanly",
		}}
		return cmp
	}
	if strings.Contains(src, "dql") {
		arbfuncs.PlanCalls(legacyScript.Stmts, fns, nil)
	}

	legSnap, runErr := executeArbiterLegacy(legacyScript, envCfg)
	cmp.LegacyDurationNs = legSnap.durationNs
	if runErr != nil {
		cmp.LegacyError = runErr.Error()
	}

	diffs := diffArbiterSnapshots(legSnap, vmSnap, false)
	cmp.Diffs = diffs
	cmp.ParityOK = len(diffs) == 0
	return cmp
}

func executeArbiterLegacy(script *runtimev2.Script, envCfg arbiterRunEnvConfig) (snap arbiterSnapshot, runErr error) {
	h := newArbiterRunHandles(envCfg)
	defer func() {
		if r := recover(); r != nil {
			runErr = fmt.Errorf("arbiter legacy panic recovered: %v", r)
			snap = snapshotArbiter(h, snap.durationNs, runErr)
		}
	}()

	sig := &deadlineSignal{deadline: time.Now().Add(defaultLegacyTimeout)}
	start := time.Now()
	if plErr := script.Run(sig, runtimev2.WithPrivate(h.private)); plErr != nil {
		runErr = plErr
	}
	durNs := time.Since(start).Nanoseconds()
	return snapshotArbiter(h, durNs, runErr), runErr
}

func runArbiterScriptCompare(
	name, candidateSrc string,
	extraPatterns map[string]string,
	fns map[string]*runtimev2.Fn,
	reg *vm.FunctionRegistry,
	abi parser.LanguageABI,
	oldSnap arbiterSnapshot,
	envCfg arbiterRunEnvConfig,
	fuelLimit int64,
	maxCallDepth int,
	maxStringBytes int,
) *ScriptCompareResult {
	cmp := &ScriptCompareResult{
		OldDurationNs: oldSnap.durationNs,
		OldError:      oldSnap.errStr,
	}
	if safetyDiag := checkScriptGrokSafety(name, candidateSrc, nil, extraPatterns, abi); safetyDiag != nil {
		cmp.NewError = safetyDiag.Message
		cmp.Diffs = []CompareDiff{{
			Scope:  "error",
			Left:   oldSnap.errStr,
			Right:  safetyDiag.Message,
			Detail: "candidate script failed Grok safety audit",
		}}
		return cmp
	}
	newProg, compErr := compileArbiterProgramWithFuncs(name, candidateSrc, fns, reg, abi, false, false)
	if compErr != nil {
		cmp.NewError = compErr.Error()
		cmp.Diffs = []CompareDiff{{
			Scope:  "error",
			Left:   oldSnap.errStr,
			Right:  compErr.Error(),
			Detail: "candidate script failed to compile",
		}}
		return cmp
	}

	newSnap, _, _ := executeArbiterVM(newProg, envCfg, fuelLimit, maxCallDepth, maxStringBytes, 0, false, false, false)
	cmp.NewDurationNs = newSnap.durationNs
	cmp.NewError = newSnap.errStr

	diffs := diffArbiterSnapshots(oldSnap, newSnap, true)
	cmp.Diffs = diffs
	cmp.Matched = len(diffs) == 0
	return cmp
}

func diffArbiterSnapshots(left, right arbiterSnapshot, strictErrors bool) []CompareDiff {
	var diffs []CompareDiff

	leftHasErr := left.errStr != ""
	rightHasErr := right.errStr != ""
	if leftHasErr != rightHasErr {
		diffs = append(diffs, CompareDiff{
			Scope:  "error",
			Left:   left.errStr,
			Right:  right.errStr,
			Detail: "execution error mismatch",
		})
	} else if strictErrors && leftHasErr && normalizeCompareError(left.errStr) != normalizeCompareError(right.errStr) {
		diffs = append(diffs, CompareDiff{
			Scope:  "error",
			Left:   left.errStr,
			Right:  right.errStr,
			Detail: "different runtime errors",
		})
	}
	if !reflect.DeepEqual(left.triggers, right.triggers) || left.triggersTruncated != right.triggersTruncated {
		diffs = append(diffs, CompareDiff{
			Scope:  "trigger",
			Left:   left.triggers,
			Right:  right.triggers,
			Detail: fmt.Sprintf("triggers differ (left=%d, right=%d)", len(left.triggers), len(right.triggers)),
		})
	}
	if !reflect.DeepEqual(left.pushLogs, right.pushLogs) || left.pushLogsTruncated != right.pushLogsTruncated {
		diffs = append(diffs, CompareDiff{
			Scope:  "push_log",
			Left:   left.pushLogs,
			Right:  right.pushLogs,
			Detail: fmt.Sprintf("push_logs differ (left=%d, right=%d)", len(left.pushLogs), len(right.pushLogs)),
		})
	}
	if left.stdout != right.stdout {
		diffs = append(diffs, CompareDiff{
			Scope: "stdout",
			Left:  left.stdout,
			Right: right.stdout,
		})
	}
	if !reflect.DeepEqual(left.options, right.options) {
		diffs = append(diffs, CompareDiff{
			Scope: "options",
			Left:  left.options,
			Right: right.options,
		})
	}
	return diffs
}

// DebugBatchCompare executes old_script vs new_script across a batch of inputs
// (Pipeline points or Arbiter mock runs) for safe AI/human rule upgrades.
func DebugBatchCompare(req BatchCompareRequest) BatchCompareResult {
	prof, err := vm.ParseEvalProfile(req.Profile, vm.ProfilePipelineV1)
	if err != nil {
		return BatchCompareResult{OK: false, Error: err.Error()}
	}
	abi := resolveABI(req.LanguageABI, req.Wave1)
	fuelLimit := clampFuel(req.Fuel)
	maxStringBytes := clampMaxStringBytes(req.MaxStringBytes)

	profName := "pipeline"
	if prof == vm.ProfileArbiterV2 {
		profName = "arbiter"
	}
	res := BatchCompareResult{
		Profile: profName,
	}

	if strings.TrimSpace(req.OldScript) == "" || strings.TrimSpace(req.NewScript) == "" {
		res.Error = "both old_script and new_script are required"
		return res
	}

	if prof == vm.ProfileArbiterV2 {
		return runArbiterBatchCompare(req, res, abi, fuelLimit, maxStringBytes)
	}
	return runPipelineBatchCompare(req, res, abi, fuelLimit, maxStringBytes)
}

func runPipelineBatchCompare(
	req BatchCompareRequest,
	res BatchCompareResult,
	abi parser.LanguageABI,
	fuelLimit int64,
	maxStringBytes int,
) BatchCompareResult {
	if len(req.Inputs) == 0 {
		res.Error = "inputs must contain at least one PipelineInput"
		return res
	}
	if len(req.Inputs) > maxBatchCompareCases {
		res.Error = fmt.Sprintf("inputs count %d exceeds max limit %d", len(req.Inputs), maxBatchCompareCases)
		return res
	}

	if safetyDiag := checkScriptGrokSafety("old.p", req.OldScript, nil, nil, abi); safetyDiag != nil {
		res.Error = fmt.Sprintf("old_script grok safety audit: %s", safetyDiag.Message)
		return res
	}
	if safetyDiag := checkScriptGrokSafety("new.p", req.NewScript, nil, nil, abi); safetyDiag != nil {
		res.Error = fmt.Sprintf("new_script grok safety audit: %s", safetyDiag.Message)
		return res
	}

	reg, _, legacyDispatch := sandboxedPipelineFuncs()
	oldProg, err := compilePipelineProgram("old.p", req.OldScript, nil, reg, abi, false)
	if err != nil {
		res.Error = fmt.Sprintf("compile old_script: %v", err)
		return res
	}
	newProg, err := compilePipelineProgram("new.p", req.NewScript, nil, reg, abi, false)
	if err != nil {
		res.Error = fmt.Sprintf("compile new_script: %v", err)
		return res
	}

	res.TotalCases = len(req.Inputs)
	res.Cases = make([]BatchCompareCase, 0, len(req.Inputs))

	for i, in := range req.Inputs {
		cat := in.Category
		if cat == point.UnknownCategory {
			cat = point.Logging
		}
		baseTime := time.Now()
		if in.TimeNs != 0 {
			baseTime = time.Unix(0, in.TimeNs)
		}

		oldSchema := buildDebugFieldSchema(oldProg, cat)
		ptfuncs.BindVMProgramSchema(oldProg, oldSchema)
		newSchema := buildDebugFieldSchema(newProg, cat)
		ptfuncs.BindVMProgramSchema(newProg, newSchema)

		oldSnap, _, _ := executePipelineVM(
			oldProg, oldSchema, legacyDispatch,
			clonePipelineInput(in), cat, baseTime, req.LogOption, req.DisableStatusMapping, nil, nil,
			fuelLimit, DefaultMaxCallDepth, maxStringBytes, 0, false, false, false,
		)
		newSnap, _, _ := executePipelineVM(
			newProg, newSchema, legacyDispatch,
			clonePipelineInput(in), cat, baseTime, req.LogOption, req.DisableStatusMapping, nil, nil,
			fuelLimit, DefaultMaxCallDepth, maxStringBytes, 0, false, false, false,
		)

		diffs, fDiff := diffPipelineSnapshots(oldSnap, newSnap, true)
		cmp := ScriptCompareResult{
			Matched:       len(diffs) == 0,
			Diffs:         diffs,
			OldDurationNs: oldSnap.durationNs,
			NewDurationNs: newSnap.durationNs,
			OldError:      oldSnap.errStr,
			NewError:      newSnap.errStr,
		}
		if fDiff != nil && !fDiff.IsEmpty() {
			cmp.FieldDiff = fDiff
		}
		if cmp.Matched {
			res.Matches++
		} else {
			res.Mismatches++
		}
		res.Cases = append(res.Cases, BatchCompareCase{Index: i, Compare: cmp})
	}

	res.OK = true
	return res
}

func runArbiterBatchCompare(
	req BatchCompareRequest,
	res BatchCompareResult,
	abi parser.LanguageABI,
	fuelLimit int64,
	maxStringBytes int,
) BatchCompareResult {
	runs := req.ArbiterRuns
	if len(runs) == 0 {
		runs = []ArbiterBatchCase{{}}
	}
	if len(runs) > maxBatchCompareCases {
		res.Error = fmt.Sprintf("arbiter_runs count %d exceeds max limit %d", len(runs), maxBatchCompareCases)
		return res
	}

	if safetyDiag := checkScriptGrokSafety("old.p", req.OldScript, nil, nil, abi); safetyDiag != nil {
		res.Error = fmt.Sprintf("old_script grok safety audit: %s", safetyDiag.Message)
		return res
	}
	if safetyDiag := checkScriptGrokSafety("new.p", req.NewScript, nil, nil, abi); safetyDiag != nil {
		res.Error = fmt.Sprintf("new_script grok safety audit: %s", safetyDiag.Message)
		return res
	}

	reg := arbfuncs.BuildArbiterVMRegistry(nil)
	oldProg, err := compileArbiterProgramWithFuncs("old.p", req.OldScript, arbfuncs.Funcs, reg, abi, false, false)
	if err != nil {
		res.Error = fmt.Sprintf("compile old_script: %v", err)
		return res
	}
	newProg, err := compileArbiterProgramWithFuncs("new.p", req.NewScript, arbfuncs.Funcs, reg, abi, false, false)
	if err != nil {
		res.Error = fmt.Sprintf("compile new_script: %v", err)
		return res
	}

	res.TotalCases = len(runs)
	res.Cases = make([]BatchCompareCase, 0, len(runs))

	for i, c := range runs {
		tr := c.DQLTimeRange
		if len(tr) != 2 && c.DQLClient == nil {
			end := time.Now().UnixMilli()
			tr = []int64{end - int64(15*time.Minute/time.Millisecond), end}
		}
		envCfg := arbiterRunEnvConfig{
			dqlClient:    c.DQLClient,
			dqlMocks:     c.DQLMocks,
			dqlTimeRange: tr,
		}
		oldSnap, _, _ := executeArbiterVM(oldProg, envCfg, fuelLimit, DefaultMaxCallDepth, maxStringBytes, 0, false, false, false)
		newSnap, _, _ := executeArbiterVM(newProg, envCfg, fuelLimit, DefaultMaxCallDepth, maxStringBytes, 0, false, false, false)

		diffs := diffArbiterSnapshots(oldSnap, newSnap, true)
		cmp := ScriptCompareResult{
			Matched:       len(diffs) == 0,
			Diffs:         diffs,
			OldDurationNs: oldSnap.durationNs,
			NewDurationNs: newSnap.durationNs,
			OldError:      oldSnap.errStr,
			NewError:      newSnap.errStr,
		}
		if cmp.Matched {
			res.Matches++
		} else {
			res.Mismatches++
		}
		res.Cases = append(res.Cases, BatchCompareCase{Index: i, Compare: cmp})
	}

	res.OK = true
	return res
}
