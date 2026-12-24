package request

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp/testserver"
	"github.com/stretchr/testify/require"
)

func TestConcurrentTransportSwap(t *testing.T) {
	defer SetTransport(nil)
	stop := errors.New("dial intercepted")
	d := NewFilteringDialer(NewHostFilter(nil, nil, nil, nil, 0, 0))
	d.dial = func(context.Context, string, string) (net.Conn, error) { return nil, stop }
	SetTransport(d)
	client := NewHTTPClient(time.Second)
	_, err := client.Request("POST", "http://192.0.2.1", nil, map[string]any{"bad": func() {}})
	require.ErrorContains(t, err, "unsupported type")
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			SetTransport(d)
		}
	})
	for range 3 {
		wg.Go(func() {
			for range 50 {
				_, err := client.Request("GET", "http://192.0.2.1", nil, nil)
				if !errors.Is(err, stop) {
					t.Errorf("unexpected error %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestResponseBodyLimit(t *testing.T) {
	SetTransport(nil)
	defer SetTransport(nil)
	const limit = 10 << 20
	body := strings.Repeat("a", limit)
	url := testserver.Serve(t, defaultTransport.Load(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, body)
		if r.URL.Path == "/over" {
			_, _ = io.WriteString(w, "b")
		}
	}))
	client := NewHTTPClient(0)
	got, err := client.Request("GET", url, nil, nil)
	require.NoError(t, err)
	require.Len(t, got["body"], limit)
	_, err = client.Request("GET", url+"/over", nil, nil)
	require.ErrorContains(t, err, "exceeds 10 MiB")
}
