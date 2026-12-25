package funcs

import (
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/goccy/go-json"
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
			case "dql":
				spec.RawInvoke = dqlBridge(spec.RawInvoke)
			case "len", "cast", "lowercase", "uppercase", "str_join", "valid_json", "gjson", "load_json", "dump_json",
				"grok", "match", "replace", "cidr", "parse_date", "parse_duration", "parse_int", "format_int",
				"b64enc", "b64dec", "hash", "dql_series_get", "dql_series_first", "value_type", "exit":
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
					n := 0
					for _, arg := range e.ParamNormalized {
						if arg != nil {
							e.Param[n] = arg
							n++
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
	// Only grok can omit an interior argument. Defaults are scalar
	// constants or a read-only empty pattern map (ref 0).
	var a [4]vm.Value
	params := standardFuncs[site.Name].Desc.Params
	input := 0
	for i, p := range params {
		if site.RawExpr.ParamNormalized[i] == nil {
			switch site.Name {
			case "match":
				a[i] = vm.IntValue(1)
			case "grok":
				if i == 2 {
					a[i] = vm.MapRefValue(0)
				} else {
					a[i] = vm.BoolValue(true)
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
	case "str_join":
		list, _ := v.Objects.ListSlice(x)
		var b strings.Builder
		wrote := false
		for _, elem := range list {
			if elem.Kind == vm.KindString {
				if wrote {
					b.WriteString(y.Str)
				}
				b.WriteString(elem.Str)
				wrote = true
			}
		}
		return one(dst, vm.StringValue(b.String()))
	case "cast":
		return one(dst, castVM(x, y.Str))
	case "b64enc":
		return one(dst, vm.StringValue(base64.StdEncoding.EncodeToString([]byte(x.Str))))
	case "b64dec":
		data, err := base64.StdEncoding.DecodeString(x.Str)
		if err != nil {
			return pair(dst, vm.StringValue(""), false)
		}
		return pair(dst, vm.StringValue(string(data)), true)
	case "hash":
		return one(dst, vm.StringValue(hashText(x.Str, y.Str)))
	case "valid_json":
		return one(dst, vm.BoolValue(gjson.Valid(x.Str)))
	case "gjson":
		r := gjson.Get(x.Str, y.Str)
		if !r.Exists() || !gjson.Valid(x.Str) {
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
			val = v.Objects.FromAny(ast.DectDataType(r.Value()))
		default:
			return pair(dst, vm.NilValue(), false)
		}
		return pair(dst, val, true)
	case "load_json":
		var obj any
		if json.Unmarshal([]byte(x.Str), &obj) != nil {
			return pair(dst, vm.NilValue(), false)
		}
		return pair(dst, v.Objects.FromAny(ast.DectDataType(obj)), true)
	case "dump_json":
		obj, _ := v.Objects.ToAny(x)
		if s := shapes(v, false); s != nil {
			obj, _ = s.restore(v, x, obj)
		}
		data, ok := dumpJSON(obj, y.Str)
		return pair(dst, vm.StringValue(data), ok)
	case "parse_date":
		n, err := TimestampHandle(x.Str, y.Str)
		return pair(dst, vm.IntValue(n), err == nil)
	case "parse_duration":
		d, err := time.ParseDuration(x.Str)
		return pair(dst, vm.IntValue(d.Nanoseconds()), err == nil)
	case "parse_int":
		n, err := strconv.ParseInt(x.Str, int(y.Int()), 64)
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
		return pair(dst, vm.StringValue(re.ReplaceAllString(x.Str, a[2].Str)), true)
	case "match":
		re, err := regexpCache.Get(y.Str)
		if err != nil {
			return 0, err
		}
		matches := re.FindAllStringSubmatch(x.Str, int(a[2].Int()))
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
		re, err := lookupGrok(y.Str, extra)
		if err != nil {
			return 0, err
		}
		if re != nil {
			names := re.MatchNames()
			if re.WithTypeInfo() {
				if fields, err := re.RunWithTypeInfo(x.Str, a[3].Bool()); err == nil {
					ref, result := v.Objects.AllocMap(len(names))
					for i, key := range names {
						result[key] = v.Objects.FromAny(ast.DectDataType(fields[i]))
					}
					return pair(dst, vm.MapRefValue(ref), true)
				}
			} else if fields, err := re.Run(x.Str, a[3].Bool()); err == nil {
				ref, result := v.Objects.AllocMap(len(names))
				for i, key := range names {
					result[key] = vm.StringValue(fields[i])
				}
				return pair(dst, vm.MapRefValue(ref), true)
			}
		}
		ref, _ := v.Objects.AllocMap(0)
		return pair(dst, typedNil(v, vm.MapRefValue(ref)), false)
	case "dql_series_get", "dql_series_first":
		return one(dst, vmSeries(v, x, y.Str, site.Name == "dql_series_first"))
	}
	return 0, fmt.Errorf("unsupported func: %s", site.Name)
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
