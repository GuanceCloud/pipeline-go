// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package manager

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GuanceCloud/cliutils/logger"
	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/constants"
	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/lang/platypus"
	"github.com/GuanceCloud/pipeline-go/stats"
)

var log = logger.DefaultSLogger("pl-script")

var nsSearchOrder = [4]string{
	constants.NSRemote, // 优先级最高的 ns
	constants.NSConfd,
	constants.NSGitRepo,
	constants.NSDefault,
}

func InitLog() {
	log = logger.SLogger("pl-script")
}

func InitStore(manager *Manager, installDir string, tags map[string]string) {
	stats.InitLog()

	plPath := filepath.Join(installDir, "pipeline")
	manager.LoadScriptsFromWorkspace(constants.NSDefault, plPath, tags)
}

func NSFindPriority(ns string) int {
	switch ns {
	case constants.NSDefault:
		return 0 // lowest priority
	case constants.NSGitRepo:
		return 1
	case constants.NSConfd:
		return 2
	case constants.NSRemote:
		return 3
	default:
		return -1
	}
}

type scriptIndexSnapshot struct {
	scripts       map[string]*platypus.PlScript
	defaultScript string
}

type ScriptStore struct {
	category point.Category

	storage scriptStorage

	defultScript string

	index     map[string]*platypus.PlScript
	indexLock sync.RWMutex
	indexSnap atomic.Pointer[scriptIndexSnapshot]

	cfg ManagerCfg
}

type scriptStorage struct {
	sync.RWMutex
	scripts map[string](map[string]*platypus.PlScript)
}

func NewScriptStore(category point.Category, cfg ManagerCfg) *ScriptStore {
	s := &ScriptStore{
		category: category,
		storage: scriptStorage{
			scripts: map[string]map[string]*platypus.PlScript{
				constants.NSRemote:  {},
				constants.NSConfd:   {},
				constants.NSGitRepo: {},
				constants.NSDefault: {},
			},
		},
		index: map[string]*platypus.PlScript{},
		cfg:   cfg,
	}
	s.indexSnap.Store(&scriptIndexSnapshot{
		scripts: map[string]*platypus.PlScript{},
	})
	return s
}

func (store *ScriptStore) publishIndexLocked() {
	cloned := make(map[string]*platypus.PlScript, len(store.index))
	for k, v := range store.index {
		cloned[k] = v
	}
	store.indexSnap.Store(&scriptIndexSnapshot{
		scripts:       cloned,
		defaultScript: store.defultScript,
	})
}

func (store *ScriptStore) SetDefaultScript(name string) {
	store.indexLock.Lock()
	defer store.indexLock.Unlock()
	if store.defultScript == name && store.indexSnap.Load() != nil {
		return
	}
	store.defultScript = name
	store.publishIndexLocked()
}

func (store *ScriptStore) GetDefaultScript() string {
	if snap := store.indexSnap.Load(); snap != nil {
		return snap.defaultScript
	}
	store.indexLock.RLock()
	defer store.indexLock.RUnlock()
	return store.defultScript
}

func (store *ScriptStore) IndexGet(name string) (*platypus.PlScript, bool) {
	if snap := store.indexSnap.Load(); snap != nil {
		v, ok := snap.scripts[name]
		return v, ok
	}
	store.indexLock.RLock()
	defer store.indexLock.RUnlock()
	if v, ok := store.index[name]; ok {
		return v, ok
	}
	return nil, false
}

// IndexGetOrDefault resolves name (and optionally the default script) from a
// single atomic snapshot load so exact and fallback lookups stay consistent
// across concurrent hot reloads.
func (store *ScriptStore) IndexGetOrDefault(name string, allowDefault bool) (*platypus.PlScript, bool) {
	if snap := store.indexSnap.Load(); snap != nil {
		if v, ok := snap.scripts[name]; ok {
			return v, true
		}
		if allowDefault {
			v, ok := snap.scripts[snap.defaultScript]
			return v, ok
		}
		return nil, false
	}
	store.indexLock.RLock()
	defer store.indexLock.RUnlock()
	if v, ok := store.index[name]; ok {
		return v, true
	}
	if allowDefault {
		v, ok := store.index[store.defultScript]
		return v, ok
	}
	return nil, false
}

// IndexGetOrDefaultLease resolves name (or default) from an atomic snapshot and
// pins the returned script's resources until release() is called, preventing
// premature Cleanup() across concurrent UpdateScriptsWithNS reloads.
func (store *ScriptStore) IndexGetOrDefaultLease(name string, allowDefault bool) (*platypus.PlScript, func(), bool) {
	for attempt := 0; attempt < 8; attempt++ {
		sc, ok := store.IndexGetOrDefault(name, allowDefault)
		if !ok || sc == nil {
			return nil, nil, false
		}
		if release, pinned := sc.AcquireLease(); pinned {
			return sc, release, true
		}
	}
	return nil, nil, false
}

