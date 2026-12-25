// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dql

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestDecodeSeriesRaggedRowsExactSizing(t *testing.T) {
	raw := `{
		"name": "cpu",
		"columns": ["a", "b", "c"],
		"values": [[], [1], [1, 2], [1, 2, 3, 4], [10, 20, 30]]
	}`
	sv, err := decodeSeries(gjson.Parse(raw))
	require.NoError(t, err)
	require.NotNil(t, sv)

	assert.Equal(t, 1, sv.NumRows)
	require.Len(t, sv.Columns, 3)
	assert.Len(t, sv.Columns[0].Floats, 1, "column allocation must match exact-width row count, not ragged rows")
	assert.Equal(t, float64(10), sv.Columns[0].Value(0))
	assert.Equal(t, float64(20), sv.Columns[1].Value(0))
	assert.Equal(t, float64(30), sv.Columns[2].Value(0))
}

func TestSeriesViewDefensiveBounds(t *testing.T) {
	sv := NewSeriesView("bad", nil, 100, []Column{
		{Name: "x", Kind: ColFloat64, Floats: []float64{1.5}, Valid: newValidityBitmap(1)},
	})
	sv.Columns[0].SetValid(0)

	sum, cnt := sv.SumFloat64(0)
	assert.Equal(t, 1.5, sum)
	assert.Equal(t, 1, cnt)

	minV, maxV, ok := sv.MinMaxFloat64(0)
	assert.True(t, ok)
	assert.Equal(t, 1.5, minV)
	assert.Equal(t, 1.5, maxV)

	// Out-of-bounds colIdx and row must not panic.
	sum, cnt = sv.SumFloat64(99)
	assert.Equal(t, 0.0, sum)
	assert.Equal(t, 0, cnt)
	assert.Nil(t, sv.Columns[0].Value(-1))
	assert.Nil(t, sv.Columns[0].Value(99))
}
