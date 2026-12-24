// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dql

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSeriesViewColumnarAndCopyOnEscape(t *testing.T) {
	const n = 100
	valCol := NewFloat64Column("value", n)
	tsCol := NewInt64Column("time", n)

	var wantSum float64
	wantCount := 0
	for i := 0; i < n; i++ {
		tsCol.Ints[i] = int64(1700000000 + i)
		tsCol.SetValid(i)
		if i%10 != 0 { // 10% nulls
			v := float64(i) * 1.5
			valCol.Floats[i] = v
			valCol.SetValid(i)
			wantSum += v
			wantCount++
		}
	}

	sv := NewSeriesView("cpu", map[string]string{"host": "h1"}, n, []Column{tsCol, valCol})
	idx, ok := sv.ColumnIndex("value")
	require.True(t, ok)

	sum, cnt := sv.SumFloat64(idx)
	assert.InDelta(t, wantSum, sum, 1e-9)
	assert.Equal(t, wantCount, cnt)

	minV, maxV, ok := sv.MinMaxFloat64(idx)
	require.True(t, ok)
	assert.Equal(t, 1.5, minV)
	assert.Equal(t, 99*1.5, maxV)

	// Verify Copy-on-Escape materialization matches legacy dql.getSeries schema
	// and isolates per-row tag maps.
	rows := sv.MaterializeLegacyRows()
	require.Len(t, rows, n)
	cols0 := rows[0]["columns"].(map[string]any)
	assert.Nil(t, cols0["value"])
	cols1 := rows[1]["columns"].(map[string]any)
	assert.Equal(t, 1.5, cols1["value"])
	tags0 := rows[0]["tags"].(map[string]any)
	assert.Equal(t, "cpu", tags0["name"])
	assert.Equal(t, "h1", tags0["host"])
	tags0["host"] = "mutated"
	tags1 := rows[1]["tags"].(map[string]any)
	assert.Equal(t, "h1", tags1["host"])
}

func BenchmarkDQL100kRows_Legacy2MapsPerRowAndSum(b *testing.B) {
	const n = 100_000
	tags := map[string]string{"host": "h1"}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		rows := make([]map[string]any, n)
		for r := 0; r < n; r++ {
			cols := map[string]any{
				"time":  int64(1700000000 + r),
				"value": float64(r) * 0.5,
			}
			rows[r] = map[string]any{
				"name":    "cpu",
				"tags":    tags,
				"columns": cols,
			}
		}
		var sum float64
		for _, row := range rows {
			if cols, ok := row["columns"].(map[string]any); ok {
				if v, ok := cols["value"].(float64); ok {
					sum += v
				}
			}
		}
		_ = sum
	}
}

func BenchmarkDQL100kRows_ColumnarSeriesViewAndSum(b *testing.B) {
	const n = 100_000
	tags := map[string]string{"host": "h1"}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		tsCol := NewInt64Column("time", n)
		valCol := NewFloat64Column("value", n)
		for r := 0; r < n; r++ {
			tsCol.Ints[r] = int64(1700000000 + r)
			tsCol.SetValid(r)
			valCol.Floats[r] = float64(r) * 0.5
			valCol.SetValid(r)
		}
		sv := NewSeriesView("cpu", tags, n, []Column{tsCol, valCol})
		sum, _ := sv.SumFloat64(1)
		_ = sum
	}
}
