// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package refertable

import (
	"math"
	"reflect"
)

func isHashableQueryValue(v any) bool {
	switch v.(type) {
	case nil, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, bool:
		return true
	default:
		rv := reflect.ValueOf(v)
		return rv.IsValid() && rv.Comparable()
	}
}

func queryFirst(index map[string]map[any][]int,
	keys []string, values []any,
) (int, bool) {
	n := len(keys)
	if n != len(values) || n == 0 {
		return 0, false
	}

	if n == 1 {
		if !isHashableQueryValue(values[0]) {
			return 0, false
		}
		m, ok := index[keys[0]]
		if !ok {
			return 0, false
		}
		dIdxs := m[values[0]]
		if len(dIdxs) == 0 {
			return 0, false
		}
		return dIdxs[0], true
	}

	var tmpBuf [4][]int
	tmp := tmpBuf[:0]
	var startDataIdxs []int

	headerDataIdx := 0
	tailDataIdx := math.MaxInt

	for kIdx, key := range keys {
		if !isHashableQueryValue(values[kIdx]) {
			return 0, false
		}
		m, ok := index[key]
		if !ok {
			return 0, false
		}
		dIdxs := m[values[kIdx]]
		lenDIdxs := len(dIdxs)
		if lenDIdxs == 0 {
			return 0, false
		}
		if dIdxs[0] > headerDataIdx {
			headerDataIdx = dIdxs[0]
		}
		if dIdxs[lenDIdxs-1] < tailDataIdx {
			tailDataIdx = dIdxs[lenDIdxs-1]
		}
		if headerDataIdx > tailDataIdx {
			return 0, false
		}

		if len(startDataIdxs) == 0 {
			startDataIdxs = dIdxs
		} else if len(dIdxs) < len(startDataIdxs) {
			tmp = append(tmp, startDataIdxs)
			startDataIdxs = dIdxs
		} else {
			tmp = append(tmp, dIdxs)
		}
	}

	for _, idx := range startDataIdxs {
		if idx < headerDataIdx {
			continue
		}
		if idx > tailDataIdx {
			break
		}

		flag := true
		for _, idxs := range tmp {
			if _, ok := binSearch(idxs, idx); !ok {
				flag = false
				break
			}
		}
		if flag {
			return idx, true
		}
	}
	return 0, false
}

func query(index map[string]map[any][]int,
	keys []string, values []any, count int,
) ([]int, bool) {
	if len(keys) != len(values) || len(keys) == 0 {
		return nil, false
	}

	if len(keys) == 1 {
		if !isHashableQueryValue(values[0]) {
			return nil, false
		}
		m, ok := index[keys[0]]
		if !ok {
			return nil, false
		}
		dIdxs := m[values[0]]
		if len(dIdxs) == 0 {
			return nil, false
		}
		if count > 0 && count < len(dIdxs) {
			return dIdxs[:count], true
		}
		return dIdxs, true
	}

	// index 数据索引递增排序
	var tmpBuf [4][]int
	tmp := tmpBuf[:0]

	// key 中结果数量最少的
	var startDataIdxs []int

	headerDataIdx := 0
	tailDataIdx := math.MaxInt

	for kIdx, key := range keys {
		if !isHashableQueryValue(values[kIdx]) {
			return nil, false
		}
		// value map
		m, ok := index[key]
		if !ok {
			return nil, false
		}
		// value -> index
		dIdxs := m[values[kIdx]]
		lenDIdxs := len(dIdxs)
		switch lenDIdxs {
		case 0:
			return nil, false
		default:
			// max header
			if dIdxs[0] > headerDataIdx {
				headerDataIdx = dIdxs[0]
			}
			// min tail
			if dIdxs[lenDIdxs-1] < tailDataIdx {
				tailDataIdx = dIdxs[lenDIdxs-1]
			}

			if len(startDataIdxs) == 0 {
				startDataIdxs = dIdxs
				break
			}
			if len(dIdxs) < len(startDataIdxs) {
				tmp = append(tmp, startDataIdxs)
				startDataIdxs = dIdxs
			} else {
				tmp = append(tmp, dIdxs)
			}
		}
	}

	if headerDataIdx > tailDataIdx {
		return nil, false
	}

	var ret []int
	for _, idx := range startDataIdxs {
		// 取相交段
		if idx < headerDataIdx {
			continue
		}
		if idx > tailDataIdx {
			break
		}

		flag := true
		// 取相交项
		for _, idxs := range tmp {
			if _, ok := binSearch(idxs, idx); !ok {
				flag = false
				break
			}
		}
		if flag {
			ret = append(ret, idx)
			// count = 0, 取全部结果
			if len(ret) == count {
				break
			}
		}
	}
	if len(ret) > 0 {
		return ret, true
	}
	return nil, false
}

func binSearch(li []int, s int) (int, bool) {
	start := 0
	end := len(li) - 1
	for start <= end {
		mid := (start + end) / 2
		v := li[mid]
		switch {
		case s == v:
			return mid, true
		case s > v:
			start = mid + 1
		case s < v:
			end = mid - 1
		}
	}
	return 0, false
}
