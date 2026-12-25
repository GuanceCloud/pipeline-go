package arbitercmd

import (
	"bytes"
	"io"
	"maps"
	"slices"
	"testing"

	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
)

func TestRunOptionsAndDuration(t *testing.T) {
	cfg := &config{programStr: "setopt(60)", duration: "1m"}
	if err := run(cfg, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	cfg.duration = "-1m"
	if err := run(cfg, io.Discard, nil); err == nil {
		t.Fatal("accepted negative duration")
	}
}

func TestSortedFunctionList(t *testing.T) {
	var buf bytes.Buffer
	fn(&config{listFn: true}, &buf)
	for _, name := range slices.Sorted(maps.Keys(funcs.Funcs)) {
		if !bytes.HasPrefix(buf.Bytes(), []byte(funcs.Funcs[name].Desc.String()+"\n")) {
			t.Fatalf("expected %s next", name)
		}
		buf.Next(len(funcs.Funcs[name].Desc.String()) + 1)
	}
}
