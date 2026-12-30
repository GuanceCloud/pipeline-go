// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

// Package platypus use to parse platypus script
package platypus

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/platypus/pkg/ast"
	plengine "github.com/GuanceCloud/platypus/pkg/engine"
	plruntime "github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"

	"github.com/GuanceCloud/pipeline-go/constants"
	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/ptinput/funcs"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/pipeline-go/ptinput/plcache"
	"github.com/GuanceCloud/pipeline-go/ptinput/plmap"
	"github.com/GuanceCloud/pipeline-go/ptinput/ptwindow"
	"github.com/GuanceCloud/pipeline-go/ptinput/refertable"
	"github.com/GuanceCloud/pipeline-go/stats"
)

// ErrScriptRetired is returned when Run or RunWithRuntimeOpts is invoked on a
// PlScript whose Cleanup() has already drained all active references.
var ErrScriptRetired = errors.New("pipeline script retired")

type Opt struct {
	Meta      map[string]string
	Cat       point.Category
	Namespace string

	Bucket   *plmap.AggBuckets
	PtWindow *ptwindow.WindowPool
	Cache    *plcache.Cache
}

// BatchEnv carries optional enrichment dependencies (GeoIP and reference
// tables) and VM sandbox limits shared across a PlScript.RunBatchWithEnv execution.
type BatchEnv struct {
	IPDB         ipdb.IPdb
	RefTable     refertable.PlReferTables
	Fuel         int64 // optional per-point VM execution fuel budget (<= 0 means unlimited)
	StopOnSignal bool  // when true, treat Signal as a batch-level cancellation source and halt remaining points once triggered
}

// BatchRunResult summarizes a PlScript.RunBatch execution.
type BatchRunResult struct {
	Kept        []*point.Point
	SubPoints   []*point.Point
	SubPlPts    []ptinput.PlInputPt
	Processed   int
	Dropped     int
	Errors      int
	Interrupted bool // true when at least one point exited via Signal (or batch halted early under StopOnSignal)
	NextIndex   int  // index in input pts of the first unprocessed point when StopOnSignal halts early; len(pts) otherwise
}

type PlScript struct {
	name    string
	content string
	proc    atomic.Pointer[plruntime.Script]

	legacyOnce    sync.Once
	customFnCall  map[string]plruntime.FuncCall
	customFnCheck map[string]plruntime.FuncCheck
	refScripts    map[string]*PlScript

	vmProg              *vm.Program
	schema              *ptinput.FieldSchema
	legacyV1Funcs       map[string]plruntime.FuncCall
	vmPrivate           map[string]any
	backend             lang.EngineBackend
	languageABI         parser.LanguageABI
	vmFuel              int64
	vmMaxCallDepth      int
	vmMaxStringBytes    int
	vmMaxContainerElems int

	opt        Opt
	ownsBucket bool

	metric *stats.BoundMetric

	shadowMismatches atomic.Uint64

	activeRefs  atomic.Int64
	retiredOnce sync.Once
	cleanupOnce sync.Once

	updateTS int64
}

