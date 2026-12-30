// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/GuanceCloud/grok"
	"github.com/GuanceCloud/pipeline-go/internal/saferegexp"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/vm"
	conv "github.com/spf13/cast"
	"github.com/tidwall/gjson"
)

var (
	defaultVMRegOnce       sync.Once
	defaultVMReg           *vm.FunctionRegistry
	defaultLegacyV1MapOnce sync.Once
	defaultLegacyV1Map     map[string]runtime.FuncCall
)

// DefaultPipelineVMRegistry returns the cached immutable FunctionRegistry
// containing all 73 standard Pipeline v1 builtins (Tier 1 native zero-boxing
// hot-path builtins + Tier 2 legacy v1 bridged builtins).
func DefaultPipelineVMRegistry() *vm.FunctionRegistry {
	defaultVMRegOnce.Do(func() {
		defaultVMReg = buildStandardPipelineVMRegistry()
	})
	return defaultVMReg
}

// DefaultPipelineLegacyV1Dispatch returns a cached runtime.FuncCall dispatch
// map matching DefaultPipelineVMRegistry so nested Tier 1 calls inside Tier 2
// legacy bridge calls execute with exact Check/ConstData parity.
func DefaultPipelineLegacyV1Dispatch() map[string]runtime.FuncCall {
	defaultLegacyV1MapOnce.Do(func() {
		defaultLegacyV1Map = BuildPipelineLegacyV1Dispatch(DefaultPipelineVMRegistry(), FuncsMap)
	})
	return defaultLegacyV1Map
}

// BuildPipelineVMRegistry builds an immutable *vm.FunctionRegistry from the
// provided fnCall and fnCheck maps. Standard unmodified builtins are upgraded
// to Tier 1 zero-boxing VM specs; remaining and custom caller-injected builtins
// are wrapped via Tier 2 vm.NewLegacyV1FunctionSpec.
func BuildPipelineVMRegistry(
	fnCall map[string]runtime.FuncCall,
	fnCheck map[string]runtime.FuncCheck,
) *vm.FunctionRegistry {
	if len(fnCall) == 0 {
		return vm.NewRegistryBuilder().Build()
	}
	if isExactDefaultMaps(fnCall, fnCheck) {
		return DefaultPipelineVMRegistry()
	}

	b := vm.NewRegistryBuilder()
	tier1 := tier1PipelineSpecs()
	names := make([]string, 0, len(fnCall))
	for name := range fnCall {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		callFn := fnCall[name]
		var checkFn runtime.FuncCheck
		if fnCheck != nil {
			checkFn = fnCheck[name]
		}
		if spec, ok := tier1[name]; ok && sameFuncPair(name, callFn, checkFn) {
			b.MustRegister(&spec)
			continue
		}
		legacySpec := vm.NewLegacyV1FunctionSpec(name, checkFn, callFn, pipelineEffectFlags(name))
		b.MustRegister(&legacySpec)
	}
	return b.Build()
}

// BuildPipelineLegacyV1Dispatch builds a runtime.FuncCall table for
// vm.ExecOptions.LegacyV1Funcs so that if a Tier 2 bridged builtin evaluates a
// nested Tier 1 builtin argument, the nested call uses matching Check/ConstData.
func BuildPipelineLegacyV1Dispatch(
	reg *vm.FunctionRegistry,
	fnCall map[string]runtime.FuncCall,
) map[string]runtime.FuncCall {
	if len(fnCall) == 0 {
		return nil
	}
	dispatch := make(map[string]runtime.FuncCall, len(fnCall))
	for name, callFn := range fnCall {
		if reg != nil {
			if spec, ok := reg.Lookup(name); ok {
				if spec.Invoke != nil {
					dispatch[name] = makePipelineTier1ToV1Adapter(spec)
					continue
				}
				if spec.RawInvoke != nil && !spec.IsLegacy() && name != "get_key" && name != "grok" && name != "use" && name != "exit" {
					dispatch[name] = makePipelineTier1RawVoidToV1Adapter(spec)
					continue
				}
			}
		}
		dispatch[name] = callFn
	}
	return dispatch
}

func makePipelineTier1RawVoidToV1Adapter(spec *vm.FunctionSpec) runtime.FuncCall {
	return func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
		v, ok := ctx.Host().(*vm.VM)
		if !ok || v == nil {
			return runtime.NewRunError(ctx, "missing vm host for bridged call", expr.NamePos)
		}
		site := vm.CallSite{
			Name:      expr.Name,
			Pos:       expr.NamePos,
			RetBase:   vm.NoReg,
			RetCount:  0,
			ArgCount:  uint8(len(expr.Param)),
			RawExpr:   expr,
			ConstData: expr.PrivateData,
		}
		if _, err := spec.RawInvoke(v, &site); err != nil {
			var plErr *errchain.PlError
			if errors.As(err, &plErr) {
				return plErr
			}
			plErr = runtime.NewRunError(ctx, err.Error(), expr.NamePos)
			plErr.Cause = err
			return plErr
		}
		return nil
	}
}

func makePipelineTier1ToV1Adapter(spec *vm.FunctionSpec) runtime.FuncCall {
	return func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
		v, ok := ctx.Host().(*vm.VM)
		if !ok || v == nil {
			return runtime.NewRunError(ctx, "missing vm host for bridged call", expr.NamePos)
		}
		argc := len(expr.Param)
		var argsStack [6]vm.Value
		var args []vm.Value
		if argc <= len(argsStack) {
			args = argsStack[:argc]
		} else {
			args = make([]vm.Value, argc)
		}
		var argNames []string
		for i, param := range expr.Param {
			if param != nil && param.NodeType == ast.TypeAssignmentExpr {
				ae := param.AssignmentExpr()
				if len(ae.LHS) == 1 && ae.LHS[0].NodeType == ast.TypeIdentifier {
					if argNames == nil {
						argNames = make([]string, argc)
					}
					argNames[i] = ae.LHS[0].Identifier().Name
				}
			}
			val, dt, err := runtime.RunStmt(ctx, param)
			if err != nil {
				return err
			}
			args[i] = v.Objects.FromAny(val, dt)
		}
		var dst [4]vm.Value
		site := vm.CallSite{
			Name:      expr.Name,
			Pos:       expr.NamePos,
			ArgCount:  uint8(argc),
			ArgNames:  argNames,
			RawExpr:   expr,
			ConstData: expr.PrivateData,
		}
		nRet, err := spec.Invoke(v, &site, args, dst[:])
		if err != nil {
			var plErr *errchain.PlError
			if errors.As(err, &plErr) {
				return plErr
			}
			plErr = runtime.NewRunError(ctx, err.Error(), expr.NamePos)
			plErr.Cause = err
			return plErr
		}
		for i := 0; i < nRet && i < len(dst); i++ {
			gv, gdt := v.Objects.ToAny(dst[i])
			ctx.Regs.ReturnAppend(gv, gdt)
		}
		return nil
	}
}

func isExactDefaultMaps(fnCall map[string]runtime.FuncCall, fnCheck map[string]runtime.FuncCheck) bool {
	if fnCall == nil || fnCheck == nil {
		return false
	}
	return reflect.ValueOf(fnCall).Pointer() == reflect.ValueOf(FuncsMap).Pointer() &&
		reflect.ValueOf(fnCheck).Pointer() == reflect.ValueOf(FuncsCheckMap).Pointer()
}

func sameFuncPair(name string, callFn runtime.FuncCall, checkFn runtime.FuncCheck) bool {
	stdCall, okCall := FuncsMap[name]
	stdCheck, okCheck := FuncsCheckMap[name]
	if !okCall || !okCheck {
		return false
	}
	return funcPtr(callFn) == funcPtr(stdCall) && funcPtr(checkFn) == funcPtr(stdCheck)
}

func funcPtr(fn any) uintptr {
	if fn == nil {
		return 0
	}
	rv := reflect.ValueOf(fn)
	if rv.Kind() != reflect.Func || rv.IsNil() {
		return 0
	}
	return rv.Pointer()
}

func buildStandardPipelineVMRegistry() *vm.FunctionRegistry {
	b := vm.NewRegistryBuilder()
	tier1 := tier1PipelineSpecs()
	names := make([]string, 0, len(FuncsMap))
	for name := range FuncsMap {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		if spec, ok := tier1[name]; ok {
			b.MustRegister(&spec)
			continue
		}
		legacySpec := vm.NewLegacyV1FunctionSpec(name, FuncsCheckMap[name], FuncsMap[name], pipelineEffectFlags(name))
		b.MustRegister(&legacySpec)
	}
	return b.Build()
}

// pipelineEffectFlags returns static EffectFlags for each of the 73 Pipeline v1 builtins.
func pipelineEffectFlags(name string) vm.EffectFlags {
	switch name {
	case "len", "strlen", "valid_json", "vaild_json", "append", "delete",
		"load_json", "hash", "slice_string", "parse_int", "format_int",
		"value_type", "conv_traceid_w3c_to_dd", "exit", "add_pattern":
		return vm.EffectPure
	case "timestamp", "sample":
		return vm.EffectNonDet
	case "cache_get", "cache_set":
		return vm.EffectCache
	case "point_window":
		return vm.EffectReadPoint | vm.EffectWindow
	case "window_hit":
		return vm.EffectWindow
	case "agg_create":
		return vm.EffectAggregate
	case "agg_metric":
		return vm.EffectReadPoint | vm.EffectAggregate
	case "create_point":
		return vm.EffectCreatePoint
	case "drop":
		return vm.EffectDropPoint
	case "http_request":
		return vm.EffectNetwork | vm.EffectNonDet
	case "get_key", "pt_kvs_get", "pt_kvs_keys", "match", "cidr":
		return vm.EffectReadPoint
	case "drop_key", "drop_origin_data", "pt_kvs_set", "pt_kvs_set_map",
		"pt_kvs_del", "set_measurement", "setopt":
		return vm.EffectWritePoint
	default:
		return vm.EffectReadPoint | vm.EffectWritePoint
	}
}

// --- Shared zero-boxing VM host helpers ---

const noFieldSlot ptinput.FieldSlot = 0xffff

func lookupSchemaSlot(schema *ptinput.FieldSchema, key string) ptinput.FieldSlot {
	if schema == nil || key == "" {
		return noFieldSlot
	}
	if slot, ok := schema.Lookup(key); ok {
		return slot
	}
	return noFieldSlot
}

// BindVMProgramSchema pre-resolves static FieldSchema slot indices into a
// compiled root Program's Tier 1 CallSite metadata once at compile time (before
// concurrent execution begins). Runtime accesses verify pv.Schema() == boundSchema
// so shared use() child programs always remain 100% safe and race-free.
func BindVMProgramSchema(prog *vm.Program, schema *ptinput.FieldSchema) {
	if prog == nil || schema == nil {
		return
	}
	for i := range prog.CallSites {
		cd := prog.CallSites[i].ConstData
		if cd == nil {
			continue
		}
		switch s := cd.(type) {
		case *compiledKeySite:
			s.boundSchema = schema
			s.slot = lookupSchemaSlot(schema, s.normKey)
		case *compiledRenameSite:
			s.boundSchema = schema
			s.fromSlot = lookupSchemaSlot(schema, s.fromNorm)
			s.toSlot = lookupSchemaSlot(schema, s.toNorm)
		case *compiledCastSite:
			s.boundSchema = schema
			s.slot = lookupSchemaSlot(schema, s.normKey)
		case *compiledTrimSite:
			s.boundSchema = schema
			s.slot = lookupSchemaSlot(schema, s.normKey)
		case *compiledReplaceSite:
			s.boundSchema = schema
			s.slot = lookupSchemaSlot(schema, s.normKey)
		case *compiledGrokSite:
			s.boundSchema = schema
			s.srcSlot = lookupSchemaSlot(schema, vmNormKey(s.rawKey))
			s.matchSlots = make([]ptinput.FieldSlot, len(s.matchNorm))
			for j, mn := range s.matchNorm {
				s.matchSlots[j] = lookupSchemaSlot(schema, mn)
			}
		case *compiledVMJSONSite:
			s.boundSchema = schema
			s.srcSlot = lookupSchemaSlot(schema, s.srcNorm)
			s.dstSlot = lookupSchemaSlot(schema, s.dstNorm)
		case *compiledGJSONSite:
			s.boundSchema = schema
			s.srcSlot = lookupSchemaSlot(schema, s.srcNorm)
			if s.hasStaticDst {
				s.dstSlot = lookupSchemaSlot(schema, s.dstNorm)
			} else {
				s.dstSlot = noFieldSlot
			}
		case *compiledDefaultTimeSite:
			s.boundSchema = schema
			s.slot = lookupSchemaSlot(schema, s.normKey)
		case *compiledDefaultTimeWithFmtSite:
			s.boundSchema = schema
			s.slot = lookupSchemaSlot(schema, s.normKey)
		case *compiledNullIfSite:
			s.boundSchema = schema
			s.slot = lookupSchemaSlot(schema, s.normKey)
		case *compiledGroupBetweenSite:
			s.boundSchema = schema
			s.srcSlot = lookupSchemaSlot(schema, vmNormKey(s.srcRawKey))
			s.dstSlot = lookupSchemaSlot(schema, s.dstNorm)
		case *compiledGroupInSite:
			s.boundSchema = schema
			s.srcSlot = lookupSchemaSlot(schema, vmNormKey(s.srcRawKey))
			s.dstSlot = lookupSchemaSlot(schema, s.dstNorm)
		case *compiledJSONAllSite:
			s.boundSchema = schema
			s.srcSlot = lookupSchemaSlot(schema, s.srcNorm)
		case *compiledKVSplitSite:
			s.boundSchema = schema
			s.srcSlot = lookupSchemaSlot(schema, s.srcNorm)
		case *compiledStrfmtSite:
			s.boundSchema = schema
			s.slot = lookupSchemaSlot(schema, s.normKey)
		case *compiledURLParseSite:
			s.boundSchema = schema
			s.srcSlot = lookupSchemaSlot(schema, s.srcNorm)
		case *compiledParseDateSite:
			s.boundSchema = schema
			s.slot = lookupSchemaSlot(schema, s.normKey)
		case *compiledDateTimeSite:
			s.boundSchema = schema
			s.slot = lookupSchemaSlot(schema, s.normKey)
		case *compiledSetMeasurementSite:
			s.boundSchema = schema
			s.slot = lookupSchemaSlot(schema, s.normKey)
		case *compiledCoverSite:
			s.boundSchema = schema
			s.slot = lookupSchemaSlot(schema, s.normKey)
		case *compiledPtKvsSite:
			if s.hasStatic {
				s.boundSchema = schema
				s.slot = lookupSchemaSlot(schema, s.staticKey)
			} else {
				s.slot = noFieldSlot
			}
		case *compiledPrefixPointSite:
			s.boundSchema = schema
			s.srcSlot = lookupSchemaSlot(schema, s.srcNorm)
			if s.hasStaticPrefix && len(s.outKeys) > 0 {
				s.outSlots = make([]ptinput.FieldSlot, len(s.outKeys))
				for j, k := range s.outKeys {
					s.outSlots[j] = lookupSchemaSlot(schema, k)
				}
			}
		}
	}
}

