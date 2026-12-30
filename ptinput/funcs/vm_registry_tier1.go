// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package funcs

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/GuanceCloud/platypus/pkg/vm"
	timefmt "github.com/itchyny/timefmt-go"
	conv "github.com/spf13/cast"
	"github.com/tidwall/gjson"
)

// --- Compiled CallSite ConstData structs for promoted Tier 1 builtins ---

type compiledJSONAllSite struct {
	srcRawKey        string
	srcNorm          string
	includeKeys      map[string]struct{}
	includeStatic    bool
	includeProvided  bool
	includeIdx       int
	keyPatterns      []*regexp.Regexp
	patternsStatic   bool
	patternsProvided bool
	patternsIdx      int
	boundSchema      *ptinput.FieldSchema
	srcSlot          ptinput.FieldSlot
}

type compiledKVSplitSite struct {
	srcRawKey     string
	srcNorm       string
	fieldSplit    *regexp.Regexp
	fieldLit      string
	fieldIsLit    bool
	fieldAnchored bool
	valueSplit    *regexp.Regexp
	valueLit      string
	valueIsLit    bool
	trimKey       string
	trimValue     string
	prefix        string
	includeKeys   map[string]struct{}
	includeStatic bool
	includeIdx    int
	boundSchema   *ptinput.FieldSchema
	srcSlot       ptinput.FieldSlot
}

type compiledStrfmtSite struct {
	rawKey      string
	normKey     string
	fmts        string
	boundSchema *ptinput.FieldSchema
	slot        ptinput.FieldSlot
}

type compiledURLParseSite struct {
	srcRawKey       string
	srcNorm         string
	prefixIdx       int
	staticPrefix    string
	hasStaticPrefix bool
	staticKeys      [5]string // scheme, host, port, path, params (pre-prefixed)
	boundSchema     *ptinput.FieldSchema
	srcSlot         ptinput.FieldSlot
}

type deleteIndexKind uint8

const (
	deleteIdxStr deleteIndexKind = iota
	deleteIdxInt
	deleteIdxIdent
)

type deleteIndexStep struct {
	kind  deleteIndexKind
	sVal  string
	iVal  int64
	ident string
}

type compiledDeleteSite struct {
	objName        string
	keyDel         string
	isIndex        bool
	steps          []deleteIndexStep
	useFallback    bool
	fallbackLegacy vm.RawBuiltinFunc
}

type compiledParseDateSite struct {
	rawKey      string
	normKey     string
	fieldIdx    [10]int // yy, MM, dd, hh, mm, ss, ms, us, ns, zone
	boundSchema *ptinput.FieldSchema
	slot        ptinput.FieldSlot
}

type compiledPairIdxSite struct {
	idx0 int
	idx1 int
}

type compiledDateTimeSite struct {
	rawKey      string
	normKey     string
	scale       int64
	fmts        string
	innerLayout string
	isInner     bool
	tz          string
	loc         *time.Location
	tzErr       error
	boundSchema *ptinput.FieldSchema
	slot        ptinput.FieldSlot
}

type setMeasArgKind uint8

const (
	setMeasLit setMeasArgKind = iota
	setMeasIdent
	setMeasAttr
)

type compiledSetMeasurementSite struct {
	rawKey      string
	normKey     string
	kind        setMeasArgKind
	del         bool
	boundSchema *ptinput.FieldSchema
	slot        ptinput.FieldSlot
}

type compiledPtKvsSetMapSite struct {
	argToSlot      []int
	exactKeys      map[string]struct{}
	exactKeyList   []string
	filterExact    bool
	exactStatic    bool
	patterns       []*regexp.Regexp
	filterPatterns bool
	patternsStatic bool
}

type compiledCoverSite struct {
	rawKey      string
	normKey     string
	start       int
	end         int
	boundSchema *ptinput.FieldSchema
	slot        ptinput.FieldSlot
}

func vmArgPos(site *vm.CallSite, idx int) token.LnColPos {
	return site.ArgStartPos(idx)
}

func vmValueToConvInt64(v *vm.VM, val vm.Value) int64 {
	switch val.Kind {
	case vm.KindInt:
		return val.Int()
	case vm.KindFloat:
		return int64(val.Float())
	case vm.KindBool:
		if val.Bool() {
			return 1
		}
		return 0
	case vm.KindString:
		s := val.Str
		if len(s) > 0 && s[0] >= '1' && s[0] <= '9' {
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				return n
			}
		}
		return conv.ToInt64(s)
	case vm.KindNil, vm.KindUnbound:
		return 0
	default:
		goVal, _ := v.Objects.ToAny(val)
		return conv.ToInt64(goVal)
	}
}

func parseJSONAllRawScalarVM(valRaw string) (vm.Value, bool) {
	if len(valRaw) == 0 {
		return vm.Value{}, false
	}
	switch valRaw[0] {
	case '{', '[', 'n':
		return vm.Value{}, false
	case '"':
		if len(valRaw) >= 2 && strings.IndexByte(valRaw, '\\') < 0 {
			return vm.StringValue(valRaw[1 : len(valRaw)-1]), true
		}
		return vm.StringValue(gjson.Parse(valRaw).Str), true
	case 't':
		return vm.BoolValue(true), true
	case 'f':
		return vm.BoolValue(false), true
	default:
		if f, err := strconv.ParseFloat(valRaw, 64); err == nil {
			return vm.FloatValue(f), true
		}
		return vm.FloatValue(gjson.Parse(valRaw).Float()), true
	}
}

func walkRawJSONAllVM(v *vm.VM, raw string, includeKeys map[string]struct{}, keyPatterns []*regexp.Regexp) {
	i := skipJSONWS(raw, 0)
	if i >= len(raw) {
		return
	}
	pt, fpt := vmHostPoint(v)
	if pt == nil {
		return
	}

	setScalar := func(path string, mv vm.Value) {
		k := vmNormKey(path)
		if fpt != nil {
			fpt.SetVMValue(k, mv, false)
			return
		}
		goVal, dt := vmScalarToAny(mv)
		pt.Set(k, goVal, dt)
	}

	matchKey := func(path string) bool {
		if _, ok := includeKeys[path]; ok {
			return true
		}
		for _, p := range keyPatterns {
			if p.MatchString(path) {
				return true
			}
		}
		return false
	}

	switch raw[i] {
	case '{':
		i = skipJSONWS(raw, i+1)
		if i >= len(raw) || raw[i] == '}' {
			return
		}
		for i < len(raw) {
			if raw[i] != '"' {
				return
			}
			kStart := i + 1
			kEndQuote, hasEsc, ok := skipJSONString(raw, i)
			if !ok {
				return
			}
			kEnd := kEndQuote - 1

			var path string
			if !hasEsc {
				path = raw[kStart:kEnd]
			} else {
				path = gjson.Parse(raw[i:kEndQuote]).Str
			}

			i = skipJSONWS(raw, kEndQuote)
			if i >= len(raw) || raw[i] != ':' {
				return
			}
			i = skipJSONWS(raw, i+1)
			vStart := i
			vEnd, ok := skipJSONValue(raw, vStart)
			if !ok {
				return
			}

			if path != "" && matchKey(path) {
				if mv, ok := parseJSONAllRawScalarVM(raw[vStart:vEnd]); ok {
					setScalar(path, mv)
				}
			}

			i = skipJSONWS(raw, vEnd)
			if i >= len(raw) || raw[i] == '}' {
				return
			}
			if raw[i] != ',' {
				return
			}
			i = skipJSONWS(raw, i+1)
		}
	case '[':
		i = skipJSONWS(raw, i+1)
		if i >= len(raw) || raw[i] == ']' {
			return
		}
		idx := 0
		for i < len(raw) {
			vStart := i
			vEnd, ok := skipJSONValue(raw, vStart)
			if !ok {
				return
			}

			path := jsonAllArrayIndex(idx)
			if matchKey(path) {
				if mv, ok := parseJSONAllRawScalarVM(raw[vStart:vEnd]); ok {
					setScalar(path, mv)
				}
			}
			idx++

			i = skipJSONWS(raw, vEnd)
			if i >= len(raw) || raw[i] == ']' {
				return
			}
			if raw[i] != ',' {
				return
			}
			i = skipJSONWS(raw, i+1)
		}
	}
}

// --- 26 Promoted Tier 1 Builtin Specs ---

