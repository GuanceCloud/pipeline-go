// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/mssola/user_agent"
)

const (
	maxUserAgentInputBytes  = 64 << 10 // 64 KiB User-Agent input cap
	maxCachedUserAgentBytes = 4096
)

type parsedUserAgent struct {
	isMobile   bool
	isBot      bool
	os         string
	browser    string
	browserVer string
	engine     string
	engineVer  string
	ua         string
}

var userAgentCache = newShardedLRU[parsedUserAgent](patternCacheCapacity)

func parseUserAgentRaw(str string) parsedUserAgent {
	ua := user_agent.New(str)
	browser, browserVer := ua.Browser()
	engine, engineVer := ua.Engine()
	return parsedUserAgent{
		isMobile:   ua.Mobile(),
		isBot:      ua.Bot(),
		os:         ua.OS(),
		browser:    browser,
		browserVer: browserVer,
		engine:     engine,
		engineVer:  engineVer,
		ua:         ua.Platform(),
	}
}

func parseUserAgentCached(str string) parsedUserAgent {
	if len(str) > maxCachedUserAgentBytes {
		return parseUserAgentRaw(str)
	}
	if cached, ok := userAgentCache.Get(str); ok {
		return cached
	}
	parsed := parseUserAgentRaw(str)
	userAgentCache.Set(str, parsed)
	return parsed
}

var FnUserAgentDesc = runtimev2.FnDesc{
	Name: "user_agent",
	Desc: "Parses a User-Agent header.",
	Params: []*runtimev2.Param{
		{
			Name: "header",
			Desc: "The User-Agent header to parse.",
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Returns the parsed User-Agent header as a map.",
			Typs: []ast.DType{ast.Map},
		},
	},
}

func FnUserAgentCheck(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, funcExpr, FnUserAgentDesc.Params)
}

func FnUserAgent(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	header, err := runtimev2.GetParamString(ctx, funcExpr, FnUserAgentDesc.Params, 0)
	if err != nil {
		return err
	}
	if len(header) > maxUserAgentInputBytes {
		return runtimev2.NewRunError(ctx, fmt.Sprintf("user_agent input exceeds max size %d bytes", maxUserAgentInputBytes), funcExpr.NamePos)
	}
	dic := UserAgentHandle(header)
	ctx.Regs.ReturnAppend(runtimev2.V{V: dic, T: ast.Map})
	return nil
}

func UserAgentHandle(str string) map[string]interface{} {
	parsed := parseUserAgentCached(str)
	return map[string]interface{}{
		"isMobile":   parsed.isMobile,
		"isBot":      parsed.isBot,
		"os":         parsed.os,
		"browser":    parsed.browser,
		"browserVer": parsed.browserVer,
		"engine":     parsed.engine,
		"engineVer":  parsed.engineVer,
		"ua":         parsed.ua,
	}
}
