package funcs

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/GuanceCloud/grok"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/logging"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/tidwall/gjson"
)

// VMRegistryVersion bumps whenever VM builtin registration or effect semantics change.
const VMRegistryVersion uint64 = 1

// Keep the identities of the original builtins. An override under a standard
// name must still go through its caller-supplied check and implementation.
var standardFuncs = maps.Clone(Funcs)
var defaultRegistry = sync.OnceValue(func() *vm.FunctionRegistry { return buildRegistry(standardFuncs) })

var (
	detectRegistry = sync.OnceValue(func() *vm.FunctionRegistry {
		return buildRegistry(profileFuncsDetect)
	})
	judgeRegistry = sync.OnceValue(func() *vm.FunctionRegistry {
		return buildRegistry(profileFuncsJudge)
	})
	replayRegistry = sync.OnceValue(func() *vm.FunctionRegistry {
		return buildRegistry(profileFuncsReplay)
	})
	shadowRegistry = sync.OnceValue(func() *vm.FunctionRegistry {
		return buildRegistry(profileFuncsShadow)
	})
	legacyProfileRegistry = sync.OnceValue(func() *vm.FunctionRegistry {
		return buildRegistry(profileFuncsLegacy)
	})
)

// BuildArbiterVMRegistry returns an immutable registry for the supplied set.
// A nil map selects the standard library. A non-nil map is a complete allowlist.
func BuildArbiterVMRegistry(fnMap map[string]*runtimev2.Fn) *vm.FunctionRegistry {
	if fnMap == nil || maps.Equal(fnMap, standardFuncs) {
		return defaultRegistry()
	}
	return buildRegistry(fnMap)
}

// BuildArbiterVMRegistryWithProfile builds a profile-aware VM registry.
// All verified host-sensitive builtins (dql, trigger, push_log, time_now, parse_date)
// remain on the fastInvoke path with full virtual-clock, side-effect, and session support.
func BuildArbiterVMRegistryWithProfile(fnMap map[string]*runtimev2.Fn, profile execctx.ExecutionProfile) *vm.FunctionRegistry {
	if fnMap == nil {
		if profile != "" {
			fnMap = FuncsForProfile(profile)
		} else {
			fnMap = standardFuncs
		}
	}
	if profile == "" && maps.Equal(fnMap, standardFuncs) {
		return defaultRegistry()
	}
	if profile != "" {
		if internal := profileFuncsInternal(profile); len(internal) > 0 && maps.Equal(fnMap, internal) {
			switch profile {
			case execctx.ProfileLegacy:
				return legacyProfileRegistry()
			case execctx.ProfileDetect:
				return detectRegistry()
			case execctx.ProfileJudge:
				return judgeRegistry()
			case execctx.ProfileReplay:
				return replayRegistry()
			case execctx.ProfileShadow:
				return shadowRegistry()
			}
		}
	}
	return buildRegistry(fnMap)
}

func statefulEffectFlags(name string) (vm.EffectFlags, bool) {
	switch name {
	case FnExecContextDesc.Name:
		return vm.EffectNonDet, true
	case FnStateGetDesc.Name, FnStatePutDesc.Name, FnStateDelDesc.Name:
		return vm.EffectCache | vm.EffectNonDet, true
	case FnWinSumDesc.Name, FnWinUniqDesc.Name:
		return vm.EffectWindow | vm.EffectAggregate | vm.EffectNonDet, true
	case FnModelEvalDesc.Name, FnModelEvalUpdateDesc.Name, FnModelDriftDesc.Name:
		return vm.EffectAggregate | vm.EffectCache | vm.EffectNonDet, true
	case FnSignalEmitDesc.Name:
		return vm.EffectTrigger | vm.EffectNonDet, true
	default:
		return vm.EffectPure, false
	}
}

func buildRegistry(fns map[string]*runtimev2.Fn) *vm.FunctionRegistry {
	b := vm.NewRegistryBuilder()
	for name, fn := range fns {
		if name == "" || fn == nil || fn.Call == nil {
			continue
		}
		effects := vm.EffectPure
		if se, isStateful := statefulEffectFlags(name); isStateful {
			effects = se
		} else {
			switch name {
			case "http_request", "dql", "call_func", "push_log":
				effects = vm.EffectNetwork
			case "trigger":
				effects = vm.EffectTrigger
			case "time_now", "printf", "setopt", "geoip", "dql_timerange_get":
				effects = vm.EffectNonDet
			}
		}
		wrapped := *fn
		wrapped.Call = hostCall(fn.Call)
		spec := vm.NewLegacyV2FnSpec(name, &wrapped, effects)
		if _, isStateful := statefulFuncs[name]; !isStateful && standardFuncs[name] == fn {
			switch name {
			case "len", "cast", "lowercase", "uppercase", "str_join", "str_split", "trim", "strfmt",
				"valid_json", "gjson", "load_json", "dump_json",
				"grok", "match", "replace", "cidr", "parse_date", "parse_duration", "parse_int", "format_int",
				"b64enc", "b64dec", "hash", "dql_series_get", "dql_series_first", "value_type", "exit",
				"dql", "trigger", "push_log", "printf", "append", "delete", "geoip", "xml_query",
				"url_parse", "url_decode", "user_agent", "time_now", "sql_cover":
				// Keep the bridge's legacy dispatch entry for expressions nested
				// inside raw calls. Direct calls use contiguous argument registers.
				spec.RawInvoke = nil
				spec.Invoke = fastInvoke
				spec.NoLocalMutation = true
				check := spec.Check
				spec.Check = func(ctx *vm.CompileContext, e *ast.CallExpr) (any, error) {
					data, err := check(ctx, e)
					if err != nil {
						return nil, err
					}
					// CheckPassParam validated the call. Put named expressions into
					// parameter order before bytecode emission, skipping default holes.
					// For variadic builtins (printf, strfmt, append), keep all positional arguments intact.
					if e.Name != "printf" && e.Name != "strfmt" && e.Name != "append" {
						n := 0
						for _, arg := range e.ParamNormalized {
							if arg != nil {
								e.Param[n] = arg
								n++
							}
						}
					} else if len(e.ParamNormalized) > 0 && e.ParamNormalized[0] != nil {
						// Normalize named format param if used (e.g. printf(format="hi")).
						if len(e.Param) == 1 {
							e.Param[0] = e.ParamNormalized[0]
						}
					}
					return data, nil
				}
			}
		}
		b.MustRegister(&spec)
	}
	return b.Build()
}

