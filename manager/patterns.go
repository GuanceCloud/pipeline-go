// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package manager

import "github.com/GuanceCloud/pipeline-go/internal/grokpatterns"

// CopyDefalutPatterns returns a fresh copy of the canonical NFA-slimmed
// default Grok pattern dictionary (defined in internal/grokpatterns and synced
// into Platypus's runtime.DenormalizedGlobalPatterns at init time).
func CopyDefalutPatterns() map[string]string {
	return grokpatterns.CopyDefaultPatterns()
}
