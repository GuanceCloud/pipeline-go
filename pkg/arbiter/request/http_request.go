package request

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp"
)

const (
	defaultHTTPTimeout = 2 * time.Minute
	maxHTTPRedirects   = 10
)

var defaultTransport = &arbiterhttp.RequestTransport

func init() {
	SetTransport(nil)
}

func SetTransport(dialer *FilteringDialer) {
	tp := arbiterhttp.NewTransport()
	if dialer != nil {
		tp.DialContext = dialer.DialContext
	}
	if old := defaultTransport.Swap(tp); old != nil {
		old.CloseIdleConnections()
	}
}

func NewHTTPClient(timeout time.Duration) *HTTPClient {
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}

	return &HTTPClient{
		timeout: timeout,
	}
}

type HTTPCli interface {
	Request(method, url string, headers map[string]any, body any) (map[string]any, error)
}

type HTTPClient struct {
	timeout time.Duration
}

func validateRequestURL(u *url.URL) error {
	if u == nil {
		return errors.New("request URL is nil")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("unsupported URL scheme %q: only http and https are allowed", u.Scheme)
	}
	if u.Hostname() == "" {
		return errors.New("request URL missing host")
	}
	return nil
}

func (c *HTTPClient) Request(method, rawURL string, headers map[string]any, body any) (map[string]any, error) {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if err := validateRequestURL(parsedURL); err != nil {
		return nil, err
	}

	reader, err := buildBody(body)
	if err != nil {
		return nil, err
	}

	timeout := defaultHTTPTimeout
	if c != nil && c.timeout > 0 {
		timeout = c.timeout
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, err
	}
	if err := validateRequestURL(req.URL); err != nil {
		return nil, err
	}

	for k, v := range headers {
		if v, ok := v.(string); ok {
			req.Header.Set(k, v)
		}
	}

	tp := defaultTransport.Load()
	if tp == nil {
		tp = arbiterhttp.NewTransport()
		defer tp.CloseIdleConnections()
	}

	client := &http.Client{
		Transport: tp,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxHTTPRedirects {
				return fmt.Errorf("stopped after %d redirects", maxHTTPRedirects)
			}
			if req == nil || req.URL == nil {
				return errors.New("redirect target URL is nil")
			}
			if err := validateRequestURL(req.URL); err != nil {
				return fmt.Errorf("redirect target rejected: %w", err)
			}
			arbiterhttp.StripSensitiveHeadersOnCrossOriginRedirect(req, via)
			return nil
		},
	}

	resp, err := client.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := arbiterhttp.ReadBody(resp.Body)
	if err != nil {
		return nil, err
	}

	hdrs := map[string]any{}
	for k, v := range resp.Header {
		hdrs[k] = strings.Join(v, ", ")
	}

	return map[string]any{
		"status_code": resp.StatusCode,
		"body":        string(respBody),
		"headers":     hdrs,
	}, nil
}

func buildBody(val any) (io.Reader, error) {
	switch val := val.(type) {
	case string:
		return strings.NewReader(val), nil
	case []any, map[string]any:
		b, err := json.Marshal(val)
		if err != nil {
			return nil, err
		}
		return bytes.NewReader(b), nil
	case float64:
		return strings.NewReader(strconv.FormatFloat(val, 'f', -1, 64)), nil
	case int64:
		return strings.NewReader(strconv.FormatInt(val, 10)), nil
	case bool:
		return strings.NewReader(strconv.FormatBool(val)), nil
	}
	return nil, nil
}