func one(dst []vm.Value, v vm.Value) (int, error) {
	if len(dst) > 0 {
		dst[0] = v
	}
	return 1, nil
}

func pair(dst []vm.Value, v vm.Value, ok bool) (int, error) {
	if len(dst) > 0 {
		dst[0] = v
	}
	if len(dst) > 1 {
		dst[1] = vm.BoolValue(ok)
	}
	return 2, nil
}

func fastInvoke(v *vm.VM, site *vm.CallSite, args, dst []vm.Value) (int, error) {
	switch site.Name {
	case "printf":
		return fastPrintf(v, args)
	case "strfmt":
		return fastStrFmt(v, args, dst)
	case "append":
		return fastAppend(v, args, dst)
	}
	var a [9]vm.Value
	params := standardFuncs[site.Name].Desc.Params
	input := 0
	for i, p := range params {
		if site.RawExpr.ParamNormalized[i] == nil {
			switch site.Name {
			case "match":
				a[i] = vm.IntValue(1)
			case "trim":
				if i == 2 {
					a[i] = vm.IntValue(0)
				} else {
					a[i] = vm.StringValue("")
				}
			case "time_now":
				a[i] = vm.StringValue("ns")
			case "grok":
				if i == 2 {
					a[i] = vm.MapRefValue(0)
				} else {
					a[i] = vm.BoolValue(true)
				}
			case "dql":
				switch i {
				case 1:
					a[i] = vm.StringValue("dql")
				case 2:
					a[i] = vm.IntValue(10000)
				case 3, 4:
					a[i] = vm.IntValue(0)
				case 5:
					a[i] = vm.NilValue()
				case 6:
					a[i] = vm.StringValue("")
				case 7, 8:
					a[i] = vm.BoolValue(true)
				}
			case "trigger":
				if i == 2 || i == 3 {
					a[i] = vm.NilValue()
				} else {
					a[i] = vm.StringValue("")
				}
			default:
				a[i] = vm.StringValue("")
			}
			continue
		}
		a[i] = args[input]
		input++
		if len(p.Typs) == 1 && a[i].Kind.DType() != p.Typs[0] {
			return 0, fmt.Errorf("param %s with unsupported value type", p.Name)
		}
	}
	x, y := a[0], a[1]
	switch site.Name {
	case "exit":
		v.SetExit()
		return 0, nil
	case "len":
		var n int
		switch x.Kind {
		case vm.KindString:
			n = len(x.Str)
		case vm.KindList:
			n, _ = v.Objects.ListLen(x)
		case vm.KindMap:
			n, _ = v.Objects.MapLen(x.Ref)
		default:
			return 0, errors.New("unsupported type for len")
		}
		return one(dst, vm.IntValue(int64(n)))
	case "value_type":
		return one(dst, vm.StringValue(x.Kind.String()))
	case "lowercase":
		return one(dst, vm.StringValue(strings.ToLower(x.Str)))
	case "uppercase":
		return one(dst, vm.StringValue(strings.ToUpper(x.Str)))
	case "trim":
		return one(dst, vm.StringValue(trimString(x.Str, y.Str, a[2].Int())))
	case "str_join":
		list, _ := v.Objects.ListReadOnly(x)
		r, err := joinVMStringsBounded(list, y.Str)
		if err != nil {
			return 0, err
		}
		if err := chargeVMMemory(v, int64(len(r))); err != nil {
			return 0, err
		}
		return one(dst, vm.StringValue(r))
	case "str_split":
		parts, err := splitStringVMBounded(x.Str, y.Str)
		if err != nil {
			return 0, err
		}
		return one(dst, vm.ListRefValue(v.Objects.PutList(parts)))
	case "delete":
		v.Objects.MapDelete(x.Ref, y.Str)
		return 0, nil
	case "time_now":
		return fastTimeNow(v, x.Str, dst)
	case "url_decode":
		if decoded, err := url.QueryUnescape(x.Str); err != nil {
			return pair(dst, vm.StringValue(""), false)
		} else {
			return pair(dst, vm.StringValue(decoded), true)
		}
	case "url_parse":
		return fastURLParse(v, x.Str, dst)
	case "user_agent":
		return fastUserAgent(v, x.Str, dst)
	case "sql_cover":
		res, ok, err := sqlCoverBounded(x.Str)
		if err != nil {
			return 0, err
		}
		return pair(dst, vm.StringValue(res), ok)
	case "cast":
		return one(dst, castVM(x, y.Str))
	case "b64enc":
		r, err := b64EncodeBounded(x.Str)
		if err != nil {
			return 0, err
		}
		if err := chargeVMMemory(v, int64(len(r))); err != nil {
			return 0, err
		}
		return one(dst, vm.StringValue(r))
	case "b64dec":
		data, ok, err := b64DecodeBounded(x.Str)
		if err != nil {
			return 0, err
		}
		if ok {
			if err := chargeVMMemory(v, int64(len(data))); err != nil {
				return 0, err
			}
		}
		return pair(dst, vm.StringValue(data), ok)
	case "hash":
		return one(dst, vm.StringValue(hashText(x.Str, y.Str)))
	case "valid_json":
		return one(dst, vm.BoolValue(gjson.Valid(x.Str)))
	case "gjson":
		r, ok, err := gjsonGetBounded(x.Str, y.Str)
		if err != nil {
			return 0, err
		}
		if !ok {
			return pair(dst, vm.NilValue(), false)
		}
		var val vm.Value
		switch r.Type {
		case gjson.Number:
			val = vm.FloatValue(r.Float())
		case gjson.String:
			val = vm.StringValue(r.String())
		case gjson.True, gjson.False:
			val = vm.BoolValue(r.Bool())
		case gjson.Null:
			val = vm.NilValue()
		case gjson.JSON:
			if parsed, ok := parseArbiterJSONToVM(&v.Objects, r.Raw, true); ok &&
				((r.IsObject() && parsed.Kind == vm.KindMap) || (!r.IsObject() && parsed.Kind == vm.KindList)) {
				val = parsed
			} else {
				rawVal := r.Value()
				if r.IsObject() {
					if _, ok := rawVal.(map[string]any); !ok {
						return pair(dst, vm.NilValue(), false)
					}
				} else if _, ok := rawVal.([]any); !ok {
					return pair(dst, vm.NilValue(), false)
				}
				val = v.Objects.FromAny(ast.DectDataType(rawVal))
			}
		default:
			return pair(dst, vm.NilValue(), false)
		}
		return pair(dst, val, true)
	case "load_json":
		if len(x.Str) > maxJSONInputBytes {
			return 0, fmt.Errorf("load_json input exceeds max size %d bytes", maxJSONInputBytes)
		}
		if jsonExceedsDepth(x.Str, maxJSONNestingDepth) {
			return pair(dst, vm.NilValue(), false)
		}
		if gjson.Valid(x.Str) {
			if parsed, ok := parseArbiterJSONToVM(&v.Objects, x.Str, false); ok {
				return pair(dst, parsed, true)
			}
		}
		obj, dtype, ok, err := loadJSONBounded(x.Str)
		if err != nil {
			return 0, err
		}
		if !ok {
			return pair(dst, vm.NilValue(), false)
		}
		return pair(dst, v.Objects.FromAny(obj, dtype), true)
	case "dump_json":
		obj, _ := v.Objects.ToAny(x)
		if s := shapes(v, false); s != nil {
			obj, _ = s.restore(v, x, obj)
		}
		data, ok, err := dumpJSONBounded(obj, y.Str)
		if err != nil {
			return 0, err
		}
		if ok {
			if err := chargeVMMemory(v, int64(len(data))); err != nil {
				return 0, err
			}
		}
		return pair(dst, vm.StringValue(data), ok)
	case "parse_date":
		n, err := timestampHandleWithNow(x.Str, y.Str, taskNowFromVM(v))
		return pair(dst, vm.IntValue(n), err == nil)
	case "parse_duration":
		d, err := time.ParseDuration(x.Str)
		return pair(dst, vm.IntValue(d.Nanoseconds()), err == nil)
	case "parse_int":
		base := y.Int()
		if base < 0 || base > 36 {
			return pair(dst, vm.IntValue(0), false)
		}
		n, err := strconv.ParseInt(x.Str, int(base), 64)
		if err != nil {
			n = 0
		}
		return pair(dst, vm.IntValue(n), err == nil)
	case "format_int":
		if y.Int() < 2 || y.Int() > 36 {
			return 0, errors.New("format_int base must be between 2 and 36")
		}
		return one(dst, vm.StringValue(strconv.FormatInt(x.Int(), int(y.Int()))))
	case "cidr":
		if p, ok := site.ConstData.(*compiledArbiterCIDRPrefix); ok {
			addr, err := netip.ParseAddr(x.Str)
			return one(dst, vm.BoolValue(p.valid && err == nil && p.prefix.Contains(addr)))
		}
		ok, _ := CIDRContains(x.Str, y.Str)
		return one(dst, vm.BoolValue(ok))
	case "replace":
		if compiled, ok := site.ConstData.(*compiledArbiterReplace); ok && compiled != nil {
			if !compiled.valid || compiled.replacer == nil {
				return pair(dst, x, false)
			}
			replaced, withinLimit := compiled.replacer.ReplaceAllString(x.Str, maxReplaceOutputBytes)
			if !withinLimit {
				return 0, fmt.Errorf("replace output exceeds max size %d bytes", maxReplaceOutputBytes)
			}
			if err := chargeVMMemory(v, int64(len(replaced))); err != nil {
				return 0, err
			}
			return pair(dst, vm.StringValue(replaced), true)
		}
		re, err := regexpCache.Get(y.Str)
		if err != nil {
			return pair(dst, x, false)
		}
		replaced, ok := boundedReplaceAllString(re, x.Str, a[2].Str)
		if !ok {
			return 0, fmt.Errorf("replace output exceeds max size %d bytes", maxReplaceOutputBytes)
		}
		if err := chargeVMMemory(v, int64(len(replaced))); err != nil {
			return 0, err
		}
		return pair(dst, vm.StringValue(replaced), true)
	case "match":
		re, err := regexpCache.Get(y.Str)
		if err != nil {
			return 0, err
		}
		matches, err := boundedMatchSubmatch(re, x.Str, a[2].Int())
		if err != nil {
			return 0, err
		}
		out := make([]vm.Value, len(matches))
		for i, row := range matches {
			elems := make([]vm.Value, len(row))
			for j, s := range row {
				elems[j] = vm.StringValue(s)
			}
			out[i] = vm.ListRefValue(v.Objects.PutList(elems))
		}
		result := vm.ListRefValue(v.Objects.PutList(out))
		if len(matches) == 0 {
			result = typedNil(v, result)
		}
		return pair(dst, result, len(matches) > 0)
	case "grok":
		if len(x.Str) > maxGrokInputBytes {
			return 0, fmt.Errorf("grok input exceeds max size %d bytes", maxGrokInputBytes)
		}
		var (
			re  *grok.GrokRegexp
			err error
		)
		if compiled, ok := site.ConstData.(*compiledArbiterGrok); ok && compiled != nil {
			re = compiled.re
		} else {
			var extra map[string]string
			if a[2].Ref != 0 {
				v.Objects.MapRange(a[2].Ref, func(k string, elem vm.Value) bool {
					if elem.Kind == vm.KindString {
						if extra == nil {
							n, _ := v.Objects.MapLen(a[2].Ref)
							extra = make(map[string]string, n)
						}
						extra[k] = elem.Str
					}
					return true
				})
			}
			re, err = lookupGrok(y.Str, extra)
			if err != nil {
				return 0, err
			}
		}
		if re != nil {
			matchCount := re.MatchCount()
			if matchCount == 0 {
				if err := re.RunEach(x.Str, a[3].Bool(), nil); err == nil {
					ref := v.Objects.AllocSmallMap(0)
					return pair(dst, vm.MapRefValue(ref), true)
				}
			} else {
				var ref uint32
				err := re.RunEach(x.Str, a[3].Bool(), func(_ int, name string, raw string, kind grok.ValueKind) bool {
					if ref == 0 {
						ref = v.Objects.AllocSmallMap(matchCount)
					}
					v.Objects.MapSet(ref, name, arbiterGrokRawToVM(raw, kind))
					return true
				})
				if err == nil {
					if ref == 0 {
						ref = v.Objects.AllocSmallMap(0)
					}
					return pair(dst, vm.MapRefValue(ref), true)
				}
			}
		}
		ref := v.Objects.AllocSmallMap(0)
		return pair(dst, typedNil(v, vm.MapRefValue(ref)), false)
	case "dql_series_get", "dql_series_first":
		return one(dst, vmSeries(v, x, y.Str, site.Name == "dql_series_first"))
	case "trigger":
		return fastTrigger(v, a[:5])
	case "push_log":
		return fastPushLog(v, a[0], a[1], dst)
	case "dql":
		return fastDQL(v, site, a[:9], dst)
	case "geoip":
		return fastGeoIP(v, x.Str, dst)
	case "xml_query":
		text, ok, err := xmlQueryBounded(x.Str, y.Str)
		if err != nil {
			return 0, err
		}
		return pair(dst, vm.StringValue(text), ok)
	}
	return 0, fmt.Errorf("unsupported func: %s", site.Name)
}

