package arbiter

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/contract"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	sc "github.com/GuanceCloud/pipeline-go/pkg/arbiter/script"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/session"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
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

type cancelSignal struct {
	cancelled bool
}

func (s cancelSignal) ExitSignal() bool { return s.cancelled }

func TestProgramCacheProfileRegistryABIAndContractIsolation(t *testing.T) {
	cache := NewProgramCache(16)
	src := `x = lowercase("ABC"); printf("%s", x)`

	// 1. Repeated calls with FuncsForProfile(ProfileDetect) MUST hit the same cache entry.
	det1, err := cache.getOrCompile("p.p", src, funcs.FuncsForProfile(execctx.ProfileDetect), sc.Options{
		Profile:        execctx.ProfileDetect,
		ContractDigest: "digest-a",
	})
	require.NoError(t, err)
	det2, err := cache.getOrCompile("p.p", src, funcs.FuncsForProfile(execctx.ProfileDetect), sc.Options{
		Profile:        execctx.ProfileDetect,
		ContractDigest: "digest-a",
	})
	require.NoError(t, err)
	assert.Same(t, det1, det2, "FuncsForProfile pointer identity must yield cache hit")
	assert.Equal(t, 1, cache.Len())

	// 2. Distinct Profile, ContractDigest, RegistryVersion, LanguageABI, or Legacy MUST miss.
	_, err = cache.getOrCompile("p.p", src, funcs.FuncsForProfile(execctx.ProfileJudge), sc.Options{
		Profile:        execctx.ProfileJudge,
		ContractDigest: "digest-a",
	})
	require.NoError(t, err)
	assert.Equal(t, 2, cache.Len())

	_, err = cache.getOrCompile("p.p", src, funcs.FuncsForProfile(execctx.ProfileDetect), sc.Options{
		Profile:        execctx.ProfileDetect,
		ContractDigest: "digest-b",
	})
	require.NoError(t, err)
	assert.Equal(t, 3, cache.Len())

	_, err = cache.getOrCompile("p.p", src, funcs.FuncsForProfile(execctx.ProfileDetect), sc.Options{
		Profile:         execctx.ProfileDetect,
		ContractDigest:  "digest-a",
		RegistryVersion: 2,
	})
	require.NoError(t, err)
	assert.Equal(t, 4, cache.Len())

	_, err = cache.getOrCompile("p.p", src, funcs.FuncsForProfile(execctx.ProfileDetect), sc.Options{
		Profile:        execctx.ProfileDetect,
		ContractDigest: "digest-a",
		LanguageABI:    parser.LanguageABIWave1,
	})
	require.NoError(t, err)
	assert.Equal(t, 5, cache.Len())

	_, err = cache.getOrCompile("p.p", src, funcs.FuncsForProfile(execctx.ProfileDetect), sc.Options{
		Legacy:         true,
		Profile:        execctx.ProfileDetect,
		ContractDigest: "digest-a",
	})
	require.NoError(t, err)
	assert.Equal(t, 6, cache.Len())
}

