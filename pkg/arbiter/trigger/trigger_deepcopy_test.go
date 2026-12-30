package trigger

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTriggerDeepCopiesNestedRelatedDataAndResult(t *testing.T) {
	tr := NewTr()
	nestedMap := map[string]any{"k": "v1"}
	nestedList := []any{"e1"}
	var nilMap map[string]any
	var nilList []any

	rel := map[string]any{
		"nested":   nestedMap,
		"list":     nestedList,
		"nil_map":  nilMap,
		"nil_list": nilList,
	}
	resVal := map[string]any{"score": 1}

	tr.Trigger(resVal, "critical", map[string]any{"host": "h1"}, rel, "ws1")

	// Mutate caller-owned containers after Trigger().
	nestedMap["k"] = "mutated"
	nestedList[0] = "mutated"
	resVal["score"] = 999

	got := tr.Result()
	require.Len(t, got, 1)
	assert.Equal(t, 1, got[0].Result.(map[string]any)["score"])
	assert.Equal(t, "v1", got[0].RelatedData["nested"].(map[string]any)["k"])
	assert.Equal(t, "e1", got[0].RelatedData["list"].([]any)[0])

	// Typed nil containers must remain typed nil.
	gm, ok := got[0].RelatedData["nil_map"].(map[string]any)
	require.True(t, ok)
	assert.Nil(t, gm)
	gl, ok := got[0].RelatedData["nil_list"].([]any)
	require.True(t, ok)
	assert.Nil(t, gl)

	// Mutate containers returned by Result() and verify second Result() is unaffected.
	got[0].RelatedData["nested"].(map[string]any)["k"] = "mutated-result"
	got[0].RelatedData["list"].([]any)[0] = "mutated-result"
	got[0].Result.(map[string]any)["score"] = -1

	got2 := tr.Result()
	assert.Equal(t, 1, got2[0].Result.(map[string]any)["score"])
	assert.Equal(t, "v1", got2[0].RelatedData["nested"].(map[string]any)["k"])
	assert.Equal(t, "e1", got2[0].RelatedData["list"].([]any)[0])
}
