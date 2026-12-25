// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"net/http"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp/testserver"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/pipeline-go/ptinput/refertable"
	"github.com/stretchr/testify/assert"
)

func TestQueryReferTable(t *testing.T) {
	files := map[string]string{
		"a.json": testTableData,
	}
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	url := newJSONDataServer(t, tr, files)

	refTable, err := refertable.NewReferTableWithTransport(refertable.RefTbCfg{
		URL:      url + "?name=a.json",
		Interval: time.Second * 5,
	}, tr)
	if err != nil {
		t.Fatal(err)
	}

	startReferTable(t, refTable)

	ok := refTable.InitFinished(time.Second * 5)
	if !ok {
		t.Fatal("init refer table timeout")
	}

	testCase := []struct {
		name string
		in   string

		script string

		key      []string
		expected []any
		fail     bool
	}{
		{
			name: "test query",
			in:   `test query"`,
			script: `add_key(f1, 123)
			query_refer_table("table1", key = "f1", value= f1)`,
			key:      []string{"key1", "key2", "f1", "f2"},
			expected: []any{"a", float64(123), int64(123), false},
		},
		{
			name: "test query multi",
			in:   `test query multi"`,
			script: `add_key(f1, 123)
			mquery_refer_table("table1", ["f1"], values= [f1])`,
			key:      []string{"key1", "key2", "f1", "f2"},
			expected: []any{"a", float64(123), int64(123), false},
		},
		{
			name: "test int",
			in:   `test int `,
			script: `# add_key(f1, 123)
			query_refer_table("table1", "f1", 123)`,
			key:      []string{"key1", "key2", "f1", "f2"},
			expected: []any{"a", float64(123), int64(123), false},
		},
		{
			name: "test string",
			in:   `test string`,
			script: `
			query_refer_table("table1", "key1", "a")`,
			key:      []string{"key1", "key2", "f1", "f2"},
			expected: []any{"a", float64(123), int64(123), false},
		},
		{
			name: "test string 2",
			in:   `test string`,
			script: `
			t = "table1"
			k = "key1"
			v = "a"
			query_refer_table(t, k, v)`,
			key:      []string{"key1", "key2", "f1", "f2"},
			expected: []any{"a", float64(123), int64(123), false},
		},
		{
			name: "test float",
			in:   `test float`,
			script: `
			# add_key(f1, 123)
			query_refer_table("table1", "key2", 123.)`,
			key:      []string{"key1", "key2", "f1", "f2"},
			expected: []any{"a", float64(123), int64(123), false},
		},
		{
			name: "test bool",
			in:   `test bool`,
			script: `
			# add_key(f1, 123)
			query_refer_table("table1", "f2", false)`,
			key:      []string{"key1", "key2", "f1", "f2"},
			expected: []any{"a", float64(123), int64(123), false},
		},
		{
			name: "test float but int",
			in:   `test float but int`,
			script: `
			# add_key(f1, 123)
			query_refer_table("table1", "key2", 123)`,
			key:      []string{"key1", "key2", "f1", "f2"},
			expected: []any{nil, nil, nil, nil},
		},
		{
			name: "test query, key not find",
			in:   `test query, key not find"`,
			script: `#add_key(f1, 123)
			query_refer_table("table1", "f1", f1)`,
			key:      []string{"key1", "key2", "f1", "f2"},
			expected: []any{nil, nil, nil, nil},
		},
		{
			name: "test query, positional keyword",
			in:   `test query, positional keyword`,
			script: `#add_key(f1, 123)
			query_refer_table("table1", "f1", value=f1)`,
			key:      []string{"key1", "key2", "f1", "f2"},
			expected: []any{nil, nil, nil, nil},
			fail:     true,
		},
		{
			name: "test-multi",
			in:   `test-multi"`,
			script: `
			key = "f2"
			value = "ab"
			mquery_refer_table("table1", ["key1", key], [value, false])`,
			key:      []string{"key1", "key2", "f1", "f2"},
			expected: []any{"ab", float64(1234), int64(123), false},
		},
		{
			name: "test-multi-list-keys-var",
			in:   `test-multi-list-keys-var`,
			script: `
			ks = ["key1", "f2"]
			vs = ["ab", false]
			mquery_refer_table("table1", ks, vs)`,
			key:      []string{"key1", "key2", "f1", "f2"},
			expected: []any{"ab", float64(1234), int64(123), false},
		},
	}

	for _, tc := range testCase {
		t.Run(tc.name, func(t *testing.T) {
			runner, err := NewTestingRunner(tc.script)
			if err != nil {
				t.Error(err)
				return
			}

			pt := ptinput.NewPlPt(
				point.Logging, "test", nil, map[string]any{"message": tc.in}, time.Now())

			pt.SetPlReferTables(refTable.Tables())

			errR := runScript(runner, pt)

			if errR != nil {
				t.Fatal(errR.Error())
			}

			for idxK, key := range tc.key {
				v, _, err := pt.Get(key)
				if err != nil {
					if len(tc.expected) != 0 {
						t.Logf("key: %s, value exp: %v  act: nil",
							key, tc.expected[idxK])
					}
				}
				assert.Equal(t, tc.expected[idxK], v)
			}
		})
	}
}

