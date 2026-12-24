// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package manager

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/constants"
	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/lang/platypus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnapshotManagerLockFreeLeasesAndExactOnceRetire(t *testing.T) {
	sm := NewSnapshotManager()
	require.Nil(t, sm.Acquire())

	var retireCount atomic.Int64
	const generations = 30

	// Hold an early lease pinned across multiple publishes to verify retirement
	// waits until the last in-flight batch releases.
	m0, err := NewCompiledSnapshot(NewManagerCfg(nil, nil), nil)
	require.NoError(t, err)
	var gen0Retired atomic.Bool
	sm.Publish(m0, func(m *Manager) {
		gen0Retired.Store(true)
		retireCount.Add(1)
	})
	pinned := sm.Acquire()
	require.NotNil(t, pinned)
	require.Equal(t, uint64(1), pinned.Generation())

	var wg sync.WaitGroup
	// 16 concurrent readers continuously acquiring/releasing leases and querying scripts.
	stopReaders := make(chan struct{})
	for r := 0; r < 16; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					lease := sm.Acquire()
					if lease != nil {
						_, _ = lease.Manager().QueryScript(point.Logging, "app.p")
						lease.Release()
						lease.Release() // idempotent release check
					}
				}
			}
		}()
	}

	// Publish 30 new snapshots concurrently with readers.
	for g := 1; g <= generations; g++ {
		src := fmt.Sprintf(`add_key(gen, %d)`, g)
		scripts, errs := platypus.NewScripts(
			map[string]string{"app.p": src},
			lang.WithNS(constants.NSDefault),
			lang.WithCat(point.Logging),
		)
		require.Empty(t, errs)
		sc := scripts["app.p"]
		snap, err := NewCompiledSnapshot(NewManagerCfg(nil, nil), []*platypus.PlScript{sc})
		require.NoError(t, err)
		sm.Publish(snap, func(m *Manager) {
			sc.Cleanup()
			retireCount.Add(1)
		})
	}

	// Gen 0 MUST NOT be retired while pinned lease is still held!
	assert.False(t, gen0Retired.Load())
	close(stopReaders)
	wg.Wait()
	assert.False(t, gen0Retired.Load())
	pinned.Release()
	assert.True(t, gen0Retired.Load())

	// Closing the SnapshotManager retires the final active generation too.
	sm.Close()
	assert.Equal(t, int64(generations+1), retireCount.Load())
}

func BenchmarkScriptStoreIndexGetParallel(b *testing.B) {
	m := NewManager(NewManagerCfg(nil, nil))
	scripts := map[string]string{}
	keys := make([]string, 64)
	for i := 0; i < 64; i++ {
		k := fmt.Sprintf("svc_%d.p", i)
		keys[i] = k
		scripts[k] = `add_key(ok, true)`
	}
	m.LoadScriptWithCat(point.Logging, constants.NSDefault, scripts, nil)
	store, _ := m.whichStore(point.Logging)

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			_, _ = store.IndexGet(keys[i&63])
			i++
		}
	})
}

func BenchmarkSnapshotAcquireQueryParallel(b *testing.B) {
	scripts, errs := platypus.NewScripts(
		map[string]string{"nginx.p": `add_key(ok, true)`},
		lang.WithNS(constants.NSDefault),
		lang.WithCat(point.Logging),
	)
	if len(errs) > 0 {
		b.Fatal(errs)
	}
	sc := scripts["nginx.p"]
	defer sc.Cleanup()

	snap, err := NewCompiledSnapshot(NewManagerCfg(nil, nil), []*platypus.PlScript{sc})
	if err != nil {
		b.Fatal(err)
	}
	sm := NewSnapshotManager()
	sm.Publish(snap, nil)
	defer sm.Close()

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			lease := sm.Acquire()
			// Simulate amortizing 1 lease over a batch of 64 points.
			mgr := lease.Manager()
			for j := 0; j < 64; j++ {
				_, _ = mgr.QueryScript(point.Logging, "nginx.p")
			}
			lease.Release()
		}
	})
}
