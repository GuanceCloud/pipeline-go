// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"sync"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/stretchr/testify/assert"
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
