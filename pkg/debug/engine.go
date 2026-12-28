// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/GuanceCloud/cliutils/point"
	arbfuncs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	dffunc "github.com/GuanceCloud/pipeline-go/pkg/arbiter/df-func"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/request"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	ptfuncs "github.com/GuanceCloud/pipeline-go/ptinput/funcs"
	"github.com/GuanceCloud/platypus/pkg/ast"
	plruntime "github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	plinput "github.com/GuanceCloud/platypus/pkg/inimpl/guancecloud/input"
	"github.com/GuanceCloud/platypus/pkg/inspect"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

// FullEngineOptions configures NewFullEngine and FullInspectOptions.
type FullEngineOptions struct {
	DefaultFuel          int64
	MaxStringBytes       int
	DefaultMaxSteps      int
	AllowOutboundNetwork bool
}

// NewFullEngine constructs a platypus/pkg/inspect.Engine injected with pipeline-go's
// full 120 real builtins (76 Pipeline v1 + 44 Arbiter v2), matching Legacy v1/v2
// oracle maps, and complete builtin documentation.
func NewFullEngine(opts FullEngineOptions) *inspect.Engine {
	return inspect.NewEngine(FullInspectOptions(opts))
}

// FullInspectOptions builds inspect.EngineOptions wired to pipeline-go's 76 Pipeline
// + 44 Arbiter registries, Legacy oracle maps, and 120 builtin docs.
func FullInspectOptions(opts FullEngineOptions) inspect.EngineOptions {
	pipeReg, pipeLegacyCall, pipeLegacyCheck := getEnginePipelineBundle(opts.AllowOutboundNetwork)
	arbReg, arbLegacyFuncs := getEngineArbiterBundle(opts.AllowOutboundNetwork)

	return inspect.EngineOptions{
		RegistryForProfile: func(profile vm.EvalProfile) *vm.FunctionRegistry {
			if profile == vm.ProfileArbiterV2 {
				return arbReg
			}
			return pipeReg
		},
		BuiltinDocs:     FullBuiltinDocs(),
		LegacyV1Call:    pipeLegacyCall,
		LegacyV1Check:   pipeLegacyCheck,
		LegacyV2Funcs:   arbLegacyFuncs,
		DefaultFuel:     clampFuel(opts.DefaultFuel),
		MaxStringBytes:  clampMaxStringBytes(opts.MaxStringBytes),
		DefaultMaxSteps: clampMaxSteps(opts.DefaultMaxSteps),
	}
}

// --- Persistent per-execution *ptinput.Pt backed by weak.Pointer[*plinput.Point] ---

// enginePtState holds the authoritative *ptinput.Pt backing a single Engine execution's
// *plinput.Point. Each *plinput.Point execution runs on a single goroutine and
// may re-enter point builtins via Wave 1 user functions (e.g. create_point arg
// invoking a user fn that calls set_tag/add_key), so no non-reentrant lock is
// held across builtin callbacks; enginePtStatesMu synchronizes map access only.
type enginePtState struct {
	pt *ptinput.Pt
}

var (
	enginePtStatesMu sync.Mutex
	enginePtStates   = map[weak.Pointer[plinput.Point]]*enginePtState{}
)

// getOrCreateEnginePtState returns the persistent *enginePtState (backed by a real
// *ptinput.Pt) associated with inPt for the lifetime of inPt, automatically
// cleaned up via runtime.AddCleanup when inPt is garbage-collected.
func getOrCreateEnginePtState(inPt *plinput.Point) *enginePtState {
	wp := weak.Make(inPt)

	enginePtStatesMu.Lock()
	st, ok := enginePtStates[wp]
	if !ok {
		st = &enginePtState{pt: newPtFromEnginePoint(inPt)}
		enginePtStates[wp] = st
		runtime.AddCleanup(inPt, func(k weak.Pointer[plinput.Point]) {
			enginePtStatesMu.Lock()
			delete(enginePtStates, k)
			enginePtStatesMu.Unlock()
		}, wp)
	}
	enginePtStatesMu.Unlock()
	return st
}

