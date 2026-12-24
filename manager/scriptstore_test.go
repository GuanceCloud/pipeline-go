// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package manager

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/constants"
	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/lang/platypus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func whichStore(c *Manager, cat point.Category) *ScriptStore {
	v, _ := c.whichStore(cat)
	return v
}

func TestScriptLoadFunc(t *testing.T) {
	m := NewManager(ManagerCfg{})
	case1 := map[point.Category]map[string]string{
		point.Logging: {
			"abcd": "if true {}",
		},
		point.Metric: {
			"abc": "if true {}",
			"def": "if true {}",
		},
	}

	m.LoadScripts(constants.NSDefault, nil, nil)
	m.LoadScripts(constants.NSGitRepo, nil, nil)
	m.LoadScripts(constants.NSRemote, nil, nil)

	m.LoadScripts(constants.NSDefault, case1, nil)
	for category, v := range case1 {
		for name := range v {
			if y, ok := m.QueryScript(category, name); !ok {
				t.Error(category, " ", name, y)
				if y, ok := m.QueryScript(category, name); !ok {
					t.Error(y)
				}
			}
		}
	}

	m.LoadScripts(constants.NSDefault, nil, nil)
	m.LoadScripts(constants.NSGitRepo, nil, nil)
	m.LoadScripts(constants.NSRemote, nil, nil)
	for k, v := range case1 {
		m.LoadScriptWithCat(k, constants.NSDefault, v, nil)
	}
	for category, v := range case1 {
		for name := range v {
			if _, ok := m.QueryScript(category, name); !ok {
				t.Error(category, " ", name)
			}
		}
	}

	m.LoadScripts(constants.NSDefault, nil, nil)
	m.LoadScripts(constants.NSGitRepo, nil, nil)
	m.LoadScripts(constants.NSRemote, nil, nil)
	for category, v := range case1 {
		for name := range v {
			if _, ok := m.QueryScript(category, name); ok {
				t.Error(category, " ", name)
			}
		}
	}

	m.LoadScripts(constants.NSDefault, nil, nil)
	m.LoadScripts(constants.NSGitRepo, nil, nil)
	m.LoadScripts(constants.NSRemote, nil, nil)

	for k, v := range case1 {
		m.LoadScriptWithCat(k, "DefaultScriptNS", v, nil)
		whichStore(m, k).UpdateScriptsWithNS(constants.NSRemote, v, nil)
	}
	for category, v := range case1 {
		for name := range v {
			if s, ok := m.QueryScript(category, name); !ok || s.NS() != constants.NSRemote {
				t.Error(category, " ", name)
			}
		}
	}

	m.LoadScripts(constants.NSDefault, nil, nil)
	m.LoadScripts(constants.NSGitRepo, nil, nil)
	m.LoadScripts(constants.NSRemote, nil, nil)

	_ = os.WriteFile("/tmp/nginx-time123.p", []byte(`
		json(_, time)
		set_tag(bb, "aa0")
		default_time(time)
		`), os.FileMode(0o755))
	ss, _ := ReadScripts("/tmp")
	whichStore(m, point.Logging).UpdateScriptsWithNS(
		constants.NSDefault, ss, nil)
	_ = os.Remove("/tmp/nginx-time123.p")
}

func TestCmpCategory(t *testing.T) {
	cats := map[point.Category]struct{}{}
	for _, k := range point.AllCategories() {
		if k == point.DynamicDWCategory {
			continue
		}
		cats[k] = struct{}{}
	}

	assert.Equal(t, cats, func() map[point.Category]struct{} {
		ret := map[point.Category]struct{}{}
		for k := range CategoryDirName() {
			ret[k] = struct{}{}
		}
		return ret
	}())
}

func BenchmarkIndexMap(b *testing.B) {
	b.Run("sync.Map", func(b *testing.B) {
		type cachemap struct {
			m sync.Map
		}

		m := cachemap{}
		m.m.Store("abc.p", &platypus.PlScript{})
		m.m.Store("def.p", &platypus.PlScript{})

		var x1, x2, x3 *platypus.PlScript
		for i := 0; i < b.N; i++ {
			if v, ok := m.m.Load("abc.p"); ok {
				x1 = v.(*platypus.PlScript)
			}
			if v, ok := m.m.Load("def.p"); ok {
				x2 = v.(*platypus.PlScript)
			}
			if v, ok := m.m.Load("ddd"); ok {
				x3 = v.(*platypus.PlScript)
			}
		}
		b.Log(x1, x2, x3, false)
	})

	b.Run("map", func(b *testing.B) {
		type cachemap struct {
			m     map[string]*platypus.PlScript
			mlock sync.RWMutex
		}

		m := cachemap{
			m: map[string]*platypus.PlScript{
				"abc.p": {},
				"def.p": {},
			},
		}

		var x1, x2, x3 *platypus.PlScript
		var ok bool
		for i := 0; i < b.N; i++ {
			m.mlock.RLock()
			x1, ok = m.m["abc.p"]
			if !ok {
				b.Log()
			}
			m.mlock.RUnlock()

			m.mlock.RLock()
			x2, ok = m.m["def.p"]
			if !ok {
				b.Log()
			}
			m.mlock.RUnlock()

			m.mlock.RLock()
			x3, ok = m.m["ddd"]
			if ok {
				b.Log()
			}
			m.mlock.RUnlock()
		}
		b.Log(x1, x2, x3, ok)
	})
}