func fastTimeNow(v *vm.VM, precision string, dst []vm.Value) (int, error) {
	now := taskNowFromVM(v)
	if hasVMProfileContext(v) {
		ts, ok := timestampWithPrecisionStrict(now, precision)
		if !ok {
			return 0, fmt.Errorf("invalid time_now precision %q (expected s|ms|us|ns)", precision)
		}
		return one(dst, vm.IntValue(ts))
	}
	return one(dst, vm.IntValue(timestampWithPrecision(now, precision)))
}

func fastAppend(v *vm.VM, args, dst []vm.Value) (int, error) {
	if len(args) == 0 || args[0].Kind != vm.KindList {
		return 0, errors.New("param li with unsupported value type")
	}
	if len(args) == 1 {
		src, ok := v.Objects.ListReadOnly(args[0])
		if !ok {
			return 0, errors.New("param li with unsupported value type")
		}
		if len(src) == 0 {
			if s := shapes(v, false); s != nil && s.nilContainers[args[0]] {
				if err := chargeVMMemory(v, 64); err != nil {
					return 0, err
				}
				return one(dst, typedNil(v, vm.ListRefValue(v.Objects.PutList(nil))))
			}
		}
		if err := chargeVMMemory(v, int64(len(src))*32+64); err != nil {
			return 0, err
		}
		return one(dst, vm.ListRefValue(v.Objects.PutListCopy(src)))
	}
	if err := chargeVMMemory(v, int64(len(args)-1)*128); err != nil {
		return 0, err
	}
	cur := args[0]
	for _, elem := range args[1:] {
		next, ok := v.Objects.AppendList(cur, elem)
		if !ok {
			return 0, errors.New("param li with unsupported value type")
		}
		cur = next
	}
	return one(dst, cur)
}

