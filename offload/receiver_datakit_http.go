// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package offload offload data to other data sinks
package offload

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/avast/retry-go"
)

const DKRcv = "datakit-http"

func sendReq(req *http.Request, cli *http.Client) (resp *http.Response, err error) {
	attempt := req
	if err := retry.Do(
		func() error {
			if attempt == nil {
				attempt = req.Clone(req.Context())
				if req.Body != nil && req.Body != http.NoBody {
					if req.GetBody == nil {
						return retry.Unrecoverable(fmt.Errorf("cannot replay request body"))
					}
					attempt.Body, err = req.GetBody()
					if err != nil {
						return retry.Unrecoverable(err)
					}
				}
			}
			resp, err = cli.Do(attempt)
			attempt = nil
			if err != nil {
				return err
			}
			if resp.StatusCode/100 == 5 { // server-side error
				drainAndClose(resp.Body)
				return fmt.Errorf("doSendReq: %s", resp.Status)
			}
			return nil
		},

		retry.Attempts(4),
		retry.Delay(time.Second*1),
		retry.OnRetry(func(n uint, err error) {
			l.Warnf("on %dth retry, error: %s", n, err)
		}),
	); err != nil {
		return nil, err
	}

	return resp, nil
}

const maxDrainBodyBytes = 1 << 20

func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxDrainBodyBytes))
	_ = body.Close()
}

type DKRecver struct {
	httpCli *http.Client

	Addresses []string
	AddrMap   []map[point.Category]string

	sync.Mutex
}

func NewDKRecver(addresses []string) (*DKRecver, error) {
	receiver := &DKRecver{
		httpCli: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return fmt.Errorf("stopped after 10 redirects")
				}
				if req == nil || req.URL == nil {
					return fmt.Errorf("invalid redirect target")
				}
				if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
					return fmt.Errorf("unsupported redirect scheme: %s", req.URL.Scheme)
				}
				return nil
			},
			Transport: &http.Transport{
				DialContext: (&net.Dialer{
					Timeout:   time.Second * 30,
					KeepAlive: time.Second * 90,
				}).DialContext,
				MaxIdleConns:          100,
				MaxIdleConnsPerHost:   64,
				MaxConnsPerHost:       64,
				IdleConnTimeout:       time.Second * 90,
				TLSHandshakeTimeout:   time.Second * 10,
				ExpectContinueTimeout: time.Second,
			},
		},
	}

	receiver.Addresses = append([]string{}, addresses...)
	receiver.AddrMap = make([]map[point.Category]string, len(addresses))

	allCat := point.AllCategories()

	for i, addr := range addresses {
		u, err := url.Parse(addr)
		if err != nil {
			return nil, fmt.Errorf("parse url '%s' failed: %w", addr, err)
		}
		receiver.AddrMap[i] = map[point.Category]string{}
		for _, cat := range allCat {
			receiver.AddrMap[i][cat] = fmt.Sprintf("%s://%s%s",
				u.Scheme, u.Host, cat.URL())
		}
	}

	return receiver, nil
}

const batchSize = 128

func (receiver *DKRecver) Send(s uint64, cat point.Category, data []*point.Point) error {
	if len(data) == 0 {
		return nil
	}

	if len(receiver.AddrMap) == 0 {
		return fmt.Errorf("no server address")
	}
	i := s % uint64(len(receiver.AddrMap))
	addr := receiver.AddrMap[i][cat]

	enc := point.GetEncoder(point.WithEncEncoding(point.LineProtocol),
		point.WithEncBatchSize(batchSize))
	defer point.PutEncoder(enc)

	dataList, err := enc.Encode(data)
	if err != nil {
		return err
	}

	if len(dataList) == 0 {
		return nil
	}

	for _, d := range dataList {
		buffer := bytes.NewReader(d)
		req, err := http.NewRequest("POST", addr, buffer)
		if err != nil {
			return err
		}

		resp, err := sendReq(req, receiver.httpCli)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			r := make([]byte, 256)
			n, _ := io.ReadFull(resp.Body, r)
			drainAndClose(resp.Body)
			return fmt.Errorf("lastErrPostURL, http status code: %d, body: %s", resp.StatusCode, string(r[:n]))
		}
		drainAndClose(resp.Body)
	}

	return nil
}
