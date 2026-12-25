package request

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp"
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
	if timeout == 0 {
		timeout = time.Minute * 2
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

func (c *HTTPClient) Request(method, url string, headers map[string]any, body any) (map[string]any, error) {
	reader, err := buildBody(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		return nil, err
	}

	for k, v := range headers {
		if v, ok := v.(string); ok {
			req.Header.Set(k, v)
		}
	}

	client := &http.Client{
		Transport: defaultTransport.Load(),
		Timeout:   c.timeout,
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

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
