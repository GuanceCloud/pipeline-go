// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"net/netip"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

type compiledCIDRPrefix struct {
	prefix netip.Prefix
	valid  bool
}

func CIDRChecking(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if len(funcExpr.Param) != 2 {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"func %s expects 2 args", funcExpr.Name), funcExpr.NamePos)
	}

	param0 := funcExpr.Param[0]
	if !isPlVarbOrFunc(param0) && param0.NodeType != ast.TypeStringLiteral {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"expect StringLiteral, Identifier or AttrExpr, got %s",
			param0.NodeType), param0.StartPos())
	}

	param1 := funcExpr.Param[1]
	if !isPlVarbOrFunc(param1) && param1.NodeType != ast.TypeStringLiteral {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"expect StringLiteral, Identifier or AttrExpr, got %s",
			param1.NodeType), param1.StartPos())
	}

	if param1.NodeType == ast.TypeStringLiteral {
		if network, err := netip.ParsePrefix(param1.StringLiteral().Val); err == nil {
			funcExpr.PrivateData = &compiledCIDRPrefix{prefix: network, valid: true}
		} else {
			funcExpr.PrivateData = &compiledCIDRPrefix{valid: false}
		}
	}

	return nil
}

func CIDR(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if len(funcExpr.Param) != 2 {
		err := fmt.Errorf("func %s expects 2 args", funcExpr.Name)
		l.Debug(err)
		ctx.Regs.ReturnAppend(false, ast.Bool)
		return nil
	}

	ipAddr, err := getStr(ctx, funcExpr.Param[0])
	if err != nil {
		l.Debug(err)
		ctx.Regs.ReturnAppend(false, ast.Bool)
		return nil
	}

	if compiled, ok := funcExpr.PrivateData.(*compiledCIDRPrefix); ok && compiled != nil {
		if !compiled.valid {
			ctx.Regs.ReturnAppend(false, ast.Bool)
			return nil
		}
		ip, err := netip.ParseAddr(ipAddr)
		if err != nil {
			l.Debug(err)
			ctx.Regs.ReturnAppend(false, ast.Bool)
			return nil
		}
		ctx.Regs.ReturnAppend(compiled.prefix.Contains(ip), ast.Bool)
		return nil
	}

	prefix, err := getStr(ctx, funcExpr.Param[1])
	if err != nil {
		l.Debug(err)
		ctx.Regs.ReturnAppend(false, ast.Bool)
		return nil
	}

	ok, err := CIDRContains(ipAddr, prefix)
	if err != nil {
		l.Debug(err)
	}

	ctx.Regs.ReturnAppend(ok, ast.Bool)
	return nil
}

func CIDRContains(ipAddr, prefix string) (bool, error) {
	network, err := netip.ParsePrefix(prefix)
	if err != nil {
		return false, err
	}

	ip, err := netip.ParseAddr(ipAddr)
	if err != nil {
		return false, err
	}

	return network.Contains(ip), nil
}

func getStr(ctx *runtime.Task, node *ast.Node) (string, error) {
	if node == nil {
		return "", fmt.Errorf("nil node")
	}

	switch node.NodeType { //nolint:exhaustive
	case ast.TypeStringLiteral:
		return node.StringLiteral().Val, nil
	case ast.TypeCallExpr:
		val, dtype, errP := runtime.RunStmt(ctx, node)
		if errP != nil {
			return "", errP
		}
		if dtype != ast.String {
			return "", fmt.Errorf("expect string, got %s", dtype)
		}
		if s, ok := val.(string); ok {
			return s, nil
		}
		return "", fmt.Errorf("type: %T", val)
	}

	keyName, err := getKeyName(node)
	if err != nil {
		return "", err
	}
	v, err := ctx.GetKey(keyName)
	if err != nil {
		return "", err
	}
	if v.DType != ast.String {
		return "", fmt.Errorf("expect string, got %s", v.DType)
	}

	if addr, ok := v.Value.(string); ok {
		return addr, nil
	} else {
		return "", fmt.Errorf("type: %T", v.Value)
	}
}
