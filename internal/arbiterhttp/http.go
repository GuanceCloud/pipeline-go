// Package arbiterhttp provides the HTTP transports and response limits used by arbiter.
package arbiterhttp

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

var (
	DQL              = &http.Client{Transport: NewTransport(), Timeout: 5 * time.Minute}
	DFFunc           = &http.Client{Transport: NewTransport(), Timeout: 5 * time.Minute}
	RequestTransport atomic.Pointer[http.Transport]
)

func NewTransport() *http.Transport {
	return &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

const maxSize = 10 << 20

func ReadBody(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxSize+1))
	if len(body) > maxSize {
		return nil, errors.New("response body exceeds 10 MiB")
	}
	return body, err
}

func canonicalPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

// SameOrigin reports whether two URLs share scheme, hostname, and effective port.
func SameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		canonicalPort(a) == canonicalPort(b)
}

// StripSensitiveHeadersOnCrossOriginRedirect removes credential headers when any
// redirect hop in via has a different origin (including subdomains, port changes,
// scheme downgrades, or cross-origin bounce-backs).
func StripSensitiveHeadersOnCrossOriginRedirect(req *http.Request, via []*http.Request) {
	if req == nil {
		return
	}
	for _, prev := range via {
		if prev == nil || !SameOrigin(prev.URL, req.URL) {
			req.Header.Del("Authorization")
			req.Header.Del("Proxy-Authorization")
			req.Header.Del("Cookie")
			req.Header.Del("Cookie2")
			return
		}
	}
}
