package funcs

import (
	"math"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

var FnDQLSeriesGetDesc = runtimev2.FnDesc{
	Name: "dql_series_get",
	Desc: "get series data",
	Params: []*runtimev2.Param{
		{
			Name: "series",
			Desc: "dql query result",
			Typs: []ast.DType{ast.Map},
		},
		{
			Name: "name",
			Desc: "column or tag name",
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "specified column or tag value for the series",
			Typs: []ast.DType{ast.List},
		},
	},
}

var FnDQLSeriesFirstDesc = runtimev2.FnDesc{
	Name: "dql_series_first",
	Desc: "get the first column or tag value from series data",
	Params: []*runtimev2.Param{
		{
			Name: "series",
			Desc: "dql query result",
			Typs: []ast.DType{ast.Map},
		},
		{
			Name: "name",
			Desc: "column or tag name",
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "first specified column or tag value for the series",
			Typs: []ast.DType{ast.Bool, ast.Int, ast.Float, ast.String, ast.List, ast.Map, ast.Nil},
		},
	},
}

func FnDQLSeriesGetCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnDQLSeriesGetDesc.Params)
}

func FnDQLSeriesFirstCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnDQLSeriesFirstDesc.Params)
}

func FnDQLSeriesGet(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	dqlResult, err := runtimev2.GetParamMap(ctx, expr, FnDQLSeriesGetDesc.Params, 0)
	if err != nil {
		return err
	}
	name, err := runtimev2.GetParamString(ctx, expr, FnDQLSeriesGetDesc.Params, 1)
	if err != nil {
		return err
	}

	var result []any
	if view := attachedView(ctx, dqlResult); view != nil {
		result = make([]any, len(view.Series))
		for i, series := range view.Series {
			col, tag := series.Field(name)
			var values []any
			if series.NumRows > 0 {
				values = make([]any, series.NumRows)
			}
			for j := range values {
				if col != nil {
					values[j] = col.Value(j)
				} else {
					values[j] = tag
				}
			}
			result[i] = values
		}
	} else {
		result = dqlSeriesValues(dqlResult, name)
	}
	ctx.Regs.ReturnAppend(runtimev2.V{T: ast.List, V: result})

	return nil
}

func FnDQLSeriesFirst(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	dqlResult, err := runtimev2.GetParamMap(ctx, expr, FnDQLSeriesFirstDesc.Params, 0)
	if err != nil {
		return err
	}
	name, err := runtimev2.GetParamString(ctx, expr, FnDQLSeriesFirstDesc.Params, 1)
	if err != nil {
		return err
	}

	var v any
	if view := attachedView(ctx, dqlResult); view != nil {
		for _, series := range view.Series {
			if series.NumRows == 0 {
				continue
			}
			col, tag := series.Field(name)
			if col != nil {
				v = col.Value(0)
			} else {
				v = tag
			}
			break
		}
	} else {
		v = dqlSeriesFirstValue(dqlResult, name)
	}
	v, typ := ast.DectDataType(v)
	if typ == ast.Invalid {
		v, typ = nil, ast.Nil
	}
	ctx.Regs.ReturnAppend(runtimev2.V{T: typ, V: v})

	return nil
}

func dqlSeriesValues(dqlResult map[string]any, name string) []any {
	vecVec := []any{}

	series := dqlResult["series"]

	for _, v := range getList(series) {
		tagOrCol := -1
		s0 := getList(v)

		var vec []any
		for _, elem := range s0 {
			elemMap := getMap(elem)
			switch tagOrCol {
			case -1:
				if v, ok := elemMap["columns"]; ok {
					colMap := getMap(v)
					if v, ok := colMap[name]; ok {
						vec = append(vec, v)
						tagOrCol = 0
						continue
					}
				}
				if v, ok := elemMap["tags"]; ok {
					tagMap := getMap(v)
					if v, ok := tagMap[name]; ok {
						vec = append(vec, v)
						tagOrCol = 1
						continue
					}
				}
			case 0:
				if v, ok := elemMap["columns"]; ok {
					colMap := getMap(v)
					if v, ok := colMap[name]; ok {
						vec = append(vec, v)
						continue
					}
				}

			case 1:
				if v, ok := elemMap["tags"]; ok {
					tagMap := getMap(v)
					if v, ok := tagMap[name]; ok {
						vec = append(vec, v)
						continue
					}
				}
			}
			vec = append(vec, nil)
		}
		vecVec = append(vecVec, vec)
	}

	return vecVec
}

