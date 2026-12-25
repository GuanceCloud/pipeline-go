// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package manager

import (
	"testing"

	"github.com/GuanceCloud/grok"
)

func TestParsePattern(t *testing.T) {
	pattern := grok.CopyDefalutPatterns()
	if de, errs := grok.DenormalizePatternsFromMap(pattern); len(errs) != 0 {
		t.Error(errs)
	} else {
		if len(pattern) != len(de) {
			t.Error("length not equal")
		}
		for k := range pattern {
			if _, ok := de[k]; !ok {
				t.Errorf("%s not exists", k)
			}
		}
	}
}

func BenchmarkParse(b *testing.B) {
	for i := 0; i < b.N; i++ {
		if v, err := grok.DenormalizePatternsFromMap(grok.CopyDefalutPatterns()); len(err) != 0 {
			b.Log(v)
			b.Error(err)
		}
	}
}
