package funcs

import (
	"context"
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

	"github.com/GuanceCloud/grok"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/logging"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/tidwall/gjson"
)

// Keep the identities of the original builtins. An override under a standard
// name must still go through its caller-supplied check and implementation.
var standardFuncs = maps.Clone(Funcs)
var defaultRegistry = sync.OnceValue(func() *vm.FunctionRegistry { return buildRegistry(standardFuncs) })

// BuildArbiterVMRegistry returns an immutable registry for the supplied set.
// A nil map selects the standard library. A non-nil map is a complete allowlist.
func BuildArbiterVMRegistry(fnMap map[string]*runtimev2.Fn) *vm.FunctionRegistry {
	if fnMap == nil || maps.Equal(fnMap, standardFuncs) {
		return defaultRegistry()
	}
	return buildRegistry(fnMap)
}

func buildRegistry(fns map[string]*runtimev2.Fn) *vm.FunctionRegistry {
	b := vm.NewRegistryBuilder()
	for name, fn := range fns {
		if name == "" || fn == nil || fn.Call == nil {
			continue
		}
		effects := vm.EffectPure
		switch name {
		case "http_request", "dql", "call_func", "push_log":
			effects = vm.EffectNetwork
		case "trigger":
			effects = vm.EffectTrigger
		case "time_now", "printf", "setopt", "geoip", "dql_timerange_get":
			effects = vm.EffectNonDet
		}
		wrapped := *fn
		wrapped.Call = hostCall(fn.Call)
		spec := vm.NewLegacyV2FnSpec(name, &wrapped, effects)
		if standardFuncs[name] == fn {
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
			l, _ := v.Objects.ListSlice(x)
			n = len(l)
		case vm.KindMap:
			m, _ := v.Objects.GetMap(x.Ref)
			n = len(m)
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
		list, _ := v.Objects.ListSlice(x)
		r, err := joinVMStringsBounded(list, y.Str)
		if err != nil {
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
		if m, ok := v.Objects.GetMap(x.Ref); ok {
			delete(m, y.Str)
		}
		return 0, nil
	case "time_now":
		return one(dst, vm.IntValue(currentTimestamp(x.Str)))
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
		return one(dst, vm.StringValue(r))
	case "b64dec":
		data, ok, err := b64DecodeBounded(x.Str)
		if err != nil {
			return 0, err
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
			rawVal := r.Value()
			if r.IsObject() {
				if _, ok := rawVal.(map[string]any); !ok {
					return pair(dst, vm.NilValue(), false)
				}
			} else if _, ok := rawVal.([]any); !ok {
				return pair(dst, vm.NilValue(), false)
			}
			val = v.Objects.FromAny(ast.DectDataType(rawVal))
		default:
			return pair(dst, vm.NilValue(), false)
		}
		return pair(dst, val, true)
	case "load_json":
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
		return pair(dst, vm.StringValue(data), ok)
	case "parse_date":
		n, err := TimestampHandle(x.Str, y.Str)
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
		re, err := regexpCache.Get(y.Str)
		if err != nil {
			return pair(dst, x, false)
		}
		replaced, ok := boundedReplaceAllString(re, x.Str, a[2].Str)
		if !ok {
			return 0, fmt.Errorf("replace output exceeds max size %d bytes", maxReplaceOutputBytes)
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
			m, _ := v.Objects.GetMap(a[2].Ref)
			var extra map[string]string
			for k, elem := range m {
				if elem.Kind == vm.KindString {
					if extra == nil {
						extra = make(map[string]string, len(m))
					}
					extra[k] = elem.Str
				}
			}
			re, err = lookupGrok(y.Str, extra)
			if err != nil {
				return 0, err
			}
		}
		if re != nil {
			if re.MatchCount() == 0 {
				if _, err := re.RunTo(x.Str, a[3].Bool(), nil); err == nil {
					ref, _ := v.Objects.AllocMap(0)
					return pair(dst, vm.MapRefValue(ref), true)
				}
			} else if re.WithTypeInfo() {
				bufPtr, buf := acquireArbiterGrokAnyBuf()
				if fields, err := re.RunWithTypeInfoTo(x.Str, a[3].Bool(), buf); err == nil {
					ref, result := v.Objects.AllocMap(len(fields))
					for i, fv := range fields {
						result[re.MatchName(i)] = arbiterGrokScalarToVM(fv)
					}
					releaseArbiterGrokAnyBuf(bufPtr, fields)
					return pair(dst, vm.MapRefValue(ref), true)
				}
				releaseArbiterGrokAnyBuf(bufPtr, buf)
			} else {
				bufPtr, buf := acquireArbiterGrokStrBuf()
				if fields, err := re.RunTo(x.Str, a[3].Bool(), buf); err == nil {
					ref, result := v.Objects.AllocMap(len(fields))
					for i, fv := range fields {
						result[re.MatchName(i)] = vm.StringValue(fv)
					}
					releaseArbiterGrokStrBuf(bufPtr, fields)
					return pair(dst, vm.MapRefValue(ref), true)
				}
				releaseArbiterGrokStrBuf(bufPtr, buf)
			}
		}
		ref, _ := v.Objects.AllocMap(0)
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

func fastAppend(v *vm.VM, args, dst []vm.Value) (int, error) {
	if len(args) == 0 || args[0].Kind != vm.KindList {
		return 0, errors.New("param li with unsupported value type")
	}
	src, _ := v.Objects.ListSlice(args[0])
	if len(args) == 1 && len(src) == 0 {
		if s := shapes(v, false); s != nil && s.nilContainers[args[0]] {
			return one(dst, typedNil(v, vm.ListRefValue(v.Objects.PutList(nil))))
		}
	}
	out := make([]vm.Value, len(src)+len(args)-1)
	copy(out, src)
	copy(out[len(src):], args[1:])
	return one(dst, vm.ListRefValue(v.Objects.PutList(out)))
}

func fastGeoIP(v *vm.VM, ipStr string, dst []vm.Value) (int, error) {
	var db ipdb.IPdb
	if pv, ok := v.PrivateV2(PGeoIPDB); ok {
		if d, ok := pv.(ipdb.IPdb); ok {
			db = d
		}
	}
	if db == nil || isNilContextValue(db) {
		ref, _ := v.Objects.AllocMap(0)
		return one(dst, vm.MapRefValue(ref))
	}
	record, err := db.Geo(ipStr)
	if err != nil {
		ref, _ := v.Objects.AllocMap(0)
		return one(dst, typedNil(v, vm.MapRefValue(ref)))
	}
	ref, m := v.Objects.AllocMap(4)
	if record != nil {
		m["city"] = vm.StringValue(record.City)
		m["province"] = vm.StringValue(record.Region)
		m["country"] = vm.StringValue(record.Country)
		m["isp"] = vm.StringValue(record.Isp)
	} else {
		m["city"] = vm.StringValue("")
		m["province"] = vm.StringValue("")
		m["country"] = vm.StringValue("")
		m["isp"] = vm.StringValue("unknown")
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
		ref, _ := v.Objects.AllocMap(0)
		return pair(dst, typedNil(v, vm.MapRefValue(ref)), false)
	}
	paramsVal := parseURLQueryVM(v, uu.RawQuery)
	ref, res := v.Objects.AllocMap(5)
	res["scheme"] = vm.StringValue(uu.Scheme)
	res["host"] = vm.StringValue(uu.Host)
	res["port"] = vm.StringValue(uu.Port())
	res["path"] = vm.StringValue(uu.Path)
	res["params"] = paramsVal
	return pair(dst, vm.MapRefValue(ref), true)
}

func fastUserAgent(v *vm.VM, header string, dst []vm.Value) (int, error) {
	if len(header) > maxUserAgentInputBytes {
		return 0, fmt.Errorf("user_agent input exceeds max size %d bytes", maxUserAgentInputBytes)
	}
	parsed := parseUserAgentCached(header)
	ref, res := v.Objects.AllocMap(8)
	res["isMobile"] = vm.BoolValue(parsed.isMobile)
	res["isBot"] = vm.BoolValue(parsed.isBot)
	res["os"] = vm.StringValue(parsed.os)
	res["browser"] = vm.StringValue(parsed.browser)
	res["browserVer"] = vm.StringValue(parsed.browserVer)
	res["engine"] = vm.StringValue(parsed.engine)
	res["engineVer"] = vm.StringValue(parsed.engineVer)
	res["ua"] = vm.StringValue(parsed.ua)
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
	pv, ok := v.PrivateV2(PTrigger)
	if !ok {
		return 0, nil
	}
	tr, ok := pv.(*trigger.Trigger)
	if !ok || tr == nil {
		return 0, nil
	}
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
	tr.Trigger(resVal, a[1].Str, dimTags, relatedData, a[4].Str)
	return 0, nil
}

func fastPushLog(v *vm.VM, dataVal, idxVal vm.Value, dst []vm.Value) (int, error) {
	pv, ok := v.PrivateV2(PLogWriter)
	if !ok {
		return 0, fmt.Errorf("missing context data named %s", PLogWriter)
	}
	writer, ok := pv.(logging.Writer)
	if !ok || isNilContextValue(writer) {
		return 0, fmt.Errorf("context data %s type is unexpected", PLogWriter)
	}
	if !matchParamDType(FnPushLogDesc.Params[0].Typs, dataVal.Kind.DType()) {
		return 0, errors.New("param data with unsupported value type")
	}
	data, _ := v.Objects.ToAny(dataVal)
	if s := shapes(v, false); s != nil && (dataVal.Kind == vm.KindMap || dataVal.Kind == vm.KindList) {
		data, _ = s.restore(v, dataVal, data)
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
	if provider, ok := dqlCli.(dql.DQLViewProvider); ok && only {
		view, queryErr := provider.QueryView(context.Background(), dql.QueryRequest{
			Pos: site.RawExpr.NamePos, Query: query, QueryType: qtype, Limit: limit, Offset: offset, SLimit: slimit,
			TimeRange: timeRange, AlignTime: alignTime, DisableSampling: disableSampling, WorkspaceUUIDs: uuids,
		})
		if queryErr != nil {
			return 0, queryErr
		}
		if view == nil {
			return 0, errors.New("empty DQL view")
		}
		ref, m := v.Objects.AllocMap(2)
		m[viewHandle] = vm.IntValue(int64(v.Objects.AllocExternal(view)))
		m["status_code"] = vm.IntValue(int64(view.StatusCode))
		return one(dst, vm.MapRefValue(ref))
	}

	r, qErr := dqlCli.Query(site.RawExpr.NamePos, query, qtype, limit, offset, slimit, timeRange, alignTime, disableSampling, uuids...)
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
			ref, m := v.Objects.AllocMap(2)
			m[viewHandle] = vm.IntValue(int64(v.Objects.AllocExternal(view)))
			if sc, ok := r["status_code"]; ok {
				m["status_code"] = v.Objects.FromAny(ast.DectDataType(sc))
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

func arbiterGrokScalarToVM(fv any) vm.Value {
	switch val := fv.(type) {
	case string:
		return vm.StringValue(val)
	case int64:
		return vm.IntValue(val)
	case float64:
		return vm.FloatValue(val)
	case bool:
		return vm.BoolValue(val)
	default:
		return vm.NilValue()
	}
}
