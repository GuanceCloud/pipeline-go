// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"testing"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sampleAccessJSON = `{"http":{"status":503,"method":"POST","path":"/api/v1/orders","latency_ms":142.5,"user_agent":"Mozilla/5.0"},"user":{"id":"u_88421","tier":"enterprise","region":"cn-hangzhou"},"trace":{"id":"4bf92f3577b34da6a3ce929d0e0e4736","span":"00f067aa0ba902b7"},"service":{"name":"checkout","version":"v2.14.0","env":"prod"},"extra":{"retry":true,"bytes":4096}}`

func TestJSONPlanMatchesGJSONGet(t *testing.T) {
	paths := []string{
		"http.status",
		"http.method",
		"http.path",
		"http.latency_ms",
		"user.id",
		"trace.id",
		"service.name",
		"extra.retry",
		"missing.field",
	}

	plan := CompileJSONPlan(paths)
	dst := make([]JSONPlanResult, plan.Len())
	require.NoError(t, plan.Extract(sampleAccessJSON, dst))

	for i, path := range paths {
		stmts, err := parser.ParsePipeline("t.p", path)
		require.NoError(t, err)
		compiled := compileGJSONPathData(stmts[0])
		wantVal, wantDT, wantErr := GJSONGet(sampleAccessJSON, stmts[0], compiled)
		if wantErr != nil {
			assert.False(t, dst[i].Found, "path=%s", path)
			continue
		}
		assert.True(t, dst[i].Found, "path=%s", path)
		assert.Equal(t, wantDT, dst[i].DType, "path=%s", path)
		assert.Equal(t, wantVal, dst[i].Value, "path=%s", path)
	}

	assert.Error(t, plan.Extract("{bad json", dst))
}

func BenchmarkMultiJSON8_LegacyGJSONGet(b *testing.B) {
	paths := []string{
		"http.status",
		"http.method",
		"http.path",
		"http.latency_ms",
		"user.id",
		"trace.id",
		"service.name",
		"extra.retry",
	}
	nodes := make([]*ast.Node, len(paths))
	compiled := make([]*compiledGJSONPath, len(paths))
	for i, p := range paths {
		stmts, err := parser.ParsePipeline("b.p", p)
		if err != nil {
			b.Fatal(err)
		}
		nodes[i] = stmts[0]
		compiled[i] = compileGJSONPathData(stmts[0])
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range nodes {
			_, _, _ = GJSONGet(sampleAccessJSON, nodes[j], compiled[j])
		}
	}
}

func BenchmarkMultiJSON8_JSONPlan(b *testing.B) {
	paths := []string{
		"http.status",
		"http.method",
		"http.path",
		"http.latency_ms",
		"user.id",
		"trace.id",
		"service.name",
		"extra.retry",
	}
	plan := CompileJSONPlan(paths)
	dst := make([]JSONPlanResult, plan.Len())

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := plan.Extract(sampleAccessJSON, dst); err != nil {
			b.Fatal(err)
		}
	}
}
