package ptwindow

import (
	"sync"
	"testing"
)

func TestWindowPoolRegisterConcurrent(t *testing.T) {
	pool := NewManager()
	keys := []string{"service", "env"}
	vals := []string{"api", "prod"}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				pool.Register(5, 5, keys, vals)
				if w, ok := pool.Get(keys, vals); !ok || w == nil {
					t.Errorf("expected registered window")
					return
				}
			}
		}()
	}
	wg.Wait()
	pool.Deprecated()
}
