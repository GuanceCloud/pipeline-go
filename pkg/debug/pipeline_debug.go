// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/constants"
	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	ptfuncs "github.com/GuanceCloud/pipeline-go/ptinput/funcs"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/pipeline-go/ptinput/refertable"
	"github.com/GuanceCloud/platypus/pkg/ast"
	plengine "github.com/GuanceCloud/platypus/pkg/engine"
	plruntime "github.com/GuanceCloud/platypus/pkg/engine/runtime"
	plinspect "github.com/GuanceCloud/platypus/pkg/inspect"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

var errPosPrefixRE = regexp.MustCompile(`^[^:\s]+:\d+:\d+:\s*`)

// normalizeCompareError strips leading "script.p:line:col: " position prefixes
// so VM-vs-VM comparisons match identical runtime errors across old.p/new.p
// while still flagging genuinely different runtime errors.
func normalizeCompareError(msg string) string {
	s := strings.TrimSpace(msg)
	for {
		trimmed := errPosPrefixRE.ReplaceAllString(s, "")
		if trimmed == s {
			return s
		}
		s = strings.TrimSpace(trimmed)
	}
}

// DebugRunPipeline executes a Pipeline script on demand inside a Fuel/memory/step-bounded
// sandbox (no outbound network by default), returning:
//   - Embedded InspectReport (syntax/compile diagnostics, Grok NFA audit, ABI/keys/effects, optional disasm/SSA)
//   - Final output point state (measurement, time, tags, fields, dropped, sub-points) and structured FieldDiff
//   - Builtin Profiling TopN (calls, total_ns, max_ns, slow flag) extracted from ExecutionTrace
//   - TraceTruncated flag indicating whether MaxSteps truncated trace/profile collection
//   - Optional ExecutionTrace (when CaptureTrace is true)
//   - Optional Legacy AST vs VM parity comparison (when CompareLegacy is true)
//   - Optional old-vs-new script comparison (when CompareScript is non-empty)
func DebugRunPipeline(req PipelineDebugRequest) PipelineDebugResult {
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
	inspect := InspectPipeline(InspectRequest{
		Name:          name,
		Script:        req.Script,
		LanguageABI:   abi,
		IncludeDisasm: &incDisasm,
		IncludeSSA:    &incSSA,
		ExtraPatterns: req.ExtraPatterns,
		Scripts:       req.Scripts,
	})

	res := PipelineDebugResult{
		Inspect:   inspect,
		FuelLimit: fuelLimit,
	}
	if !inspect.OK {
		if len(inspect.Diagnostics) > 0 {
			res.Error = inspect.Diagnostics[0].Message
		} else {
			res.Error = "pipeline script inspection failed"
		}
		return res
	}

	baseReg, legacyCallMap, legacyDispatch := selectPipelineRegistry(req.AllowOutboundNetwork)
	reg, regErr := pipelineRegistryWithExtraPatterns(baseReg, req.ExtraPatterns)
	if regErr != nil {
		diag := diagnosticFromError(regErr, "grok_audit")
		res.Inspect.OK = false
		res.Inspect.Diagnostics = append(res.Inspect.Diagnostics, diag)
		res.Error = diag.Message
		return res
	}
	prog, compErr := compilePipelineProgram(name, req.Script, req.Scripts, reg, abi, true)
	if compErr != nil {
		diag := diagnosticFromError(compErr, "compiler")
		res.Inspect.OK = false
		res.Inspect.Diagnostics = append(res.Inspect.Diagnostics, diag)
		res.Error = diag.Message
		return res
	}

	cat := req.Input.Category
	if cat == point.UnknownCategory {
		cat = point.Logging
	}
	baseTime := time.Now()
	if req.Input.TimeNs != 0 {
		baseTime = time.Unix(0, req.Input.TimeNs)
	}

	schema := buildDebugFieldSchema(prog, cat)
	ptfuncs.BindVMProgramSchema(prog, schema)

	beforePlpt := buildPipelinePt(req.Input, cat, baseTime, req.DisableStatusMapping, req.IPDB, req.RefTable)
	beforeCombined := combineRawPointMap(beforePlpt.Fields(), beforePlpt.Tags())

	vmSnap, trace, vmErr := executePipelineVM(
		prog, schema, legacyDispatch,
		req.Input, cat, baseTime, req.LogOption, req.DisableStatusMapping, req.IPDB, req.RefTable,
		fuelLimit, maxCallDepth, maxStringBytes, maxSteps, req.CaptureTrace, req.SnapshotLocals, true,
	)

	res.Measurement = vmSnap.measurement
	res.TimeNs = vmSnap.timeNs
	res.Tags = vmSnap.tags
	res.Fields = vmSnap.fields
	res.Dropped = vmSnap.dropped
	res.SubPoints = vmSnap.subPoints
	res.DurationNs = vmSnap.durationNs
	res.FuelUsed = computeFuelUsed(fuelLimit, trace, vmErr)
	res.TraceTruncated = trace != nil && trace.Truncated
	res.BuiltinProfile = ExtractBuiltinProfile(trace, slowThresholdNs, topN)
	res.Diff = sanitizeFieldDiff(plinspect.ComputeFieldDiff(beforeCombined, combineRawPointMap(vmSnap.rawFields, vmSnap.tags)))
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
		res.LegacyCompare = runPipelineLegacyCompare(
			name, req.Script, req.Scripts, req.ExtraPatterns, legacyCallMap,
			inspect.MinLanguageABI, vmSnap, vmErr,
			req.Input, cat, baseTime, req.LogOption, req.DisableStatusMapping, req.IPDB, req.RefTable,
		)
	}

	if strings.TrimSpace(req.CompareScript) != "" {
		res.ScriptCompare = runPipelineScriptCompare(
			name, req.CompareScript, req.Scripts, req.ExtraPatterns, reg, legacyDispatch, abi,
			vmSnap, vmErr,
			req.Input, cat, baseTime, req.LogOption, req.DisableStatusMapping, req.IPDB, req.RefTable,
			fuelLimit, maxCallDepth, maxStringBytes,
		)
	}

	return res
}