func specJSONAll() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:            "json_all",
		MinArgs:         1,
		MaxArgs:         3,
		Effects:         vm.EffectReadPoint | vm.EffectWritePoint,
		NoLocalMutation: true,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			normParams, srcIdx, err := normalizeDeprecatedArgsCopy(expr.Param, []string{
				"input", "include_keys", "key_patterns",
			}, 1)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
			}
			srcKey, err := getKeyName(normParams[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[0].StartPos(), err.Error())
			}
			includeKeys, includeStatic, includeProvided, err := staticJSONAllIncludeKeys(normParams[1])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[1].StartPos(), err.Error())
			}
			keyPatterns, patternsStatic, patternsProvided, err := staticJSONAllKeyPatterns(normParams[2])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[2].StartPos(), err.Error())
			}

			srcNorm := vmNormKey(srcKey)
			ctx.RecordInputKey(srcNorm)
			if includeStatic && includeProvided {
				for k := range includeKeys {
					if k != "" {
						ctx.RecordOutputKey(vmNormKey(k))
					}
				}
			}

			cd := &compiledJSONAllSite{
				srcRawKey:        srcKey,
				srcNorm:          srcNorm,
				includeKeys:      includeKeys,
				includeStatic:    includeStatic,
				includeProvided:  includeProvided,
				includeIdx:       srcIdx[1],
				keyPatterns:      keyPatterns,
				patternsStatic:   patternsStatic,
				patternsProvided: patternsProvided,
				patternsIdx:      srcIdx[2],
			}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, _ []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledJSONAllSite)

			includeKeys := cd.includeKeys
			includeProvided := cd.includeProvided
			if !cd.includeStatic && cd.includeIdx >= 0 && cd.includeIdx < len(args) {
				arg := args[cd.includeIdx]
				switch arg.Kind {
				case vm.KindNil, vm.KindUnbound:
					includeKeys = nil
					includeProvided = false
				case vm.KindList:
					list, _ := v.Objects.ListReadOnly(arg)
					includeKeys = make(map[string]struct{}, len(list))
					for _, elem := range list {
						if elem.Kind != vm.KindString {
							return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.includeIdx), "param include_keys element expect string")
						}
						includeKeys[elem.Str] = struct{}{}
					}
					includeProvided = true
				default:
					return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.includeIdx), "param include_keys expect list")
				}
			}

			keyPatterns := cd.keyPatterns
			patternsProvided := cd.patternsProvided
			if !cd.patternsStatic && cd.patternsIdx >= 0 && cd.patternsIdx < len(args) {
				arg := args[cd.patternsIdx]
				switch arg.Kind {
				case vm.KindNil, vm.KindUnbound:
					keyPatterns = nil
					patternsProvided = false
				case vm.KindList:
					list, _ := v.Objects.ListReadOnly(arg)
					if len(list) > maxWildcardPatternCount {
						return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.patternsIdx),
							fmt.Sprintf("key_patterns count %d exceeds max %d", len(list), maxWildcardPatternCount))
					}
					keyPatterns = make([]*regexp.Regexp, 0, len(list))
					for _, elem := range list {
						if elem.Kind != vm.KindString {
							return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.patternsIdx), "param key_patterns element expect string")
						}
						re, err := compileWildcardPatternCached(elem.Str)
						if err != nil {
							return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.patternsIdx), err.Error())
						}
						keyPatterns = append(keyPatterns, re)
					}
					patternsProvided = true
				default:
					return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.patternsIdx), "param key_patterns expect list")
				}
			}

			if (!includeProvided && !patternsProvided) || (len(includeKeys) == 0 && len(keyPatterns) == 0) {
				return 0, nil
			}

			cont, ok := vmResolveSlotConv2Str(v, cd.srcRawKey, cd.boundSchema, cd.srcSlot)
			if !ok {
				return 0, nil
			}
			pv, _ := v.HostPoint().(*ptinput.PointView)
			if pv == nil || !pv.IsValidJSONCached(cont) {
				if !safeJSONValid(cont) {
					return 0, nil
				}
				if pv != nil {
					pv.CacheValidJSON(cont)
				}
			}

			walkRawJSONAllVM(v, cont, includeKeys, keyPatterns)
			return 0, nil
		},
	}
}

func specKVSplit() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:            "kv_split",
		MinArgs:         1,
		MaxArgs:         7,
		Effects:         vm.EffectReadPoint | vm.EffectWritePoint,
		NoLocalMutation: true,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			normParams, srcIdx, err := normalizeDeprecatedArgsCopy(expr.Param, []string{
				"key", "field_split_pattern", "value_split_pattern",
				"trim_key", "trim_value", "include_keys", "prefix",
			}, 1)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
			}
			srcKey, err := getKeyName(normParams[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[0].StartPos(), err.Error())
			}

			cd := &compiledKVSplitSite{
				srcRawKey:  srcKey,
				srcNorm:    vmNormKey(srcKey),
				fieldSplit: _defaultFieldSplitPattern,
				fieldLit:   " ",
				fieldIsLit: true,
				valueSplit: _defaultValueSplitPattern,
				valueLit:   "=",
				valueIsLit: true,
				includeIdx: srcIdx[5],
			}

			if normParams[1] != nil {
				if normParams[1].NodeType != ast.TypeStringLiteral {
					return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
						fmt.Sprintf("param field_split_pattern expect StringLiteral, got %s", normParams[1].NodeType))
				}
				p := normParams[1].StringLiteral().Val
				re, err := _regexpCache.getOrCompile(p)
				if err != nil {
					return nil, errchain.NewErr(ctx.ScriptName(), normParams[1].StartPos(), err.Error())
				}
				cd.fieldSplit = re
				if lit, ok := extractLiteralPattern(p); ok {
					cd.fieldLit = lit
					cd.fieldIsLit = true
					cd.fieldAnchored = false
				} else {
					cd.fieldLit = ""
					cd.fieldIsLit = false
					cd.fieldAnchored = regexpHasStartAnchor(re)
				}
			}

			if normParams[2] != nil {
				if normParams[2].NodeType != ast.TypeStringLiteral {
					return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
						fmt.Sprintf("param value_split_pattern expect StringLiteral, got %s", normParams[2].NodeType))
				}
				p := normParams[2].StringLiteral().Val
				re, err := _regexpCache.getOrCompile(p)
				if err != nil {
					return nil, errchain.NewErr(ctx.ScriptName(), normParams[2].StartPos(), err.Error())
				}
				cd.valueSplit = re
				if lit, ok := extractLiteralPattern(p); ok {
					cd.valueLit = lit
					cd.valueIsLit = true
				} else {
					cd.valueLit = ""
					cd.valueIsLit = false
				}
			}

			if normParams[3] != nil {
				if normParams[3].NodeType != ast.TypeStringLiteral {
					return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
						fmt.Sprintf("param trim_key expect StringLiteral, got %s", normParams[3].NodeType))
				}
				cd.trimKey = normParams[3].StringLiteral().Val
			}

			if normParams[4] != nil {
				if normParams[4].NodeType != ast.TypeStringLiteral {
					return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
						fmt.Sprintf("param trim_value expect StringLiteral, got %s", normParams[4].NodeType))
				}
				cd.trimValue = normParams[4].StringLiteral().Val
			}

			if normParams[5] != nil {
				switch normParams[5].NodeType {
				case ast.TypeListLiteral, ast.TypeIdentifier:
				default:
					return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
						fmt.Sprintf("param include_keys expect ListInitExpr or Identifier, got %s", normParams[5].NodeType))
				}
			}
			cd.includeKeys, cd.includeStatic = staticKVIncludeKeys(normParams[5])

			if normParams[6] != nil {
				if normParams[6].NodeType != ast.TypeStringLiteral {
					return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
						fmt.Sprintf("param prefix expect StringLiteral, got %s", normParams[6].NodeType))
				}
				cd.prefix = normParams[6].StringLiteral().Val
			}

			ctx.RecordInputKey(cd.srcNorm)
			if cd.includeStatic {
				for k := range cd.includeKeys {
					if k != "" {
						ctx.RecordOutputKey(vmNormKey(cd.prefix + k))
					}
				}
			}

			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledKVSplitSite)
			includeSet := cd.includeKeys
			if !cd.includeStatic && cd.includeIdx >= 0 && cd.includeIdx < len(args) {
				arg := args[cd.includeIdx]
				if arg.Kind == vm.KindList {
					if list, ok := v.Objects.ListReadOnly(arg); ok && len(list) > 0 {
						includeSet = make(map[string]struct{}, len(list))
						for _, elem := range list {
							if elem.Kind == vm.KindString {
								includeSet[elem.Str] = struct{}{}
							}
						}
					}
				}
			}

			if len(includeSet) == 0 {
				if len(dst) > 0 {
					dst[0].SetBool(false)
				}
				return 1, nil
			}

			val, ok := vmResolveSlotConv2Str(v, cd.srcRawKey, cd.boundSchema, cd.srcSlot)
			if !ok || val == "" {
				if len(dst) > 0 {
					dst[0].SetBool(false)
				}
				return 1, nil
			}

			pt, fpt := vmHostPoint(v)
			if pt == nil {
				if len(dst) > 0 {
					dst[0].SetBool(false)
				}
				return 1, nil
			}

			emit := func(k, vStr string) {
				if fpt != nil {
					fpt.SetVMValue(k, vm.StringValue(vStr), false)
					return
				}
				pt.Set(k, vStr, ast.String)
			}
			matched, errSplit := kvSplitStream(val, includeSet,
				cd.fieldLit, cd.fieldIsLit, cd.fieldAnchored, cd.fieldSplit,
				cd.valueLit, cd.valueIsLit, cd.valueSplit,
				cd.trimKey, cd.trimValue, cd.prefix,
				emit,
			)
			if errSplit != nil {
				return 0, errchain.NewErr(v.Program().Name, site.Pos, errSplit.Error())
			}
			if len(dst) > 0 {
				dst[0].SetBool(matched)
			}
			return 1, nil
		},
	}
}

