// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package refertable

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReferTableUnhashableQueryValuesDoNotPanic(t *testing.T) {
	mem := &PlReferTablesInMemory{}
	err := mem.updateAll([]referTable{
		{
			TableName:  "users",
			ColumnName: []string{"id", "role"},
			ColumnType: []string{columnTypeStr, columnTypeStr},
			RowData: [][]any{
				{"u1", "admin"},
			},
		},
	})
	require.NoError(t, err)

	// Valid lookup succeeds.
	row, ok := mem.Query("users", []string{"id"}, []any{"u1"}, nil)
	require.True(t, ok)
	assert.Equal(t, "admin", row["role"])

	// Unhashable slice/map query values must return (nil, false) instead of panicking.
	for _, badVal := range []any{
		[]any{"u1"},
		map[string]any{"k": "v"},
		[]string{"u1"},
	} {
		row, ok := mem.Query("users", []string{"id"}, []any{badVal}, nil)
		assert.False(t, ok)
		assert.Nil(t, row)

		// Also multi-key path.
		row, ok = mem.Query("users", []string{"id", "role"}, []any{"u1", badVal}, nil)
		assert.False(t, ok)
		assert.Nil(t, row)
	}
}