// NewScripts parse platypus script
func NewScripts(scripts map[string]string, opts ...lang.Option) (
	map[string]*PlScript, map[string]error,
) {
	opt := lang.Opt{}
	for _, o := range opts {
		if o != nil {
			o(&opt)
		}
	}

	switch opt.Cat { //nolint:exhaustive
	case point.MetricDeprecated:
		opt.Cat = point.Metric
	}

	var (
		reg           *vm.FunctionRegistry
		legacyV1Funcs map[string]plruntime.FuncCall
	)
	if !opt.CustomFnSet {
		opt.FnCall = funcs.FuncsMap
		opt.FnCheck = funcs.FuncsCheckMap
		reg = funcs.DefaultPipelineVMRegistry()
		legacyV1Funcs = funcs.DefaultPipelineLegacyV1Dispatch()
	} else {
		reg = funcs.BuildPipelineVMRegistry(opt.FnCall, opt.FnCheck)
		legacyV1Funcs = funcs.BuildPipelineLegacyV1Dispatch(reg, opt.FnCall)
	}

	var (
		ret     map[string]*plruntime.Script
		retErr  map[string]error
		vmProgs map[string]*vm.Program
		vmErrs  map[string]error
	)

	compileOpts := vm.CompileOptions{
		Profile:     vm.ProfilePipelineV1,
		Registry:    reg,
		LanguageABI: opt.LanguageABI,
	}

	if opt.LanguageABI >= parser.LanguageABIWave1 {
		if opt.Backend == lang.BackendLegacy {
			errMap := make(map[string]error, len(scripts))
			for name := range scripts {
				errMap[name] = fmt.Errorf("BackendLegacy does not support LanguageABIWave1")
			}
			return map[string]*PlScript{}, errMap
		}
		vmProgs, vmErrs = vm.CompileBundle(scripts, compileOpts)
		retErr = vmErrs
	} else {
		switch opt.Backend {
		case lang.BackendLegacy:
			ret, retErr = plengine.ParseScript(scripts, opt.FnCall, opt.FnCheck)
		case lang.BackendVM:
			vmProgs, vmErrs = vm.CompileBundle(scripts, compileOpts)
			retErr = vmErrs
		case lang.BackendShadowOracle:
			ret, retErr = plengine.ParseScript(scripts, opt.FnCall, opt.FnCheck)
			vmProgs, vmErrs = vm.CompileBundle(scripts, compileOpts)
		default: // lang.BackendAuto: compile VM once; parse legacy AST only for failed fallback scripts.
			vmProgs, vmErrs = vm.CompileBundle(scripts, compileOpts)
			retErr = make(map[string]error, len(vmErrs))
			if len(vmErrs) > 0 {
				failedScripts := make(map[string]string, len(vmErrs))
				needFullBundle := false
				for name := range vmErrs {
					src := scripts[name]
					failedScripts[name] = src
					if containsUseCall(src) {
						needFullBundle = true
					}
				}
				parseInput := failedScripts
				if needFullBundle {
					parseInput = scripts
				}
				var fallbackErrs map[string]error
				ret, fallbackErrs = plengine.ParseScript(parseInput, opt.FnCall, opt.FnCheck)
				for name, vmErr := range vmErrs {
					if ret[name] == nil {
						if legErr, ok := fallbackErrs[name]; ok && legErr != nil {
							retErr[name] = legErr
						} else {
							retErr[name] = vmErr
						}
					}
				}
			}
		}
	}

	retScript := map[string]*PlScript{}

	buildScript := func(name string, ng *plruntime.Script, prog *vm.Program) *PlScript {
		tags := map[string]string{
			"category":  opt.Cat.String(),
			"name":      name,
			"namespace": opt.Namespace,

			"lang": "platypus",
		}

		for k, v := range opt.Meta {
			if _, ok := tags[k]; !ok {
				tags[k] = v
			}
		}

		schema := buildScriptSchema(prog, opt.Cat)
		funcs.BindVMProgramSchema(prog, schema)

		s := &PlScript{
			name:                name,
			content:             scripts[name],
			vmProg:              prog,
			schema:              schema,
			legacyV1Funcs:       legacyV1Funcs,
			backend:             opt.Backend,
			languageABI:         opt.LanguageABI,
			vmFuel:              opt.VMFuel,
			vmMaxCallDepth:      opt.VMMaxCallDepth,
			vmMaxStringBytes:    opt.VMMaxStringBytes,
			vmMaxContainerElems: opt.VMMaxContainerElems,
			updateTS:            time.Now().UnixNano(),
			metric:              stats.NewBoundMetric(tags),
			opt: Opt{
				Meta:      tags,
				Cat:       opt.Cat,
				Namespace: opt.Namespace,
			},
		}
		if ng != nil {
			s.proc.Store(ng)
		}
		if opt.CustomFnSet {
			s.customFnCall = opt.FnCall
			s.customFnCheck = opt.FnCheck
		}

		if opt.Bucket != nil {
			s.opt.Bucket = opt.Bucket()
			s.ownsBucket = !opt.BucketShared
		}
		if opt.PtWindow != nil {
			s.opt.PtWindow = opt.PtWindow()
		}
		if opt.Cache != nil && (scriptUsesCache(ng) || (prog != nil && prog.Effects&vm.EffectCache != 0)) {
			s.opt.Cache = opt.Cache()
		}
		if prog != nil && (prog.Effects&vm.EffectCreatePoint != 0 || len(prog.Refs) > 0) {
			s.vmPrivate = buildAfterUseVMPrivate(
				s.vmFuel,
				s.vmMaxCallDepth,
				s.vmMaxStringBytes,
				s.vmMaxContainerElems,
				s.legacyV1Funcs,
			)
		}
		s.activeRefs.Store(1)
		return s
	}

	if opt.LanguageABI >= parser.LanguageABIWave1 || opt.Backend == lang.BackendVM {
		for name, prog := range vmProgs {
			retScript[name] = buildScript(name, nil, prog)
		}
	} else if opt.Backend == lang.BackendAuto {
		for name, prog := range vmProgs {
			retScript[name] = buildScript(name, nil, prog)
		}
		for name := range vmErrs {
			if ret != nil && ret[name] != nil {
				retScript[name] = buildScript(name, ret[name], nil)
			}
		}
	} else {
		for name, ng := range ret {
			var prog *vm.Program
			if vmProgs != nil {
				prog = vmProgs[name]
			}
			retScript[name] = buildScript(name, ng, prog)
		}
	}

	// Wire linked script dependencies so lazy Engine() / ensureLegacyProc()
	// can reconstruct the full use()/after_use CallRef graph without eagerly
	// retaining Legacy ASTs for VM-only scripts.
	for _, s := range retScript {
		if s == nil || s.vmProg == nil {
			continue
		}
		refNames := collectScriptRefNames(s.vmProg)
		if len(refNames) == 0 {
			continue
		}
		deps := make(map[string]*PlScript, len(refNames))
		for _, refName := range refNames {
			if dep := retScript[refName]; dep != nil && dep != s {
				deps[refName] = dep
			}
		}
		if len(deps) > 0 {
			s.refScripts = deps
		}
	}

	return retScript, retErr
}

func collectScriptRefNames(prog *vm.Program) []string {
	if prog == nil {
		return nil
	}
	var names []string
	if len(prog.RefNames) > 0 {
		names = append(names, prog.RefNames...)
	}
	for i := range prog.CallSites {
		raw := prog.CallSites[i].RawExpr
		if raw == nil {
			continue
		}
		if refCall, ok := raw.PrivateData.(*ast.CallExpr); ok && refCall != nil &&
			len(refCall.Param) == 1 && refCall.Param[0] != nil &&
			refCall.Param[0].NodeType == ast.TypeStringLiteral {
			names = append(names, refCall.Param[0].StringLiteral().Val)
		}
	}
	return names
}