// newPtFromEnginePoint constructs a real *ptinput.Pt from *plinput.Point with
// deterministically sorted tag and field keys so pt_kvs_keys() is stable.
func newPtFromEnginePoint(inPt *plinput.Point) *ptinput.Pt {
	kvs := make(point.KVs, 0, len(inPt.Tags)+len(inPt.Fields))
	if len(inPt.Tags) > 0 {
		tagKeys := make([]string, 0, len(inPt.Tags))
		for k := range inPt.Tags {
			tagKeys = append(tagKeys, k)
		}
		sort.Strings(tagKeys)
		for _, k := range tagKeys {
			kv := point.NewKV(k, inPt.Tags[k])
			kv.IsTag = true
			kvs = append(kvs, kv)
		}
	}

	var deferredComplex map[string]any
	if len(inPt.Fields) > 0 {
		fieldKeys := make([]string, 0, len(inPt.Fields))
		for k := range inPt.Fields {
			if _, isTag := inPt.Tags[k]; isTag {
				continue
			}
			fieldKeys = append(fieldKeys, k)
		}
		sort.Strings(fieldKeys)
		for _, k := range fieldKeys {
			v := normalizeScalarJSONNumber(inPt.Fields[k])
			switch x := v.(type) {
			case string:
				kvs = append(kvs, point.NewKV(k, x))
			case bool:
				kvs = append(kvs, point.NewKV(k, x))
			case int64:
				kvs = append(kvs, point.NewKV(k, x))
			case int:
				kvs = append(kvs, point.NewKV(k, int64(x)))
			case float64:
				kvs = append(kvs, point.NewKV(k, x))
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
		point.WithTime(inPt.Time),
		point.WithMaxFields(max(1024, len(kvs)+1)),
		point.WithMaxTags(max(256, len(inPt.Tags)+1)),
	}
	if len(inPt.Tags) > 256 {
		var tagBytes int
		for k, v := range inPt.Tags {
			tagBytes += len(k) + len(v) + 2
		}
		ptOpts = append(ptOpts, point.WithMaxKVComposeLen(max(64*1024, tagBytes+64)))
	}
	pt := point.NewPoint(inPt.Measurement, kvs, ptOpts...)
	plpt := ptinput.PtWrap(point.Logging, pt)
	plpt.MarkDrop(inPt.Drop)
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
	return plpt
}

// syncBackTo projects the authoritative *ptinput.Pt state back into inPt so VM
// OpLoadKey reads and platypus/pkg/inspect's materializePoint observe every mutation.
func (s *enginePtState) syncBackTo(inPt *plinput.Point) {
	if inPt == nil || s.pt == nil {
		return
	}
	inPt.Measurement = s.pt.GetPtName()
	inPt.Time = s.pt.PtTime()
	inPt.Drop = s.pt.Dropped()

	tags := s.pt.Tags()
	fields := s.pt.Fields()

	if inPt.Tags == nil {
		inPt.Tags = make(map[string]string, len(tags))
	} else {
		clear(inPt.Tags)
	}
	if inPt.Fields == nil {
		inPt.Fields = make(map[string]any, len(fields))
	} else {
		clear(inPt.Fields)
	}
	if inPt.Meta == nil {
		inPt.Meta = make(map[string]*plinput.TFMeta, len(tags)+len(fields))
	} else {
		clear(inPt.Meta)
	}

	for k, v := range tags {
		inPt.Tags[k] = v
		inPt.Meta[k] = plinput.GetMeta(ast.String, plinput.PtTag)
	}
	for k := range fields {
		rawVal, dt, err := s.pt.GetRaw(k)
		if err != nil {
			continue
		}
		inPt.Fields[k] = sanitizeDebugValue(rawVal)
		inPt.Meta[k] = plinput.GetMeta(dt, plinput.PtField)
	}
}

// --- Cached Engine Pipeline v1 bundle (76 real ptinput/funcs builtins, Tier-1 preserved!) ---

type enginePipelineBundle struct {
	reg         *vm.FunctionRegistry
	legacyCall  map[string]plruntime.FuncCall
	legacyCheck map[string]plruntime.FuncCheck
}

var (
	enginePipelineSandboxOnce sync.Once
	enginePipelineSandbox     enginePipelineBundle

	enginePipelineNetOnce sync.Once
	enginePipelineNet     enginePipelineBundle
)

func getEnginePipelineBundle(allowNetwork bool) (*vm.FunctionRegistry, map[string]plruntime.FuncCall, map[string]plruntime.FuncCheck) {
	if allowNetwork {
		enginePipelineNetOnce.Do(func() {
			enginePipelineNet = buildEnginePipelineBundle(true)
		})
		return enginePipelineNet.reg, enginePipelineNet.legacyCall, enginePipelineNet.legacyCheck
	}
	enginePipelineSandboxOnce.Do(func() {
		enginePipelineSandbox = buildEnginePipelineBundle(false)
	})
	return enginePipelineSandbox.reg, enginePipelineSandbox.legacyCall, enginePipelineSandbox.legacyCheck
}

// purePipelineBuiltins never call vmHostPoint(v) and run 100% natively from
// ptfuncs.DefaultPipelineVMRegistry() without any engine point wrapping.
var purePipelineBuiltins = map[string]bool{
	"len":          true,
	"strlen":       true,
	"match":        true,
	"cidr":         true,
	"load_json":    true,
	"hash":         true,
	"append":       true,
	"parse_int":    true,
	"format_int":   true,
	"timestamp":    true,
	"slice_string": true,
	"sample":       true,
	"value_type":   true,
	"exit":         true,
	"add_pattern":  true,
	"delete":       true,
}

// pipelineKeyNameParam0 lists Tier-1 Invoke Pipeline builtins whose Param[0] is
// a field/key identifier name rather than an evaluated value expression.
var pipelineKeyNameParam0 = map[string]bool{
	"add_key":    true,
	"set_tag":    true,
	"strfmt":     true,
	"user_agent": true,
	"geoip":      true,
	"url_parse":  true,
	"kv_split":   true,
	"json_all":   true,
	"gjson":      true,
	"parse_date": true,
}

func buildEnginePipelineBundle(allowNetwork bool) enginePipelineBundle {
	realReg := ptfuncs.DefaultPipelineVMRegistry()

	adaptedCalls := make(map[string]plruntime.FuncCall, len(ptfuncs.FuncsMap))
	checkMap := make(map[string]plruntime.FuncCheck, len(ptfuncs.FuncsCheckMap))
	for k, fn := range ptfuncs.FuncsCheckMap {
		checkMap[k] = fn
	}

	names := make([]string, 0, len(ptfuncs.FuncsMap))
	for name := range ptfuncs.FuncsMap {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		rawCall := ptfuncs.FuncsMap[name]
		if name == "http_request" && !allowNetwork {
			rawCall = blockedPipelineHTTPRequest
		}
		adaptedCalls[name] = adaptPipelineCallForEngine(rawCall, adaptedCalls)
	}

	builder := vm.NewRegistryBuilder()
	for _, name := range names {
		realSpec, hasReal := realReg.Lookup(name)

		// 1. Pure Tier-1 builtins that never touch v.HostPoint(): register verbatim!
		if hasReal && purePipelineBuiltins[name] {
			builder.MustRegister(realSpec)
			continue
		}

		// 2. Point-touching Tier-1 Invoke builtins (add_key, set_tag, strfmt,
		//    pt_kvs_*, pt_name, user_agent, kv_split, json_all, gjson, geoip,
		//    url_parse, parse_date): preserve Tier-1 Invoke so the Register VM
		//    evaluates ALL Wave-1 argument expressions (??, f()[0], fn defaults)
		//    natively before executing the real ptfuncs implementation against
		//    the persistent per-execution *ptinput.Pt!
		if hasReal && realSpec.Invoke != nil && !(name == "http_request" && !allowNetwork) {
			wrapped := wrapTier1PipelinePtSpec(name, realSpec, checkMap[name], ptfuncs.FuncsMap[name], adaptedCalls)
			builder.MustRegister(&wrapped)
			continue
		}

		// 3. RawInvoke / Tier-2 builtins (grok, json, rename, cast, drop, create_point,
		//    http_request, etc.): bridge through persistent per-execution *ptinput.Pt.
		effects := vm.EffectReadPoint | vm.EffectWritePoint
		if hasReal {
			effects = realSpec.Effects
		}
		spec := vm.NewLegacyV1FunctionSpec(name, checkMap[name], adaptedCalls[name], effects)
		if hasReal {
			spec.NoLocalMutation = realSpec.NoLocalMutation
		}
		builder.MustRegister(&spec)
	}

	return enginePipelineBundle{
		reg:         builder.Build(),
		legacyCall:  adaptedCalls,
		legacyCheck: checkMap,
	}
}

type engineTier1SlotPlan struct {
	origIdx         int
	keepOriginalAST bool
	namedLHS        []*ast.Node
	startPos        token.LnColPos
}

type engineTier1PtConstData struct {
	realCD     any
	normExpr   *ast.CallExpr
	slots      []engineTier1SlotPlan
	key0Raw    string
	key0IsName bool
}

func wrapTier1PipelinePtSpec(
	name string,
	realSpec *vm.FunctionSpec,
	legacyCheck plruntime.FuncCheck,
	legacyCall plruntime.FuncCall,
	adaptedAll map[string]plruntime.FuncCall,
) vm.FunctionSpec {
	spec := *realSpec
	origCheck := realSpec.Check
	origInvoke := realSpec.Invoke

	spec.Check = func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
		var realCD any
		if origCheck != nil {
			var err error
			realCD, err = origCheck(ctx, expr)
			if err != nil {
				return nil, err
			}
		}

		// Build a cloned CallExpr so legacyCheck can normalize named/optional
		// params and precompile PrivateData without mutating expr.Param (which
		// the VM bytecode compiler needs intact to evaluate all arguments).
		normExpr := *expr
		normExpr.Param = make([]*ast.Node, len(expr.Param))
		nodeToOrig := make(map[*ast.Node]int, len(expr.Param)*2)
		for i, p := range expr.Param {
			normExpr.Param[i] = p
			if p != nil {
				nodeToOrig[p] = i
				if p.NodeType == ast.TypeAssignmentExpr {
					ae := p.AssignmentExpr()
					if len(ae.RHS) == 1 && ae.RHS[0] != nil {
						nodeToOrig[ae.RHS[0]] = i
					}
				}
			}
		}

		if legacyCheck != nil {
			checkTask := plruntime.GetContext()
			checkTask.ResetForBridge(ctx.ScriptName(), nil, nil, nil, nil)
			plErr := legacyCheck(checkTask, &normExpr)
			plruntime.PutContext(checkTask)
			if plErr != nil {
				return nil, plErr
			}
		}

		slots := make([]engineTier1SlotPlan, len(normExpr.Param))
		for s, node := range normExpr.Param {
			if node == nil {
				slots[s] = engineTier1SlotPlan{origIdx: -1}
				continue
			}
			origIdx, ok := nodeToOrig[node]
			if !ok {
				origIdx = -1
			}
			var namedLHS []*ast.Node
			valNode := node
			if node.NodeType == ast.TypeAssignmentExpr {
				ae := node.AssignmentExpr()
				namedLHS = ae.LHS
				if len(ae.RHS) == 1 && ae.RHS[0] != nil {
					valNode = ae.RHS[0]
				}
			}
			keepAST := false
			if s == 0 && pipelineKeyNameParam0[name] {
				keepAST = true
			} else if name == "gjson" && s == 2 {
				keepAST = true
			} else if valNode != nil {
				switch valNode.NodeType {
				case ast.TypeStringLiteral, ast.TypeIntegerLiteral, ast.TypeFloatLiteral,
					ast.TypeBoolLiteral, ast.TypeNilLiteral:
					keepAST = true
				case ast.TypeListLiteral:
					// Preserve static list literals for kv_split / json_all / pt_kvs_set_map
					// when every element is a literal (no nested Wave-1 expressions).
					if isPureLiteralNode(valNode) {
						keepAST = true
					}
				}
			}
			slots[s] = engineTier1SlotPlan{
				origIdx:         origIdx,
				keepOriginalAST: keepAST,
				namedLHS:        namedLHS,
				startPos:        node.StartPos(),
			}
		}

		cd := &engineTier1PtConstData{
			realCD:     realCD,
			normExpr:   &normExpr,
			slots:      slots,
			key0IsName: pipelineKeyNameParam0[name],
		}
		if cd.key0IsName && len(normExpr.Param) > 0 && normExpr.Param[0] != nil {
			cd.key0Raw = extractSimpleKeyName(normExpr.Param[0])
		}
		return cd, nil
	}

	spec.Invoke = func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
		cd, _ := site.ConstData.(*engineTier1PtConstData)
		// If running on a real ptinput.PlInputPt (e.g. direct host), delegate
		// directly to the original zero-boxing Tier-1 Invoke.
		if _, isRealHP := v.HostPoint().(ptinput.PlInputPt); isRealHP {
			siteCopy := *site
			if cd != nil {
				siteCopy.ConstData = cd.realCD
			}
			return origInvoke(v, &siteCopy, args, dst)
		}
		if _, isRealIn := v.Input().(ptinput.PlInputPt); isRealIn {
			siteCopy := *site
			if cd != nil {
				siteCopy.ConstData = cd.realCD
			}
			return origInvoke(v, &siteCopy, args, dst)
		}

		inPt, ok := v.Input().(*plinput.Point)
		if !ok || inPt == nil || cd == nil {
			return 0, nil
		}

		// Preserve add_key(k, x = expr) local assignment side-effect.
		if name == "add_key" && len(args) > 1 && site.ArgNames != nil && len(site.ArgNames) > 1 && site.ArgNames[1] != "" {
			v.SetLocal(site.ArgNames[1], args[1])
		}

		state := getOrCreateEnginePtState(inPt)

		subTask := plruntime.GetContext()
		defer plruntime.PutContext(subTask)

		progName := ""
		if p := v.Program(); p != nil {
			progName = p.Name
		}
		subTask.ResetForBridge(progName, state.pt, adaptedAll, v.Signal(), nil)
		subTask.SetHost(v)

		// If Param[0] is a key name that may refer to a VM local variable
		// (e.g. 1-arg add_key(foo), set_tag(foo), user_agent(ua_var), etc.),
		// seed that local into subTask so ctx.GetKey(key) resolves locals first.
		if cd.key0IsName && cd.key0Raw != "" {
			if lv, exists := v.GetLocal(cd.key0Raw); exists {
				goVal, dt := v.Objects.ToAny(lv)
				_ = subTask.SetVarb(cd.key0Raw, goVal, dt)
			}
		}

		synthExpr := *cd.normExpr
		synthParams := make([]*ast.Node, len(cd.normExpr.Param))
		for s, sp := range cd.slots {
			if sp.origIdx < 0 || sp.keepOriginalAST || sp.origIdx >= len(args) {
				synthParams[s] = cd.normExpr.Param[s]
				continue
			}
			varName := "\x00v" + strconv.Itoa(sp.origIdx)
			goVal, dt := v.Objects.ToAny(args[sp.origIdx])
			_ = subTask.SetVarb(varName, goVal, dt)
			idNode := ast.WrapIdentifier(&ast.Identifier{Name: varName, Start: sp.startPos})
			if len(sp.namedLHS) > 0 {
				synthParams[s] = ast.WrapAssignmentStmt(&ast.AssignmentExpr{
					LHS:   sp.namedLHS,
					RHS:   []*ast.Node{idNode},
					Op:    ast.EQ,
					OpPos: sp.startPos,
				})
			} else {
				synthParams[s] = idNode
			}
		}
		synthExpr.Param = synthParams

		plErr := legacyCall(subTask, &synthExpr)
		state.syncBackTo(inPt)

		if subTask.ProcExit() {
			v.FrameExit()
		}
		if plErr != nil {
			return 0, plErr
		}

		nRet := subTask.Regs.Count()
		for i := 0; i < nRet && i < len(dst); i++ {
			val, dt, err := subTask.Regs.Get(plruntime.PlRegRange(i))
			if err == nil {
				dst[i] = v.Objects.FromAny(val, dt)
			}
		}
		return nRet, nil
	}

	return spec
}

