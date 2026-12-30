// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/ptinput/ptwindow"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/spf13/cast"
)

// AfterUseVMConfigKey is the optional vm.ExecOptions.Private key carrying
// *AfterUseVMConfig so create_point(..., after_use=...) inherits the parent
// PlScript's sandbox budgets and LegacyV1Funcs dispatch table when running
// under the bytecode VM.
const AfterUseVMConfigKey = "__pipeline_after_use_vm_config"

// AfterUseVMConfig holds VM execution options inherited by create_point's
// after_use child script.
type AfterUseVMConfig struct {
	Fuel              int64
	MaxCallDepth      int
	MaxStringBytes    int
	MaxContainerElems int
	LegacyV1Funcs     map[string]runtime.FuncCall
	Private           map[string]any
}

func CreatePointChecking(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if err := normalizeFuncArgsDeprecated(funcExpr, []string{
		"name", "tags", "fields",
		"ts", "category", "after_use",
	}, 3); err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.NamePos)
	}

	if arg := funcExpr.Param[5]; arg != nil {
		switch arg.NodeType { //nolint:exhaustive
		case ast.TypeStringLiteral:
			usecall := &ast.CallExpr{
				Name:    "use",
				NamePos: arg.StartPos(),
				Param:   []*ast.Node{funcExpr.Param[5]},
			}
			funcExpr.PrivateData = usecall
			return UseChecking(ctx, usecall)
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf("param after_use expects StringLiteral, got %s",
				arg.NodeType), arg.StartPos())
		}
	}

	return nil
}

func CreatePoint(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if len(funcExpr.Param) < 3 {
		return runtime.NewRunError(ctx, "func create_point expects at least 3 args", funcExpr.NamePos)
	}
	ptIn, errg := getPoint(ctx.InData())
	if errg != nil {
		return nil
	}
	if len(ptIn.GetSubPoint()) >= maxSubPointsPerPoint {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"create_point sub-point count exceeds max limit %d", maxSubPointsPerPoint), funcExpr.NamePos)
	}

	var ptName string
	var ptTags map[string]string
	ptFields := map[string]any{}
	ptCat := point.Metric

	name, _, err := runtime.RunStmt(ctx, funcExpr.Param[0])
	if err != nil {
		return err
	}

	if name == nil {
		return runtime.NewRunError(ctx,
			"type of parameter expected to be string, got nil",
			funcExpr.Param[0].StartPos())
	}

	if v, ok := name.(string); ok {
		ptName = v
	} else {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"type of parameter expected to be string, got %s",
			reflect.TypeOf(name)), funcExpr.Param[0].StartPos())
	}

	if tags, _, err := runtime.RunStmt(ctx, funcExpr.Param[1]); err != nil {
		return err
	} else if tags != nil {
		if tKV, ok := tags.(map[string]any); ok {
			if len(tKV) > 0 {
				ptTags = map[string]string{}
				for tagK, tagV := range tKV {
					if val, ok := tagV.(string); ok {
						ptTags[tagK] = val
					}
				}
			}
		} else {
			return runtime.NewRunError(ctx, fmt.Sprintf(
				"type of parameter expected to be map, got %s",
				reflect.TypeOf(tags)), funcExpr.Param[1].StartPos())
		}
	}

	if fields, _, err := runtime.RunStmt(ctx, funcExpr.Param[2]); err != nil {
		return err
	} else if fields != nil {
		if fKV, ok := fields.(map[string]any); ok {
			if len(fKV) > 0 {
				ptFields = map[string]any{}
				for fK, fV := range fKV {
					switch fV := fV.(type) {
					case int32, int8, int16, int,
						uint, uint16, uint32, uint64, uint8:
						ptFields[fK] = cast.ToInt64(fV)
					case float32:
						ptFields[fK] = cast.ToFloat64(fV)
					case []byte:
						ptFields[fK] = string(fV)
					case string, bool, float64, int64:
						ptFields[fK] = fV
					}
				}
			}
		} else {
			return runtime.NewRunError(ctx, fmt.Sprintf(
				"type of parameter expected to be map, got %s",
				reflect.TypeOf(fields)), funcExpr.Param[2].StartPos())
		}
	}

	var ptTime time.Time
	if len(funcExpr.Param) > 3 && funcExpr.Param[3] != nil {
		arg := funcExpr.Param[3]
		if pTS, _, err := runtime.RunStmt(ctx, arg); err != nil {
			return err
		} else if pTS != nil {
			if ts, ok := pTS.(int64); ok {
				if ts > 0 {
					ptTime = time.Unix(0, ts)
				}
			} else {
				return runtime.NewRunError(ctx, fmt.Sprintf(
					"type of parameter expected to be int64, got %s",
					reflect.TypeOf(pTS)), arg.StartPos())
			}
		}
	}

	if len(funcExpr.Param) > 4 && funcExpr.Param[4] != nil {
		arg := funcExpr.Param[4]
		if catName, _, err := runtime.RunStmt(ctx, arg); err != nil {
			return err
		} else if catName != nil {
			if catN, ok := catName.(string); ok {
				ptCat = ptCategory(catN)
				if ptCat == point.UnknownCategory {
					return nil
				}
			} else {
				return runtime.NewRunError(ctx, fmt.Sprintf(
					"type of parameter expected to be str, got %s",
					reflect.TypeOf(catName)), arg.StartPos())
			}
		}
	}

	if ptTime.IsZero() {
		ptTime = ptIn.PtTime()
	}

	plpt := ptinput.NewPlPt(ptCat, ptName, ptTags, ptFields, ptTime)
	if ptIn != nil {
		plpt.SetIPDB(ptIn.GetIPDB())
		plpt.SetPlReferTables(ptIn.GetPlReferTables())
		plpt.SetAggBuckets(ptIn.GetAggBuckets())
		plpt.SetCache(ptIn.GetCache())
		if wp, ok := ptIn.(interface{ GetPtWinPool() *ptwindow.WindowPool }); ok {
			plpt.SetPtWinPool(wp.GetPtWinPool())
		}
	}
	if len(funcExpr.Param) > 5 && funcExpr.Param[5] != nil {
		if refCall, ok := funcExpr.PrivateData.(*ast.CallExpr); ok {
			if srcipt, ok := refCall.PrivateData.(*runtime.Script); ok {
				if err := srcipt.Run(plpt, ctx.Signal()); err != nil {
					return err.ChainAppend(ctx.Name(), funcExpr.NamePos)
				}
			} else if v, ok := ctx.Host().(*vm.VM); ok && v != nil {
				interrupted, err := runAfterUseVM(ctx, v, funcExpr, refCall, plpt)
				if err != nil {
					return err
				}
				if interrupted {
					return nil
				}
			}
		}
	}

	if sig := ctx.Signal(); sig != nil && sig.ExitSignal() {
		return nil
	}

	if ptIn != nil {
		ptIn.AppendSubPoint(plpt)
	}

	return nil
}