func vmResolveSlot(v *vm.VM, rawKey string, schema *ptinput.FieldSchema, slot ptinput.FieldSlot) (vm.Value, bool) {
	if val, ok := v.GetLocal(rawKey); ok {
		return val, true
	}
	if slot != noFieldSlot && schema != nil {
		if pv, ok := v.HostPoint().(*ptinput.PointView); ok && pv.Schema() == schema {
			return pv.GetSlotValue(slot)
		}
	}
	return v.ResolveKey(rawKey)
}

func vmResolveSlotConv2Str(v *vm.VM, rawKey string, schema *ptinput.FieldSchema, slot ptinput.FieldSlot) (string, bool) {
	val, ok := vmResolveSlot(v, rawKey, schema, slot)
	if !ok {
		return "", false
	}
	if val.Kind == vm.KindString {
		return val.Str, true
	}
	s, err := vmValueConv2Str(v, val)
	if err != nil {
		return "", false
	}
	return s, true
}

func vmSetSlotVal(v *vm.VM, key string, schema *ptinput.FieldSchema, slot ptinput.FieldSlot, val vm.Value, asTag bool) bool {
	if slot != noFieldSlot && schema != nil && val.Kind != vm.KindList && val.Kind != vm.KindMap {
		if pv, ok := v.HostPoint().(*ptinput.PointView); ok && pv.Schema() == schema {
			pv.SetSlotValue(slot, val, asTag)
			return true
		}
	}
	return vmSetPointVal(v, key, val, asTag, false)
}

func vmDeleteSlot(v *vm.VM, normKey string, schema *ptinput.FieldSchema, slot ptinput.FieldSlot) {
	if slot != noFieldSlot && schema != nil {
		if pv, ok := v.HostPoint().(*ptinput.PointView); ok && pv.Schema() == schema {
			pv.DeleteSlot(slot)
			return
		}
	}
	vmDeletePointKey(v, normKey)
}

func vmNormKey(key string) string {
	if key == "_" {
		return ptinput.Originkey
	}
	return key
}

func vmHostPoint(v *vm.VM) (ptinput.PlInputPt, ptinput.FastVMPoint) {
	if hp := v.HostPoint(); hp != nil {
		if fpt, ok := hp.(ptinput.FastVMPoint); ok {
			return fpt, fpt
		}
		if pt, ok := hp.(ptinput.PlInputPt); ok {
			return pt, nil
		}
	}
	if in := v.Input(); in != nil {
		if fpt, ok := in.(ptinput.FastVMPoint); ok {
			return fpt, fpt
		}
		if pt, ok := in.(ptinput.PlInputPt); ok {
			return pt, nil
		}
	}
	return nil, nil
}

func vmGetPointVal(v *vm.VM, normKey string) (vm.Value, bool) {
	pt, fpt := vmHostPoint(v)
	if fpt != nil {
		return fpt.GetVMValue(normKey)
	}
	if pt == nil {
		return vm.Value{}, false
	}
	raw, dt, err := pt.Get(normKey)
	if err != nil {
		return vm.Value{}, false
	}
	return v.Objects.FromAny(raw, dt), true
}

func vmSetPointVal(v *vm.VM, key string, val vm.Value, asTag bool, raw bool) bool {
	pt, fpt := vmHostPoint(v)
	if pt == nil {
		return false
	}
	if val.Kind == vm.KindList || val.Kind == vm.KindMap {
		if raw {
			goVal, dt := v.Objects.ToAny(val)
			if asTag {
				return pt.SetTag(key, goVal, dt)
			}
			return pt.Set(key, goVal, dt)
		}
		s, err := vmMarshalJSON(&v.Objects, val)
		if asTag {
			if err != nil {
				s = ""
			}
			if fpt != nil {
				return fpt.SetVMValue(key, vm.StringValue(s), true)
			}
			return pt.SetTag(key, s, ast.String)
		}
		if err != nil {
			return pt.Set(key, nil, ast.Nil)
		}
		if fpt != nil {
			return fpt.SetVMValue(key, vm.StringValue(s), false)
		}
		return pt.Set(key, s, ast.String)
	}
	if fpt != nil {
		return fpt.SetVMValue(key, val, asTag)
	}
	goVal, dt := vmScalarToAny(val)
	if asTag {
		return pt.SetTag(key, goVal, dt)
	}
	return pt.Set(key, goVal, dt)
}

func vmDeletePointKey(v *vm.VM, normKey string) {
	pt, fpt := vmHostPoint(v)
	if fpt != nil {
		fpt.DeleteKey(normKey)
		return
	}
	if pt != nil {
		pt.Delete(normKey)
	}
}

func vmScalarToAny(val vm.Value) (any, ast.DType) {
	switch val.Kind {
	case vm.KindString:
		return val.Str, ast.String
	case vm.KindInt:
		return val.Int(), ast.Int
	case vm.KindFloat:
		return val.Float(), ast.Float
	case vm.KindBool:
		return val.Bool(), ast.Bool
	case vm.KindNil, vm.KindUnbound:
		return nil, ast.Nil
	case vm.KindVoid:
		return nil, ast.Void
	default:
		return nil, ast.Nil
	}
}

func vmValueConv2Str(v *vm.VM, val vm.Value) (string, error) {
	switch val.Kind {
	case vm.KindString:
		return val.Str, nil
	case vm.KindInt:
		return strconv.FormatInt(val.Int(), 10), nil
	case vm.KindFloat:
		return strconv.FormatFloat(val.Float(), 'f', -1, 64), nil
	case vm.KindBool:
		return strconv.FormatBool(val.Bool()), nil
	case vm.KindNil, vm.KindUnbound:
		return "", nil
	case vm.KindList, vm.KindMap:
		return vmMarshalJSON(&v.Objects, val)
	default:
		return "", fmt.Errorf("unsupported data type %s", val.Kind)
	}
}

func vmResolveKeyConv2Str(v *vm.VM, key string) (string, bool) {
	val, ok := v.ResolveKey(key)
	if !ok {
		return "", false
	}
	s, err := vmValueConv2Str(v, val)
	if err != nil {
		return "", false
	}
	return s, true
}

func vmDoCast(v *vm.VM, val vm.Value, castType string) vm.Value {
	switch strings.ToLower(castType) {
	case "bool":
		switch val.Kind {
		case vm.KindBool:
			return val
		case vm.KindInt:
			return vm.BoolValue(val.Int() != 0)
		case vm.KindFloat:
			return vm.BoolValue(val.Float() != 0)
		case vm.KindString:
			return vm.BoolValue(conv.ToBool(val.Str))
		default:
			return vm.BoolValue(false)
		}
	case "int":
		switch val.Kind {
		case vm.KindInt:
			return val
		case vm.KindFloat:
			return vm.IntValue(int64(val.Float()))
		case vm.KindBool:
			return vm.IntValue(val.AsInt())
		case vm.KindString:
			if i, err := strconv.ParseInt(strings.TrimSpace(val.Str), 10, 64); err == nil {
				return vm.IntValue(i)
			}
			return vm.IntValue(conv.ToInt64(conv.ToFloat64(val.Str)))
		default:
			return vm.IntValue(0)
		}
	case "float":
		switch val.Kind {
		case vm.KindFloat:
			return val
		case vm.KindInt:
			return vm.FloatValue(float64(val.Int()))
		case vm.KindBool:
			return vm.FloatValue(val.AsFloat())
		case vm.KindString:
			return vm.FloatValue(conv.ToFloat64(val.Str))
		default:
			return vm.FloatValue(0)
		}
	case "str", "string":
		switch val.Kind {
		case vm.KindString:
			return val
		case vm.KindInt:
			return vm.StringValue(strconv.FormatInt(val.Int(), 10))
		case vm.KindFloat:
			return vm.StringValue(strconv.FormatFloat(val.Float(), 'f', -1, 64))
		case vm.KindBool:
			return vm.StringValue(strconv.FormatBool(val.Bool()))
		case vm.KindNil, vm.KindUnbound:
			return vm.StringValue("")
		default:
			goVal, _ := v.Objects.ToAny(val)
			return vm.StringValue(conv.ToString(goVal))
		}
	default:
		return vm.NilValue()
	}
}

func vmValueToFloat64(val vm.Value) float64 {
	switch val.Kind {
	case vm.KindFloat:
		return val.Float()
	case vm.KindInt:
		return float64(val.Int())
	case vm.KindBool:
		return val.AsFloat()
	case vm.KindString:
		return conv.ToFloat64(val.Str)
	default:
		return 0
	}
}

// normalizeDeprecatedArgsCopy performs the exact positional/named parameter
// normalization of normalizeFuncArgsDeprecated without mutating expr.Param.
// It returns both the normalized AST node slice and the source index in
// expr.Param for each parameter slot (-1 if omitted).
func normalizeDeprecatedArgsCopy(params []*ast.Node, keyList []string, reqParam int) ([]*ast.Node, []int, error) {
	if reqParam < 0 || reqParam > len(keyList) {
		reqParam = len(keyList)
	}
	if len(params) > len(keyList) {
		return nil, nil, fmt.Errorf("the number of parameters does not match")
	}
	kMap := make(map[string]int, len(keyList))
	for i, k := range keyList {
		kMap[k] = i
	}
	ret := make([]*ast.Node, len(keyList))
	srcIdx := make([]int, len(keyList))
	for i := range srcIdx {
		srcIdx[i] = -1
	}
	beforePosArg := true
	for idx, arg := range params {
		if arg != nil && arg.NodeType == ast.TypeAssignmentExpr {
			beforePosArg = false
			kname, err := getKeyName(arg.AssignmentExpr().LHS[0])
			if err != nil {
				return nil, nil, err
			}
			kIndex, ok := kMap[kname]
			if !ok {
				return nil, nil, fmt.Errorf("argument %s does not exist", kname)
			}
			ret[kIndex] = arg.AssignmentExpr().RHS[0]
			srcIdx[kIndex] = idx
		} else {
			if !beforePosArg {
				return nil, nil, fmt.Errorf("positional arguments cannot follow keyword arguments")
			}
			ret[idx] = arg
			srcIdx[idx] = idx
		}
	}
	for i := 0; i < reqParam; i++ {
		if ret[i] == nil {
			return nil, nil, fmt.Errorf("parameter %s is required", keyList[i])
		}
	}
	return ret, srcIdx, nil
}

// planNewFuncParams validates positional & named parameters matching WrapFnCheck
// without mutating expr.Param. Returns argIdx -> paramSlot mapping.
func planNewFuncParams(ctx *vm.CompileContext, expr *ast.CallExpr, paramDesc []*Param) ([]int, []*ast.Node, error) {
	kIndex := make(map[string]int, len(paramDesc))
	for i, p := range paramDesc {
		kIndex[p.Name] = i
	}
	if len(expr.Param) > len(paramDesc) {
		return nil, nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, "too many parameters")
	}

	dstNodes := make([]*ast.Node, len(paramDesc))
	argToSlot := make([]int, len(expr.Param))
	prvIsPos := true
	for idx, arg := range expr.Param {
		if arg == nil {
			return nil, nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, "nil parameter")
		}
		if arg.NodeType == ast.TypeAssignmentExpr {
			prvIsPos = false
			ae := arg.AssignmentExpr()
			if len(ae.LHS) == 0 || ae.LHS[0].NodeType != ast.TypeIdentifier {
				return nil, nil, errchain.NewErr(ctx.ScriptName(), arg.StartPos(), "named parameter must be an identifier")
			}
			kname := ae.LHS[0].Identifier().Name
			slot, ok := kIndex[kname]
			if !ok {
				return nil, nil, errchain.NewErr(ctx.ScriptName(), arg.StartPos(), "unknown named parameter")
			}
			dstNodes[slot] = arg
			argToSlot[idx] = slot
		} else {
			if !prvIsPos {
				return nil, nil, errchain.NewErr(ctx.ScriptName(), arg.StartPos(), "positional parameter should not follow keyword parameter")
			}
			dstNodes[idx] = arg
			argToSlot[idx] = idx
		}
	}
	for i, p := range paramDesc {
		if !p.Optional && !p.VariableP && dstNodes[i] == nil {
			return nil, nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, fmt.Sprintf("missing required parameter `%s`", p.Name))
		}
		if dstNodes[i] != nil {
			if !checkLiteralType(dstNodes[i].NodeType, p.Type) {
				return nil, nil, errchain.NewErr(ctx.ScriptName(), dstNodes[i].StartPos(), "unexpected data type")
			}
		}
	}
	return argToSlot, dstNodes, nil
}

