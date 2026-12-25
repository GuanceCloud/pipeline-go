package request

import (
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTTLCacheConcurrentNoRace(t *testing.T) {
	cache := NewTTLCache(32, 200*time.Millisecond)
	ip := []net.IP{net.ParseIP("127.0.0.1")}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				key := fmt.Sprintf("host-%d", (id*7+i)%48)
				cache.Set(key, ip)
				_, _ = cache.Get(key)
			}
		}(g)
	}
	wg.Wait()

	cache.mu.Lock()
	assert.LessOrEqual(t, len(cache.cache), 32)
	assert.Equal(t, len(cache.cache), cache.lruList.Len())
	cache.mu.Unlock()

	// Verify in-place update does not grow list and expiry evicts cleanly.
	short := NewTTLCache(4, 15*time.Millisecond)
	short.Set("a", ip)
	short.Set("a", []net.IP{net.ParseIP("10.0.0.1")})
	require.Equal(t, 1, short.lruList.Len())
	v, ok := short.Get("a")
	require.True(t, ok)
	assert.Equal(t, "10.0.0.1", v.([]net.IP)[0].String())

	time.Sleep(25 * time.Millisecond)
	_, ok = short.Get("a")
	assert.False(t, ok)
	assert.Equal(t, 0, short.lruList.Len())
}
