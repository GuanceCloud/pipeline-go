// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestP0TaskContextConstants(t *testing.T) {
	assert.Equal(t, runtimev2.TaskP("P_EXEC_CONTEXT"), PExecContext)
	assert.Equal(t, runtimev2.TaskP("P_DECISION_SESSION"), PSession)
	assert.Equal(t, runtimev2.TaskP("P_CLOCK"), PClock)
}

func TestP0TimeNowVirtualClock(t *testing.T) {
	t1 := time.Date(2028, 3, 15, 10, 20, 30, 123456789, time.UTC)
	vc := execctx.NewVirtualClock(t1)

	t.Run("via_PClock", func(t *testing.T) {
		runCase(t, ProgCase{
			Name:   "time_now_pclock",
			Script: `printf("%v,%v,%v,%v", time_now("s"), time_now("ms"), time_now("us"), time_now("ns"))`,
			Stdout: fmt.Sprintf("%d,%d,%d,%d", t1.Unix(), t1.UnixMilli(), t1.UnixMicro(), t1.UnixNano()),
		}, map[runtimev2.TaskP]any{
			PClock: vc,
		})

		vc.Advance(5 * time.Second)
		t2 := t1.Add(5 * time.Second)
		runCase(t, ProgCase{
			Name:   "time_now_pclock_advanced",
			Script: `printf("%v", time_now("s"))`,
			Stdout: fmt.Sprintf("%d", t2.Unix()),
		}, map[runtimev2.TaskP]any{
			PClock: vc,
		})
	})

	t.Run("via_PExecContext", func(t *testing.T) {
		ctxTime := time.Date(2029, 7, 4, 8, 0, 0, 0, time.UTC)
		ec := &execctx.Context{
			RuleID: "rule-1",
			Clock:  execctx.NewVirtualClock(ctxTime),
		}
		runCase(t, ProgCase{
			Name:   "time_now_execctx",
			Script: `printf("%v", time_now("ms"))`,
			Stdout: fmt.Sprintf("%d", ctxTime.UnixMilli()),
		}, map[runtimev2.TaskP]any{
			PExecContext: ec,
		})
	})

	t.Run("PClock_takes_precedence_over_PExecContext", func(t *testing.T) {
		clockTime := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
		ctxTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		runCase(t, ProgCase{
			Name:   "time_now_precedence",
			Script: `printf("%v", time_now("s"))`,
			Stdout: fmt.Sprintf("%d", clockTime.Unix()),
		}, map[runtimev2.TaskP]any{
			PClock:       execctx.NewVirtualClock(clockTime),
			PExecContext: &execctx.Context{Clock: execctx.NewVirtualClock(ctxTime)},
		})
	})
}

func TestP0DQLTimerangeGetVirtualClock(t *testing.T) {
	t.Run("fallback_uses_PClock", func(t *testing.T) {
		fixed := time.Date(2027, 6, 1, 12, 0, 0, 0, time.UTC)
		cli := dql.NewDQLOpenAPI("", dql.OpenAPIPath, "token", nil)
		// Leave cli.Timerange empty so dql_timerange_get computes [now-15m, now].
		end := fixed.UnixMilli()
		start := genTimeRange15min(end)

		runCase(t, ProgCase{
			Name:   "dql_timerange_pclock",
			Script: `printf("%v", dql_timerange_get())`,
			Stdout: fmt.Sprintf("[%d,%d]", start, end),
		}, map[runtimev2.TaskP]any{
			PDQLCli: cli,
			PClock:  execctx.NewVirtualClock(fixed),
		})
	})

	t.Run("fallback_uses_PExecContext", func(t *testing.T) {
		fixed := time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC)
		cli := dql.NewDQLOpenAPI("", dql.OpenAPIPath, "token", nil)
		end := fixed.UnixMilli()
		start := genTimeRange15min(end)

		runCase(t, ProgCase{
			Name:   "dql_timerange_execctx",
			Script: `printf("%v", dql_timerange_get())`,
			Stdout: fmt.Sprintf("[%d,%d]", start, end),
		}, map[runtimev2.TaskP]any{
			PDQLCli:      cli,
			PExecContext: &execctx.Context{Clock: execctx.NewVirtualClock(fixed)},
		})
	})
}

