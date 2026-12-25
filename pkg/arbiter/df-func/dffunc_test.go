package dffunc

import (
	"io"
	"net/http"
	"testing"

	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp/testserver"
	"github.com/stretchr/testify/require"
)

func TestCallRejectsTraversalAndReportsFunctionFailure(t *testing.T) {
	url := testserver.Start(t, client, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/func/guance_siem__api.echo" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"ok":false,"message":"bad argument","detail":{"exception":"invalid"}}`)
	}))
	f := NewDFFunc(url)
	for _, name := range []string{"..", "a/b", "../echo", "%2e%2e%2f", "a\\b"} {
		require.Equal(t, "invalid function name", f.Call(name, nil)["error"])
	}
	got := f.Call("echo", nil)
	require.Equal(t, false, got["ok"])
	require.Equal(t, "bad argument", got["message"])
	require.Equal(t, map[string]any{"exception": "invalid"}, got["detail"])
}