// compileCtxPatternStorage bridges vm.CompileContext lexical grok pattern scopes
// to grok.PatternStorageIface, falling back to runtime.DenormalizedGlobalPatterns.
type compileCtxPatternStorage struct {
	ctx     *vm.CompileContext
	visited map[string]bool
}

func (s *compileCtxPatternStorage) SetPattern(name string, p *grok.GrokPattern) {
	if p != nil && s.ctx != nil {
		s.ctx.SetCompiledPattern(name, p)
	}
}

func (s *compileCtxPatternStorage) GetPattern(name string) (*grok.GrokPattern, bool) {
	if s.ctx != nil {
		if compiled, ok := s.ctx.GetCompiledPattern(name); ok && compiled != nil {
			return compiled, true
		}
		if !s.visited[name] {
			if raw, ok := s.ctx.GetPattern(name); ok {
				if s.visited == nil {
					s.visited = make(map[string]bool, 4)
				}
				s.visited[name] = true
				deP, err := grok.DenormalizePattern(raw, s)
				delete(s.visited, name)
				if err == nil {
					return deP, true
				}
			}
		}
	}
	if g, ok := runtime.DenormalizedGlobalPatterns[name]; ok {
		return g, true
	}
	return nil, false
}

// --- Tier 1 compiled CallSite ConstData structs ---

type compiledKeySite struct {
	rawKey      string
	normKey     string
	boundSchema *ptinput.FieldSchema
	slot        ptinput.FieldSlot
}

type compiledRenameSite struct {
	fromNorm    string
	toNorm      string
	boundSchema *ptinput.FieldSchema
	fromSlot    ptinput.FieldSlot
	toSlot      ptinput.FieldSlot
}

type compiledCastSite struct {
	rawKey      string
	normKey     string
	castType    string
	boundSchema *ptinput.FieldSchema
	slot        ptinput.FieldSlot
}

type compiledTrimSite struct {
	rawKey      string
	normKey     string
	cutset      string
	boundSchema *ptinput.FieldSchema
	slot        ptinput.FieldSlot
}

type compiledReplaceSite struct {
	rawKey      string
	normKey     string
	replacer    *saferegexp.Replacer
	boundSchema *ptinput.FieldSchema
	slot        ptinput.FieldSlot
}

type compiledMatchSite struct {
	re          *regexp.Regexp
	matcher     *saferegexp.Matcher
	targetAttrK string // non-empty when Param[1] is AttrExpr
}

type compiledCIDRSite struct {
	prefix        netip.Prefix
	prefixStatic  bool
	prefixValid   bool
	ipAttrKey     string // non-empty when Param[0] is AttrExpr
	prefixAttrKey string // non-empty when Param[1] is AttrExpr
}

type compiledGrokSite struct {
	rawKey      string
	grokRe      *grok.GrokRegexp
	trimSpace   bool
	matchNorm   []string // pre-normalized MatchNames()
	boundSchema *ptinput.FieldSchema
	srcSlot     ptinput.FieldSlot
	matchSlots  []ptinput.FieldSlot
}

type compiledVMJSONSite struct {
	call        *compiledJSONCall
	srcNorm     string
	dstNorm     string
	jpath       *ast.Node
	boundSchema *ptinput.FieldSchema
	srcSlot     ptinput.FieldSlot
	dstSlot     ptinput.FieldSlot
}

type compiledGJSONSite struct {
	srcRawKey       string
	srcNorm         string
	pathIdx         int
	keyIdx          int // -1 if omitted
	hasStaticPath   bool
	staticPath      string
	staticParts     []string
	staticEsc       []bool
	staticSimple    bool
	staticNoAmplify bool
	hasStaticDst    bool
	dstNorm         string
	boundSchema     *ptinput.FieldSchema
	srcSlot         ptinput.FieldSlot
	dstSlot         ptinput.FieldSlot
}

type compiledDefaultTimeSite struct {
	rawKey      string
	normKey     string
	tz          string
	staticLoc   *time.Location
	staticTZErr error
	hasStaticTZ bool
	boundSchema *ptinput.FieldSchema
	slot        ptinput.FieldSlot
}

type compiledDefaultTimeWithFmtSite struct {
	rawKey      string
	normKey     string
	goTimeFmt   string
	tz          string
	staticLoc   *time.Location
	staticTZErr error
	hasStaticTZ bool
	boundSchema *ptinput.FieldSchema
	slot        ptinput.FieldSlot
}

type compiledPrefixPointSite struct {
	srcRawKey       string
	srcNorm         string
	prefixIdx       int // -1 if omitted
	hasStaticPrefix bool
	staticPrefix    string
	outKeys         []string
	boundSchema     *ptinput.FieldSchema
	srcSlot         ptinput.FieldSlot
	outSlots        []ptinput.FieldSlot
}

type compiledPtKvsSite struct {
	argToSlot   []int
	staticKey   string
	hasStatic   bool
	positional  bool
	boundSchema *ptinput.FieldSchema
	slot        ptinput.FieldSlot
}

// positionalOnlyParams reports whether every call argument is purely positional
// (no named AssignmentExpr kwargs). Because Platypus's generic bridge omits
// CallSite.ArgNames, compile-time positional verification is required to safely
// bypass argToSlot permutation and named-argument SetLocal side effects.
func positionalOnlyParams(params []*ast.Node) bool {
	for _, p := range params {
		if p == nil || p.NodeType == ast.TypeAssignmentExpr {
			return false
		}
	}
	return true
}

type compiledNullIfSite struct {
	rawKey      string
	normKey     string
	target      vm.Value
	boundSchema *ptinput.FieldSchema
	slot        ptinput.FieldSlot
}

type compiledGroupBetweenSite struct {
	srcRawKey   string
	dstNorm     string
	start       float64
	end         float64
	val         vm.Value
	badVal      bool
	boundSchema *ptinput.FieldSchema
	srcSlot     ptinput.FieldSlot
	dstSlot     ptinput.FieldSlot
}

type compiledGroupInSite struct {
	srcRawKey      string
	dstNorm        string
	setIsVar       bool
	setVarName     string
	staticSet      []vm.Value
	hasStaticSet   bool
	val            vm.Value
	hasVal         bool
	fallbackLegacy vm.RawBuiltinFunc
	boundSchema    *ptinput.FieldSchema
	srcSlot        ptinput.FieldSlot
	dstSlot        ptinput.FieldSlot
}

// --- Tier 1 Builtin Registry Table (61 Native + use OpCallRef = 62/76) ---

func tier1PipelineSpecs() map[string]vm.FunctionSpec {
	specs := map[string]vm.FunctionSpec{
		"add_key":               specAddKey(),
		"drop_key":              specDropKey(),
		"get_key":               specGetKey(),
		"set_tag":               specSetTag(),
		"rename":                specRename(),
		"cast":                  specCast(),
		"lowercase":             specLowercase(),
		"uppercase":             specUppercase(),
		"trim":                  specTrim(),
		"len":                   specLen(),
		"strlen":                specStrLen(),
		"valid_json":            specValidJSON("valid_json"),
		"vaild_json":            specValidJSON("vaild_json"),
		"drop":                  specDrop(),
		"drop_origin_data":      specDropOriginData(),
		"exit":                  specExit(),
		"replace":               specReplace(),
		"match":                 specMatch(),
		"cidr":                  specCIDR(),
		"grok":                  specGrok(),
		"json":                  specJSON(),
		"gjson":                 specGJSON(),
		"default_time":          specDefaultTime(),
		"default_time_with_fmt": specDefaultTimeWithFmt(),
		"parse_duration":        specParseDuration(),
		"geoip":                 specGeoIP(),
		"user_agent":            specUserAgent(),
		"pt_kvs_get":            specPtKvsGet(),
		"pt_kvs_set":            specPtKvsSet(),
		"pt_kvs_del":            specPtKvsDel(),
		"add_pattern":           specAddPattern(),
		"nullif":                specNullIf(),
		"group_between":         specGroupBetween(),
		"group_in":              specGroupIn(),
		"duration_precision":    specDurationPrecision(),
		// Promoted high-frequency Tier 1 builtins:
		"json_all":        specJSONAll(),
		"kv_split":        specKVSplit(),
		"load_json":       specLoadJSON(),
		"strfmt":          specStrfmt(),
		"url_parse":       specURLParse(),
		"url_decode":      specURLDecode(),
		"b64enc":          specB64enc(),
		"b64dec":          specB64dec(),
		"hash":            specHash(),
		"append":          specAppend(),
		"delete":          specDelete(),
		"parse_date":      specParseDate(),
		"parse_int":       specParseInt(),
		"format_int":      specFormatInt(),
		"datetime":        specDateTime(),
		"timestamp":       specTimestamp(),
		"adjust_timezone": specAdjustTimezone(),
		"set_measurement": specSetMeasurement(),
		"pt_name":         specPtName(),
		"pt_kvs_set_map":  specPtKvsSetMap(),
		"pt_kvs_keys":     specPtKvsKeys(),
		"cover":           specCover(),
		"sql_cover":       specSQLCover(),
		"slice_string":    specSliceString(),
		"sample":          specSample(),
		"value_type":      specValueType(),
		"cache_get":       specCacheGet(),
		"cache_set":       specCacheSet(),
		// "use" uses NewLegacyV1FunctionSpec so platypus compiler emits native OpCallRef!
		"use": vm.NewLegacyV1FunctionSpec("use", UseChecking, Use, vm.EffectReadPoint|vm.EffectWritePoint),
	}
	// Omit CallSite.RawExpr AST retention for all native Tier 1 specs that only
	// need ConstData + CallSite.ArgStartPos at runtime; keep RawExpr only for
	// specs with runtime AST/legacy-fallback paths.
	for name, spec := range specs {
		switch name {
		case "group_in", "delete", "duration_precision", "use":
		default:
			spec.DropRawExpr = true
			specs[name] = spec
		}
	}
	return specs
}

func specAddKey() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "add_key",
		MinArgs: 1,
		MaxArgs: 2,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) > 2 || len(expr.Param) < 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expected 1 or 2 args", expr.Name))
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			norm := vmNormKey(key)
			if len(expr.Param) == 1 {
				ctx.RecordInputKey(norm)
			}
			ctx.RecordOutputKey(norm)
			cd := &compiledKeySite{rawKey: key, normKey: norm}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, _ []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledKeySite)
			if len(args) == 1 {
				val, ok := vmResolveSlot(v, cd.rawKey, cd.boundSchema, cd.slot)
				if !ok {
					return 0, nil
				}
				vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, val, false)
				return 0, nil
			}
			if site.ArgNames != nil && len(site.ArgNames) > 1 && site.ArgNames[1] != "" {
				v.SetLocal(site.ArgNames[1], args[1])
			}
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, args[1], false)
			return 0, nil
		},
	}
}

func specDropKey() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "drop_key",
		MinArgs: 1,
		MaxArgs: 1,
		Effects: vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expected 1 args", expr.Name))
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			norm := vmNormKey(key)
			ctx.RecordOutputKey(norm)
			cd := &compiledKeySite{rawKey: key, normKey: norm}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledKeySite)
			vmDeleteSlot(v, cd.normKey, cd.boundSchema, cd.slot)
			return 0, nil
		},
	}
}

func specGetKey() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "get_key",
		MinArgs: 1,
		MaxArgs: 1,
		Effects: vm.EffectReadPoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expected 1 args", expr.Name))
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			norm := vmNormKey(key)
			ctx.RecordInputKey(norm)
			cd := &compiledKeySite{rawKey: key, normKey: norm}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledKeySite)
			if cd.boundSchema != nil && cd.slot != noFieldSlot {
				if pv, ok := v.HostPoint().(*ptinput.PointView); ok && pv.Schema() == cd.boundSchema {
					if val, found := pv.GetSlotValue(cd.slot); found {
						v.SetCallResult(site, 0, val)
					} else {
						v.SetCallResult(site, 0, vm.NilValue())
					}
					return 1, nil
				}
			}
			if val, ok := vmGetPointVal(v, cd.normKey); ok {
				v.SetCallResult(site, 0, val)
			} else {
				v.SetCallResult(site, 0, vm.NilValue())
			}
			return 1, nil
		},
	}
}

func specSetTag() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:            "set_tag",
		MinArgs:         1,
		MaxArgs:         2,
		Effects:         vm.EffectReadPoint | vm.EffectWritePoint,
		NoLocalMutation: true,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 2 && len(expr.Param) != 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func `%s' expected 1 or 2 args", expr.Name))
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			if len(expr.Param) == 2 {
				switch expr.Param[1].NodeType {
				case ast.TypeStringLiteral, ast.TypeIdentifier, ast.TypeAttrExpr:
				default:
					return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
						fmt.Sprintf("param type expect StringLiteral, got `%s'", expr.Param[1].NodeType))
				}
			}
			norm := vmNormKey(key)
			if len(expr.Param) == 1 {
				ctx.RecordInputKey(norm)
			}
			ctx.RecordOutputKey(norm)
			cd := &compiledKeySite{rawKey: key, normKey: norm}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, _ []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledKeySite)
			if len(args) == 1 {
				val, ok := vmResolveSlot(v, cd.rawKey, cd.boundSchema, cd.slot)
				if !ok {
					vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.StringValue(""), true)
					return 0, nil
				}
				vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, val, true)
				return 0, nil
			}
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, args[1], true)
			return 0, nil
		},
	}
}

