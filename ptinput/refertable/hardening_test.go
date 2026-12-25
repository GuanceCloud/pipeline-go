// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package refertable

import (
	"context"
	"net/http"
	"net/http/httptest"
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

	// Unhashable slice/map/nested-interface query values must return (nil, false) instead of panicking.
	type wrappedAny struct {
		Value any
	}
	for _, badVal := range []any{
		[]any{"u1"},
		map[string]any{"k": "v"},
		[]string{"u1"},
		wrappedAny{Value: []string{"u1"}},
		[1]any{map[string]int{"k": 1}},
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

func TestReferTableRedirectBlocksUnsupportedScheme(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
	}))
	defer srv.Close()

	retry := RetryConfig{MaxRetry: 0}
	resp, err := DoRequestWithRetry(context.Background(), http.MethodGet, srv.URL, nil, nil, &retry, nil)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported scheme")
}
