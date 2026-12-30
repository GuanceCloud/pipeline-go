package funcs

import (
	"maps"
	"slices"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

// V2 observes typed nil containers as null in JSON, but as maps/lists
// for indexing, len and value_type. Keep real VM containers and remember
// only the exceptional Go representations for host calls.
type hostShapes struct {
	nilContainers map[vm.Value]bool
	emptyGroups   map[uint32][]int
	nilSeries     map[uint32]bool
	intStatus     map[uint32]bool
}

func shapes(v *vm.VM, create bool) *hostShapes {
	for _, obj := range v.Objects.Externals {
		if s, ok := obj.(*hostShapes); ok {
			return s
		}
	}
	if !create {
		return nil
	}
	s := &hostShapes{}
	v.Objects.AllocExternal(s)
	return s
}

func typedNil(v *vm.VM, x vm.Value) vm.Value {
	s := shapes(v, true)
	if s.nilContainers == nil {
		s.nilContainers = make(map[vm.Value]bool)
	}
	s.nilContainers[x] = true
	return x
}

func (s *hostShapes) restore(v *vm.VM, x vm.Value, raw any) (any, bool) {
	// A DQL response has four container levels above the tags map.
	// Bound the traversal even if the script created circular aliases.
	return s.restoreAt(v, x, raw, 4)
}

func (s *hostShapes) restoreAt(v *vm.VM, x vm.Value, raw any, depth int) (any, bool) {
	switch data := raw.(type) {
	case map[string]any:
		if len(data) == 0 && s.nilContainers[x] {
			return map[string]any(nil), true
		}
		if s.intStatus[x.Ref] {
			if n, ok := data["status_code"].(int64); ok {
				data["status_code"] = int(n)
			}
		}
		if depth == 0 || len(s.nilContainers) == 0 {
			return raw, false
		}
		var out map[string]any
		v.Objects.MapRange(x.Ref, func(k string, field vm.Value) bool {
			if field.Kind != vm.KindMap && field.Kind != vm.KindList {
				return true
			}
			value, changed := s.restoreAt(v, field, data[k], depth-1)
			if k == "series" && s.nilSeries[x.Ref] {
				if list, ok := data[k].([]any); ok && len(list) == 0 {
					value, changed = []any(nil), true
				}
			}
			if changed {
				if out == nil {
					out = maps.Clone(data)
				}
				out[k] = value
			}
			return true
		})
		if out != nil {
			return out, true
		}
	case []any:
		if len(data) == 0 && s.nilContainers[x] {
			return []any(nil), true
		}
		if depth == 0 || len(s.nilContainers) == 0 {
			return raw, false
		}
		// Copy only the paths containing nils. Otherwise the bridge would
		// overwrite the original tracked slice during write-back.
		var out []any
		elems, _ := v.Objects.ListReadOnly(x)
		for i, elem := range elems {
			if i >= len(data) || (elem.Kind != vm.KindList && elem.Kind != vm.KindMap) {
				continue
			}
			if value, changed := s.restoreAt(v, elem, data[i], depth-1); changed {
				if out == nil {
					out = slices.Clone(data)
				}
				out[i] = value
			}
		}
		// Empty slices lack stable pointer identity across bridge calls.
		for _, i := range s.emptyGroups[x.Ref] {
			if i >= len(data) {
				continue
			}
			if group, ok := data[i].([]any); ok && len(group) == 0 {
				if out == nil {
					out = slices.Clone(data)
				}
				out[i] = []any(nil)
			}
		}
		if out != nil {
			return out, true
		}
	}
	return raw, false
}

func hostCall(call runtimev2.FnCall) runtimev2.FnCall {
	return func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		host, ok := ctx.Host().(*vm.VM)
		if !ok {
			return call(ctx, expr)
		}
		s := shapes(host, false)
		if s == nil {
			return call(ctx, expr)
		}
		// Do not let the bridge mistake a presentation-only change for
		// reassignment of the original VM local.
		type saved struct {
			local *runtime.Varb
			value any
		}
		var original []saved
		ctx.RangeCurrentStack(func(name string, local *runtime.Varb) bool {
			if local.DType == ast.Map || local.DType == ast.List {
				if x, ok := host.GetLocal(name); ok {
					if value, changed := s.restore(host, x, local.Value); changed {
						original = append(original, saved{local, local.Value})
						local.Value = value
					}
				}
			}
			return true
		})
		err := call(ctx, expr)
		for _, prev := range original {
			prev.local.Value = prev.value
		}
		return err
	}
}

// The bridge normally normalizes every Go int to int64. For a DQL map
// passed on to trigger or push_log, retain the original status_code type.
// A call-local site copy avoids mutating a shared compiled expression.
type dqlOutput struct {
	site *vm.CallSite
}

func dqlBridge(raw vm.RawBuiltinFunc) vm.RawBuiltinFunc {
	return func(host *vm.VM, site *vm.CallSite) (int, error) {
		if _, ok := site.RawExpr.PrivateData.(viewOnly); ok {
			return raw(host, site)
		}
		local, expr := *site, *site.RawExpr
		expr.PrivateData = dqlOutput{site}
		local.RawExpr = &expr
		_, err := raw(host, &local)
		if err != nil {
			return 0, err
		}
		return 1, nil
	}
}

func (out dqlOutput) write(host *vm.VM, result map[string]any) {
	host.SetCallResult(out.site, 0, toDQLVMValue(host, result))
}

func toDQLVMValue(host *vm.VM, result map[string]any) vm.Value {
	value := host.Objects.FromAny(result, ast.Map)
	if result == nil {
		return typedNil(host, value)
	}
	if _, ok := result["status_code"].(int); ok {
		s := shapes(host, true)
		if s.intStatus == nil {
			s.intStatus = map[uint32]bool{}
		}
		s.intStatus[value.Ref] = true
	}
	// getSeries distinguishes an empty result from a missing series,
	// and an omitted tags map from an explicitly empty object.
	if series, ok := result["series"].([]any); ok {
		list, _ := host.Objects.MapGet(value.Ref, "series")
		if series == nil {
			typedNil(host, list)
			s := shapes(host, true)
			if s.nilSeries == nil {
				s.nilSeries = map[uint32]bool{}
			}
			s.nilSeries[value.Ref] = true
		}
		groups, _ := host.Objects.ListReadOnly(list)
		for i, group := range series {
			if i >= len(groups) {
				break
			}
			points, _ := host.Objects.ListReadOnly(groups[i])
			for j, point := range getList(group) {
				if j >= len(points) {
					break
				}
				if tags, ok := getMap(point)["tags"].(map[string]any); ok && tags == nil {
					tagsVal, _ := host.Objects.MapGet(points[j].Ref, "tags")
					typedNil(host, tagsVal)
				}
			}
		}
	}
	return value
}
