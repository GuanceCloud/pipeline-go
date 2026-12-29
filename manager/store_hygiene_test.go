package manager

import (
	"testing"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/constants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScriptStoreVisibleCountAndHasScripts(t *testing.T) {
	m := NewManager(NewManagerCfg(nil, nil))
	assert.False(t, m.HasScripts(point.Logging))
	assert.Equal(t, 0, m.VisibleScriptCount(point.Logging))
	assert.Equal(t, 0, m.ScriptCount(point.Logging))

	// Load same script name in both default and remote namespaces.
	m.LoadScriptWithCat(point.Logging, constants.NSDefault, map[string]string{
		"nginx.p": `add_key("src", "default")`,
	}, nil)
	m.LoadScriptWithCat(point.Logging, constants.NSRemote, map[string]string{
		"nginx.p": `add_key("src", "remote")`,
	}, nil)

	// Count preserves multi-NS total semantics (2), while VisibleScriptCount
	// reflects the resolved index snapshot (1) lock-free.
	assert.Equal(t, 2, m.ScriptCount(point.Logging))
	assert.Equal(t, 1, m.VisibleScriptCount(point.Logging))
	assert.True(t, m.HasScripts(point.Logging))

	// Clear both namespaces.
	m.LoadScriptWithCat(point.Logging, constants.NSRemote, nil, nil)
	assert.Equal(t, 1, m.ScriptCount(point.Logging))
	assert.Equal(t, 1, m.VisibleScriptCount(point.Logging))

	m.LoadScriptWithCat(point.Logging, constants.NSDefault, nil, nil)
	assert.Equal(t, 0, m.ScriptCount(point.Logging))
	assert.Equal(t, 0, m.VisibleScriptCount(point.Logging))
	assert.False(t, m.HasScripts(point.Logging))
}

func TestScriptStoreSetDefaultAndEmptyUpdateNoOp(t *testing.T) {
	store := NewScriptStore(point.Logging, NewManagerCfg(nil, nil))
	store.UpdateScriptsWithNS(constants.NSRemote, map[string]string{
		"a.p": `add_key("k", "v")`,
	}, nil)

	store.SetDefaultScript("a.p")
	snap1 := store.indexSnap.Load()
	require.NotNil(t, snap1)

	// Setting identical default must not clone/republish snapshot.
	store.SetDefaultScript("a.p")
	snap2 := store.indexSnap.Load()
	assert.Same(t, snap1, snap2)

	// Empty update on an already-empty namespace must not republish snapshot.
	errs := store.UpdateScriptsWithNS(constants.NSConfd, map[string]string{}, nil)
	assert.Empty(t, errs)
	snap3 := store.indexSnap.Load()
	assert.Same(t, snap1, snap3)
}