func (store *ScriptStore) IndexDefault() (*platypus.PlScript, bool) {
	if snap := store.indexSnap.Load(); snap != nil {
		v, ok := snap.scripts[snap.defaultScript]
		return v, ok
	}
	store.indexLock.RLock()
	defer store.indexLock.RUnlock()

	if v, ok := store.index[store.defultScript]; ok {
		return v, ok
	}
	return nil, false
}

func (store *ScriptStore) Count() int {
	store.storage.RLock()
	defer store.storage.RUnlock()

	return len(store.storage.scripts[constants.NSRemote]) +
		len(store.storage.scripts[constants.NSConfd]) +
		len(store.storage.scripts[constants.NSGitRepo]) +
		len(store.storage.scripts[constants.NSDefault])
}

// VisibleCount returns the number of active scripts visible in the resolved
// index snapshot (after namespace precedence), lock-free.
func (store *ScriptStore) VisibleCount() int {
	if snap := store.indexSnap.Load(); snap != nil {
		return len(snap.scripts)
	}
	store.indexLock.RLock()
	defer store.indexLock.RUnlock()
	return len(store.index)
}

// HasScripts reports whether the resolved index snapshot contains at least
// one active script, lock-free.
func (store *ScriptStore) HasScripts() bool {
	return store.VisibleCount() > 0
}

func (store *ScriptStore) GetWithNs(name, ns string) (*platypus.PlScript, bool) {
	store.storage.RLock()
	defer store.storage.RUnlock()
	if s, ok := store.storage.scripts[ns][name]; ok {
		return s, ok
	}
	return nil, false
}

func (store *ScriptStore) indexStoreLocked(script *platypus.PlScript) {
	if store.index == nil {
		store.index = map[string]*platypus.PlScript{}
	}
	store.index[script.Name()] = script
}

func (store *ScriptStore) indexStore(script *platypus.PlScript) {
	store.indexLock.Lock()
	defer store.indexLock.Unlock()

	store.indexStoreLocked(script)
	store.publishIndexLocked()
}

func (store *ScriptStore) indexDeleteLocked(name string) {
	delete(store.index, name)
}

func (store *ScriptStore) indexDelete(name string) {
	store.indexLock.Lock()
	defer store.indexLock.Unlock()

	store.indexDeleteLocked(name)
	store.publishIndexLocked()
}

func (store *ScriptStore) indexUpdateLocked(script *platypus.PlScript) bool {
	if script == nil {
		return false
	}

	curScript, ok := store.index[script.Name()]

	if !ok {
		store.indexStoreLocked(script)

		stats.WriteUpdateTime(script.Meta())
		stats.WriteEvent(&stats.ChangeEvent{
			Name:     script.Name(),
			Category: script.Category(),
			NS:       script.NS(),
			Script:   script.Content(),
			Op:       stats.EventOpIndex,
			Time:     time.Now(),
		}, script.Meta())
		return true
	}

	nsCur := NSFindPriority(curScript.NS())
	nsNew := NSFindPriority(script.NS())
	if nsNew >= nsCur {
		store.indexStoreLocked(script)
		stats.WriteUpdateTime(curScript.Meta())
		stats.WriteUpdateTime(script.Meta())
		stats.WriteEvent(&stats.ChangeEvent{
			Name:      script.Name(),
			Category:  script.Category(),
			NS:        script.NS(),
			NSOld:     curScript.NS(),
			Script:    script.Content(),
			ScriptOld: curScript.Content(),
			Op:        stats.EventOpIndexUpdate,
			Time:      time.Now(),
		}, script.Meta())
		return true
	}
	return false
}

func (store *ScriptStore) indexUpdate(script *platypus.PlScript) {
	if script == nil {
		return
	}
	store.indexLock.Lock()
	defer store.indexLock.Unlock()

	if store.indexUpdateLocked(script) {
		store.publishIndexLocked()
	}
}

