package funcs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

const defaultMaxHTTPRespBodySize int64 = 10 << 20 // 10 MiB

var (
	baseDialer = &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	defaultTransport http.RoundTripper = &http.Transport{
		DialContext:           policyDialContext,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
)

func isInternalIP(ip net.IP) bool {
	return ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified()
}

func normalizeFilterHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

func hostInWhitelist(host string, hostWhite []string) bool {
	norm := normalizeFilterHost(host)
	for _, allowed := range hostWhite {
		if norm == normalizeFilterHost(allowed) {
			return true
		}
	}
	return false
}

// policyDialContext enforces gNetFilterPolicy on the exact IP dialed,
// preventing DNS rebinding and dual-record SSRF bypasses.
func policyDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	policy := gNetFilterPolicy.Load()
	if policy == nil || (!policy.disableInternal && len(policy.cidrsWhitelist) == 0 && len(policy.hostWhitelist) == 0) {
		return baseDialer.DialContext(ctx, network, addr)
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}

	if hostInWhitelist(host, policy.hostWhitelist) {
		return baseDialer.DialContext(ctx, network, addr)
	}

	var ips []net.IP
	if parsed := net.ParseIP(host); parsed != nil {
		ips = []net.IP{parsed}
	} else {
		resolved, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil || len(resolved) == 0 {
			return nil, fmt.Errorf("dial target %q blocked: dns resolution failed", host)
		}
		ips = make([]net.IP, 0, len(resolved))
		for _, ipAddr := range resolved {
			ips = append(ips, ipAddr.IP)
		}
	}

	var allowedIPs []net.IP
	if len(policy.cidrsWhitelist) > 0 {
		for _, ip := range ips {
			for _, cidr := range policy.cidrsWhitelist {
				if _, ipNet, err := net.ParseCIDR(cidr); err == nil && ipNet != nil && ipNet.Contains(ip) {
					allowedIPs = append(allowedIPs, ip)
					break
				}
			}
		}
		if len(allowedIPs) == 0 {
			return nil, fmt.Errorf("dial target %q blocked by net filter policy", host)
		}
	} else if len(policy.hostWhitelist) > 0 {
		return nil, fmt.Errorf("dial target %q blocked by net filter policy", host)
	} else if policy.disableInternal {
		for _, ip := range ips {
			if isInternalIP(ip) {
				return nil, fmt.Errorf("dial target %q blocked: internal ip %s", host, ip.String())
			}
		}
		allowedIPs = ips
	} else {
		allowedIPs = ips
	}

	var lastErr error
	for _, ip := range allowedIPs {
		conn, err := baseDialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("dial target %q blocked by net filter policy", host)
}

type netFilterPolicy struct {
	disableInternal bool
	cidrsWhitelist  []string
	hostWhitelist   []string
}

var gNetFilterPolicy atomic.Pointer[netFilterPolicy]

// SetNetFilter appends allowlists and updates the internal-network flag, preserving
// the historical API. Concurrent updates do not lose previously added entries.
func SetNetFilter(disableInternal bool, cidrWList, hostWList []string) {
	for {
		old := gNetFilterPolicy.Load()
		next := &netFilterPolicy{disableInternal: disableInternal}
		if old != nil {
			next.cidrsWhitelist = append(next.cidrsWhitelist, old.cidrsWhitelist...)
			next.hostWhitelist = append(next.hostWhitelist, old.hostWhitelist...)
		}
		next.cidrsWhitelist = append(next.cidrsWhitelist, cidrWList...)
		next.hostWhitelist = append(next.hostWhitelist, hostWList...)
		if gNetFilterPolicy.CompareAndSwap(old, next) {
			return
		}
	}
}

// ReplaceNetFilter replaces the complete policy for configuration reloads.
// Input slices are copied and requests observe one immutable policy snapshot.
func ReplaceNetFilter(disableInternal bool, cidrWList, hostWList []string) {
	gNetFilterPolicy.Store(&netFilterPolicy{
		disableInternal: disableInternal,
		cidrsWhitelist:  append([]string(nil), cidrWList...),
		hostWhitelist:   append([]string(nil), hostWList...),
	})
}

// RequestContextSignal is an optional interface that a runtime.Signal may
// implement to provide a context.Context that completely covers all of its
// cancellation conditions (parent context, per-record deadline, etc.) on demand
// when executing blocking I/O builtins.
//
// Signals implementing RequestContextSignal bypass the 10ms fallback polling
// goroutine in http_request. Signals that merely embed context.Context while
// enforcing an additional wall-clock record budget must NOT rely on
// context.Context alone; they should either implement RequestContext() with
// that deadline or stay on the fallback path.
type RequestContextSignal interface {
	RequestContext() (context.Context, context.CancelFunc)
}

func requestURLBlocked(target string) bool {
	return requestURLBlockedCtx(context.Background(), target)
}

func requestURLSyntaxBlocked(target string) bool {
	urlP, err := url.Parse(target)
	if err != nil || urlP == nil {
		return true
	}
	return (urlP.Scheme != "http" && urlP.Scheme != "https") || urlP.Hostname() == ""
}

func requestURLBlockedCtx(ctx context.Context, target string) bool {
	policy := gNetFilterPolicy.Load()
	lookup := func(host string) ([]net.IP, error) {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if ip := net.ParseIP(host); ip != nil {
			return []net.IP{ip}, nil
		}
		if ctx == nil {
			ctx = context.Background()
		}
		return net.DefaultResolver.LookupIP(ctx, "ip", host)
	}
	if policy == nil {
		return filterURLWithLookup(target, false, nil, nil, lookup)
	}
	return filterURLWithLookup(target, policy.disableInternal, policy.cidrsWhitelist, policy.hostWhitelist, lookup)
}

func filterHost(host string, disableInternal bool, cidrsWhite, hostWhite []string, lookup func(string) ([]net.IP, error)) bool {
	// host whitelist
	if hostInWhitelist(host, hostWhite) {
		return false
	}

	var ips []net.IP
	if len(cidrsWhite) > 0 || disableInternal {
		var err error
		if ips, err = lookup(host); err != nil {
			return true
		}
	}

	// cidr whitelist
	for _, cidr := range cidrsWhite {
		if _, ipNet, err := net.ParseCIDR(cidr); err != nil {
			l.Debug("parse cidr %s failed: %s", cidr, err)
			continue
		} else if ipNet != nil {
			for i := range ips {
				if ipNet.Contains(ips[i]) {
					return false
				}
			}
		}
	}
	if len(hostWhite) > 0 || len(cidrsWhite) > 0 {
		return true
	}

	// disable internal netwrok
	if disableInternal {
		for _, ip := range ips {
			if isInternalIP(ip) {
				return true
			}
		}
	}

	return false
}

func filterURL(urlStr string, disable bool, cidrs, hosts []string) bool {
	return filterURLWithLookup(urlStr, disable, cidrs, hosts, net.LookupIP)
}

func filterURLWithLookup(urlStr string, disable bool, cidrs, hosts []string, lookup func(string) ([]net.IP, error)) bool {
	urlP, err := url.Parse(urlStr)
	if err != nil || urlP == nil {
		return true
	}

	if urlP.Scheme != "http" && urlP.Scheme != "https" {
		return true
	}
	if urlP.Hostname() == "" {
		return true
	}

	return filterHost(urlP.Hostname(), disable, cidrs, hosts, lookup)
}

func HTTPRequestChecking(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if err := normalizeFuncArgsDeprecated(funcExpr, []string{
		"method", "url", "headers", "body", "prefix",
	}, 2); err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.NamePos)
	}

	if funcExpr.Param[4] != nil {
		switch funcExpr.Param[4].NodeType { //nolint:exhaustive
		case ast.TypeIdentifier, ast.TypeStringLiteral, ast.TypeAttrExpr:
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf(
				"expect StringLiteral or Identifier or AttrExpr, got %s",
				funcExpr.Param[4].NodeType), funcExpr.Param[4].StartPos())
		}
	}

	return nil
}

