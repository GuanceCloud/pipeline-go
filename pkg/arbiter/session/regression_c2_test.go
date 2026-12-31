// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package session

import (
	"context"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/contract"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegression_CooldownNotPrematurelyDeletedDuringCatchup(t *testing.T) {
	T := int64(1_766_900_000_000)
	clk := execctx.NewVirtualClock(time.UnixMilli(T))
	mockRedis := state.NewMockRedisClient(state.WithMockClock(clk))
	rs := state.NewRedisStore(mockRedis, state.WithRedisClock(clk))
	part := state.PartitionKey{WorkspaceUUID: "ws1", Mode: "siem", RuleID: "r-cd-catchup", PartitionKey: "__rule__", StateEpoch: 1}
	ctx := context.Background()

	c := &contract.Contract{
		ID:         "r-cd-catchup",
		Version:    1,
		StateEpoch: 1,
		Execution:  contract.ExecutionSpec{Profile: execctx.ProfileDetect},
		Outputs: contract.OutputSpec{
			Signals: map[string]contract.SignalSpec{
				"alert": {Cooldown: "1h", Stage: 1},
			},
		},
	}

	runWin := func(execID string, eventTimeMS int64) *CommitOutcome {
		lease, err := rs.AcquireLease(ctx, part, "w1", time.Minute, clk.Now().UnixMilli())
		require.NoError(t, err)
		defer func() { _ = rs.ReleaseLease(ctx, lease) }()

		ec := &execctx.Context{
			WorkspaceUUID:    "ws1",
			Mode:             "siem",
			RuleID:           "r-cd-catchup",
			RuleVersion:      1,
			StateEpoch:       1,
			PartitionKey:     "__rule__",
			ExecutionID:      execID,
			Profile:          execctx.ProfileDetect,
			SideEffectPolicy: execctx.DefaultSideEffectPolicy(execctx.ProfileDetect),
			EventTimeMS:      eventTimeMS,
			Clock:            clk,
		}
		sess, err := New(ec, c, rs)
		require.NoError(t, err)
		_, err = sess.EmitSignal(ctx, "alert", "high", map[string]any{"entity_id": "ent-1"})
		require.NoError(t, err)
		out, err := sess.Commit(ctx, lease, eventTimeMS, "", true)
		require.NoError(t, err)
		return out
	}

	out1 := runWin("catchup-1", T-2*3600*1000)
	require.Len(t, out1.EmittedSignals, 1)

	out2 := runWin("catchup-2", T-2*3600*1000+5*60*1000)
	require.Empty(t, out2.EmittedSignals)
	require.Len(t, out2.SuppressedSignals, 1)

	// Window 3 is only 10 minutes after Window 1 (well within the 1h cooldown).
	// Cooldown GC must NOT delete the active event-time cooldown using wall-clock NowMS.
	out3 := runWin("catchup-3", T-2*3600*1000+10*60*1000)
	assert.Empty(t, out3.EmittedSignals, "cooldown must remain active for catchup window within 1h")
	assert.Len(t, out3.SuppressedSignals, 1)
}
