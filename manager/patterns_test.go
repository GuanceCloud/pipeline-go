// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package manager

import (
	"testing"

	"github.com/GuanceCloud/grok"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
)

func TestParsePattern(t *testing.T) {
	pattern := CopyDefalutPatterns()
	de, errs := grok.DenormalizePatternsFromMap(pattern)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	if len(pattern) != len(de) {
		t.Fatalf("length not equal: raw=%d denormalized=%d", len(pattern), len(de))
	}
	for k, gp := range de {
		if runtimeGP, ok := runtime.DenormalizedGlobalPatterns[k]; !ok {
			t.Errorf("%s missing from runtime.DenormalizedGlobalPatterns", k)
		} else if runtimeGP.Denormalized() != gp.Denormalized() {
			t.Errorf("%s runtime pattern out of sync with manager.CopyDefalutPatterns", k)
		}
	}

	grokPatterns := grok.CopyDefalutPatterns()
	if len(grokPatterns) != len(pattern) {
		t.Errorf("key count mismatch vs grok.CopyDefalutPatterns: manager=%d grok=%d", len(pattern), len(grokPatterns))
	}
	for k := range grokPatterns {
		if _, ok := pattern[k]; !ok {
			t.Errorf("%s present in grok.CopyDefalutPatterns but missing in manager.CopyDefalutPatterns", k)
		}
	}
}

func BenchmarkParse(b *testing.B) {
	for i := 0; i < b.N; i++ {
		if v, err := grok.DenormalizePatternsFromMap(CopyDefalutPatterns()); len(err) != 0 {
			b.Log(v)
			b.Error(err)
		}
	}
}