func HTTPRequest(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if len(funcExpr.Param) < 2 {
		return runtime.NewRunError(ctx, "func http_request expects at least 2 args", funcExpr.NamePos)
	}
	// Acquire params
	method, methodType, err := runtime.RunStmt(ctx, funcExpr.Param[0])
	if err != nil {
		return err
	}
	if methodType != ast.String {
		return runtime.NewRunError(ctx, "param data type expect string",
			funcExpr.Param[0].StartPos())
	}
	methodStr, ok := method.(string)
	if !ok {
		return runtime.NewRunError(ctx, "param data type expect string",
			funcExpr.Param[0].StartPos())
	}

	urlVal, urlType, err := runtime.RunStmt(ctx, funcExpr.Param[1])
	if err != nil {
		return err
	}
	if urlType != ast.String {
		return runtime.NewRunError(ctx, "param data type expect string",
			funcExpr.Param[1].StartPos())
	}
	urlStr, ok := urlVal.(string)
	if !ok {
		return runtime.NewRunError(ctx, "param data type expect string",
			funcExpr.Param[1].StartPos())
	}

	var prefix string
	if len(funcExpr.Param) > 4 && funcExpr.Param[4] != nil {
		prefixVal, prefixType, errP := runtime.RunStmt(ctx, funcExpr.Param[4])
		if errP != nil {
			return errP
		}
		if prefixType != ast.String {
			return runtime.NewRunError(ctx, "param data type expect string",
				funcExpr.Param[4].StartPos())
		}
		prefix, _ = prefixVal.(string)
	}

	if requestURLSyntaxBlocked(urlStr) {
		ctx.Regs.ReturnAppend(nil, ast.Nil)
		return nil
	}

	var headers any
	if len(funcExpr.Param) > 2 && funcExpr.Param[2] != nil {
		var headersType ast.DType
		headers, headersType, err = runtime.RunStmt(ctx, funcExpr.Param[2])
		if err != nil {
			return err
		}
		if headersType != ast.Map {
			return runtime.NewRunError(ctx, "param data type expect map",
				funcExpr.Param[2].StartPos())
		}
	}

	var reqBody io.Reader
	if len(funcExpr.Param) > 3 && funcExpr.Param[3] != nil {
		val, _, err := runtime.RunStmt(ctx, funcExpr.Param[3])
		if err != nil {
			return err
		}
		if errB := checkCompositeBounds(val, maxStrfmtArgDepth, maxStrfmtArgNodes, int(defaultMaxHTTPReqBodySize)); errB != nil {
			return runtime.NewRunError(ctx, fmt.Sprintf("http_request body invalid: %s", errB.Error()),
				funcExpr.Param[3].StartPos())
		}
		reqBody = buildBody(val)
	}

	// Construct request context before DNS filter checks and HTTP I/O so both
	// initial lookup, redirects, and network I/O honor Signal cancellation.
	reqCtx, cancel := httpRequestContext(ctx, time.Duration(10)*time.Second)
	defer cancel()

	if requestURLBlockedCtx(reqCtx, urlStr) {
		ctx.Regs.ReturnAppend(nil, ast.Nil)
		return nil
	}

	client := &http.Client{
		Transport: defaultTransport,
		Timeout:   time.Duration(10) * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if req == nil || req.URL == nil || requestURLBlockedCtx(req.Context(), req.URL.String()) {
				return fmt.Errorf("redirect target blocked by net filter policy")
			}
			arbiterhttp.StripSensitiveHeadersOnCrossOriginRedirect(req, via)
			return nil
		},
	}

	req, errR := http.NewRequestWithContext(reqCtx, methodStr, urlStr, reqBody)
	if errR != nil {
		ctx.Regs.ReturnAppend(nil, ast.Nil)
		return nil
	}
	if hm, ok := headers.(map[string]any); ok {
		for k, v := range hm {
			if v, ok := v.(string); ok {
				req.Header.Set(k, v)
			}
		}
	}

	resp, errR := client.Do(req)
	if errR != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		ctx.Regs.ReturnAppend(nil, ast.Nil)
		return nil
	}

	defer func() { _ = resp.Body.Close() }()

	body, errR := io.ReadAll(io.LimitReader(resp.Body, defaultMaxHTTPRespBodySize))
	if errR != nil {
		ctx.Regs.ReturnAppend(nil, ast.Nil)
		return nil
	}

	respData := map[string]interface{}{
		prefix + "status_code": int64(resp.StatusCode),
		prefix + "body":        string(body),
	}
	ctx.Regs.ReturnAppend(respData, ast.Map)

	return nil
}