func TestQueryReferTableSkipsSQLNullColumns(t *testing.T) {
	// Exercise SQLite-backed NULL values cleanly via a real SQLite ReferTable
	// as well as verifying all non-nil columns survive when a column is nil.
	files := map[string]string{
		"nulls.json": `[{
			"table_name": "t_null",
			"column_name": ["k", "c1", "c2", "c3", "c4"],
			"column_type": ["string", "string", "int", "float", "string"],
			"row_data": [["hit", null, 42, 3.5, "present"]]
		}]`,
	}
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	url := newJSONDataServer(t, tr, files)

	refTable, err := refertable.NewReferTableWithTransport(refertable.RefTbCfg{
		URL:           url + "?name=nulls.json",
		Interval:      time.Second * 5,
		UseSQLite:     true,
		SQLiteMemMode: true,
	}, tr)
	if err != nil {
		t.Fatal(err)
	}

	startReferTable(t, refTable)
	if !refTable.InitFinished(5 * time.Second) {
		t.Fatal("init refer table timeout")
	}

	for _, tc := range []struct {
		name   string
		script string
	}{
		{
			name:   "query_refer_table_skips_null",
			script: `query_refer_table("t_null", "k", "hit")`,
		},
		{
			name:   "mquery_refer_table_skips_null",
			script: `ks = ["k"]; vs = ["hit"]; mquery_refer_table("t_null", ks, vs)`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner, err := NewTestingRunner(tc.script)
			assert.NoError(t, err)

			// Run multiple times to ensure Go's random map iteration order
			// never drops non-NULL columns when encountering NULL.
			for i := 0; i < 20; i++ {
				pt := ptinput.NewPlPt(
					point.Logging, "test", nil, map[string]any{"message": "m"}, time.Now())
				pt.SetPlReferTables(refTable.Tables())

				errR := runScript(runner, pt)
				assert.Nil(t, errR)

				v2, _, err := pt.Get("c2")
				assert.NoError(t, err)
				assert.Equal(t, int64(42), v2)

				v3, _, err := pt.Get("c3")
				assert.NoError(t, err)
				assert.Equal(t, float64(3.5), v3)

				v4, _, err := pt.Get("c4")
				assert.NoError(t, err)
				assert.Equal(t, "present", v4)

				_, _, err = pt.Get("c1")
				assert.Error(t, err)
			}
		})
	}
}

func startReferTable(t *testing.T, table *refertable.ReferTable) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		table.PullWorker(t.Context())
	}()
	t.Cleanup(func() {
		<-done
		assert.NoError(t, table.Close())
	})
}

func newJSONDataServer(t *testing.T, tr *http.Transport, files map[string]string) string {
	t.Helper()
	return testserver.Serve(t, tr, http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
			default:
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			name := r.FormValue("name")
			data := files[name]
			_, _ = w.Write([]byte(data))
		},
	))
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
				  "false"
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
				"false"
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
