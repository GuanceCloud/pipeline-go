// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package platypus_test

import (
	"sync"
	"testing"

	"github.com/GuanceCloud/cliutils/point"
	plruntime "github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/lang/platypus"
)

func TestLazyEngineResolvesTransitiveCallRefClosure(t *testing.T) {
	t.Run("use_chain_pointer_identity_and_concurrency", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{
				"main.p":  `use("mid.p")`,
				"mid.p":   `use("leaf.p")`,
				"leaf.p":  `add_key(ok, true)`,
				"alone.p": `add_key(x, 1)`,
			},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendAuto),
		)
		require.Empty(t, errs)
		for _, sc := range scripts {
			defer sc.Cleanup()
		}

		// Exercise concurrent Engine() calls across callers and leaves under -race.
		var wg sync.WaitGroup
		for _, name := range []string{"main.p", "mid.p", "leaf.p", "alone.p", "main.p", "mid.p"} {
			sc := scripts[name]
			wg.Add(1)
			go func() {
				defer wg.Done()
				require.NotNil(t, sc.Engine())
			}()
		}
		wg.Wait()

		mainEng := scripts["main.p"].Engine()
		midEng := scripts["mid.p"].Engine()
		leafEng := scripts["leaf.p"].Engine()
		require.NotNil(t, mainEng)
		require.NotNil(t, midEng)
		require.NotNil(t, leafEng)

		require.Len(t, mainEng.CallRef, 1)
		assert.Same(t, midEng, mainEng.CallRef[0].PrivateData.(*plruntime.Script),
			"main.p CallRef must share canonical *runtime.Script pointer with mid.p.Engine()")

		require.Len(t, midEng.CallRef, 1)
		assert.Same(t, leafEng, midEng.CallRef[0].PrivateData.(*plruntime.Script),
			"mid.p CallRef must share canonical *runtime.Script pointer with leaf.p.Engine()")
	})

	t.Run("create_point_after_use_closure", func(t *testing.T) {
		scripts, errs := platypus.NewScripts(
			map[string]string{
				"main.p":  `create_point("sub", {}, {"k": "v"}, after_use="child.p")`,
				"child.p": `add_key(from_child, true)`,
			},
			lang.WithCat(point.Logging),
			lang.WithBackend(lang.BackendAuto),
		)
		require.Empty(t, errs)
		for _, sc := range scripts {
			defer sc.Cleanup()
		}

		mainEng := scripts["main.p"].Engine()
		childEng := scripts["child.p"].Engine()
		require.NotNil(t, mainEng)
		require.NotNil(t, childEng)
		require.Len(t, mainEng.CallRef, 1)
		assert.Same(t, childEng, mainEng.CallRef[0].PrivateData.(*plruntime.Script))
	})
}
