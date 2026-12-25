// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"strings"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/antchfx/xmlquery"
)

const (
	maxXMLInputBytes  = 4 << 20 // 4 MiB input budget
	maxXMLOutputBytes = 4 << 20 // 4 MiB output budget
)

func xmlQueryBounded(input, xpathExpr string) (string, bool, error) {
	if len(input) > maxXMLInputBytes {
		return "", false, fmt.Errorf("xml_query input exceeds max size %d bytes", maxXMLInputBytes)
	}
	doc, errParse := xmlquery.Parse(strings.NewReader(input))
	if errParse != nil {
		return "", false, nil
	}
	dest, qErr := xmlquery.Query(doc, xpathExpr)
	if qErr != nil || dest == nil {
		return "", false, nil
	}
	text := dest.InnerText()
	if len(text) > maxXMLOutputBytes {
		return "", false, fmt.Errorf("xml_query output exceeds max size %d bytes", maxXMLOutputBytes)
	}
	return text, true, nil
}

var FnXMLDesc = runtimev2.FnDesc{
	Name: "xml_query",
	Desc: "Returns the value of an XML field.",
	Params: []*runtimev2.Param{
		{
			Name: "input",
			Desc: "The XML input to get the value of.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "xpath",
			Desc: "The XPath expression to get the value of.",
			Typs: []ast.DType{ast.String},
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Returns the value of the XML field.",
			Typs: []ast.DType{ast.String},
		},
		{
			Desc: "Returns true if the field exists, false otherwise.",
			Typs: []ast.DType{ast.Bool},
		},
	},
}

func FnXMLChecking(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, funcExpr, FnXMLDesc.Params)
}

func FnXML(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	input, err := runtimev2.GetParamString(ctx, funcExpr, FnXMLDesc.Params, 0)
	if err != nil {
		return err
	}

	xpathExpr, err := runtimev2.GetParamString(ctx, funcExpr, FnXMLDesc.Params, 1)
	if err != nil {
		return err
	}

	text, ok, capErr := xmlQueryBounded(input, xpathExpr)
	if capErr != nil {
		return runtimev2.NewRunError(ctx, capErr.Error(), funcExpr.NamePos)
	}
	ctx.Regs.ReturnAppend(
		runtimev2.V{V: text, T: ast.String},
		runtimev2.V{V: ok, T: ast.Bool})
	return nil
}
