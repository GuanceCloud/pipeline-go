package request

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp"
	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp/testserver"
	"github.com/stretchr/testify/assert"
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

func TestRequestSchemeValidationRejectsNonHTTPBeforeDial(t *testing.T) {
	defer SetTransport(nil)
	var dialed atomic.Int64
	d := NewFilteringDialer(NewHostFilter(nil, nil, nil, nil, 0, 0))
	d.dial = func(context.Context, string, string) (net.Conn, error) {
		dialed.Add(1)
		return nil, errors.New("should not dial")
	}
	SetTransport(d)

	client := NewHTTPClient(time.Second)
	for _, badURL := range []string{
		"file:///etc/passwd",
		"ftp://example.com/resource",
		"gopher://127.0.0.1:6379/_INFO",
		"javascript:alert(1)",
		"http:///missing-host",
		"https:///missing-host",
		"http://:8080/empty-hostname",
		"http://user@:8080/empty-hostname",
		"https://:443/empty-hostname",
		"://invalid",
		"",
	} {
		_, err := client.Request("GET", badURL, nil, nil)
		require.Error(t, err, "url=%q must be rejected", badURL)
	}
	assert.Zero(t, dialed.Load(), "disallowed schemes must be rejected before dialing")
}

func TestRequestRedirectSchemeAndMaxDepthBounds(t *testing.T) {
	SetTransport(nil)
	defer SetTransport(nil)

	url := testserver.Serve(t, defaultTransport.Load(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-file":
			http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
		case "/to-ftp":
			http.Redirect(w, r, "ftp://example.com/secret", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/hops-ok":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "reached-final")
		default:
			if strings.HasPrefix(r.URL.Path, "/hop/") {
				var n int
				_, _ = fmt.Sscanf(r.URL.Path, "/hop/%d", &n)
				if n > 0 {
					http.Redirect(w, r, fmt.Sprintf("/hop/%d", n-1), http.StatusFound)
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "done")
			}
		}
	}))

	client := NewHTTPClient(2 * time.Second)

	_, err := client.Request("GET", url+"/to-file", nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported URL scheme")

	_, err = client.Request("GET", url+"/to-ftp", nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported URL scheme")

	_, err = client.Request("GET", url+"/loop", nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stopped after 10 redirects")

	// 9 redirects (10 requests total) succeeds; 10 redirects fails.
	got, err := client.Request("GET", url+"/hop/9", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, 200, got["status_code"])
	assert.Equal(t, "done", got["body"])

	_, err = client.Request("GET", url+"/hop/10", nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stopped after 10 redirects")

	// Zero-value HTTPClient uses safe default timeout and succeeds.
	var zeroCli HTTPClient
	got, err = zeroCli.Request("GET", url+"/hops-ok", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "reached-final", got["body"])
}

type pipeListener struct {
	once  sync.Once
	conns chan net.Conn
	done  chan struct{}
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 80} }
func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}
func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *pipeListener) dial(ctx context.Context) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-ctx.Done():
	case <-l.done:
	}
	_ = client.Close()
	_ = server.Close()
	return nil, net.ErrClosed
}

