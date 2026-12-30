package ptwindow

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWindowPoolNoTupleCollision(t *testing.T) {
	pool := NewManager()
	defer pool.Deprecated()

	pool.Register(2, 2, []string{"a", "b"}, []string{"1", "23"})
	pool.Register(2, 2, []string{"a", "b"}, []string{"12", "3"})

	w1, ok1 := pool.Get([]string{"a", "b"}, []string{"1", "23"})
	w2, ok2 := pool.Get([]string{"a", "b"}, []string{"12", "3"})
	require.True(t, ok1)
	require.True(t, ok2)
	assert.NotSame(t, w1, w2, "distinct tag value tuples must not collide into the same window")

	// Also verify key tuple boundaries: ["a", "bc"] vs ["ab", "c"].
	pool.Register(2, 2, []string{"a", "bc"}, []string{"x", "y"})
	pool.Register(2, 2, []string{"ab", "c"}, []string{"x", "y"})
	wk1, okk1 := pool.Get([]string{"a", "bc"}, []string{"x", "y"})
	wk2, okk2 := pool.Get([]string{"ab", "c"}, []string{"x", "y"})
	require.True(t, okk1)
	require.True(t, okk2)
	assert.NotSame(t, wk1, wk2, "distinct tag key tuples must not collide into the same window")
}

func TestWindowMoveWithHitAtomicNoSteal(t *testing.T) {
	w := NewWindow(3, 1)

	// Buffer two prior dropped points.
	assert.Empty(t, w.MoveWithHit(makeTestPt("b1"), false))
	assert.Empty(t, w.MoveWithHit(makeTestPt("b2"), false))

	// A concurrent non-hitting MoveWithHit(nil, false) before this point's
	// MoveWithHit(trigger, true) cannot steal the hit budget (after=1) because
	// the hit flag is applied atomically under w.Lock() with Move.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.Empty(t, w.MoveWithHit(nil, false))
	}()
	wg.Wait()

	got := w.MoveWithHit(makeTestPt("trigger"), true)
	require.Len(t, got, 3)
	assert.Equal(t, []any{"b1", "b2", "trigger"}, []any{
		got[0].Get("message"),
		got[1].Get("message"),
		got[2].Get("message"),
	})
}