func fastGeoIP(v *vm.VM, ipStr string, dst []vm.Value) (int, error) {
	var db ipdb.IPdb
	if pv, ok := v.PrivateV2(PGeoIPDB); ok {
		if d, ok := pv.(ipdb.IPdb); ok {
			db = d
		}
	}
	if db == nil || isNilContextValue(db) {
		ref := v.Objects.AllocSmallMap(0)
		return one(dst, vm.MapRefValue(ref))
	}
	record, err := db.Geo(ipStr)
	if err != nil {
		ref := v.Objects.AllocSmallMap(0)
		return one(dst, typedNil(v, vm.MapRefValue(ref)))
	}
	ref := v.Objects.AllocSmallMap(4)
	if record != nil {
		v.Objects.MapSet(ref, "city", vm.StringValue(record.City))
		v.Objects.MapSet(ref, "province", vm.StringValue(record.Region))
		v.Objects.MapSet(ref, "country", vm.StringValue(record.Country))
		v.Objects.MapSet(ref, "isp", vm.StringValue(record.Isp))
	} else {
		v.Objects.MapSet(ref, "city", vm.StringValue(""))
		v.Objects.MapSet(ref, "province", vm.StringValue(""))
		v.Objects.MapSet(ref, "country", vm.StringValue(""))
		v.Objects.MapSet(ref, "isp", vm.StringValue("unknown"))
	}
	return one(dst, vm.MapRefValue(ref))
}

func matchParamDType(typs []ast.DType, dt ast.DType) bool {
	if len(typs) == 0 {
		return true
	}
	for _, t := range typs {
		if t == dt {
			return true
		}
	}
	return false
}

func fastURLParse(v *vm.VM, urlStr string, dst []vm.Value) (int, error) {
	uu, ok, err := parseURLBounded(urlStr)
	if err != nil {
		return 0, err
	}
	if !ok {
		ref := v.Objects.AllocSmallMap(0)
		return pair(dst, typedNil(v, vm.MapRefValue(ref)), false)
	}
	paramsVal := parseURLQueryVM(v, uu.RawQuery)
	ref := v.Objects.AllocSmallMap(5)
	v.Objects.MapSet(ref, "scheme", vm.StringValue(uu.Scheme))
	v.Objects.MapSet(ref, "host", vm.StringValue(uu.Host))
	v.Objects.MapSet(ref, "port", vm.StringValue(uu.Port()))
	v.Objects.MapSet(ref, "path", vm.StringValue(uu.Path))
	v.Objects.MapSet(ref, "params", paramsVal)
	return pair(dst, vm.MapRefValue(ref), true)
}