func buildScriptSchema(prog *vm.Program, cat point.Category) *ptinput.FieldSchema {
	if prog == nil {
		return nil
	}
	// prog.Keys MUST appear first at exact indices 0..len(prog.Keys)-1 so
	// vm.SlotInput.GetSlot(keyIdx) aligns 1-to-1 with FieldSlot(keyIdx).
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

func (script *PlScript) ensureLegacyProc() *plruntime.Script {
	if script == nil {
		return nil
	}
	if proc := script.proc.Load(); proc != nil {
		return proc
	}
	if script.languageABI >= parser.LanguageABIWave1 {
		return nil
	}
	script.legacyOnce.Do(func() {
		if script.proc.Load() != nil {
			return
		}
		fnCall := script.customFnCall
		fnCheck := script.customFnCheck
		if fnCall == nil {
			fnCall = funcs.FuncsMap
			fnCheck = funcs.FuncsCheckMap
		}
		if len(script.refScripts) == 0 {
			ret, _ := plengine.ParseScript(map[string]string{script.name: script.content}, fnCall, fnCheck)
			if proc := ret[script.name]; proc != nil {
				script.proc.CompareAndSwap(nil, proc)
			}
			return
		}

		// Collect the transitive dependency closure in topological post-order
		// (leaves first, callers after) so each dependency can be canonically
		// published before any caller relinks CallRef.PrivateData to it.
		sources := make(map[string]string, len(script.refScripts)+1)
		postOrder := make([]*PlScript, 0, len(script.refScripts)+1)
		visited := make(map[string]bool, len(script.refScripts)+1)
		var visit func(cur *PlScript)
		visit = func(cur *PlScript) {
			if cur == nil || visited[cur.name] {
				return
			}
			visited[cur.name] = true
			sources[cur.name] = cur.content
			for _, dep := range cur.refScripts {
				visit(dep)
			}
			postOrder = append(postOrder, cur)
		}
		visit(script)

		ret, _ := plengine.ParseScript(sources, fnCall, fnCheck)
		if ret[script.name] == nil {
			return
		}

		canonical := make(map[string]*plruntime.Script, len(postOrder))
		for _, cur := range postOrder {
			if existing := cur.proc.Load(); existing != nil {
				canonical[cur.name] = existing
				continue
			}
			parsed := ret[cur.name]
			if parsed == nil {
				continue
			}
			for _, call := range parsed.CallRef {
				if target, ok := call.PrivateData.(*plruntime.Script); ok && target != nil {
					if canon := canonical[target.Name]; canon != nil {
						call.PrivateData = canon
					}
				}
			}
			if cur.proc.CompareAndSwap(nil, parsed) {
				canonical[cur.name] = parsed
			} else if winner := cur.proc.Load(); winner != nil {
				canonical[cur.name] = winner
			}
		}
	})
	return script.proc.Load()
}

func (script *PlScript) Engine() *plruntime.Script {
	return script.ensureLegacyProc()
}

// HasLegacyEngine reports whether the Legacy AST engine is currently
// materialized on this script without triggering lazy materialization.
func (script *PlScript) HasLegacyEngine() bool {
	return script != nil && script.proc.Load() != nil
}

// RefScriptNames returns the sorted, deduplicated names of sibling scripts
// referenced by this script (via use() or create_point(..., after_use=...))
// without materializing the lazy Legacy AST.
func (script *PlScript) RefScriptNames() []string {
	if script == nil {
		return nil
	}
	seen := map[string]struct{}{}
	if len(script.refScripts) > 0 {
		for name := range script.refScripts {
			if name != "" {
				seen[name] = struct{}{}
			}
		}
	} else if script.vmProg != nil {
		for _, name := range collectScriptRefNames(script.vmProg) {
			if name != "" && name != script.name {
				seen[name] = struct{}{}
			}
		}
	} else if proc := script.proc.Load(); proc != nil {
		for _, call := range proc.CallRef {
			if call == nil {
				continue
			}
			if target, ok := call.PrivateData.(*plruntime.Script); ok && target != nil && target.Name != "" {
				seen[target.Name] = struct{}{}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// RelinkUnpublishedRef updates a dependency reference on an unpublished
// candidate script so lazy Engine() materialization links to target instead of
// a discarded duplicate. If Legacy AST is already materialized on script, its
// matching CallRef entries are relinked as well. Callers must only invoke this
// before publishing script to concurrent readers.
func (script *PlScript) RelinkUnpublishedRef(name string, target *PlScript) {
	if script == nil || target == nil || name == "" {
		return
	}
	if script.refScripts != nil {
		if _, ok := script.refScripts[name]; ok {
			script.refScripts[name] = target
		}
	}
	if proc := script.proc.Load(); proc != nil {
		targetProc := target.Engine()
		if targetProc == nil {
			return
		}
		for _, call := range proc.CallRef {
			if call == nil {
				continue
			}
			if cur, ok := call.PrivateData.(*plruntime.Script); ok && cur != nil && cur.Name == name {
				call.PrivateData = targetProc
			}
		}
	}
}

// VMProgram returns the compiled Register Bytecode VM program, if available.
func (script *PlScript) VMProgram() *vm.Program {
	return script.vmProg
}

// FieldSchema returns the static PointView FieldSchema derived from VMProgram.
func (script *PlScript) FieldSchema() *ptinput.FieldSchema {
	return script.schema
}

// Backend returns the configured EngineBackend for this script.
func (script *PlScript) Backend() lang.EngineBackend {
	return script.backend
}

// ShadowMismatches returns the number of discrepancies observed under BackendShadowOracle.
func (script *PlScript) ShadowMismatches() uint64 {
	return script.shadowMismatches.Load()
}

func (script *PlScript) Run(plpt ptinput.PlInputPt, signal plruntime.Signal, opt *lang.LogOption,
) error {
	return script.RunWithRuntimeOpts(plpt, signal, opt)
}

func (script *PlScript) RunWithRuntimeOpts(
	plpt ptinput.PlInputPt,
	signal plruntime.Signal,
	opt *lang.LogOption,
	runtimeOpts ...plruntime.Opt,
) error {
	startTime := time.Now()
	proc := script.proc.Load()
	if proc == nil && script.vmProg == nil {
		return fmt.Errorf("no script")
	}

	if plpt == nil {
		return fmt.Errorf("no data")
	}

	if !script.enterRun() {
		return ErrScriptRetired
	}
	defer script.leaveRun()

	plpt.SetAggBuckets(script.opt.Bucket)
	plpt.SetCache(script.opt.Cache)
	plpt.SetPtWinPool(script.opt.PtWindow)

	if len(runtimeOpts) > 0 && proc == nil && script.languageABI < parser.LanguageABIWave1 {
		proc = script.ensureLegacyProc()
	}

	useLegacy := script.backend == lang.BackendLegacy ||
		script.vmProg == nil ||
		(len(runtimeOpts) > 0 && proc != nil)

	if useLegacy {
		if proc == nil {
			return fmt.Errorf("no legacy script")
		}
		err := proc.Run(plpt, signal, runtimeOpts...)
		if err != nil {
			script.writeMetric(1, 0, 1, time.Since(startTime))
			return err
		}
		if signal != nil && signal.ExitSignal() {
			plpt.MarkDrop(false)
			clearSubPoints(plpt)
			script.writeMetric(1, 0, 0, time.Since(startTime))
			script.writeTimeoutMetric(1)
			return nil
		}
		script.finishSinglePoint(plpt, opt, startTime)
		return nil
	}

	if script.backend == lang.BackendShadowOracle && proc != nil {
		return script.runShadowOracle(plpt, signal, opt, startTime)
	}

	return script.runVMSingle(plpt, signal, opt, startTime)
}

func (script *PlScript) finishSinglePoint(plpt ptinput.PlInputPt, opt *lang.LogOption, startTime time.Time) {
	if script.opt.Cat == point.Logging {
		var disable bool
		var ignore []string

		if opt != nil {
			disable = opt.DisableAddStatusField
			ignore = opt.IgnoreStatus
		}

		if plpt.GetStatusMapping() {
			lang.ProcLoggingStatus(plpt, disable, ignore)
		}
	}

	if plpt.Dropped() {
		script.writeMetric(1, 1, 0, time.Since(startTime))
	} else {
		script.writeMetric(1, 0, 0, time.Since(startTime))
	}

	plpt.KeyTime2Time()

	for _, v := range plpt.GetSubPoint() {
		v.KeyTime2Time()
	}
}

func clearSubPoints(plpt ptinput.PlInputPt) {
	if c, ok := plpt.(interface{ ClearSubPoints() }); ok {
		c.ClearSubPoints()
	}
}

func (script *PlScript) runVMSingle(
	plpt ptinput.PlInputPt,
	signal plruntime.Signal,
	opt *lang.LogOption,
	startTime time.Time,
) error {
	err, _ := script.runVMSingleOutcome(plpt, signal, opt, startTime)
	return err
}

func (script *PlScript) runVMSingleOutcome(
	plpt ptinput.PlInputPt,
	signal plruntime.Signal,
	opt *lang.LogOption,
	startTime time.Time,
) (error, bool) {
	v := vm.Acquire()
	defer vm.Release(v)

	if ptWrap, ok := plpt.(*ptinput.Pt); ok && ptWrap.Point() != nil && script.schema != nil {
		pv := ptinput.AcquirePointView()
		defer ptinput.ReleasePointView(pv)

		pv.BindPt(ptWrap, script.schema)

		err := v.Execute(script.vmProg, vm.ExecOptions{
			Input:             pv,
			SlotInput:         pv.SlotInput(),
			HostPoint:         pv,
			Signal:            signal,
			Fuel:              script.vmFuel,
			MaxCallDepth:      script.vmMaxCallDepth,
			MaxStringBytes:    script.vmMaxStringBytes,
			MaxContainerElems: script.vmMaxContainerElems,
			Private:           script.vmPrivate,
			LegacyV1Funcs:     script.legacyV1Funcs,
		})
		if err != nil {
			pv.CommitPt() // preserve CommitPrefixError semantics
			script.writeMetric(1, 0, 1, time.Since(startTime))
			return err, false
		}
		if v.ExitedBySignal() {
			pv.MarkDrop(false)
			pv.CommitPt()
			ptWrap.ClearSubPoints()
			script.writeMetric(1, 0, 0, time.Since(startTime))
			script.writeTimeoutMetric(1)
			return nil, true
		}

		if script.opt.Cat == point.Logging {
			var disable bool
			var ignore []string
			if opt != nil {
				disable = opt.DisableAddStatusField
				ignore = opt.IgnoreStatus
			}
			if pv.GetStatusMapping() {
				lang.ProcLoggingStatus(pv, disable, ignore)
			}
		}

		dropped := pv.Dropped()
		pv.KeyTime2Time()
		pv.CommitPt()

		if dropped {
			script.writeMetric(1, 1, 0, time.Since(startTime))
		} else {
			script.writeMetric(1, 0, 0, time.Since(startTime))
		}

		for _, sub := range ptWrap.GetSubPoint() {
			sub.KeyTime2Time()
		}
		return nil, false
	}

	err := v.Execute(script.vmProg, vm.ExecOptions{
		Input:             plpt,
		HostPoint:         plpt,
		Signal:            signal,
		Fuel:              script.vmFuel,
		MaxCallDepth:      script.vmMaxCallDepth,
		MaxStringBytes:    script.vmMaxStringBytes,
		MaxContainerElems: script.vmMaxContainerElems,
		Private:           script.vmPrivate,
		LegacyV1Funcs:     script.legacyV1Funcs,
	})
	if err != nil {
		script.writeMetric(1, 0, 1, time.Since(startTime))
		return err, false
	}
	if v.ExitedBySignal() {
		plpt.MarkDrop(false)
		clearSubPoints(plpt)
		script.writeMetric(1, 0, 0, time.Since(startTime))
		script.writeTimeoutMetric(1)
		return nil, true
	}

	script.finishSinglePoint(plpt, opt, startTime)
	return nil, false
}

const shadowSideEffectMask = vm.EffectAggregate | vm.EffectCache | vm.EffectWindow | vm.EffectNetwork

func (script *PlScript) runShadowOracle(
	plpt ptinput.PlInputPt,
	signal plruntime.Signal,
	opt *lang.LogOption,
	startTime time.Time,
) error {
	// Never run the Legacy shadow pass against shared mutable production
	// services (aggregation buckets, caches, point windows, HTTP endpoints),
	// which would duplicate externally visible side effects.
	if script.vmProg != nil && script.vmProg.Effects&shadowSideEffectMask != 0 {
		return script.runVMSingle(plpt, signal, opt, startTime)
	}

	var shadow *ptinput.Pt
	if ptWrap, ok := plpt.(*ptinput.Pt); ok && ptWrap.Point() != nil {
		shadowPt := clonePointForShadow(ptWrap.Point(), ptWrap.Category())
		shadow = ptinput.PtWrap(ptWrap.Category(), shadowPt)
		shadow.SetIPDB(ptWrap.GetIPDB())
		shadow.SetPlReferTables(ptWrap.GetPlReferTables())
		shadow.SetStatusMapping(ptWrap.GetStatusMapping())
		shadow.MarkDrop(ptWrap.Dropped())
	}

	vmErr, vmInterrupted := script.runVMSingleOutcome(plpt, signal, opt, startTime)
	if vmInterrupted || (signal != nil && signal.ExitSignal()) {
		return vmErr
	}

	if shadow != nil {
		proc := script.proc.Load()
		if proc == nil {
			return vmErr
		}
		legErr := proc.Run(shadow, signal)
		if legErr == nil {
			if script.opt.Cat == point.Logging {
				var disable bool
				var ignore []string
				if opt != nil {
					disable = opt.DisableAddStatusField
					ignore = opt.IgnoreStatus
				}
				if shadow.GetStatusMapping() {
					lang.ProcLoggingStatus(shadow, disable, ignore)
				}
			}
			shadow.KeyTime2Time()
			for _, sub := range shadow.GetSubPoint() {
				sub.KeyTime2Time()
			}
		}
		if (vmErr != nil) != (legErr != nil) || !shadowPointsEqual(plpt, shadow) {
			script.shadowMismatches.Add(1)
		}
	}

	return vmErr
}

func clonePointForShadow(src *point.Point, cat point.Category) *point.Point {
	kvs := src.KVs()
	cloned := make(point.KVs, 0, len(kvs))
	for _, kv := range kvs {
		if kv == nil {
			continue
		}
		cp := *kv
		switch v := kv.Val.(type) {
		case *point.Field_S:
			sv := *v
			cp.Val = &sv
		case *point.Field_I:
			iv := *v
			cp.Val = &iv
		case *point.Field_U:
			uv := *v
			cp.Val = &uv
		case *point.Field_F:
			fv := *v
			cp.Val = &fv
		case *point.Field_B:
			bv := *v
			cp.Val = &bv
		case *point.Field_D:
			b := make([]byte, len(v.D))
			copy(b, v.D)
			cp.Val = &point.Field_D{D: b}
		case *point.Field_A:
			if v.A != nil {
				av := *v.A
				b := make([]byte, len(v.A.Value))
				copy(b, v.A.Value)
				av.Value = b
				cp.Val = &point.Field_A{A: &av}
			}
		}
		cloned = append(cloned, &cp)
	}
	var opts []point.Option
	if !src.Time().IsZero() {
		opts = append(opts, point.WithTime(src.Time()))
	}
	_ = cat
	return point.NewPoint(src.Name(), cloned, opts...)
}

func shadowPointsEqual(a, b ptinput.PlInputPt) bool {
	if a.Dropped() != b.Dropped() ||
		a.GetPtName() != b.GetPtName() ||
		a.PtTime().UnixNano() != b.PtTime().UnixNano() {
		return false
	}
	if !reflect.DeepEqual(a.Tags(), b.Tags()) {
		return false
	}
	if !reflect.DeepEqual(a.Fields(), b.Fields()) {
		return false
	}
	subA, subB := a.GetSubPoint(), b.GetSubPoint()
	if len(subA) != len(subB) {
		return false
	}
	for i := range subA {
		if subA[i].GetPtName() != subB[i].GetPtName() ||
			subA[i].PtTime().UnixNano() != subB[i].PtTime().UnixNano() ||
			!reflect.DeepEqual(subA[i].Tags(), subB[i].Tags()) ||
			!reflect.DeepEqual(subA[i].Fields(), subB[i].Fields()) {
			return false
		}
	}
	return true
}

// RunBatch executes the script across a batch of points reusing a single
// pooled *vm.VM and pooled *ptinput.PointView, with one batched metric write.
// Partial mutations prior to a runtime error are committed (CommitPrefixError).
func (script *PlScript) RunBatch(
	pts []*point.Point,
	signal plruntime.Signal,
	opt *lang.LogOption,
) BatchRunResult {
	return script.RunBatchWithEnv(pts, signal, opt, BatchEnv{})
}

// RunBatchWithEnv executes the script across a batch of points with optional
// enrichment dependencies (IPDB and reference tables) attached to every point.
func (script *PlScript) RunBatchWithEnv(
	pts []*point.Point,
	signal plruntime.Signal,
	opt *lang.LogOption,
	env BatchEnv,
) BatchRunResult {
	res := BatchRunResult{
		Kept:      make([]*point.Point, 0, len(pts)),
		NextIndex: len(pts),
	}
	if len(pts) == 0 {
		return res
	}

	startTime := time.Now()
	proc := script.proc.Load()
	if proc == nil && script.vmProg == nil {
		res.Processed = len(pts)
		res.Errors = len(pts)
		res.Kept = append(res.Kept, pts...)
		return res
	}

	if !script.enterRun() {
		res.Processed = len(pts)
		res.Errors = len(pts)
		res.Kept = append(res.Kept, pts...)
		return res
	}
	defer script.leaveRun()

	if (script.backend == lang.BackendLegacy && proc != nil) || script.vmProg == nil {
		return script.runBatchLegacy(pts, signal, opt, env, startTime, res)
	}

	if script.backend == lang.BackendShadowOracle && proc != nil &&
		script.vmProg.Effects&shadowSideEffectMask == 0 {
		return script.runBatchShadowOracle(pts, signal, opt, env, startTime, res)
	}

	return script.runBatchVM(pts, signal, opt, env, startTime, res, nil)
}

func (script *PlScript) runBatchLegacy(
	pts []*point.Point,
	signal plruntime.Signal,
	opt *lang.LogOption,
	env BatchEnv,
	startTime time.Time,
	res BatchRunResult,
) BatchRunResult {
	isLogging := script.opt.Cat == point.Logging
	var disableStatus bool
	var ignoreStatus []string
	if opt != nil {
		disableStatus = opt.DisableAddStatusField
		ignoreStatus = opt.IgnoreStatus
	}

	timedOut := 0
	for i, pt := range pts {
		if pt == nil {
			continue
		}
		if env.StopOnSignal && signal != nil && signal.ExitSignal() {
			res.Interrupted = true
			res.NextIndex = i
			break
		}
		res.Processed++
		plpt := ptinput.PtWrap(script.opt.Cat, pt)
		plpt.SetAggBuckets(script.opt.Bucket)
		plpt.SetCache(script.opt.Cache)
		plpt.SetPtWinPool(script.opt.PtWindow)
		if env.IPDB != nil {
			plpt.SetIPDB(env.IPDB)
		}
		if env.RefTable != nil {
			plpt.SetPlReferTables(env.RefTable)
		}
		proc := script.proc.Load()
		if proc == nil {
			res.Errors++
			res.Kept = append(res.Kept, pt)
			continue
		}
		if err := proc.Run(plpt, signal); err != nil {
			res.Errors++
			res.Kept = append(res.Kept, pt)
			for _, sub := range plpt.GetSubPoint() {
				sub.KeyTime2Time()
				res.SubPlPts = append(res.SubPlPts, sub)
				if sp := sub.Point(); sp != nil {
					res.SubPoints = append(res.SubPoints, sp)
				}
			}
			continue
		}
		if signal != nil && signal.ExitSignal() {
			res.Interrupted = true
			timedOut++
			res.Kept = append(res.Kept, pt)
			if env.StopOnSignal {
				res.NextIndex = i + 1
				break
			}
			continue
		}
		if isLogging && plpt.GetStatusMapping() {
			lang.ProcLoggingStatus(plpt, disableStatus, ignoreStatus)
		}
		plpt.KeyTime2Time()
		for _, sub := range plpt.GetSubPoint() {
			sub.KeyTime2Time()
			res.SubPlPts = append(res.SubPlPts, sub)
			if sp := sub.Point(); sp != nil {
				res.SubPoints = append(res.SubPoints, sp)
			}
		}
		if ctxPts := plpt.CallbackPtWinMove(); len(ctxPts) > 0 {
			res.Kept = append(res.Kept, ctxPts...)
		}
		if plpt.Dropped() {
			res.Dropped++
			continue
		}
		res.Kept = append(res.Kept, pt)
	}
	script.writeMetric(float64(res.Processed), float64(res.Dropped), float64(res.Errors), time.Since(startTime))
	if timedOut > 0 {
		script.writeTimeoutMetric(float64(timedOut))
	}
	return res
}

type batchPointObserver func(idx int, vmErr error, dropped bool, subs []ptinput.PlInputPt, interrupted bool)

func (script *PlScript) runBatchShadowOracle(
	pts []*point.Point,
	signal plruntime.Signal,
	opt *lang.LogOption,
	env BatchEnv,
	startTime time.Time,
	res BatchRunResult,
) BatchRunResult {
	if env.StopOnSignal && signal != nil && signal.ExitSignal() {
		return script.runBatchVM(pts, signal, opt, env, startTime, res, nil)
	}

	shadows := make([]*ptinput.Pt, len(pts))
	for i, pt := range pts {
		if pt == nil {
			continue
		}
		shadowPt := clonePointForShadow(pt, script.opt.Cat)
		shadow := ptinput.PtWrap(script.opt.Cat, shadowPt)
		if env.IPDB != nil {
			shadow.SetIPDB(env.IPDB)
		}
		if env.RefTable != nil {
			shadow.SetPlReferTables(env.RefTable)
		}
		shadows[i] = shadow
	}

	type vmOutcome struct {
		vmErr       error
		dropped     bool
		subs        []ptinput.PlInputPt
		interrupted bool
	}
	outcomes := make([]vmOutcome, len(pts))

	res = script.runBatchVM(pts, signal, opt, env, startTime, res, func(idx int, vmErr error, dropped bool, subs []ptinput.PlInputPt, interrupted bool) {
		var subCopy []ptinput.PlInputPt
		if len(subs) > 0 {
			subCopy = append([]ptinput.PlInputPt(nil), subs...)
		}
		outcomes[idx] = vmOutcome{
			vmErr:       vmErr,
			dropped:     dropped,
			subs:        subCopy,
			interrupted: interrupted,
		}
	})

	if res.Interrupted || (signal != nil && signal.ExitSignal()) {
		return res
	}

	isLogging := script.opt.Cat == point.Logging
	var disableStatus bool
	var ignoreStatus []string
	if opt != nil {
		disableStatus = opt.DisableAddStatusField
		ignoreStatus = opt.IgnoreStatus
	}

	limit := res.NextIndex
	if limit > len(shadows) {
		limit = len(shadows)
	}
	for i := 0; i < limit; i++ {
		if signal != nil && signal.ExitSignal() {
			break
		}
		shadow := shadows[i]
		if shadow == nil {
			continue
		}
		out := outcomes[i]
		if out.interrupted {
			continue
		}
		// Legacy runtime has no deterministic Fuel budget; skip shadow
		// comparison on points intentionally halted by vm.ErrFuelExhausted.
		effFuel := script.vmFuel
		if env.Fuel > 0 {
			effFuel = env.Fuel
		}
		if effFuel > 0 && errors.Is(out.vmErr, vm.ErrFuelExhausted) {
			continue
		}
		proc := script.proc.Load()
		if proc == nil {
			continue
		}
		legErr := proc.Run(shadow, signal)
		if legErr == nil {
			if isLogging && shadow.GetStatusMapping() {
				lang.ProcLoggingStatus(shadow, disableStatus, ignoreStatus)
			}
			shadow.KeyTime2Time()
		}
		for _, sub := range shadow.GetSubPoint() {
			sub.KeyTime2Time()
		}

		vmWrap := ptinput.PtWrap(script.opt.Cat, pts[i])
		vmWrap.MarkDrop(out.dropped)
		for _, sub := range out.subs {
			vmWrap.AppendSubPoint(sub)
		}
		if (out.vmErr != nil) != (legErr != nil) || !shadowPointsEqual(vmWrap, shadow) {
			script.shadowMismatches.Add(1)
		}
	}

	return res
}

func (script *PlScript) runBatchVM(
	pts []*point.Point,
	signal plruntime.Signal,
	opt *lang.LogOption,
	env BatchEnv,
	startTime time.Time,
	res BatchRunResult,
	observe batchPointObserver,
) BatchRunResult {
	isLogging := script.opt.Cat == point.Logging
	var disableStatus bool
	var ignoreStatus []string
	if opt != nil {
		disableStatus = opt.DisableAddStatusField
		ignoreStatus = opt.IgnoreStatus
	}

	pv := ptinput.AcquirePointView()
	defer ptinput.ReleasePointView(pv)

	pv.PrepareBatch(
		script.opt.Cat,
		script.schema,
		script.opt.Bucket,
		script.opt.Cache,
		script.opt.PtWindow,
		env.IPDB,
		env.RefTable,
	)

	// Fast path for empty compiled programs (0 instructions or lone OpHalt):
	// skip VM acquisition/dispatch while preserving exact logging status mapping,
	// time normalization, and metrics.
	if len(script.vmProg.Code) == 0 ||
		(len(script.vmProg.Code) == 1 && script.vmProg.Code[0].Op() == vm.OpHalt) {
		timedOut := 0
		for i, pt := range pts {
			if pt == nil {
				continue
			}
			if signal != nil && signal.ExitSignal() {
				res.Interrupted = true
				if env.StopOnSignal {
					res.NextIndex = i
					break
				}
				res.Processed++
				timedOut++
				if observe != nil {
					observe(i, nil, false, nil, true)
				}
				res.Kept = append(res.Kept, pt)
				continue
			}
			res.Processed++
			pv.RebindBatchPoint(pt)
			if isLogging && pv.GetStatusMapping() {
				lang.ProcLoggingStatus(pv, disableStatus, ignoreStatus)
			}
			dropped := pv.Dropped()
			pv.KeyTime2Time()
			pv.Commit()
			if observe != nil {
				observe(i, nil, dropped, nil, false)
			}
			if dropped {
				res.Dropped++
				continue
			}
			res.Kept = append(res.Kept, pt)
		}
		script.writeMetric(float64(res.Processed), float64(res.Dropped), float64(res.Errors), time.Since(startTime))
		if timedOut > 0 {
			script.writeTimeoutMetric(float64(timedOut))
		}
		return res
	}

	v := vm.Acquire()
	defer vm.Release(v)

	effFuel := script.vmFuel
	if env.Fuel > 0 {
		effFuel = env.Fuel
	}
	vmPrivate := script.vmPrivate
	if env.Fuel > 0 && env.Fuel != script.vmFuel && (script.vmProg.Effects&vm.EffectCreatePoint != 0 || len(script.vmProg.Refs) > 0) {
		vmPrivate = buildAfterUseVMPrivate(
			effFuel,
			script.vmMaxCallDepth,
			script.vmMaxStringBytes,
			script.vmMaxContainerElems,
			script.legacyV1Funcs,
		)
	}
	execOpts := vm.ExecOptions{
		Input:             pv,
		SlotInput:         pv.SlotInput(),
		HostPoint:         pv,
		Signal:            signal,
		Fuel:              effFuel,
		MaxCallDepth:      script.vmMaxCallDepth,
		MaxStringBytes:    script.vmMaxStringBytes,
		MaxContainerElems: script.vmMaxContainerElems,
		Private:           vmPrivate,
		LegacyV1Funcs:     script.legacyV1Funcs,
	}

	// Reuse the single pooled *vm.VM across the batch via v.Execute (which inlines
	// without escaping ExecOptions, avoiding the per-record heap escape in
	// platypus@6c9aedc's ExecuteBatch bind loop).
	timedOut := 0
	for i, pt := range pts {
		if pt == nil {
			continue
		}
		if env.StopOnSignal && signal != nil && signal.ExitSignal() {
			res.Interrupted = true
			res.NextIndex = i
			break
		}
		res.Processed++
		if pv.EnvMutated() {
			pv.PrepareBatch(
				script.opt.Cat,
				script.schema,
				script.opt.Bucket,
				script.opt.Cache,
				script.opt.PtWindow,
				env.IPDB,
				env.RefTable,
			)
		}
		pv.RebindBatchPoint(pt)
		if err := v.Execute(script.vmProg, execOpts); err != nil {
			finishBatchVMPointError(pv, pt, i, err, &res, observe)
			continue
		}
		if v.ExitedBySignal() {
			pv.Commit()
			res.Interrupted = true
			timedOut++
			res.Kept = append(res.Kept, pt)
			if observe != nil {
				observe(i, nil, false, nil, true)
			}
			if env.StopOnSignal {
				res.NextIndex = i + 1
				break
			}
			continue
		}
		if isLogging && pv.GetStatusMapping() {
			lang.ProcLoggingStatus(pv, disableStatus, ignoreStatus)
		}
		dropped := pv.Dropped()
		pv.KeyTime2Time()
		pv.Commit()
		subs := pv.GetSubPoint()
		if len(subs) > 0 {
			for _, sub := range subs {
				sub.KeyTime2Time()
				res.SubPlPts = append(res.SubPlPts, sub)
				if sp := sub.Point(); sp != nil {
					res.SubPoints = append(res.SubPoints, sp)
				}
			}
		}
		if ctxPts := pv.CallbackPtWinMove(); len(ctxPts) > 0 {
			res.Kept = append(res.Kept, ctxPts...)
		}
		if observe != nil {
			observe(i, nil, dropped, subs, false)
		}
		if dropped {
			res.Dropped++
			continue
		}
		res.Kept = append(res.Kept, pt)
	}

	script.writeMetric(float64(res.Processed), float64(res.Dropped), float64(res.Errors), time.Since(startTime))
	if timedOut > 0 {
		script.writeTimeoutMetric(float64(timedOut))
	}
	return res
}

func finishBatchVMPointError(
	pv *ptinput.PointView,
	pt *point.Point,
	origIdx int,
	vmErr error,
	res *BatchRunResult,
	observe batchPointObserver,
) {
	pv.Commit() // CommitPrefixError invariant
	res.Errors++
	res.Kept = append(res.Kept, pt)
	subs := pv.GetSubPoint()
	if len(subs) > 0 {
		for _, sub := range subs {
			sub.KeyTime2Time()
			res.SubPlPts = append(res.SubPlPts, sub)
			if sp := sub.Point(); sp != nil {
				res.SubPoints = append(res.SubPoints, sp)
			}
		}
	}
	if observe != nil {
		observe(origIdx, vmErr, pv.Dropped(), subs, false)
	}
}

func (script *PlScript) Name() string {
	return script.name
}

func (script *PlScript) Category() point.Category {
	return script.opt.Cat
}

func (script *PlScript) NS() string {
	return script.opt.Namespace
}

func (script *PlScript) Meta() map[string]string {
	return script.opt.Meta
}

func (script *PlScript) Content() string {
	return script.content
}

func (script *PlScript) enterRun() bool {
	if script == nil {
		return false
	}
	for {
		cur := script.activeRefs.Load()
		if cur <= 0 {
			return false
		}
		if script.activeRefs.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func (script *PlScript) leaveRun() {
	if script.activeRefs.Add(-1) == 0 {
		script.doCleanup()
	}
}

// AcquireLease pins this script's backing resources (Cache, Bucket, PtWindow)
// until the returned release callback is invoked. Returns (nil, false) if the
// script has already been retired and drained.
func (script *PlScript) AcquireLease() (func(), bool) {
	if !script.enterRun() {
		return nil, false
	}
	var once sync.Once
	return func() {
		once.Do(script.leaveRun)
	}, true
}

// Cleanup retires this script and releases its resources once all in-flight
// executions and active leases finish.
func (script *PlScript) Cleanup() {
	if script == nil {
		return
	}
	script.retiredOnce.Do(func() {
		if script.activeRefs.Add(-1) <= 0 {
			script.doCleanup()
		}
	})
}

func (script *PlScript) doCleanup() {
	script.cleanupOnce.Do(func() {
		if script.opt.Bucket != nil && script.ownsBucket {
			script.opt.Bucket.Close()
		}
		if script.opt.Cache != nil {
			script.opt.Cache.Stop()
		}
		if script.opt.PtWindow != nil {
			script.opt.PtWindow.Deprecated()
		}
	})
}

func (script *PlScript) writeMetric(pt, ptDrop, ptError float64, cost time.Duration) {
	if script.metric != nil {
		script.metric.Write(pt, ptDrop, ptError, cost)
		return
	}
	stats.WriteMetric(script.opt.Meta, pt, ptDrop, ptError, cost)
}

func (script *PlScript) writeTimeoutMetric(ptTimeout float64) {
	if ptTimeout <= 0 {
		return
	}
	if script.metric != nil {
		script.metric.WriteTimeout(ptTimeout)
		return
	}
	stats.WriteTimeout(script.opt.Meta, ptTimeout)
}

func scriptUsesCache(sc *plruntime.Script) bool {
	if sc == nil {
		return false
	}
	return scriptUsesCacheVisited(sc, map[*plruntime.Script]struct{}{})
}

func containsUseCall(src string) bool {
	for i := 0; i < len(src); {
		idx := strings.Index(src[i:], "use")
		if idx < 0 {
			return false
		}
		pos := i + idx
		if pos > 0 && isIdentByte(src[pos-1]) {
			i = pos + 3
			continue
		}
		j := pos + 3
		for j < len(src) && (src[j] == ' ' || src[j] == '\t' || src[j] == '\r' || src[j] == '\n') {
			j++
		}
		if j < len(src) && src[j] == '(' {
			return true
		}
		i = pos + 3
	}
	return false
}

func isIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func scriptUsesCacheVisited(sc *plruntime.Script, visited map[*plruntime.Script]struct{}) bool {
	if sc == nil {
		return false
	}
	if _, seen := visited[sc]; seen {
		return false
	}
	visited[sc] = struct{}{}

	if stmtsUseCache(sc.Ast) {
		return true
	}
	for _, ref := range sc.CallRef {
		if ref == nil {
			continue
		}
		if child, ok := ref.PrivateData.(*plruntime.Script); ok && scriptUsesCacheVisited(child, visited) {
			return true
		}
	}
	return false
}

func stmtsUseCache(stmts ast.Stmts) bool {
	for _, n := range stmts {
		if nodeUsesCache(n) {
			return true
		}
	}
	return false
}

func nodeUsesCache(n *ast.Node) bool {
	if n == nil {
		return false
	}
	switch n.NodeType { //nolint:exhaustive
	case ast.TypeCallExpr:
		c := n.CallExpr()
		switch strings.ToLower(c.Name) {
		case "cache_get", "cache_set":
			return true
		}
		for _, p := range c.Param {
			if nodeUsesCache(p) {
				return true
			}
		}
		for _, p := range c.ParamNormalized {
			if nodeUsesCache(p) {
				return true
			}
		}
	case ast.TypeListLiteral:
		for _, elem := range n.ListLiteral().List {
			if nodeUsesCache(elem) {
				return true
			}
		}
	case ast.TypeMapLiteral:
		for _, kv := range n.MapLiteral().KeyValeList {
			if nodeUsesCache(kv[0]) || nodeUsesCache(kv[1]) {
				return true
			}
		}
	case ast.TypeInExpr:
		e := n.InExpr()
		return nodeUsesCache(e.LHS) || nodeUsesCache(e.RHS)
	case ast.TypeParenExpr:
		return nodeUsesCache(n.ParenExpr().Param)
	case ast.TypeAttrExpr:
		e := n.AttrExpr()
		return nodeUsesCache(e.Obj) || nodeUsesCache(e.Attr)
	case ast.TypeIndexExpr:
		for _, idx := range n.IndexExpr().Index {
			if nodeUsesCache(idx) {
				return true
			}
		}
	case ast.TypeUnaryExpr:
		return nodeUsesCache(n.UnaryExpr().RHS)
	case ast.TypeArithmeticExpr:
		e := n.ArithmeticExpr()
		return nodeUsesCache(e.LHS) || nodeUsesCache(e.RHS)
	case ast.TypeConditionalExpr:
		e := n.ConditionalExpr()
		return nodeUsesCache(e.LHS) || nodeUsesCache(e.RHS)
	case ast.TypeAssignmentExpr:
		e := n.AssignmentExpr()
		for _, lhs := range e.LHS {
			if nodeUsesCache(lhs) {
				return true
			}
		}
		for _, rhs := range e.RHS {
			if nodeUsesCache(rhs) {
				return true
			}
		}
	case ast.TypeSliceExpr:
		e := n.SliceExpr()
		return nodeUsesCache(e.Obj) || nodeUsesCache(e.Start) || nodeUsesCache(e.End) || nodeUsesCache(e.Step)
	case ast.TypeBlockStmt:
		return stmtsUseCache(n.BlockStmt().Stmts)
	case ast.TypeIfelseStmt:
		e := n.IfelseStmt()
		for _, item := range e.IfList {
			if nodeUsesCache(item.Condition) {
				return true
			}
			if item.Block != nil && stmtsUseCache(item.Block.Stmts) {
				return true
			}
		}
		if e.Else != nil && stmtsUseCache(e.Else.Stmts) {
			return true
		}
	case ast.TypeForStmt:
		e := n.ForStmt()
		if nodeUsesCache(e.Init) || nodeUsesCache(e.Cond) || nodeUsesCache(e.Loop) {
			return true
		}
		if e.Body != nil && stmtsUseCache(e.Body.Stmts) {
			return true
		}
	case ast.TypeForInStmt:
		e := n.ForInStmt()
		if nodeUsesCache(e.Varb) || nodeUsesCache(e.Iter) {
			return true
		}
		if e.Body != nil && stmtsUseCache(e.Body.Stmts) {
			return true
		}
	}
	return false
}

func buildAfterUseVMPrivate(
	fuel int64,
	maxCallDepth int,
	maxStringBytes int,
	maxContainerElems int,
	legacyV1Funcs map[string]plruntime.FuncCall,
) map[string]any {
	cfg := &funcs.AfterUseVMConfig{
		Fuel:              fuel,
		MaxCallDepth:      maxCallDepth,
		MaxStringBytes:    maxStringBytes,
		MaxContainerElems: maxContainerElems,
		LegacyV1Funcs:     legacyV1Funcs,
	}
	priv := map[string]any{
		funcs.AfterUseVMConfigKey: cfg,
	}
	cfg.Private = priv
	return priv
}
