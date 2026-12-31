package funcs

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/token"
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

	runCtx := taskContext(ctx)
	if err := runCtx.Err(); err != nil {
		markDQLIncompleteIfNeeded(ctx, nil, err)
		return runtimev2.NewRunError(ctx, err.Error(), expr.NamePos)
	}

	var r map[string]any
	_, only := expr.PrivateData.(viewOnly)
	if isDetectDQLContext(ctx) {
		only = false
	}
	if provider, ok := dqlCli.(dql.DQLViewProvider); ok && only {
		view, queryErr := provider.QueryView(runCtx, dql.QueryRequest{
			Pos: expr.NamePos, Query: query, QueryType: qtype, Limit: limit, Offset: offset, SLimit: slimit,
			TimeRange: timeRange, AlignTime: alignTime, DisableSampling: disableSampling, WorkspaceUUIDs: uuids,
		})
		if queryErr != nil {
			markDQLIncompleteIfNeeded(ctx, nil, queryErr)
			return runtimev2.NewRunError(ctx, queryErr.Error(), expr.NamePos)
		}
		if view == nil {
			markDQLIncompleteIfNeeded(ctx, nil, fmt.Errorf("empty DQL view"))
			return runtimev2.NewRunError(ctx, "empty DQL view", expr.NamePos)
		}
		r = map[string]any{"series": view, "status_code": view.StatusCode}
		if strings.TrimSpace(view.ErrorCode) != "" {
			r["error_code"] = view.ErrorCode
		}
		if view.Message != "" {
			r["message"] = view.Message
		}
		markDQLIncompleteIfNeeded(ctx, r, nil)
	} else {
		var qErr error
		if ctxCli, ok := dqlCli.(dqlContextQuerier); ok {
			r, qErr = ctxCli.QueryContext(runCtx, expr.NamePos, query, qtype, limit,
				offset, slimit, timeRange, alignTime, disableSampling, uuids...)
		} else {
			r, qErr = dqlCli.Query(expr.NamePos, query, qtype, limit,
				offset, slimit, timeRange, alignTime, disableSampling, uuids...)
		}
		markDQLIncompleteIfNeeded(ctx, r, qErr)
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

type dqlContextQuerier interface {
	QueryContext(ctx context.Context, pos token.LnColPos, q, qTyp string, limit, offset, slimit int64, timeRange []any, alignTime, disableSampling bool, uuids ...string) (map[string]any, error)
}

func isDetectDQLContext(ctx *runtimev2.Task) bool {
	if ctx == nil {
		return false
	}
	if v, ok := ctx.PValue(PSession); ok && v != nil {
		if sess, ok := v.(*session.DecisionSession); ok && sess != nil {
			if sess.Profile() == execctx.ProfileDetect {
				return true
			}
		}
	}
	if v, ok := ctx.PValue(PExecContext); ok && v != nil {
		if ec, ok := v.(*execctx.Context); ok && ec != nil {
			if ec.Profile == execctx.ProfileDetect {
				return true
			}
		}
	}
	return false
}

func isDetectDQLVM(v *vm.VM) bool {
	if v == nil {
		return false
	}
	if pv, ok := v.PrivateV2(PSession); ok && pv != nil {
		if sess, ok := pv.(*session.DecisionSession); ok && sess != nil {
			if sess.Profile() == execctx.ProfileDetect {
				return true
			}
		}
	}
	if pv, ok := v.PrivateV2(PExecContext); ok && pv != nil {
		if ec, ok := pv.(*execctx.Context); ok && ec != nil {
			if ec.Profile == execctx.ProfileDetect {
				return true
			}
		}
	}
	return false
}

func markDQLIncompleteIfNeeded(ctx *runtimev2.Task, r map[string]any, qErr error) {
	if ctx == nil {
		return
	}
	v, ok := ctx.PValue(PSession)
	if !ok || v == nil {
		return
	}
	sess, ok := v.(*session.DecisionSession)
	if !ok || sess == nil {
		return
	}
	markSessionDQLIncompleteIfNeeded(sess, r, qErr)
}

func markDQLIncompleteFromVM(v *vm.VM, r map[string]any, qErr error) {
	if v == nil {
		return
	}
	pv, ok := v.PrivateV2(PSession)
	if !ok || pv == nil {
		return
	}
	sess, ok := pv.(*session.DecisionSession)
	if !ok || sess == nil {
		return
	}
	markSessionDQLIncompleteIfNeeded(sess, r, qErr)
}

func markSessionDQLIncompleteIfNeeded(sess *session.DecisionSession, r map[string]any, qErr error) {
	if sess == nil {
		return
	}
	if qErr != nil {
		sess.MarkDQLIncomplete(fmt.Sprintf("dql error: %v", qErr))
		return
	}
	if r == nil {
		return
	}
	if view, ok := r["series"].(*dql.QueryView); ok && view != nil {
		if view.StatusCode >= 400 {
			sess.MarkDQLIncomplete(fmt.Sprintf("dql status_code=%d", view.StatusCode))
			return
		}
		if strings.TrimSpace(view.ErrorCode) != "" {
			sess.MarkDQLIncomplete(fmt.Sprintf("dql error_code=%s", view.ErrorCode))
			return
		}
	}
	if sc, ok := dqlIntValue(r["status_code"]); ok && sc >= 400 {
		sess.MarkDQLIncomplete(fmt.Sprintf("dql status_code=%d", sc))
		return
	}
	if ec, exists := r["error_code"]; exists && isNonEmptyDQLErrorCode(ec) {
		sess.MarkDQLIncomplete(fmt.Sprintf("dql error_code=%v", ec))
		return
	}
	if qe, exists := r["query_error"]; exists && qe != nil {
		sess.MarkDQLIncomplete(fmt.Sprintf("dql query_error=%v", qe))
		return
	}
	for _, key := range []string{"partial", "is_partial", "truncated", "incomplete", "is_data_latency", "is_running", "sampling_required"} {
		if b, ok := r[key].(bool); ok && b {
			sess.MarkDQLIncomplete(fmt.Sprintf("dql %s=true", key))
			return
		}
	}
}

func dqlIntValue(v any) (int64, bool) {
	switch tv := v.(type) {
	case int:
		return int64(tv), true
	case int64:
		return tv, true
	case int32:
		return int64(tv), true
	case uint:
		return int64(tv), true
	case uint64:
		return int64(tv), true
	case float64:
		return int64(tv), true
	default:
		return 0, false
	}
}

func isNonEmptyDQLErrorCode(v any) bool {
	if v == nil {
		return false
	}
	switch tv := v.(type) {
	case string:
		return strings.TrimSpace(tv) != ""
	case int:
		return tv != 0
	case int64:
		return tv != 0
	case float64:
		return tv != 0
	case bool:
		return tv
	default:
		return true
	}
}