func TestPlScriptStore(t *testing.T) {
	store := NewScriptStore(point.Logging, ManagerCfg{})

	store.indexUpdate(nil)

	err := store.UpdateScriptsWithNS(constants.NSDefault, map[string]string{
		"abc.p": "default_time(time) ;set_tag(a, \"1\")",
	}, nil)
	if err != nil {
		t.Error(err)
	}

	err = store.UpdateScriptsWithNS(constants.NSDefault, map[string]string{
		"abc.p": "default_time(time)",
	}, nil)
	if err != nil {
		t.Error(err)
	}

	err = store.UpdateScriptsWithNS(constants.NSDefault, map[string]string{
		"abc.p": "default_time(time); set_tag(a, 1)",
	}, nil)
	if err == nil {
		t.Error("should not be nil")
	}

	err = store.UpdateScriptsWithNS(constants.NSDefault, map[string]string{
		"abc.p": "default_time(time)",
	}, nil)
	if err != nil {
		t.Error(err)
	}

	err = store.UpdateScriptsWithNS(constants.NSGitRepo, map[string]string{
		"abc.p": "default_time(time)",
	}, nil)
	if err != nil {
		t.Error(err)
	}

	assert.Equal(t, store.Count(), 2)

	err = store.UpdateScriptsWithNS(constants.NSConfd, map[string]string{
		"abc.p": "default_time(time)",
	}, nil)
	if err != nil {
		t.Error(err)
	}

	err = store.UpdateScriptsWithNS(constants.NSRemote, map[string]string{
		"abc.p": "default_time(time)",
	}, nil)
	if err != nil {
		t.Error(err)
	}

	for i, ns := range nsSearchOrder {
		store.UpdateScriptsWithNS(ns, nil, nil)
		if i < len(nsSearchOrder)-1 {
			sInfo, ok := store.IndexGet("abc.p")
			if !ok {
				t.Error(fmt.Errorf("!ok"))
				return
			}
			if sInfo.NS() != nsSearchOrder[i+1] {
				t.Error(sInfo.NS(), nsSearchOrder[i+1])
			}
		} else {
			_, ok := store.IndexGet("abc.p")
			if ok {
				t.Error(fmt.Errorf("shoud not be ok"))
				return
			}
		}
	}
}

func TestPlDirStruct(t *testing.T) {
	bPath := fmt.Sprintf("/tmp/%d/pipeline/", time.Now().UnixNano())
	_ = os.MkdirAll(bPath, os.FileMode(0o755))

	expt := map[point.Category]map[string]string{}
	for category, dirName := range CategoryDirName() {
		if _, ok := expt[category]; !ok {
			expt[category] = map[string]string{}
		}
		expt[category][dirName+"-xx.p"] = filepath.Join(bPath, dirName, dirName+"-xx.p")
	}

	_ = os.WriteFile(filepath.Join(bPath, "nginx-xx.p"), []byte(`
	json(_, time)
	set_tag(bb, "aa0")
	default_time(time)
	`), os.FileMode(0o755))

	expt[point.Logging]["nginx-xx.p"] = filepath.Join(bPath, "nginx-xx.p")

	for _, dirName := range CategoryDirName() {
		_ = os.MkdirAll(filepath.Join(bPath, dirName), os.FileMode(0o755))
		_ = os.WriteFile(filepath.Join(bPath, dirName, dirName+"-xx.p"), []byte(`
		json(_, time)
		set_tag(bb, "aa0")
		default_time(time)
		`), os.FileMode(0o755))
	}
	act := SearchWorkspaceScripts(bPath)

	assert.Equal(t, expt, act)
}

