package arbiter

import (
	"bytes"
	"sync"
	"testing"

	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProgramCacheAndCompiledScriptConcurrent(t *testing.T) {
	cache := NewProgramCache(8)
	src := `
x = 1 + 2
printf("val=%v", x)
`
	var buf bytes.Buffer
	require.NoError(t, Run("cached.p", src,
		WithFuncs(funcs.Funcs),
		WithStdout(&buf),
		WithProgramCache(cache),
	))
	assert.Equal(t, "val=3", buf.String())
	assert.Equal(t, 1, cache.Len())

	// Second execution hits cache without increasing entry count.
	buf.Reset()
	require.NoError(t, Run("cached.p", src,
		WithFuncs(funcs.Funcs),
		WithStdout(&buf),
		WithProgramCache(cache),
	))
	assert.Equal(t, "val=3", buf.String())
	assert.Equal(t, 1, cache.Len())

	// Mutating custom function map produces a different cache fingerprint.
	customA := map[string]*runtimev2.Fn{
		"tag": {
			CallCheck: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError { return nil },
			Call: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError {
				ctx.Regs.ReturnAppend(runtimev2.V{V: "A", T: ast.String})
				return nil
			},
		},
	}
	customB := map[string]*runtimev2.Fn{
		"tag": {
			CallCheck: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError { return nil },
			Call: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError {
				ctx.Regs.ReturnAppend(runtimev2.V{V: "B", T: ast.String})
				return nil
			},
		},
	}
	require.NoError(t, Run("custom.p", `v = tag()`, WithFuncs(customA), WithProgramCache(cache)))
	require.NoError(t, Run("custom.p", `v = tag()`, WithFuncs(customB), WithProgramCache(cache)))
	assert.Equal(t, 3, cache.Len())

	// In-place mutation of an existing fn map must also produce a new fingerprint.
	customMut := map[string]*runtimev2.Fn{
		"tag": {
			CallCheck: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError { return nil },
			Call: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError {
				ctx.Regs.ReturnAppend(runtimev2.V{V: "M1", T: ast.String})
				return nil
			},
		},
		"printf": funcs.Funcs["printf"],
	}
	buf.Reset()
	require.NoError(t, Run("mut.p", `printf("%s", tag())`, WithFuncs(customMut), WithStdout(&buf), WithProgramCache(cache)))
	assert.Equal(t, "M1", buf.String())

	customMut["tag"] = &runtimev2.Fn{
		CallCheck: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError { return nil },
		Call: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError {
			ctx.Regs.ReturnAppend(runtimev2.V{V: "M2", T: ast.String})
			return nil
		},
	}
	buf.Reset()
	require.NoError(t, Run("mut.p", `printf("%s", tag())`, WithFuncs(customMut), WithStdout(&buf), WithProgramCache(cache)))
	assert.Equal(t, "M2", buf.String())

	// Empty script hashes cleanly via unsafe.StringData without panicking.
	emptyKey := makeProgramCacheKey("empty.p", "", funcs.Funcs)
	assert.Equal(t, 0, emptyKey.scriptLen)
	assert.Error(t, Run("empty.p", "", WithFuncs(funcs.Funcs), WithProgramCache(cache)))

	// Concurrent execution of Compile() + Run() under -race.
	compiled, err := Compile("conc.p", src, WithFuncs(funcs.Funcs))
	require.NoError(t, err)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				var out bytes.Buffer
				assert.NoError(t, compiled.Run(WithStdout(&out)))
				assert.Equal(t, "val=3", out.String())

				var out2 bytes.Buffer
				assert.NoError(t, Run("cached.p", src,
					WithFuncs(funcs.Funcs),
					WithStdout(&out2),
					WithProgramCache(cache),
				))
				assert.Equal(t, "val=3", out2.String())
			}
		}()
	}
	wg.Wait()
}

func BenchmarkArbiterRunUncached(b *testing.B) {
	src := `
total = 0
for i = 0; i < 20; i += 1 {
    if i % 2 == 0 {
        total += i
    }
}
`
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := Run("bench.p", src, WithFuncs(funcs.Funcs), WithProgramCache(nil)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkArbiterRunCached(b *testing.B) {
	src := `
total = 0
for i = 0; i < 20; i += 1 {
    if i % 2 == 0 {
        total += i
    }
}
`
	cache := NewProgramCache(64)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := Run("bench.p", src, WithFuncs(funcs.Funcs), WithProgramCache(cache)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkArbiterRunPreCompiled(b *testing.B) {
	src := `
total = 0
for i = 0; i < 20; i += 1 {
    if i % 2 == 0 {
        total += i
    }
}
`
	compiled, err := Compile("bench.p", src, WithFuncs(funcs.Funcs))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := compiled.Run(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkProgramCacheKey(b *testing.B) {
	src := `
total = 0
for i = 0; i < 20; i += 1 {
    if i % 2 == 0 {
        total += i
    }
}
`
	b.ReportAllocs()
	var sink programCacheKey
	for i := 0; i < b.N; i++ {
		sink = makeProgramCacheKey("bench.p", src, funcs.Funcs)
	}
	_ = sink
}
