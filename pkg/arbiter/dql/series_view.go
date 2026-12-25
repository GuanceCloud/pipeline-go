// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dql

import (
	"context"
	"math"

	"github.com/GuanceCloud/platypus/pkg/token"
)

// ColumnKind identifies the storage type of a columnar SeriesView column.
type ColumnKind uint8

const (
	ColFloat64 ColumnKind = iota
	ColInt64
	ColString
	ColBool
	ColMixed // heterogeneous or nested JSON values
)

// QueryRequest encapsulates parameters for DQLViewProvider.QueryView.
type QueryRequest struct {
	Pos             token.LnColPos
	Query           string
	QueryType       string
	Limit           int64
	Offset          int64
	SLimit          int64
	TimeRange       []any
	AlignTime       bool
	DisableSampling bool
	WorkspaceUUIDs  []string
}

// DQLViewProvider is an optional extension interface that DQL clients may
// implement to return columnar, pointer-free QueryView results instead of
// allocating two Go maps per row (~624B/row).
type DQLViewProvider interface {
	QueryView(ctx context.Context, req QueryRequest) (*QueryView, error)
}

// QueryView wraps one or more columnar SeriesViews along with query metadata.
type QueryView struct {
	Series     []*SeriesView
	StatusCode int
	ErrorCode  string
	Message    string
	Cost       string
}

// Column stores values in contiguous Go slices with a compact 1-bit-per-row
// validity bitmap. Numeric columns (Float64/Int64/Bool) contain zero pointers
// (Go GC noscan), cutting 100k-row memory from ~60 MiB to < 1 MiB per column.
type Column struct {
	Name   string
	Kind   ColumnKind
	Floats []float64
	Ints   []int64
	Strs   []string
	Bools  []bool
	Mixed  []any
	Valid  []uint64 // bit i == 1 means row i is non-nil
}

func newValidityBitmap(n int) []uint64 {
	return make([]uint64, (n+63)>>6)
}

func (c *Column) SetValid(row int) {
	if row < 0 || row>>6 >= len(c.Valid) {
		return
	}
	c.Valid[row>>6] |= uint64(1) << uint(row&63)
}

func (c *Column) IsValid(row int) bool {
	if row < 0 || row>>6 >= len(c.Valid) {
		return false
	}
	return (c.Valid[row>>6] & (uint64(1) << uint(row&63))) != 0
}

// SeriesView holds columnar data for a single DQL result series.
type SeriesView struct {
	Name      string
	Tags      map[string]string
	Columns   []Column
	NumRows   int
	colIdx    map[string]int
	otherTags map[string]any
	hasName   bool
}

// NewSeriesView constructs a columnar SeriesView from pre-built columns.
func NewSeriesView(name string, tags map[string]string, numRows int, cols []Column) *SeriesView {
	if numRows < 0 {
		numRows = 0
	}
	idx := make(map[string]int, len(cols))
	for i := range cols {
		idx[cols[i].Name] = i
	}
	return &SeriesView{
		Name:    name,
		Tags:    tags,
		Columns: cols,
		NumRows: numRows,
		colIdx:  idx,
	}
}

// ColumnIndex returns the index of a named column in O(1) time.
func (sv *SeriesView) ColumnIndex(name string) (int, bool) {
	if sv == nil {
		return -1, false
	}
	idx, ok := sv.colIdx[name]
	return idx, ok
}

// SumFloat64 computes the sum of valid rows in a numeric column with 0 heap allocations.
func (sv *SeriesView) SumFloat64(colIdx int) (sum float64, count int) {
	if sv == nil || colIdx < 0 || colIdx >= len(sv.Columns) || sv.NumRows <= 0 {
		return 0, 0
	}
	col := &sv.Columns[colIdx]
	switch col.Kind {
	case ColFloat64:
		vals := col.Floats
		valid := col.Valid
		limit := min(sv.NumRows, len(vals))
		if maxValid := len(valid) << 6; limit > maxValid {
			limit = maxValid
		}
		for i := 0; i < limit; i++ {
			if (valid[i>>6] & (uint64(1) << uint(i&63))) != 0 {
				sum += vals[i]
				count++
			}
		}
	case ColInt64:
		vals := col.Ints
		valid := col.Valid
		limit := min(sv.NumRows, len(vals))
		if maxValid := len(valid) << 6; limit > maxValid {
			limit = maxValid
		}
		for i := 0; i < limit; i++ {
			if (valid[i>>6] & (uint64(1) << uint(i&63))) != 0 {
				sum += float64(vals[i])
				count++
			}
		}
	}
	return sum, count
}

