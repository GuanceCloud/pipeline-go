// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/tidwall/gjson"
)

// JSONPlanResult stores a single extracted value from a multi-path JSONPlan.
type JSONPlanResult struct {
	Value any
	DType ast.DType
	Found bool
}

// JSONPlan compiles multiple gjson paths targeting the same source document so
// document validation runs once and paths are extracted in a single gjson.GetMany
// sweep instead of N separate full-document Valid()+Parse() cycles.
type JSONPlan struct {
	paths []string
}

// CompileJSONPlan creates an immutable multi-path extraction plan.
func CompileJSONPlan(paths []string) *JSONPlan {
	cp := make([]string, len(paths))
	copy(cp, paths)
	return &JSONPlan{paths: cp}
}

func (p *JSONPlan) Len() int {
	if p == nil {
		return 0
	}
	return len(p.paths)
}

// Extract validates doc once and populates dst (must have len(dst) >= p.Len()).
func (p *JSONPlan) Extract(doc string, dst []JSONPlanResult) error {
	if p == nil || len(p.paths) == 0 {
		return nil
	}
	if len(dst) < len(p.paths) {
		return fmt.Errorf("json plan dst len %d < %d", len(dst), len(p.paths))
	}
	if !safeJSONValid(doc) {
		return fmt.Errorf("invalid json")
	}

	results := gjson.GetMany(doc, p.paths...)
	for i := range results {
		r := results[i]
		if !r.Exists() {
			dst[i] = JSONPlanResult{Found: false, DType: ast.Nil}
			continue
		}
		v, dt, err := gjsonResultValue(r)
		if err != nil {
			dst[i] = JSONPlanResult{Found: false, DType: ast.Invalid}
			continue
		}
		dst[i] = JSONPlanResult{
			Value: v,
			DType: dt,
			Found: true,
		}
	}
	return nil
}
