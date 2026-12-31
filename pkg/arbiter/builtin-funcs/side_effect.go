// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

type sideEffectKind string

const (
	sideEffectPushLog     sideEffectKind = "push_log"
	sideEffectHTTPRequest sideEffectKind = "http_request"
	sideEffectCallFunc    sideEffectKind = "call_func"
	sideEffectTrigger     sideEffectKind = "trigger"
)

func exprPos(expr *ast.CallExpr) token.LnColPos {
	if expr == nil {
		return token.LnColPos{}
	}
	return expr.NamePos
}

func safeRunError(ctx *runtimev2.Task, msg string, pos token.LnColPos) *errchain.PlError {
	if ctx == nil {
		return errchain.NewErr("", pos, msg)
	}
	return runtimev2.NewRunError(ctx, msg, pos)
}

// checkSideEffect enforces execution profile and SideEffectPolicy for external
// side-effecting built-in functions (push_log, http_request, call_func, trigger).
//
// When neither PSession nor PExecContext is attached to ctx, legacy behavior is
// preserved 100% intact (returns SideEffectAllow, hasCtx=false, nil).
func checkSideEffect(
	ctx *runtimev2.Task,
	expr *ast.CallExpr,
	kind sideEffectKind,
	target string,
	payload map[string]any,
) (execctx.SideEffectAction, bool, *errchain.PlError) {
	pos := exprPos(expr)
	if ctx == nil {
		return execctx.SideEffectAllow, false, nil
	}

	var sess *session.DecisionSession
	if v, ok := ctx.PValue(PSession); ok && v != nil {
		s, ok := v.(*session.DecisionSession)
		if !ok {
			return execctx.SideEffectDeny, true, safeRunError(ctx,
				fmt.Sprintf("context data %s type is unexpected", PSession), pos)
		}
		sess = s
	}

	var ec *execctx.Context
	if sess != nil {
		ec = sess.Context()
	}
	if v, ok := ctx.PValue(PExecContext); ok && v != nil {
		c, ok := v.(*execctx.Context)
		if !ok {
			return execctx.SideEffectDeny, true, safeRunError(ctx,
				fmt.Sprintf("context data %s type is unexpected", PExecContext), pos)
		}
		if ec == nil {
			ec = c
		}
	}

	return evalSideEffect(sess, ec, kind, target, payload, func(msg string) *errchain.PlError {
		return safeRunError(ctx, msg, pos)
	})
}

func evalSideEffect(
	sess *session.DecisionSession,
	ec *execctx.Context,
	kind sideEffectKind,
	target string,
	payload map[string]any,
	mkErr func(string) *errchain.PlError,
) (execctx.SideEffectAction, bool, *errchain.PlError) {
	if sess == nil && ec == nil {
		return execctx.SideEffectAllow, false, nil
	}

	var profile execctx.ExecutionProfile
	if sess != nil {
		profile = sess.Profile()
	} else if ec != nil {
		profile = ec.Profile
	}
	if profile != "" && !profile.Valid() {
		if sess != nil {
			sess.RecordSideEffect(string(kind), target, execctx.SideEffectDeny, payload)
		}
		return execctx.SideEffectDeny, true, mkErr(
			fmt.Sprintf("%s denied: invalid execution profile %q", kind, profile))
	}

	var policy execctx.SideEffectPolicy
	if ec != nil {
		policy = ec.SideEffectPolicy
	}
	if policy == (execctx.SideEffectPolicy{}) {
		if profile != "" {
			policy = execctx.DefaultSideEffectPolicy(profile)
		} else {
			policy = execctx.DefaultSideEffectPolicy(execctx.ProfileDetect)
		}
	}

	var action execctx.SideEffectAction
	switch kind {
	case sideEffectPushLog:
		action = policy.PushLog
	case sideEffectHTTPRequest:
		action = policy.HTTPRequest
	case sideEffectCallFunc:
		action = policy.CallFunc
	case sideEffectTrigger:
		if profile == execctx.ProfileLegacy {
			action = execctx.SideEffectAllow
		} else {
			action = policy.SignalEmit
		}
	default:
		action = execctx.SideEffectDeny
	}

	// Enforce hard profile ceilings regardless of mutable policy overrides.
	switch {
	case profile == execctx.ProfileJudge:
		action = execctx.SideEffectDeny
	case (profile == execctx.ProfileDetect || (profile == "" && ec != nil)) &&
		(kind == sideEffectPushLog || kind == sideEffectHTTPRequest || kind == sideEffectCallFunc):
		action = execctx.SideEffectDeny
	case profile.IsIsolated() && action == execctx.SideEffectAllow:
		action = execctx.SideEffectRecord
	}

	switch action {
	case execctx.SideEffectAllow:
		return execctx.SideEffectAllow, true, nil
	case execctx.SideEffectRecord:
		if sess != nil {
			sess.RecordSideEffect(string(kind), target, execctx.SideEffectRecord, payload)
		}
		return execctx.SideEffectRecord, true, nil
	case execctx.SideEffectDeny:
		if sess != nil {
			sess.RecordSideEffect(string(kind), target, execctx.SideEffectDeny, payload)
		}
		return execctx.SideEffectDeny, true, mkErr(
			fmt.Sprintf("%s denied by side-effect policy (profile=%s)", kind, profile))
	default:
		if sess != nil {
			sess.RecordSideEffect(string(kind), target, execctx.SideEffectDeny, payload)
		}
		return execctx.SideEffectDeny, true, mkErr(
			fmt.Sprintf("%s denied: unknown side-effect policy action %q", kind, action))
	}
}

func checkSideEffectFromVM(
	v *vm.VM,
	kind sideEffectKind,
	target string,
	payload map[string]any,
) (execctx.SideEffectAction, bool, error) {
	if v == nil {
		return execctx.SideEffectAllow, false, nil
	}
	var sess *session.DecisionSession
	if pv, ok := v.PrivateV2(PSession); ok && pv != nil {
		s, ok := pv.(*session.DecisionSession)
		if !ok {
			return execctx.SideEffectDeny, true, fmt.Errorf("context data %s type is unexpected", PSession)
		}
		sess = s
	}
	var ec *execctx.Context
	if sess != nil {
		ec = sess.Context()
	}
	if pv, ok := v.PrivateV2(PExecContext); ok && pv != nil {
		c, ok := pv.(*execctx.Context)
		if !ok {
			return execctx.SideEffectDeny, true, fmt.Errorf("context data %s type is unexpected", PExecContext)
		}
		if ec == nil {
			ec = c
		}
	}
	action, hasCtx, plErr := evalSideEffect(sess, ec, kind, target, payload, func(msg string) *errchain.PlError {
		return errchain.NewErr("", token.LnColPos{}, msg)
	})
	if plErr != nil {
		return action, hasCtx, fmt.Errorf("%s", plErr.Err)
	}
	return action, hasCtx, nil
}
