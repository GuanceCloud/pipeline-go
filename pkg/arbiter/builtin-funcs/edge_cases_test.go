package funcs

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/opt"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/stretchr/testify/require"
)

func TestFormatIntBase(t *testing.T) {
	for _, base := range []int{-1, 0, 1, 37} {
		s, err := engine.ParseV2("format_int", fmt.Sprintf("v = format_int(35, %d)", base), Funcs)
		require.NoError(t, err)
		require.ErrorContains(t, s.Run(nil), "between 2 and 36")
	}
	runCase(t, ProgCase{Name: "bases", Script: `printf("%s %s",format_int(35,2),format_int(35,36))`, Stdout: "100011 z"})
}

func TestExactIntCast(t *testing.T) {
	for _, v := range []int64{9007199254740993, -9007199254740993, 1<<63 - 1, -1 << 63} {
		for _, input := range []any{v, fmt.Sprint(v)} {
			n, typ := doCast(input, "int")
			require.Equal(t, ast.Int, typ)
			require.Equal(t, v, n)
		}
	}
	n, _ := doCast("3.5", "int")
	require.Equal(t, int64(3), n)
}

func TestTypedNilContext(t *testing.T) {
	for _, tc := range []struct {
		key    runtimev2.TaskP
		val    any
		script string
	}{
		{POptions, (*opt.Option)(nil), "setopt(1)"},
		{PDQLCli, (*dql.DQLCliKodo)(nil), "v = dql_timerange_get()"},
		{PStdout, (*bytes.Buffer)(nil), `printf("hello")`},
	} {
		s, err := engine.ParseV2("typed_nil", tc.script, Funcs)
		require.NoError(t, err)
		runErr := s.Run(nil, runtimev2.WithPrivate(map[runtimev2.TaskP]any{tc.key: tc.val}))
		if tc.key == PStdout {
			require.Nil(t, runErr)
		} else {
			require.ErrorContains(t, runErr, string(tc.key))
		}
	}
}

func TestDQLSeriesValuesPerSeries(t *testing.T) {
	result := map[string]any{"series": []any{
		[]any{map[string]any{"columns": map[string]any{"host": "col"}}},
		[]any{map[string]any{"tags": map[string]any{"host": "tag"}}},
	}}
	require.Equal(t, []any{[]any{"col"}, []any{"tag"}}, dqlSeriesValues(result, "host"))
}
