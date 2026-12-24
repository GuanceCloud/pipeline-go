// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package refertable

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckUrl(t *testing.T) {
	cases := []struct {
		url    string
		scheme string
		fail   bool
	}{
		{
			url:    "ht\tp//localss(",
			scheme: "http",
			fail:   true,
		},
		{
			url:    "httpS://localss(",
			scheme: "https",
			fail:   true,
		},
		{
			url:    "https://localhost/aa?a",
			scheme: "https",
		},
		{
			url:    "http://localhost/aa?a",
			scheme: "http",
		},
		{
			url:    "oss://localhost/aa?a",
			scheme: "oss",
			fail:   true,
		},
	}

	for _, v := range cases {
		scheme, err := checkURL(v.url)
		if err != nil {
			if !v.fail {
				t.Error(err)
			}
			continue
		}
		assert.Equal(t, v.scheme, scheme)
	}
}

func TestRunner(t *testing.T) {
	files := map[string]string{
		"a.json": testTableData,
	}
	server := newJSONDataServer(files)
	defer server.Close()

	url := server.URL

	ctx := context.Background()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	refT, err := NewReferTable(RefTbCfg{
		URL:      url + "?name=a.json",
		Interval: time.Second * 5,
	})
	if err != nil {
		t.Fatal(err)
	}

	ok := refT.InitFinished(time.Second)
	if ok {
		t.Fatal("should not be done")
	}

	go refT.PullWorker(ctx)

	ok = refT.InitFinished(time.Second)
	if !ok {
		t.Fatal("init not finishd")
	}

	tables := refT.Tables()
	if tables == nil {
		t.Fatal("refT == nil")
	}

	v, ok := tables.Query("table1", []string{"key1"}, []any{"a"}, nil)
	if !ok || len(v) == 0 {
		t.Error("!ok")
	}

	stats := tables.Stats()
	assert.Equal(t, stats.Name[0], "table1")
	assert.Equal(t, stats.Name[1], "table2")
	assert.Equal(t, stats.Row[0], 3)
	assert.Equal(t, stats.Row[1], 2)
}

func newJSONDataServer(files map[string]string) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
			default:
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			name := r.FormValue("name")
			data := files[name]
			_, _ = w.Write([]byte(data))
			w.WriteHeader(http.StatusOK)
		},
	))
	return server
}

func TestDoRequestWithRetry_NoGlobalMutationBodyResetAndStatusError(t *testing.T) {
	t.Run("concurrent_default_config_no_race_or_mutation", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		defer srv.Close()

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 20; j++ {
					resp, err := DoRequestWithRetry(context.Background(), http.MethodGet, srv.URL, nil, nil, &DefaultRetryConfig, nil)
					if err == nil && resp != nil {
						_ = resp.Body.Close()
					}
				}
			}()
		}
		wg.Wait()
		assert.Nil(t, DefaultRetryConfig.RetryCondition)
	})

	t.Run("nil_retry_config", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		resp, err := DoRequestWithRetry(context.Background(), http.MethodGet, srv.URL, nil, nil, nil, nil)
		require.NoError(t, err)
		_ = resp.Body.Close()
	})

	t.Run("retry_preserves_request_body", func(t *testing.T) {
		var attempts atomic.Int32
		var bodies []string
		var mu sync.Mutex

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies = append(bodies, string(b))
			mu.Unlock()
			if attempts.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(b)
		}))
		defer srv.Close()

		cfg := RetryConfig{
			MaxRetry:     2,
			InitialDelay: time.Millisecond,
			MaxDelay:     5 * time.Millisecond,
		}
		resp, err := DoRequestWithRetry(context.Background(), http.MethodPost, srv.URL, []byte(`{"payload":1}`), nil, &cfg, nil)
		require.NoError(t, err)
		defer resp.Body.Close()

		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, `{"payload":1}`, string(got))
		assert.Equal(t, []string{`{"payload":1}`, `{"payload":1}`}, bodies)
	})

	t.Run("final_5xx_error_does_not_wrap_nil", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		cfg := RetryConfig{
			MaxRetry:     1,
			InitialDelay: time.Millisecond,
			MaxDelay:     5 * time.Millisecond,
		}
		resp, err := DoRequestWithRetry(context.Background(), http.MethodGet, srv.URL, nil, nil, &cfg, nil)
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.False(t, strings.Contains(err.Error(), "<nil>"), "unexpected nil wrap: %v", err)
		assert.Contains(t, err.Error(), "429")
	})
}

func TestReferTable_InvalidSchemeAndNonPositiveWaitTime(t *testing.T) {
	ref, err := NewReferTable(RefTbCfg{
		URL:           "ftp://example.com/data.json",
		UseSQLite:     true,
		SQLiteMemMode: true,
	})
	assert.Nil(t, ref)
	assert.Error(t, err)

	ref, err = NewReferTable(RefTbCfg{
		URL: "http://127.0.0.1:1/data.json",
	})
	require.NoError(t, err)
	defer ref.Close()

	assert.NotPanics(t, func() {
		assert.False(t, ref.InitFinished(0))
		assert.False(t, ref.InitFinished(-time.Second))
	})

	close(ref.initFinished)
	assert.True(t, ref.InitFinished(0))
	assert.True(t, ref.InitFinished(-time.Second))
}
