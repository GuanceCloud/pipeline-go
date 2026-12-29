// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package platypus

import (
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSingleCompileAndLazyLegacyEngine(t *testing.T) {
	scripts := map[string]string{
		"s1.p": `gjson(_, "a.b", "out"); add_key("ok", true)`,
	}

	for _, backend := range []lang.EngineBackend{lang.BackendAuto, lang.BackendVM} {
		ret, errs := NewScripts(scripts, lang.WithCat(point.Logging), lang.WithBackend(backend))
		require.Empty(t, errs)
		s := ret["s1.p"]
		require.NotNil(t, s)
		require.NotNil(t, s.VMProgram())
		// Legacy AST must NOT be parsed eagerly on BackendAuto/BackendVM.
		assert.Nil(t, s.proc.Load(), "backend=%v should not retain eager legacy AST", backend)

		// Normal execution runs on VM without materializing legacy AST.
		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": `{"a":{"b":"hello"}}`}, time.Now())
		require.NoError(t, s.Run(pt, nil, nil))
		v, _, err := pt.Get("out")
		require.NoError(t, err)
		assert.Equal(t, "hello", v)
		assert.Nil(t, s.proc.Load(), "VM execution must not materialize legacy AST")

		// Concurrent Engine() + Run() is race-free and materializes legacy AST lazily.
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				assert.NotNil(t, s.Engine())
				p := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": `{"a":{"b":"world"}}`}, time.Now())
				assert.NoError(t, s.Run(p, nil, nil))
			}()
		}
		wg.Wait()
		assert.NotNil(t, s.proc.Load())
	}

	// BackendShadowOracle must still eagerly parse both legacy AST and VM program.
	retShadow, errsShadow := NewScripts(scripts, lang.WithCat(point.Logging), lang.WithBackend(lang.BackendShadowOracle))
	require.Empty(t, errsShadow)
	assert.NotNil(t, retShadow["s1.p"].proc.Load())
	assert.NotNil(t, retShadow["s1.p"].VMProgram())
}

func TestVMSandboxOptionsSingleAndBatch(t *testing.T) {
	loopScript := map[string]string{
		"loop.p": `x = 0; for i = 0; i >= 0; i = i + 1 { x = x + 1 }`,
	}
	ret, errs := NewScripts(loopScript,
		lang.WithCat(point.Logging),
		lang.WithBackend(lang.BackendVM),
		lang.WithVMFuel(100),
	)
	require.Empty(t, errs)
	s := ret["loop.p"]
	require.NotNil(t, s)

	// Single-point Run must enforce WithVMFuel and halt deterministically.
	pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": "hi"}, time.Now())
	err := s.Run(pt, nil, nil)
	require.ErrorIs(t, err, vm.ErrFuelExhausted)

	// RunBatch must also enforce WithVMFuel when BatchEnv.Fuel is unset.
	rawPt := point.NewPoint("test", point.NewKVs(map[string]any{"message": "hi"}), point.WithTime(time.Now()))
	res := s.RunBatch([]*point.Point{rawPt}, nil, nil)
	assert.Equal(t, 1, res.Errors)

	// WithVMSandboxLimits enforces MaxStringBytes in single-point Run.
	strScript := map[string]string{
		"str.p": `s = "aaaaaaaaaa"; for i = 0; i < 10; i = i + 1 { s = s + s }`,
	}
	retStr, errsStr := NewScripts(strScript,
		lang.WithCat(point.Logging),
		lang.WithBackend(lang.BackendVM),
		lang.WithVMSandboxLimits(0, 128, 0),
	)
	require.Empty(t, errsStr)
	pt2 := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": "hi"}, time.Now())
	err2 := retStr["str.p"].Run(pt2, nil, nil)
	require.ErrorIs(t, err2, vm.ErrMemoryLimitExceeded)
}
