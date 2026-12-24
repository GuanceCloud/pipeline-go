// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package ptwindow

import (
	"fmt"
	"sync"
	"testing"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeTestPt(msg string) *point.Point {
	return point.NewPoint("test", point.NewKVs(map[string]any{"message": msg}), point.DefaultLoggingOptions()...)
}

func TestPtRingCleanWrapOrdering(t *testing.T) {
	ring, err := NewRing(3)
	require.NoError(t, err)

	// Partial fill (no wrap)
	ring.put(makeTestPt("a"))
	ring.put(makeTestPt("b"))
	pts := ring.clean()
	require.Len(t, pts, 2)
	assert.Equal(t, "a", pts[0].Get("message"))
	assert.Equal(t, "b", pts[1].Get("message"))
	assert.Equal(t, 0, ring.pos)

	// Exact fill then wrap once
	for _, s := range []string{"0", "1", "2", "3"} {
		ring.put(makeTestPt(s))
	}
	pts = ring.clean()
	require.Len(t, pts, 3)
	assert.Equal(t, []any{"1", "2", "3"}, []any{pts[0].Get("message"), pts[1].Get("message"), pts[2].Get("message")})
	assert.Equal(t, 0, ring.pos)

	// Wrap multiple times after reset
	for _, s := range []string{"10", "11", "12", "13", "14"} {
		ring.put(makeTestPt(s))
	}
	pts = ring.clean()
	require.Len(t, pts, 3)
	assert.Equal(t, []any{"12", "13", "14"}, []any{pts[0].Get("message"), pts[1].Get("message"), pts[2].Get("message")})
	assert.Equal(t, 0, ring.pos)

	// Clean again yields empty
	assert.Empty(t, ring.clean())
}

func TestPtWindowDeprecatedNilRingDoesNotPanic(t *testing.T) {
	w := NewWindow(0, 3)
	assert.Nil(t, w.ringBefore)
	assert.NotPanics(t, func() {
		w.deprecated()
	})

	wNeg := NewWindow(-5, -2)
	assert.Nil(t, wNeg.ringBefore)
	assert.NotPanics(t, func() {
		wNeg.deprecated()
	})
}

func TestWindowPoolDeprecatedPreventsPostRegister(t *testing.T) {
	pool := NewManager()
	pool.Register(2, 2, []string{"host"}, []string{"h1"})

	w, ok := pool.Get([]string{"host"}, []string{"h1"})
	require.True(t, ok)
	require.NotNil(t, w)
	w.Move(makeTestPt("before-deprecate"))

	pool.Deprecated()

	_, ok = pool.Get([]string{"host"}, []string{"h1"})
	assert.False(t, ok)

	// Registering after Deprecated must be a no-op so points cannot leak.
	pool.Register(2, 2, []string{"host"}, []string{"h2"})
	_, ok = pool.Get([]string{"host"}, []string{"h2"})
	assert.False(t, ok)
}

func TestWindowPoolMaxEntriesCap(t *testing.T) {
	pool := NewManagerWithMaxEntries(3)
	defer pool.Deprecated()

	for i := 0; i < 10; i++ {
		pool.Register(2, 2, []string{"host"}, []string{fmt.Sprintf("h-%d", i)})
	}

	assert.Equal(t, 3, len(pool.pool))
	for i := 0; i < 3; i++ {
		_, ok := pool.Get([]string{"host"}, []string{fmt.Sprintf("h-%d", i)})
		assert.True(t, ok)
	}
	_, ok := pool.Get([]string{"host"}, []string{"h-9"})
	assert.False(t, ok)
}

func TestWindowPoolConcurrentRace(t *testing.T) {
	pool := NewManagerWithMaxEntries(32)
	var wg sync.WaitGroup

	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			k := []string{"host"}
			v := []string{fmt.Sprintf("h-%d", id%16)}
			for i := 0; i < 200; i++ {
				pool.Register(3, 2, k, v)
				if w, ok := pool.Get(k, v); ok {
					if i%10 == 0 {
						w.Hit()
					}
					_ = w.Move(makeTestPt("msg"))
				}
			}
		}(g)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		pool.Deprecated()
	}()

	wg.Wait()
}