func isPureLiteralNode(n *ast.Node) bool {
	if n == nil {
		return true
	}
	switch n.NodeType {
	case ast.TypeStringLiteral, ast.TypeIntegerLiteral, ast.TypeFloatLiteral,
		ast.TypeBoolLiteral, ast.TypeNilLiteral:
		return true
	case ast.TypeListLiteral:
		for _, elem := range n.ListLiteral().List {
			if !isPureLiteralNode(elem) {
				return false
			}
		}
		return true
	case ast.TypeMapLiteral:
		for _, kv := range n.MapLiteral().KeyValeList {
			if !isPureLiteralNode(kv[0]) || !isPureLiteralNode(kv[1]) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func extractSimpleKeyName(n *ast.Node) string {
	if n == nil {
		return ""
	}
	switch n.NodeType {
	case ast.TypeIdentifier:
		return n.Identifier().Name
	case ast.TypeStringLiteral:
		return n.StringLiteral().Val
	case ast.TypeAttrExpr:
		return n.AttrExpr().String()
	default:
		return ""
	}
}

// adaptPipelineCallForEngine bridges platypus/pkg/inspect's *input.Point into the
// persistent per-execution *ptinput.Pt so Tier-2 RawInvoke Pipeline builtins
// AND Legacy AST oracle execution share identical point/sub-point semantics.
func adaptPipelineCallForEngine(fn plruntime.FuncCall, adaptedAll map[string]plruntime.FuncCall) plruntime.FuncCall {
	return func(ctx *plruntime.Task, expr *ast.CallExpr) *errchain.PlError {
		if ctx == nil {
			return fn(ctx, expr)
		}
		if _, ok := ctx.InData().(ptinput.PlInputPt); ok {
			return fn(ctx, expr)
		}
		inPt, ok := ctx.InData().(*plinput.Point)
		if !ok || inPt == nil {
			return fn(ctx, expr)
		}

		state := getOrCreateEnginePtState(inPt)

		subTask := plruntime.GetContext()
		defer plruntime.PutContext(subTask)

		callTable := adaptedAll
		if v, okVM := ctx.Host().(*vm.VM); okVM && v != nil && v.Program() != nil && len(v.Program().Functions) > 1 {
			merged := make(map[string]plruntime.FuncCall, len(adaptedAll)+len(v.Program().Functions))
			for k, f := range adaptedAll {
				merged[k] = f
			}
			for i := 1; i < len(v.Program().Functions); i++ {
				fnName := v.Program().Functions[i].Name
				if fnName != "" {
					if uf, exists := ctx.GetFuncCall(fnName); exists {
						merged[fnName] = uf
					}
				}
			}
			callTable = merged
		}

		subTask.ResetForBridge(ctx.Name(), state.pt, callTable, ctx.Signal(), nil)
		if host := ctx.Host(); host != nil {
			subTask.SetHost(host)
		}

		origLocals := map[string]*plruntime.Varb{}
		ctx.RangeCurrentStack(func(k string, varb *plruntime.Varb) bool {
			if varb != nil {
				origLocals[k] = &plruntime.Varb{Value: varb.Value, DType: varb.DType}
				_ = subTask.SetVarb(k, varb.Value, varb.DType)
			}
			return true
		})
		for ident := range collectCallExprIdents(expr) {
			if _, already := origLocals[ident]; already {
				continue
			}
			v, err := ctx.GetKey(ident)
			if err != nil || v == nil {
				continue
			}
			if ptV, ptDT, ptErr := inPt.Get(ident); ptErr == nil && sameVarbValue(ptDT, ptV, v.DType, v.Value) {
				continue
			}
			origLocals[ident] = &plruntime.Varb{Value: v.Value, DType: v.DType}
			_ = subTask.SetVarb(ident, v.Value, v.DType)
		}

		plErr := fn(subTask, expr)
		state.syncBackTo(inPt)

		subTask.RangeCurrentStack(func(k string, varb *plruntime.Varb) bool {
			if varb == nil {
				return true
			}
			if orig, existed := origLocals[k]; existed && sameVarbValue(orig.DType, orig.Value, varb.DType, varb.Value) {
				return true
			}
			_ = ctx.SetVarb(k, varb.Value, varb.DType)
			return true
		})
		if subTask.ProcExit() {
			ctx.SetExit()
		}
		if plErr != nil {
			return plErr
		}

		for i := 0; i < subTask.Regs.Count(); i++ {
			val, dt, err := subTask.Regs.Get(plruntime.PlRegRange(i))
			if err == nil {
				ctx.Regs.ReturnAppend(val, dt)
			}
		}
		return nil
	}
}

// --- Cached Engine Arbiter v2 bundle (44 real pkg/arbiter/builtin-funcs builtins, ALL Tier-1!) ---

type engineArbiterBundle struct {
	reg         *vm.FunctionRegistry
	legacyFuncs map[string]*runtimev2.Fn
}

var (
	engineArbiterSandboxOnce sync.Once
	engineArbiterSandbox     engineArbiterBundle

	engineArbiterNetOnce sync.Once
	engineArbiterNet     engineArbiterBundle
)

func getEngineArbiterBundle(allowNetwork bool) (*vm.FunctionRegistry, map[string]*runtimev2.Fn) {
	if allowNetwork {
		engineArbiterNetOnce.Do(func() {
			engineArbiterNet = buildEngineArbiterBundle(true)
		})
		return engineArbiterNet.reg, engineArbiterNet.legacyFuncs
	}
	engineArbiterSandboxOnce.Do(func() {
		engineArbiterSandbox = buildEngineArbiterBundle(false)
	})
	return engineArbiterSandbox.reg, engineArbiterSandbox.legacyFuncs
}

// buildEngineArbiterBundle keeps all 36 pure/data Arbiter builtins on their exact
// Tier-1 fastInvoke specs from arbfuncs.BuildArbiterVMRegistry(nil) and upgrades
// all 8 context-bound Arbiter builtins (dql, dql_timerange_get, trigger, printf,
// push_log, setopt, http_request, call_func) to Tier-1 Invoke specs so Wave-1
// expressions (??, f()[0], fn defaults) work inside every Arbiter builtin call.
func buildEngineArbiterBundle(allowNetwork bool) engineArbiterBundle {
	realReg := arbfuncs.BuildArbiterVMRegistry(nil)
	legacyFns := buildEngineArbiterLegacyFuncs(allowNetwork)

	names := make([]string, 0, len(arbfuncs.Funcs))
	for name := range arbfuncs.Funcs {
		names = append(names, name)
	}
	sort.Strings(names)

	strfmtSpec, _ := realReg.Lookup("strfmt")

	b := vm.NewRegistryBuilder()
	for _, name := range names {
		realSpec, ok := realReg.Lookup(name)
		if !ok || realSpec == nil {
			continue
		}
		switch name {
		case "trigger":
			b.MustRegister(makeEngineArbiterTier1Spec(name, realSpec, arbfuncs.FnTriggerDesc.Params, false, engineArbiterInvokeTrigger(realSpec)))
		case "printf":
			b.MustRegister(makeEngineArbiterTier1Spec(name, realSpec, arbfuncs.FnPrintfDesc.Params, true, engineArbiterInvokePrintf(realSpec, strfmtSpec)))
		case "push_log":
			b.MustRegister(makeEngineArbiterTier1Spec(name, realSpec, arbfuncs.FnPushLogDesc.Params, false, engineArbiterInvokePushLog(realSpec)))
		case "dql":
			b.MustRegister(makeEngineArbiterTier1Spec(name, realSpec, arbfuncs.FnDQLDesc.Params, false, engineArbiterInvokeDQL(realSpec)))
		case "dql_timerange_get":
			b.MustRegister(makeEngineArbiterTier1Spec(name, realSpec, arbfuncs.FnDQLTimerangeGetDesc.Params, false, engineArbiterInvokeDQLTimeRange()))
		case "setopt":
			b.MustRegister(makeEngineArbiterTier1Spec(name, realSpec, arbfuncs.FnSetoptDesc.Params, false, engineArbiterInvokeSetopt()))
		case "http_request":
			b.MustRegister(makeEngineArbiterTier1Spec(name, realSpec, arbfuncs.FnHTTPRequestDesc.Params, false, engineArbiterInvokeHTTPRequest(allowNetwork)))
		case "call_func":
			b.MustRegister(makeEngineArbiterTier1Spec(name, realSpec, arbfuncs.FnCallFuncDesc.Params, false, engineArbiterInvokeCallFunc()))
		default:
			// All 36 pure/data builtins stay 100% untouched on real Tier-1 fastInvoke.
			b.MustRegister(realSpec)
		}
	}

	return engineArbiterBundle{
		reg:         b.Build(),
		legacyFuncs: legacyFns,
	}
}

func makeEngineArbiterTier1Spec(
	name string,
	realSpec *vm.FunctionSpec,
	params []*runtimev2.Param,
	variadic bool,
	invoke vm.BuiltinFunc,
) *vm.FunctionSpec {
	fn := arbfuncs.Funcs[name]
	spec := vm.FunctionSpec{
		Name:            name,
		MinArgs:         0,
		MaxArgs:         vm.VariadicArgs,
		Effects:         realSpec.Effects,
		NoLocalMutation: realSpec.NoLocalMutation,
		Invoke:          invoke,
		Check: func(ctx *vm.CompileContext, e *ast.CallExpr) (any, error) {
			if fn != nil && fn.CallCheck != nil {
				checkTask := runtimev2.GetTask(ctx.ScriptName(), arbfuncs.Funcs)
				plErr := fn.CallCheck(checkTask, e)
				runtimev2.PutTask(checkTask)
				if plErr != nil {
					return nil, plErr
				}
			}
			// Mirror pkg/arbiter/builtin-funcs/vm_registry.go parameter reordering
			// so non-variadic calls emit evaluated arguments in ParamNormalized order.
			if !variadic {
				n := 0
				for _, arg := range e.ParamNormalized {
					if arg != nil {
						e.Param[n] = arg
						n++
					}
				}
				e.Param = e.Param[:n]
			} else if len(e.ParamNormalized) > 0 && e.ParamNormalized[0] != nil {
				if len(e.Param) == 1 {
					e.Param[0] = e.ParamNormalized[0]
				}
			}
			return e.PrivateData, nil
		},
	}
	_ = params
	return &spec
}

func unpackArbiterTier1Args(v *vm.VM, site *vm.CallSite, params []*runtimev2.Param, args []vm.Value) ([]any, error) {
	vals := make([]any, len(params))
	inIdx := 0
	for i, p := range params {
		if site.RawExpr == nil || i >= len(site.RawExpr.ParamNormalized) || site.RawExpr.ParamNormalized[i] == nil {
			if p.Val != nil {
				vals[i] = p.Val()
			}
			continue
		}
		if inIdx >= len(args) {
			if p.Val != nil {
				vals[i] = p.Val()
			}
			continue
		}
		argVal := args[inIdx]
		inIdx++
		if len(p.Typs) > 0 && !matchArbiterDType(p.Typs, argVal.Kind.DType()) {
			return nil, fmt.Errorf("param %s with unsupported value type", p.Name)
		}
		goVal, _ := v.Objects.ToAny(argVal)
		vals[i] = goVal
	}
	return vals, nil
}

func matchArbiterDType(allowed []ast.DType, dt ast.DType) bool {
	for _, t := range allowed {
		if t == dt {
			return true
		}
	}
	return false
}

func engineArbiterInvokeTrigger(realSpec *vm.FunctionSpec) vm.BuiltinFunc {
	return func(v *vm.VM, site *vm.CallSite, args, dst []vm.Value) (int, error) {
		if _, has := v.PrivateV2(arbfuncs.PTrigger); has && realSpec.Invoke != nil {
			return realSpec.Invoke(v, site, args, dst)
		}
		vals, err := unpackArbiterTier1Args(v, site, arbfuncs.FnTriggerDesc.Params, args)
		if err != nil {
			return 0, err
		}
		resVal := sanitizeDebugValue(vals[0])
		status, _ := vals[1].(string)
		dimTags, _ := vals[2].(map[string]any)
		relData, _ := vals[3].(map[string]any)
		wsUUID, _ := vals[4].(string)

		tr := trigger.NewTr()
		tr.Trigger(resVal, status, sanitizeDebugMap(dimTags), sanitizeDebugMap(relData), wsUUID)
		if rawRec, ok := v.PrivateV2(inspect.PrivateV2TriggersKey); ok {
			if rec, okR := rawRec.(*inspect.TriggerRecorder); okR && rec != nil {
				for _, td := range tr.Result() {
					entry := map[string]any{
						"result":         sanitizeDebugValue(td.Result),
						"status":         td.Status,
						"dimension_tags": td.DimensionTags,
						"related_data":   sanitizeDebugMap(td.RelatedData),
					}
					if td.CheckWorkspaceUUID != "" {
						entry["check_workspace_uuid"] = td.CheckWorkspaceUUID
					}
					rec.Add(entry)
				}
			}
		}
		return 0, nil
	}
}

var engineArbiterStrfmtSite = vm.CallSite{Name: "strfmt"}

func engineArbiterInvokePrintf(realSpec, strfmtSpec *vm.FunctionSpec) vm.BuiltinFunc {
	return func(v *vm.VM, site *vm.CallSite, args, dst []vm.Value) (int, error) {
		if _, has := v.PrivateV2(arbfuncs.PStdout); has && realSpec.Invoke != nil {
			return realSpec.Invoke(v, site, args, dst)
		}
		if len(args) == 0 || args[0].Kind != vm.KindString {
			return 0, errors.New("param format with unsupported value type")
		}
		// Delegate formatting to arbfuncs's real Tier-1 strfmt fastInvoke so
		// printf shares 100% identical JSON marshaling for maps/lists ({"a":1})
		// and boundedFormat 1 MiB width / 16 MiB output guards with Legacy.
		var out string
		if strfmtSpec != nil && strfmtSpec.Invoke != nil {
			var outVal [1]vm.Value
			if _, err := strfmtSpec.Invoke(v, &engineArbiterStrfmtSite, args, outVal[:]); err != nil {
				return 0, errors.New(strings.Replace(err.Error(), "strfmt ", "printf ", 1))
			}
			out = outVal[0].Str
		} else {
			out = args[0].Str
		}
		if len(out) > maxCapturedStdoutBytes {
			out = out[:maxCapturedStdoutBytes]
		}
		if out != "" {
			if rawRec, ok := v.PrivateV2(inspect.PrivateV2StdoutKey); ok {
				if sr, okSR := rawRec.(*inspect.StdoutRecorder); okSR && sr != nil {
					sr.WriteLine(strings.TrimRight(out, "\n"))
				}
			}
		}
		return 0, nil
	}
}

func engineArbiterInvokePushLog(realSpec *vm.FunctionSpec) vm.BuiltinFunc {
	return func(v *vm.VM, site *vm.CallSite, args, dst []vm.Value) (int, error) {
		if _, has := v.PrivateV2(arbfuncs.PLogWriter); has && realSpec.Invoke != nil {
			return realSpec.Invoke(v, site, args, dst)
		}
		vals, err := unpackArbiterTier1Args(v, site, arbfuncs.FnPushLogDesc.Params, args)
		if err != nil {
			return 0, err
		}
		data := vals[0]
		index, _ := vals[1].(string)

		var accepted int64 = 1
		if slice, ok := data.([]any); ok {
			accepted = int64(len(slice))
		}
		recordEnginePushLog(v.PrivateV2, index, data)

		result := map[string]any{
			"ok":       true,
			"accepted": accepted,
			"error":    "",
		}
		if len(dst) > 0 {
			dst[0] = v.Objects.FromAny(result, ast.Map)
		}
		return 1, nil
	}
}

func recordEnginePushLog(lookup func(runtimev2.TaskP) (any, bool), index string, data any) {
	rawOut, ok := lookup(inspect.PrivateV2OutputKey)
	if !ok {
		return
	}
	outMap, okM := rawOut.(map[string]any)
	if !okM {
		return
	}
	existing, _ := outMap["push_logs"].([]any)
	if len(existing) >= maxCapturedPushLogs {
		outMap["push_logs_truncated"] = true
		return
	}
	existing = append(existing, map[string]any{
		"index": index,
		"data":  sanitizeDebugValue(data),
	})
	outMap["push_logs"] = existing
}

func engineArbiterInvokeDQL(realSpec *vm.FunctionSpec) vm.BuiltinFunc {
	return func(v *vm.VM, site *vm.CallSite, args, dst []vm.Value) (int, error) {
		if _, has := v.PrivateV2(arbfuncs.PDQLCli); has && realSpec.Invoke != nil {
			return realSpec.Invoke(v, site, args, dst)
		}
		vals, err := unpackArbiterTier1Args(v, site, arbfuncs.FnDQLDesc.Params, args)
		if err != nil {
			return 0, err
		}
		query, _ := vals[0].(string)
		qtype, _ := vals[1].(string)
		limit, _ := anyToInt64(vals[2])
		offset, _ := anyToInt64(vals[3])
		slimit, _ := anyToInt64(vals[4])
		timeRange, _ := vals[5].([]any)
		wsUUID, _ := vals[6].(string)
		alignTime, _ := vals[7].(bool)
		disableSampling, _ := vals[8].(bool)
		var uuids []string
		if wsUUID != "" {
			uuids = []string{wsUUID}
		}

		mockCli := mockDQLFromLookup(v.PrivateV2)
		pos := token.InvalidLnColPos
		if site.RawExpr != nil {
			pos = site.RawExpr.NamePos
		}
		resp, qErr := mockCli.Query(pos, query, qtype, limit, offset, slimit, timeRange, alignTime, disableSampling, uuids...)
		if qErr != nil {
			return 0, qErr
		}
		if len(dst) > 0 {
			dst[0] = v.Objects.FromAny(resp, ast.Map)
		}
		return 1, nil
	}
}

func isNilContextValue(v any) bool {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	}
	return false
}

func engineArbiterInvokeDQLTimeRange() vm.BuiltinFunc {
	return func(v *vm.VM, _ *vm.CallSite, _ []vm.Value, dst []vm.Value) (int, error) {
		var tr []int64
		if pv, has := v.PrivateV2(arbfuncs.PDQLCli); has {
			cli, ok := pv.(dql.DQL)
			if !ok || isNilContextValue(cli) {
				return 0, fmt.Errorf("context data %s type is unexpected", arbfuncs.PDQLCli)
			}
			tr = cli.TimeRange()
			if len(tr) != 2 {
				end := time.Now().UnixMilli()
				tr = []int64{end - int64(15*time.Minute/time.Millisecond), end}
			}
		} else {
			tr = mockDQLFromLookup(v.PrivateV2).TimeRange()
		}
		list := []any{tr[0], tr[1]}
		if len(dst) > 0 {
			dst[0] = v.Objects.FromAny(list, ast.List)
		}
		return 1, nil
	}
}

func engineArbiterInvokeSetopt() vm.BuiltinFunc {
	return func(v *vm.VM, site *vm.CallSite, args, _ []vm.Value) (int, error) {
		var injectedOpt *opt.Option
		hasInjected := false
		if pv, has := v.PrivateV2(arbfuncs.POptions); has {
			o, ok := pv.(*opt.Option)
			if !ok || isNilContextValue(o) {
				return 0, fmt.Errorf("context data %s type is unexpected", arbfuncs.POptions)
			}
			injectedOpt = o
			hasInjected = true
		}
		vals, err := unpackArbiterTier1Args(v, site, arbfuncs.FnSetoptDesc.Params, args)
		if err != nil {
			return 0, err
		}
		ka, _ := anyToInt64(vals[0])
		if hasInjected {
			injectedOpt.SetTriggerKeepalive(int(ka))
			return 0, nil
		}
		if rawOut, ok := v.PrivateV2(inspect.PrivateV2OutputKey); ok {
			if outMap, okM := rawOut.(map[string]any); okM {
				outMap["options"] = map[string]any{
					"trigger_keepalive": int(ka),
				}
			}
		}
		return 0, nil
	}
}

func engineArbiterInvokeHTTPRequest(allowNetwork bool) vm.BuiltinFunc {
	return func(v *vm.VM, site *vm.CallSite, args, dst []vm.Value) (int, error) {
		var cli request.HTTPCli
		if pv, has := v.PrivateV2(arbfuncs.PHTTPClient); has {
			c, ok := pv.(request.HTTPCli)
			if !ok || isNilContextValue(c) {
				return 0, fmt.Errorf("context data %s type is unexpected", arbfuncs.PHTTPClient)
			}
			cli = c
		} else if allowNetwork {
			cli = request.NewHTTPClient(10 * time.Second)
		} else {
			cli = blockedHTTPClient{}
		}

		vals, err := unpackArbiterTier1Args(v, site, arbfuncs.FnHTTPRequestDesc.Params, args)
		if err != nil {
			return 0, err
		}
		method, _ := vals[0].(string)
		rawURL, _ := vals[1].(string)
		body := vals[2]
		headers, _ := vals[3].(map[string]any)

		var result map[string]any
		if r, reqErr := cli.Request(method, rawURL, headers, body); reqErr != nil {
			result = map[string]any{"error": reqErr.Error()}
		} else {
			result = r
		}
		if len(dst) > 0 {
			dst[0] = v.Objects.FromAny(result, ast.Map)
		}
		return 1, nil
	}
}

func engineArbiterInvokeCallFunc() vm.BuiltinFunc {
	return func(v *vm.VM, site *vm.CallSite, args, dst []vm.Value) (int, error) {
		var cli dffunc.DFCall
		if pv, has := v.PrivateV2(arbfuncs.PCallFunc); has {
			injected, ok := pv.(dffunc.DFCall)
			if !ok || isNilContextValue(injected) {
				return 0, fmt.Errorf("context data %s type is unexpected", arbfuncs.PCallFunc)
			}
			cli = injected
		} else {
			cli = blockedDFCall{}
		}

		vals, err := unpackArbiterTier1Args(v, site, arbfuncs.FnCallFuncDesc.Params, args)
		if err != nil {
			return 0, err
		}
		name, _ := vals[0].(string)
		kwargs, _ := vals[1].(map[string]any)
		result := cli.Call(name, kwargs)
		if len(dst) > 0 {
			dst[0] = v.Objects.FromAny(result, ast.Map)
		}
		return 1, nil
	}
}

// buildEngineArbiterLegacyFuncs builds the Legacy AST v2 oracle dispatch map matching
// the Tier-1 Engine Arbiter VM registry.
func buildEngineArbiterLegacyFuncs(allowNetwork bool) map[string]*runtimev2.Fn {
	fns := make(map[string]*runtimev2.Fn, len(arbfuncs.Funcs))
	for name, fn := range arbfuncs.Funcs {
		fns[name] = fn
	}

	wrapFn := func(name string, orig *runtimev2.Fn, wrapper runtimev2.FnCall) {
		if orig == nil {
			return
		}
		cp := *orig
		cp.Call = wrapper
		fns[name] = &cp
	}

	wrapFn("dql", arbfuncs.Funcs["dql"], func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		if _, has := ctx.PValue(arbfuncs.PDQLCli); has {
			return arbfuncs.FnDQL(ctx, expr)
		}
		mockCli := mockDQLFromLookup(ctx.PValue)
		return runArbiterWithInjectedPrivate(ctx, expr, fns, map[runtimev2.TaskP]any{
			arbfuncs.PDQLCli: mockCli,
		}, arbfuncs.FnDQL)
	})

	wrapFn("dql_timerange_get", arbfuncs.Funcs["dql_timerange_get"], func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		if _, has := ctx.PValue(arbfuncs.PDQLCli); has {
			return arbfuncs.FnDQLTimerangeGet(ctx, expr)
		}
		mockCli := mockDQLFromLookup(ctx.PValue)
		return runArbiterWithInjectedPrivate(ctx, expr, fns, map[runtimev2.TaskP]any{
			arbfuncs.PDQLCli: mockCli,
		}, arbfuncs.FnDQLTimerangeGet)
	})

	wrapFn("trigger", arbfuncs.Funcs["trigger"], func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		if _, has := ctx.PValue(arbfuncs.PTrigger); has {
			return arbfuncs.FnTrigger(ctx, expr)
		}
		tr := trigger.NewTr()
		err := runArbiterWithInjectedPrivate(ctx, expr, fns, map[runtimev2.TaskP]any{
			arbfuncs.PTrigger: tr,
		}, arbfuncs.FnTrigger)
		if err != nil {
			return err
		}
		if rawRec, ok := ctx.PValue(inspect.PrivateV2TriggersKey); ok {
			if rec, okR := rawRec.(*inspect.TriggerRecorder); okR && rec != nil {
				for _, td := range tr.Result() {
					entry := map[string]any{
						"result":         sanitizeDebugValue(td.Result),
						"status":         td.Status,
						"dimension_tags": td.DimensionTags,
						"related_data":   sanitizeDebugMap(td.RelatedData),
					}
					if td.CheckWorkspaceUUID != "" {
						entry["check_workspace_uuid"] = td.CheckWorkspaceUUID
					}
					rec.Add(entry)
				}
			}
		}
		return nil
	})

	wrapFn("printf", arbfuncs.Funcs["printf"], func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		if _, has := ctx.PValue(arbfuncs.PStdout); has {
			return arbfuncs.FnPrintf(ctx, expr)
		}
		buf := newBoundedBuffer(maxCapturedStdoutBytes)
		err := runArbiterWithInjectedPrivate(ctx, expr, fns, map[runtimev2.TaskP]any{
			arbfuncs.PStdout: buf,
		}, arbfuncs.FnPrintf)
		if err != nil {
			return err
		}
		if s := buf.String(); s != "" {
			if rawRec, ok := ctx.PValue(inspect.PrivateV2StdoutKey); ok {
				if sr, okSR := rawRec.(*inspect.StdoutRecorder); okSR && sr != nil {
					sr.WriteLine(strings.TrimRight(s, "\n"))
				}
			}
		}
		return nil
	})

	wrapFn("push_log", arbfuncs.Funcs["push_log"], func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		if _, has := ctx.PValue(arbfuncs.PLogWriter); has {
			return arbfuncs.FnPushLog(ctx, expr)
		}
		logRec := newRecordingLogWriter(nil)
		err := runArbiterWithInjectedPrivate(ctx, expr, fns, map[runtimev2.TaskP]any{
			arbfuncs.PLogWriter: logRec,
		}, arbfuncs.FnPushLog)
		if err != nil {
			return err
		}
		for _, e := range logRec.Entries() {
			recordEnginePushLog(ctx.PValue, e.Index, e.Data)
		}
		return nil
	})

	wrapFn("setopt", arbfuncs.Funcs["setopt"], func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		if _, has := ctx.PValue(arbfuncs.POptions); has {
			return arbfuncs.FnSetopt(ctx, expr)
		}
		o := opt.NewOption()
		err := runArbiterWithInjectedPrivate(ctx, expr, fns, map[runtimev2.TaskP]any{
			arbfuncs.POptions: o,
		}, arbfuncs.FnSetopt)
		if err != nil {
			return err
		}
		if rawOut, ok := ctx.PValue(inspect.PrivateV2OutputKey); ok {
			if outMap, okM := rawOut.(map[string]any); okM {
				outMap["options"] = map[string]any{
					"trigger_keepalive": o.GetTriggerKeepalive(),
				}
			}
		}
		return nil
	})

	wrapFn("http_request", arbfuncs.Funcs["http_request"], func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		if _, has := ctx.PValue(arbfuncs.PHTTPClient); has {
			return arbfuncs.FnHTTPRequest(ctx, expr)
		}
		var cli request.HTTPCli = blockedHTTPClient{}
		if allowNetwork {
			cli = request.NewHTTPClient(10 * time.Second)
		}
		return runArbiterWithInjectedPrivate(ctx, expr, fns, map[runtimev2.TaskP]any{
			arbfuncs.PHTTPClient: cli,
		}, arbfuncs.FnHTTPRequest)
	})

	wrapFn("call_func", arbfuncs.Funcs["call_func"], func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		if _, has := ctx.PValue(arbfuncs.PCallFunc); has {
			return arbfuncs.FnCallFunc(ctx, expr)
		}
		return runArbiterWithInjectedPrivate(ctx, expr, fns, map[runtimev2.TaskP]any{
			arbfuncs.PCallFunc: blockedDFCall{},
		}, arbfuncs.FnCallFunc)
	})

	return fns
}

