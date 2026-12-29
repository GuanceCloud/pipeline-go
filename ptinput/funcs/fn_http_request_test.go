package funcs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp/testserver"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFilter(t *testing.T) {
	cases := []struct {
		url             string
		filterResult    bool
		disableInternal bool
		cidrs, hosts    []string
	}{
		{
			url:             "http://0.0.0.0/",
			filterResult:    true,
			disableInternal: true,
			cidrs:           nil,
		},
		{
			url:             "http://localhost/",
			filterResult:    true,
			disableInternal: true,
			cidrs:           nil,
		},
		{
			url:             "http://127.0.1.1/",
			filterResult:    true,
			disableInternal: true,
			cidrs:           nil,
		},
		{
			url:             "http://1.0.0.1/",
			filterResult:    false,
			disableInternal: true,
			cidrs:           nil,
		},
		{
			url:             "http://1.0.0.1:1234/",
			filterResult:    false,
			disableInternal: true,
			cidrs:           nil,
		},
		{
			url:             "http://[::]:1234/",
			filterResult:    false,
			disableInternal: false,
			cidrs:           nil,
		},
		{
			url:             "http://[::]:1234/",
			filterResult:    true,
			disableInternal: true,
			cidrs:           nil,
		},
		{
			url:             "http://[::]/",
			filterResult:    true,
			disableInternal: true,
			cidrs:           nil,
		},
		{
			url:             "http://1.0.0.1",
			filterResult:    false,
			disableInternal: true,
			cidrs:           []string{"1.0.0.0/16"},
		},
		{
			url:             "http://10.0.0.1",
			filterResult:    true,
			disableInternal: true,
			cidrs:           nil,
		},
		{
			url:             "http://192.168.0.1",
			filterResult:    true,
			disableInternal: true,
			cidrs:           nil,
		},
		{
			url:             "http://10.0.0.1",
			filterResult:    false,
			disableInternal: false,
			cidrs:           nil,
		},
		{
			url:             "http://10.0.0.1",
			filterResult:    false,
			disableInternal: false,
			cidrs:           []string{"10.0.0.1/16"},
		},
		{
			url:             "file://ccc/",
			filterResult:    true,
			disableInternal: true,
			cidrs:           nil,
		},
		{
			url:             "https://guance.com",
			filterResult:    false,
			disableInternal: true,
			cidrs:           nil,
		},
		{
			url:          "https://guance.com",
			hosts:        []string{"guance.com"},
			filterResult: false,
		},
		{
			url:          "https://guance.com",
			hosts:        []string{"guancez.com"},
			filterResult: true,
		},
		{
			url:             "https://127.0.0.1",
			hosts:           []string{"127.0.0.1"},
			filterResult:    false,
			disableInternal: true,
		},
		{
			url:             "https://127.0.0.1",
			cidrs:           []string{"127.0.0.1/32"},
			filterResult:    false,
			disableInternal: true,
		},
	}

	for i, c := range cases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			r := filterURLWithLookup(
				c.url, c.disableInternal, c.cidrs, c.hosts, func(host string) ([]net.IP, error) {
					switch host {
					case "guance.com":
						return []net.IP{net.ParseIP("192.0.2.1")}, nil
					case "localhost":
						return []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}, nil
					}
					if ip := net.ParseIP(host); ip != nil {
						return []net.IP{ip}, nil
					}
					return nil, fmt.Errorf("unexpected host %q", host)
				},
			)
			if r != c.filterResult {
				assert.Equal(t, c.filterResult, r)
			}
		})
	}
}

func TestBuildBody(t *testing.T) {
	cases := []struct {
		val    any
		result string
	}{
		{
			val:    float64(123.1),
			result: "123.1",
		},
		{
			val:    int64(123),
			result: "123",
		},
		{
			val:    true,
			result: "true",
		},
		{
			val:    false,
			result: "false",
		},
		{
			val:    "abc",
			result: "abc",
		},
		{
			val:    []any{1, 2, 3},
			result: "[1,2,3]",
		},
		{
			val:    map[string]any{"a": 1, "b": 2},
			result: `{"a":1,"b":2}`,
		},
		{
			val:    nil,
			result: "",
		},
	}

	for i, c := range cases {
		t.Run(fmt.Sprintf("index_%d", i), func(t *testing.T) {
			var buf []byte
			if b := buildBody(c.val); b != nil {
				var err error
				buf, err = io.ReadAll(b)
				if err != nil && !errors.Is(err, io.EOF) {
					t.Error(err)
				}
			}
			assert.Equal(t, c.result, string(buf))
		})
	}
}

