package funcs

import (
	"fmt"
	"sync"
	"testing"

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