func runAfterUseVM(
	ctx *runtime.Task,
	v *vm.VM,
	funcExpr *ast.CallExpr,
	refCall *ast.CallExpr,
	plpt ptinput.PlInputPt,
) (bool, *errchain.PlError) {
	if len(refCall.Param) != 1 || refCall.Param[0] == nil || refCall.Param[0].NodeType != ast.TypeStringLiteral {
		return false, nil
	}
	return runRefScriptVM(ctx, v, funcExpr.NamePos, refCall.Param[0].StringLiteral().Val, plpt, plpt)
}

func runRefScriptVM(
	ctx *runtime.Task,
	v *vm.VM,
	callPos token.LnColPos,
	refName string,
	input runtime.Input,
	hostPoint any,
) (bool, *errchain.PlError) {
	prog := v.Program()
	if prog == nil {
		return false, nil
	}
	refID, ok := prog.RefIndex[refName]
	if !ok || int(refID) >= len(prog.Refs) || prog.Refs[refID] == nil {
		return false, nil
	}
	childProg := prog.Refs[refID]

	execOpts := vm.ExecOptions{
		Input:     input,
		HostPoint: hostPoint,
		Signal:    ctx.Signal(),
	}
	if rawCfg, ok := ctx.PValue(AfterUseVMConfigKey); ok {
		if cfg, ok := rawCfg.(*AfterUseVMConfig); ok && cfg != nil {
			execOpts.Fuel = cfg.Fuel
			execOpts.MaxCallDepth = cfg.MaxCallDepth
			execOpts.MaxStringBytes = cfg.MaxStringBytes
			execOpts.MaxContainerElems = cfg.MaxContainerElems
			execOpts.LegacyV1Funcs = cfg.LegacyV1Funcs
			execOpts.Private = cfg.Private
		}
	}

	subVM := vm.Acquire()
	defer vm.Release(subVM)

	if err := subVM.Execute(childProg, execOpts); err != nil {
		var plErr *errchain.PlError
		if errors.As(err, &plErr) {
			return false, plErr.Copy().ChainAppend(ctx.Name(), callPos)
		}
		plErr = runtime.NewRunError(ctx, err.Error(), callPos)
		plErr.Cause = err
		return false, plErr
	}
	if subVM.ExitedBySignal() {
		v.MarkExitedBySignal()
		return true, nil
	}
	return false, nil
}

func ptCategory(cat string) point.Category {
	switch cat {
	case point.SLogging, point.CL:
		return point.Logging
	case point.SMetric, point.CM:
		return point.Metric
	case point.STracing, point.CT:
		return point.Tracing
	case point.SRUM, point.CR:
		return point.RUM
	case point.SNetwork, point.CN:
		return point.Network
	case point.SObject, point.CO:
		return point.Object
	case point.SCustomObject, point.CCO:
		return point.CustomObject
	case point.SSecurity, point.CS:
		return point.Security
	case point.SDialTesting, point.CDT:
		return point.DialTesting
	}
	return point.UnknownCategory
}