func specRename() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "rename",
		MinArgs: 2,
		MaxArgs: 2,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 2 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expected 2 args", expr.Name))
			}
			to, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			switch expr.Param[1].NodeType {
			case ast.TypeAttrExpr, ast.TypeIdentifier:
			default:
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
					fmt.Sprintf("param key expect Identifier or AttrExpr, got `%s'", expr.Param[1].NodeType))
			}
			from, err := getKeyName(expr.Param[1])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(), err.Error())
			}
			fromNorm := vmNormKey(from)
			toNorm := vmNormKey(to)
			ctx.RecordInputKey(fromNorm)
			ctx.RecordOutputKey(fromNorm)
			ctx.RecordOutputKey(toNorm)
			cd := &compiledRenameSite{fromNorm: fromNorm, toNorm: toNorm}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledRenameSite)
			if cd.fromNorm == cd.toNorm {
				return 0, nil
			}
			if cd.boundSchema != nil && cd.fromSlot != noFieldSlot && cd.toSlot != noFieldSlot {
				if pv, ok := v.HostPoint().(*ptinput.PointView); ok && pv.Schema() == cd.boundSchema {
					pv.RenameSlot(cd.fromSlot, cd.toSlot)
					return 0, nil
				}
			}
			pt, _ := vmHostPoint(v)
			if pt != nil {
				_ = pt.RenameKey(cd.fromNorm, cd.toNorm)
			}
			return 0, nil
		},
	}
}

func specCast() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "cast",
		MinArgs: 2,
		MaxArgs: 2,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 2 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func `%s' expected 2 args", expr.Name))
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			if expr.Param[1].NodeType != ast.TypeStringLiteral {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
					fmt.Sprintf("param type expect StringLiteral, got `%s'", expr.Param[1].NodeType))
			}
			castType := expr.Param[1].StringLiteral().Val
			switch castType {
			case "bool", "int", "float", "str", "string":
			default:
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
					fmt.Sprintf("unsupported data type: %s", castType))
			}
			norm := vmNormKey(key)
			ctx.RecordInputKey(norm)
			ctx.RecordOutputKey(norm)
			cd := &compiledCastSite{rawKey: key, normKey: norm, castType: castType}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledCastSite)
			val, ok := vmResolveSlot(v, cd.rawKey, cd.boundSchema, cd.slot)
			if !ok {
				return 0, nil
			}
			casted := vmDoCast(v, val, cd.castType)
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, casted, false)
			return 0, nil
		},
	}
}

func specLowercase() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "lowercase",
		MinArgs: 1,
		MaxArgs: 1,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expected 1 args", expr.Name))
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			norm := vmNormKey(key)
			ctx.RecordInputKey(norm)
			ctx.RecordOutputKey(norm)
			cd := &compiledKeySite{rawKey: key, normKey: norm}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledKeySite)
			cont, ok := vmResolveSlotConv2Str(v, cd.rawKey, cd.boundSchema, cd.slot)
			if !ok {
				return 0, nil
			}
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.StringValue(strings.ToLower(cont)), false)
			return 0, nil
		},
	}
}

func specUppercase() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "uppercase",
		MinArgs: 1,
		MaxArgs: 1,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expects 1 arg", expr.Name))
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			norm := vmNormKey(key)
			ctx.RecordInputKey(norm)
			ctx.RecordOutputKey(norm)
			cd := &compiledKeySite{rawKey: key, normKey: norm}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledKeySite)
			cont, ok := vmResolveSlotConv2Str(v, cd.rawKey, cd.boundSchema, cd.slot)
			if !ok {
				return 0, nil
			}
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.StringValue(strings.ToUpper(cont)), false)
			return 0, nil
		},
	}
}

func specTrim() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "trim",
		MinArgs: 1,
		MaxArgs: 2,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) < 1 || len(expr.Param) > 2 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func `%s' expected 1 or 2 args", expr.Name))
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			var cutset string
			if len(expr.Param) == 2 {
				if expr.Param[1].NodeType != ast.TypeStringLiteral {
					return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
						fmt.Sprintf("param type expect StringLiteral, got `%s'", expr.Param[1].NodeType))
				}
				cutset = expr.Param[1].StringLiteral().Val
			}
			norm := vmNormKey(key)
			ctx.RecordInputKey(norm)
			ctx.RecordOutputKey(norm)
			cd := &compiledTrimSite{rawKey: key, normKey: norm, cutset: cutset}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledTrimSite)
			cont, ok := vmResolveSlotConv2Str(v, cd.rawKey, cd.boundSchema, cd.slot)
			if !ok {
				return 0, nil
			}
			var val string
			if cd.cutset == "" {
				val = strings.TrimSpace(cont)
			} else {
				val = strings.Trim(cont, cd.cutset)
			}
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.StringValue(val), false)
			return 0, nil
		},
	}
}

func specLen() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "len",
		MinArgs: 1,
		MaxArgs: 1,
		Effects: vm.EffectPure,
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			if site.ArgNames != nil && len(site.ArgNames) > 0 && site.ArgNames[0] != "" {
				v.SetLocal(site.ArgNames[0], args[0])
			}
			var n int64
			switch args[0].Kind {
			case vm.KindString:
				n = int64(len(args[0].Str))
			case vm.KindList:
				if l, ok := v.Objects.ListLen(args[0]); ok {
					n = int64(l)
				}
			case vm.KindMap:
				if m, ok := v.Objects.MapLen(args[0].Ref); ok {
					n = int64(m)
				}
			}
			if len(dst) > 0 {
				dst[0].SetInt(n)
			}
			return 1, nil
		},
	}
}

func specStrLen() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "strlen",
		MinArgs: 1,
		MaxArgs: 1,
		Effects: vm.EffectPure,
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			if site.ArgNames != nil && len(site.ArgNames) > 0 && site.ArgNames[0] != "" {
				v.SetLocal(site.ArgNames[0], args[0])
			}
			if args[0].Kind != vm.KindString {
				return 0, errchain.NewErr(v.Program().Name, site.ArgStartPos(0), "param data type expect string")
			}
			if len(dst) > 0 {
				dst[0].SetInt(int64(utf8.RuneCountInString(args[0].Str)))
			}
			return 1, nil
		},
	}
}

func specValidJSON(name string) vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    name,
		MinArgs: 1,
		MaxArgs: 1,
		Effects: vm.EffectPure,
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			if site.ArgNames != nil && len(site.ArgNames) > 0 && site.ArgNames[0] != "" {
				v.SetLocal(site.ArgNames[0], args[0])
			}
			valid := false
			if args[0].Kind == vm.KindString {
				s := args[0].Str
				pv, _ := v.HostPoint().(*ptinput.PointView)
				if pv != nil && pv.IsValidJSONCached(s) {
					valid = true
				} else if safeJSONValidPV(pv, s) {
					valid = true
					if pv != nil {
						pv.CacheValidJSON(s)
					}
				}
			}
			if len(dst) > 0 {
				dst[0].SetBool(valid)
			}
			return 1, nil
		},
	}
}

func specDrop() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "drop",
		MinArgs: 0,
		MaxArgs: vm.VariadicArgs,
		Effects: vm.EffectDropPoint,
		RawInvoke: func(v *vm.VM, _ *vm.CallSite) (int, error) {
			pt, _ := vmHostPoint(v)
			if pt != nil {
				pt.MarkDrop(true)
			}
			return 0, nil
		},
	}
}

func specDropOriginData() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "drop_origin_data",
		MinArgs: 0,
		MaxArgs: vm.VariadicArgs,
		Effects: vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			ctx.RecordOutputKey(ptinput.Originkey)
			cd := &compiledKeySite{rawKey: ptinput.Originkey, normKey: ptinput.Originkey}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			if cd, ok := site.ConstData.(*compiledKeySite); ok && cd != nil {
				vmDeleteSlot(v, cd.normKey, cd.boundSchema, cd.slot)
				return 0, nil
			}
			vmDeletePointKey(v, ptinput.Originkey)
			return 0, nil
		},
	}
}

func specExit() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "exit",
		MinArgs: 0,
		MaxArgs: vm.VariadicArgs,
		Effects: vm.EffectPure,
		RawInvoke: func(v *vm.VM, _ *vm.CallSite) (int, error) {
			v.FrameExit()
			return 0, nil
		},
	}
}

func specReplace() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "replace",
		MinArgs: 3,
		MaxArgs: 3,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 3 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expects 3 args", expr.Name))
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			if expr.Param[1].NodeType != ast.TypeStringLiteral {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
					fmt.Sprintf("expect StringLiteral, got %s", expr.Param[1].NodeType))
			}
			re, err := _regexpCache.getOrCompile(expr.Param[1].StringLiteral().Val)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
					fmt.Sprintf("regular expression %s parse err: %s",
						reflect.TypeOf(expr.Param[1]).String(), err.Error()))
			}
			if expr.Param[2].NodeType != ast.TypeStringLiteral {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[2].StartPos(),
					fmt.Sprintf("expect StringLiteral, got %s", expr.Param[2].NodeType))
			}
			norm := vmNormKey(key)
			ctx.RecordInputKey(norm)
			ctx.RecordOutputKey(norm)
			cd := &compiledReplaceSite{
				rawKey:   key,
				normKey:  norm,
				replacer: saferegexp.NewReplacer(re, expr.Param[2].StringLiteral().Val),
			}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledReplaceSite)
			cont, ok := vmResolveSlotConv2Str(v, cd.rawKey, cd.boundSchema, cd.slot)
			if !ok {
				return 0, nil
			}
			newCont, withinLimit := cd.replacer.ReplaceAllString(cont, maxReplaceOutputBytes)
			if !withinLimit {
				return 0, errchain.NewErr(v.Program().Name, site.Pos, fmt.Sprintf("replace output exceeds max size %d bytes", maxReplaceOutputBytes))
			}
			if newCont != cont {
				vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.StringValue(newCont), false)
			}
			return 0, nil
		},
	}
}

func specMatch() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:            "match",
		MinArgs:         2,
		MaxArgs:         2,
		Effects:         vm.EffectReadPoint,
		NoLocalMutation: true,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 2 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expects 2 args", expr.Name))
			}
			param0 := expr.Param[0]
			if param0.NodeType != ast.TypeStringLiteral {
				return nil, errchain.NewErr(ctx.ScriptName(), param0.StartPos(),
					fmt.Sprintf("expect StringLiteral, got %s", param0.NodeType))
			}
			pattern := param0.StringLiteral().Val
			re, err := _regexpCache.getOrCompile(pattern)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), param0.StartPos(),
					fmt.Sprintf("func match: regexp compile failed: %s", err.Error()))
			}
			expr.Re = re

			param1 := expr.Param[1]
			if !isPlVarbOrFunc(param1) && param1.NodeType != ast.TypeStringLiteral {
				return nil, errchain.NewErr(ctx.ScriptName(), param1.StartPos(),
					fmt.Sprintf("expect StringLiteral, Identifier or AttrExpr, got %s", param1.NodeType))
			}
			cd := &compiledMatchSite{re: re, matcher: saferegexp.NewMatcher(pattern, re)}
			if param1.NodeType == ast.TypeAttrExpr {
				cd.targetAttrK = param1.AttrExpr().String()
				ctx.RecordInputKey(vmNormKey(cd.targetAttrK))
			}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledMatchSite)
			val := args[1]
			if cd.targetAttrK != "" {
				var ok bool
				val, ok = v.ResolveKey(cd.targetAttrK)
				if !ok {
					if len(dst) > 0 {
						dst[0].SetBool(false)
					}
					return 1, nil
				}
			}
			matched := false
			if val.Kind == vm.KindString {
				matched = cd.matcher.MatchString(val.Str)
			}
			if len(dst) > 0 {
				dst[0].SetBool(matched)
			}
			return 1, nil
		},
	}
}

func specCIDR() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:            "cidr",
		MinArgs:         2,
		MaxArgs:         2,
		Effects:         vm.EffectReadPoint,
		NoLocalMutation: true,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 2 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expects 2 args", expr.Name))
			}
			param0 := expr.Param[0]
			if !isPlVarbOrFunc(param0) && param0.NodeType != ast.TypeStringLiteral {
				return nil, errchain.NewErr(ctx.ScriptName(), param0.StartPos(),
					fmt.Sprintf("expect StringLiteral, Identifier or AttrExpr, got %s", param0.NodeType))
			}
			param1 := expr.Param[1]
			if !isPlVarbOrFunc(param1) && param1.NodeType != ast.TypeStringLiteral {
				return nil, errchain.NewErr(ctx.ScriptName(), param1.StartPos(),
					fmt.Sprintf("expect StringLiteral, Identifier or AttrExpr, got %s", param1.NodeType))
			}
			cd := &compiledCIDRSite{}
			if param0.NodeType == ast.TypeAttrExpr {
				cd.ipAttrKey = param0.AttrExpr().String()
				ctx.RecordInputKey(vmNormKey(cd.ipAttrKey))
			}
			if param1.NodeType == ast.TypeAttrExpr {
				cd.prefixAttrKey = param1.AttrExpr().String()
				ctx.RecordInputKey(vmNormKey(cd.prefixAttrKey))
			}
			if param1.NodeType == ast.TypeStringLiteral {
				cd.prefixStatic = true
				if network, err := netip.ParsePrefix(param1.StringLiteral().Val); err == nil {
					cd.prefix = network
					cd.prefixValid = true
				}
			}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledCIDRSite)
			ipVal := args[0]
			if cd.ipAttrKey != "" {
				var ok bool
				ipVal, ok = v.ResolveKey(cd.ipAttrKey)
				if !ok {
					if len(dst) > 0 {
						dst[0].SetBool(false)
					}
					return 1, nil
				}
			}
			if ipVal.Kind != vm.KindString {
				if len(dst) > 0 {
					dst[0].SetBool(false)
				}
				return 1, nil
			}
			if cd.prefixStatic {
				if !cd.prefixValid {
					if len(dst) > 0 {
						dst[0].SetBool(false)
					}
					return 1, nil
				}
				ip, err := netip.ParseAddr(ipVal.Str)
				if err != nil {
					if len(dst) > 0 {
						dst[0].SetBool(false)
					}
					return 1, nil
				}
				if len(dst) > 0 {
					dst[0].SetBool(cd.prefix.Contains(ip))
				}
				return 1, nil
			}

			prefVal := args[1]
			if cd.prefixAttrKey != "" {
				var ok bool
				prefVal, ok = v.ResolveKey(cd.prefixAttrKey)
				if !ok {
					if len(dst) > 0 {
						dst[0].SetBool(false)
					}
					return 1, nil
				}
			}
			if prefVal.Kind != vm.KindString {
				if len(dst) > 0 {
					dst[0].SetBool(false)
				}
				return 1, nil
			}
			ok, _ := CIDRContains(ipVal.Str, prefVal.Str)
			if len(dst) > 0 {
				dst[0].SetBool(ok)
			}
			return 1, nil
		},
	}
}