func (store *ScriptStore) indexDeleteAndBackLocked(name, ns string,
	scripts4back map[string](map[string]*platypus.PlScript),
) bool {
	curScript, ok := store.index[name]
	if !ok {
		return false
	}

	nsCur := NSFindPriority(curScript.NS())
	if ns != curScript.NS() {
		return false
	}

	if nsCur > len(nsSearchOrder) {
		return false
	}

	if nsCur == -1 {
		store.indexDeleteLocked(name)

		stats.WriteEvent(&stats.ChangeEvent{
			Name:     name,
			Category: curScript.Category(),
			NS:       curScript.NS(),
			Script:   curScript.Content(),
			Op:       stats.EventOpIndexDelete,
			Time:     time.Now(),
		}, curScript.Meta())
		return true
	}

	for _, v := range nsSearchOrder[len(nsSearchOrder)-nsCur:] {
		if v, ok := scripts4back[v]; ok {
			if s, ok := v[name]; ok {
				store.indexStoreLocked(s)
				stats.WriteUpdateTime(s.Meta())
				stats.WriteEvent(&stats.ChangeEvent{
					Name:      name,
					Category:  s.Category(),
					NS:        s.NS(),
					NSOld:     curScript.NS(),
					Script:    s.Content(),
					ScriptOld: curScript.Content(),
					Op:        stats.EventOpIndexDeleteAndBack,
					Time:      time.Now(),
				}, s.Meta())
				return true
			}
		}
	}

	store.indexDeleteLocked(name)

	stats.WriteEvent(&stats.ChangeEvent{
		Name:     name,
		Category: curScript.Category(),
		NS:       curScript.NS(),
		Script:   curScript.Content(),
		Op:       stats.EventOpIndexDelete,
		Time:     time.Now(),
	}, curScript.Meta())
	return true
}

func (store *ScriptStore) indexDeleteAndBack(name, ns string,
	scripts4back map[string](map[string]*platypus.PlScript),
) {
	store.indexLock.Lock()
	defer store.indexLock.Unlock()

	if store.indexDeleteAndBackLocked(name, ns, scripts4back) {
		store.publishIndexLocked()
	}
}

func (store *ScriptStore) UpdateScriptsWithNS(ns string,
	namedScript, scriptTags map[string]string,
) map[string]error {
	var (
		toCleanup []*platypus.PlScript
		retErr    map[string]error
	)

	func() {
		store.storage.Lock()
		defer store.storage.Unlock()

		if _, ok := store.storage.scripts[ns]; !ok {
			store.storage.scripts[ns] = map[string]*platypus.PlScript{}
		}
		if len(namedScript) == 0 && len(store.storage.scripts[ns]) == 0 && store.indexSnap.Load() != nil {
			return
		}

		var retScripts map[string]*platypus.PlScript
		retScripts, retErr = platypus.NewScripts(
			namedScript,

			lang.WithMeta(scriptTags),
			lang.WithNS(ns),
			lang.WithCat(store.category),

			lang.WithAggBkt(store.cfg.upFn, store.cfg.gTags),
			lang.WithCache(),
			lang.WithPtWindow(),
		)

		store.indexLock.Lock()
		defer store.indexLock.Unlock()

		indexDirty := false

		for name, err := range retErr {
			var errStr string
			if err != nil {
				errStr = err.Error()
			}
			change := stats.ChangeEvent{
				Name:         name,
				Category:     store.category,
				NS:           ns,
				Script:       namedScript[name],
				Op:           stats.EventOpCompileError,
				Time:         time.Now(),
				CompileError: errStr,
			}

			sTags := map[string]string{
				"name":      name,
				"namespace": ns,
				"lang":      "platypus",
				"category":  store.category.String(),
			}

			for k, v := range scriptTags {
				if _, ok := sTags[k]; !ok {
					sTags[k] = v
				}
			}

			stats.WriteUpdateTime(sTags)
			if store.indexDeleteAndBackLocked(name, ns, store.storage.scripts) {
				indexDirty = true
			}

			if v, ok := store.storage.scripts[ns][name]; ok {
				toCleanup = append(toCleanup, v)
				delete(store.storage.scripts[ns], name)
			}
			stats.WriteEvent(&change, sTags)
		}

		// 如果上一次的集合中的脚本不存在于当前结果，则删除
		for name, sc := range store.storage.scripts[ns] {
			if newScript, ok := retScripts[name]; ok { // 有更新
				store.storage.scripts[ns][name] = newScript
				stats.WriteUpdateTime(newScript.Meta())
				if store.indexUpdateLocked(newScript) {
					indexDirty = true
				}
			} else { // 删除
				stats.WriteUpdateTime(sc.Meta())
				if store.indexDeleteAndBackLocked(name, ns, store.storage.scripts) {
					indexDirty = true
				}
				delete(store.storage.scripts[ns], name)
			}

			// 延后至新快照原子发布且释放 storage 锁后再退休旧脚本资源
			toCleanup = append(toCleanup, sc)
		}

		// 执行新增操作
		for name, newScript := range retScripts {
			if _, ok := store.storage.scripts[ns][name]; !ok {
				store.storage.scripts[ns][name] = newScript
				stats.WriteUpdateTime(newScript.Meta())
				if store.indexUpdateLocked(newScript) {
					indexDirty = true
				}
			}
		}

		if indexDirty || store.indexSnap.Load() == nil {
			store.publishIndexLocked()
		}
	}()

	for _, sc := range toCleanup {
		sc.Cleanup()
	}

	if len(retErr) > 0 {
		return retErr
	}
	return nil
}
