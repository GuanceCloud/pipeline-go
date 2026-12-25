package plcache

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestNewCache(t *testing.T) {
	_, err := NewCache(time.Second, 10)
	assert.Nil(t, err)
}

func TestCache_SetAndGet(t *testing.T) {
	cache, _ := NewCache(time.Second, 10)
	_ = cache.Set("key1", "value1", 10*time.Second)
	_ = cache.Set("key2", "value2", 10*time.Second)
	_ = cache.Set("key3", "value3", 10*time.Second)
	_ = cache.Set("key4", "value4", 10*time.Second)

	time.Sleep(2 * time.Second)

	v1, exists1, _ := cache.Get("key1")
	v2, exists2, _ := cache.Get("key2")
	v3, exists3, _ := cache.Get("key3")
	v4, exists4, _ := cache.Get("key4")

	t.Logf(v1.(string), v2.(string), v3.(string), v4.(string))
	assert.True(t, exists1 && exists2 && exists3 && exists4)
}

func TestCache_SetVisibleAfterReturn(t *testing.T) {
	cache, _ := NewCache(time.Second, 10)
	defer cache.Stop()

	err := cache.Set("key", "value", 10*time.Second)
	assert.Nil(t, err)

	got, exists, err := cache.Get("key")
	assert.Nil(t, err)
	assert.True(t, exists)
	assert.Equal(t, "value", got)
}

func TestCache_RemoveExpiredCache(t *testing.T) {
	cache, _ := NewCache(time.Second, 10)
	_ = cache.Set("key", "value", 5*time.Second)

	time.Sleep(2 * time.Second)
	_, exist1, _ := cache.Get("key")
	time.Sleep(10 * time.Second)
	_, exist2, _ := cache.Get("key")

	assert.True(t, exist1 == true && exist2 == false)
}

func TestCache_RemoveExpiredCacheMultipleItemsInSlot(t *testing.T) {
	cache, _ := NewCache(10*time.Millisecond, 2)
	defer cache.Stop()

	_ = cache.Set("key1", "value1", 10*time.Millisecond)
	_ = cache.Set("key2", "value2", 10*time.Millisecond)

	time.Sleep(30 * time.Millisecond)

	_, exist1, _ := cache.Get("key1")
	_, exist2, _ := cache.Get("key2")
	assert.False(t, exist1)
	assert.False(t, exist2)
}

func TestCache_RemoveExpiredCacheWithCircle(t *testing.T) {
	cache, _ := NewCache(10*time.Millisecond, 2)
	defer cache.Stop()

	_ = cache.Set("key", "value", 50*time.Millisecond)

	time.Sleep(30 * time.Millisecond)
	_, exist1, _ := cache.Get("key")
	time.Sleep(60 * time.Millisecond)
	_, exist2, _ := cache.Get("key")

	assert.True(t, exist1)
	assert.False(t, exist2)
}

func TestCache_SetSameKeyRefreshesExpiration(t *testing.T) {
	cache, _ := NewCache(10*time.Millisecond, 2)
	defer cache.Stop()

	_ = cache.Set("key", "old", 10*time.Millisecond)
	_ = cache.Set("key", "new", 80*time.Millisecond)

	time.Sleep(30 * time.Millisecond)
	got, exist1, _ := cache.Get("key")
	time.Sleep(80 * time.Millisecond)
	_, exist2, _ := cache.Get("key")

	assert.True(t, exist1)
	assert.Equal(t, "new", got)
	assert.False(t, exist2)
}

func TestCache_Stop(t *testing.T) {
	cache, _ := NewCache(time.Second, 10)
	cache.Stop()
	cache.Stop()

	err1 := cache.Set("key", "value", 10*time.Second)
	_, _, err2 := cache.Get("key")

	assert.NotNil(t, err1, "err1 is nil")
	assert.NotNil(t, err2, "err2 is nil")
}

func TestCache(t *testing.T) {
	cache, _ := NewCache(time.Second, 10)

	times := 10_0000

	var wg sync.WaitGroup
	fnSet := func() {
		for i := 0; i < times; i++ {
			_ = cache.Set("k", "v", time.Millisecond*10)
		}
		wg.Done()
	}

	fnGet := func() {
		for i := 0; i < times; i++ {
			_, _, _ = cache.Get("k1")
		}
		wg.Done()
	}

	for i := 0; i < 50; i++ {
		wg.Add(2)
		go fnSet()
		go fnGet()
	}
	wg.Wait()
	cache.Stop()
}

func TestCache_MaxEntriesBound(t *testing.T) {
	cache, err := NewCache(50*time.Millisecond, 10)
	assert.NoError(t, err)
	defer cache.Stop()

	cache.SetMaxEntries(50)
	for i := 0; i < 200; i++ {
		assert.NoError(t, cache.Set(fmt.Sprintf("k-%d", i), i, time.Minute))
	}
	assert.LessOrEqual(t, cache.Len(), 50)

	// Shrinking max entries evicts excess immediately.
	cache.SetMaxEntries(10)
	assert.LessOrEqual(t, cache.Len(), 10)
}

func TestCache_ConcurrentSetGetTickStopRace(t *testing.T) {
	cache, err := NewCache(2*time.Millisecond, 4)
	assert.NoError(t, err)
	cache.SetMaxEntries(100)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				k := fmt.Sprintf("k-%d-%d", id, i%150)
				_ = cache.Set(k, i, 5*time.Millisecond)
				_, _, _ = cache.Get(k)
			}
		}(g)
	}
	time.Sleep(15 * time.Millisecond)
	cache.Stop()
	wg.Wait()
}

func BenchmarkCacheSet(b *testing.B) {
	cache, err := NewCache(time.Second, 100)
	if err != nil {
		b.Fatal(err)
	}
	defer cache.Stop()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = cache.Set("bench-key", "bench-val", 10*time.Second)
	}
}