type pipelineSnapshot struct {
	measurement  string
	timeNs       int64
	tags         map[string]string
	fields       map[string]any // bounded JSON-safe view returned in results
	rawFields    map[string]any // unsanitized full fields for accurate diffing past 8,191 keys
	dropped      bool
	subPoints    []SubPointSnapshot // bounded JSON-safe view returned in results
	rawSubPoints []SubPointSnapshot // unsanitized full sub-points for accurate diffing
	durationNs   int64
	errStr       string
}

func selectPipelineRegistry(allowNetwork bool) (*vm.FunctionRegistry, map[string]plruntime.FuncCall, map[string]plruntime.FuncCall) {
	if allowNetwork {
		return ptfuncs.DefaultPipelineVMRegistry(), ptfuncs.FuncsMap, ptfuncs.DefaultPipelineLegacyV1Dispatch()
	}
	return sandboxedPipelineFuncs()
}

func compilePipelineProgram(
	name, src string,
	companions map[string]string,
	reg *vm.FunctionRegistry,
	abi parser.LanguageABI,
	debugMode bool,
) (*vm.Program, error) {
	opts := vm.CompileOptions{
		Profile:     vm.ProfilePipelineV1,
		Registry:    reg,
		LanguageABI: abi,
		Debug:       debugMode,
	}
	if len(companions) > 0 {
		bundle := make(map[string]string, len(companions)+1)
		for k, v := range companions {
			bundle[k] = v
		}
		bundle[name] = src
		progs, errs := vm.CompileBundle(bundle, opts)
		if err := errs[name]; err != nil {
			return nil, err
		}
		prog := progs[name]
		if prog == nil {
			for _, err := range errs {
				if err != nil {
					return nil, err
				}
			}
			return nil, fmt.Errorf("failed to compile pipeline bundle %q", name)
		}
		return prog, nil
	}
	return vm.CompileSource(name, src, opts)
}

