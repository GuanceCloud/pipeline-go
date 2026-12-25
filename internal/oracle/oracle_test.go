// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package oracle

import (
	"context"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubMutatingBackend struct {
	name   string
	mutate func(PipelineResult) PipelineResult
}

func (s stubMutatingBackend) Name() string { return s.name }
func (s stubMutatingBackend) RunPipeline(ctx context.Context, tc PipelineCase) PipelineResult {
	res := LegacyPipelineBackend{}.RunPipeline(ctx, tc)
	if s.mutate != nil {
		return s.mutate(res)
	}
	return res
}

func TestOraclePipelineCorpusAndTypedComparator(t *testing.T) {
	fixedTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	cases := []PipelineCase{
		{
			ID:          "routing_and_cast",
			EntryScript: "route.p",
			Scripts: map[string]string{
				"route.p": `
json(_, http.status, status_code)
cast(status_code, "int")
if status_code >= 500 {
    add_key(level, "error")
} else {
    add_key(level, "info")
}
set_tag(env, "prod")
`,
			},
			Category:    point.Logging,
			Measurement: "nginx",
			Fields: map[string]any{
				"message": `{"http":{"status":"503"}}`,
			},
			Time: fixedTime,
		},
		{
			ID:          "drop_and_subpoint",
			EntryScript: "drop.p",
			Scripts: map[string]string{
				"drop.p": `
add_key(seen, true)
drop()
`,
			},
			Category:    point.Logging,
			Measurement: "app",
			Fields:      map[string]any{"message": "drop me"},
			Time:        fixedTime,
		},
		{
			ID:          "compile_error_case",
			EntryScript: "bad.p",
			Scripts: map[string]string{
				"bad.p": `x = 1 / 0`,
			},
			Category:    point.Logging,
			Measurement: "app",
			Fields:      map[string]any{"message": "bad"},
			Time:        fixedTime,
		},
	}

	// Differential parity between Legacy AST and Register VM (single + RunBatch) must have 0 mismatches.
	rep := RunPipelineCorpus(
		context.Background(),
		LegacyPipelineBackend{},
		[]PipelineBackend{VMPipelineBackend{}, VMBatchPipelineBackend{}},
		cases,
	)
	require.Equal(t, len(cases), rep.Total)
	require.Equal(t, len(cases), rep.Passed)
	require.Equal(t, 0, rep.Failed)
	require.Empty(t, rep.Mismatches)

	// Comparator must catch subtle type drift (int64 vs float64) that JSON equality misses.
	typeDrift := stubMutatingBackend{
		name: "type-drift",
		mutate: func(r PipelineResult) PipelineResult {
			for i := range r.KVs {
				if r.KVs[i].Key == "status_code" && r.KVs[i].Value.Kind == "int64" {
					r.KVs[i].Value = TypedValue{Kind: "float64", Float: float64(r.KVs[i].Value.Int)}
				}
			}
			return r
		},
	}
	driftRep := RunPipelineCorpus(context.Background(), LegacyPipelineBackend{}, []PipelineBackend{typeDrift}, cases[:1])
	require.Equal(t, 1, driftRep.Failed)
	require.Len(t, driftRep.Mismatches, 1)
	assert.Equal(t, "kv.status_code.value", driftRep.Mismatches[0].Diffs[0].Field)
}

func TestOracleArbiterCorpus(t *testing.T) {
	cases := []ArbiterCase{
		{
			ID:   "arbiter_stdout_and_push_log",
			Name: "rule1.p",
			Script: `
total = 0
for i = 0; i < 5; i += 1 {
    total += i
}
printf("total=%v", total)
push_log({"fields": {"message": "ok"}})
`,
		},
	}
	rep := RunArbiterCorpus(context.Background(), LegacyArbiterBackend{}, []ArbiterBackend{LegacyArbiterBackend{}}, cases)
	require.Equal(t, 1, rep.Passed)
	require.Equal(t, 0, rep.Failed)
}