func specLoadJSON() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "load_json",
		MinArgs: 1,
		MaxArgs: 1,
		Effects: vm.EffectPure,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expects 1 arg", expr.Name))
			}
			return nil, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			if site.ArgNames != nil && len(site.ArgNames) > 0 && site.ArgNames[0] != "" {
				v.SetLocal(site.ArgNames[0], args[0])
			}
			if args[0].Kind != vm.KindString {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, 0), "param data type expect string")
			}

			jsonStr := strings.TrimSpace(args[0].Str)
			if jsonStr == "" {
				if len(dst) > 0 {
					dst[0].SetNil()
				}
				return 1, nil
			}
			if len(jsonStr) > maxJSONInputBytes {
				return 0, errchain.NewErr(v.Program().Name, site.Pos,
					fmt.Sprintf("load_json input exceeds max size %d bytes", maxJSONInputBytes))
			}

			parsed, maxSeen, depthExceeded, ok := parseStrictJSONToVMWithDepth(&v.Objects, jsonStr, maxJSONNestingDepth)
			if depthExceeded {
				return 0, errchain.NewErr(v.Program().Name, site.Pos,
					fmt.Sprintf("load_json input exceeds max nesting depth %d", maxJSONNestingDepth))
			}
			if !ok {
				if len(dst) > 0 {
					dst[0].SetNil()
				}
				return 1, nil
			}
			if pv, _ := v.HostPoint().(*ptinput.PointView); pv != nil && len(jsonStr) == len(args[0].Str) {
				pv.CacheValidJSON(jsonStr)
				pv.CacheJSONDepth(jsonStr, maxSeen, true)
			}
			if len(dst) > 0 {
				dst[0] = parsed
			}
			return 1, nil
		},
	}
}

func specStrfmt() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "strfmt",
		MinArgs: 2,
		MaxArgs: vm.VariadicArgs,
		Effects: vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) < 2 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func `%s' expects more than 2 args", expr.Name))
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			if expr.Param[1].NodeType != ast.TypeStringLiteral {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
					fmt.Sprintf("param fmt expects StringLiteral, got `%s'", expr.Param[1].NodeType))
			}
			norm := vmNormKey(key)
			ctx.RecordOutputKey(norm)
			cd := &compiledStrfmtSite{
				rawKey:  key,
				normKey: norm,
				fmts:    expr.Param[1].StringLiteral().Val,
			}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, _ []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledStrfmtSite)
			nFmtArgs := len(args) - 2
			if nFmtArgs < 0 {
				nFmtArgs = 0
			}
			var stackBuf [6]any
			var fmtArgs []any
			if nFmtArgs <= len(stackBuf) {
				fmtArgs = stackBuf[:nFmtArgs]
			} else {
				fmtArgs = make([]any, nFmtArgs)
			}
			for i := 0; i < nFmtArgs; i++ {
				argIdx := i + 2
				if site.ArgNames != nil && argIdx < len(site.ArgNames) && site.ArgNames[argIdx] != "" {
					v.SetLocal(site.ArgNames[argIdx], args[argIdx])
				}
				a := args[argIdx]
				if a.Kind == vm.KindList || a.Kind == vm.KindMap {
					fmtArgs[i], _ = v.Objects.ToAny(a)
				} else {
					fmtArgs[i], _ = vmScalarToAny(a)
				}
			}

			out, err := safeSprintf(cd.fmts, fmtArgs)
			if err != nil {
				return 0, errchain.NewErr(v.Program().Name, site.Pos, err.Error())
			}
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.StringValue(out), false)
			return 0, nil
		},
	}
}

func specURLParse() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:            "url_parse",
		MinArgs:         1,
		MaxArgs:         2,
		Effects:         vm.EffectReadPoint,
		NoLocalMutation: true,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			normParams, srcIdx, err := normalizeDeprecatedArgsCopy(expr.Param, []string{
				"key", "prefix",
			}, 1)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
			}
			if normParams[0].NodeType != ast.TypeIdentifier && normParams[0].NodeType != ast.TypeAttrExpr {
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[0].StartPos(),
					fmt.Sprintf("expect Identifier or AttrExpr, got %s", normParams[0].NodeType))
			}
			srcKey, err := getKeyName(normParams[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[0].StartPos(), err.Error())
			}
			var (
				staticPrefix    string
				hasStaticPrefix bool
			)
			if normParams[1] == nil {
				hasStaticPrefix = true
			} else {
				switch normParams[1].NodeType {
				case ast.TypeStringLiteral:
					staticPrefix = normParams[1].StringLiteral().Val
					hasStaticPrefix = true
				case ast.TypeIdentifier, ast.TypeAttrExpr:
				default:
					return nil, errchain.NewErr(ctx.ScriptName(), normParams[1].StartPos(),
						fmt.Sprintf("expect StringLiteral or Identifier or AttrExpr, got %s", normParams[1].NodeType))
				}
			}

			srcNorm := vmNormKey(srcKey)
			ctx.RecordInputKey(srcNorm)
			cd := &compiledURLParseSite{
				srcRawKey:       srcKey,
				srcNorm:         srcNorm,
				prefixIdx:       srcIdx[1],
				staticPrefix:    staticPrefix,
				hasStaticPrefix: hasStaticPrefix,
			}
			if hasStaticPrefix {
				cd.staticKeys = [5]string{
					staticPrefix + "scheme",
					staticPrefix + "host",
					staticPrefix + "port",
					staticPrefix + "path",
					staticPrefix + "params",
				}
			}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledURLParseSite)
			prefix := cd.staticPrefix
			if !cd.hasStaticPrefix && cd.prefixIdx >= 0 && cd.prefixIdx < len(args) {
				pv := args[cd.prefixIdx]
				if pv.Kind != vm.KindString {
					return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.prefixIdx), "param data type expect string")
				}
				prefix = pv.Str
			}

			u, ok := vmResolveSlotConv2Str(v, cd.srcRawKey, cd.boundSchema, cd.srcSlot)
			if !ok {
				if len(dst) > 0 {
					dst[0].SetNil()
				}
				return 1, nil
			}
			if len(u) > maxURLInputBytes {
				return 0, errchain.NewErr(v.Program().Name, site.Pos,
					fmt.Sprintf("url_parse input exceeds max size %d bytes", maxURLInputBytes))
			}

			uu, err := url.Parse(u)
			if err != nil {
				return 0, errchain.NewErr(v.Program().Name, site.Pos,
					fmt.Sprintf("failed to parse url %s: %s", u, err.Error()))
			}
			if strings.Count(uu.RawQuery, "&") >= maxURLQueryParams {
				return 0, errchain.NewErr(v.Program().Name, site.Pos,
					fmt.Sprintf("url_parse query parameter count exceeds max limit %d", maxURLQueryParams))
			}

			pRef := parsePipelineURLQueryVM(v, uu)
			rRef := v.Objects.AllocSmallMap(5)
			if cd.hasStaticPrefix {
				v.Objects.MapSet(rRef, cd.staticKeys[0], vm.StringValue(uu.Scheme))
				v.Objects.MapSet(rRef, cd.staticKeys[1], vm.StringValue(uu.Host))
				v.Objects.MapSet(rRef, cd.staticKeys[2], vm.StringValue(uu.Port()))
				v.Objects.MapSet(rRef, cd.staticKeys[3], vm.StringValue(uu.Path))
				v.Objects.MapSet(rRef, cd.staticKeys[4], vm.MapRefValue(pRef))
			} else if prefix == "" {
				v.Objects.MapSet(rRef, "scheme", vm.StringValue(uu.Scheme))
				v.Objects.MapSet(rRef, "host", vm.StringValue(uu.Host))
				v.Objects.MapSet(rRef, "port", vm.StringValue(uu.Port()))
				v.Objects.MapSet(rRef, "path", vm.StringValue(uu.Path))
				v.Objects.MapSet(rRef, "params", vm.MapRefValue(pRef))
			} else {
				v.Objects.MapSet(rRef, prefix+"scheme", vm.StringValue(uu.Scheme))
				v.Objects.MapSet(rRef, prefix+"host", vm.StringValue(uu.Host))
				v.Objects.MapSet(rRef, prefix+"port", vm.StringValue(uu.Port()))
				v.Objects.MapSet(rRef, prefix+"path", vm.StringValue(uu.Path))
				v.Objects.MapSet(rRef, prefix+"params", vm.MapRefValue(pRef))
			}
			if len(dst) > 0 {
				dst[0] = vm.MapRefValue(rRef)
			}
			return 1, nil
		},
	}
}