func httpRequestContext(task *runtime.Task, timeout time.Duration) (context.Context, context.CancelFunc) {
	sig := task.Signal()
	if sig == nil {
		return context.WithTimeout(context.Background(), timeout)
	}

	// Fast path: Signal explicitly supplies a complete request context covering
	// all of its cancellation conditions (zero polling goroutine, zero ticker).
	if rcSig, ok := sig.(RequestContextSignal); ok {
		base, baseCancel := rcSig.RequestContext()
		if base == nil {
			base = context.Background()
		}
		reqCtx, cancel := context.WithTimeout(base, timeout)
		var once sync.Once
		return reqCtx, func() {
			once.Do(func() {
				cancel()
				if baseCancel != nil {
					baseCancel()
				}
			})
		}
	}

	// Fallback path for unknown/composite Signals: inherit parent context if
	// available, and poll ExitSignal() on a 10ms ticker. Cleanup waits for the
	// polling goroutine to exit before returning so callers can safely Reset
	// reusable Signal instances after Run returns.
	base := context.Background()
	if ctxSig, ok := sig.(context.Context); ok {
		base = ctxSig
	} else if ctxProvider, ok := sig.(interface{ Context() context.Context }); ok {
		if c := ctxProvider.Context(); c != nil {
			base = c
		}
	}

	reqCtx, cancel := context.WithTimeout(base, timeout)
	if sig.ExitSignal() {
		cancel()
		return reqCtx, cancel
	}

	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-reqCtx.Done():
				return
			case <-ticker.C:
				if sig.ExitSignal() {
					cancel()
					return
				}
			}
		}
	}()

	var once sync.Once
	return reqCtx, func() {
		once.Do(func() {
			close(done)
			cancel()
			<-stopped
		})
	}
}

func buildBody(val any) io.Reader {
	switch val := val.(type) {
	case string:
		return strings.NewReader(val)
	case []any:
		if b, err := boundedJSONMarshal(val, int(defaultMaxHTTPReqBodySize)); err == nil {
			return bytes.NewReader(b)
		}
	case map[string]any:
		if b, err := boundedJSONMarshal(val, int(defaultMaxHTTPReqBodySize)); err == nil {
			return bytes.NewReader(b)
		}
	case float64:
		return strings.NewReader(strconv.FormatFloat(val, 'f', -1, 64))
	case int64:
		return strings.NewReader(strconv.FormatInt(val, 10))
	case bool:
		return strings.NewReader(strconv.FormatBool(val))
	default:
	}
	return nil
}