func TestHTTPRequest(t *testing.T) {
	url := strconv.Quote(httpTestServer(t, http.HandlerFunc(serveTestResponse)) + "/testResp")

	cases := []struct {
		name, pl, in string
		expected     interface{}
		absent       []string
		fail         bool
		outkey       string
	}{
		{
			name: "test_post",
			pl: fmt.Sprintf(`
			resp = http_request("POST", %s, {"extraHeader": "1",
			"extraHeader": "1"}, {"a": "1"})
			add_key(abc, resp["body"])
			`, url),
			in:       `[]`,
			outkey:   "abc",
			expected: `{"a":"1"}`,
		},
		{
			name: "test_file",
			pl: `
			resp = http_request("POST", "file:///etc/", {"extraHeader": "1", 
			"extraHeader": "1"}, {"a": "1"})
			add_key(abc, resp)
			`,
			in:       `[]`,
			outkey:   "abc",
			expected: nil,
		},
		{
			name: "test_put",
			pl: fmt.Sprintf(`
			resp = http_request("put", %s, {"extraHeader": "1",
			"extraHeader": "1"}, {"a": "1"})
			add_key(abc, resp["body"])
			`, url),
			in:       `[]`,
			outkey:   "abc",
			expected: `{"a":"1"}`,
		},
		{
			name: "legacy_required_args_only",
			pl: fmt.Sprintf(`
			resp = http_request("GET", %s)
			add_key(status_code, resp["status_code"])
			`, url),
			in:       `[]`,
			outkey:   "status_code",
			expected: int64(200),
		},
		{
			name: "test_prefix",
			pl: fmt.Sprintf(`
			resp = http_request("POST", %s, {"extraHeader": "1",
			"extraHeader": "1"}, {"a": "1"}, "hr_")
			add_key(abc, resp["hr_body"])
			if resp["body"] != nil {
				add_key(unexpected_unprefixed_key, true)
			}
			`, url),
			in:       `[]`,
			outkey:   "abc",
			expected: `{"a":"1"}`,
			absent:   []string{"unexpected_unprefixed_key"},
		},
		{
			name: "test_prefix_status_code",
			pl: fmt.Sprintf(`
			resp = http_request("GET", %s, {"extraHeader": "1",
			"extraHeader": "1"}, nil, "hr_")
			add_key(abc, resp["hr_status_code"])
			`, url),
			in:       `[]`,
			outkey:   "abc",
			expected: int64(200),
		},
		{
			name: "test_prefix_variable",
			pl: fmt.Sprintf(`
			p = "hr_"
			resp = http_request("POST", %s, {"extraHeader": "1",
			"extraHeader": "1"}, {"a": "1"}, p)
			add_key(abc, resp["hr_body"])
			`, url),
			in:       `[]`,
			outkey:   "abc",
			expected: `{"a":"1"}`,
		},
		{
			name: "test_named_prefix_skips_optional_args",
			pl: fmt.Sprintf(`
			resp = http_request("GET", %s, prefix="hr_")
			add_key(abc, resp["hr_body"])
			if resp["body"] != nil {
				add_key(unexpected_unprefixed_key, true)
			}
			`, url),
			in:       `[]`,
			outkey:   "abc",
			expected: `{"a":"hello"}`,
			absent:   []string{"unexpected_unprefixed_key"},
		},
		{
			name: "invalid prefix type",
			pl: fmt.Sprintf(`
			resp = http_request("POST", %s, {"extraHeader": "1",
			"extraHeader": "1"}, {"a": "1"}, 123)
			`, url),
			in:   `[]`,
			fail: true,
		},
		{
			name: "invalid prefix type variable",
			pl: fmt.Sprintf(`
			p = 123
			resp = http_request("POST", %s, {"extraHeader": "1",
			"extraHeader": "1"}, {"a": "1"}, p)
			`, url),
			in:   `[]`,
			fail: true,
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner, err := NewTestingRunner(tc.pl)
			if err != nil {
				if !tc.fail {
					t.Fatalf("[%d] unexpected compile error: %s", idx, err)
				}
				return
			}
			pt := ptinput.NewPlPt(
				point.Logging, "test", nil, map[string]any{"message": tc.in}, time.Now())
			errR := runScript(runner, pt)

			if errR != nil {
				if !tc.fail {
					t.Fatalf("[%d] unexpected runtime error: %s", idx, errR)
				}
				return
			}
			if tc.fail {
				t.Fatal("expected an error, got nil")
			}

			v, _, _ := pt.Get(tc.outkey)
			// tu.Equals(t, nil, err)
			assert.Equal(t, tc.expected, v)
			for _, k := range tc.absent {
				_, _, err := pt.Get(k)
				assert.Error(t, err, "key %q indicates an unprefixed result entry was generated", k)
			}

			t.Logf("[%d] PASS", idx)
		})
	}
}

func httpTestServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	old := defaultTransport
	tr := old.(*http.Transport).Clone()
	defaultTransport = tr
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		defaultTransport = old
	})
	return testserver.Serve(t, tr, handler)
}

func serveTestResponse(w http.ResponseWriter, r *http.Request) {
	headers := r.Header

	var respData []byte
	var err error
	if headers.Get("extraHeader1") != "" && headers.Get("extraHeader2") != "" {
		responseData := map[string]string{"a": "hello world"}
		respData, err = json.Marshal(responseData)
		if err != nil {
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		}
	} else {
		switch r.Method {
		case http.MethodGet:
			responseData := map[string]string{"a": "hello"}
			respData, err = json.Marshal(responseData)
			if err != nil {
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			}
		default:
			d, _ := io.ReadAll(r.Body)
			respData = d
		}
	}

	_, _ = w.Write(respData)
}

type testCtxSignal struct {
	ctx context.Context
}

func (s testCtxSignal) ExitSignal() bool {
	return s.ctx != nil && s.ctx.Err() != nil
}

func TestHTTPRequestHardening(t *testing.T) {
	t.Run("status_code_is_int64_in_script", func(t *testing.T) {
		srv := httpTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("created"))
		}))

		runner, err := NewTestingRunner(fmt.Sprintf(`
			resp = http_request("GET", %q)
			if resp["status_code"] == 201 {
				add_key(matched, true)
			}
		`, srv))
		require.NoError(t, err)

		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": ""}, time.Now())
		require.Nil(t, runScript(runner, pt))
		v, _, err := pt.Get("matched")
		require.NoError(t, err)
		assert.Equal(t, true, v)
	})

	t.Run("redirect_ssrf_blocked", func(t *testing.T) {
		old := gNetFilterPolicy.Load()
		defer gNetFilterPolicy.Store(old)

		var redirectHit, secretHit atomic.Bool
		// Both hosts reach the same in-memory server if the redirect is followed.
		ReplaceNetFilter(true, nil, []string{"127.0.0.1"})
		redirectURL := httpTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/secret" {
				secretHit.Store(true)
				_, _ = w.Write([]byte("secret"))
				return
			}
			redirectHit.Store(true)
			http.Redirect(w, r, "http://localhost/secret", http.StatusFound)
		}))

		runner, err := NewTestingRunner(fmt.Sprintf(`
			resp = http_request("GET", %q)
			add_key(res, resp)
		`, redirectURL))
		require.NoError(t, err)

		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": ""}, time.Now())
		require.Nil(t, runScript(runner, pt))
		v, _, err := pt.Get("res")
		require.NoError(t, err)
		assert.Nil(t, v)
		assert.True(t, redirectHit.Load(), "initial request should reach redirect handler")
		assert.False(t, secretHit.Load(), "blocked redirect target should never be requested")
	})

	t.Run("response_body_capped", func(t *testing.T) {
		payload := bytes.Repeat([]byte("a"), int(defaultMaxHTTPRespBodySize)+4096)
		srv := httpTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))

		runner, err := NewTestingRunner(fmt.Sprintf(`
			resp = http_request("GET", %q)
			add_key(body_len, len(resp["body"]))
		`, srv))
		require.NoError(t, err)

		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": ""}, time.Now())
		require.Nil(t, runScript(runner, pt))
		v, _, err := pt.Get("body_len")
		require.NoError(t, err)
		assert.Equal(t, defaultMaxHTTPRespBodySize, v)
	})

	t.Run("signal_cancels_slow_request", func(t *testing.T) {
		unblock := make(chan struct{})
		srv := httpTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
		}))
		defer close(unblock)

		runner, err := NewTestingRunner(fmt.Sprintf(`
			resp = http_request("GET", %q)
			add_key(res, resp)
		`, srv))
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()

		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": ""}, time.Now())
		start := time.Now()
		errR := runner.Run(pt, testCtxSignal{ctx: ctx})
		elapsed := time.Since(start)
		require.Nil(t, errR)
		assert.Less(t, elapsed, time.Second, "request did not cancel promptly on signal")

		// Script stops on signal exit before running subsequent statements, so res is never set to a response.
		v, _, _ := pt.Get("res")
		assert.Nil(t, v)
	})

	t.Run("request_context_signal_fast_path_skips_polling_ticker", func(t *testing.T) {
		unblock := make(chan struct{})
		srv := httpTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
		}))
		defer close(unblock)

		runner, err := NewTestingRunner(fmt.Sprintf(`
			resp = http_request("GET", %q)
			add_key(res, resp)
		`, srv))
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Millisecond)
		defer cancel()

		countingSig := &countingReqCtxSignal{ContextSignal: vm.NewContextSignal(ctx)}
		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": ""}, time.Now())
		start := time.Now()
		require.Nil(t, runner.Run(pt, countingSig))
		assert.Less(t, time.Since(start), time.Second)

		// Under the RequestContextSignal fast path, no 10ms ticker goroutine polls
		// ExitSignal() while blocked in HTTP I/O; only the synchronous runtime
		// checks before/after the call execute.
		assert.True(t, countingSig.reqCtxCalls.Load() >= 1, "expected RequestContext() fast path to be used")
		v, _, _ := pt.Get("res")
		assert.Nil(t, v)
	})

	t.Run("embedded_context_with_separate_timeout_stays_on_fallback", func(t *testing.T) {
		unblock := make(chan struct{})
		srv := httpTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
		}))
		defer close(unblock)

		runner, err := NewTestingRunner(fmt.Sprintf(`
			resp = http_request("GET", %q)
			add_key(res, resp)
		`, srv))
		require.NoError(t, err)

		// Mirrors DataKit's pipelineTimeoutSignal: embeds a never-cancelled parent
		// context.Context while enforcing an independent wall-clock record timeout.
		sig := &embeddedCtxTimeoutSignal{
			Context: context.Background(),
			started: time.Now(),
			timeout: 35 * time.Millisecond,
		}
		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": ""}, time.Now())
		start := time.Now()
		require.Nil(t, runner.Run(pt, sig))
		assert.Less(t, time.Since(start), time.Second, "embedded timeout must still cancel blocked HTTP request")
		v, _, _ := pt.Get("res")
		assert.Nil(t, v)
	})

	t.Run("fallback_polling_goroutine_joins_before_reset_no_race", func(t *testing.T) {
		srv := httpTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))

		runner, err := NewTestingRunner(fmt.Sprintf(`
			resp = http_request("GET", %q)
			add_key(code, resp["status_code"])
		`, srv))
		require.NoError(t, err)

		// Non-atomic reusable signal mutated by Reset() right after Run returns.
		// Without synchronized goroutine shutdown in httpRequestContext cleanup,
		// go test -race catches a concurrent read/write race here.
		reusable := &nonAtomicReusableSignal{}
		for i := 0; i < 20; i++ {
			reusable.Reset(time.Now().Add(time.Hour))
			pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": ""}, time.Now())
			require.Nil(t, runner.Run(pt, reusable))
			v, _, err := pt.Get("code")
			require.NoError(t, err)
			assert.Equal(t, int64(200), v)
		}
	})

	t.Run("cancelled_context_short_circuits_url_filter_lookup", func(t *testing.T) {
		old := gNetFilterPolicy.Load()
		defer gNetFilterPolicy.Store(old)
		ReplaceNetFilter(true, nil, nil)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		assert.True(t, requestURLBlockedCtx(ctx, "https://example.invalid/path"))
	})

	t.Run("http_transport_timeout_does_not_trip_external_signal", func(t *testing.T) {
		old := defaultTransport
		defaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, context.DeadlineExceeded
		})
		t.Cleanup(func() { defaultTransport = old })

		runner, err := NewTestingRunner(`
			resp = http_request("GET", "http://127.0.0.1/timeout")
			add_key(after_http, true)
			add_key(resp_is_nil, resp == nil)
		`)
		require.NoError(t, err)

		sig := vm.NewContextSignal(context.Background())
		pt := ptinput.NewPlPt(point.Logging, "test", nil, map[string]any{"message": ""}, time.Now())
		require.Nil(t, runner.Run(pt, sig))
		assert.False(t, sig.ExitSignal())
		v, _, err := pt.Get("after_http")
		require.NoError(t, err)
		assert.Equal(t, true, v, "HTTP transport timeout must return nil to script without aborting as external Signal")
		v2, _, err := pt.Get("resp_is_nil")
		require.NoError(t, err)
		assert.Equal(t, true, v2)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type countingReqCtxSignal struct {
	vm.ContextSignal
	reqCtxCalls atomic.Int32
}

func (s *countingReqCtxSignal) RequestContext() (context.Context, context.CancelFunc) {
	s.reqCtxCalls.Add(1)
	return s.ContextSignal.RequestContext()
}

type embeddedCtxTimeoutSignal struct {
	context.Context
	started time.Time
	timeout time.Duration
}

func (s *embeddedCtxTimeoutSignal) ExitSignal() bool {
	return s.Context.Err() != nil || time.Since(s.started) >= s.timeout
}

type nonAtomicReusableSignal struct {
	deadline time.Time
	checks   int
}

func (s *nonAtomicReusableSignal) Reset(deadline time.Time) {
	s.deadline = deadline
	s.checks = 0
}

func (s *nonAtomicReusableSignal) ExitSignal() bool {
	s.checks++
	return time.Now().After(s.deadline)
}