func parsePipelineURLQueryVM(v *vm.VM, uu *url.URL) uint32 {
	query := uu.RawQuery
	if query == "" {
		return v.Objects.AllocSmallMap(0)
	}
	// For large queries, delegate to uu.Query() so many repeated keys join in
	// linear time while still storing the result via AllocSmallMap/MapSet.
	if len(query) > 1024 {
		q := uu.Query()
		pRef := v.Objects.AllocSmallMap(len(q))
		for k, vs := range q {
			if len(vs) == 1 {
				v.Objects.MapSet(pRef, k, vm.StringValue(vs[0]))
			} else {
				v.Objects.MapSet(pRef, k, vm.StringValue(strings.Join(vs, ",")))
			}
		}
		return pRef
	}
	pRef := v.Objects.AllocSmallMap(4)
	for query != "" {
		var key string
		key, query, _ = strings.Cut(query, "&")
		if strings.Contains(key, ";") || key == "" {
			continue
		}
		key, value, _ := strings.Cut(key, "=")
		var err error
		key, err = url.QueryUnescape(key)
		if err != nil {
			continue
		}
		value, err = url.QueryUnescape(value)
		if err != nil {
			continue
		}
		if existing, ok := v.Objects.MapGet(pRef, key); ok {
			v.Objects.MapSet(pRef, key, vm.StringValue(existing.Str+","+value))
		} else {
			v.Objects.MapSet(pRef, key, vm.StringValue(value))
		}
	}
	return pRef
}

