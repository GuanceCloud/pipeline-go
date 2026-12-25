// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package manager

import (
	"sync"
	"sync/atomic"
)

type leasedSnapshot struct {
	manager   *Manager
	gen       uint64
	refs      atomic.Int64 // starts at 1 (active pointer ownership)
	retireFn  func(*Manager)
	closeOnce sync.Once
}

func (ls *leasedSnapshot) retire() {
	ls.closeOnce.Do(func() {
		if ls.retireFn != nil {
			ls.retireFn(ls.manager)
		}
	})
}

// SnapshotLease pins a published Manager snapshot for the duration of a batch
// or request without holding any global mutex. Callers must call Release once.
type SnapshotLease struct {
	snap     *leasedSnapshot
	released atomic.Bool
}

// Manager returns the pinned immutable Manager for this lease.
func (l *SnapshotLease) Manager() *Manager {
	if l == nil || l.snap == nil {
		return nil
	}
	return l.snap.manager
}

// Generation returns the monotonically increasing publication generation.
func (l *SnapshotLease) Generation() uint64 {
	if l == nil || l.snap == nil {
		return 0
	}
	return l.snap.gen
}

// Release drops this batch's reference to the snapshot. If the snapshot has
// already been superseded and this was the last active lease, its retire hook
// runs exactly once.
func (l *SnapshotLease) Release() {
	if l == nil || l.snap == nil {
		return
	}
	if !l.released.CompareAndSwap(false, true) {
		return
	}
	if l.snap.refs.Add(-1) == 0 {
		l.snap.retire()
	}
}

// SnapshotManager publishes immutable *Manager snapshots atomically and
// coordinates lock-free batch leases with exact-once retirement of replaced
// snapshots once all in-flight leases finish.
type SnapshotManager struct {
	publishMu sync.Mutex
	current   atomic.Pointer[leasedSnapshot]
	genSeq    atomic.Uint64
}

// NewSnapshotManager creates an empty SnapshotManager.
func NewSnapshotManager() *SnapshotManager {
	return &SnapshotManager{}
}

// Publish atomically swaps in mgr as the active snapshot and returns its new
// generation number. The previously active snapshot (if any) has its ownership
// reference dropped and its retire hook called once all active leases release.
// Passing mgr == nil clears the active snapshot.
func (sm *SnapshotManager) Publish(mgr *Manager, onRetire func(*Manager)) uint64 {
	sm.publishMu.Lock()
	var next *leasedSnapshot
	var gen uint64
	if mgr != nil {
		gen = sm.genSeq.Add(1)
		next = &leasedSnapshot{
			manager:  mgr,
			gen:      gen,
			retireFn: onRetire,
		}
		next.refs.Store(1)
	}

	prev := sm.current.Swap(next)
	if prev != nil && mgr != nil && prev.manager == mgr {
		// Same Manager instance republished: do not invoke retirement on the
		// still-active instance when the superseded generation drains.
		prev.retireFn = nil
	}
	sm.publishMu.Unlock()

	if prev != nil {
		if prev.refs.Add(-1) == 0 {
			prev.retire()
		}
	}
	return gen
}

// Acquire returns a lock-free lease on the currently published Manager snapshot,
// or nil if no snapshot is published.
func (sm *SnapshotManager) Acquire() *SnapshotLease {
	for {
		snap := sm.current.Load()
		if snap == nil {
			return nil
		}
		for {
			cur := snap.refs.Load()
			if cur <= 0 {
				break // superseded and already drained; re-read current
			}
			if snap.refs.CompareAndSwap(cur, cur+1) {
				return &SnapshotLease{snap: snap}
			}
		}
	}
}

// Close clears the active snapshot and retires it once all active leases finish.
func (sm *SnapshotManager) Close() {
	sm.Publish(nil, nil)
}