func fastUserAgent(v *vm.VM, header string, dst []vm.Value) (int, error) {
	if len(header) > maxUserAgentInputBytes {
		return 0, fmt.Errorf("user_agent input exceeds max size %d bytes", maxUserAgentInputBytes)
	}
	parsed := parseUserAgentCached(header)
	ref := v.Objects.AllocSmallMap(8)
	v.Objects.MapSet(ref, "isMobile", vm.BoolValue(parsed.isMobile))
	v.Objects.MapSet(ref, "isBot", vm.BoolValue(parsed.isBot))
	v.Objects.MapSet(ref, "os", vm.StringValue(parsed.os))
	v.Objects.MapSet(ref, "browser", vm.StringValue(parsed.browser))
	v.Objects.MapSet(ref, "browserVer", vm.StringValue(parsed.browserVer))
	v.Objects.MapSet(ref, "engine", vm.StringValue(parsed.engine))
	v.Objects.MapSet(ref, "engineVer", vm.StringValue(parsed.engineVer))
	v.Objects.MapSet(ref, "ua", vm.StringValue(parsed.ua))
	return one(dst, vm.MapRefValue(ref))
}

func vmFmtArgsToAny(v *vm.VM, args []vm.Value, stackBuf *[8]any) []any {
	n := len(args)
	if n == 0 {
		return nil
	}
	var fmtArgs []any
	if n <= len(stackBuf) {
		fmtArgs = stackBuf[:n]
	} else {
		fmtArgs = make([]any, n)
	}
	var s *hostShapes
	var checkedShapes bool
	for i := 0; i < n; i++ {
		arg := args[i]
		switch arg.Kind {
		case vm.KindString:
			fmtArgs[i] = arg.Str
		case vm.KindInt:
			fmtArgs[i] = arg.Int()
		case vm.KindFloat:
			fmtArgs[i] = arg.Float()
		case vm.KindBool:
			fmtArgs[i] = arg.Bool()
		case vm.KindNil, vm.KindUnbound, vm.KindVoid:
			fmtArgs[i] = nil
		default:
			val, _ := v.Objects.ToAny(arg)
			if !checkedShapes {
				s = shapes(v, false)
				checkedShapes = true
			}
			if s != nil && (arg.Kind == vm.KindMap || arg.Kind == vm.KindList) {
				val, _ = s.restore(v, arg, val)
			}
			fmtArgs[i] = val
		}
	}
	return fmtArgs
}

func fastStrFmt(v *vm.VM, args, dst []vm.Value) (int, error) {
	if len(args) == 0 || args[0].Kind != vm.KindString {
		return 0, errors.New("param format with unsupported value type")
	}
	format := args[0].Str
	if len(args) == 1 && !strings.Contains(format, "%") {
		if len(format) > maxFmtOutputBytes {
			return 0, fmt.Errorf("strfmt output exceeds max size %d bytes", maxFmtOutputBytes)
		}
		return one(dst, args[0])
	}
	var stackBuf [8]any
	fmtArgs := vmFmtArgsToAny(v, args[1:], &stackBuf)
	out, err := boundedFormat("strfmt", format, fmtArgs)
	if err != nil {
		return 0, err
	}
	if err := chargeVMMemory(v, int64(len(out))); err != nil {
		return 0, err
	}
	return one(dst, vm.StringValue(out))
}

func fastPrintf(v *vm.VM, args []vm.Value) (int, error) {
	pv, _ := v.PrivateV2(PStdout)
	stdout, ok := pv.(io.Writer)
	if !ok || isNilContextValue(stdout) {
		return 0, nil
	}
	if len(args) == 0 || args[0].Kind != vm.KindString {
		return 0, errors.New("param format with unsupported value type")
	}
	format := args[0].Str
	if len(args) == 1 && !strings.Contains(format, "%") {
		if len(format) > maxFmtOutputBytes {
			return 0, fmt.Errorf("printf output exceeds max size %d bytes", maxFmtOutputBytes)
		}
		_, _ = io.WriteString(stdout, format)
		return 0, nil
	}
	var stackBuf [8]any
	fmtArgs := vmFmtArgsToAny(v, args[1:], &stackBuf)
	out, err := boundedFormat("printf", format, fmtArgs)
	if err != nil {
		return 0, err
	}
	_, _ = io.WriteString(stdout, out)
	return 0, nil
}

