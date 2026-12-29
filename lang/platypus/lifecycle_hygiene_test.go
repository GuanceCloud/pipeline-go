package platypus

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/lang"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	plruntime "github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRetiredScriptRejectsRunAndRunBatch(t *testing.T) {
	scripts, errs := NewScripts(map[string]string{
		"agg.p": `
agg_create("m_retire", on_interval="1s", on_count=0)
add_key("ran", "yes")
`,
	},
		lang.WithCat(point.Logging),
		lang.WithAggBkt(nil, nil),
		lang.WithCache(),
		lang.WithPtWindow(),
	)
	require.Empty(t, errs)
	sc := scripts["agg.p"]
	require.NotNil(t, sc)

	// Acquire a lease before Cleanup: in-flight lease holders must keep working
	// until the lease is released.
	release, pinned := sc.AcquireLease()
	require.True(t, pinned)

	sc.Cleanup()

	pt1 := ptinput.NewPlPt(point.Logging, "src", nil, map[string]any{"message": "a"}, time.Now())
	require.NoError(t, sc.Run(pt1, nil, nil))
	v, _, err := pt1.Get("ran")
	require.NoError(t, err)
	assert.Equal(t, "yes", v)

	// Releasing the final lease drains activeRefs to 0 and retires resources.
	release()

	pt2 := ptinput.NewPlPt(point.Logging, "src", nil, map[string]any{"message": "b"}, time.Now())
	err = sc.Run(pt2, nil, nil)
	require.True(t, errors.Is(err, ErrScriptRetired), "expected ErrScriptRetired, got %v", err)
	_, _, getErr := pt2.Get("ran")
	assert.Error(t, getErr, "retired script must not mutate point")

	rawPts := []*point.Point{
		point.NewPoint("src", point.NewKVs(map[string]any{"message": "c"}), point.DefaultLoggingOptions()...),
		point.NewPoint("src", point.NewKVs(map[string]any{"message": "d"}), point.DefaultLoggingOptions()...),
	}
	res := sc.RunBatchWithEnv(rawPts, nil, nil, BatchEnv{})
	assert.Equal(t, 2, res.Processed)
	assert.Equal(t, 2, res.Errors)
	assert.Len(t, res.Kept, 2)
	assert.Nil(t, res.Kept[0].Get("ran"))
}

func TestRetiredScriptConcurrentRace(t *testing.T) {
	scripts, errs := NewScripts(map[string]string{
		"race.p": `add_key("ok", "1")`,
	},
		lang.WithCat(point.Logging),
		lang.WithAggBkt(nil, nil),
		lang.WithPtWindow(),
	)
	require.Empty(t, errs)
	sc := scripts["race.p"]

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				pt := ptinput.NewPlPt(point.Logging, "src", nil, map[string]any{"message": "m"}, time.Now())
				err := sc.Run(pt, nil, nil)
				if err != nil {
					assert.ErrorIs(t, err, ErrScriptRetired)
				}
			}
		}()
	}
	sc.Cleanup()
	wg.Wait()
}

func TestRefScriptNamesAndRelinkWithoutLegacyAST(t *testing.T) {
	sources := map[string]string{
		"main.p": `
use("helper.p")
create_point("sub", {}, {"k": "v"}, after_use="sub.p")
`,
		"helper.p": `add_key("h", "1")`,
		"sub.p":    `add_key("s", "1")`,
	}

	prev, errs := NewScripts(sources, lang.WithCat(point.Logging))
	require.Empty(t, errs)
	oldMain := prev["main.p"]
	oldHelper := prev["helper.p"]
	oldSub := prev["sub.p"]
	defer func() {
		oldMain.Cleanup()
		oldHelper.Cleanup()
		oldSub.Cleanup()
	}()

	assert.False(t, oldMain.HasLegacyEngine())
	assert.Equal(t, []string{"helper.p", "sub.p"}, oldMain.RefScriptNames())
	assert.False(t, oldMain.HasLegacyEngine(), "RefScriptNames must not materialize Legacy AST")
	assert.Empty(t, oldHelper.RefScriptNames())

	// Compile an updated main.p alongside fresh helper/sub, then relink
	// unpublished candidate refs back to reused oldHelper without touching Engine().
	nextSources := map[string]string{
		"main.p": `
use("helper.p")
add_key("v", "2")
`,
		"helper.p": sources["helper.p"],
	}
	next, errs := NewScripts(nextSources, lang.WithCat(point.Logging))
	require.Empty(t, errs)
	newMain := next["main.p"]
	newHelper := next["helper.p"]
	defer newMain.Cleanup()

	newMain.RelinkUnpublishedRef("helper.p", oldHelper)
	newHelper.Cleanup()

	assert.False(t, newMain.HasLegacyEngine(), "RelinkUnpublishedRef on VM script must not materialize Legacy AST")
	assert.False(t, oldHelper.HasLegacyEngine())

	// Later lazy Engine() call must link CallRef to canonical oldHelper.Engine().
	mainProc := newMain.Engine()
	require.NotNil(t, mainProc)
	require.Len(t, mainProc.CallRef, 1)
	linked, ok := mainProc.CallRef[0].PrivateData.(*plruntime.Script)
	require.True(t, ok)
	assert.Same(t, oldHelper.Engine(), linked)
}
