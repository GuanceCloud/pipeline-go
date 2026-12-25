// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package ptinput

import (
	"fmt"
	"testing"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPointViewCompositeReadBeforeRenameMatchesLegacy(t *testing.T) {
	arr, err := point.NewAnyArray("x", "y")
	require.NoError(t, err)

	mkPoint := func() *point.Point {
		kvs := point.KVs{
			point.NewKV("a", arr),
			point.NewKV("message", "hello"),
		}
		return point.NewPoint("m", kvs, point.DefaultLoggingOptions()...)
	}

	// Legacy Pt path.
	legacyRaw := mkPoint()
	legacyPt := PtWrap(point.Logging, legacyRaw)
	_, _, err = legacyPt.Get("a")
	require.NoError(t, err)
	require.NoError(t, legacyPt.RenameKey("a", "b"))

	// PointView path: read via GetSlotValue before RenameKey.
	pvRaw := mkPoint()
	schema := NewFieldSchema("a", "b", "message")
	pv := AcquirePointView()
	defer ReleasePointView(pv)
	pv.Bind(pvRaw, point.Logging, schema)

	slotA, ok := schema.Lookup("a")
	require.True(t, ok)
	_, ok = pv.GetSlotValue(slotA)
	require.True(t, ok)

	require.NoError(t, pv.RenameKey("a", "b"))
	pv.Commit()

	// Both must have moved "a" -> "b" preserving physical composite Field_A.
	assert.Nil(t, legacyRaw.Get("a"))
	assert.Nil(t, pvRaw.Get("a"))
	assert.Equal(t, legacyRaw.Get("b"), pvRaw.Get("b"))
	_, legacyIsAny := legacyRaw.KVs().Get("b").Val.(*point.Field_A)
	_, pvIsAny := pvRaw.KVs().Get("b").Val.(*point.Field_A)
	assert.True(t, legacyIsAny)
	assert.True(t, pvIsAny, "PointView rename after GetSlotValue must preserve Field_A composite type")
}

func TestFieldSchemaUint16CapGuard(t *testing.T) {
	// Ensure constructing an oversized schema caps cleanly at math.MaxUint16 without overflow.
	names := make([]string, 65600)
	for i := range names {
		names[i] = fmt.Sprintf("k%d", i)
	}
	fs := NewFieldSchema(names...)
	assert.Equal(t, 65535, fs.Len())
	_, ok := fs.Lookup("k0")
	assert.True(t, ok)
	_, ok = fs.Lookup("k65599")
	assert.False(t, ok)
}