func TestRequestRedirectToInternalIPBlockedByFilteringDialer(t *testing.T) {
	defer SetTransport(nil)

	ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	srv := &httptest.Server{
		Listener: ln,
		Config: &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/ssrf-metadata":
					http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
				case "/ssrf-dns":
					http.Redirect(w, r, "http://internal.test/admin", http.StatusFound)
				case "/ok":
					_, _ = io.WriteString(w, "public-ok")
				}
			}),
		},
	}
	srv.Start()
	t.Cleanup(srv.Close)

	hf := NewHostFilter(PrivateCIDRs(), nil, nil, nil, 0, 0)
	hf.SetLookupIP(func(_ context.Context, _, host string) ([]net.IP, error) {
		switch host {
		case "public.test":
			return []net.IP{net.ParseIP("192.0.2.10")}, nil
		case "internal.test":
			return []net.IP{net.ParseIP("127.0.0.1")}, nil
		default:
			return nil, fmt.Errorf("unexpected lookup: %s", host)
		}
	})

	d := NewFilteringDialer(hf)
	var dialedAddrs []string
	var mu sync.Mutex
	d.dial = func(ctx context.Context, _, addr string) (net.Conn, error) {
		mu.Lock()
		dialedAddrs = append(dialedAddrs, addr)
		mu.Unlock()
		if addr == "192.0.2.10:80" {
			return ln.dial(ctx)
		}
		return nil, fmt.Errorf("unexpected dial to %s", addr)
	}
	SetTransport(d)

	client := NewHTTPClient(2 * time.Second)

	// Allowed public host succeeds.
	got, err := client.Request("GET", "http://public.test/ok", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "public-ok", got["body"])

	// Redirect to cloud metadata IP is blocked by FilteringDialer.
	_, err = client.Request("GET", "http://public.test/ssrf-metadata", nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "blocked")

	// Redirect to hostname resolving to loopback is blocked by FilteringDialer.
	_, err = client.Request("GET", "http://public.test/ssrf-dns", nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "blocked")

	mu.Lock()
	defer mu.Unlock()
	for _, addr := range dialedAddrs {
		assert.Equal(t, "192.0.2.10:80", addr, "dialer must never connect to blocked internal IP")
	}
}

func TestRequestRedirectStripsSensitiveHeadersAcrossOrigins(t *testing.T) {
	defer SetTransport(nil)

	var (
		mu          sync.Mutex
		seenHeaders http.Header
	)
	ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	srv := &httptest.Server{
		Listener: ln,
		Config: &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/same-origin":
					http.Redirect(w, r, "http://trusted.test:80/final", http.StatusFound)
				case "/to-subdomain":
					http.Redirect(w, r, "http://sub.trusted.test/final", http.StatusFound)
				case "/to-cross-host":
					http.Redirect(w, r, "http://evil.test/final", http.StatusFound)
				case "/to-cross-port":
					http.Redirect(w, r, "http://trusted.test:8080/final", http.StatusFound)
				case "/bounce-start":
					http.Redirect(w, r, "http://evil.test/bounce-back", http.StatusFound)
				case "/bounce-back":
					http.Redirect(w, r, "http://trusted.test/final", http.StatusFound)
				case "/final":
					mu.Lock()
					seenHeaders = r.Header.Clone()
					mu.Unlock()
					_, _ = io.WriteString(w, "ok")
				}
			}),
		},
	}
	srv.Start()
	t.Cleanup(srv.Close)

	hf := NewHostFilter(PrivateCIDRs(), nil, nil, nil, 0, 0)
	hf.SetLookupIP(func(_ context.Context, _, _ string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("192.0.2.10")}, nil
	})
	d := NewFilteringDialer(hf)
	d.dial = func(ctx context.Context, _, addr string) (net.Conn, error) {
		if addr == "192.0.2.10:80" || addr == "192.0.2.10:8080" {
			return ln.dial(ctx)
		}
		return nil, fmt.Errorf("unexpected dial %s", addr)
	}
	SetTransport(d)

	cli := NewHTTPClient(2 * time.Second)
	hdrs := map[string]any{
		"Authorization":       "Bearer super-secret",
		"Proxy-Authorization": "Basic c2VjcmV0",
		"Cookie":              "sid=secret-cookie",
		"Cookie2":             "old=secret",
		"X-Trace-Id":          "trace-123",
	}

	// Same-origin redirect (canonical port 80) preserves credentials.
	_, err := cli.Request("GET", "http://trusted.test/same-origin", hdrs, nil)
	require.NoError(t, err)
	mu.Lock()
	assert.Equal(t, "Bearer super-secret", seenHeaders.Get("Authorization"))
	assert.Equal(t, "sid=secret-cookie", seenHeaders.Get("Cookie"))
	assert.Equal(t, "trace-123", seenHeaders.Get("X-Trace-Id"))
	mu.Unlock()

	// Subdomain, cross-host, cross-port, and bounce-back redirects must strip all credentials.
	for _, path := range []string{"/to-subdomain", "/to-cross-host", "/to-cross-port", "/bounce-start"} {
		t.Run(path, func(t *testing.T) {
			mu.Lock()
			seenHeaders = nil
			mu.Unlock()
			_, err := cli.Request("GET", "http://trusted.test"+path, hdrs, nil)
			require.NoError(t, err)
			mu.Lock()
			defer mu.Unlock()
			assert.Empty(t, seenHeaders.Get("Authorization"))
			assert.Empty(t, seenHeaders.Get("Proxy-Authorization"))
			assert.Empty(t, seenHeaders.Get("Cookie"))
			assert.Empty(t, seenHeaders.Get("Cookie2"))
			assert.Equal(t, "trace-123", seenHeaders.Get("X-Trace-Id"))
		})
	}

	// Verify https -> http scheme downgrade strips credentials directly.
	httpsOrigin, _ := url.Parse("https://trusted.test/start")
	httpTarget, _ := url.Parse("http://trusted.test/final")
	downgraded := &http.Request{
		URL: httpTarget,
		Header: http.Header{
			"Authorization":       {"Bearer secret"},
			"Proxy-Authorization": {"Basic secret"},
			"Cookie":              {"sid=1"},
			"Cookie2":             {"sid2=1"},
			"X-Trace-Id":          {"keep-me"},
		},
	}
	arbiterhttp.StripSensitiveHeadersOnCrossOriginRedirect(downgraded, []*http.Request{{URL: httpsOrigin}})
	assert.Empty(t, downgraded.Header.Get("Authorization"))
	assert.Empty(t, downgraded.Header.Get("Proxy-Authorization"))
	assert.Empty(t, downgraded.Header.Get("Cookie"))
	assert.Empty(t, downgraded.Header.Get("Cookie2"))
	assert.Equal(t, "keep-me", downgraded.Header.Get("X-Trace-Id"))
}