func specURLDecode() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "url_decode",
		MinArgs: 1,
		MaxArgs: 1,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func `%s' expected 1 args", expr.Name))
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
			if len(cont) > maxURLInputBytes {
				return 0, errchain.NewErr(v.Program().Name, site.Pos,
					fmt.Sprintf("url_decode input exceeds max size %d bytes", maxURLInputBytes))
			}
			decoded, err := UrldecodeHandle(cont)
			if err != nil {
				return 0, errchain.NewErr(v.Program().Name, site.Pos, err.Error())
			}
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.StringValue(decoded), false)
			return 0, nil
		},
	}
}

func specB64enc() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "b64enc",
		MinArgs: 1,
		MaxArgs: 1,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expects 1 arg", expr.Name))
			}
			if expr.Param[0].NodeType != ast.TypeIdentifier {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(),
					fmt.Sprintf("expect Identifier, got %s", expr.Param[0].NodeType))
			}
			key := expr.Param[0].Identifier().Name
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
			const maxBase64OutputBytes = 16 << 20
			if base64.StdEncoding.EncodedLen(len(val.Str)) > maxBase64OutputBytes {
				return 0, errchain.NewErr(v.Program().Name, site.Pos,
					fmt.Sprintf("b64enc output exceeds max size %d bytes", maxBase64OutputBytes))
			}
			src := unsafe.Slice(unsafe.StringData(val.Str), len(val.Str))
			res := base64.StdEncoding.EncodeToString(src)
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.StringValue(res), false)
			return 0, nil
		},
	}
}

func specB64dec() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "b64dec",
		MinArgs: 1,
		MaxArgs: 1,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expects 1 arg", expr.Name))
			}
			if expr.Param[0].NodeType != ast.TypeIdentifier {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(),
					fmt.Sprintf("expect Identifier, got %s", expr.Param[0].NodeType))
			}
			key := expr.Param[0].Identifier().Name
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
			const maxBase64OutputBytes = 16 << 20
			if base64.StdEncoding.DecodedLen(len(val.Str)) > maxBase64OutputBytes {
				return 0, errchain.NewErr(v.Program().Name, site.Pos,
					fmt.Sprintf("b64dec output exceeds max size %d bytes", maxBase64OutputBytes))
			}
			res, err := base64.StdEncoding.DecodeString(val.Str)
			if err != nil {
				return 0, errchain.NewErr(v.Program().Name, site.Pos, err.Error())
			}
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.StringValue(string(res)), false)
			return 0, nil
		},
	}
}

func specHash() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "hash",
		MinArgs: 2,
		MaxArgs: 2,
		Effects: vm.EffectPure,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			argToSlot, _, err := planNewFuncParams(ctx, expr, FnHash.Args)
			if err != nil {
				return nil, err
			}
			cd := &compiledPtKvsSite{argToSlot: argToSlot}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledPtKvsSite)
			var slots [2]vm.Value
			slotPos := [2]int{-1, -1}
			for i, arg := range args {
				if site.ArgNames != nil && i < len(site.ArgNames) && site.ArgNames[i] != "" {
					v.SetLocal(site.ArgNames[i], arg)
				}
				slot := cd.argToSlot[i]
				slots[slot] = arg
				slotPos[slot] = i
			}
			if slots[0].Kind != vm.KindString {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, slotPos[0]), "parameter text: type not match")
			}
			if slots[1].Kind != vm.KindString {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, slotPos[1]), "parameter method: type not match")
			}

			txt := unsafe.Slice(unsafe.StringData(slots[0].Str), len(slots[0].Str))
			var hexBuf [128]byte
			var n int
			switch slots[1].Str {
			case "md5":
				b := md5.Sum(txt)
				n = hex.Encode(hexBuf[:], b[:])
			case "sha1":
				b := sha1.Sum(txt)
				n = hex.Encode(hexBuf[:], b[:])
			case "sha256":
				b := sha256.Sum256(txt)
				n = hex.Encode(hexBuf[:], b[:])
			case "sha512":
				b := sha512.Sum512(txt)
				n = hex.Encode(hexBuf[:], b[:])
			default:
				if len(dst) > 0 {
					dst[0].SetString("")
				}
				return 1, nil
			}
			if len(dst) > 0 {
				dst[0].SetString(string(hexBuf[:n]))
			}
			return 1, nil
		},
	}
}

func specAppend() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "append",
		MinArgs: 2,
		MaxArgs: 2,
		Effects: vm.EffectPure,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 2 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expects 2 args", expr.Name))
			}
			if expr.Param[0].NodeType != ast.TypeIdentifier {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(),
					fmt.Sprintf("the first param expects Identifier, got %s", expr.Param[0].NodeType))
			}
			return nil, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			if site.ArgNames != nil && len(site.ArgNames) > 1 && site.ArgNames[1] != "" {
				v.SetLocal(site.ArgNames[1], args[1])
			}
			if args[0].Kind != vm.KindList {
				if len(dst) > 0 {
					dst[0].SetNil()
				}
				return 1, nil
			}
			n, ok := v.Objects.ListLen(args[0])
			if !ok {
				if len(dst) > 0 {
					dst[0].SetNil()
				}
				return 1, nil
			}
			if n >= maxAppendListLen {
				return 0, errchain.NewErr(v.Program().Name, site.Pos,
					fmt.Sprintf("append list length exceeds max limit %d", maxAppendListLen))
			}
			next, ok := v.Objects.AppendList(args[0], args[1])
			if !ok {
				if len(dst) > 0 {
					dst[0].SetNil()
				}
				return 1, nil
			}
			if len(dst) > 0 {
				dst[0] = next
			}
			return 1, nil
		},
	}
}

func specDelete() vm.FunctionSpec {
	legacyFallback := vm.NewLegacyV1FunctionSpec("delete", DeleteMapItemChecking, DeleteMapItem, vm.EffectPure)
	return vm.FunctionSpec{
		Name:    "delete",
		MinArgs: 2,
		MaxArgs: 2,
		Effects: vm.EffectPure,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			normParams, _, err := normalizeDeprecatedArgsCopy(expr.Param, []string{"src", "key"}, 2)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
			}
			switch normParams[0].NodeType {
			case ast.TypeIndexExpr, ast.TypeIdentifier:
			default:
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[0].StartPos(),
					fmt.Sprintf("param key expect IndexExpr or Identifier, got %s", normParams[0].NodeType))
			}
			if normParams[1].NodeType != ast.TypeStringLiteral {
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[1].StartPos(),
					fmt.Sprintf("param key expect StringLiteral, got %s", normParams[1].NodeType))
			}

			cd := &compiledDeleteSite{
				keyDel:         normParams[1].StringLiteral().Val,
				fallbackLegacy: legacyFallback.RawInvoke,
			}
			if normParams[0].NodeType == ast.TypeIdentifier {
				cd.objName = normParams[0].Identifier().Name
			} else {
				cd.isIndex = true
				ie := normParams[0].IndexExpr()
				if ie == nil || ie.Obj == nil {
					cd.useFallback = true
				} else {
					cd.objName = ie.Obj.Name
					steps := make([]deleteIndexStep, 0, len(ie.Index))
					for _, idxNode := range ie.Index {
						if idxNode == nil {
							cd.useFallback = true
							break
						}
						switch idxNode.NodeType {
						case ast.TypeStringLiteral:
							steps = append(steps, deleteIndexStep{kind: deleteIdxStr, sVal: idxNode.StringLiteral().Val})
						case ast.TypeIntegerLiteral:
							steps = append(steps, deleteIndexStep{kind: deleteIdxInt, iVal: idxNode.IntegerLiteral().Val})
						case ast.TypeUnaryExpr:
							ue := idxNode.UnaryExpr()
							if ue.Op == ast.SUB && ue.RHS != nil && ue.RHS.NodeType == ast.TypeIntegerLiteral {
								steps = append(steps, deleteIndexStep{kind: deleteIdxInt, iVal: -ue.RHS.IntegerLiteral().Val})
							} else if ue.Op == ast.ADD && ue.RHS != nil && ue.RHS.NodeType == ast.TypeIntegerLiteral {
								steps = append(steps, deleteIndexStep{kind: deleteIdxInt, iVal: ue.RHS.IntegerLiteral().Val})
							} else {
								cd.useFallback = true
							}
						case ast.TypeIdentifier:
							steps = append(steps, deleteIndexStep{kind: deleteIdxIdent, ident: idxNode.Identifier().Name})
						default:
							cd.useFallback = true
						}
						if cd.useFallback {
							break
						}
					}
					if !cd.useFallback {
						cd.steps = steps
					}
				}
			}

			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledDeleteSite)
			if cd.useFallback {
				return cd.fallbackLegacy(v, site)
			}
			cur, ok := v.ResolveKey(cd.objName)
			if !ok {
				return 0, nil
			}
			if cd.isIndex {
				if cur.Kind != vm.KindList && cur.Kind != vm.KindMap {
					return 0, nil
				}
				for _, step := range cd.steps {
					switch cur.Kind {
					case vm.KindMap:
						var k string
						switch step.kind {
						case deleteIdxStr:
							k = step.sVal
						case deleteIdxIdent:
							kv, exists := v.ResolveKey(step.ident)
							if !exists || kv.Kind != vm.KindString {
								return 0, nil
							}
							k = kv.Str
						default:
							return 0, nil
						}
						next, exists := v.Objects.MapGet(cur.Ref, k)
						if !exists {
							return 0, nil
						}
						cur = next
					case vm.KindList:
						var idx64 int64
						switch step.kind {
						case deleteIdxInt:
							idx64 = step.iVal
						case deleteIdxIdent:
							kv, exists := v.ResolveKey(step.ident)
							if !exists || kv.Kind != vm.KindInt {
								return 0, nil
							}
							idx64 = kv.Int()
						default:
							return 0, nil
						}
						n, ok := v.Objects.ListLen(cur)
						if !ok {
							return 0, nil
						}
						idx := int(idx64)
						if idx < 0 {
							idx = n + idx
						}
						elem, ok := v.Objects.ListGet(cur, idx)
						if !ok {
							return 0, nil
						}
						cur = elem
					default:
						return 0, nil
					}
				}
			}
			if cur.Kind == vm.KindMap {
				v.Objects.MapDelete(cur.Ref, cd.keyDel)
			}
			return 0, nil
		},
	}
}

func specParseDate() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:            "parse_date",
		MinArgs:         1,
		MaxArgs:         11,
		Effects:         vm.EffectWritePoint,
		NoLocalMutation: true,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			normParams, srcIdx, err := normalizeDeprecatedArgsCopy(expr.Param, []string{
				"key", "yy", "MM", "dd", "hh", "mm", "ss", "ms", "us", "ns", "zone",
			}, 1)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
			}
			key, err := getKeyName(normParams[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[0].StartPos(), err.Error())
			}
			norm := vmNormKey(key)
			ctx.RecordOutputKey(norm)
			cd := &compiledParseDateSite{
				rawKey:  key,
				normKey: norm,
			}
			for i := 0; i < 10; i++ {
				cd.fieldIdx[i] = srcIdx[i+1]
			}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, _ []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledParseDateSite)
			argStr := func(slot int) string {
				idx := cd.fieldIdx[slot]
				if idx < 0 || idx >= len(args) || args[idx].Kind != vm.KindString {
					return ""
				}
				return args[idx].Str
			}
			argInt := func(slot int) int64 {
				s := argStr(slot)
				if s == "" {
					return DefaultInt
				}
				if len(s) <= 9 {
					var val int64
					allDigits := true
					for i := 0; i < len(s); i++ {
						d := s[i] - '0'
						if d > 9 {
							allDigits = false
							break
						}
						val = val*10 + int64(d)
					}
					if allDigits {
						return val
					}
				}
				n, err := strconv.ParseInt(s, 10, 64)
				if err != nil {
					return DefaultInt
				}
				return n
			}

			yyRaw := argInt(0)
			mmRaw := argStr(1)
			ddRaw := argInt(2)
			hhRaw := argInt(3)
			minRaw := argInt(4)

			var now time.Time
			if yyRaw == DefaultInt || (yyRaw >= 0 && yyRaw < 100) || mmRaw == DefaultStr ||
				ddRaw == DefaultInt || hhRaw == DefaultInt || minRaw == DefaultInt {
				now = time.Now()
			}

			yy, err := fixYear(now, yyRaw)
			if err != nil {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.fieldIdx[0]), err.Error())
			}
			MM, err := fixMonth(now, mmRaw)
			if err != nil {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.fieldIdx[1]), err.Error())
			}
			dd, err := fixDay(now, ddRaw)
			if err != nil {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.fieldIdx[2]), err.Error())
			}
			hh, err := fixHour(now, hhRaw)
			if err != nil {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.fieldIdx[3]), err.Error())
			}
			mm, err := fixMinute(now, minRaw)
			if err != nil {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.fieldIdx[4]), err.Error())
			}
			ss, err := fixSecond(argInt(5))
			if err != nil {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.fieldIdx[5]), err.Error())
			}

			var ms, us, ns int
			if x := argInt(6); x != DefaultInt {
				ms = int(x)
			}
			if x := argInt(7); x != DefaultInt {
				us = int(x)
			}
			if x := argInt(8); x != DefaultInt {
				ns = int(x)
			}

			zone := time.UTC
			if z := argStr(9); z != "" {
				zone, err = tz(z)
				if err != nil {
					return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.fieldIdx[9]), err.Error())
				}
			}

			t := time.Date(yy, MM, dd, hh, mm, ss, ms*1000*1000+us*1000+ns, zone)
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.IntValue(t.UnixNano()), false)
			return 0, nil
		},
	}
}

func specParseInt() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:            "parse_int",
		MinArgs:         2,
		MaxArgs:         2,
		Effects:         vm.EffectPure,
		NoLocalMutation: true,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			_, srcIdx, err := normalizeDeprecatedArgsCopy(expr.Param, []string{"val", "base"}, 2)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
			}
			cd := &compiledPairIdxSite{idx0: srcIdx[0], idx1: srcIdx[1]}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(_ *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledPairIdxSite)
			val := args[cd.idx0]
			base := args[cd.idx1]
			var out int64
			if val.Kind == vm.KindString && base.Kind == vm.KindInt {
				b := base.Int()
				if b == 0 || (b >= 2 && b <= 36) {
					out, _ = strconv.ParseInt(val.Str, int(b), 64)
				}
			}
			if len(dst) > 0 {
				dst[0].SetInt(out)
			}
			return 1, nil
		},
	}
}

func specFormatInt() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:            "format_int",
		MinArgs:         2,
		MaxArgs:         2,
		Effects:         vm.EffectPure,
		NoLocalMutation: true,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			_, srcIdx, err := normalizeDeprecatedArgsCopy(expr.Param, []string{"val", "base"}, 2)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
			}
			cd := &compiledPairIdxSite{idx0: srcIdx[0], idx1: srcIdx[1]}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(_ *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledPairIdxSite)
			val := args[cd.idx0]
			base := args[cd.idx1]
			out := ""
			if val.Kind == vm.KindInt && base.Kind == vm.KindInt {
				b := base.Int()
				if b >= 2 && b <= 36 {
					out = strconv.FormatInt(val.Int(), int(b))
				}
			}
			if len(dst) > 0 {
				dst[0].SetString(out)
			}
			return 1, nil
		},
	}
}

func specDateTime() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "datetime",
		MinArgs: 3,
		MaxArgs: 4,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			normParams, _, err := normalizeDeprecatedArgsCopy(expr.Param, []string{
				"key", "precision", "fmt", "tz",
			}, 3)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
			}
			key, err := getKeyName(normParams[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[0].StartPos(), err.Error())
			}
			if normParams[1].NodeType != ast.TypeStringLiteral {
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[1].StartPos(),
					fmt.Sprintf("param `precision` expect StringLiteral, got %s", normParams[1].NodeType))
			}
			if normParams[2].NodeType != ast.TypeStringLiteral {
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[2].StartPos(),
					fmt.Sprintf("param `fmt` expect StringLiteral, got %s", normParams[2].NodeType))
			}
			fmts := normParams[2].StringLiteral().Val
			if len(fmts) > maxDateTimeFmtLen {
				return nil, errchain.NewErr(ctx.ScriptName(), normParams[2].StartPos(),
					fmt.Sprintf("param `fmt` length exceeds max %d", maxDateTimeFmtLen))
			}

			var tzStr string
			var loc *time.Location
			var tzErr error
			if normParams[3] != nil {
				if normParams[3].NodeType != ast.TypeStringLiteral {
					return nil, errchain.NewErr(ctx.ScriptName(), normParams[3].StartPos(),
						fmt.Sprintf("param `tz` expect StringLiteral, got %s", normParams[3].NodeType))
				}
				tzStr = normParams[3].StringLiteral().Val
				if tzStr != "" {
					loc, tzErr = loadLocationCached(tzStr)
				}
			}

			var scale int64 = 1
			switch normParams[1].StringLiteral().Val {
			case "us":
				scale = 1e3
			case "ms":
				scale = 1e6
			case "s":
				scale = 1e9
			}

			innerLayout, isInner := dateFormatStr[fmts]
			norm := vmNormKey(key)
			ctx.RecordInputKey(norm)
			ctx.RecordOutputKey(norm)

			cd := &compiledDateTimeSite{
				rawKey:      key,
				normKey:     norm,
				scale:       scale,
				fmts:        fmts,
				innerLayout: innerLayout,
				isInner:     isInner,
				tz:          tzStr,
				loc:         loc,
				tzErr:       tzErr,
			}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledDateTimeSite)
			val, ok := vmResolveSlot(v, cd.rawKey, cd.boundSchema, cd.slot)
			if !ok {
				return 0, nil
			}
			ts := vmValueToConvInt64(v, val) * cd.scale
			t := time.Unix(0, ts)
			if cd.tz != "" {
				if cd.tzErr != nil {
					return 0, errchain.NewErr(v.Program().Name, site.Pos, cd.tzErr.Error())
				}
				t = t.In(cd.loc)
			}
			var formatted string
			if cd.isInner {
				formatted = t.Format(cd.innerLayout)
			} else {
				formatted = timefmt.Format(t, cd.fmts)
				if len(formatted) > maxDateTimeOutputBytes {
					return 0, errchain.NewErr(v.Program().Name, site.Pos,
						fmt.Sprintf("datetime output exceeds max size %d bytes", maxDateTimeOutputBytes))
				}
			}
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.StringValue(formatted), false)
			return 0, nil
		},
	}
}

func specTimestamp() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:            "timestamp",
		MinArgs:         0,
		MaxArgs:         1,
		Effects:         vm.EffectNonDet,
		NoLocalMutation: true,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if _, _, err := normalizeDeprecatedArgsCopy(expr.Param, []string{"precision"}, 0); err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
			}
			return nil, nil
		},
		Invoke: func(_ *vm.VM, _ *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			var prec string
			if len(args) > 0 && args[0].Kind == vm.KindString {
				prec = args[0].Str
			}
			var ts int64
			switch prec {
			case "us":
				ts = time.Now().UnixMicro()
			case "ms":
				ts = time.Now().UnixMilli()
			case "s":
				ts = time.Now().Unix()
			default:
				ts = time.Now().UnixNano()
			}
			if len(dst) > 0 {
				dst[0].SetInt(ts)
			}
			return 1, nil
		},
	}
}

func specAdjustTimezone() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "adjust_timezone",
		MinArgs: 1,
		MaxArgs: 1,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func `%s' expected 1 arg", expr.Name))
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
			if !ok {
				return 0, nil
			}
			if val.Kind != vm.KindInt {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, 0),
					fmt.Sprintf("param value expect int64, got `%s`", val.Kind))
			}
			adjusted := detectTimezone(val.Int(), time.Now().UnixNano(), defaultMinuteDelta*int64(time.Minute))
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.IntValue(adjusted), false)
			return 0, nil
		},
	}
}

