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