func specAddPattern() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "add_pattern",
		MinArgs: 2,
		MaxArgs: 2,
		Effects: vm.EffectPure,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 2 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expected 2 args", expr.Name))
			}
			if expr.Param[0].NodeType != ast.TypeStringLiteral {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("expect StringLiteral, got %s", expr.Param[0].NodeType))
			}
			if expr.Param[1].NodeType != ast.TypeStringLiteral {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
					fmt.Sprintf("expect StringLiteral, got %s", expr.Param[1].NodeType))
			}
			name := expr.Param[0].StringLiteral().Val
			pattern := expr.Param[1].StringLiteral().Val

			storage := &compileCtxPatternStorage{ctx: ctx}
			deP, err := grok.DenormalizePattern(pattern, storage)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
			}

			// Bind the immutable denormalized *grok.GrokPattern (including typed
			// variable metadata) at definition time to match legacy AddPatternChecking.
			ctx.SetCompiledPattern(name, deP)
			return nil, nil
		},
		RawInvoke: func(_ *vm.VM, _ *vm.CallSite) (int, error) {
			return 0, nil
		},
	}
}

func specGrok() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "grok",
		MinArgs: 2,
		MaxArgs: 3,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) < 2 || len(expr.Param) > 3 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expected 2 or 3 args", expr.Name))
			}
			trimSpace := true
			if len(expr.Param) == 3 {
				if expr.Param[2].NodeType != ast.TypeBoolLiteral {
					return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[2].StartPos(),
						fmt.Sprintf("param key expect BoolLiteral, got `%s'", expr.Param[2].NodeType))
				}
				trimSpace = expr.Param[2].BoolLiteral().Val
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			if expr.Param[1].NodeType != ast.TypeStringLiteral {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
					fmt.Sprintf("expect StringLiteral, got %s", expr.Param[1].NodeType))
			}
			pattern := expr.Param[1].StringLiteral().Val

			gRe := expr.Grok
			if gRe == nil {
				storage := &compileCtxPatternStorage{ctx: ctx}
				gRe, err = grok.CompilePattern(pattern, storage)
				if err != nil {
					return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
				}
				expr.Grok = gRe
			}

			ctx.RecordInputKey(vmNormKey(key))
			matchCount := gRe.MatchCount()
			matchNorm := make([]string, matchCount)
			for i := 0; i < matchCount; i++ {
				norm := vmNormKey(gRe.MatchName(i))
				matchNorm[i] = norm
				ctx.RecordOutputKey(norm)
			}

			cd := &compiledGrokSite{
				rawKey:    key,
				grokRe:    gRe,
				trimSpace: trimSpace,
				matchNorm: matchNorm,
			}
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledGrokSite)
			grokRe := cd.grokRe
			if grokRe == nil {
				v.SetCallResult(site, 0, vm.BoolValue(false))
				return 1, errchain.NewErr(v.Program().Name, site.Pos, "no grok obj")
			}
			val, ok := vmResolveSlotConv2Str(v, cd.rawKey, cd.boundSchema, cd.srcSlot)
			if !ok {
				v.SetCallResult(site, 0, vm.BoolValue(false))
				return 1, nil
			}

			if len(val) > maxGrokInputBytes {
				if observer := currentGrokRunObserver(); observer != nil {
					observeGrokRejected(observer, v.Program().Name, site.Pos.Ln, site.Pos.Col, grokRe.PatternHash(), len(val), "input_too_large")
				}
				v.SetCallResult(site, 0, vm.BoolValue(false))
				return 1, errchain.NewErr(v.Program().Name, site.Pos,
					fmt.Sprintf("grok input exceeds max size %d bytes", maxGrokInputBytes))
			}

			observer := currentGrokRunObserver()
			var start time.Time
			if observer != nil {
				start = time.Now()
			}

			if len(cd.matchNorm) == 0 {
				var err error
				if observer != nil {
					var meta grok.RunMeta
					err = grokRe.RunEachWithMeta(val, cd.trimSpace, &meta, nil)
					observeGrokRun(observer, v.Program().Name, site.Pos.Ln, site.Pos.Col, meta, len(val), err == nil, start)
				} else {
					err = grokRe.RunEach(val, cd.trimSpace, nil)
				}
				v.SetCallResult(site, 0, vm.BoolValue(err == nil))
				return 1, nil
			}

			var fastPV *ptinput.PointView
			if cd.boundSchema != nil {
				if pv, ok := v.HostPoint().(*ptinput.PointView); ok && pv.Schema() == cd.boundSchema {
					fastPV = pv
				}
			}

			writeOK := true
			emit := func(i int, _ string, raw string, kind grok.ValueKind) bool {
				mv := grokRawToVMValue(raw, kind)
				if fastPV != nil && i < len(cd.matchSlots) && cd.matchSlots[i] != noFieldSlot {
					fastPV.SetSlotValue(cd.matchSlots[i], mv, false)
					return true
				}
				if !vmSetPointVal(v, cd.matchNorm[i], mv, false, false) {
					writeOK = false
					return false
				}
				return true
			}

			var err error
			if observer != nil {
				var meta grok.RunMeta
				err = grokRe.RunEachWithMeta(val, cd.trimSpace, &meta, emit)
				observeGrokRun(observer, v.Program().Name, site.Pos.Ln, site.Pos.Col, meta, len(val), err == nil, start)
			} else {
				err = grokRe.RunEach(val, cd.trimSpace, emit)
			}
			if err != nil || !writeOK {
				v.SetCallResult(site, 0, vm.BoolValue(false))
				return 1, nil
			}

			v.SetCallResult(site, 0, vm.BoolValue(true))
			return 1, nil
		},
	}
}

func grokRawToVMValue(raw string, kind grok.ValueKind) vm.Value {
	switch kind {
	case grok.ValueKindInt:
		return vm.IntValue(grok.ParseInt(raw))
	case grok.ValueKindFloat:
		return vm.FloatValue(grok.ParseFloat(raw))
	case grok.ValueKindBool:
		return vm.BoolValue(grok.ParseBool(raw))
	default:
		return vm.StringValue(raw)
	}
}

func parseJSONRawToVM(valRaw string, trimSpace bool) (vm.Value, bool) {
	if len(valRaw) == 0 {
		return vm.Value{}, false
	}
	switch valRaw[0] {
	case '"':
		var s string
		if len(valRaw) >= 2 && strings.IndexByte(valRaw, '\\') < 0 {
			s = valRaw[1 : len(valRaw)-1]
		} else {
			s = gjson.Parse(valRaw).Str
		}
		if trimSpace {
			s = strings.TrimSpace(s)
		}
		return vm.StringValue(s), true
	case 't':
		return vm.BoolValue(true), true
	case 'f':
		return vm.BoolValue(false), true
	case 'n':
		return vm.Value{}, false
	case '{', '[':
		s := compactJSONRaw(valRaw)
		if trimSpace {
			s = strings.TrimSpace(s)
		}
		return vm.StringValue(s), true
	default:
		if f, err := strconv.ParseFloat(valRaw, 64); err == nil {
			return vm.FloatValue(f), true
		}
		return vm.FloatValue(gjson.Parse(valRaw).Float()), true
	}
}

func specJSON() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "json",
		MinArgs: 2,
		MaxArgs: 5,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			normParams, _, err := normalizeDeprecatedArgsCopy(expr.Param, []string{
				"input", "json_path", "newkey",
				"trim_space", "delete_after_extract",
			}, 2)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
			}
			srcKey, err := getKeyName(normParams[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[0].StartPos(), err.Error())
			}

			lastIdxExpr := false
			switch normParams[1].NodeType {
			case ast.TypeAttrExpr, ast.TypeIdentifier, ast.TypeIndexExpr:
				lastIdxExpr, err = lastIsIndex(normParams[1])
				if err != nil {
					return nil, errchain.NewErr(ctx.ScriptName(), normParams[1].StartPos(), err.Error())
				}
			default:
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[1].StartPos(),
					fmt.Sprintf("expect AttrExpr, IndexExpr or Identifier, got %s", normParams[1].NodeType))
			}

			targetKey, _ := getKeyName(normParams[1])
			if normParams[2] != nil {
				switch normParams[2].NodeType {
				case ast.TypeAttrExpr, ast.TypeIdentifier, ast.TypeStringLiteral:
					targetKey, _ = getKeyName(normParams[2])
				default:
					return nil, errchain.NewErr(ctx.ScriptName(), normParams[2].StartPos(),
						fmt.Sprintf("expect AttrExpr or Identifier, got %s", normParams[2].NodeType))
				}
			}

			trimSpace := true
			if normParams[3] != nil {
				if normParams[3].NodeType != ast.TypeBoolLiteral {
					return nil, errchain.NewErr(ctx.ScriptName(), normParams[3].StartPos(),
						fmt.Sprintf("expect BoolLiteral, got %s", normParams[3].NodeType))
				}
				trimSpace = normParams[3].BoolLiteral().Val
			}

			deleteAfterExtract := false
			if normParams[4] != nil {
				if normParams[4].NodeType != ast.TypeBoolLiteral {
					return nil, errchain.NewErr(ctx.ScriptName(), normParams[4].StartPos(),
						fmt.Sprintf("expect BoolLiteral, got %s", normParams[4].NodeType))
				}
				if normParams[4].BoolLiteral().Val && lastIdxExpr {
					return nil, errchain.NewErr(ctx.ScriptName(), normParams[4].StartPos(),
						"does not support deleting elements in the list")
				}
				deleteAfterExtract = normParams[4].BoolLiteral().Val
			}

			compiled := &compiledJSONCall{
				srcKey:             srcKey,
				targetKey:          targetKey,
				trimSpace:          trimSpace,
				deleteAfterExtract: deleteAfterExtract,
				gjsonPath:          compileGJSONPathData(normParams[1]),
			}
			srcNorm := vmNormKey(srcKey)
			dstNorm := vmNormKey(targetKey)
			ctx.RecordInputKey(srcNorm)
			if dstNorm != "" {
				ctx.RecordOutputKey(dstNorm)
			}
			if deleteAfterExtract {
				ctx.RecordOutputKey(srcNorm)
			}

			var jpath *ast.Node
			if deleteAfterExtract || compiled.gjsonPath == nil || !compiled.gjsonPath.ok {
				jpath = normParams[1]
			}
			cd := &compiledVMJSONSite{
				call:    compiled,
				srcNorm: srcNorm,
				dstNorm: dstNorm,
				jpath:   jpath,
			}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledVMJSONSite)
			c := cd.call
			cont, ok := vmResolveSlotConv2Str(v, c.srcKey, cd.boundSchema, cd.srcSlot)
			if !ok {
				return 0, nil
			}

			if c.deleteAfterExtract {
				val, dstS, err := GsonGet(cont, cd.jpath, true)
				if err != nil {
					return 0, nil
				}
				var dtype ast.DType
				switch val.(type) {
				case bool:
					dtype = ast.Bool
				case float64:
					dtype = ast.Float
				case string:
					dtype = ast.String
				case []any:
					dtype = ast.List
				case map[string]any:
					dtype = ast.Map
				default:
					return 0, nil
				}
				if vStr, ok := val.(string); ok && c.trimSpace {
					val = strings.TrimSpace(vStr)
				}
				pt, _ := vmHostPoint(v)
				if pt == nil {
					return 0, nil
				}
				if !pt.Set(cd.dstNorm, val, dtype) {
					return 0, nil
				}
				vmSetSlotVal(v, cd.srcNorm, cd.boundSchema, cd.srcSlot, vm.StringValue(dstS), false)
				return 0, nil
			}

			pv, _ := v.HostPoint().(*ptinput.PointView)
			if pv == nil || !pv.IsValidJSONCached(cont) {
				if !safeJSONValidPV(pv, cont) {
					return 0, nil
				}
				if pv != nil {
					pv.CacheValidJSON(cont)
				}
			}
			var (
				valRaw string
				err    error
			)
			if c.gjsonPath != nil && c.gjsonPath.ok {
				if pv != nil {
					if raw, _, found, supported := pv.JSONIndexLookupParts(cont, c.gjsonPath.parts); supported {
						if !found {
							return 0, nil
						}
						valRaw = raw
					} else {
						valRaw, err = jsonRawGetByPathParts(cont, c.gjsonPath.parts)
					}
				} else {
					valRaw, err = jsonRawGetByPathParts(cont, c.gjsonPath.parts)
				}
			} else {
				valRaw, err = jsonRawGet(cont, cd.jpath)
			}
			if err != nil {
				return 0, nil
			}
			mv, ok := parseJSONRawToVM(valRaw, c.trimSpace)
			if !ok {
				return 0, nil
			}
			vmSetSlotVal(v, cd.dstNorm, cd.boundSchema, cd.dstSlot, mv, false)
			return 0, nil
		},
	}
}

