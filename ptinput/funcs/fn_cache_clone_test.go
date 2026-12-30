package funcs

import (
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/ptinput/plcache"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func stringInRange(s string, base uintptr, size uintptr) bool {
	if len(s) == 0 {
		return false
	}
	p := uintptr(unsafe.Pointer(unsafe.StringData(s)))
	return p >= base && p < base+size
}

func TestCacheSetDetachesStringsFromParentBuffer(t *testing.T) {
	bigBuf := strings.Repeat("A", 32<<10) + "KEY_1234" + "VAL_5678" + strings.Repeat("B", 32<<10)
	base := uintptr(unsafe.Pointer(unsafe.StringData(bigBuf)))
	size := uintptr(len(bigBuf))

	cache, err := plcache.NewCache(time.Second, 100)
	require.NoError(t, err)
	defer cache.Stop()

	runner, err := NewTestingRunner(`
k = slice_string(message, 32768, 32776)
v = slice_string(message, 32776, 32784)
cache_set(k, v, 60)
cache_set("m", {k: [v]}, 60)
`)
	require.NoError(t, err)

	pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": bigBuf}, time.Now())
	pt.SetCache(cache)
	if errR := runScript(runner, pt); errR != nil {
		t.Fatal(errR)
	}

	rawStr, ok, err := cache.Get("KEY_1234")
	require.NoError(t, err)
	require.True(t, ok)
	cvStr, ok := rawStr.(cachedValue)
	require.True(t, ok)
	assert.Equal(t, "VAL_5678", cvStr.val)
	assert.False(t, stringInRange(cvStr.val.(string), base, size), "cached string value must not retain parent buffer")

	rawMap, ok, err := cache.Get("m")
	require.NoError(t, err)
	require.True(t, ok)
	cvMap, ok := rawMap.(cachedValue)
	require.True(t, ok)
	m := cvMap.val.(map[string]any)
	for mk, mv := range m {
		assert.False(t, stringInRange(mk, base, size), "cached map key must not retain parent buffer")
		list := mv.([]any)
		assert.False(t, stringInRange(list[0].(string), base, size), "cached list string element must not retain parent buffer")
	}
}
