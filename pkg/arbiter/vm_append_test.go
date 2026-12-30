package arbiter

import (
	"bytes"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestArbiterVMAppendParity(t *testing.T) {
	scripts := []struct {
		name string
		src  string
	}{
		{
			name: "zero_arg_append_and_typed_nil",
			src: `
m, ok = match("no_such_pattern", "hello")
m0 = append(m)
m1 = append(m, "x")
e = []
e0 = append(e)
e1 = append(e, 1, "two", true)
sm0, _ = dump_json(m0)
sm1, _ = dump_json(m1)
se0, _ = dump_json(e0)
se1, _ = dump_json(e1)
printf("%v|%s|%s|%s|%s", ok, sm0, sm1, se0, se1)
`,
		},
		{
			name: "loop_append_parity",
			src: `
out = []
for i = 0; i < 64; i = i + 1 {
	out = append(out, i)
}
printf("%d|%d|%d", len(out), out[0], out[63])
`,
		},
		{
			name: "multi_arg_append_parity",
			src: `
out = []
for i = 0; i < 20; i = i + 1 {
	out = append(out, i, i*10, "v")
}
s, _ = dump_json(out)
printf("%d|%s", len(out), s)
`,
		},
	}

	for _, tc := range scripts {
		t.Run(tc.name, func(t *testing.T) {
			legacy := observe(tc.src, WithEngineLegacy())
			vmRes := observe(tc.src, WithEngineVM())
			require.Empty(t, legacy.CompileErr)
			require.Empty(t, legacy.RunErr)
			require.Equal(t, legacy, vmRes)
		})
	}
}

func TestArbiterVMAppendCOWIsolation(t *testing.T) {
	// Verify ObjectStore.AppendList preserves COW isolation across forked
	// appends, subsequent index mutations, and read-only str_join inspection.
	t.Run("fork_and_mutate", func(t *testing.T) {
		src := `
a = [1, 2]
b = append(a, 3)
c = append(a, 4)
d = append(b, 5, 6)
b[0] = 99
sa, _ = dump_json(a)
sb, _ = dump_json(b)
sc, _ = dump_json(c)
sd, _ = dump_json(d)
printf("%s|%s|%s|%s", sa, sb, sc, sd)
`
		got := observe(src, WithEngineVM())
		require.Empty(t, got.CompileErr)
		require.Empty(t, got.RunErr)
		require.Equal(t, "[1,2]\n|[99,2,3]\n|[1,2,4]\n|[1,2,3,5,6]\n", got.Stdout)
	})

	t.Run("const_list_and_str_join_fork", func(t *testing.T) {
		src := `
a = append(["k1", "k2"], "k3")
s1 = str_join(a, ",")
b = append(a, "k4")
c = append(a, "k5")
printf("%s|%s|%s", s1, str_join(b, ","), str_join(c, ","))
`
		got := observe(src, WithEngineVM())
		require.Empty(t, got.CompileErr)
		require.Empty(t, got.RunErr)
		require.Equal(t, "k1,k2,k3|k1,k2,k3,k4|k1,k2,k3,k5", got.Stdout)
	})
}

func TestArbiterVMAppendLinearMemory(t *testing.T) {
	src := `
out = []
for i = 0; i < 10000; i = i + 1 {
	out = append(out, i)
}
printf("%d|%d|%d", len(out), out[0], out[9999])
`
	s, err := Compile("append_mem.p", src, WithEngineVM())
	require.NoError(t, err)

	// Warm up once so compiler/pool state is initialized.
	var warm bytes.Buffer
	require.NoError(t, s.Run(WithStdout(&warm)))
	require.Equal(t, "10000|0|9999", warm.String())

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	var out bytes.Buffer
	require.NoError(t, s.Run(WithStdout(&out)))
	require.Equal(t, "10000|0|9999", out.String())

	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("10k sequential append TotalAlloc = %d bytes (%.2f MiB)", allocated, float64(allocated)/(1024*1024))

	// Previously fastAppend copied the full slice on every iteration, retaining
	// ~1.49 GiB of dead intermediate lists in ObjectStore for n=10000.
	// With ObjectStore.AppendList geometric growth, total allocation stays
	// well under 16 MiB (typically ~4 MiB).
	const maxExpectedBytes = 16 << 20
	require.Less(t, allocated, uint64(maxExpectedBytes),
		"10k appends allocated %d bytes (expected O(N) < %d bytes)", allocated, maxExpectedBytes)
}