func specGJSON() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:            "gjson",
		MinArgs:         2,
		MaxArgs:         3,
		Effects:         vm.EffectReadPoint | vm.EffectWritePoint,
		NoLocalMutation: true,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			normParams, srcIdx, err := normalizeDeprecatedArgsCopy(expr.Param, []string{
				"input", "json_path", "key_name",
			}, 2)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
			}
			srcKey, err := getKeyName(normParams[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[0].StartPos(), err.Error())
			}
			switch normParams[1].NodeType {
			case ast.TypeIdentifier, ast.TypeStringLiteral:
			default:
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[1].StartPos(),
					fmt.Sprintf("expect AttrExpr, IndexExpr or Identifier, got %s", normParams[1].NodeType))
			}
			if normParams[2] != nil {
				switch normParams[2].NodeType {
				case ast.TypeIdentifier, ast.TypeStringLiteral:
				default:
					return nil, errchain.NewErr(ctx.ScriptName(), normParams[2].StartPos(),
						fmt.Sprintf("expect AttrExpr or Identifier, got %s", normParams[2].NodeType))
				}
			}

			srcNorm := vmNormKey(srcKey)
			ctx.RecordInputKey(srcNorm)
			cd := &compiledGJSONSite{
				srcRawKey: srcKey,
				srcNorm:   srcNorm,
				pathIdx:   srcIdx[1],
				keyIdx:    srcIdx[2],
				srcSlot:   noFieldSlot,
				dstSlot:   noFieldSlot,
			}
			if normParams[1].NodeType == ast.TypeStringLiteral {
				lit := normParams[1].StringLiteral().Val
				segs, escFlags, simple, noAmplify := ptinput.SplitSimpleGJSONPath(lit)
				cd.hasStaticPath = true
				cd.staticPath = lit
				cd.staticParts = segs
				cd.staticEsc = escFlags
				cd.staticSimple = simple
				cd.staticNoAmplify = noAmplify && len(lit) <= maxGJSONPathLen
			}
			if normParams[2] != nil && normParams[2].NodeType == ast.TypeStringLiteral {
				cd.hasStaticDst = true
				cd.dstNorm = vmNormKey(normParams[2].StringLiteral().Val)
				ctx.RecordOutputKey(cd.dstNorm)
			} else if normParams[2] == nil && cd.hasStaticPath {
				cd.hasStaticDst = true
				cd.dstNorm = vmNormKey(cd.staticPath)
				ctx.RecordOutputKey(cd.dstNorm)
			}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, _ []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledGJSONSite)
			var pathStr string
			if cd.hasStaticPath {
				pathStr = cd.staticPath
			} else {
				pathVal := args[cd.pathIdx]
				if pathVal.Kind != vm.KindString {
					return 0, errchain.NewErr(v.Program().Name, site.ArgStartPos(cd.pathIdx), "param data type expect string")
				}
				pathStr = pathVal.Str
			}

			var dstNorm string
			if cd.hasStaticDst {
				dstNorm = cd.dstNorm
			} else {
				targetKey := pathStr
				if cd.keyIdx >= 0 {
					keyVal := args[cd.keyIdx]
					if keyVal.Kind != vm.KindString {
						return 0, errchain.NewErr(v.Program().Name, site.ArgStartPos(cd.keyIdx), "param data type expect string")
					}
					targetKey = keyVal.Str
				}
				dstNorm = vmNormKey(targetKey)
			}

			cont, ok := vmResolveSlotConv2Str(v, cd.srcRawKey, cd.boundSchema, cd.srcSlot)
			if !ok {
				return 0, nil
			}
			if len(cont) > maxJSONInputBytes {
				return 0, nil
			}
			pv, _ := v.HostPoint().(*ptinput.PointView)
			var (
				depth   int
				depthOK bool
			)
			if pv != nil {
				var hit bool
				depth, depthOK, hit = pv.CachedJSONDepth(cont)
				if !hit {
					depth, depthOK = jsonMaxDepth(cont, maxJSONNestingDepth)
					pv.CacheJSONDepth(cont, depth, depthOK)
				}
			} else {
				depth, depthOK = jsonMaxDepth(cont, maxJSONNestingDepth)
			}
			if !depthOK {
				return 0, nil
			}
			if !cd.staticNoAmplify && !validateGJSONPath(cont, depth, pathStr) {
				return 0, nil
			}
			var mv vm.Value
			if pv != nil {
				var (
					raw       string
					kind      ptinput.JSONValueKind
					found     bool
					supported bool
				)
				if cd.hasStaticPath {
					if cd.staticSimple {
						raw, kind, found, supported = pv.JSONIndexLookupSegments(cont, cd.staticParts, cd.staticEsc)
					}
				} else {
					raw, kind, found, supported = pv.JSONIndexLookup(cont, pathStr)
				}
				if supported {
					if !found || len(raw) > maxJSONInputBytes {
						return 0, nil
					}
					switch kind {
					case ptinput.JSONKindNumber:
						f, _ := strconv.ParseFloat(raw, 64)
						mv = vm.FloatValue(f)
					case ptinput.JSONKindTrue:
						mv = vm.BoolValue(true)
					case ptinput.JSONKindFalse:
						mv = vm.BoolValue(false)
					case ptinput.JSONKindString:
						mv = vm.StringValue(raw[1 : len(raw)-1])
					case ptinput.JSONKindStringEscaped:
						mv = vm.StringValue(ptinput.UnescapeGJSONString(raw[1 : len(raw)-1]))
					case ptinput.JSONKindObject, ptinput.JSONKindArray:
						mv = vm.StringValue(raw)
					default: // JSONKindNull
						return 0, nil
					}
					if cd.hasStaticDst {
						vmSetSlotVal(v, dstNorm, cd.boundSchema, cd.dstSlot, mv, false)
					} else {
						vmSetPointVal(v, dstNorm, mv, false, false)
					}
					return 0, nil
				}
			}
			res := gjson.Get(cont, pathStr)
			if len(res.Raw) > maxJSONInputBytes {
				return 0, nil
			}
			switch res.Type {
			case gjson.Number:
				mv = vm.FloatValue(res.Float())
			case gjson.True, gjson.False:
				mv = vm.BoolValue(res.Bool())
			case gjson.String, gjson.JSON:
				mv = vm.StringValue(res.String())
			default:
				return 0, nil
			}
			if cd.hasStaticDst {
				vmSetSlotVal(v, dstNorm, cd.boundSchema, cd.dstSlot, mv, false)
			} else {
				vmSetPointVal(v, dstNorm, mv, false, false)
			}
			return 0, nil
		},
	}
}

func specDefaultTime() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "default_time",
		MinArgs: 1,
		MaxArgs: vm.VariadicArgs,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) < 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s Expect at least one arg", expr.Name))
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			var tz string
			if len(expr.Param) > 1 {
				if expr.Param[1].NodeType != ast.TypeStringLiteral {
					return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
						fmt.Sprintf("param key expect StringLiteral, got %s", expr.Param[1].NodeType))
				}
				tz = expr.Param[1].StringLiteral().Val
			}
			norm := vmNormKey(key)
			ctx.RecordInputKey(norm)
			ctx.RecordOutputKey(norm)
			cd := &compiledDefaultTimeSite{rawKey: key, normKey: norm, tz: tz}
			if tz != "" && tz != "Local" {
				cd.staticLoc, cd.staticTZErr = loadLocationCached(tz)
				cd.hasStaticTZ = true
			}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledDefaultTimeSite)
			cont, ok := vmResolveSlotConv2Str(v, cd.rawKey, cd.boundSchema, cd.slot)
			if !ok {
				return 0, nil
			}
			var (
				nanots int64
				err    error
			)
			if cd.hasStaticTZ {
				if cd.staticTZErr != nil {
					err = cd.staticTZErr
				} else {
					nanots, err = parseTimestampInLocation(cont, cd.staticLoc)
				}
			} else {
				nanots, err = parseTimestampInLocation(cont, time.Local)
			}
			if err != nil {
				pt, _ := vmHostPoint(v)
				vmSetPointVal(v, runtime.PlRunInfoField, vm.StringValue(fmt.Sprintf("time convert failed: %v", err)), false, false)
				vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.IntValue(pointTime(pt)), false)
				return 0, nil
			}
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.IntValue(nanots), false)
			return 0, nil
		},
	}
}

func specDefaultTimeWithFmt() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "default_time_with_fmt",
		MinArgs: 2,
		MaxArgs: vm.VariadicArgs,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) < 2 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expected more than 2 args", expr.Name))
			}
			switch expr.Param[0].NodeType {
			case ast.TypeAttrExpr, ast.TypeIdentifier:
			default:
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(),
					fmt.Sprintf("param key expect AttrExpr or Identifier, got %s", expr.Param[0].NodeType))
			}
			if expr.Param[1].NodeType != ast.TypeStringLiteral {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
					fmt.Sprintf("param key expect StringLiteral, got %s", expr.Param[1].NodeType))
			}
			var tz string
			if len(expr.Param) > 2 {
				if expr.Param[2].NodeType != ast.TypeStringLiteral {
					return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[2].StartPos(),
						fmt.Sprintf("param key expect StringLiteral, got %s", expr.Param[2].NodeType))
				}
				tz = expr.Param[2].StringLiteral().Val
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			norm := vmNormKey(key)
			ctx.RecordInputKey(norm)
			ctx.RecordOutputKey(norm)
			cd := &compiledDefaultTimeWithFmtSite{
				rawKey:    key,
				normKey:   norm,
				goTimeFmt: expr.Param[1].StringLiteral().Val,
				tz:        tz,
			}
			if tz != "" && tz != "Local" {
				cd.staticLoc, cd.staticTZErr = loadLocationCached(tz)
				cd.hasStaticTZ = true
			}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledDefaultTimeWithFmtSite)
			timeStr, ok := vmResolveSlotConv2Str(v, cd.rawKey, cd.boundSchema, cd.slot)
			if !ok {
				return 0, nil
			}
			timezone := time.Local
			if cd.hasStaticTZ {
				if cd.staticTZErr != nil {
					return 0, nil
				}
				timezone = cd.staticLoc
			}
			ts, err := parseTimeWithLayout(cd.goTimeFmt, timeStr, timezone)
			if err != nil {
				return 0, nil
			}
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.IntValue(ts), false)
			return 0, nil
		},
	}
}

func specParseDuration() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "parse_duration",
		MinArgs: 1,
		MaxArgs: 1,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expects 1 arg", expr.Name))
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			norm := vmNormKey(key)
			ctx.RecordInputKey(norm)
			ctx.RecordOutputKey(norm)
			cd := &compiledKeySite{rawKey: key, normKey: norm}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledKeySite)
			val, ok := vmResolveSlot(v, cd.rawKey, cd.boundSchema, cd.slot)
			if !ok || val.Kind != vm.KindString {
				return 0, nil
			}
			du, err := time.ParseDuration(val.Str)
			if err != nil {
				return 0, nil
			}
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.IntValue(int64(du)), false)
			return 0, nil
		},
	}
}