func TestP0ParseDateVirtualClock(t *testing.T) {
	// "14 May 19:11:40.164" matches the yearless redis log pattern (defaultYear: true).
	t.Run("default_year_from_PClock", func(t *testing.T) {
		fixed := time.Date(2031, 2, 10, 0, 0, 0, 0, time.UTC)
		want := time.Date(2031, 5, 14, 19, 11, 40, 164000000, time.UTC).UnixNano()

		runCase(t, ProgCase{
			Name:   "parse_date_pclock_year",
			Script: `ts, ok = parse_date("14 May 19:11:40.164", "UTC"); printf("%v,%v", ts, ok)`,
			Stdout: fmt.Sprintf("%d,true", want),
		}, map[runtimev2.TaskP]any{
			PClock: execctx.NewVirtualClock(fixed),
		})
	})

	t.Run("default_year_from_PExecContext", func(t *testing.T) {
		fixed := time.Date(2018, 9, 1, 0, 0, 0, 0, time.UTC)
		want := time.Date(2018, 5, 14, 19, 11, 40, 164000000, time.UTC).UnixNano()

		runCase(t, ProgCase{
			Name:   "parse_date_execctx_year",
			Script: `ts, ok = parse_date("14 May 19:11:40.164", "UTC"); printf("%v,%v", ts, ok)`,
			Stdout: fmt.Sprintf("%d,true", want),
		}, map[runtimev2.TaskP]any{
			PExecContext: &execctx.Context{Clock: execctx.NewVirtualClock(fixed)},
		})
	})
}

func TestP0FnTriggerUsesOwnParams(t *testing.T) {
	runCase(t, ProgCase{
		Name:   "trigger_named_and_positional_types",
		Script: `trigger(result=42, status="high", dimension_tags={"host": "h1"}, related_data={"k": 1}, check_workspace_uuid="ws-1")`,
		TriggerResult: []trigger.Data{
			{
				Result:             int64(42),
				Status:             "high",
				DimensionTags:      map[string]string{"host": "h1"},
				RelatedData:        map[string]any{"k": int64(1)},
				CheckWorkspaceUUID: "ws-1",
			},
		},
	})
}

func TestP0FnStrJoinUsesOwnParams(t *testing.T) {
	runCase(t, ProgCase{
		Name:   "str_join_named_params",
		Script: `printf("%v", str_join(li=["a", "b", 123, "c"], sep="-"))`,
		Stdout: "a-b-c",
	})

	// Passing wrong types must report FnStrJoinDesc's parameter name ("li"/"sep"), not FnDeleteDesc's ("map"/"key").
	s, err := engine.ParseV2("str_join_type_err", `x = 123; str_join(x, ",")`, Funcs)
	require.NoError(t, err)

	runErr := s.Run(nil, runtimev2.WithPrivate(map[runtimev2.TaskP]any{
		POptions: &opt.Option{},
		PStdout:  bytes.NewBuffer(nil),
		PTrigger: trigger.NewTr(),
	}))
	require.NotNil(t, runErr)
	assert.Contains(t, runErr.Error(), "li")
	assert.False(t, strings.Contains(runErr.Error(), "`map`"), "unexpected error referencing FnDeleteDesc: %s", runErr.Error())
}

func TestP0GenerateDocs2NilFnExpSafety(t *testing.T) {
	const dummyName = "__p0_nil_exp_test_fn__"
	Funcs[dummyName] = &runtimev2.Fn{
		CallCheck: func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError { return nil },
		Call:      func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError { return nil },
		Desc: runtimev2.FnDesc{
			Name: dummyName,
			Desc: "dummy function without example",
		},
	}
	defer delete(Funcs, dummyName)

	var docsList []*FuncElem
	var err error
	require.NotPanics(t, func() {
		docsList, err = GenerateDocs2()
	})
	require.NoError(t, err)

	found := false
	for _, elem := range docsList {
		if elem.Name == dummyName {
			found = true
			assert.Empty(t, elem.Examples)
			break
		}
	}
	assert.True(t, found, "expected %s in GenerateDocs2() output", dummyName)
}
