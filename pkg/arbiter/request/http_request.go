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
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp"
)

const (
	defaultHTTPTimeout      = 2 * time.Minute
	maxHTTPRedirects        = 10
	maxHTTPRequestBodyBytes = 16 << 20 // 16 MiB
	maxHTTPBodyDepth        = 512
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
		if len(val) > maxHTTPRequestBodyBytes {
			return nil, fmt.Errorf("request body exceeds max size %d bytes", maxHTTPRequestBodyBytes)
		}
		return strings.NewReader(val), nil
	case []any, map[string]any:
		if err := validateBodyContainer(val, maxHTTPRequestBodyBytes); err != nil {
			return nil, err
		}
		b, err := json.Marshal(val)
		if err != nil {
			return nil, err
		}
		if len(b) > maxHTTPRequestBodyBytes {
			return nil, fmt.Errorf("request body exceeds max size %d bytes", maxHTTPRequestBodyBytes)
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

type bodyContainerKey struct {
	ptr    uintptr
	length int
	isMap  bool
}

func validateBodyContainer(v any, maxBytes int) error {
	inStack := make(map[bodyContainerKey]bool, 4)
	memo := make(map[bodyContainerKey]int, 4)
	est := 0
	return validateBodyContainerRec(v, 0, maxBytes, &est, inStack, memo)
}

func bodyJSONStringLenBounded(s string, limit int) int {
	if len(s)+2 > limit {
		return limit + 1
	}
	total := 2
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b < 0x7f && b != '"' && b != '\\' && b != '<' && b != '>' && b != '&' {
				total++
			} else {
				switch b {
				case '"', '\\', '\b', '\f', '\n', '\r', '\t':
					total += 2
				default:
					total += 6
				}
			}
			i++
		} else {
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				total += 3
			} else if r == '\u2028' || r == '\u2029' {
				total += 6
			} else {
				total += size
			}
			i += size
		}
		if total > limit {
			return limit + 1
		}
	}
	return total
}

func bodyInt64Len(n int64) int {
	if n == 0 {
		return 1
	}
	sign := 0
	var u uint64
	if n < 0 {
		sign = 1
		u = uint64(-n)
	} else {
		u = uint64(n)
	}
	digits := 0
	for u > 0 {
		u /= 10
		digits++
	}
	return sign + digits
}

func validateBodyContainerRec(v any, depth, maxBytes int, est *int, inStack map[bodyContainerKey]bool, memo map[bodyContainerKey]int) error {
	switch x := v.(type) {
	case nil:
		*est += 4
	case bool:
		if x {
			*est += 4
		} else {
			*est += 5
		}
	case int:
		*est += bodyInt64Len(int64(x))
	case int64:
		*est += bodyInt64Len(x)
	case float64:
		var buf [32]byte
		*est += len(strconv.AppendFloat(buf[:0], x, 'g', -1, 64))
	case string:
		rem := maxBytes - *est
		delta := bodyJSONStringLenBounded(x, rem)
		if delta > rem {
			return fmt.Errorf("request body exceeds max size %d bytes", maxBytes)
		}
		*est += delta
	case []any:
		if len(x) == 0 {
			*est += 2
			break
		}
		if depth >= maxHTTPBodyDepth {
			return fmt.Errorf("request body exceeds max nesting depth %d", maxHTTPBodyDepth)
		}
		key := bodyContainerKey{ptr: reflect.ValueOf(x).Pointer(), length: len(x), isMap: false}
		if key.ptr != 0 {
			if inStack[key] {
				return errors.New("request body contains cyclic container")
			}
			if cached, ok := memo[key]; ok {
				if cached > maxBytes-*est {
					return fmt.Errorf("request body exceeds max size %d bytes", maxBytes)
				}
				*est += cached
				return nil
			}
			inStack[key] = true
			defer delete(inStack, key)
		}
		startEst := *est
		if 2+len(x) > maxBytes-*est {
			return fmt.Errorf("request body exceeds max size %d bytes", maxBytes)
		}
		*est += 2 + len(x)
		for _, elem := range x {
			if err := validateBodyContainerRec(elem, depth+1, maxBytes, est, inStack, memo); err != nil {
				return err
			}
		}
		if key.ptr != 0 {
			memo[key] = *est - startEst
		}
	case map[string]any:
		if len(x) == 0 {
			*est += 2
			break
		}
		if depth >= maxHTTPBodyDepth {
			return fmt.Errorf("request body exceeds max nesting depth %d", maxHTTPBodyDepth)
		}
		key := bodyContainerKey{ptr: reflect.ValueOf(x).Pointer(), isMap: true}
		if key.ptr != 0 {
			if inStack[key] {
				return errors.New("request body contains cyclic container")
			}
			if cached, ok := memo[key]; ok {
				if cached > maxBytes-*est {
					return fmt.Errorf("request body exceeds max size %d bytes", maxBytes)
				}
				*est += cached
				return nil
			}
			inStack[key] = true
			defer delete(inStack, key)
		}
		startEst := *est
		if 2+len(x)*2 > maxBytes-*est {
			return fmt.Errorf("request body exceeds max size %d bytes", maxBytes)
		}
		*est += 2 + len(x)*2
		for k, elem := range x {
			rem := maxBytes - *est
			kLen := bodyJSONStringLenBounded(k, rem)
			if kLen > rem {
				return fmt.Errorf("request body exceeds max size %d bytes", maxBytes)
			}
			*est += kLen
			if err := validateBodyContainerRec(elem, depth+1, maxBytes, est, inStack, memo); err != nil {
				return err
			}
		}
		if key.ptr != 0 {
			memo[key] = *est - startEst
		}
	}
	if *est > maxBytes {
		return fmt.Errorf("request body exceeds max size %d bytes", maxBytes)
	}
	return nil
}