func specGeoIP() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:            "geoip",
		MinArgs:         1,
		MaxArgs:         2,
		Effects:         vm.EffectReadPoint | vm.EffectWritePoint,
		NoLocalMutation: true,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			normParams, srcIdx, err := normalizeDeprecatedArgsCopy(expr.Param, []string{
				"ip", "prefix",
			}, 1)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
			}
			key, err := getKeyName(normParams[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[0].StartPos(), err.Error())
			}
			if normParams[1] != nil {
				switch normParams[1].NodeType {
				case ast.TypeIdentifier, ast.TypeStringLiteral, ast.TypeAttrExpr:
				default:
					return nil, errchain.NewErr(ctx.ScriptName(), normParams[1].StartPos(),
						fmt.Sprintf("expect StringLiteral or Identifier or AttrExpr, got %s", normParams[1].NodeType))
				}
			}
			srcNorm := vmNormKey(key)
			ctx.RecordInputKey(srcNorm)
			cd := &compiledPrefixPointSite{
				srcRawKey: key,
				srcNorm:   srcNorm,
				prefixIdx: srcIdx[1],
			}
			if normParams[1] == nil || normParams[1].NodeType == ast.TypeStringLiteral {
				pfx := ""
				if normParams[1] != nil {
					pfx = normParams[1].StringLiteral().Val
				}
				cd.hasStaticPrefix = true
				cd.staticPrefix = pfx
				cd.outKeys = []string{
					pfx + "city",
					pfx + "province",
					pfx + "country",
					pfx + "isp",
				}
				for _, k := range cd.outKeys {
					ctx.RecordOutputKey(k)
				}
			}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, _ []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledPrefixPointSite)
			prefix := cd.staticPrefix
			if !cd.hasStaticPrefix && cd.prefixIdx >= 0 {
				pv := args[cd.prefixIdx]
				if pv.Kind != vm.KindString {
					return 0, errchain.NewErr(v.Program().Name, site.ArgStartPos(cd.prefixIdx), "param data type expect string")
				}
				prefix = pv.Str
			}
			ipStr, ok := vmResolveSlotConv2Str(v, cd.srcRawKey, cd.boundSchema, cd.srcSlot)
			if !ok {
				return 0, nil
			}
			pt, _ := vmHostPoint(v)
			if pt == nil {
				return 0, nil
			}
			db := pt.GetIPDB()
			if db == nil {
				return 0, nil
			}
			record, err := db.Geo(ipStr)
			if err != nil || record == nil {
				return 0, nil
			}
			if cd.hasStaticPrefix {
				if len(cd.outSlots) == 4 && cd.boundSchema != nil {
					if pv, ok := v.HostPoint().(*ptinput.PointView); ok && pv.Schema() == cd.boundSchema {
						if cd.outSlots[0] != noFieldSlot {
							pv.SetSlotValue(cd.outSlots[0], vm.StringValue(record.City), false)
						} else {
							vmSetPointVal(v, cd.outKeys[0], vm.StringValue(record.City), false, false)
						}
						if cd.outSlots[1] != noFieldSlot {
							pv.SetSlotValue(cd.outSlots[1], vm.StringValue(record.Region), false)
						} else {
							vmSetPointVal(v, cd.outKeys[1], vm.StringValue(record.Region), false, false)
						}
						if cd.outSlots[2] != noFieldSlot {
							pv.SetSlotValue(cd.outSlots[2], vm.StringValue(record.Country), false)
						} else {
							vmSetPointVal(v, cd.outKeys[2], vm.StringValue(record.Country), false, false)
						}
						if cd.outSlots[3] != noFieldSlot {
							pv.SetSlotValue(cd.outSlots[3], vm.StringValue(record.Isp), false)
						} else {
							vmSetPointVal(v, cd.outKeys[3], vm.StringValue(record.Isp), false, false)
						}
						return 0, nil
					}
				}
				vmSetPointVal(v, cd.outKeys[0], vm.StringValue(record.City), false, false)
				vmSetPointVal(v, cd.outKeys[1], vm.StringValue(record.Region), false, false)
				vmSetPointVal(v, cd.outKeys[2], vm.StringValue(record.Country), false, false)
				vmSetPointVal(v, cd.outKeys[3], vm.StringValue(record.Isp), false, false)
			} else if prefix == "" {
				vmSetPointVal(v, "city", vm.StringValue(record.City), false, false)
				vmSetPointVal(v, "province", vm.StringValue(record.Region), false, false)
				vmSetPointVal(v, "country", vm.StringValue(record.Country), false, false)
				vmSetPointVal(v, "isp", vm.StringValue(record.Isp), false, false)
			} else {
				vmSetPointVal(v, prefix+"city", vm.StringValue(record.City), false, false)
				vmSetPointVal(v, prefix+"province", vm.StringValue(record.Region), false, false)
				vmSetPointVal(v, prefix+"country", vm.StringValue(record.Country), false, false)
				vmSetPointVal(v, prefix+"isp", vm.StringValue(record.Isp), false, false)
			}
			return 0, nil
		},
	}
}

func specUserAgent() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:            "user_agent",
		MinArgs:         1,
		MaxArgs:         2,
		Effects:         vm.EffectReadPoint | vm.EffectWritePoint,
		NoLocalMutation: true,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			normParams, srcIdx, err := normalizeDeprecatedArgsCopy(expr.Param, []string{
				"key", "prefix",
			}, 1)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
			}
			key, err := getKeyName(normParams[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[0].StartPos(), err.Error())
			}
			if normParams[1] != nil {
				switch normParams[1].NodeType {
				case ast.TypeIdentifier, ast.TypeStringLiteral, ast.TypeAttrExpr:
				default:
					return nil, errchain.NewErr(ctx.ScriptName(), normParams[1].StartPos(),
						fmt.Sprintf("expect StringLiteral or Identifier or AttrExpr, got %s", normParams[1].NodeType))
				}
			}
			srcNorm := vmNormKey(key)
			ctx.RecordInputKey(srcNorm)
			cd := &compiledPrefixPointSite{
				srcRawKey: key,
				srcNorm:   srcNorm,
				prefixIdx: srcIdx[1],
			}
			if normParams[1] == nil || normParams[1].NodeType == ast.TypeStringLiteral {
				pfx := ""
				if normParams[1] != nil {
					pfx = normParams[1].StringLiteral().Val
				}
				cd.hasStaticPrefix = true
				cd.staticPrefix = pfx
				cd.outKeys = []string{
					pfx + "isMobile",
					pfx + "isBot",
					pfx + "os",
					pfx + "browser",
					pfx + "browserVer",
					pfx + "engine",
					pfx + "engineVer",
					pfx + "ua",
				}
				for _, k := range cd.outKeys {
					ctx.RecordOutputKey(k)
				}
			}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, _ []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledPrefixPointSite)
			prefix := cd.staticPrefix
			if !cd.hasStaticPrefix && cd.prefixIdx >= 0 {
				pv := args[cd.prefixIdx]
				if pv.Kind != vm.KindString {
					return 0, errchain.NewErr(v.Program().Name, site.ArgStartPos(cd.prefixIdx), "param data type expect string")
				}
				prefix = pv.Str
			}
			cont, ok := vmResolveSlotConv2Str(v, cd.srcRawKey, cd.boundSchema, cd.srcSlot)
			if !ok {
				return 0, nil
			}
			pt, _ := vmHostPoint(v)
			if pt == nil {
				return 0, nil
			}
			parsed := parseUserAgentCached(cont)
			if cd.hasStaticPrefix {
				vals := [8]vm.Value{
					vm.BoolValue(parsed.isMobile),
					vm.BoolValue(parsed.isBot),
					vm.StringValue(parsed.os),
					vm.StringValue(parsed.browser),
					vm.StringValue(parsed.browserVer),
					vm.StringValue(parsed.engine),
					vm.StringValue(parsed.engineVer),
					vm.StringValue(parsed.ua),
				}
				if len(cd.outSlots) == 8 && cd.boundSchema != nil {
					if pv, ok := v.HostPoint().(*ptinput.PointView); ok && pv.Schema() == cd.boundSchema {
						for i, mv := range vals {
							if cd.outSlots[i] != noFieldSlot {
								pv.SetSlotValue(cd.outSlots[i], mv, false)
							} else {
								vmSetPointVal(v, cd.outKeys[i], mv, false, false)
							}
						}
						return 0, nil
					}
				}
				for i, mv := range vals {
					vmSetPointVal(v, cd.outKeys[i], mv, false, false)
				}
			} else if prefix == "" {
				vmSetPointVal(v, "isMobile", vm.BoolValue(parsed.isMobile), false, false)
				vmSetPointVal(v, "isBot", vm.BoolValue(parsed.isBot), false, false)
				vmSetPointVal(v, "os", vm.StringValue(parsed.os), false, false)
				vmSetPointVal(v, "browser", vm.StringValue(parsed.browser), false, false)
				vmSetPointVal(v, "browserVer", vm.StringValue(parsed.browserVer), false, false)
				vmSetPointVal(v, "engine", vm.StringValue(parsed.engine), false, false)
				vmSetPointVal(v, "engineVer", vm.StringValue(parsed.engineVer), false, false)
				vmSetPointVal(v, "ua", vm.StringValue(parsed.ua), false, false)
			} else {
				vmSetPointVal(v, prefix+"isMobile", vm.BoolValue(parsed.isMobile), false, false)
				vmSetPointVal(v, prefix+"isBot", vm.BoolValue(parsed.isBot), false, false)
				vmSetPointVal(v, prefix+"os", vm.StringValue(parsed.os), false, false)
				vmSetPointVal(v, prefix+"browser", vm.StringValue(parsed.browser), false, false)
				vmSetPointVal(v, prefix+"browserVer", vm.StringValue(parsed.browserVer), false, false)
				vmSetPointVal(v, prefix+"engine", vm.StringValue(parsed.engine), false, false)
				vmSetPointVal(v, prefix+"engineVer", vm.StringValue(parsed.engineVer), false, false)
				vmSetPointVal(v, prefix+"ua", vm.StringValue(parsed.ua), false, false)
			}
			return 0, nil
		},
	}
}

func invokePtKvsGet(
	v *vm.VM, site *vm.CallSite, cd *compiledPtKvsSite,
	nameVal, rawVal vm.Value, namePos, rawPos int, dst []vm.Value,
) (int, error) {
	if nameVal.Kind != vm.KindString {
		return 0, errchain.NewErr(v.Program().Name, site.ArgStartPos(namePos), "parameter name: type not match")
	}
	if rawVal.Kind != vm.KindBool {
		return 0, errchain.NewErr(v.Program().Name, site.ArgStartPos(rawPos), "parameter raw: type not match")
	}

	var out vm.Value
	if !rawVal.Bool() && cd.hasStatic && cd.slot != noFieldSlot {
		if pv, ok := v.HostPoint().(*ptinput.PointView); ok && pv.Schema() == cd.boundSchema {
			if val, found := pv.GetSlotValue(cd.slot); found {
				out = val
			} else {
				out = vm.NilValue()
			}
			if len(dst) > 0 {
				dst[0] = out
			}
			return 1, nil
		}
	}

	normKey := vmNormKey(nameVal.Str)
	if rawVal.Bool() {
		pt, _ := vmHostPoint(v)
		if pt == nil {
			out = vm.NilValue()
		} else if val, dt, err := pt.GetRaw(normKey); err != nil {
			out = vm.NilValue()
		} else {
			out = v.Objects.FromAny(val, dt)
		}
	} else {
		if val, ok := vmGetPointVal(v, normKey); ok {
			out = val
		} else {
			out = vm.NilValue()
		}
	}
	if len(dst) > 0 {
		dst[0] = out
	}
	return 1, nil
}

func specPtKvsGet() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "pt_kvs_get",
		MinArgs: 1,
		MaxArgs: 2,
		Effects: vm.EffectReadPoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			argToSlot, dstNodes, err := planNewFuncParams(ctx, expr, FnPtKvsGet.Args)
			if err != nil {
				return nil, err
			}
			cd := &compiledPtKvsSite{
				argToSlot:  argToSlot,
				positional: positionalOnlyParams(expr.Param),
				slot:       noFieldSlot,
			}
			if nameNode := ptKvsFuncArgValueNode(dstNodes[0]); nameNode != nil && nameNode.NodeType == ast.TypeStringLiteral {
				nk := vmNormKey(nameNode.StringLiteral().Val)
				ctx.RecordInputKey(nk)
				cd.staticKey = nk
				cd.hasStatic = true
			}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledPtKvsSite)
			if cd.positional && len(site.ArgNames) == 0 {
				rawVal := vm.BoolValue(false)
				rawPos := -1
				if len(args) > 1 {
					rawVal = args[1]
					rawPos = 1
				}
				return invokePtKvsGet(v, site, cd, args[0], rawVal, 0, rawPos, dst)
			}
			slots := [2]vm.Value{vm.NilValue(), vm.BoolValue(false)}
			slotPos := [2]int{-1, -1}
			for i, arg := range args {
				if site.ArgNames != nil && i < len(site.ArgNames) && site.ArgNames[i] != "" {
					v.SetLocal(site.ArgNames[i], arg)
				}
				slot := cd.argToSlot[i]
				slots[slot] = arg
				slotPos[slot] = i
			}
			return invokePtKvsGet(v, site, cd, slots[0], slots[1], slotPos[0], slotPos[1], dst)
		},
	}
}

func invokePtKvsSet(
	v *vm.VM, site *vm.CallSite, cd *compiledPtKvsSite,
	nameVal, valArg, asTagVal, rawVal vm.Value,
	namePos, valPos, asTagPos, rawPos int, dst []vm.Value,
) (int, error) {
	if nameVal.Kind != vm.KindString {
		return 0, errchain.NewErr(v.Program().Name, site.ArgStartPos(namePos), "parameter name: type not match")
	}
	switch valArg.Kind {
	case vm.KindBool, vm.KindInt, vm.KindFloat, vm.KindString, vm.KindList, vm.KindMap, vm.KindNil, vm.KindUnbound:
	default:
		return 0, errchain.NewErr(v.Program().Name, site.ArgStartPos(valPos), "parameter value: type not match")
	}
	if asTagVal.Kind != vm.KindBool {
		return 0, errchain.NewErr(v.Program().Name, site.ArgStartPos(asTagPos), "parameter as_tag: type not match")
	}
	if rawVal.Kind != vm.KindBool {
		return 0, errchain.NewErr(v.Program().Name, site.ArgStartPos(rawPos), "parameter raw: type not match")
	}

	if !rawVal.Bool() && cd.hasStatic && cd.slot != noFieldSlot &&
		valArg.Kind != vm.KindList && valArg.Kind != vm.KindMap {
		if pv, ok := v.HostPoint().(*ptinput.PointView); ok && pv.Schema() == cd.boundSchema {
			pv.SetSlotValue(cd.slot, valArg, asTagVal.Bool())
			if len(dst) > 0 {
				dst[0].SetBool(true)
			}
			return 1, nil
		}
	}

	// pt_kvs_set uses literal name (does NOT map "_" -> "message")!
	ok := vmSetPointVal(v, nameVal.Str, valArg, asTagVal.Bool(), rawVal.Bool())
	if len(dst) > 0 {
		dst[0].SetBool(ok)
	}
	return 1, nil
}

