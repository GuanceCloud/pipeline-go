package funcs

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShardedLRUConcurrentBounded(t *testing.T) {
	c := newShardedLRU[int](64)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				k := fmt.Sprintf("pat-%d-%d", id, i%80)
				c.Set(k, i)
				_, _ = c.Get(k)
			}
		}(g)
	}
	wg.Wait()

	total := 0
	for i := range c.shards {
		c.shards[i].mu.Lock()
		assert.LessOrEqual(t, len(c.shards[i].items), c.shards[i].cap)
		if c.shards[i].order != nil {
			assert.Equal(t, len(c.shards[i].items), c.shards[i].order.Len())
		}
		total += len(c.shards[i].items)
		c.shards[i].mu.Unlock()
	}
	require.LessOrEqual(t, total, 64)
}

func TestShardedLRUSingleflightAndOversizedBypass(t *testing.T) {
	c := newShardedLRU[string](64)

	// 1. Thundering herd on a cold key coalesces to a single load.
	var loads atomic.Int64
	gate := make(chan struct{})
	const workers = 32
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			v, err := c.GetOrLoad("cold-shared-key", func() (string, error) {
				loads.Add(1)
				time.Sleep(15 * time.Millisecond)
				return "compiled-ok", nil
			})
			if err != nil {
				errs <- err
				return
			}
			if v != "compiled-ok" {
				errs <- fmt.Errorf("unexpected value %q", v)
			}
		}()
	}
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, int64(1), loads.Load(), "cold concurrent misses must coalesce via singleflight")

	// 2. Failed load must not poison cache; subsequent call retries cleanly.
	sentinel := errors.New("compile failed")
	_, err := c.GetOrLoad("transient-err-key", func() (string, error) {
		return "", sentinel
	})
	require.ErrorIs(t, err, sentinel)
	v, err := c.GetOrLoad("transient-err-key", func() (string, error) {
		return "recovered", nil
	})
	require.NoError(t, err)
	require.Equal(t, "recovered", v)

	// 3. Panic in loader cleans up inflight entry and unblocks waiters.
	panicStarted := make(chan struct{})
	releasePanic := make(chan struct{})
	var waiterErr error
	var panicWg sync.WaitGroup
	panicWg.Add(2)
	go func() {
		defer panicWg.Done()
		defer func() { _ = recover() }()
		_, _ = c.GetOrLoad("panic-key", func() (string, error) {
			close(panicStarted)
			<-releasePanic
			panic("loader boom")
		})
	}()
	<-panicStarted
	go func() {
		defer panicWg.Done()
		_, waiterErr = c.GetOrLoad("panic-key", func() (string, error) {
			return "should-not-run", nil
		})
	}()
	time.Sleep(10 * time.Millisecond)
	close(releasePanic)
	panicWg.Wait()
	require.Error(t, waiterErr)
	assert.Contains(t, waiterErr.Error(), "panic")

	// Subsequent load on panic-key succeeds cleanly.
	v, err = c.GetOrLoad("panic-key", func() (string, error) { return "after-panic", nil })
	require.NoError(t, err)
	assert.Equal(t, "after-panic", v)

	// 4. Keys exceeding maxCachedPatternKeyBytes bypass cache without retaining memory.
	bigKey := strings.Repeat("p", maxCachedPatternKeyBytes+1)
	var bigLoads atomic.Int64
	for range 3 {
		v, err := c.GetOrLoad(bigKey, func() (string, error) {
			bigLoads.Add(1)
			return "ephemeral", nil
		})
		require.NoError(t, err)
		assert.Equal(t, "ephemeral", v)
	}
	assert.Equal(t, int64(3), bigLoads.Load(), "oversized key must bypass LRU cache")
	_, ok := c.Get(bigKey)
	assert.False(t, ok)
}