func TestScriptStoreUpdateScriptsAtomicSnapshot(t *testing.T) {
	const batchSize = 40

	setA := make(map[string]string, batchSize)
	setB := make(map[string]string, batchSize)
	for i := 0; i < batchSize; i++ {
		setA[fmt.Sprintf("a_%02d.p", i)] = `set_tag(batch, "A")`
		setB[fmt.Sprintf("b_%02d.p", i)] = `set_tag(batch, "B")`
	}

	store := NewScriptStore(point.Logging, ManagerCfg{})
	require.Nil(t, store.UpdateScriptsWithNS(constants.NSDefault, setA, nil))

	snapA := store.indexSnap.Load()
	require.NotNil(t, snapA)
	require.Len(t, snapA.scripts, batchSize)

	// No-op update on an unrelated empty namespace must not republish snapshot.
	require.Nil(t, store.UpdateScriptsWithNS(constants.NSGitRepo, nil, nil))
	assert.Same(t, snapA, store.indexSnap.Load())

	// Phase 1: flip disjoint script sets A <-> B while concurrent lock-free readers
	// inspect store.indexSnap. Every observed snapshot must be strictly all-A or all-B,
	// never a partial or mixed intermediate state.
	var stop atomic.Bool
	var partialReads atomic.Int64
	var totalReads atomic.Int64
	var wg sync.WaitGroup

	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				snap := store.indexSnap.Load()
				if snap == nil {
					partialReads.Add(1)
					continue
				}
				totalReads.Add(1)
				aCount, bCount := 0, 0
				for name := range snap.scripts {
					if strings.HasPrefix(name, "a_") {
						aCount++
					} else if strings.HasPrefix(name, "b_") {
						bCount++
					}
				}
				if !((aCount == batchSize && bCount == 0) || (bCount == batchSize && aCount == 0)) {
					partialReads.Add(1)
				}
				// Also exercise public lock-free IndexGet concurrently under -race.
				_, _ = store.IndexGet("a_00.p")
				_, _ = store.IndexGet("b_00.p")
			}
		}()
	}

	for iter := 0; iter < 30; iter++ {
		if iter%2 == 0 {
			require.Nil(t, store.UpdateScriptsWithNS(constants.NSDefault, setB, nil))
		} else {
			require.Nil(t, store.UpdateScriptsWithNS(constants.NSDefault, setA, nil))
		}
	}
	stop.Store(true)
	wg.Wait()

	assert.Greater(t, totalReads.Load(), int64(0))
	assert.Equal(t, int64(0), partialReads.Load(), "readers must never observe half-updated snapshots")

	// Phase 2: in-place multi-script updates (same names, v1 <-> v2) must also be atomic.
	setV1 := make(map[string]string, batchSize)
	setV2 := make(map[string]string, batchSize)
	const contentV1 = `set_tag(ver, "v1")`
	const contentV2 = `set_tag(ver, "v2")`
	for i := 0; i < batchSize; i++ {
		name := fmt.Sprintf("s_%02d.p", i)
		setV1[name] = contentV1
		setV2[name] = contentV2
	}

	require.Nil(t, store.UpdateScriptsWithNS(constants.NSDefault, setV1, nil))
	stop.Store(false)
	partialReads.Store(0)
	totalReads.Store(0)

	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				snap := store.indexSnap.Load()
				if snap == nil || len(snap.scripts) != batchSize {
					partialReads.Add(1)
					continue
				}
				totalReads.Add(1)
				v1Count, v2Count := 0, 0
				for _, sc := range snap.scripts {
					switch sc.Content() {
					case contentV1:
						v1Count++
					case contentV2:
						v2Count++
					}
				}
				if !((v1Count == batchSize && v2Count == 0) || (v2Count == batchSize && v1Count == 0)) {
					partialReads.Add(1)
				}
			}
		}()
	}

	for iter := 0; iter < 30; iter++ {
		if iter%2 == 0 {
			require.Nil(t, store.UpdateScriptsWithNS(constants.NSDefault, setV2, nil))
		} else {
			require.Nil(t, store.UpdateScriptsWithNS(constants.NSDefault, setV1, nil))
		}
	}
	stop.Store(true)
	wg.Wait()

	assert.Greater(t, totalReads.Load(), int64(0))
	assert.Equal(t, int64(0), partialReads.Load(), "readers must never observe mixed v1/v2 snapshots")

	// Phase 3: verify direct callers of indexStore/indexDelete/indexUpdate/indexDeleteAndBack
	// still publish immediately to indexSnap.
	directStore := NewScriptStore(point.Logging, ManagerCfg{})
	compiled, errs := platypus.NewScripts(
		map[string]string{"direct.p": `set_tag(k, "1")`},
		lang.WithNS(constants.NSDefault),
		lang.WithCat(point.Logging),
	)
	require.Empty(t, errs)
	sc := compiled["direct.p"]
	defer sc.Cleanup()

	directStore.indexStore(sc)
	got, ok := directStore.IndexGet("direct.p")
	require.True(t, ok)
	assert.Same(t, sc, got)

	directStore.indexDelete("direct.p")
	_, ok = directStore.IndexGet("direct.p")
	assert.False(t, ok)

	directStore.indexUpdate(sc)
	got, ok = directStore.IndexGet("direct.p")
	require.True(t, ok)
	assert.Same(t, sc, got)

	directStore.indexDeleteAndBack("direct.p", constants.NSDefault, directStore.storage.scripts)
	_, ok = directStore.IndexGet("direct.p")
	assert.False(t, ok)
}

func BenchmarkUpdateScriptsWithNS100(b *testing.B) {
	const n = 100
	setA := make(map[string]string, n)
	setB := make(map[string]string, n)
	for i := 0; i < n; i++ {
		setA[fmt.Sprintf("a_%03d.p", i)] = `set_tag(batch, "A")`
		setB[fmt.Sprintf("b_%03d.p", i)] = `set_tag(batch, "B")`
	}
	store := NewScriptStore(point.Logging, ManagerCfg{})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%2 == 0 {
			store.UpdateScriptsWithNS(constants.NSDefault, setA, nil)
		} else {
			store.UpdateScriptsWithNS(constants.NSDefault, setB, nil)
		}
	}
}