func specSetMeasurement() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "set_measurement",
		MinArgs: 1,
		MaxArgs: 2,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 1 && len(expr.Param) != 2 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func `%s' expected 1 or 2 args", expr.Name))
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			del := false
			if len(expr.Param) == 2 {
				if expr.Param[1].NodeType != ast.TypeBoolLiteral {
					return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
						fmt.Sprintf("param type expect BoolLiteral, got `%s'", expr.Param[1].NodeType))
				}
				del = expr.Param[1].BoolLiteral().Val
			}

			var kind setMeasArgKind
			switch expr.Param[0].NodeType {
			case ast.TypeStringLiteral:
				kind = setMeasLit
			case ast.TypeIdentifier:
				kind = setMeasIdent
			case ast.TypeAttrExpr:
				kind = setMeasAttr
			}
			norm := vmNormKey(key)
			if kind == setMeasIdent {
				ctx.RecordInputKey(norm)
			}
			if del && (kind == setMeasIdent || kind == setMeasAttr) {
				ctx.RecordOutputKey(norm)
			}
			cd := &compiledSetMeasurementSite{
				rawKey:  key,
				normKey: norm,
				kind:    kind,
				del:     del,
			}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledSetMeasurementSite)
			switch cd.kind {
			case setMeasLit:
				if pt, _ := vmHostPoint(v); pt != nil {
					pt.SetPtName(cd.rawKey)
				}
			case setMeasIdent:
				if val, ok := vmResolveSlot(v, cd.rawKey, cd.boundSchema, cd.slot); ok && val.Kind == vm.KindString {
					if pt, _ := vmHostPoint(v); pt != nil {
						pt.SetPtName(val.Str)
					}
				}
				if cd.del {
					vmDeleteSlot(v, cd.normKey, cd.boundSchema, cd.slot)
				}
			case setMeasAttr:
				// In Pipeline v1, RunStmt(AttrExpr) yields nil so SetPtName is skipped;
				// deletion still removes the dotted key if del == true.
				if cd.del {
					vmDeleteSlot(v, cd.normKey, cd.boundSchema, cd.slot)
				}
			}
			return 0, nil
		},
	}
}

