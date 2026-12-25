package ptwindow

import (
	"sync"

	"github.com/GuanceCloud/cliutils/pkg/hash"
)

const DefaultMaxWindowEntries = 10000

type WindowPool struct {
	sync.RWMutex
	pool       map[[3]uint64]*PtWindow
	deprecated bool
	maxEntries int
}

func (m *WindowPool) Register(before, after int, k, v []string) {
	key := [3]uint64{
		hash.Fnv1aHash(k),
		hash.Fnv1aHash(v),
		uint64(len(k)),
	}

	m.RLock()
	_, ok := m.pool[key]
	deprecated := m.deprecated
	m.RUnlock()
	if deprecated || ok {
		return
	}

	m.Lock()
	defer m.Unlock()

	if m.deprecated {
		return
	}
	if m.pool == nil {
		m.pool = make(map[[3]uint64]*PtWindow)
	}

	if _, ok := m.pool[key]; ok {
		return
	}

	limit := m.maxEntries
	if limit <= 0 {
		limit = DefaultMaxWindowEntries
	}
	if len(m.pool) >= limit {
		return
	}

	m.pool[key] = NewWindow(before, after)
}

func (m *WindowPool) Get(k, v []string) (*PtWindow, bool) {
	key := [3]uint64{
		hash.Fnv1aHash(k),
		hash.Fnv1aHash(v),
		uint64(len(k)),
	}

	m.RLock()
	defer m.RUnlock()

	if m.deprecated {
		return nil, false
	}
	w, ok := m.pool[key]
	return w, ok
}

func (m *WindowPool) Deprecated() {
	m.Lock()
	defer m.Unlock()

	m.deprecated = true
	for _, v := range m.pool {
		v.deprecated()
	}
	m.pool = nil
}

func NewManager() *WindowPool {
	return NewManagerWithMaxEntries(DefaultMaxWindowEntries)
}

func NewManagerWithMaxEntries(maxEntries int) *WindowPool {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxWindowEntries
	}
	return &WindowPool{
		pool:       make(map[[3]uint64]*PtWindow),
		maxEntries: maxEntries,
	}
}