func buildDebugFieldSchema(prog *vm.Program, cat point.Category) *ptinput.FieldSchema {
	if prog == nil {
		return nil
	}
	keys := make([]string, 0, len(prog.Keys)+len(prog.OutputKeys)+4)
	keys = append(keys, prog.Keys...)
	keys = append(keys, prog.OutputKeys...)

	if len(prog.Refs) > 0 {
		visited := make(map[*vm.Program]struct{}, len(prog.Refs)+1)
		visited[prog] = struct{}{}
		var collectRefs func(p *vm.Program)
		collectRefs = func(p *vm.Program) {
			for _, child := range p.Refs {
				if child == nil {
					continue
				}
				if _, seen := visited[child]; seen {
					continue
				}
				visited[child] = struct{}{}
				keys = append(keys, child.Keys...)
				keys = append(keys, child.OutputKeys...)
				collectRefs(child)
			}
		}
		collectRefs(prog)
	}

	keys = append(keys, "time")
	if cat == point.Logging {
		keys = append(keys, constants.FieldStatus)
	}
	return ptinput.NewFieldSchema(keys...)
}

func buildPipelinePt(
	in PipelineInput,
	cat point.Category,
	baseTime time.Time,
	disableStatusMapping bool,
	ipDB ipdb.IPdb,
	refTable refertable.PlReferTables,
) *ptinput.Pt {
	kvs := make(point.KVs, 0, len(in.Tags)+len(in.Fields))
	if len(in.Tags) > 0 {
		tagKeys := make([]string, 0, len(in.Tags))
		for k := range in.Tags {
			tagKeys = append(tagKeys, k)
		}
		sort.Strings(tagKeys)
		for _, k := range tagKeys {
			kv := point.NewKV(k, in.Tags[k])
			kv.IsTag = true
			kvs = append(kvs, kv)
		}
	}

	var deferredComplex map[string]any
	if len(in.Fields) > 0 {
		fieldKeys := make([]string, 0, len(in.Fields))
		for k := range in.Fields {
			if _, isTag := in.Tags[k]; isTag {
				continue
			}
			fieldKeys = append(fieldKeys, k)
		}
		sort.Strings(fieldKeys)
		for _, k := range fieldKeys {
			v := normalizeScalarJSONNumber(in.Fields[k])
			switch x := v.(type) {
			case string:
				kvs = append(kvs, point.NewKV(k, x))
			case bool:
				kvs = append(kvs, point.NewKV(k, x))
			case int64:
				kvs = append(kvs, point.NewKV(k, x))
			case int:
				kvs = append(kvs, point.NewKV(k, int64(x)))
			case int32:
				kvs = append(kvs, point.NewKV(k, int64(x)))
			case int16:
				kvs = append(kvs, point.NewKV(k, int64(x)))
			case int8:
				kvs = append(kvs, point.NewKV(k, int64(x)))
			case uint64:
				kvs = append(kvs, point.NewKV(k, x))
			case uint:
				kvs = append(kvs, point.NewKV(k, uint64(x)))
			case uint32:
				kvs = append(kvs, point.NewKV(k, uint64(x)))
			case float64:
				kvs = append(kvs, point.NewKV(k, x))
			case float32:
				kvs = append(kvs, point.NewKV(k, float64(x)))
			case []byte:
				cp := make([]byte, len(x))
				copy(cp, x)
				kvs = append(kvs, point.NewKV(k, cp))
			default:
				if deferredComplex == nil {
					deferredComplex = make(map[string]any, 4)
				}
				deferredComplex[k] = sanitizeDebugValue(v)
			}
		}
	}

	ptOpts := []point.Option{
		point.WithTime(baseTime),
		point.WithMaxFields(max(1024, len(kvs)+1)),
		point.WithMaxTags(max(256, len(in.Tags)+1)),
	}
	if len(in.Tags) > 256 {
		var tagBytes int
		for k, v := range in.Tags {
			tagBytes += len(k) + len(v) + 2
		}
		ptOpts = append(ptOpts, point.WithMaxKVComposeLen(max(64*1024, tagBytes+64)))
	}
	pt := point.NewPoint(in.Measurement, kvs, ptOpts...)
	plpt := ptinput.PtWrap(cat, pt)
	if len(deferredComplex) > 0 {
		keys := make([]string, 0, len(deferredComplex))
		for k := range deferredComplex {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			nv, dt := ast.DectDataType(deferredComplex[k])
			plpt.Set(k, nv, dt)
		}
	}
	if disableStatusMapping {
		plpt.SetStatusMapping(false)
	}
	if ipDB != nil {
		plpt.SetIPDB(ipDB)
	}
	if refTable != nil {
		plpt.SetPlReferTables(refTable)
	}
	return plpt
}

