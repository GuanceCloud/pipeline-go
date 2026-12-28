// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Round-5 Bug #1: Self-referential pattern override (WORD -> %{WORD}) must remain
// unresolved/invalid in denormalizeMapBounded (matching grok.DenormalizePatternsFromMap),
// so dependent IP falls back to built-in IP (659B) and %{IP}x100 (>64 KiB) is flagged RiskCritical.
func TestRound5_Bug1_SelfReferentialPatternOverrideDetectedAsCritical(t *testing.T) {
	extra := map[string]string{
		"IP":   "%{WORD}",
		"WORD": strings.Repeat("a", 1024),
	}
	script := `m, ok = grok("x", "` + strings.Repeat("%{IP}", 100) + `", extra_patterns={"WORD": "%{WORD}"})`

	start := time.Now()
	rep := InspectArbiter(InspectRequest{
		Script:        script,
		ExtraPatterns: extra,
	})
	assert.Less(t, time.Since(start), 1*time.Second)
	assert.False(t, rep.OK, "cyclic WORD + dependent IP falling back to built-in IPx100 must fail inspection")
	require.NotEmpty(t, rep.Diagnostics)
	assert.Equal(t, "grok_audit", rep.Diagnostics[0].Source)
	require.Len(t, rep.GrokAudit, 1)
	assert.False(t, rep.GrokAudit[0].Valid)
	assert.Equal(t, "critical", rep.GrokAudit[0].Risk)
	assert.Contains(t, rep.GrokAudit[0].CompileError, "exceeds audit cap")

	start = time.Now()
	dbg := DebugRunArbiter(ArbiterDebugRequest{
		Script:        script,
		ExtraPatterns: extra,
	})
	assert.Less(t, time.Since(start), 1*time.Second)
	assert.False(t, dbg.OK)
	assert.Contains(t, dbg.Error, "exceeds audit cap")
}

// Round-5 Bug #2: depth > maxCloneInputDepth must charge step() first so an 8M-slot
// shared slice positioned at depth 62..64 cannot bypass the 262,144-node budget.
func TestRound5_Bug2_MaxDepthStillChargesStepBudget(t *testing.T) {
	x := make([]any, 4096)
	for i := range x {
		x[i] = x
	}
	y := make([]any, 2048)
	for i := range y {
		y[i] = x
	}
	var z any = y
	for i := 0; i < maxCloneInputDepth-2; i++ {
		z = []any{z}
	}

	cli := NewMockDQLClient(map[string]map[string]any{
		"*": {"status_code": int64(200), "series": []any{}, "z": z},
	}, nil)

	start := time.Now()
	resp, err := cli.Query(token.InvalidLnColPos, "L::test", "dql", 10, 0, 0, nil, false, false)
	elapsedDQL := time.Since(start)
	require.NoError(t, err)
	assert.Less(t, elapsedDQL, 2*time.Second, "MockDQLClient.Query depth-64 bomb took %v", elapsedDQL)
	assert.NotNil(t, resp["z"])

	// Deterministically verify step budget fired before exhausting 8M slots.
	cs := newCloneState()
	_, _ = cs.clone(z, 0)
	assert.Equal(t, maxCloneInputNodes, cs.nodes, "cloneState must hit the node budget on depth-64 bomb")

	start = time.Now()
	ns := newNormState()
	normOut, _, _ := ns.norm(z, 0)
	elapsedNorm := time.Since(start)
	assert.Less(t, elapsedNorm, 2*time.Second, "normalizeJSONNumbersValue depth-64 bomb took %v", elapsedNorm)
	assert.NotNil(t, normOut)
	assert.Equal(t, maxCloneInputNodes, ns.nodes, "normState must hit the node budget on depth-64 bomb")

	start = time.Now()
	res := DebugRunPipeline(PipelineDebugRequest{
		Script:               `add_key(ok, true)`,
		Input:                PipelineInput{Fields: map[string]any{"z": z}},
		DisableStatusMapping: true,
	})
	elapsedPipe := time.Since(start)
	assert.Less(t, elapsedPipe, 2*time.Second, "DebugRunPipeline depth-64 bomb took %v", elapsedPipe)
	require.True(t, res.OK, "err=%s", res.Error)
	assert.Equal(t, true, res.Fields["ok"])
}