func runArbiterWithInjectedPrivate(
	ctx *runtimev2.Task,
	expr *ast.CallExpr,
	allFns map[string]*runtimev2.Fn,
	injected map[runtimev2.TaskP]any,
	target runtimev2.FnCall,
) *errchain.PlError {
	priv := make(map[runtimev2.TaskP]any, len(injected)+4)
	for _, k := range []runtimev2.TaskP{
		inspect.PrivateV2InputKey,
		inspect.PrivateV2OutputKey,
		inspect.PrivateV2TriggersKey,
		inspect.PrivateV2StdoutKey,
		arbfuncs.PDQLCli,
		arbfuncs.PTrigger,
		arbfuncs.PLogWriter,
		arbfuncs.PStdout,
		arbfuncs.POptions,
		arbfuncs.PHTTPClient,
		arbfuncs.PCallFunc,
		arbfuncs.PGeoIPDB,
	} {
		if v, ok := ctx.PValue(k); ok {
			priv[k] = v
		}
	}
	for k, v := range injected {
		priv[k] = v
	}

	fnTable := allFns
	var sig runtimev2.Signal
	if v, okVM := ctx.Host().(*vm.VM); okVM && v != nil {
		sig = v.SignalV2()
		if v.Program() != nil && len(v.Program().Functions) > 1 {
			merged := make(map[string]*runtimev2.Fn, len(allFns)+len(v.Program().Functions))
			for k, fn := range allFns {
				merged[k] = fn
			}
			for i := 1; i < len(v.Program().Functions); i++ {
				fnName := v.Program().Functions[i].Name
				if fnName != "" {
					if uf, exists := ctx.GetFn(fnName); exists {
						merged[fnName] = &runtimev2.Fn{Call: uf}
					}
				}
			}
			fnTable = merged
		}
	}

	subTask := runtimev2.GetTask("arbiter", fnTable)
	defer runtimev2.PutTask(subTask)

	subTask.ResetForBridge("arbiter", fnTable, sig, priv)
	if host := ctx.Host(); host != nil {
		subTask.SetHost(host)
	}

	origLocals := map[string]*plruntime.Varb{}
	ctx.RangeCurrentStack(func(k string, varb *plruntime.Varb) bool {
		if varb != nil {
			origLocals[k] = &plruntime.Varb{Value: varb.Value, DType: varb.DType}
			subTask.SetVarb(k, runtimev2.V{V: varb.Value, T: varb.DType})
		}
		return true
	})
	for ident := range collectCallExprIdents(expr) {
		if _, already := origLocals[ident]; already {
			continue
		}
		if varb, err := ctx.GetKey(ident); err == nil && varb != nil {
			origLocals[ident] = &plruntime.Varb{Value: varb.Value, DType: varb.DType}
			subTask.SetVarb(ident, runtimev2.V{V: varb.Value, T: varb.DType})
		}
	}

	plErr := target(subTask, expr)

	subTask.RangeCurrentStack(func(k string, varb *plruntime.Varb) bool {
		if varb == nil {
			return true
		}
		if orig, existed := origLocals[k]; existed && sameVarbValue(orig.DType, orig.Value, varb.DType, varb.Value) {
			return true
		}
		ctx.SetVarb(k, runtimev2.V{V: varb.Value, T: varb.DType})
		return true
	})
	if subTask.ProcExit() {
		ctx.SetExit()
	}
	if plErr != nil {
		return plErr
	}

	if len(subTask.Regs.Val) > 0 {
		ctx.Regs.ReturnAppend(subTask.Regs.Val...)
	}
	return nil
}