func TestScriptRuntimeBindingAndVMSandboxBounds(t *testing.T) {
	clk := execctx.NewVirtualClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))
	cA := &contract.Contract{
		ID:        "r_bind",
		Version:   1,
		Execution: contract.ExecutionSpec{Profile: execctx.ProfileDetect},
	}
	cB := &contract.Contract{
		ID:        "r_bind",
		Version:   2,
		Execution: contract.ExecutionSpec{Profile: execctx.ProfileDetect},
	}
	digestA := cA.Digest()

	compiled, err := sc.Compile("bound.p", `v = lowercase("HELLO")`, funcs.FuncsForProfile(execctx.ProfileDetect), sc.Options{
		Profile:        execctx.ProfileDetect,
		ContractDigest: digestA,
	})
	require.NoError(t, err)
	assert.Equal(t, execctx.ProfileDetect, compiled.Profile())
	assert.Equal(t, digestA, compiled.ContractDigest())

	// Matching session + contract passes.
	ecDetect := &execctx.Context{
		WorkspaceUUID: "ws", RuleID: "r_bind", StateEpoch: 1, PartitionKey: "p",
		ExecutionID: "e1", Profile: execctx.ProfileDetect, Clock: clk,
	}
	sessDetect, err := session.New(ecDetect, cA, store)
	require.NoError(t, err)
	require.NoError(t, compiled.RunWithOptions(sc.RunOptions{
		Private:        map[runtimev2.TaskP]any{funcs.PSession: sessDetect},
		Fuel:           10000,
		MaxCallDepth:   16,
		MaxMemoryBytes: 1 << 20,
		ErrorOnSignal:  true,
	}))

	// Profile mismatch rejected.
	ecJudge := &execctx.Context{
		WorkspaceUUID: "ws", RuleID: "r_bind", StateEpoch: 1, PartitionKey: "p",
		ExecutionID: "e2", Profile: execctx.ProfileJudge, Clock: clk,
	}
	sessJudge, err := session.New(ecJudge, &contract.Contract{
		ID: "r_bind", Execution: contract.ExecutionSpec{Profile: execctx.ProfileJudge},
	}, store)
	require.NoError(t, err)
	err = compiled.Run(nil, map[runtimev2.TaskP]any{funcs.PSession: sessJudge})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "profile")

	// Contract digest mismatch rejected.
	sessWrongContract, err := session.New(ecDetect, cB, store)
	require.NoError(t, err)
	err = compiled.Run(nil, map[runtimev2.TaskP]any{funcs.PSession: sessWrongContract})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "contract")

	// Missing contract at runtime when compiled with ContractDigest is rejected.
	err = compiled.Run(nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "contract")

	// Runtime bounds must NOT pollute ProgramCache keys.
	cache := NewProgramCache(16)
	require.NoError(t, Run("bounds_cache.p", `v = lowercase("HELLO")`,
		WithProgramCache(cache),
		WithProfile(execctx.ProfileDetect),
		WithExecutionBounds(100_000, 32, 1<<20),
	))
	require.NoError(t, Run("bounds_cache.p", `v = lowercase("HELLO")`,
		WithProgramCache(cache),
		WithProfile(execctx.ProfileDetect),
		WithExecutionBounds(500_000, 64, 4<<20),
	))
	assert.Equal(t, 1, cache.Len(), "runtime sandbox bounds must not split ProgramCache entries")
	assert.Equal(t, uint64(1), cache.Stats().Hits)

	// Sandbox bounds: Fuel exhaustion, Memory exhaustion, ErrorOnSignal vs exit().
	loopProg, err := sc.Compile("loop.p", `for ;; {}`, funcs.FuncsForProfile(execctx.ProfileDetect), sc.Options{
		Profile: execctx.ProfileDetect,
	})
	require.NoError(t, err)

	err = loopProg.RunWithOptions(sc.RunOptions{
		Fuel:          200,
		ErrorOnSignal: true,
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, vm.ErrFuelExhausted), "expected ErrFuelExhausted, got: %v", err)

	err = loopProg.RunWithOptions(sc.RunOptions{
		Signal:        cancelSignal{cancelled: true},
		Fuel:          200,
		ErrorOnSignal: true,
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, sc.ErrCancelled), "expected ErrCancelled, got: %v", err)

	exitProg, err := sc.Compile("exit.p", `exit()`, funcs.FuncsForProfile(execctx.ProfileDetect), sc.Options{
		Profile: execctx.ProfileDetect,
	})
	require.NoError(t, err)
	require.NoError(t, exitProg.RunWithOptions(sc.RunOptions{ErrorOnSignal: true}), "script exit() must return nil even with ErrorOnSignal=true")

	memProg, err := sc.Compile("mem.p", `a = [1]; for i = 0; i < 1000; i += 1 { a = append(a, i, i, i, i) }`, funcs.FuncsForProfile(execctx.ProfileDetect), sc.Options{
		Profile: execctx.ProfileDetect,
	})
	require.NoError(t, err)
	err = memProg.RunWithOptions(sc.RunOptions{MaxMemoryBytes: 32 * 1024})
	require.Error(t, err)
	assert.True(t, errors.Is(err, vm.ErrMemoryLimitExceeded), "expected ErrMemoryLimitExceeded, got: %v", err)

	// Host container isolation: mutating exec_context() output does not mutate original host container.
	hostMap := map[string]any{"k": "orig"}
	isoProg, err := sc.Compile("iso.p", `m = exec_context()`, funcs.FuncsForProfile(execctx.ProfileDetect), sc.Options{
		Profile: execctx.ProfileDetect,
	})
	require.NoError(t, err)
	ecDetect.Input = map[string]any{"nested": hostMap}
	require.NoError(t, isoProg.RunWithOptions(sc.RunOptions{
		Private: map[runtimev2.TaskP]any{
			funcs.PExecContext: ecDetect,
			funcs.PContext:     context.Background(),
		},
	}))
	assert.Equal(t, "orig", hostMap["k"])
}

func TestUnprofiledCompiledScriptRejectedUnderStatefulProfile(t *testing.T) {
	clk := execctx.NewVirtualClock(time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC))
	store := state.NewMemoryStore(state.WithClock(clk))
	ec := &execctx.Context{
		WorkspaceUUID:    "ws-unprof",
		Mode:             "siem",
		RuleID:           "r-unprof",
		StateEpoch:       1,
		PartitionKey:     "__rule__",
		ExecutionID:      "exec-unprof",
		Profile:          execctx.ProfileDetect,
		SideEffectPolicy: execctx.DefaultSideEffectPolicy(execctx.ProfileDetect),
		Window:           execctx.TimeWindow{StartMS: 1000, EndMS: 2000},
		Clock:            clk,
	}
	sess, err := session.New(ec, nil, store)
	require.NoError(t, err)

	cs, err := Compile("trig.p", `trigger(result="alert", status="high")`, WithEngineVM())
	require.NoError(t, err)

	// An unprofiled CompiledScript (compiled with fastTrigger and full funcs.Funcs)
	// MUST NOT execute under ProfileDetect or ProfileJudge.
	err = cs.Run(WithSession(sess))
	require.Error(t, err, "unprofiled CompiledScript must be rejected under ProfileDetect")

	err = cs.Run(WithProfile(execctx.ProfileJudge))
	require.Error(t, err, "unprofiled CompiledScript must be rejected under ProfileJudge")
}
