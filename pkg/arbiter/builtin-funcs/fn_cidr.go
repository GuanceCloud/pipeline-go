// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"net/netip"
	"sync"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

const maxCIDRPrefixCacheSize = 512

var (
	cidrPrefixCacheMu sync.RWMutex
	cidrPrefixCache   = make(map[string]netip.Prefix, 32)
)

type compiledArbiterCIDRPrefix struct {
	prefix netip.Prefix
	valid  bool
}

func parseCIDRPrefixCached(prefix string) (netip.Prefix, error) {
	cidrPrefixCacheMu.RLock()
	p, ok := cidrPrefixCache[prefix]
	cidrPrefixCacheMu.RUnlock()
	if ok {
		return p, nil
	}

	p, err := netip.ParsePrefix(prefix)
	if err != nil {
		return netip.Prefix{}, err
	}

	cidrPrefixCacheMu.Lock()
	if len(cidrPrefixCache) >= maxCIDRPrefixCacheSize {
		cidrPrefixCache = make(map[string]netip.Prefix, 32)
	}
	cidrPrefixCache[prefix] = p
	cidrPrefixCacheMu.Unlock()
	return p, nil
}

var FnCIDRDesc = runtimev2.FnDesc{
	Name: "cidr",
	Desc: "Check the IP whether in CIDR block",
	Params: []*runtimev2.Param{
		{
			Name: "ip",
			Desc: "The ip address",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "mask",
			Desc: "The CIDR mask",
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Whether the IP is in CIDR block",
			Typs: []ast.DType{ast.Bool},
		},
	},
}

func FnCIDRCheck(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if err := runtimev2.CheckPassParam(ctx, funcExpr, FnCIDRDesc.Params); err != nil {
		return err
	}

	if len(funcExpr.Param) > 1 && funcExpr.Param[1] != nil {
		paramNode := funcExpr.Param[1]
		if paramNode.NodeType == ast.TypeAssignmentExpr && len(paramNode.AssignmentExpr().RHS) > 0 {
			paramNode = paramNode.AssignmentExpr().RHS[0]
		}
		if paramNode != nil && paramNode.NodeType == ast.TypeStringLiteral {
			if network, err := netip.ParsePrefix(paramNode.StringLiteral().Val); err == nil {
				funcExpr.PrivateData = &compiledArbiterCIDRPrefix{prefix: network, valid: true}
			} else {
				funcExpr.PrivateData = &compiledArbiterCIDRPrefix{valid: false}
			}
		}
	}

	return nil
}

func FnCIDR(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	ipAddr, err := runtimev2.GetParamString(ctx, funcExpr, FnCIDRDesc.Params, 0)
	if err != nil {
		return err
	}

	if compiled, ok := funcExpr.PrivateData.(*compiledArbiterCIDRPrefix); ok && compiled != nil {
		if !compiled.valid {
			ctx.Regs.ReturnAppend(runtimev2.V{V: false, T: ast.Bool})
			return nil
		}
		ip, parseErr := netip.ParseAddr(ipAddr)
		ctx.Regs.ReturnAppend(runtimev2.V{V: parseErr == nil && compiled.prefix.Contains(ip), T: ast.Bool})
		return nil
	}

	mask, err := runtimev2.GetParamString(ctx, funcExpr, FnCIDRDesc.Params, 1)
	if err != nil {
		return err
	}

	ok, _ := CIDRContains(ipAddr, mask)
	ctx.Regs.ReturnAppend(runtimev2.V{V: ok, T: ast.Bool})
	return nil
}

func CIDRContains(ipAddr, prefix string) (bool, error) {
	network, err := parseCIDRPrefixCached(prefix)
	if err != nil {
		return false, err
	}

	ip, err := netip.ParseAddr(ipAddr)
	if err != nil {
		return false, err
	}

	return network.Contains(ip), nil
}