func fastTrigger(v *vm.VM, a []vm.Value) (int, error) {
	if !matchParamDType(FnTriggerDesc.Params[0].Typs, a[0].Kind.DType()) {
		return 0, errors.New("param result with unsupported value type")
	}
	resVal, _ := v.Objects.ToAny(a[0])
	s := shapes(v, false)
	var dimTags map[string]any
	if a[2].Kind == vm.KindMap {
		raw, _ := v.Objects.ToAny(a[2])
		if s != nil {
			raw, _ = s.restore(v, a[2], raw)
		}
		dimTags, _ = raw.(map[string]any)
		if err := validateContainer("trigger dimension_tags", dimTags, maxFmtOutputBytes, 0); err != nil {
			return 0, err
		}
	} else {
		dimTags = map[string]any{}
	}
	var relatedData map[string]any
	if a[3].Kind == vm.KindMap {
		raw, _ := v.Objects.ToAny(a[3])
		if s != nil {
			raw, _ = s.restore(v, a[3], raw)
		}
		relatedData, _ = raw.(map[string]any)
		if err := validateContainer("trigger related_data", relatedData, maxFmtOutputBytes, 0); err != nil {
			return 0, err
		}
	} else {
		relatedData = map[string]any{}
	}

	action, hasCtx, seErr := checkSideEffectFromVM(v, sideEffectTrigger, a[1].Str, map[string]any{
		"result":               resVal,
		"status":               a[1].Str,
		"dimension_tags":       dimTags,
		"related_data":         relatedData,
		"check_workspace_uuid": a[4].Str,
	})
	if seErr != nil {
		return 0, seErr
	}
	if action == execctx.SideEffectRecord {
		return 0, nil
	}

	if pv, ok := v.PrivateV2(PSession); ok && pv != nil {
		if sess, ok := pv.(*session.DecisionSession); ok && sess != nil && sess.Profile() != execctx.ProfileLegacy {
			var keepaliveSec int64
			if optVal, ok := v.PrivateV2(POptions); ok && optVal != nil {
				if o, ok := optVal.(*opt.Option); ok && o != nil && o.GetTriggerKeepalive() > 0 {
					keepaliveSec = int64(o.GetTriggerKeepalive())
				}
			}
			if _, trigErr := sess.StageTriggerWithKeepalive(taskContextFromVM(v), resVal, a[1].Str, dimTags, relatedData, a[4].Str, keepaliveSec); trigErr != nil {
				return 0, fmt.Errorf("trigger failed: %w", trigErr)
			}
			return 0, nil
		}
	}

	pv, ok := v.PrivateV2(PTrigger)
	if !ok {
		return 0, nil
	}
	tr, ok := pv.(*trigger.Trigger)
	if !ok || tr == nil {
		return 0, nil
	}
	if hasCtx {
		if err := tr.TriggerChecked(resVal, a[1].Str, dimTags, relatedData, a[4].Str); err != nil {
			return 0, fmt.Errorf("trigger failed: %w", err)
		}
		return 0, nil
	}
	tr.Trigger(resVal, a[1].Str, dimTags, relatedData, a[4].Str)
	return 0, nil
}

func fastPushLog(v *vm.VM, dataVal, idxVal vm.Value, dst []vm.Value) (int, error) {
	if !matchParamDType(FnPushLogDesc.Params[0].Typs, dataVal.Kind.DType()) {
		return 0, errors.New("param data with unsupported value type")
	}
	data, _ := v.Objects.ToAny(dataVal)
	if s := shapes(v, false); s != nil && (dataVal.Kind == vm.KindMap || dataVal.Kind == vm.KindList) {
		data, _ = s.restore(v, dataVal, data)
	}
	action, _, seErr := checkSideEffectFromVM(v, sideEffectPushLog, idxVal.Str, map[string]any{
		"index": idxVal.Str,
		"data":  data,
	})
	if seErr != nil {
		return 0, seErr
	}
	if action == execctx.SideEffectRecord {
		rec := map[string]any{
			"ok":       true,
			"accepted": int64(0),
			"recorded": true,
			"error":    "",
		}
		return one(dst, v.Objects.FromAny(rec, ast.Map))
	}

	pv, ok := v.PrivateV2(PLogWriter)
	if !ok {
		return 0, fmt.Errorf("missing context data named %s", PLogWriter)
	}
	writer, ok := pv.(logging.Writer)
	if !ok || isNilContextValue(writer) {
		return 0, fmt.Errorf("context data %s type is unexpected", PLogWriter)
	}
	result, pushErr := writer.Push(idxVal.Str, data)
	if pushErr != nil {
		result = map[string]any{
			"ok":       false,
			"accepted": int64(0),
			"error":    pushErr.Error(),
		}
	}
	val := v.Objects.FromAny(result, ast.Map)
	if result == nil {
		val = typedNil(v, val)
	}
	return one(dst, val)
}

func fastDQL(v *vm.VM, site *vm.CallSite, a []vm.Value, dst []vm.Value) (int, error) {
	pv, ok := v.PrivateV2(PDQLCli)
	if !ok {
		return 0, fmt.Errorf("missing context data named %s", PDQLCli)
	}
	dqlCli, ok := pv.(dql.DQL)
	if !ok || isNilContextValue(dqlCli) {
		return 0, fmt.Errorf("context data %s type is unexpected", PDQLCli)
	}
	runCtx := taskContextFromVM(v)
	if err := runCtx.Err(); err != nil {
		markDQLIncompleteFromVM(v, nil, err)
		return 0, err
	}

	query := a[0].Str
	qtype := a[1].Str
	limit := a[2].Int()
	offset := a[3].Int()
	slimit := a[4].Int()
	var timeRange []any
	if a[5].Kind == vm.KindList {
		raw, _ := v.Objects.ToAny(a[5])
		timeRange, _ = raw.([]any)
	} else {
		timeRange = []any{}
	}
	var uuids []string
	if a[6].Str != "" {
		uuids = []string{a[6].Str}
	}
	alignTime := a[7].Bool()
	disableSampling := a[8].Bool()

	_, only := site.RawExpr.PrivateData.(viewOnly)
	if isDetectDQLVM(v) {
		only = false
	}
	if provider, ok := dqlCli.(dql.DQLViewProvider); ok && only {
		view, queryErr := provider.QueryView(runCtx, dql.QueryRequest{
			Pos: site.RawExpr.NamePos, Query: query, QueryType: qtype, Limit: limit, Offset: offset, SLimit: slimit,
			TimeRange: timeRange, AlignTime: alignTime, DisableSampling: disableSampling, WorkspaceUUIDs: uuids,
		})
		if queryErr != nil {
			markDQLIncompleteFromVM(v, nil, queryErr)
			return 0, queryErr
		}
		if view == nil {
			err := errors.New("empty DQL view")
			markDQLIncompleteFromVM(v, nil, err)
			return 0, err
		}
		meta := map[string]any{"series": view, "status_code": view.StatusCode}
		if strings.TrimSpace(view.ErrorCode) != "" {
			meta["error_code"] = view.ErrorCode
		}
		if view.Message != "" {
			meta["message"] = view.Message
		}
		markDQLIncompleteFromVM(v, meta, nil)

		ref := v.Objects.AllocSmallMap(2)
		v.Objects.MapSet(ref, viewHandle, vm.IntValue(int64(v.Objects.AllocExternal(view))))
		v.Objects.MapSet(ref, "status_code", vm.IntValue(int64(view.StatusCode)))
		return one(dst, vm.MapRefValue(ref))
	}

	var (
		r    map[string]any
		qErr error
	)
	if ctxCli, ok := dqlCli.(dqlContextQuerier); ok {
		r, qErr = ctxCli.QueryContext(runCtx, site.RawExpr.NamePos, query, qtype, limit, offset, slimit, timeRange, alignTime, disableSampling, uuids...)
	} else {
		r, qErr = dqlCli.Query(site.RawExpr.NamePos, query, qtype, limit, offset, slimit, timeRange, alignTime, disableSampling, uuids...)
	}
	markDQLIncompleteFromVM(v, r, qErr)
	if qErr != nil {
		return 0, qErr
	}
	if view, ok := r["series"].(*dql.QueryView); ok && view != nil {
		if !only {
			rows := make([]any, len(view.Series))
			for i, sv := range view.Series {
				group := make([]any, sv.NumRows)
				for j, row := range sv.MaterializeLegacyRows() {
					group[j] = row
				}
				rows[i] = group
			}
			r = maps.Clone(r)
			r["series"] = rows
		} else {
			ref := v.Objects.AllocSmallMap(2)
			v.Objects.MapSet(ref, viewHandle, vm.IntValue(int64(v.Objects.AllocExternal(view))))
			if sc, ok := r["status_code"]; ok {
				v.Objects.MapSet(ref, "status_code", v.Objects.FromAny(ast.DectDataType(sc)))
			}
			return one(dst, vm.MapRefValue(ref))
		}
	}
	return one(dst, toDQLVMValue(v, r))
}

