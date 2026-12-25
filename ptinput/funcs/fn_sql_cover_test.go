// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	tu "github.com/GuanceCloud/cliutils/testutil"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSqlCover(t *testing.T) {
	cases := []struct {
		name     string
		outKey   string
		pl, in   string
		expected interface{}
		fail     bool
	}{
		{
			name: "normal",
			pl: `json(_, str_msg) 
			sql_cover(str_msg)`,
			in:       `{"str_msg": "select abc from def where x > 3 and y < 5"}`,
			outKey:   "str_msg",
			expected: "select abc from def where x > ? and y < ?",
			fail:     false,
		},

		{
			name: "normal",
			pl: `json(_, str_msg) 
			sql_cover(str_msg)`,
			in:   `{"str_msg": "SELECT $func$INSERT INTO table VALUES ('a', 1, 2)$func$ FROM users"}`,
			fail: true,
		},
		{
			name: "normal",
			pl: `json(_, str_msg) 
			sql_cover(str_msg)`,
			in:       `{"str_msg": "SELECT Codi , Nom_CA AS Nom, Descripció_CAT AS Descripció FROM ProtValAptitud WHERE Vigent=1 ORDER BY Ordre, Codi"}`,
			outKey:   "str_msg",
			expected: "SELECT Codi, Nom_CA, Descripció_CAT FROM ProtValAptitud WHERE Vigent = ? ORDER BY Ordre, Codi",
			fail:     false,
		},
		{
			name: "normal",
			pl:   `sql_cover("SELECT Codi , Nom_CA AS Nom, Descripció_CAT AS Descripció FROM ProtValAptitud WHERE Vigent=1 ORDER BY Ordre, Codi")`,
			fail: true,
		},
		{
			name: "normal",
			pl: `json(_, str_msg) 
			sql_cover(str_msg)`,
			in:       `{"str_msg": "SELECT ('/uffd')"}`,
			outKey:   "str_msg",
			expected: "SELECT ( ? )",
			fail:     false,
		},
		{
			name: "normal",
			pl:   `sql_cover(_)`,
			in: `select abc from def where x > 3 and y < 5
						SELECT ( ? )`,
			outKey:   "message",
			expected: `select abc from def where x > ? and y < ? SELECT ( ? )`,
			fail:     false,
		},
		{
			name: "normal",
			pl:   `sql_cover(_)`,
			in: `#test
select abc from def where x > 3 and y < 5`,
			outKey:   "message",
			expected: `select abc from def where x > ? and y < ?`,
			fail:     false,
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner, err := NewTestingRunner(tc.pl)
			if err != nil {
				if tc.fail {
					t.Logf("[%d]expect error: %s", idx, err)
				} else {
					t.Errorf("[%d] failed: %s", idx, err)
				}
				return
			}

			pt := ptinput.NewPlPt(
				point.Logging, "test", nil, map[string]any{"message": tc.in}, time.Now())
			errR := runScript(runner, pt)

			if errR != nil {
				t.Fatal(errR.Error())
			}

			if v, _, err := pt.Get(tc.outKey); err != nil {
				if !tc.fail {
					t.Errorf("[%d]expect error: %s", idx, errR.Error())
				}
			} else {
				tu.Equals(t, tc.expected, v)
				t.Logf("[%d] PASS", idx)
			}
		})
	}
}

func TestSQLCoverNoEscapeStateLeak(t *testing.T) {
	runner, err := NewTestingRunner(`sql_cover(_)`)
	require.NoError(t, err)

	run := func(sql string) string {
		pt := ptinput.NewPlPt(
			point.Logging, "test", nil, map[string]any{"message": sql}, time.Now())
		errR := runScript(runner, pt)
		require.Nil(t, errR)
		v, _, err := pt.Get("message")
		require.NoError(t, err)
		s, ok := v.(string)
		require.True(t, ok)
		return s
	}

	// Query 1 forces obfuscate.Obfuscator to retry with literalEscapes=true
	// (which flips the unexported sqlLiteralEscapes state on the Obfuscator).
	literalBackslashSQL := `SELECT * FROM foo WHERE name = 'backslash\' AND id ='1234'`
	// Query 2 uses a standard backslash-escaped quote followed by a SQL comment.
	// If sqlLiteralEscapes leaked as true from Query 1, the tokenizer would close
	// the string at \' and leak the literal "secret" into the obfuscated SQL.
	escapedQuoteSQL := `SELECT * FROM t WHERE a = 'a\' secret ' -- '`
	escapedQuoteSQL2 := `SELECT * FROM t WHERE a = 'a\' secret -- '`

	for i := 0; i < 32; i++ {
		assert.Equal(t, "SELECT * FROM foo WHERE name = ? AND id = ?", run(literalBackslashSQL))
		assert.Equal(t, "SELECT * FROM t WHERE a = ?", run(escapedQuoteSQL))
		assert.Equal(t, "SELECT * FROM t WHERE a = ?", run(escapedQuoteSQL2))
		assert.Equal(t, "SELECT * FROM t WHERE x = ?", run(`SELECT * FROM t WHERE x = 'plain'`))
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				assert.Equal(t, "SELECT * FROM foo WHERE name = ? AND id = ?", run(literalBackslashSQL))
				assert.Equal(t, "SELECT * FROM t WHERE a = ?", run(escapedQuoteSQL))
				assert.Equal(t, "SELECT * FROM t WHERE x = ?", run(`SELECT * FROM t WHERE x = 'plain'`))
			}
		}()
	}
	wg.Wait()
}
