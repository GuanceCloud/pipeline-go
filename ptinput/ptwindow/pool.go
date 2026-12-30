package ptwindow

import (
	"slices"
	"strings"
	"sync"
)

const DefaultMaxWindowEntries = 10000

// hashStringTuple computes an allocation-free length-delimited FNV-1a 64-bit
// hash so tuples like ["1", "23"] and ["12", "3"] never share a hash encoding.
func hashStringTuple(elems []string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for _, s := range elems {
		n := uint64(len(s))
		for shift := 0; shift < 64; shift += 8 {
			h ^= (n >> shift) & 0xff
			h *= prime64
		}
		for i := 0; i < len(s); i++ {
			h ^= uint64(s[i])
			h *= prime64
		}
		h ^= 0xff
		h *= prime64
	}
	return h
}

func cloneStrings(src []string) []string {
	if len(src) == 0 {
		return nil
	}
	dst := make([]string, len(src))
	for i, s := range src {
		dst[i] = strings.Clone(s)
	}
	return dst
}

type windowEntry struct {
	keys []string
	vals []string
	win  *PtWindow
}

type WindowPool struct {
	sync.RWMutex
	pool       map[[3]uint64][]*windowEntry
	entryCount int
	deprecated bool
	maxEntries int
}

func windowPoolKey(k, v []string) [3]uint64 {
	return [3]uint64{
		hashStringTuple(k),
		hashStringTuple(v),
		uint64(len(k)),
	}
}

func findWindowEntry(entries []*windowEntry, k, v []string) *PtWindow {
	for _, e := range entries {
		if slices.Equal(e.keys, k) && slices.Equal(e.vals, v) {
			return e.win
		}
	}
	return nil
}

func (m *WindowPool) Register(before, after int, k, v []string) {
	key := windowPoolKey(k, v)

	m.RLock()
	found := findWindowEntry(m.pool[key], k, v) != nil
	deprecated := m.deprecated
	m.RUnlock()
	if deprecated || found {
		return
	}

	m.Lock()
	defer m.Unlock()

	if m.deprecated {
		return
	}
	if m.pool == nil {
		m.pool = make(map[[3]uint64][]*windowEntry)
	}

	if findWindowEntry(m.pool[key], k, v) != nil {
		return
	}

	limit := m.maxEntries
	if limit <= 0 {
		limit = DefaultMaxWindowEntries
	}
	if m.entryCount >= limit {
		return
	}

	m.pool[key] = append(m.pool[key], &windowEntry{
		keys: cloneStrings(k),
		vals: cloneStrings(v),
		win:  NewWindow(before, after),
	})
	m.entryCount++
}

func (m *WindowPool) Get(k, v []string) (*PtWindow, bool) {
	key := windowPoolKey(k, v)

	m.RLock()
	defer m.RUnlock()

	if m.deprecated {
		return nil, false
	}
	w := findWindowEntry(m.pool[key], k, v)
	return w, w != nil
}

func (m *WindowPool) Deprecated() {
	m.Lock()
	defer m.Unlock()

	m.deprecated = true
	for _, entries := range m.pool {
		for _, e := range entries {
			e.win.deprecated()
		}
	}
	m.pool = nil
	m.entryCount = 0
}

func NewManager() *WindowPool {
	return NewManagerWithMaxEntries(DefaultMaxWindowEntries)
}

func NewManagerWithMaxEntries(maxEntries int) *WindowPool {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxWindowEntries
	}
	return &WindowPool{
		pool:       make(map[[3]uint64][]*windowEntry),
		maxEntries: maxEntries,
	}
}