// mockDQLFromLookup synthesizes a safe zero-network MockDQLClient from
// platypus/pkg/inspect's JSON input payload. When dql_time_range is omitted,
// it uses a deterministic hour-aligned 15-minute window so VM vs Legacy
// oracle comparisons remain identical without millisecond drift.
func mockDQLFromLookup(lookup func(runtimev2.TaskP) (any, bool)) *MockDQLClient {
	mocks := map[string]map[string]any{}
	var timeRange []int64

	if raw, ok := lookup(inspect.PrivateV2InputKey); ok {
		if inMap, okM := raw.(map[string]any); okM {
			if rawMocks, okMocks := inMap["dql_mocks"].(map[string]any); okMocks {
				for k, v := range rawMocks {
					if m, okEntry := v.(map[string]any); okEntry {
						mocks[k] = m
					}
				}
			}
			if _, hasWild := mocks["*"]; !hasWild {
				if series, hasSeries := inMap["series"]; hasSeries {
					entry := map[string]any{
						"status_code": int64(200),
						"series":      series,
					}
					if sc, hasSC := inMap["status_code"]; hasSC {
						entry["status_code"] = sc
					}
					mocks["*"] = entry
				}
			}
			if rawTR, okTR := inMap["dql_time_range"].([]any); okTR && len(rawTR) == 2 {
				s, ok1 := anyToInt64(rawTR[0])
				e, ok2 := anyToInt64(rawTR[1])
				if ok1 && ok2 {
					timeRange = []int64{s, e}
				}
			}
		}
	}
	if len(timeRange) != 2 {
		end := time.Now().UTC().Truncate(time.Hour).UnixMilli()
		timeRange = []int64{end - int64(15*time.Minute/time.Millisecond), end}
	}
	return NewMockDQLClient(mocks, timeRange)
}

func anyToInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case float64:
		return int64(x), true
	default:
		return 0, false
	}
}

// sameVarbValue checks O(1) cycle-safe value identity between two Platypus runtime values.
func sameVarbValue(dtA ast.DType, a any, dtB ast.DType, b any) bool {
	if dtA != dtB {
		return false
	}
	switch dtA {
	case ast.Nil, ast.Void:
		return true
	case ast.Int, ast.Bool, ast.String:
		return a == b
	case ast.Float:
		fa, ok1 := a.(float64)
		fb, ok2 := b.(float64)
		return ok1 && ok2 && math.Float64bits(fa) == math.Float64bits(fb)
	case ast.Map:
		ma, ok1 := a.(map[string]any)
		mb, ok2 := b.(map[string]any)
		if !ok1 || !ok2 {
			return false
		}
		return reflect.ValueOf(ma).Pointer() == reflect.ValueOf(mb).Pointer() && len(ma) == len(mb)
	case ast.List:
		la, ok1 := a.([]any)
		lb, ok2 := b.([]any)
		if !ok1 || !ok2 {
			return false
		}
		if len(la) != len(lb) {
			return false
		}
		if len(la) == 0 {
			return true
		}
		return reflect.ValueOf(la).Pointer() == reflect.ValueOf(lb).Pointer()
	default:
		return false
	}
}