func specPtKvsSet() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "pt_kvs_set",
		MinArgs: 2,
		MaxArgs: 4,
		Effects: vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			argToSlot, dstNodes, err := planNewFuncParams(ctx, expr, FnPtKvsSet.Args)
			if err != nil {
				return nil, err
			}
			cd := &compiledPtKvsSite{
				argToSlot:  argToSlot,
				positional: positionalOnlyParams(expr.Param),
				slot:       noFieldSlot,
			}
			if nameNode := ptKvsFuncArgValueNode(dstNodes[0]); nameNode != nil && nameNode.NodeType == ast.TypeStringLiteral {
				k := nameNode.StringLiteral().Val
				// pt_kvs_set("_", ...) writes literal "_" (NOT "message"), so only
				// project non-"_" static keys into OutputKeys / FieldSchema.
				if k != "_" {
					ctx.RecordOutputKey(k)
					cd.staticKey = k
					cd.hasStatic = true
				}
			}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledPtKvsSite)
			if cd.positional && len(site.ArgNames) == 0 {
				asTagVal := vm.BoolValue(false)
				rawVal := vm.BoolValue(false)
				asTagPos, rawPos := -1, -1
				if len(args) > 2 {
					asTagVal = args[2]
					asTagPos = 2
				}
				if len(args) > 3 {
					rawVal = args[3]
					rawPos = 3
				}
				return invokePtKvsSet(v, site, cd, args[0], args[1], asTagVal, rawVal, 0, 1, asTagPos, rawPos, dst)
			}
			slots := [4]vm.Value{vm.NilValue(), vm.NilValue(), vm.BoolValue(false), vm.BoolValue(false)}
			slotPos := [4]int{-1, -1, -1, -1}
			for i, arg := range args {
				if site.ArgNames != nil && i < len(site.ArgNames) && site.ArgNames[i] != "" {
					v.SetLocal(site.ArgNames[i], arg)
				}
				slot := cd.argToSlot[i]
				slots[slot] = arg
				slotPos[slot] = i
			}
			return invokePtKvsSet(v, site, cd, slots[0], slots[1], slots[2], slots[3], slotPos[0], slotPos[1], slotPos[2], slotPos[3], dst)
		},
	}
}

func specPtKvsDel() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "pt_kvs_del",
		MinArgs: 1,
		MaxArgs: 1,
		Effects: vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			argToSlot, dstNodes, err := planNewFuncParams(ctx, expr, FnPtKvsDel.Args)
			if err != nil {
				return nil, err
			}
			cd := &compiledPtKvsSite{argToSlot: argToSlot, slot: noFieldSlot}
			if nameNode := ptKvsFuncArgValueNode(dstNodes[0]); nameNode != nil && nameNode.NodeType == ast.TypeStringLiteral {
				nk := vmNormKey(nameNode.StringLiteral().Val)
				ctx.RecordOutputKey(nk)
				cd.staticKey = nk
				cd.hasStatic = true
			}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, _ []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledPtKvsSite)
			if site.ArgNames != nil && len(site.ArgNames) > 0 && site.ArgNames[0] != "" {
				v.SetLocal(site.ArgNames[0], args[0])
			}
			if args[0].Kind != vm.KindString {
				return 0, errchain.NewErr(v.Program().Name, site.ArgStartPos(0), "parameter name: type not match")
			}
			if cd.hasStatic && cd.slot != noFieldSlot {
				if pv, ok := v.HostPoint().(*ptinput.PointView); ok && pv.Schema() == cd.boundSchema {
					pv.DeleteSlot(cd.slot)
					return 0, nil
				}
			}
			// pt_kvs_del maps "_" -> "message" (matching deletePtKey).
			vmDeletePointKey(v, vmNormKey(args[0].Str))
			return 0, nil
		},
	}
}

func specNullIf() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "nullif",
		MinArgs: 2,
		MaxArgs: 2,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 2 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expected 2 args", expr.Name))
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			target := vm.NilValue()
			switch expr.Param[1].NodeType {
			case ast.TypeStringLiteral:
				target = vm.StringValue(expr.Param[1].StringLiteral().Val)
			case ast.TypeFloatLiteral:
				target = vm.FloatValue(expr.Param[1].FloatLiteral().Val)
			case ast.TypeIntegerLiteral:
				target = vm.IntValue(expr.Param[1].IntegerLiteral().Val)
			case ast.TypeBoolLiteral:
				target = vm.BoolValue(expr.Param[1].BoolLiteral().Val)
			case ast.TypeNilLiteral:
				target = vm.NilValue()
			}
			norm := vmNormKey(key)
			ctx.RecordInputKey(norm)
			ctx.RecordOutputKey(norm)
			cd := &compiledNullIfSite{rawKey: key, normKey: norm, target: target}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledNullIfSite)
			curVal, ok := vmResolveSlot(v, cd.rawKey, cd.boundSchema, cd.slot)
			if !ok {
				return 0, nil
			}
			if v.Objects.StrictEqual(curVal, cd.target) {
				vmDeleteSlot(v, cd.normKey, cd.boundSchema, cd.slot)
			}
			return 0, nil
		},
	}
}

func specGroupBetween() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "group_between",
		MinArgs: 3,
		MaxArgs: 4,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) < 3 || len(expr.Param) > 4 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func `%s' expected 3 or 4 args", expr.Name))
			}
			srcKey, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			dstKey := srcKey
			if len(expr.Param) == 4 {
				dstKey, err = getKeyName(expr.Param[3])
				if err != nil {
					return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[3].StartPos(), err.Error())
				}
			}
			var set []*ast.Node
			if expr.Param[1].NodeType == ast.TypeListLiteral {
				set = expr.Param[1].ListLiteral().List
			}
			if len(set) != 2 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
					fmt.Sprintf("param between range value `%v' is not expected", set))
			}
			var start, end float64
			switch set[0].NodeType {
			case ast.TypeFloatLiteral:
				start = set[0].FloatLiteral().Val
			case ast.TypeIntegerLiteral:
				start = float64(set[0].IntegerLiteral().Val)
			default:
				return nil, errchain.NewErr(ctx.ScriptName(), set[0].StartPos(),
					fmt.Sprintf("range value `%v' is not expected", set))
			}
			switch set[1].NodeType {
			case ast.TypeFloatLiteral:
				end = set[1].FloatLiteral().Val
			case ast.TypeIntegerLiteral:
				end = float64(set[1].IntegerLiteral().Val)
			default:
				return nil, errchain.NewErr(ctx.ScriptName(), set[1].StartPos(),
					fmt.Sprintf("range value `%v' is not expected", set))
			}
			if start > end {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("range value start %v must le end %v", start, end))
			}

			cd := &compiledGroupBetweenSite{
				srcRawKey: srcKey,
				dstNorm:   vmNormKey(dstKey),
				start:     start,
				end:       end,
			}
			switch expr.Param[2].NodeType {
			case ast.TypeFloatLiteral:
				cd.val = vm.FloatValue(expr.Param[2].FloatLiteral().Val)
			case ast.TypeIntegerLiteral:
				cd.val = vm.IntValue(expr.Param[2].IntegerLiteral().Val)
			case ast.TypeStringLiteral:
				cd.val = vm.StringValue(expr.Param[2].StringLiteral().Val)
			case ast.TypeBoolLiteral:
				cd.val = vm.BoolValue(expr.Param[2].BoolLiteral().Val)
			default:
				cd.badVal = true
			}

			ctx.RecordInputKey(vmNormKey(srcKey))
			ctx.RecordOutputKey(cd.dstNorm)
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledGroupBetweenSite)
			curVal, ok := vmResolveSlot(v, cd.srcRawKey, cd.boundSchema, cd.srcSlot)
			if !ok {
				return 0, nil
			}
			num := vmValueToFloat64(curVal)
			if num >= cd.start && num <= cd.end {
				if cd.badVal {
					return 0, errchain.NewErr(v.Program().Name, site.Pos, "unsupported group type")
				}
				vmSetSlotVal(v, cd.dstNorm, cd.boundSchema, cd.dstSlot, cd.val, false)
			}
			return 0, nil
		},
	}
}

func specGroupIn() vm.FunctionSpec {
	legacyFallback := vm.NewLegacyV1FunctionSpec("group_in", GroupInChecking, GroupIn, vm.EffectReadPoint|vm.EffectWritePoint)
	return vm.FunctionSpec{
		Name:    "group_in",
		MinArgs: 3,
		MaxArgs: 4,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) < 3 || len(expr.Param) > 4 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expected 3 or 4 args", expr.Name))
			}
			srcKey, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			dstKey := srcKey
			if len(expr.Param) == 4 {
				switch expr.Param[3].NodeType {
				case ast.TypeAttrExpr, ast.TypeStringLiteral, ast.TypeIdentifier:
					dstKey, err = getKeyName(expr.Param[3])
					if err != nil {
						return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[3].StartPos(), err.Error())
					}
				default:
					return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[3].StartPos(),
						fmt.Sprintf("param new-key expect AttrExpr, StringLiteral or Identifier, got %s",
							expr.Param[3].NodeType))
				}
			}

			cd := &compiledGroupInSite{
				srcRawKey:      srcKey,
				dstNorm:        vmNormKey(dstKey),
				fallbackLegacy: legacyFallback.RawInvoke,
			}

			switch expr.Param[1].NodeType {
			case ast.TypeIdentifier:
				cd.setIsVar = true
				cd.setVarName = expr.Param[1].Identifier().Name
				ctx.RecordInputKey(vmNormKey(cd.setVarName))
			case ast.TypeListLiteral:
				elems := expr.Param[1].ListLiteral().List
				allStatic := true
				staticSet := make([]vm.Value, 0, len(elems))
				for _, elem := range elems {
					switch elem.NodeType {
					case ast.TypeStringLiteral:
						staticSet = append(staticSet, vm.StringValue(elem.StringLiteral().Val))
					case ast.TypeIntegerLiteral:
						staticSet = append(staticSet, vm.IntValue(elem.IntegerLiteral().Val))
					case ast.TypeFloatLiteral:
						staticSet = append(staticSet, vm.FloatValue(elem.FloatLiteral().Val))
					case ast.TypeBoolLiteral:
						staticSet = append(staticSet, vm.BoolValue(elem.BoolLiteral().Val))
					case ast.TypeNilLiteral:
						staticSet = append(staticSet, vm.NilValue())
					default:
						allStatic = false
					}
				}
				if allStatic {
					cd.staticSet = staticSet
					cd.hasStaticSet = true
				}
			}

			switch expr.Param[2].NodeType {
			case ast.TypeIntegerLiteral:
				cd.val = vm.IntValue(expr.Param[2].IntegerLiteral().Val)
				cd.hasVal = true
			case ast.TypeFloatLiteral:
				cd.val = vm.FloatValue(expr.Param[2].FloatLiteral().Val)
				cd.hasVal = true
			case ast.TypeStringLiteral:
				cd.val = vm.StringValue(expr.Param[2].StringLiteral().Val)
				cd.hasVal = true
			case ast.TypeBoolLiteral:
				cd.val = vm.BoolValue(expr.Param[2].BoolLiteral().Val)
				cd.hasVal = true
			}

			ctx.RecordInputKey(vmNormKey(srcKey))
			ctx.RecordOutputKey(cd.dstNorm)
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledGroupInSite)
			curVal, ok := vmResolveSlot(v, cd.srcRawKey, cd.boundSchema, cd.srcSlot)
			if !ok {
				return 0, nil
			}
			var setSlice []vm.Value
			if cd.hasStaticSet {
				setSlice = cd.staticSet
			} else if cd.setIsVar {
				if sv, exists := v.ResolveKey(cd.setVarName); exists && sv.Kind == vm.KindList {
					if list, ok := v.Objects.ListReadOnly(sv); ok {
						setSlice = list
					}
				}
			} else if site.RawExpr != nil && len(site.RawExpr.Param) > 1 && site.RawExpr.Param[1].NodeType == ast.TypeListLiteral {
				return cd.fallbackLegacy(v, site)
			}

			matched := false
			for i := range setSlice {
				if v.Objects.StrictEqual(curVal, setSlice[i]) {
					matched = true
					break
				}
			}
			if matched && cd.hasVal {
				vmSetSlotVal(v, cd.dstNorm, cd.boundSchema, cd.dstSlot, cd.val, false)
			}
			return 0, nil
		},
	}
}

func specDurationPrecision() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "duration_precision",
		MinArgs: 0,
		MaxArgs: vm.VariadicArgs, // DurationPrecisionChecking accepts any and checks at runtime
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) >= 1 {
				if key, err := getKeyName(expr.Param[0]); err == nil {
					norm := vmNormKey(key)
					ctx.RecordInputKey(norm)
					ctx.RecordOutputKey(norm)
				}
			}
			return nil, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			expr := site.RawExpr
			if expr == nil || len(expr.Param) != 3 {
				return 0, errchain.NewErr(v.Program().Name, site.Pos,
					fmt.Sprintf("func `%s' expected 3 args", site.Name))
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return 0, errchain.NewErr(v.Program().Name, expr.Param[0].StartPos(), err.Error())
			}
			val, ok := v.ResolveKey(key)
			if !ok {
				return 0, errchain.NewErr(v.Program().Name, expr.Param[0].StartPos(), "key not found")
			}
			if val.Kind != vm.KindInt {
				return 0, errchain.NewErr(v.Program().Name, expr.Param[0].StartPos(), "param value type expect int")
			}
			tValue := val.Int()
			var oldNew [2]int
			for i := 1; i < 3; i++ {
				if expr.Param[i].NodeType != ast.TypeStringLiteral {
					return 0, errchain.NewErr(v.Program().Name, expr.Param[i].StartPos(),
						fmt.Sprintf("param key expect Identifier or AttrExpr, got `%s'",
							reflect.TypeOf(expr.Param[i]).String()))
				}
				p, err := precision(expr.Param[i].StringLiteral().Val)
				if err != nil {
					return 0, nil
				}
				oldNew[i-1] = p
			}
			delta := oldNew[1] - oldNew[0]
			if delta < 0 {
				for i := 0; i < -delta; i++ {
					tValue /= 10
				}
			} else if delta > 0 {
				for i := 0; i < delta; i++ {
					tValue *= 10
				}
			}
			vmSetPointVal(v, vmNormKey(key), vm.IntValue(tValue), false, false)
			return 0, nil
		},
	}
}
