// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package arbiter_test

import (
	"context"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter"
	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompileWithContractHeader_EndToEnd(t *testing.T) {
	ctx := context.Background()
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))

	scriptWithHeader := `
# @arbiter-contract
# id: header_ueba_rule
# version: 1
# state_epoch: 1
# execution:
#   profile: detect
#   interval: 5m
# state:
#   ttl: 30d
#   ttl_mode: sliding
# models:
#   user_bytes:
#     entity: user_id
#     features:
#       bytes_out:
#         type: numeric_stats
#         min_samples: 5
# outputs:
#   signals:
#     high_bytes:
#       cooldown: 10m
# @end-arbiter-contract

ec = exec_context()
res = model_eval_update("user_bytes", {"bytes_out": ec["input"]["bytes"]})
if res["status"] == "ok" && res["score"] >= 0.8 {
    signal_emit("high_bytes", "high", {"score": res["score"]})
}
`

	// 1. Compiles cleanly, extracts contract, and executes with a matching DecisionSession.
	cs, c, err := arbiter.CompileWithContractHeader("header_ueba.p", scriptWithHeader)
	require.NoError(t, err)
	require.NotNil(t, cs)
	require.NotNil(t, c)
	assert.Equal(t, "header_ueba_rule", c.ID)
	assert.Equal(t, execctx.ProfileDetect, c.Execution.Profile)

	store := state.NewMemoryStore(state.WithClock(clk))
	part := state.PartitionKey{
		WorkspaceUUID: "ws_hdr",
		RuleID:        c.ID,
		PartitionKey:  "__rule__",
		StateEpoch:    1,
	}
	lease, err := store.AcquireLease(ctx, part, "w1", time.Minute, clk.Now().UnixMilli())
	require.NoError(t, err)

	for i := 0; i < 6; i++ {
		ec := &execctx.Context{
			WorkspaceUUID: part.WorkspaceUUID,
			RuleID:        c.ID,
			RuleVersion:   c.Version,
			StateEpoch:    c.StateEpoch,
			PartitionKey:  part.PartitionKey,
			ExecutionID:   "exec_hdr_" + string(rune('a'+i)),
			Profile:       execctx.ProfileDetect,
			EntityID:      "alice",
			Clock:         clk,
			Input:         map[string]any{"user_id": "alice", "bytes": float64(100 + i)},
		}
		sess, err := session.New(ec, c, store)
		require.NoError(t, err)
		require.NoError(t, cs.Run(arbiter.WithSession(sess)))
		_, err = sess.Commit(ctx, lease, clk.Now().UnixMilli(), "", true)
		require.NoError(t, err)
	}

	// 2. Downward isolation (ProfileReplay on a detect header contract) compiles cleanly.
	csReplay, cReplay, err := arbiter.CompileWithContractHeader(
		"header_ueba_replay.p",
		scriptWithHeader,
		arbiter.WithProfile(execctx.ProfileReplay),
	)
	require.NoError(t, err)
	require.NotNil(t, csReplay)
	assert.Equal(t, c.Digest(), cReplay.Digest())

	// 3. Narrowing WithFuncs without modeling builtins rejects model_eval_update at compile time.
	noModelFns := funcs.FuncsForProfile(execctx.ProfileDetect)
	delete(noModelFns, "model_eval")
	delete(noModelFns, "model_eval_update")
	delete(noModelFns, "model_drift")
	_, _, err = arbiter.CompileWithContractHeader("no_model.p", scriptWithHeader, arbiter.WithFuncs(noModelFns))
	require.Error(t, err)

	// 4. Escalating a judge header contract to detect fails closed.
	judgeHeaderScript := `# @arbiter-contract
# id: judge_only
# execution:
#   profile: judge
# @end-arbiter-contract
ec = exec_context()
`
	_, _, err = arbiter.CompileWithContractHeader("esc.p", judgeHeaderScript, arbiter.WithProfile(execctx.ProfileDetect))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "profile mismatch")

	// 5. Undeclared model reference in script fails closed via CheckScript.
	badRefScript := `# @arbiter-contract
# id: bad_ref
# execution:
#   profile: detect
# @end-arbiter-contract
res = model_eval("missing_model", {"x": 1.0})
`
	_, _, err = arbiter.CompileWithContractHeader("bad_ref.p", badRefScript)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "UNKNOWN_MODEL_REF")

	// 6. Malformed header fails closed.
	_, _, err = arbiter.CompileWithContractHeader("bad_hdr.p", "# @arbiter-contract\n# id: unclosed\nx = 1\n")
	require.Error(t, err)

	// 7. Plain script without header compiles cleanly and returns nil contract.
	plainCS, plainC, err := arbiter.CompileWithContractHeader("plain.p", `x = lowercase("OK")`)
	require.NoError(t, err)
	require.NotNil(t, plainCS)
	assert.Nil(t, plainC)
}
