// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

const (
	maxURLParseInputBytes = 4 << 20 // 4 MiB URL input cap
	maxURLQueryParams     = 10000
)

func parseURLBounded(urlStr string) (*url.URL, bool, error) {
	if len(urlStr) > maxURLParseInputBytes {
		return nil, false, fmt.Errorf("url_parse input exceeds max size %d bytes", maxURLParseInputBytes)
	}
	uu, err := url.Parse(urlStr)
	if err != nil {
		return nil, false, nil
	}
	if uu.RawQuery != "" && strings.Count(uu.RawQuery, "&") >= maxURLQueryParams {
		return nil, false, fmt.Errorf("url_parse query parameters exceed max limit %d", maxURLQueryParams)
	}
	return uu, true, nil
}

func parseURLQueryVM(v *vm.VM, query string) vm.Value {
	if query == "" {
		return vm.MapRefValue(v.Objects.AllocSmallMap(0))
	}
	ref := v.Objects.AllocSmallMap(4)
	for query != "" {
		var key string
		key, query, _ = strings.Cut(query, "&")
		if strings.Contains(key, ";") || key == "" {
			continue
		}
		key, value, _ := strings.Cut(key, "=")
		var err error
		key, err = url.QueryUnescape(key)
		if err != nil {
			continue
		}
		value, err = url.QueryUnescape(value)
		if err != nil {
			continue
		}
		if existing, ok := v.Objects.MapGet(ref, key); ok {
			list, _ := v.Objects.GetList(existing.Ref)
			list = append(list, vm.StringValue(value))
			v.Objects.SetList(existing.Ref, list)
		} else {
			listRef := v.Objects.PutList([]vm.Value{vm.StringValue(value)})
			v.Objects.MapSet(ref, key, vm.ListRefValue(listRef))
		}
	}
	return vm.MapRefValue(ref)
}

var FnURLParseDesc = runtimev2.FnDesc{
	Name: "url_parse",
	Desc: "Parses a URL and returns it as a map.",
	Params: []*runtimev2.Param{
		{
			Name: "url",
			Desc: "The URL to parse.",
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Returns the parsed URL as a map.",
			Typs: []ast.DType{ast.Map},
		},
		{
			Desc: "Returns true if the URL is valid.",
			Typs: []ast.DType{ast.Bool},
		},
	},
}

func FnURLParseCheck(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, funcExpr, FnURLParseDesc.Params)
}

func FnURLParse(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	urlStr, err := runtimev2.GetParamString(ctx, funcExpr, FnURLParseDesc.Params, 0)
	if err != nil {
		return err
	}
	uu, ok, capErr := parseURLBounded(urlStr)
	if capErr != nil {
		return runtimev2.NewRunError(ctx, capErr.Error(), funcExpr.NamePos)
	}
	if !ok {
		ctx.Regs.ReturnAppend(
			runtimev2.V{V: (map[string]any)(nil), T: ast.Map},
			runtimev2.V{V: false, T: ast.Bool},
		)
		return nil
	}

	params := make(map[string]any)
	for k, vs := range uu.Query() {
		vals := make([]any, 0, len(vs))
		for i := range vs {
			vals = append(vals, vs[i])
		}
		params[k] = vals
	}
	res := map[string]any{
		"scheme": uu.Scheme,
		"host":   uu.Host,
		"port":   uu.Port(),
		"path":   uu.Path,
		"params": params,
	}
	ctx.Regs.ReturnAppend(
		runtimev2.V{V: res, T: ast.Map},
		runtimev2.V{V: true, T: ast.Bool},
	)
	return nil
}