func TestRequestSlowLorisTimeout(t *testing.T) {
	SetTransport(nil)
	defer SetTransport(nil)

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	baseURL := testserver.Serve(t, defaultTransport.Load(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hang-headers":
			select {
			case <-r.Context().Done():
			case <-release:
			}
		case "/hang-body":
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}
	}))

	cli := NewHTTPClient(150 * time.Millisecond)
	for _, path := range []string{"/hang-headers", "/hang-body"} {
		t.Run(path, func(t *testing.T) {
			start := time.Now()
			_, err := cli.Request("GET", baseURL+path, nil, nil)
			require.Error(t, err)
			assert.Less(t, time.Since(start), 2*time.Second)
		})
	}
}

func TestRequestBodyBoundsAndCycleProtection(t *testing.T) {
	defer SetTransport(nil)
	d := NewFilteringDialer(NewHostFilter(nil, nil, nil, nil, 0, 0))
	d.dial = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("should not dial")
	}
	SetTransport(d)
	cli := NewHTTPClient(time.Second)

	// Cyclic container rejected before json.Marshal / dial.
	cyc := map[string]any{}
	cyc["self"] = cyc
	_, err := cli.Request("POST", "http://192.0.2.1/api", nil, cyc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cyclic")

	// Exponential DAG body rejected before json.Marshal OOM.
	dag := []any{"0123456789abcdef"}
	for range 21 {
		dag = []any{dag, dag}
	}
	_, err = cli.Request("POST", "http://192.0.2.1/api", nil, dag)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds max size")

	// HTML-escaping expansion bomb (`<` -> `\u003c`) rejected before json.Marshal.
	_, err = cli.Request("POST", "http://192.0.2.1/api", nil, map[string]any{"s": strings.Repeat("<", 4<<20)})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds max size")

	// Oversized string body rejected.
	_, err = cli.Request("POST", "http://192.0.2.1/api", nil, strings.Repeat("a", maxHTTPRequestBodyBytes+1))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds max size")
}
