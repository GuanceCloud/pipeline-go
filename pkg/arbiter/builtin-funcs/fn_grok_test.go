// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrok(t *testing.T) {
	cases := []ProgCase{}
	cases = append(cases, cGrok.Progs...)
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			runCase(t, tc)
		})
	}
}

func runGrokCapture(t *testing.T, script string) []any {
	t.Helper()
	var captured []any
	fns := make(map[string]*runtimev2.Fn, len(Funcs)+1)
	for k, v := range Funcs {
		fns[k] = v
	}
	captureParams := []*runtimev2.Param{{Name: "v"}}
	fns["capture"] = &runtimev2.Fn{
		CallCheck: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError {
			return runtimev2.CheckPassParam(ctx, fn, captureParams)
		},
		Call: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError {
			v, err := runtimev2.GetParam(ctx, fn, captureParams, 0)
			if err != nil {
				return err
			}
			captured = append(captured, v)
			return nil
		},
	}

	s, err := engine.ParseV2("grok_type_test.p", script, fns)
	require.NoError(t, err)
	require.Nil(t, s.Run(nil, runtimev2.WithPrivate(map[runtimev2.TaskP]any{})))
	return captured
}

func TestGrokCacheTypeAnnotationIsolation(t *testing.T) {
	// Default patterns fast path: %{INT:x:int}, %{INT:x}, and %{INT:x:float}
	// denormalize to the exact same regex string, so caching by p.Denormalized()
	// would poison subsequent calls with the wrong Go value type.
	script := `
r1, ok1 = grok("123", "%{INT:x:int}")
r2, ok2 = grok("123", "%{INT:x}")
r3, ok3 = grok("123", "%{INT:x:float}")
r4, ok4 = grok("123", "%{INT:x:int}")
r5, ok5 = grok("123", "%{INT:x}")
r6, ok6 = grok("123", "%{INT:x:float}")
capture(r1["x"])
capture(r2["x"])
capture(r3["x"])
capture(r4["x"])
capture(r5["x"])
capture(r6["x"])
capture(ok1)
capture(ok2)
capture(ok3)
`
	vals := runGrokCapture(t, script)
	require.Len(t, vals, 9)
	assert.Equal(t, int64(123), vals[0])
	assert.Equal(t, "123", vals[1])
	assert.Equal(t, float64(123), vals[2])
	assert.Equal(t, int64(123), vals[3])
	assert.Equal(t, "123", vals[4])
	assert.Equal(t, float64(123), vals[5])
	assert.Equal(t, true, vals[6])
	assert.Equal(t, true, vals[7])
	assert.Equal(t, true, vals[8])

	// Extra patterns path: verify both inline type annotations and extra-pattern
	// definitions with different type annotations do not collide in cache.
	extraScript := `
e1, _ = grok("123", "%{MYNUM:x:int}", {"MYNUM": "[0-9]+"})
e2, _ = grok("123", "%{MYNUM:x}", {"MYNUM": "[0-9]+"})
e3, _ = grok("123", "%{MYNUM:x:float}", {"MYNUM": "[0-9]+"})
e4, _ = grok("123", "%{MY}", {"MY": "%{INT:x:int}"})
e5, _ = grok("123", "%{MY}", {"MY": "%{INT:x}"})
e6, _ = grok("123", "%{MY}", {"MY": "%{INT:x:float}"})
e7, _ = grok("123-456", "%{A:a:int}-%{B:b}", {"A": "[0-9]+", "B": "[0-9]+"})
e8, _ = grok("123-456", "%{A:a:int}-%{B:b}", {"B": "[0-9]+", "A": "[0-9]+"})
capture(e1["x"])
capture(e2["x"])
capture(e3["x"])
capture(e4["x"])
capture(e5["x"])
capture(e6["x"])
capture(e7["a"])
capture(e7["b"])
capture(e8["a"])
capture(e8["b"])
`
	extraVals := runGrokCapture(t, extraScript)
	require.Len(t, extraVals, 10)
	assert.Equal(t, int64(123), extraVals[0])
	assert.Equal(t, "123", extraVals[1])
	assert.Equal(t, float64(123), extraVals[2])
	assert.Equal(t, int64(123), extraVals[3])
	assert.Equal(t, "123", extraVals[4])
	assert.Equal(t, float64(123), extraVals[5])
	assert.Equal(t, int64(123), extraVals[6])
	assert.Equal(t, "456", extraVals[7])
	assert.Equal(t, int64(123), extraVals[8])
	assert.Equal(t, "456", extraVals[9])

	// Concurrent execution under -race across conflicting type annotations.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				got := runGrokCapture(t, script)
				assert.Equal(t, int64(123), got[0])
				assert.Equal(t, "123", got[1])
				assert.Equal(t, float64(123), got[2])
			}
		}()
	}
	wg.Wait()
}

func BenchmarkFnGrokFastPathHit(b *testing.B) {
	s, err := engine.ParseV2("bench_grok.p", `v, ok = grok("123", "%{INT:x:int}")`, Funcs)
	if err != nil {
		b.Fatal(err)
	}
	// Warm up cache.
	if err := s.Run(nil, runtimev2.WithPrivate(map[runtimev2.TaskP]any{})); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.Run(nil, runtimev2.WithPrivate(map[runtimev2.TaskP]any{})); err != nil {
			b.Fatal(err)
		}
	}
}

func TestArbiterGrokOversizedBlobFastReject(t *testing.T) {
	task := runtimev2.GetTask("grok_cap.p", Funcs)
	defer runtimev2.PutTask(task)

	huge := strings.Repeat("unmatched-blob ", (20<<20)/len("unmatched-blob ")+1)
	expr := &ast.CallExpr{
		Name: "grok",
		ParamNormalized: []*ast.Node{
			ast.WrapStringLiteral(&ast.StringLiteral{Val: huge}),
			ast.WrapStringLiteral(&ast.StringLiteral{Val: "%{COMMONAPACHELOG}"}),
			nil,
			nil,
		},
	}
	start := time.Now()
	err := FnGrok(task, expr)
	assert.Less(t, time.Since(start), time.Second)
	require.NotNil(t, err)
	assert.Contains(t, err.Error(), "grok input exceeds max size")
}

func BenchmarkFnGrokStaticExtraPatterns(b *testing.B) {
	s, err := engine.ParseV2("bench_grok_extra.p", `v, ok = grok("123-456", "%{A:a:int}-%{B:b}", {"A": "[0-9]+", "B": "[0-9]+"})`, Funcs)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.Run(nil, runtimev2.WithPrivate(map[runtimev2.TaskP]any{})); err != nil {
			b.Fatal(err)
		}
	}
}