func collectCallExprIdents(expr *ast.CallExpr) map[string]struct{} {
	if expr == nil {
		return nil
	}
	idents := make(map[string]struct{}, 4)
	var walk func(n *ast.Node)
	walk = func(n *ast.Node) {
		if n == nil {
			return
		}
		switch n.NodeType {
		case ast.TypeIdentifier:
			if id := n.Identifier(); id != nil && id.Name != "" {
				idents[id.Name] = struct{}{}
			}
		case ast.TypeIndexExpr:
			ie := n.IndexExpr()
			if ie.Obj != nil && ie.Obj.Name != "" {
				idents[ie.Obj.Name] = struct{}{}
			}
			for _, idx := range ie.Index {
				walk(idx)
			}
		case ast.TypeAttrExpr:
			ae := n.AttrExpr()
			walk(ae.Obj)
			walk(ae.Attr)
		case ast.TypeAssignmentExpr:
			ae := n.AssignmentExpr()
			for _, r := range ae.RHS {
				walk(r)
			}
		case ast.TypeUnaryExpr:
			walk(n.UnaryExpr().RHS)
		case ast.TypeArithmeticExpr:
			ae := n.ArithmeticExpr()
			walk(ae.LHS)
			walk(ae.RHS)
		case ast.TypeConditionalExpr:
			ce := n.ConditionalExpr()
			walk(ce.LHS)
			walk(ce.RHS)
		case ast.TypeInExpr:
			ie := n.InExpr()
			walk(ie.LHS)
			walk(ie.RHS)
		case ast.TypeNullCoalesceExpr:
			nc := n.NullCoalesceExpr()
			walk(nc.LHS)
			walk(nc.RHS)
		case ast.TypeParenExpr:
			walk(n.ParenExpr().Param)
		case ast.TypeListLiteral:
			for _, elem := range n.ListLiteral().List {
				walk(elem)
			}
		case ast.TypeMapLiteral:
			for _, kv := range n.MapLiteral().KeyValeList {
				walk(kv[0])
				walk(kv[1])
			}
		case ast.TypeSubscriptExpr:
			se := n.SubscriptExpr()
			walk(se.Obj)
			walk(se.Index)
		case ast.TypeSliceExpr:
			sl := n.SliceExpr()
			walk(sl.Obj)
			walk(sl.Start)
			walk(sl.End)
			walk(sl.Step)
		case ast.TypeCallExpr:
			ce := n.CallExpr()
			for _, p := range ce.Param {
				walk(p)
			}
			for _, p := range ce.ParamNormalized {
				walk(p)
			}
		case ast.TypeQualifiedCallExpr:
			for _, p := range n.QualifiedCallExpr().Param {
				walk(p)
			}
		}
	}
	for _, p := range expr.Param {
		walk(p)
	}
	for _, p := range expr.ParamNormalized {
		walk(p)
	}
	return idents
}
