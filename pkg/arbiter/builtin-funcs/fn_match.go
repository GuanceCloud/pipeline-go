// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

const (
	maxMatchCount       = 10000
	maxMatchTotalCells  = 100000
	maxMatchOutputBytes = 16 << 20 // 16 MiB total captured bytes
)

// boundedMatchSubmatch runs re.FindAllStringSubmatch while bounding match
// count, total submatch cells, and total matched byte volume before unbounded
// allocations occur (e.g., zero-width regexes on multi-MiB inputs).
func boundedMatchSubmatch(re *regexp.Regexp, val string, n int64) ([][]string, error) {
	if n == 0 {
		return nil, nil
	}

	numGroups := re.NumSubexp() + 1
	if numGroups <= 0 {
		numGroups = 1
	}
	hardCap := maxMatchCount
	if cellCap := maxMatchTotalCells / numGroups; cellCap < hardCap {
		hardCap = cellCap
	}

	if hardCap == 0 {
		matches := re.FindAllStringSubmatch(val, 1)
		if len(matches) > 0 {
			return nil, fmt.Errorf("match total submatch count exceeds max limit %d", maxMatchTotalCells)
		}
		return nil, nil
	}

	var probeN int
	if n < 0 || n > int64(hardCap) {
		probeN = hardCap + 1
	} else {
		probeN = int(n)
	}

	matches := re.FindAllStringSubmatch(val, probeN)
	if len(matches) > maxMatchCount {
		return nil, fmt.Errorf("match count exceeds max limit %d", maxMatchCount)
	}
	if len(matches) > hardCap {
		return nil, fmt.Errorf("match total submatch count exceeds max limit %d", maxMatchTotalCells)
	}

	totalBytes := 0
	for _, row := range matches {
		for _, s := range row {
			if len(s) > maxMatchOutputBytes-totalBytes {
				return nil, fmt.Errorf("match output exceeds max size %d bytes", maxMatchOutputBytes)
			}
			totalBytes += len(s)
		}
	}
	return matches, nil
}

var FnMatchDesc = runtimev2.FnDesc{
	Name: "match",
	Desc: "Regular expression matching.",
	Params: []*runtimev2.Param{
		{
			Name: "val",
			Desc: "The string to match.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "pattern",
			Desc: "Regular expression pattern.",
			Typs: []ast.DType{ast.String},
		},
		{
			Name: "n",
			Desc: "The number of matches to return. Defaults to 1, -1 for all matches.",
			Typs: []ast.DType{ast.Int},
			Val:  func() any { return 1 },
		},
	},
	Returns: []*runtimev2.Param{
		{
			Desc: "Returns the matched value.",
			Typs: []ast.DType{ast.List},
		},
		{
			Desc: "Returns true if the regular expression matches.",
			Typs: []ast.DType{ast.Bool},
		},
	},
}

func FnMatchCheck(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	return runtimev2.CheckPassParam(ctx, funcExpr, FnMatchDesc.Params)
}

type RegexpCache struct {
	c *shardedLRU[*regexp.Regexp]
}

func (rc *RegexpCache) Get(pattern string) (*regexp.Regexp, error) {
	if rc != nil && rc.c != nil {
		return rc.c.GetOrLoad(pattern, func() (*regexp.Regexp, error) {
			return regexp.Compile(strings.Clone(pattern))
		})
	}
	return regexp.Compile(pattern)
}

var regexpCache = &RegexpCache{
	c: newShardedLRU[*regexp.Regexp](patternCacheCapacity),
}

func FnMatch(ctx *runtimev2.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	val, err := runtimev2.GetParamString(ctx, funcExpr, FnMatchDesc.Params, 0)
	if err != nil {
		return err
	}
	pattern, err := runtimev2.GetParamString(ctx, funcExpr, FnMatchDesc.Params, 1)
	if err != nil {
		return err
	}

	n, err := runtimev2.GetParamInt(ctx, funcExpr, FnMatchDesc.Params, 2)
	if err != nil {
		return err
	}

	var re *regexp.Regexp
	if r, err := regexpCache.Get(pattern); err != nil {
		return runtimev2.NewRunError(ctx, err.Error(), funcExpr.NamePos)
	} else {
		re = r
	}

	r, matchErr := boundedMatchSubmatch(re, val, n)
	if matchErr != nil {
		return runtimev2.NewRunError(ctx, matchErr.Error(), funcExpr.NamePos)
	}

	var result []any
	if len(r) > 0 {
		result = make([]any, len(r))
		for i := range r {
			rLi := make([]any, len(r[i]))
			for j := range r[i] {
				rLi[j] = r[i][j]
			}
			result[i] = rLi
		}
	}

	ctx.Regs.ReturnAppend(
		runtimev2.V{
			V: result,
			T: ast.List,
		},
		runtimev2.V{
			V: len(result) > 0,
			T: ast.Bool,
		},
	)
	return nil
}
