// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package execctx

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultSideEffectPolicy_DetectDeniesPushLog(t *testing.T) {
	p := DefaultSideEffectPolicy(ProfileDetect)
	assert.Equal(t, SideEffectDeny, p.HTTPRequest)
	assert.Equal(t, SideEffectDeny, p.CallFunc)
	assert.Equal(t, SideEffectDeny, p.PushLog)
	assert.Equal(t, SideEffectAllow, p.SignalEmit)
}

func TestContext_ModeCloneAndToMap(t *testing.T) {
	vc := NewVirtualClock(time.UnixMilli(1_700_000_000_000))
	orig := &Context{
		WorkspaceUUID:    "ws_1",
		Mode:             "siem",
		RuleID:           "rule_1",
		RuleVersion:      3,
		StateEpoch:       2,
		TenantEpoch:      1,
		PartitionKey:     "p_1",
		ExecutionID:      "exec_1",
		DedupKey:         "dedup_1",
		Profile:          ProfileDetect,
		SideEffectPolicy: DefaultSideEffectPolicy(ProfileDetect),
		Window:           TimeWindow{StartMS: 1000, EndMS: 2000},
		WatermarkMS:      1000,
		EntityType:       "host",
		EntityID:         "h1",
		PeerGroups:       []string{"g1", "g2"},
		EventID:          "ev1",
		EventTimeMS:      1500,
		Input: map[string]any{
			"nested": map[string]any{"k": "v"},
			"arr":    []any{"a", "b"},
		},
		Clock: vc,
	}

	cp := orig.Clone()
	require.NotNil(t, cp)
	assert.Equal(t, "siem", cp.Mode)
	assert.Equal(t, vc, cp.Clock)

	// Mutating clone must not affect original.
	cp.Mode = "cspm"
	cp.PeerGroups[0] = "mutated"
	cp.Input["nested"].(map[string]any)["k"] = "mutated"
	cp.Input["arr"].([]any)[0] = "mutated"

	assert.Equal(t, "siem", orig.Mode)
	assert.Equal(t, "g1", orig.PeerGroups[0])
	assert.Equal(t, "v", orig.Input["nested"].(map[string]any)["k"])
	assert.Equal(t, "a", orig.Input["arr"].([]any)[0])

	m := orig.ToMap()
	assert.Equal(t, "siem", m["mode"])
	assert.Equal(t, "ws_1", m["workspace_uuid"])
	assert.Equal(t, "rule_1", m["rule_id"])
}