func specPtName() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "pt_name",
		MinArgs: 0,
		MaxArgs: 1,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) > 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func `%s' can have at most one parameter", expr.Name))
			}
			return nil, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			pt, _ := vmHostPoint(v)
			if len(args) == 1 {
				if site.ArgNames != nil && len(site.ArgNames) > 0 && site.ArgNames[0] != "" {
					v.SetLocal(site.ArgNames[0], args[0])
				}
				if args[0].Kind == vm.KindString && pt != nil {
					pt.SetPtName(args[0].Str)
				}
			}
			name := ""
			if pt != nil {
				name = pt.GetPtName()
			}
			if len(dst) > 0 {
				dst[0].SetString(name)
			}
			return 1, nil
		},
	}
}

func specPtKvsSetMap() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "pt_kvs_set_map",
		MinArgs: 1,
		MaxArgs: 5,
		Effects: vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			argToSlot, dstNodes, err := planNewFuncParams(ctx, expr, FnPtKvsSetMap.Args)
			if err != nil {
				return nil, err
			}
			incNode := ptKvsFuncArgValueNode(dstNodes[1])
			exactKeys, exactKeyList, filterExact, exactStatic, err := ptKvsExactKeySetFromStaticNode(incNode)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), incNode.StartPos(), err.Error())
			}
			patNode := ptKvsFuncArgValueNode(dstNodes[2])
			patterns, filterPatterns, patternsStatic, err := ptKvsPatternMatchersFromStaticNode(patNode)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), patNode.StartPos(), err.Error())
			}
			if exactStatic {
				for _, k := range exactKeyList {
					if k != "_" {
						ctx.RecordOutputKey(k)
					}
				}
			}
			cd := &compiledPtKvsSetMapSite{
				argToSlot:      argToSlot,
				exactKeys:      exactKeys,
				exactKeyList:   exactKeyList,
				filterExact:    filterExact,
				exactStatic:    exactStatic,
				patterns:       patterns,
				filterPatterns: filterPatterns,
				patternsStatic: patternsStatic,
			}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledPtKvsSetMapSite)
			slots := [5]vm.Value{vm.NilValue(), vm.NilValue(), vm.NilValue(), vm.BoolValue(false), vm.BoolValue(false)}
			slotPos := [5]int{-1, -1, -1, -1, -1}
			for i, arg := range args {
				if site.ArgNames != nil && i < len(site.ArgNames) && site.ArgNames[i] != "" {
					v.SetLocal(site.ArgNames[i], arg)
				}
				slot := cd.argToSlot[i]
				slots[slot] = arg
				slotPos[slot] = i
			}
			if slots[0].Kind != vm.KindMap {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, slotPos[0]), "parameter values: type not match")
			}
			if slots[1].Kind != vm.KindList && slots[1].Kind != vm.KindNil && slots[1].Kind != vm.KindUnbound {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, slotPos[1]), "parameter include_keys: type not match")
			}
			if slots[2].Kind != vm.KindList && slots[2].Kind != vm.KindNil && slots[2].Kind != vm.KindUnbound {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, slotPos[2]), "parameter key_patterns: type not match")
			}
			if slots[3].Kind != vm.KindBool {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, slotPos[3]), "parameter as_tag: type not match")
			}
			if slots[4].Kind != vm.KindBool {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, slotPos[4]), "parameter raw: type not match")
			}

			exactKeys := cd.exactKeys
			exactKeyList := cd.exactKeyList
			filterExact := cd.filterExact
			if !cd.exactStatic {
				if slots[1].Kind == vm.KindList {
					list, _ := v.Objects.ListReadOnly(slots[1])
					exactKeys = make(map[string]struct{}, len(list))
					for _, elem := range list {
						if elem.Kind != vm.KindString {
							return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, slotPos[1]), "param include_keys element expect string")
						}
						exactKeys[elem.Str] = struct{}{}
					}
					exactKeyList = ptKvsSortedKeys(exactKeys)
					filterExact = true
				} else {
					exactKeys = nil
					exactKeyList = nil
					filterExact = false
				}
			}

			patterns := cd.patterns
			filterPatterns := cd.filterPatterns
			if !cd.patternsStatic {
				if slots[2].Kind == vm.KindList {
					list, _ := v.Objects.ListReadOnly(slots[2])
					if len(list) > maxWildcardPatternCount {
						return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, slotPos[2]),
							fmt.Sprintf("key_patterns count %d exceeds max %d", len(list), maxWildcardPatternCount))
					}
					patterns = make([]*regexp.Regexp, 0, len(list))
					for _, elem := range list {
						if elem.Kind != vm.KindString {
							return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, slotPos[2]), "param key_patterns element expect string")
						}
						re, err := compileWildcardPatternCached(elem.Str)
						if err != nil {
							return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, slotPos[2]), err.Error())
						}
						patterns = append(patterns, re)
					}
					filterPatterns = true
				} else {
					patterns = nil
					filterPatterns = false
				}
			}

			if (!filterExact && !filterPatterns) || (len(exactKeyList) == 0 && len(patterns) == 0) {
				if len(dst) > 0 {
					dst[0].SetInt(0)
				}
				return 1, nil
			}
			if pt, _ := vmHostPoint(v); pt == nil {
				if len(dst) > 0 {
					dst[0].SetInt(0)
				}
				return 1, nil
			}

			mapRef := slots[0].Ref
			asTag := slots[3].Bool()
			raw := slots[4].Bool()

			var count int64
			if len(patterns) == 0 {
				for _, key := range exactKeyList {
					mv, ok := v.Objects.MapGet(mapRef, key)
					if !ok {
						continue
					}
					// pt_kvs_set_map writes literal key names (does NOT map "_" -> "message").
					if vmSetPointVal(v, key, mv, asTag, raw) {
						count++
					}
				}
			} else {
				n, _ := v.Objects.MapLen(mapRef)
				var keyStack [8]string
				var keys []string
				if n <= len(keyStack) {
					keys = keyStack[:0]
				} else {
					keys = make([]string, 0, n)
				}
				v.Objects.MapRange(mapRef, func(k string, _ vm.Value) bool {
					if ptKvsKeyMatched(k, exactKeys, patterns) {
						keys = append(keys, k)
					}
					return true
				})
				sort.Strings(keys)
				for _, key := range keys {
					mv, ok := v.Objects.MapGet(mapRef, key)
					if !ok {
						continue
					}
					if vmSetPointVal(v, key, mv, asTag, raw) {
						count++
					}
				}
			}

			if len(dst) > 0 {
				dst[0].SetInt(count)
			}
			return 1, nil
		},
	}
}

func specPtKvsKeys() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "pt_kvs_keys",
		MinArgs: 0,
		MaxArgs: 2,
		Effects: vm.EffectReadPoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			argToSlot, _, err := planNewFuncParams(ctx, expr, FnPtKvsKeys.Args)
			if err != nil {
				return nil, err
			}
			cd := &compiledPtKvsSite{argToSlot: argToSlot}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledPtKvsSite)
			slots := [2]vm.Value{vm.BoolValue(true), vm.BoolValue(true)}
			slotPos := [2]int{-1, -1}
			for i, arg := range args {
				if site.ArgNames != nil && i < len(site.ArgNames) && site.ArgNames[i] != "" {
					v.SetLocal(site.ArgNames[i], arg)
				}
				slot := cd.argToSlot[i]
				slots[slot] = arg
				slotPos[slot] = i
			}
			if slots[0].Kind != vm.KindBool {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, slotPos[0]), "parameter tags: type not match")
			}
			if slots[1].Kind != vm.KindBool {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, slotPos[1]), "parameter fields: type not match")
			}

			tags := slots[0].Bool()
			fields := slots[1].Bool()
			pt, _ := vmHostPoint(v)
			if pt == nil {
				ref := v.Objects.PutListCopy(nil)
				if len(dst) > 0 {
					dst[0] = vm.ListRefValue(ref)
				}
				return 1, nil
			}
			if pv, ok := pt.(*ptinput.PointView); ok {
				keys := pv.CollectKeys(tags, fields)
				ref := v.Objects.PutListCopy(keys)
				pv.ClearKeyBuf()
				if len(dst) > 0 {
					dst[0] = vm.ListRefValue(ref)
				}
				return 1, nil
			}
			rawPt := pt.Point()
			if rawPt == nil {
				ref := v.Objects.PutListCopy(nil)
				if len(dst) > 0 {
					dst[0] = vm.ListRefValue(ref)
				}
				return 1, nil
			}
			kvs := rawPt.KVs()
			var stackBuf [64]vm.Value
			keys := stackBuf[:0]
			for _, kv := range kvs {
				if includePtKvsKey(kv, tags, fields) {
					keys = append(keys, vm.StringValue(kv.Key))
				}
			}
			ref := v.Objects.PutListCopy(keys)
			if len(dst) > 0 {
				dst[0] = vm.ListRefValue(ref)
			}
			return 1, nil
		},
	}
}

func specCover() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "cover",
		MinArgs: 2,
		MaxArgs: 2,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 2 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expects 2 args", expr.Name))
			}
			key, err := getKeyName(expr.Param[0])
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(), err.Error())
			}
			if expr.Param[1].NodeType != ast.TypeListLiteral {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
					fmt.Sprintf("param range expects ListInitExpr, got %s", expr.Param[1].NodeType))
			}
			set := expr.Param[1].ListLiteral()
			if len(set.List) != 2 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
					fmt.Sprintf("param between range value `%v' is not expected", expr.Param[1]))
			}
			var start, end int
			switch set.List[0].NodeType {
			case ast.TypeIntegerLiteral:
				start = int(set.List[0].IntegerLiteral().Val)
			case ast.TypeFloatLiteral:
				start = int(set.List[0].FloatLiteral().Val)
			default:
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
					fmt.Sprintf("range value `%v' is not expected", set))
			}
			switch set.List[1].NodeType {
			case ast.TypeIntegerLiteral:
				end = int(set.List[1].IntegerLiteral().Val)
			case ast.TypeFloatLiteral:
				end = int(set.List[1].FloatLiteral().Val)
			default:
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[1].StartPos(),
					fmt.Sprintf("range value `%v' is not expected", set))
			}

			norm := vmNormKey(key)
			ctx.RecordInputKey(norm)
			ctx.RecordOutputKey(norm)
			cd := &compiledCoverSite{
				rawKey:  key,
				normKey: norm,
				start:   start,
				end:     end,
			}
			expr.PrivateData = cd
			return cd, nil
		},
		RawInvoke: func(v *vm.VM, site *vm.CallSite) (int, error) {
			cd := site.ConstData.(*compiledCoverSite)
			val, ok := vmResolveSlot(v, cd.rawKey, cd.boundSchema, cd.slot)
			if !ok || val.Kind != vm.KindString {
				return 0, nil
			}
			masked, ok := coverString(val.Str, cd.start, cd.end)
			if !ok {
				return 0, nil
			}
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.StringValue(masked), false)
			return 0, nil
		},
	}
}

