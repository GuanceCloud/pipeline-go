// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"bytes"
	"sync"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSqlCover(t *testing.T) {
	cases := []ProgCase{}
	cases = append(cases, cSQLCover.Progs...)
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			runCase(t, tc)
		})
	}
}

func TestSQLCoverNoEscapeStateLeak(t *testing.T) {
	literalBackslashSQL := `SELECT * FROM foo WHERE name = 'backslash\' AND id ='1234'`
	escapedQuoteSQL := `SELECT * FROM t WHERE a = 'a\' secret ' -- '`
	escapedQuoteSQL2 := `SELECT * FROM t WHERE a = 'a\' secret -- '`

	for i := 0; i < 32; i++ {
		got, err := obfuscatedResource("sql", literalBackslashSQL)
		require.NoError(t, err)
		assert.Equal(t, "SELECT * FROM foo WHERE name = ? AND id = ?", got)

		got, err = obfuscatedResource("sql", escapedQuoteSQL)
		require.NoError(t, err)
		assert.Equal(t, "SELECT * FROM t WHERE a = ?", got)

		got, err = obfuscatedResource("sql", escapedQuoteSQL2)
		require.NoError(t, err)
		assert.Equal(t, "SELECT * FROM t WHERE a = ?", got)

		got, err = obfuscatedResource("sql", `SELECT * FROM t WHERE x = 'plain'`)
		require.NoError(t, err)
		assert.Equal(t, "SELECT * FROM t WHERE x = ?", got)
	}

	// Verify end-to-end through Arbiter FnSQLCover concurrently under -race.
	script := `
v1, ok1 = sql_cover("SELECT * FROM foo WHERE name = 'backslash\\' AND id ='1234'")
v2, ok2 = sql_cover("SELECT * FROM t WHERE a = 'a\\' secret ' -- '")
v3, ok3 = sql_cover("SELECT * FROM t WHERE x = 'plain'")
printf("%v|%s|%v|%s|%v|%s", ok1, v1, ok2, v2, ok3, v3)
`
	s, err := engine.ParseV2("sql_cover_leak.p", script, Funcs)
	require.NoError(t, err)

	want := "true|SELECT * FROM foo WHERE name = ? AND id = ?|true|SELECT * FROM t WHERE a = ?|true|SELECT * FROM t WHERE x = ?"
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				var out bytes.Buffer
				assert.Nil(t, s.Run(nil, runtimev2.WithPrivate(map[runtimev2.TaskP]any{
					PStdout: &out,
				})))
				assert.Equal(t, want, out.String())
			}
		}()
	}
	wg.Wait()
}

func BenchmarkFnSQLCoverPooled(b *testing.B) {
	query := "select abc from def where x > 3 and y < 5"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := obfuscatedResource("sql", query); err != nil {
			b.Fatal(err)
		}
	}
}

func TestSQLCoverConcurrentWithEscapes(t *testing.T) {
	scripts := []string{
		`sql_cover("SELECT * FROM users WHERE id = 42 AND name = 'alice'")`,
		`sql_cover("SELECT * FROM paths WHERE p = 'C:\\\\temp\\\\' AND n = 1")`,
		`sql_cover("SELECT * FROM notes WHERE body = 'it\\'s ok'")`,
	}

	progs := make([]*runtimev2.Script, len(scripts))
	for i, src := range scripts {
		s, err := engine.ParseV2("sql_cover_test", src, Funcs)
		assert.NoError(t, err)
		progs[i] = s
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				err := progs[(id+i)%len(progs)].Run(nil, runtimev2.WithPrivate(map[runtimev2.TaskP]any{}))
				assert.Nil(t, err)
			}
		}(g)
	}
	wg.Wait()
}