// Mirror doCast without converting values to interface{} or traversing
// containers (the permissive scalar conversions return zero for those).
func castVM(x vm.Value, target string) vm.Value {
	switch strings.ToLower(target) {
	case "int":
		if x.Kind == vm.KindString {
			if n, err := strconv.ParseInt(x.Str, 10, 64); err == nil {
				return vm.IntValue(n)
			}
			if f, err := strconv.ParseFloat(x.Str, 64); err == nil {
				return vm.IntValue(int64(f))
			}
		}
		return vm.IntValue(x.AsInt())
	case "float":
		if x.Kind == vm.KindString {
			if f, err := strconv.ParseFloat(x.Str, 64); err == nil {
				return vm.FloatValue(f)
			}
		}
		return vm.FloatValue(x.AsFloat())
	case "bool":
		if x.Kind == vm.KindString {
			b, _ := strconv.ParseBool(x.Str)
			return vm.BoolValue(b)
		}
		return vm.BoolValue(x.AsFloat() != 0)
	case "str":
		switch x.Kind {
		case vm.KindString:
			return x
		case vm.KindFloat:
			return vm.StringValue(strconv.FormatFloat(x.Float(), 'f', -1, 64))
		case vm.KindInt:
			return vm.StringValue(strconv.FormatInt(x.Int(), 10))
		case vm.KindBool:
			return vm.StringValue(strconv.FormatBool(x.Bool()))
		}
		return vm.StringValue("")
	}
	return vm.NilValue()
}

func arbiterGrokRawToVM(raw string, kind grok.ValueKind) vm.Value {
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

func skipArbiterJSONWS(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

func skipArbiterJSONString(s string, i int) (end int, hasEsc bool, ok bool) {
	if i >= len(s) || s[i] != '"' {
		return i, false, false
	}
	i++
	for i < len(s) {
		c := s[i]
		if c == '"' {
			return i + 1, hasEsc, true
		}
		if c == '\\' {
			hasEsc = true
			i += 2
			continue
		}
		i++
	}
	return i, hasEsc, false
}

func parseJSONHex4(s string, i int) (rune, bool) {
	if i+4 > len(s) {
		return 0, false
	}
	var v rune
	for j := 0; j < 4; j++ {
		c := s[i+j]
		var d rune
		switch {
		case c >= '0' && c <= '9':
			d = rune(c - '0')
		case c >= 'a' && c <= 'f':
			d = rune(c - 'a' + 10)
		case c >= 'A' && c <= 'F':
			d = rune(c - 'A' + 10)
		default:
			return 0, false
		}
		v = (v << 4) | d
	}
	return v, true
}

// unescapeLoadJSONString decodes a quoted JSON string matching encoding/json and
// goccy/go-json escape and UTF-16 surrogate semantics (lone surrogates emit
// U+FFFD without consuming a following non-low-surrogate \uXXXX escape).
func unescapeLoadJSONString(raw string) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", false
	}
	inner := raw[1 : len(raw)-1]
	var stack [128]byte
	var dst []byte
	if len(inner) <= len(stack) {
		dst = stack[:0]
	} else {
		dst = make([]byte, 0, len(inner))
	}
	for i := 0; i < len(inner); {
		c := inner[i]
		if c != '\\' {
			dst = append(dst, c)
			i++
			continue
		}
		if i+1 >= len(inner) {
			return "", false
		}
		switch inner[i+1] {
		case '"', '\\', '/':
			dst = append(dst, inner[i+1])
			i += 2
		case 'b':
			dst = append(dst, '\b')
			i += 2
		case 'f':
			dst = append(dst, '\f')
			i += 2
		case 'n':
			dst = append(dst, '\n')
			i += 2
		case 'r':
			dst = append(dst, '\r')
			i += 2
		case 't':
			dst = append(dst, '\t')
			i += 2
		case 'u':
			r, ok := parseJSONHex4(inner, i+2)
			if !ok {
				return "", false
			}
			i += 6
			if r >= 0xD800 && r < 0xDC00 && i+6 <= len(inner) && inner[i] == '\\' && inner[i+1] == 'u' {
				if lo, okLo := parseJSONHex4(inner, i+2); okLo && lo >= 0xDC00 && lo < 0xE000 {
					r = ((r - 0xD800) << 10) | (lo - 0xDC00) + 0x10000
					i += 6
				}
			}
			dst = utf8.AppendRune(dst, r)
		default:
			return "", false
		}
	}
	return string(dst), true
}

