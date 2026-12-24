// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package refertable

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestTable(t *testing.T) {
	tables, err := decodeJSONData([]byte(testTableData))
	if err != nil {
		t.Fatal(err)
	}

	plRefTable := PlReferTablesInMemory{}
	_ = plRefTable.updateAll(tables)

	if v, ok := plRefTable.Query("table1", []string{"key1"}, []any{"ab"}, nil); ok {
		t.Log(v)
	} else {
		t.Error(ok)
	}

	if _, ok := plRefTable.Query("table1", []string{"key1", "key2"}, []any{"ab"}, nil); ok {
		t.Errorf("exp: false, act: %v", ok)
	}
}

func BenchmarkTableQueyr(b *testing.B) {
	tables, err := decodeJSONData([]byte(testTableData))
	if err != nil {
		b.Fatal(err)
	}

	plRefTable := PlReferTablesInMemory{}
	_ = plRefTable.updateAll(tables)

	for i := 0; i < b.N; i++ {
		if v, ok := plRefTable.Query("table1", []string{"key1"}, []any{"ab"}, nil); ok {
			b.Log(v)
		} else {
			b.Error(ok)
		}
	}
}

func TestReferTableConcurrentUpdateAndQuery(t *testing.T) {
	tables, err := decodeJSONData([]byte(testTableData))
	if err != nil {
		t.Fatal(err)
	}

	plRefTable := &PlReferTablesInMemory{}
	if err := plRefTable.updateAll(tables); err != nil {
		t.Fatal(err)
	}

	var (
		stop atomic.Bool
		wg   sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			fresh, err := decodeJSONData([]byte(testTableData))
			if err != nil {
				t.Errorf("decode failed: %v", err)
				return
			}
			if err := plRefTable.updateAll(fresh); err != nil {
				t.Errorf("updateAll failed: %v", err)
				return
			}
		}
		stop.Store(true)
	}()

	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				v, ok := plRefTable.Query("table1", []string{"key1"}, []any{"ab"}, []string{"f1", "f2"})
				if !ok || v["f1"] != int64(123) {
					t.Errorf("unexpected query result: %v %v", v, ok)
					return
				}
				stats := plRefTable.Stats()
				if len(stats.Name) != 2 {
					t.Errorf("unexpected stats: %#v", stats)
					return
				}
			}
		}()
	}

	wg.Wait()
}

var benchRefTableSink map[string]any

func BenchmarkReferTableQuery(b *testing.B) {
	tables, err := decodeJSONData([]byte(testTableData))
	if err != nil {
		b.Fatal(err)
	}

	plRefTable := &PlReferTablesInMemory{}
	if err := plRefTable.updateAll(tables); err != nil {
		b.Fatal(err)
	}

	cols1 := []string{"key1"}
	vals1 := []any{"ab"}
	cols2 := []string{"key1", "key2"}
	vals2 := []any{"a", float64(123)}
	kGet := []string{"f1", "f2"}

	b.Run("1key", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			benchRefTableSink, _ = plRefTable.Query("table1", cols1, vals1, kGet)
		}
	})

	b.Run("2key", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			benchRefTableSink, _ = plRefTable.Query("table2", cols2, vals2, kGet)
		}
	})

	b.Run("1key_parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				_, _ = plRefTable.Query("table1", cols1, vals1, kGet)
			}
		})
	})
}

var testTableData = `
[
	{
		"table_name": "table1",
		"column_name": [
			 "key1",
			 "key2",
			 "f1",
			 "f2"
		],
		"column_type": [
			 "string",
			 "float",
			 "int",
			 "bool"
		],
		"row_data": [
			 [
				  "a",
				  123,
				  "123",
				  "true"
			 ],
			 [
				  "ab",
				  "1234",
				  "123",
				  "true"
			 ],
			 [
				"ab",
				"1234",
				"123",
				"true"
		   ]
		]
	},
	{
		"table_name": "table2",
		"primary_key": [
			 "key1",
			 "key2"
		],
		"column_name": [
			 "key1",
			 "key2",
			 "f1",
			 "f2"
		],
		"column_type": [
			 "string",
			 "float",
			 "int",
			 "bool"
		],
		"row_data": [
			 [
				  "a",
				  123,
				  "123",
				  "true"
			 ],
			 [
				  "a",
				  "1234",
				  "123",
				  "true"
			 ]
		]
	}
]

`