func dqlSeriesFirstValue(dqlResult map[string]any, name string) any {
	series := dqlResult["series"]

	for _, v := range getList(series) {
		s0 := getList(v)
		if len(s0) == 0 {
			continue
		}

		elemMap := getMap(s0[0])
		if v, ok := elemMap["columns"]; ok {
			colMap := getMap(v)
			if v, ok := colMap[name]; ok {
				return v
			}
		}
		if v, ok := elemMap["tags"]; ok {
			tagMap := getMap(v)
			if v, ok := tagMap[name]; ok {
				return v
			}
		}
		return nil
	}
	return nil
}

func getMap(v any) map[string]any {
	if v, ok := v.(map[string]any); ok {
		return v
	}
	return nil
}

func getList(v any) []any {
	if v, ok := v.([]any); ok {
		return v
	}
	return nil
}

const viewHandle = "\x00arbiter.queryView"

func attachedView(ctx *runtimev2.Task, result map[string]any) *dql.QueryView {
	if v, ok := result["series"].(*dql.QueryView); ok {
		return v
	}
	if host, ok := ctx.Host().(*vm.VM); ok {
		if ref, ok := result[viewHandle].(int64); ok {
			return vmView(host, ref)
		}
	}
	return nil
}

func vmView(host *vm.VM, ref int64) *dql.QueryView {
	if ref <= 0 || ref > math.MaxUint32 {
		return nil
	}
	obj, _ := host.Objects.GetExternal(uint32(ref))
	view, _ := obj.(*dql.QueryView)
	return view
}

func vmCell(v *vm.VM, col *dql.Column, i int) vm.Value {
	if !col.IsValid(i) {
		return vm.NilValue()
	}
	switch col.Kind {
	case dql.ColInt64:
		return vm.IntValue(col.Ints[i])
	case dql.ColFloat64:
		return vm.FloatValue(col.Floats[i])
	case dql.ColBool:
		return vm.BoolValue(col.Bools[i])
	case dql.ColString:
		return vm.StringValue(col.Strs[i])
	default:
		return v.Objects.FromAny(ast.DectDataType(col.Value(i)))
	}
}

func vmSeries(v *vm.VM, input vm.Value, name string, first bool) vm.Value {
	var groups []vm.Value
	var empty []int
	var view *dql.QueryView
	if hv, exists := v.Objects.MapGet(input.Ref, viewHandle); exists && hv.Kind == vm.KindInt {
		view = vmView(v, hv.Int())
	}
	if view != nil {
		for _, series := range view.Series {
			col, tag := series.Field(name)
			value := v.Objects.FromAny(ast.DectDataType(tag))
			if first {
				if series.NumRows == 0 {
					continue
				}
				if col != nil {
					return vmCell(v, col, 0)
				}
				return value
			}
			row := make([]vm.Value, series.NumRows)
			for i := range row {
				if col != nil {
					row[i] = vmCell(v, col, i)
				} else {
					row[i] = value
				}
			}
			group := vm.ListRefValue(v.Objects.PutList(row))
			if len(row) == 0 {
				empty = append(empty, len(groups))
				group = typedNil(v, group)
			}
			groups = append(groups, group)
		}
	} else {
		// Hand-built results and clients with only Query are ordinary VM
		// containers. Retain the legacy first matching source per series.
		seriesVal, ok := v.Objects.MapGet(input.Ref, "series")
		if !ok || seriesVal.Kind != vm.KindList {
			if first {
				return vm.NilValue()
			}
			return vm.ListRefValue(v.Objects.PutList(nil))
		}
		series, _ := v.Objects.ListReadOnly(seriesVal)
		for _, s := range series {
			var rows []vm.Value
			if s.Kind == vm.KindList {
				rows, _ = v.Objects.ListReadOnly(s)
			}
			var values []vm.Value
			if !first {
				values = make([]vm.Value, len(rows))
			}
			source := ""
			for i, row := range rows {
				value := vm.NilValue()
				if row.Kind == vm.KindMap {
					for _, key := range []string{"columns", "tags"} {
						if source != "" && source != key {
							continue
						}
						subMap, ok := v.Objects.MapGet(row.Ref, key)
						if !ok || subMap.Kind != vm.KindMap {
							continue
						}
						if field, exists := v.Objects.MapGet(subMap.Ref, name); exists {
							source = key
							value = field
							break
						}
					}
				}
				if first {
					return value
				}
				values[i] = value
			}
			if !first {
				group := vm.ListRefValue(v.Objects.PutList(values))
				if len(values) == 0 {
					empty = append(empty, len(groups))
					group = typedNil(v, group)
				}
				groups = append(groups, group)
			}
		}
	}
	if first {
		return vm.NilValue()
	}
	result := vm.ListRefValue(v.Objects.PutList(groups))
	if len(empty) > 0 {
		state := shapes(v, true)
		if state.emptyGroups == nil {
			state.emptyGroups = map[uint32][]int{}
		}
		state.emptyGroups[result.Ref] = empty
	}
	return result
}
