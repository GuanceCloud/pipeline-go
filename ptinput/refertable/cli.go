// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package refertable

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"time"
)

var DefaultRetryConfig = RetryConfig{
	MaxRetry:       3,
	InitialDelay:   time.Second,
	MaxDelay:       time.Second * 15,
	RetryCondition: nil,
}

type RetryConfig struct {
	MaxRetry       int                                       // 最大重试次数
	InitialDelay   time.Duration                             // 初始重试间隔
	MaxDelay       time.Duration                             // 最大重试间隔
	RetryCondition func(err error, resp *http.Response) bool // 自定义重试条件
}

func DoRequestWithRetry(
	ctx context.Context,
	method string,
	url string,
	body []byte,
	headers map[string]string,
	retryConfig *RetryConfig,
	transport *http.Transport,
) (*http.Response, error) {
	client := &http.Client{
		Timeout: time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			if req == nil || req.URL == nil {
				return fmt.Errorf("invalid redirect target")
			}
			if _, err := checkURL(req.URL.String()); err != nil {
				return fmt.Errorf("redirect target rejected: %w", err)
			}
			return nil
		},
	}
	if transport != nil {
		client.Transport = transport
	}

	cfg := DefaultRetryConfig
	if retryConfig != nil {
		cfg = *retryConfig
	}
	if cfg.MaxRetry < 0 {
		cfg.MaxRetry = 0
	}
	if cfg.RetryCondition == nil {
		cfg.RetryCondition = func(err error, resp *http.Response) bool {
			if err != nil {
				return true
			}
			// HTTP状态码：5xx（服务器错误）、429（限流）、408（请求超时）
			return resp.StatusCode >= 500 || resp.StatusCode == 429 || resp.StatusCode == 408
		}
	}

	var baseBody io.Reader
	if len(body) > 0 {
		baseBody = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, baseBody)
	if err != nil {
		return nil, fmt.Errorf("create request failed: %w", err)
	}

	for k, v := range headers {
		req.Header.Set(k, v)
	}

	// 5. 初始化指数退避延迟
	delay := cfg.InitialDelay

	// 6. 重试循环
	for attempt := 0; attempt <= cfg.MaxRetry; attempt++ {
		// 检查上下文是否取消/超时
		if ctx.Err() != nil {
			return nil, fmt.Errorf("request canceled or timed out: %w", ctx.Err())
		}

		// 发起请求（每次重试克隆请求并重置 body，避免 body 被消费）
		cloneReq := req.Clone(ctx)
		if len(body) > 0 {
			cloneReq.Body = io.NopCloser(bytes.NewReader(body))
			cloneReq.ContentLength = int64(len(body))
			cloneReq.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(body)), nil
			}
		}
		resp, err := client.Do(cloneReq)

		// 请求成功且无需重试，直接返回
		if err == nil && !cfg.RetryCondition(err, resp) {
			return resp, nil
		}

		var (
			statusCode int
			status     string
		)
		// 关闭响应体（避免内存/连接泄漏）
		if resp != nil {
			statusCode = resp.StatusCode
			status = resp.Status
			_ = resp.Body.Close()
		}

		// 最后一次重试失败，返回最终错误
		if attempt == cfg.MaxRetry {
			if err != nil {
				return nil, fmt.Errorf("the last retry failed: %w", err)
			}
			return nil, fmt.Errorf("the last retry failed: unexpected HTTP status %d (%s)", statusCode, status)
		}

		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		// 指数退避：延迟翻倍，不超过最大延迟
		delay *= 2
		if cfg.MaxDelay > 0 && delay > cfg.MaxDelay {
			delay = cfg.MaxDelay
		}
	}

	return nil, fmt.Errorf("failed to make request after %d attempts", cfg.MaxRetry)
}
