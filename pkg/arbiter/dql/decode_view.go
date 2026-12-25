package dql

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/errcode"
	"github.com/tidwall/gjson"
)

var (
	_ DQLViewProvider = (*DQLCliKodo)(nil)
	_ DQLViewProvider = (*DQLCliOpenAPI)(nil)
)

func decodeView(resp *http.Response, kodo bool, total *ProgressMetric) (*QueryView, error) {
	view := &QueryView{StatusCode: resp.StatusCode}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		_, _ = io.Copy(io.Discard, resp.Body)
		view.ErrorCode = errcode.ArbiterFnErr
		view.Message = fmt.Sprintf("expected Content-Type of the request response was `application/json`, but it was actually `%s`", ct)
		return view, nil
	}
	body, err := arbiterhttp.ReadBody(resp.Body)
	if err != nil {
		return nil, err
	}
	payload := string(body)
	if !gjson.Valid(payload) {
		var raw json.RawMessage
		if err := json.Unmarshal([]byte(payload), &raw); err != nil {
			return nil, err
		}
	}
	// Only index the envelope. Repeated path lookups would rescan the
	// entire values array for every metadata field after it.
	root := gjson.Parse(payload).Map()
	var data map[string]gjson.Result
	if kodo {
		data = root["content"].Get("0").Map()
		view.ErrorCode = strings.Clone(root["error_code"].String())
	} else {
		data = root["content"].Get("data.0").Map()
		view.ErrorCode = strings.Clone(root["errorCode"].Str)
	}
	view.Message = strings.Clone(root["message"].Str)
	view.Cost = strings.Clone(data["cost"].Str)
	series := data["series"]
	if kodo && !series.Exists() {
		series = data["Series"]
	}
	if series.IsArray() {
		series.ForEach(func(_, s gjson.Result) bool {
			var sv *SeriesView
			sv, err = decodeSeries(s)
			if sv != nil {
				view.Series = append(view.Series, sv)
			}
			return err == nil
		})
	}
	if err != nil {
		return nil, err
	}
	if total != nil {
		progress := data["query_progress"]
		atomic.AddInt64(&total.ScannedCompressedBytes, progress.Get("scanned_compressed_bytes").Int())
		atomic.AddInt64(&total.ScannedRows, progress.Get("scanned_rows").Int())
		atomic.AddInt64(&total.Count, 1)
	}
	return view, nil
}

// Scan the JSON arrays in place. The first pass sizes each column exactly,
// without a []any row, per-cell interfaces or a map for each point.
func decodeSeries(s gjson.Result) (*SeriesView, error) {
	fields := s.Map()
	names, values := fields["columns"], fields["values"]
	if !names.IsArray() || !values.IsArray() {
		return nil, nil
	}
	const (
		maxSeriesColumns = 65_536
		maxSeriesCells   = 64_000_000
	)
	var cols []Column
	var skip []bool
	colExceeded := false
	names.ForEach(func(_, name gjson.Result) bool {
		if len(cols) >= maxSeriesColumns {
			colExceeded = true
			return false
		}
		cols = append(cols, Column{Name: strings.Clone(name.Str)})
		skip = append(skip, name.Type != gjson.String)
		return true
	})
	if colExceeded {
		return nil, fmt.Errorf("dql series exceeds max column count (%d)", maxSeriesColumns)
	}
	n := 0
	numCols := len(cols)
	values.ForEach(func(_, row gjson.Result) bool {
		if !row.IsArray() {
			return true
		}
		width := 0
		row.ForEach(func(_, _ gjson.Result) bool {
			width++
			return width <= numCols
		})
		if width == numCols {
			n++
		}
		return true
	})
	if numCols > 0 && n > maxSeriesCells/numCols {
		return nil, fmt.Errorf("dql series dimensions exceed cell budget (%d rows x %d cols)", n, numCols)
	}
	var tags map[string]string
	var other map[string]any
	if t := fields["tags"]; t.IsObject() {
		tags = make(map[string]string)
		t.ForEach(func(k, v gjson.Result) bool {
			if v.Type == gjson.String {
				tags[strings.Clone(k.Str)] = strings.Clone(v.Str)
			} else {
				if other == nil {
					other = make(map[string]any)
				}
				other[k.Str] = v.Value()
			}
			return true
		})
	}
	// One reusable row scratchpad lets us discard ragged rows before
	// committing any of their cells (including a change in column type).
	cells := make([]gjson.Result, len(cols))
	count := 0
	var err error
	values.ForEach(func(_, row gjson.Result) bool {
		if !row.IsArray() {
			return true
		}
		width := 0
		row.ForEach(func(_, cell gjson.Result) bool {
			if width < len(cells) {
				cells[width] = cell
			}
			width++
			return width <= len(cells)
		})
		if width != len(cols) {
			return true
		}
		for i, cell := range cells {
			if skip[i] || cell.Type == gjson.Null {
				continue
			}
			if math.IsInf(cell.Num, 0) {
				var number float64
				err = json.Unmarshal([]byte(cell.Raw), &number)
				return false
			}
			cols[i].putJSON(count, n, cell)
		}
		count++
		return true
	})
	if err != nil {
		return nil, err
	}
	kept := cols[:0]
	for i, c := range cols {
		if skip[i] {
			continue
		}
		if c.Valid == nil {
			c = NewFloat64Column(c.Name, count)
		}
		kept = append(kept, c)
	}
	name := fields["name"]
	sv := NewSeriesView(strings.Clone(name.Str), tags, count, kept)
	sv.hasName = name.Type == gjson.String
	sv.otherTags = other
	return sv, nil
}

// JSON numbers are float64 in Query, including integer-looking timestamps.
func (c *Column) putJSON(row, n int, v gjson.Result) {
	kind := ColMixed
	switch v.Type {
	case gjson.Number:
		kind = ColFloat64
	case gjson.True, gjson.False:
		kind = ColBool
	case gjson.String:
		kind = ColString
	}
	if c.Valid == nil {
		c.Kind = kind
		c.Valid = newValidityBitmap(n)
		switch kind {
		case ColFloat64:
			c.Floats = make([]float64, n)
		case ColBool:
			c.Bools = make([]bool, n)
		case ColString:
			c.Strs = make([]string, n)
		case ColMixed:
			c.Mixed = make([]any, n)
		}
	} else if kind != c.Kind && c.Kind != ColMixed {
		mixed := make([]any, n)
		for i := 0; i < row; i++ {
			mixed[i] = c.Value(i)
		}
		*c = Column{Name: c.Name, Kind: ColMixed, Valid: c.Valid, Mixed: mixed}
	}
	c.SetValid(row)
	switch c.Kind {
	case ColFloat64:
		c.Floats[row] = v.Num
	case ColBool:
		c.Bools[row] = v.Bool()
	case ColString:
		c.Strs[row] = v.Str
	case ColMixed:
		c.Mixed[row] = v.Value()
	}
}