// MinMaxFloat64 computes min/max over valid rows with 0 heap allocations.
func (sv *SeriesView) MinMaxFloat64(colIdx int) (minVal, maxVal float64, ok bool) {
	minVal = math.Inf(1)
	maxVal = math.Inf(-1)
	if sv == nil || colIdx < 0 || colIdx >= len(sv.Columns) || sv.NumRows <= 0 {
		return minVal, maxVal, false
	}
	col := &sv.Columns[colIdx]
	switch col.Kind {
	case ColFloat64:
		vals := col.Floats
		valid := col.Valid
		limit := min(sv.NumRows, len(vals))
		if maxValid := len(valid) << 6; limit > maxValid {
			limit = maxValid
		}
		for i := 0; i < limit; i++ {
			if (valid[i>>6] & (uint64(1) << uint(i&63))) != 0 {
				v := vals[i]
				if v < minVal {
					minVal = v
				}
				if v > maxVal {
					maxVal = v
				}
				ok = true
			}
		}
	case ColInt64:
		vals := col.Ints
		valid := col.Valid
		limit := min(sv.NumRows, len(vals))
		if maxValid := len(valid) << 6; limit > maxValid {
			limit = maxValid
		}
		for i := 0; i < limit; i++ {
			if (valid[i>>6] & (uint64(1) << uint(i&63))) != 0 {
				v := float64(vals[i])
				if v < minVal {
					minVal = v
				}
				if v > maxVal {
					maxVal = v
				}
				ok = true
			}
		}
	}
	return minVal, maxVal, ok
}

// MaterializeLegacyRows performs Copy-on-Escape conversion to the legacy
// []map[string]any representation matching dql.getSeries ("tags": map[string]any
// with "name" + per-row tag map copy, "columns": map[string]any).
func (sv *SeriesView) MaterializeLegacyRows() []map[string]any {
	rows := make([]map[string]any, sv.NumRows)
	tagCap := len(sv.Tags) + len(sv.otherTags)
	if sv.Name != "" || sv.hasName {
		tagCap++
	}
	for r := 0; r < sv.NumRows; r++ {
		colsMap := make(map[string]any, len(sv.Columns))
		for c := range sv.Columns {
			col := &sv.Columns[c]
			colsMap[col.Name] = col.Value(r)
		}
		var tagsMap map[string]any
		if tagCap > 0 || sv.Tags != nil {
			tagsMap = make(map[string]any, tagCap)
			for k, v := range sv.otherTags {
				tagsMap[k] = v
			}
			for k, v := range sv.Tags {
				tagsMap[k] = v
			}
			if sv.Name != "" || sv.hasName {
				tagsMap["name"] = sv.Name
			}
		}
		rows[r] = map[string]any{
			"tags":    tagsMap,
			"columns": colsMap,
		}
	}
	return rows
}

// NewFloat64Column builds a pre-sized noscan float64 column with validity bitmap.
func NewFloat64Column(name string, n int) Column {
	return Column{
		Name:   name,
		Kind:   ColFloat64,
		Floats: make([]float64, n),
		Valid:  newValidityBitmap(n),
	}
}

// NewInt64Column builds a pre-sized noscan int64 column with validity bitmap.
func NewInt64Column(name string, n int) Column {
	return Column{
		Name:  name,
		Kind:  ColInt64,
		Ints:  make([]int64, n),
		Valid: newValidityBitmap(n),
	}
}

// NewStringColumn builds a pre-sized string column with validity bitmap.
func NewStringColumn(name string, n int) Column {
	return Column{
		Name:  name,
		Kind:  ColString,
		Strs:  make([]string, n),
		Valid: newValidityBitmap(n),
	}
}

// Value boxes only the requested cell for a legacy consumer.
func (c *Column) Value(row int) any {
	if !c.IsValid(row) {
		return nil
	}
	switch c.Kind {
	case ColFloat64:
		if row >= len(c.Floats) {
			return nil
		}
		return c.Floats[row]
	case ColInt64:
		if row >= len(c.Ints) {
			return nil
		}
		return c.Ints[row]
	case ColBool:
		if row >= len(c.Bools) {
			return nil
		}
		return c.Bools[row]
	case ColString:
		if row >= len(c.Strs) {
			return nil
		}
		return c.Strs[row]
	case ColMixed:
		if row >= len(c.Mixed) {
			return nil
		}
		return c.Mixed[row]
	}
	return nil
}

// Field selects a column before falling back to a series-wide tag.
func (sv *SeriesView) Field(name string) (*Column, any) {
	if idx, ok := sv.ColumnIndex(name); ok {
		return &sv.Columns[idx], nil
	}
	if name == "name" && (sv.hasName || sv.Name != "") {
		return nil, sv.Name
	}
	if tag, ok := sv.Tags[name]; ok {
		return nil, tag
	}
	return nil, sv.otherTags[name]
}
