// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"context"
	"fmt"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

const (
	// PContext carries the per-execution context.Context into builtin functions.
	PContext runtimev2.TaskP = "P_CONTEXT"
	// PContractDigest optionally carries the runtime contract SHA-256 hex digest.
	PContractDigest runtimev2.TaskP = "P_CONTRACT_DIGEST"
)

const maxExecContextCopyDepth = 64

var FnExecContextDesc = runtimev2.FnDesc{
	Name:   "exec_context",
	Desc:   "Return immutable execution context metadata for the current Arbiter run.",
	Params: []*runtimev2.Param{},
	Returns: []*runtimev2.Param{
		{
			Desc: "Execution context metadata map.",
			Typs: []ast.DType{ast.Map},
		},
	},
}

func FnExecContextCheck(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, expr, FnExecContextDesc.Params)
}

func FnExecContext(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
	pos := exprPos(expr)
	if ctx == nil {
		return safeRunError(ctx,
			fmt.Sprintf("missing execution context (%s or %s)", PSession, PExecContext),
			pos)
	}

	var ec *execctx.Context
	if v, ok := ctx.PValue(PSession); ok && v != nil {
		sess, ok := v.(*session.DecisionSession)
		if !ok {
			return safeRunError(ctx,
				fmt.Sprintf("context data %s type is unexpected", PSession),
				pos)
		}
		if sess != nil {
			ec = sess.Context()
		}
	}

	if ec == nil {
		if v, ok := ctx.PValue(PExecContext); ok && v != nil {
			c, ok := v.(*execctx.Context)
			if !ok {
				return safeRunError(ctx,
					fmt.Sprintf("context data %s type is unexpected", PExecContext),
					pos)
			}
			ec = c
		}
	}

	if ec == nil {
		return safeRunError(ctx,
			fmt.Sprintf("missing execution context (%s or %s)", PSession, PExecContext),
			pos)
	}

	copied, err := deepCopyExecMap(ec.ToMap(), 0)
	if err != nil {
		return safeRunError(ctx, fmt.Sprintf("exec_context copy failed: %v", err), pos)
	}
	ctx.Regs.ReturnAppend(runtimev2.V{V: copied, T: ast.Map})
	return nil
}

func deepCopyExecMap(in map[string]any, depth int) (map[string]any, error) {
	if in == nil {
		return map[string]any{}, nil
	}
	if depth > maxExecContextCopyDepth {
		return nil, fmt.Errorf("max nesting depth (%d) exceeded", maxExecContextCopyDepth)
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		cv, err := deepCopyExecValue(v, depth+1)
		if err != nil {
			return nil, err
		}
		out[k] = cv
	}
	return out, nil
}

func deepCopyExecValue(v any, depth int) (any, error) {
	if depth > maxExecContextCopyDepth {
		return nil, fmt.Errorf("max nesting depth (%d) exceeded", maxExecContextCopyDepth)
	}
	switch tv := v.(type) {
	case map[string]any:
		return deepCopyExecMap(tv, depth)
	case []any:
		out := make([]any, len(tv))
		for i, elem := range tv {
			cv, err := deepCopyExecValue(elem, depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = cv
		}
		return out, nil
	case []string:
		out := make([]any, len(tv))
		for i, s := range tv {
			out[i] = s
		}
		return out, nil
	case []byte:
		cp := make([]byte, len(tv))
		copy(cp, tv)
		return cp, nil
	default:
		return v, nil
	}
}

func getDecisionSession(ctx *runtimev2.Task, expr *ast.CallExpr) (*session.DecisionSession, *errchain.PlError) {
	pos := exprPos(expr)
	if ctx == nil {
		return nil, safeRunError(ctx,
			fmt.Sprintf("missing context data named %s", PSession),
			pos)
	}
	v, ok := ctx.PValue(PSession)
	if !ok || v == nil {
		return nil, safeRunError(ctx,
			fmt.Sprintf("missing context data named %s", PSession),
			pos)
	}
	sess, ok := v.(*session.DecisionSession)
	if !ok || sess == nil {
		return nil, safeRunError(ctx,
			fmt.Sprintf("context data %s type is unexpected", PSession),
			pos)
	}
	return sess, nil
}

func taskContext(ctx *runtimev2.Task) context.Context {
	if ctx != nil {
		if v, ok := ctx.PValue(PContext); ok && v != nil {
			if c, ok := v.(context.Context); ok && c != nil {
				return c
			}
		}
	}
	return context.Background()
}

func taskContextFromVM(v *vm.VM) context.Context {
	if v != nil {
		if pv, ok := v.PrivateV2(PContext); ok && pv != nil {
			if c, ok := pv.(context.Context); ok && c != nil {
				return c
			}
		}
	}
	return context.Background()
}
