package platypus

import (
	"runtime"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLazyCacheSkipsIdleGoroutines(t *testing.T) {
	runtime.GC()
	before := runtime.NumGoroutine()

	scriptsMap := map[string]string{}
	for i := 0; i < 40; i++ {
		scriptsMap["nocache_"+string(rune('a'+i%26))+string(rune('0'+i/26))+".p"] = `add_key(ok, true)`
	}

	scripts, errs := NewScripts(scriptsMap, lang.WithCat(point.Logging), lang.WithCache())
	require.Empty(t, errs)
	require.Len(t, scripts, 40)

	for _, sc := range scripts {
		assert.Nil(t, sc.opt.Cache, "script without cache_get/cache_set must not allocate idle plcache")
		sc.Cleanup()
	}

	after := runtime.NumGoroutine()
	// Previously 40 scripts spawned 40 permanent goroutines + 40 1s tickers.
	assert.Less(t, after-before, 10, "non-cache scripts should not spawn per-script cache goroutines")
}

func TestLazyCacheInitializesForDirectAndTransitiveUse(t *testing.T) {
	scripts, errs := NewScripts(map[string]string{
		"direct.p": `cache_set("k1", "v1", 10); v = cache_get("k1"); add_key(res, v)`,
		"child.p":  `cache_set("k2", "v2", 10); add_key(child_res, cache_get("k2"))`,
		"parent.p": `use("child.p")`,
		"plain.p":  `add_key(ok, 1)`,
	}, lang.WithCat(point.Logging), lang.WithCache())
	require.Empty(t, errs)
	for _, sc := range scripts {
		defer sc.Cleanup()
	}

	assert.NotNil(t, scripts["direct.p"].opt.Cache)
	assert.NotNil(t, scripts["child.p"].opt.Cache)
	assert.NotNil(t, scripts["parent.p"].opt.Cache)
	assert.Nil(t, scripts["plain.p"].opt.Cache)

	// Verify direct cache_set/cache_get works end-to-end.
	pt1 := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": "hi"}, time.Now())
	require.NoError(t, scripts["direct.p"].Run(pt1, nil, nil))
	v, _, err := pt1.Get("res")
	require.NoError(t, err)
	assert.Equal(t, "v1", v)

	// Verify transitive use("child.p") cache_set/cache_get works end-to-end.
	pt2 := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": "hi"}, time.Now())
	require.NoError(t, scripts["parent.p"].Run(pt2, nil, nil))
	v2, _, err := pt2.Get("child_res")
	require.NoError(t, err)
	assert.Equal(t, "v2", v2)
}
