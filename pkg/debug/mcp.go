// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	arbfuncs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	ptfuncs "github.com/GuanceCloud/pipeline-go/ptinput/funcs"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/pipeline-go/ptinput/plcache"
	"github.com/GuanceCloud/pipeline-go/ptinput/plmap"
	"github.com/GuanceCloud/pipeline-go/ptinput/ptwindow"
	"github.com/GuanceCloud/pipeline-go/ptinput/refertable"
	"github.com/GuanceCloud/platypus/pkg/ast"
	plruntime "github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	plinput "github.com/GuanceCloud/platypus/pkg/inimpl/guancecloud/input"
	"github.com/GuanceCloud/platypus/pkg/mcp"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

// FullMCPOptions configures NewFullMCPServer and FullMCPServerOptions.
type FullMCPOptions struct {
	DefaultFuel          int64
	MaxStringBytes       int
	DefaultMaxSteps      int
	MaxLineBytes         int
	ServerName           string
	ServerVersion        string
	AllowOutboundNetwork bool
}

// NewFullMCPServer constructs a platypus/pkg/mcp.Server injected with pipeline-go's
// full 120 real builtins (76 Pipeline v1 + 44 Arbiter v2), matching Legacy v1/v2
// oracle maps, and complete builtin documentation.
func NewFullMCPServer(opts FullMCPOptions) *mcp.Server {
	return mcp.NewServer(FullMCPServerOptions(opts))
}

// FullMCPServerOptions builds mcp.ServerOptions wired to pipeline-go's 76 Pipeline
// + 44 Arbiter registries, Legacy oracle maps, and 120 builtin docs.
func FullMCPServerOptions(opts FullMCPOptions) mcp.ServerOptions {
	name := strings.TrimSpace(opts.ServerName)
	if name == "" {
		name = "pipeline-go-mcp"
	}
	version := strings.TrimSpace(opts.ServerVersion)
	if version == "" {
		version = "1.0.0"
	}

	pipeReg, pipeLegacyCall, pipeLegacyCheck := getMCPPipelineBundle(opts.AllowOutboundNetwork)
	arbReg, arbLegacyFuncs := getMCPArbiterBundle(opts.AllowOutboundNetwork)

	return mcp.ServerOptions{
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
		MaxLineBytes:    opts.MaxLineBytes,
		ServerName:      name,
		ServerVersion:   version,
	}
}

// --- Cached MCP Pipeline v1 bundle (76 real ptinput/funcs builtins adapted for mcp's *input.Point) ---

type mcpPipelineBundle struct {
	reg         *vm.FunctionRegistry
	legacyCall  map[string]plruntime.FuncCall
	legacyCheck map[string]plruntime.FuncCheck
}

var (
	mcpPipelineSandboxOnce sync.Once
	mcpPipelineSandbox     mcpPipelineBundle

	mcpPipelineNetOnce sync.Once
	mcpPipelineNet     mcpPipelineBundle
)

func getMCPPipelineBundle(allowNetwork bool) (*vm.FunctionRegistry, map[string]plruntime.FuncCall, map[string]plruntime.FuncCheck) {
	if allowNetwork {
		mcpPipelineNetOnce.Do(func() {
			mcpPipelineNet = buildMCPPipelineBundle(true)
		})
		return mcpPipelineNet.reg, mcpPipelineNet.legacyCall, mcpPipelineNet.legacyCheck
	}
	mcpPipelineSandboxOnce.Do(func() {
		mcpPipelineSandbox = buildMCPPipelineBundle(false)
	})
	return mcpPipelineSandbox.reg, mcpPipelineSandbox.legacyCall, mcpPipelineSandbox.legacyCheck
}

func buildMCPPipelineBundle(allowNetwork bool) mcpPipelineBundle {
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
		adaptedCalls[name] = adaptPipelineCallForMCP(rawCall, adaptedCalls)
	}

	builder := vm.NewRegistryBuilder()
	for _, name := range names {
		effects := vm.EffectReadPoint | vm.EffectWritePoint
		if realSpec, ok := realReg.Lookup(name); ok && realSpec != nil {
			effects = realSpec.Effects
		}
		spec := vm.NewLegacyV1FunctionSpec(name, checkMap[name], adaptedCalls[name], effects)
		builder.MustRegister(&spec)
	}

	return mcpPipelineBundle{
		reg:         builder.Build(),
		legacyCall:  adaptedCalls,
		legacyCheck: checkMap,
	}
}

