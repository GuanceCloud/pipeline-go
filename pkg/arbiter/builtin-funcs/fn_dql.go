package funcs

import (
	"context"
	"fmt"
	"maps"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

// triger
// refer_url

var FnDQLDesc = runtimev2.FnDesc{
	Name: "dql",
	Desc: "Query data using dql or promql.",
	Params: []*runtimev2.Param{
		{
			Name: "query",
			Desc: "DQL or PromQL query statements.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "qtype",
			Desc: "Query language, One of `dql` or `promql`, default is `dql`.",
			Val:  func() any { return "dql" },
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "limit",
			Desc: "Query limit.",
			Val: func() any {
				return int64(10000)
			},
			Typs: []ast.DType{ast.Int},
		},
		{
			Name: "offset",
			Desc: "Query offset.",
			Val: func() any {
				return int64(0)
			},
			Typs: []ast.DType{ast.Int},
		},
		{
			Name: "slimit",
			Desc: "Query slimit.",
			Val: func() any {
				return int64(0)
			},
			Typs: []ast.DType{ast.Int},
		},
		{
			Name: "time_range",
			Desc: "Query timestamp range, " +
				"the default value can be modified externally by the script caller.",
			Val: func() any {
				return []any{}
			},
			Typs: []ast.DType{ast.List},
		},
		{
			Name: "workspace_uuid",
			Desc: "Workspace UUID to query data from.",
			Val: func() any {
				return ""
			},
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "align_time",
			Desc: "Align relative query time ranges before executing DQL. Defaults to true; set false to disable automatic alignment.",
			Val: func() any {
				return true
			},
			Typs: []ast.DType{ast.Bool},
		},
		{
			Name: "disable_sampling",
			Desc: "Disable DQL sampling. Defaults to true; set false to allow sampling.",
			Val: func() any {
				return true
			},
			Typs: []ast.DType{ast.Bool},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Query response.",
			Typs: []ast.DType{ast.Map},
		},
	},
}

func FnDQLCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnDQLDesc.Params)
}

func FnDQL(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	v, ok := ctx.PValue(PDQLCli)
	if !ok {
		return runtimev2.NewRunError(ctx, fmt.Sprintf(
			"missing context data named %s", PDQLCli), expr.NamePos)
	}
	dqlCli, ok := v.(dql.DQL)
	if !ok || isNilContextValue(dqlCli) {
		return runtimev2.NewRunError(ctx, fmt.Sprintf("context data %s type is unexpected", PDQLCli), expr.NamePos)
	}

	query, err := runtimev2.GetParamString(ctx, expr, FnDQLDesc.Params, 0)
	if err != nil {
		return err
	}

	qtype, err := runtimev2.GetParamString(ctx, expr, FnDQLDesc.Params, 1)
	if err != nil {
		return err
	}

	limit, err := runtimev2.GetParamInt(ctx, expr, FnDQLDesc.Params, 2)
	if err != nil {
		return err
	}

	offset, err := runtimev2.GetParamInt(ctx, expr, FnDQLDesc.Params, 3)
	if err != nil {
		return err
	}

	slimit, err := runtimev2.GetParamInt(ctx, expr, FnDQLDesc.Params, 4)
	if err != nil {
		return err
	}

	timeRange, err := runtimev2.GetParamList(ctx, expr, FnDQLDesc.Params, 5)
	if err != nil {
		return err
	}

	uuid, err := runtimev2.GetParamString(ctx, expr, FnDQLDesc.Params, 6)
	if err != nil {
		return err
	}

	alignTime, err := runtimev2.GetParamBool(ctx, expr, FnDQLDesc.Params, 7)
	if err != nil {
		return err
	}

	disableSampling, err := runtimev2.GetParamBool(ctx, expr, FnDQLDesc.Params, 8)
	if err != nil {
		return err
	}

	var uuids []string
	if uuid != "" {
		uuids = append(uuids, uuid)
	}

	var r map[string]any
	_, only := expr.PrivateData.(viewOnly)
	if provider, ok := dqlCli.(dql.DQLViewProvider); ok && only {
		view, queryErr := provider.QueryView(context.Background(), dql.QueryRequest{
			Pos: expr.NamePos, Query: query, QueryType: qtype, Limit: limit, Offset: offset, SLimit: slimit,
			TimeRange: timeRange, AlignTime: alignTime, DisableSampling: disableSampling, WorkspaceUUIDs: uuids,
		})
		if queryErr != nil {
			return runtimev2.NewRunError(ctx, queryErr.Error(), expr.NamePos)
		}
		if view == nil {
			return runtimev2.NewRunError(ctx, "empty DQL view", expr.NamePos)
		}
		r = map[string]any{"series": view, "status_code": view.StatusCode}
	} else {
		var qErr error
		r, qErr = dqlCli.Query(expr.NamePos, query, qtype, limit,
			offset, slimit, timeRange, alignTime, disableSampling, uuids...)
		if qErr != nil {
			return runtimev2.NewRunError(ctx, qErr.Error(), expr.NamePos)
		}
	}
	// A host-provided view can also be attached directly in the series slot.
	// Only scalar handles travel through the legacy map bridge. The actual
	// view lives in the current VM's object store, never in a global table.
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
		} else if host, ok := ctx.Host().(*vm.VM); ok {
			r = map[string]any{viewHandle: int64(host.Objects.AllocExternal(view)), "status_code": r["status_code"]}
		}
	}

	if out, ok := expr.PrivateData.(dqlOutput); ok {
		out.write(ctx.Host().(*vm.VM), r)
		return nil
	}
	ctx.Regs.ReturnAppend(
		runtimev2.V{V: r, T: ast.Map})
	return nil
}