func specSQLCover() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "sql_cover",
		MinArgs: 1,
		MaxArgs: 1,
		Effects: vm.EffectReadPoint | vm.EffectWritePoint,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expects 1 args", expr.Name))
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
			if len(cont) > maxSQLCoverInputBytes {
				return 0, errchain.NewErr(v.Program().Name, site.Pos,
					fmt.Sprintf("sql_cover input exceeds max size %d bytes", maxSQLCoverInputBytes))
			}
			obf, err := obfuscatedResource("sql", cont)
			if err != nil {
				return 0, nil
			}
			vmSetSlotVal(v, cd.normKey, cd.boundSchema, cd.slot, vm.StringValue(obf), false)
			return 0, nil
		},
	}
}

func invokeSliceString(
	v *vm.VM, site *vm.CallSite,
	nameVal, startVal, endVal vm.Value, namePos, startPos, endPos int, dst []vm.Value,
) (int, error) {
	if nameVal.Kind != vm.KindString {
		return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, namePos), "parameter name: type not match")
	}
	if startVal.Kind != vm.KindInt {
		return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, startPos), "parameter start: type not match")
	}
	if endVal.Kind != vm.KindInt {
		return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, endPos), "parameter end: type not match")
	}
	if len(dst) > 0 {
		dst[0].SetString(sliceStringRunes(nameVal.Str, startVal.Int(), endVal.Int()))
	}
	return 1, nil
}

func specSliceString() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "slice_string",
		MinArgs: 3,
		MaxArgs: 3,
		Effects: vm.EffectPure,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			argToSlot, _, err := planNewFuncParams(ctx, expr, FnSliceString.Args)
			if err != nil {
				return nil, err
			}
			cd := &compiledPtKvsSite{
				argToSlot:  argToSlot,
				positional: positionalOnlyParams(expr.Param),
			}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledPtKvsSite)
			if cd.positional && len(site.ArgNames) == 0 {
				return invokeSliceString(v, site, args[0], args[1], args[2], 0, 1, 2, dst)
			}
			var slots [3]vm.Value
			slotPos := [3]int{-1, -1, -1}
			for i, arg := range args {
				if site.ArgNames != nil && i < len(site.ArgNames) && site.ArgNames[i] != "" {
					v.SetLocal(site.ArgNames[i], arg)
				}
				slot := cd.argToSlot[i]
				slots[slot] = arg
				slotPos[slot] = i
			}
			return invokeSliceString(v, site, slots[0], slots[1], slots[2], slotPos[0], slotPos[1], slotPos[2], dst)
		},
	}
}

func specSample() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:            "sample",
		MinArgs:         1,
		MaxArgs:         1,
		Effects:         vm.EffectNonDet,
		NoLocalMutation: true,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expects 1 arg", expr.Name))
			}
			switch expr.Param[0].NodeType {
			case ast.TypeIntegerLiteral, ast.TypeFloatLiteral, ast.TypeArithmeticExpr:
			default:
				return nil, errchain.NewErr(ctx.ScriptName(), expr.Param[0].StartPos(),
					fmt.Sprintf("expect NumberLiteral or ArithmeticExpr, got %s", expr.Param[0].NodeType))
			}
			return nil, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			var prob float64
			switch args[0].Kind {
			case vm.KindFloat:
				prob = args[0].Float()
			case vm.KindInt:
				prob = float64(args[0].Int())
			default:
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, 0),
					"data type of the result of arithmetic expression is neither float nor int")
			}
			if len(dst) > 0 {
				dst[0].SetBool(sampleProbability(prob))
			}
			return 1, nil
		},
	}
}

func specValueType() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:            "value_type",
		MinArgs:         1,
		MaxArgs:         1,
		Effects:         vm.EffectPure,
		NoLocalMutation: true,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if _, _, err := normalizeDeprecatedArgsCopy(expr.Param, []string{"val"}, 1); err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
			}
			return nil, nil
		},
		Invoke: func(_ *vm.VM, _ *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			var out string
			switch args[0].Kind {
			case vm.KindBool:
				out = "bool"
			case vm.KindInt:
				out = "int"
			case vm.KindFloat:
				out = "float"
			case vm.KindString:
				out = "str"
			case vm.KindList:
				out = "list"
			case vm.KindMap:
				out = "map"
			}
			if len(dst) > 0 {
				dst[0].SetString(out)
			}
			return 1, nil
		},
	}
}

type compiledCacheSetSite struct {
	keyIdx int
	valIdx int
	expIdx int
}

func specCacheGet() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "cache_get",
		MinArgs: 1,
		MaxArgs: 1,
		Effects: vm.EffectCache,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			if len(expr.Param) != 1 {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos,
					fmt.Sprintf("func %s expects 1 arg", expr.Name))
			}
			return nil, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
			if site.ArgNames != nil && len(site.ArgNames) > 0 && site.ArgNames[0] != "" {
				v.SetLocal(site.ArgNames[0], args[0])
			}
			if args[0].Kind != vm.KindString {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, 0), "param data type expect string")
			}
			pt, _ := vmHostPoint(v)
			if pt == nil {
				if len(dst) > 0 {
					dst[0].SetNil()
				}
				return 1, nil
			}
			c := pt.GetCache()
			if c == nil {
				if len(dst) > 0 {
					dst[0].SetNil()
				}
				return 1, nil
			}
			val, exist, errG := c.Get(args[0].Str)
			if !exist || errG != nil {
				if len(dst) > 0 {
					dst[0].SetNil()
				}
				return 1, nil
			}
			if cv, ok := val.(cachedValue); ok {
				if len(dst) > 0 {
					dst[0] = v.Objects.FromAny(cv.val, cv.dtype)
				}
				return 1, nil
			}
			vtype := getValDtype(val)
			if vtype == ast.Invalid {
				if len(dst) > 0 {
					dst[0].SetNil()
				}
				return 1, nil
			}
			if len(dst) > 0 {
				dst[0] = v.Objects.FromAny(val, vtype)
			}
			return 1, nil
		},
	}
}

func specCacheSet() vm.FunctionSpec {
	return vm.FunctionSpec{
		Name:    "cache_set",
		MinArgs: 2,
		MaxArgs: 3,
		Effects: vm.EffectCache,
		Check: func(ctx *vm.CompileContext, expr *ast.CallExpr) (any, error) {
			_, srcIdx, err := normalizeDeprecatedArgsCopy(expr.Param, []string{"key", "value", "exp"}, 2)
			if err != nil {
				return nil, errchain.NewErr(ctx.ScriptName(), expr.NamePos, err.Error())
			}
			cd := &compiledCacheSetSite{
				keyIdx: srcIdx[0],
				valIdx: srcIdx[1],
				expIdx: srcIdx[2],
			}
			expr.PrivateData = cd
			return cd, nil
		},
		Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, _ []vm.Value) (int, error) {
			cd := site.ConstData.(*compiledCacheSetSite)
			if site.ArgNames != nil {
				for i, arg := range args {
					if i < len(site.ArgNames) && site.ArgNames[i] != "" {
						v.SetLocal(site.ArgNames[i], arg)
					}
				}
			}
			keyVal := args[cd.keyIdx]
			if keyVal.Kind != vm.KindString {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.keyIdx), "param data type expect string")
			}
			if len(keyVal.Str) > maxCacheStringBytes {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.keyIdx),
					fmt.Sprintf("cache_set key exceeds max size %d bytes", maxCacheStringBytes))
			}

			valVal := args[cd.valIdx]
			goVal, valType := v.Objects.ToAny(valVal)
			if errB := checkCompositeBounds(goVal, maxCacheCloneDepth, maxCacheCloneNodes, maxCacheStringBytes); errB != nil {
				return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.valIdx),
					fmt.Sprintf("cache_set value invalid: %s", errB.Error()))
			}

			var expiration int64 = 100
			if cd.expIdx >= 0 {
				expVal := args[cd.expIdx]
				if expVal.Kind != vm.KindInt {
					return 0, errchain.NewErr(v.Program().Name, vmArgPos(site, cd.expIdx), "param data type expect int or nil")
				}
				expiration = expVal.Int()
			}
			if expiration > maxCacheExpirationSeconds {
				expiration = maxCacheExpirationSeconds
			}

			pt, _ := vmHostPoint(v)
			if pt == nil {
				return 0, nil
			}
			c := pt.GetCache()
			if c == nil {
				return 0, nil
			}
			_ = c.Set(strings.Clone(keyVal.Str), cachedValue{
				val:   cloneCacheValueForStore(goVal, valType),
				dtype: valType,
			}, time.Second*time.Duration(expiration))
			return 0, nil
		},
	}
}