// adaptPipelineCallForMCP bridges platypus/pkg/mcp's *input.Point into pipeline-go's
// ptinput.PlInputPt so all 76 real Pipeline builtins (grok, user_agent, kv_split,
// add_key, set_tag, rename, pt_kvs_*, etc.) mutate the MCP point identically under
// both the Register VM and the Legacy AST oracle.
func adaptPipelineCallForMCP(fn plruntime.FuncCall, adaptedAll map[string]plruntime.FuncCall) plruntime.FuncCall {
	return func(ctx *plruntime.Task, expr *ast.CallExpr) *errchain.PlError {
		if ctx == nil {
			return fn(ctx, expr)
		}
		// Already wrapped or real ptinput.PlInputPt: invoke directly without overhead.
		if _, ok := ctx.InData().(ptinput.PlInputPt); ok {
			return fn(ctx, expr)
		}
		inPt, ok := ctx.InData().(*plinput.Point)
		if !ok || inPt == nil {
			return fn(ctx, expr)
		}

		adapter := &mcpPointAdapter{pt: inPt}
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

		subTask.ResetForBridge(ctx.Name(), adapter, callTable, ctx.Signal(), nil)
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
			// Only seed enclosing-scope locals, not unmodified point fields.
			if ptV, ptDT, ptErr := inPt.Get(ident); ptErr == nil && sameVarbValue(ptDT, ptV, v.DType, v.Value) {
				continue
			}
			origLocals[ident] = &plruntime.Varb{Value: v.Value, DType: v.DType}
			_ = subTask.SetVarb(ident, v.Value, v.DType)
		}

		plErr := fn(subTask, expr)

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

// mcpPointAdapter adapts *platypus/pkg/inimpl/guancecloud/input.Point to ptinput.PlInputPt.
type mcpPointAdapter struct {
	pt                   *plinput.Point
	aggBuckets           *plmap.AggBuckets
	ipdb                 ipdb.IPdb
	refTable             refertable.PlReferTables
	cache                *plcache.Cache
	ptWindowPool         *ptwindow.WindowPool
	subPlpt              []ptinput.PlInputPt
	disableStatusMapping bool
}

var _ ptinput.PlInputPt = (*mcpPointAdapter)(nil)

func (a *mcpPointAdapter) GetPtName() string        { return a.pt.GetMeasurement() }
func (a *mcpPointAdapter) SetPtName(m string)       { a.pt.SetMeasurement(m) }
func (a *mcpPointAdapter) PtTime() time.Time        { return a.pt.Time }
func (a *mcpPointAdapter) KeyTime2Time()            { a.pt.KeyTime2Time() }
func (a *mcpPointAdapter) MarkDrop(drop bool)       { a.pt.Drop = drop }
func (a *mcpPointAdapter) Dropped() bool            { return a.pt.Drop }
func (a *mcpPointAdapter) Category() point.Category { return point.Logging }

func (a *mcpPointAdapter) Get(key string) (any, ast.DType, error) {
	v, dt, err := a.pt.Get(key)
	if err != nil {
		return nil, ast.Nil, ptinput.ErrKeyNotExist
	}
	if dt == ast.Map || dt == ast.List {
		if s, convErr := ptinput.Conv2String(v, dt); convErr == nil {
			return s, ast.String, nil
		}
	}
	return v, dt, nil
}

func (a *mcpPointAdapter) GetRaw(key string) (any, ast.DType, error) {
	v, dt, err := a.pt.Get(key)
	if err != nil {
		return nil, ast.Nil, ptinput.ErrKeyNotExist
	}
	return v, dt, nil
}

func (a *mcpPointAdapter) Set(key string, value any, dtype ast.DType) bool {
	return a.pt.Set(key, value, dtype) == nil
}

func (a *mcpPointAdapter) SetTag(key string, value any, dtype ast.DType) bool {
	return a.pt.SetTag(key, value, dtype) == nil
}

func (a *mcpPointAdapter) Delete(key string) {
	a.pt.Delete(key)
}

func (a *mcpPointAdapter) RenameKey(from, to string) error {
	if from == to {
		return nil
	}
	meta, ok := a.pt.Meta[from]
	if !ok {
		return fmt.Errorf("key(from) %s not found", from)
	}
	if meta.PtFlag == plinput.PtTag {
		val := a.pt.Tags[from]
		delete(a.pt.Tags, from)
		delete(a.pt.Fields, to)
		a.pt.Tags[to] = val
		a.pt.Meta[to] = plinput.GetMeta(ast.String, plinput.PtTag)
		delete(a.pt.Meta, from)
		return nil
	}
	val := a.pt.Fields[from]
	dt := meta.DType
	delete(a.pt.Fields, from)
	delete(a.pt.Tags, to)
	a.pt.Fields[to] = val
	a.pt.Meta[to] = plinput.GetMeta(dt, plinput.PtField)
	delete(a.pt.Meta, from)
	return nil
}

func (a *mcpPointAdapter) Tags() map[string]string {
	if a.pt.Tags == nil {
		return map[string]string{}
	}
	return a.pt.Tags
}

func (a *mcpPointAdapter) Fields() map[string]any {
	if a.pt.Fields == nil {
		return map[string]any{}
	}
	return a.pt.Fields
}

func (a *mcpPointAdapter) Point() *point.Point {
	kvs := make(point.KVs, 0, len(a.pt.Tags)+len(a.pt.Fields))
	if len(a.pt.Tags) > 0 {
		kvs = append(kvs, point.NewTags(a.pt.Tags)...)
	}
	for k, v := range a.pt.Fields {
		if _, isTag := a.pt.Tags[k]; isTag {
			continue
		}
		kvs = append(kvs, point.NewKV(k, v))
	}
	return point.NewPoint(a.pt.Measurement, kvs, point.WithTime(a.pt.Time))
}

func (a *mcpPointAdapter) GetAggBuckets() *plmap.AggBuckets            { return a.aggBuckets }
func (a *mcpPointAdapter) SetAggBuckets(b *plmap.AggBuckets)           { a.aggBuckets = b }
func (a *mcpPointAdapter) SetPtWinPool(w *ptwindow.WindowPool)         { a.ptWindowPool = w }
func (a *mcpPointAdapter) PtWinRegister(_, _ int, _, _ []string)       {}
func (a *mcpPointAdapter) PtWinHit()                                   {}
func (a *mcpPointAdapter) CallbackPtWinMove() []*point.Point           { return nil }
func (a *mcpPointAdapter) AppendSubPoint(sub ptinput.PlInputPt)        { a.subPlpt = append(a.subPlpt, sub) }
func (a *mcpPointAdapter) GetSubPoint() []ptinput.PlInputPt            { return a.subPlpt }
func (a *mcpPointAdapter) GetIPDB() ipdb.IPdb                          { return a.ipdb }
func (a *mcpPointAdapter) SetIPDB(db ipdb.IPdb)                        { a.ipdb = db }
func (a *mcpPointAdapter) GetPlReferTables() refertable.PlReferTables  { return a.refTable }
func (a *mcpPointAdapter) SetPlReferTables(r refertable.PlReferTables) { a.refTable = r }
func (a *mcpPointAdapter) GetCache() *plcache.Cache                    { return a.cache }
func (a *mcpPointAdapter) SetCache(c *plcache.Cache)                   { a.cache = c }
func (a *mcpPointAdapter) GetStatusMapping() bool                      { return !a.disableStatusMapping }
func (a *mcpPointAdapter) SetStatusMapping(val bool)                   { a.disableStatusMapping = !val }

// --- Cached MCP Arbiter v2 bundle (44 real pkg/arbiter/builtin-funcs builtins) ---

type mcpArbiterBundle struct {
	reg         *vm.FunctionRegistry
	legacyFuncs map[string]*runtimev2.Fn
}

var (
	mcpArbiterSandboxOnce sync.Once
	mcpArbiterSandbox     mcpArbiterBundle

	mcpArbiterNetOnce sync.Once
	mcpArbiterNet     mcpArbiterBundle
)

func getMCPArbiterBundle(allowNetwork bool) (*vm.FunctionRegistry, map[string]*runtimev2.Fn) {
	if allowNetwork {
		mcpArbiterNetOnce.Do(func() {
			mcpArbiterNet = buildMCPArbiterBundle(true)
		})
		return mcpArbiterNet.reg, mcpArbiterNet.legacyFuncs
	}
	mcpArbiterSandboxOnce.Do(func() {
		mcpArbiterSandbox = buildMCPArbiterBundle(false)
	})
	return mcpArbiterSandbox.reg, mcpArbiterSandbox.legacyFuncs
}

// buildMCPArbiterBundle keeps all 36 pure/data Arbiter builtins on their real
// Tier 1 zero-boxing fastInvoke path while adapting the 8 context-bound builtins
// (dql, dql_timerange_get, trigger, printf, push_log, setopt, http_request,
// call_func) cleanly to platypus/pkg/mcp's PrivateV2 recorders and mock inputs.
func buildMCPArbiterBundle(allowNetwork bool) mcpArbiterBundle {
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
		mockCli := mockDQLFromMCPContext(ctx)
		return runArbiterWithInjectedPrivate(ctx, expr, fns, map[runtimev2.TaskP]any{
			arbfuncs.PDQLCli: mockCli,
		}, arbfuncs.FnDQL)
	})

	wrapFn("dql_timerange_get", arbfuncs.Funcs["dql_timerange_get"], func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		if _, has := ctx.PValue(arbfuncs.PDQLCli); has {
			return arbfuncs.FnDQLTimerangeGet(ctx, expr)
		}
		mockCli := mockDQLFromMCPContext(ctx)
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
		if rawRec, ok := ctx.PValue(mcp.PrivateV2TriggersKey); ok {
			if rec, okR := rawRec.(*mcp.TriggerRecorder); okR && rec != nil {
				for _, td := range tr.Result() {
					entry := map[string]any{
						"result":         mcp.SanitizeJSONValue(td.Result),
						"status":         td.Status,
						"dimension_tags": td.DimensionTags,
						"related_data":   mcp.SanitizeJSONMap(td.RelatedData),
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
			if rawRec, ok := ctx.PValue(mcp.PrivateV2StdoutKey); ok {
				if sr, okSR := rawRec.(*mcp.StdoutRecorder); okSR && sr != nil {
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
		if entries := logRec.Entries(); len(entries) > 0 {
			if rawOut, ok := ctx.PValue(mcp.PrivateV2OutputKey); ok {
				if outMap, okM := rawOut.(map[string]any); okM {
					existing, _ := outMap["push_logs"].([]any)
					for _, e := range entries {
						existing = append(existing, map[string]any{
							"index": e.Index,
							"data":  e.Data,
						})
					}
					outMap["push_logs"] = existing
				}
			}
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
		if rawOut, ok := ctx.PValue(mcp.PrivateV2OutputKey); ok {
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
		if allowNetwork {
			return arbfuncs.FnHTTPRequest(ctx, expr)
		}
		return runArbiterWithInjectedPrivate(ctx, expr, fns, map[runtimev2.TaskP]any{
			arbfuncs.PHTTPClient: blockedHTTPClient{},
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

	reg := arbfuncs.BuildArbiterVMRegistry(fns)
	return mcpArbiterBundle{
		reg:         reg,
		legacyFuncs: fns,
	}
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
		mcp.PrivateV2InputKey,
		mcp.PrivateV2OutputKey,
		mcp.PrivateV2TriggersKey,
		mcp.PrivateV2StdoutKey,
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

// mockDQLFromMCPContext synthesizes a safe zero-network MockDQLClient from
// platypus/pkg/mcp's JSON input payload. Supports:
//   - {"dql_mocks": {"<query-or-*>": {"status_code": 200, "series": [...]}}}
//   - {"series": [...]} shorthand (mapped to "*")
//   - {"dql_time_range": [start_ms, end_ms]}
func mockDQLFromMCPContext(ctx *runtimev2.Task) *MockDQLClient {
	mocks := map[string]map[string]any{}
	var timeRange []int64

	if raw, ok := ctx.PValue(mcp.PrivateV2InputKey); ok {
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
			// Skip named-arg LHS when inside direct call parameters? Walking RHS is
			// sufficient for named args, while walking both covers any nested exprs.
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
