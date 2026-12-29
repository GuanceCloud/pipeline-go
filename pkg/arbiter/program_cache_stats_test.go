package arbiter

import (
	"testing"

	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	sc "github.com/GuanceCloud/pipeline-go/pkg/arbiter/script"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProgramCacheStats(t *testing.T) {
	var nilCache *ProgramCache
	assert.Equal(t, ProgramCacheStats{}, nilCache.Stats())

	cache := NewProgramCache(2)
	s0 := cache.Stats()
	assert.Equal(t, 2, s0.Capacity)
	assert.Equal(t, 0, s0.Len)

	_, err := cache.getOrCompile("a.p", `x = 1`, funcs.Funcs, sc.Options{})
	require.NoError(t, err)
	_, err = cache.getOrCompile("a.p", `x = 1`, funcs.Funcs, sc.Options{})
	require.NoError(t, err)

	_, err = cache.getOrCompile("b.p", `x = 2`, funcs.Funcs, sc.Options{})
	require.NoError(t, err)
	_, err = cache.getOrCompile("c.p", `x = 3`, funcs.Funcs, sc.Options{})
	require.NoError(t, err)

	_, err = cache.getOrCompile("bad.p", `if (`, funcs.Funcs, sc.Options{})
	require.Error(t, err)

	st := cache.Stats()
	assert.Equal(t, 2, st.Capacity)
	assert.Equal(t, 2, st.Len)
	assert.Equal(t, uint64(1), st.Hits)
	assert.Equal(t, uint64(4), st.Misses)
	assert.Equal(t, uint64(1), st.Evictions)
	assert.Equal(t, uint64(1), st.CompileErrors)
	assert.Equal(t, 0, st.Inflight)
}