func executePipelineVM(
	prog *vm.Program,
	schema *ptinput.FieldSchema,
	legacyDispatch map[string]plruntime.FuncCall,
	in PipelineInput,
	cat point.Category,
	baseTime time.Time,
	logOpt *lang.LogOption,
	disableStatusMapping bool,
	ipDB ipdb.IPdb,
	refTable refertable.PlReferTables,
	fuelLimit int64,
	maxCallDepth int,
	maxStringBytes int,
	maxSteps int,
	captureLocals bool,
	snapshotLocals bool,
	withTrace bool,
) (snap pipelineSnapshot, trace *vm.ExecutionTrace, execErr error) {
	plpt := buildPipelinePt(in, cat, baseTime, disableStatusMapping, ipDB, refTable)

	defer func() {
		if r := recover(); r != nil {
			execErr = fmt.Errorf("pipeline vm sandbox panic recovered: %v", r)
			snap = snapshotPipelinePt(plpt, snap.durationNs, execErr)
		}
	}()

	pv := ptinput.AcquirePointView()
	defer ptinput.ReleasePointView(pv)
	pv.BindPt(plpt, schema)

	v := vm.Acquire()
	defer vm.Release(v)

	execOpts := vm.ExecOptions{
		Input:          pv,
		SlotInput:      pv.SlotInput(),
		HostPoint:      pv,
		Fuel:           fuelLimit,
		MaxCallDepth:   maxCallDepth,
		MaxStringBytes: maxStringBytes,
		LegacyV1Funcs:  legacyDispatch,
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

	if execErr != nil {
		pv.CommitPt()
		return snapshotPipelinePt(plpt, durNs, execErr), trace, execErr
	}

	if cat == point.Logging && pv.GetStatusMapping() {
		var disable bool
		var ignore []string
		if logOpt != nil {
			disable = logOpt.DisableAddStatusField
			ignore = logOpt.IgnoreStatus
		}
		lang.ProcLoggingStatus(pv, disable, ignore)
	}
	pv.KeyTime2Time()
	pv.CommitPt()
	for _, sub := range plpt.GetSubPoint() {
		sub.KeyTime2Time()
	}

	return snapshotPipelinePt(plpt, durNs, nil), trace, nil
}

func snapshotPipelinePt(plpt ptinput.PlInputPt, durationNs int64, runErr error) pipelineSnapshot {
	rawFields := plpt.Fields()
	snap := pipelineSnapshot{
		measurement: plpt.GetPtName(),
		timeNs:      plpt.PtTime().UnixNano(),
		tags:        cloneStringMap(plpt.Tags()),
		fields:      sanitizeDebugMap(rawFields),
		rawFields:   rawFields,
		dropped:     plpt.Dropped(),
		durationNs:  durationNs,
	}
	if runErr != nil {
		snap.errStr = runErr.Error()
	}
	subs := plpt.GetSubPoint()
	if len(subs) > 0 {
		snap.subPoints = make([]SubPointSnapshot, 0, len(subs))
		snap.rawSubPoints = make([]SubPointSnapshot, 0, len(subs))
		for _, sub := range subs {
			subTags := cloneStringMap(sub.Tags())
			subRawFields := sub.Fields()
			snap.rawSubPoints = append(snap.rawSubPoints, SubPointSnapshot{
				Category:    sub.Category().String(),
				Measurement: sub.GetPtName(),
				TimeNs:      sub.PtTime().UnixNano(),
				Tags:        subTags,
				Fields:      subRawFields,
			})
			snap.subPoints = append(snap.subPoints, SubPointSnapshot{
				Category:    sub.Category().String(),
				Measurement: sub.GetPtName(),
				TimeNs:      sub.PtTime().UnixNano(),
				Tags:        subTags,
				Fields:      sanitizeDebugMap(subRawFields),
			})
		}
	}
	return snap
}

func combineRawPointMap(fields map[string]any, tags map[string]string) map[string]any {
	out := make(map[string]any, len(fields)+len(tags))
	for k, v := range fields {
		out[k] = v
	}
	for k, v := range tags {
		out[k] = v
	}
	return out
}

func sanitizeFieldDiff(fd *FieldDiff) *FieldDiff {
	if fd == nil || fd.IsEmpty() {
		return fd
	}
	out := &FieldDiff{}
	if len(fd.Added) > 0 {
		out.Added = make(map[string]FieldEntry, len(fd.Added))
		for k, e := range fd.Added {
			out.Added[k] = FieldEntry{
				Value: sanitizeDebugValue(e.Value),
				Type:  e.Type,
			}
		}
	}
	if len(fd.Removed) > 0 {
		out.Removed = make(map[string]FieldEntry, len(fd.Removed))
		for k, e := range fd.Removed {
			out.Removed[k] = FieldEntry{
				Value: sanitizeDebugValue(e.Value),
				Type:  e.Type,
			}
		}
	}
	if len(fd.Modified) > 0 {
		out.Modified = make(map[string]FieldChange, len(fd.Modified))
		for k, ch := range fd.Modified {
			out.Modified[k] = FieldChange{
				Before:     sanitizeDebugValue(ch.Before),
				After:      sanitizeDebugValue(ch.After),
				BeforeType: ch.BeforeType,
				AfterType:  ch.AfterType,
			}
		}
	}
	return out
}

func runPipelineLegacyCompare(
	name, src string,
	companions map[string]string,
	extraPatterns map[string]string,
	legacyCallMap map[string]plruntime.FuncCall,
	minLanguageABI int,
	vmSnap pipelineSnapshot,
	vmErr error,
	in PipelineInput,
	cat point.Category,
	baseTime time.Time,
	logOpt *lang.LogOption,
	disableStatusMapping bool,
	ipDB ipdb.IPdb,
	refTable refertable.PlReferTables,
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

	checkMap, err := pipelineLegacyCheckWithExtraPatterns(extraPatterns)
	if err != nil {
		cmp.LegacyError = err.Error()
		return cmp
	}

	bundle := make(map[string]string, len(companions)+1)
	for k, v := range companions {
		bundle[k] = v
	}
	bundle[name] = src

	scripts, errs := plengine.ParseScript(bundle, legacyCallMap, checkMap)
	if lErr := errs[name]; lErr != nil {
		cmp.LegacyError = lErr.Error()
		cmp.Diffs = []CompareDiff{{
			Scope:  "error",
			Left:   lErr.Error(),
			Right:  vmSnap.errStr,
			Detail: "legacy compile failed while VM compiled cleanly",
		}}
		return cmp
	}
	legacyScript := scripts[name]
	if legacyScript == nil {
		cmp.LegacyError = "legacy parser returned nil script"
		return cmp
	}

	legSnap, legErr := executePipelineLegacy(legacyScript, in, cat, baseTime, logOpt, disableStatusMapping, ipDB, refTable)
	cmp.LegacyDurationNs = legSnap.durationNs
	if legErr != nil {
		cmp.LegacyError = legErr.Error()
	}

	diffs, fDiff := diffPipelineSnapshots(legSnap, vmSnap, false)
	cmp.Diffs = diffs
	if fDiff != nil && !fDiff.IsEmpty() {
		cmp.FieldDiff = fDiff
	}
	cmp.ParityOK = len(diffs) == 0
	return cmp
}

func executePipelineLegacy(
	script *plruntime.Script,
	in PipelineInput,
	cat point.Category,
	baseTime time.Time,
	logOpt *lang.LogOption,
	disableStatusMapping bool,
	ipDB ipdb.IPdb,
	refTable refertable.PlReferTables,
) (snap pipelineSnapshot, runErr error) {
	plpt := buildPipelinePt(in, cat, baseTime, disableStatusMapping, ipDB, refTable)
	defer func() {
		if r := recover(); r != nil {
			runErr = fmt.Errorf("pipeline legacy panic recovered: %v", r)
			snap = snapshotPipelinePt(plpt, snap.durationNs, runErr)
		}
	}()

	sig := &deadlineSignal{deadline: time.Now().Add(defaultLegacyTimeout)}
	start := time.Now()
	if plErr := script.Run(plpt, sig); plErr != nil {
		runErr = plErr
	}
	durNs := time.Since(start).Nanoseconds()

	if runErr == nil {
		if cat == point.Logging && plpt.GetStatusMapping() {
			var disable bool
			var ignore []string
			if logOpt != nil {
				disable = logOpt.DisableAddStatusField
				ignore = logOpt.IgnoreStatus
			}
			lang.ProcLoggingStatus(plpt, disable, ignore)
		}
		plpt.KeyTime2Time()
		for _, sub := range plpt.GetSubPoint() {
			sub.KeyTime2Time()
		}
	}
	return snapshotPipelinePt(plpt, durNs, runErr), runErr
}

func runPipelineScriptCompare(
	name, candidateSrc string,
	companions map[string]string,
	extraPatterns map[string]string,
	reg *vm.FunctionRegistry,
	legacyDispatch map[string]plruntime.FuncCall,
	abi parser.LanguageABI,
	oldSnap pipelineSnapshot,
	_ error,
	in PipelineInput,
	cat point.Category,
	baseTime time.Time,
	logOpt *lang.LogOption,
	disableStatusMapping bool,
	ipDB ipdb.IPdb,
	refTable refertable.PlReferTables,
	fuelLimit int64,
	maxCallDepth int,
	maxStringBytes int,
) *ScriptCompareResult {
	cmp := &ScriptCompareResult{
		OldDurationNs: oldSnap.durationNs,
		OldError:      oldSnap.errStr,
	}
	if safetyDiag := checkScriptGrokSafety(name, candidateSrc, companions, extraPatterns, abi); safetyDiag != nil {
		cmp.NewError = safetyDiag.Message
		cmp.Diffs = []CompareDiff{{
			Scope:  "error",
			Left:   oldSnap.errStr,
			Right:  safetyDiag.Message,
			Detail: "candidate script failed Grok safety audit",
		}}
		return cmp
	}
	newProg, compErr := compilePipelineProgram(name, candidateSrc, companions, reg, abi, false)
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
	newSchema := buildDebugFieldSchema(newProg, cat)
	ptfuncs.BindVMProgramSchema(newProg, newSchema)

	newSnap, _, _ := executePipelineVM(
		newProg, newSchema, legacyDispatch,
		in, cat, baseTime, logOpt, disableStatusMapping, ipDB, refTable,
		fuelLimit, maxCallDepth, maxStringBytes, 0, false, false, false,
	)
	cmp.NewDurationNs = newSnap.durationNs
	cmp.NewError = newSnap.errStr

	diffs, fDiff := diffPipelineSnapshots(oldSnap, newSnap, true)
	cmp.Diffs = diffs
	if fDiff != nil && !fDiff.IsEmpty() {
		cmp.FieldDiff = fDiff
	}
	cmp.Matched = len(diffs) == 0
	return cmp
}

func diffPipelineSnapshots(left, right pipelineSnapshot, strictErrors bool) ([]CompareDiff, *FieldDiff) {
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

	if left.dropped != right.dropped {
		diffs = append(diffs, CompareDiff{
			Scope: "dropped",
			Left:  left.dropped,
			Right: right.dropped,
		})
	}
	if left.measurement != right.measurement {
		diffs = append(diffs, CompareDiff{
			Scope: "measurement",
			Left:  left.measurement,
			Right: right.measurement,
		})
	}
	if left.timeNs != right.timeNs {
		diffs = append(diffs, CompareDiff{
			Scope: "time",
			Left:  left.timeNs,
			Right: right.timeNs,
		})
	}

	// Tag diff
	tagKeys := unionStringMapKeys(left.tags, right.tags)
	for _, k := range tagKeys {
		lv, lok := left.tags[k]
		rv, rok := right.tags[k]
		if lok != rok || lv != rv {
			var lAny, rAny any
			if lok {
				lAny = lv
			}
			if rok {
				rAny = rv
			}
			diffs = append(diffs, CompareDiff{
				Scope: "tag",
				Key:   k,
				Left:  lAny,
				Right: rAny,
			})
		}
	}

	// Field diff: compare unsanitized full fields so differences beyond the
	// 16,384-node output sanitization cap are never masked, then sanitize diff values.
	leftFields := left.rawFields
	if leftFields == nil {
		leftFields = left.fields
	}
	rightFields := right.rawFields
	if rightFields == nil {
		rightFields = right.fields
	}
	fDiff := sanitizeFieldDiff(plinspect.ComputeFieldDiff(leftFields, rightFields))
	if !fDiff.IsEmpty() {
		for _, k := range sortedFieldEntryKeys(fDiff.Added) {
			diffs = append(diffs, CompareDiff{
				Scope:  "field",
				Key:    k,
				Right:  fDiff.Added[k].Value,
				Detail: "added on right",
			})
		}
		for _, k := range sortedFieldChangeKeys(fDiff.Modified) {
			ch := fDiff.Modified[k]
			diffs = append(diffs, CompareDiff{
				Scope:  "field",
				Key:    k,
				Left:   ch.Before,
				Right:  ch.After,
				Detail: fmt.Sprintf("%s -> %s", ch.BeforeType, ch.AfterType),
			})
		}
		for _, k := range sortedFieldEntryKeys(fDiff.Removed) {
			diffs = append(diffs, CompareDiff{
				Scope:  "field",
				Key:    k,
				Left:   fDiff.Removed[k].Value,
				Detail: "removed on right",
			})
		}
	}

	// Sub-point diff (compares raw unsanitized sub-points including Category,
	// Measurement, TimeNs, Tags, Fields; returns sanitized snapshots in diff).
	leftSubs := left.rawSubPoints
	if leftSubs == nil {
		leftSubs = left.subPoints
	}
	rightSubs := right.rawSubPoints
	if rightSubs == nil {
		rightSubs = right.subPoints
	}
	if !reflect.DeepEqual(leftSubs, rightSubs) {
		diffs = append(diffs, CompareDiff{
			Scope:  "sub_point",
			Left:   left.subPoints,
			Right:  right.subPoints,
			Detail: fmt.Sprintf("sub-points differ (left=%d, right=%d)", len(leftSubs), len(rightSubs)),
		})
	}

	return diffs, fDiff
}

func unionStringMapKeys(a, b map[string]string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		seen[k] = struct{}{}
	}
	for k := range b {
		seen[k] = struct{}{}
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedFieldEntryKeys(m map[string]FieldEntry) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedFieldChangeKeys(m map[string]FieldChange) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// clonePipelineInput creates an independent lossless deep copy of a PipelineInput
// without dropping keys or injecting synthetic truncation markers.
func clonePipelineInput(in PipelineInput) PipelineInput {
	return PipelineInput{
		Measurement: in.Measurement,
		Category:    in.Category,
		Tags:        maps.Clone(in.Tags),
		Fields:      deepCloneInputMap(in.Fields),
		TimeNs:      in.TimeNs,
	}
}