func unescapeArbiterJSONString(raw string, firstWins bool) (string, bool) {
	if firstWins {
		return gjson.Parse(raw).Str, true
	}
	return unescapeLoadJSONString(raw)
}

// parseArbiterJSONToVM parses a JSON document directly into VM ObjectStore
// containers (AllocSmallMap + MapSet for objects) without intermediate Go
// map[string]any / []any heap allocations.
// When firstWins is true (gjson path), duplicate object keys preserve the
// first occurrence and string escapes use gjson's decoder; when false
// (load_json path), duplicate keys use last-wins and escaped strings decode
// via goccy/go-json for exact Legacy parity.
func parseArbiterJSONToVM(store *vm.ObjectStore, s string, firstWins bool) (vm.Value, bool) {
	val, nextI, ok := parseArbiterJSONValToVM(store, s, 0, firstWins)
	if !ok {
		return vm.NilValue(), false
	}
	if skipArbiterJSONWS(s, nextI) != len(s) {
		return vm.NilValue(), false
	}
	return val, true
}

func parseArbiterJSONValToVM(store *vm.ObjectStore, s string, i int, firstWins bool) (vm.Value, int, bool) {
	i = skipArbiterJSONWS(s, i)
	if i >= len(s) {
		return vm.NilValue(), i, false
	}
	switch s[i] {
	case '{':
		i = skipArbiterJSONWS(s, i+1)
		if i < len(s) && s[i] == '}' {
			ref := store.AllocSmallMap(0)
			return vm.MapRefValue(ref), i + 1, true
		}
		ref := store.AllocSmallMap(4)
		for i < len(s) {
			if s[i] != '"' {
				return vm.NilValue(), i, false
			}
			kEndQuote, hasEsc, ok := skipArbiterJSONString(s, i)
			if !ok {
				return vm.NilValue(), i, false
			}
			var key string
			if !hasEsc {
				key = s[i+1 : kEndQuote-1]
			} else {
				var okU bool
				key, okU = unescapeArbiterJSONString(s[i:kEndQuote], firstWins)
				if !okU {
					return vm.NilValue(), i, false
				}
			}
			i = skipArbiterJSONWS(s, kEndQuote)
			if i >= len(s) || s[i] != ':' {
				return vm.NilValue(), i, false
			}
			val, nextI, ok := parseArbiterJSONValToVM(store, s, i+1, firstWins)
			if !ok {
				return vm.NilValue(), nextI, false
			}
			if firstWins {
				if _, exists := store.MapGet(ref, key); !exists {
					store.MapSet(ref, key, val)
				}
			} else {
				store.MapSet(ref, key, val)
			}
			i = skipArbiterJSONWS(s, nextI)
			if i >= len(s) {
				return vm.NilValue(), i, false
			}
			if s[i] == '}' {
				return vm.MapRefValue(ref), i + 1, true
			}
			if s[i] != ',' {
				return vm.NilValue(), i, false
			}
			i = skipArbiterJSONWS(s, i+1)
		}
		return vm.NilValue(), i, false

	case '[':
		i = skipArbiterJSONWS(s, i+1)
		if i < len(s) && s[i] == ']' {
			ref, _ := store.AllocList(0)
			return vm.ListRefValue(ref), i + 1, true
		}
		ref, list := store.AllocList(4)
		for i < len(s) {
			val, nextI, ok := parseArbiterJSONValToVM(store, s, i, firstWins)
			if !ok {
				return vm.NilValue(), nextI, false
			}
			list = append(list, val)
			i = skipArbiterJSONWS(s, nextI)
			if i >= len(s) {
				return vm.NilValue(), i, false
			}
			if s[i] == ']' {
				store.SetList(ref, list)
				return vm.ListRefValue(ref), i + 1, true
			}
			if s[i] != ',' {
				return vm.NilValue(), i, false
			}
			i = skipArbiterJSONWS(s, i+1)
		}
		return vm.NilValue(), i, false

	case '"':
		endQuote, hasEsc, ok := skipArbiterJSONString(s, i)
		if !ok {
			return vm.NilValue(), i, false
		}
		if !hasEsc {
			return vm.StringValue(s[i+1 : endQuote-1]), endQuote, true
		}
		unesc, okU := unescapeArbiterJSONString(s[i:endQuote], firstWins)
		if !okU {
			return vm.NilValue(), i, false
		}
		return vm.StringValue(unesc), endQuote, true

	case 't':
		if i+4 <= len(s) && s[i:i+4] == "true" {
			return vm.BoolValue(true), i + 4, true
		}
		return vm.NilValue(), i, false

	case 'f':
		if i+5 <= len(s) && s[i:i+5] == "false" {
			return vm.BoolValue(false), i + 5, true
		}
		return vm.NilValue(), i, false

	case 'n':
		if i+4 <= len(s) && s[i:i+4] == "null" {
			return vm.NilValue(), i + 4, true
		}
		return vm.NilValue(), i, false

	default:
		if (s[i] < '0' || s[i] > '9') && s[i] != '-' {
			return vm.NilValue(), i, false
		}
		start := i
		i++
		for i < len(s) {
			c := s[i]
			if (c >= '0' && c <= '9') || c == '.' || c == 'e' || c == 'E' || c == '+' || c == '-' {
				i++
				continue
			}
			switch c {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				goto doneNum
			default:
				return vm.NilValue(), i, false
			}
		}
	doneNum:
		f, err := strconv.ParseFloat(s[start:i], 64)
		if err != nil {
			return vm.NilValue(), i, false
		}
		return vm.FloatValue(f), i, true
	}
}
