// Package arbiterhttp provides the HTTP transports and response limits used by arbiter.
package arbiterhttp

import (
	"errors"
	"io"
	"net"
	"net/http"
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
