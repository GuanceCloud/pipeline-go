// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"strconv"
	"time"

	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/spf13/cast"
)

func ParseDateChecking(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if err := normalizeFuncArgsDeprecated(funcExpr, []string{
		"key", "yy", "MM", "dd", "hh", "mm", "ss", "ms", "us", "ns", "zone",
	}, 1); err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.NamePos)
	}
	if _, err := getKeyName(funcExpr.Param[0]); err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}
	return nil
}

func ParseDate(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	now := time.Now()
	var key string

	var zone *time.Location

	var yy int
	var MM time.Month
	var dd, hh, mm, ss, ms, us, ns int

	if len(funcExpr.Param) == 0 || funcExpr.Param[0] == nil {
		return runtime.NewRunError(ctx, "parameter key is required", funcExpr.NamePos)
	}

	key, err := getKeyName(funcExpr.Param[0])
	if err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}

	paramAt := func(i int) *ast.Node {
		if i < len(funcExpr.Param) {
			return funcExpr.Param[i]
		}
		return nil
	}

	// year
	if p := paramAt(1); true {
		x := getArgStrConv2Int(ctx, p)
		yy, err = fixYear(now, x)
		if err != nil {
			return runtime.NewRunError(ctx, err.Error(), p.StartPos())
		}
	}

	// month
	if p := paramAt(2); true {
		x := getArgStr(ctx, p)
		MM, err = fixMonth(now, x)
		if err != nil {
			return runtime.NewRunError(ctx, err.Error(), p.StartPos())
		}
	}

	// day
	if p := paramAt(3); true {
		x := getArgStrConv2Int(ctx, p)
		dd, err = fixDay(now, x)
		if err != nil {
			return runtime.NewRunError(ctx, err.Error(), p.StartPos())
		}
	}

	// hour
	if p := paramAt(4); true {
		x := getArgStrConv2Int(ctx, p)
		hh, err = fixHour(now, x)
		if err != nil {
			return runtime.NewRunError(ctx, err.Error(), p.StartPos())
		}
	}
	// mm
	if p := paramAt(5); true {
		x := getArgStrConv2Int(ctx, p)
		mm, err = fixMinute(now, x)
		if err != nil {
			return runtime.NewRunError(ctx, err.Error(), p.StartPos())
		}
	}

	// ss
	if p := paramAt(6); true {
		x := getArgStrConv2Int(ctx, p)
		ss, err = fixSecond(x)
		if err != nil {
			return runtime.NewRunError(ctx, err.Error(), p.StartPos())
		}
	}
	// ms
	if x := getArgStrConv2Int(ctx, paramAt(7)); true {
		if x == DefaultInt {
			ms = 0
		} else {
			ms = int(x)
		}
	}

	// us
	if x := getArgStrConv2Int(ctx, paramAt(8)); true {
		if x == DefaultInt {
			us = 0
		} else {
			us = int(x)
		}
	}

	// ns
	if x := getArgStrConv2Int(ctx, paramAt(9)); true {
		if x == DefaultInt {
			ns = 0
		} else {
			ns = int(x)
		}
	}

	if p := paramAt(10); true {
		x := getArgStr(ctx, p)
		if x == "" {
			zone = time.UTC
		} else {
			zone, err = tz(x)
			if err != nil {
				return runtime.NewRunError(ctx, err.Error(), p.StartPos())
			}
		}
	}

	t := time.Date(yy, MM, dd, hh, mm, ss, ms*1000*1000+us*1000+ns, zone)

	_ = addKey2PtWithVal(ctx.InData(), key, t.UnixNano(), ast.Int, ptinput.KindPtDefault)

	return nil
}

func getArgStr(ctx *runtime.Task, node *ast.Node) string {
	if node == nil {
		return ""
	}

	if v, dtype, err := runtime.RunStmt(ctx, node); err == nil {
		if dtype == ast.String {
			return cast.ToString(v)
		}
	}
	return ""
}

func getArgStrConv2Int(ctx *runtime.Task, node *ast.Node) int64 {
	str := getArgStr(ctx, node)
	if str == "" {
		return DefaultInt
	}

	v, err := strconv.ParseInt(str, 10, 64) //nolint: gomnd
	if err != nil {
		return DefaultInt
	}
	return v
}
