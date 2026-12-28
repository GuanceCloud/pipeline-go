// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/GuanceCloud/platypus/pkg/inspect"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/playground"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

// DefaultPlaygroundAddr binds strictly to loopback by default on port 8788.
const DefaultPlaygroundAddr = "127.0.0.1:8788"

// PlaygroundOptions configures NewFullPlaygroundServer.
type PlaygroundOptions struct {
	Addr                 string
	AllowNonLoopback     bool
	MaxBodyBytes         int64
	DefaultFuel          int64
	MaxStringBytes       int
	DefaultMaxSteps      int
	Presets              []playground.Preset
	AllowOutboundNetwork bool
}

// FullPlaygroundServer wraps platypus/pkg/playground.Server with pipeline-go's
// full 120-builtin inspect.Engine, real Grok NFA audit (manager.CopyDefalutPatterns()),
// and additional /api/builtins and /api/debug/* inspection & debugging endpoints
// without duplicating embedded frontend assets.
type FullPlaygroundServer struct {
	opts          PlaygroundOptions
	defaultFuel   int64
	maxFuel       int64
	defaultMaxStr int
	maxStr        int
	defaultSteps  int
	maxSteps      int
	base          *playground.Server
	engine        *inspect.Engine
	handler       http.Handler
}

// NewFullPlaygroundServer constructs a local loopback Web Playground powered by
// all 120 real Pipeline & Arbiter builtins.
func NewFullPlaygroundServer(opts PlaygroundOptions) (*FullPlaygroundServer, error) {
	if strings.TrimSpace(opts.Addr) == "" {
		opts.Addr = DefaultPlaygroundAddr
	}
	addr, err := playground.ValidateAddr(opts.Addr, opts.AllowNonLoopback)
	if err != nil {
		return nil, err
	}
	opts.Addr = addr
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = playground.DefaultMaxBodyBytes
	}

	defFuel, maxFuel := DefaultFuel, MaxAllowedFuel
	if opts.DefaultFuel > 0 {
		defFuel = clampFuel(opts.DefaultFuel)
		maxFuel = defFuel
	}
	defMaxStr, maxStr := DefaultMaxStringBytes, MaxAllowedStringBytes
	if opts.MaxStringBytes > 0 {
		defMaxStr = clampMaxStringBytes(opts.MaxStringBytes)
		maxStr = defMaxStr
	}
	defSteps, maxSteps := DefaultMaxSteps, MaxAllowedSteps
	if opts.DefaultMaxSteps > 0 {
		defSteps = clampMaxSteps(opts.DefaultMaxSteps)
		maxSteps = defSteps
	}

	engineOpts := FullInspectOptions(FullEngineOptions{
		DefaultFuel:          defFuel,
		MaxStringBytes:       defMaxStr,
		DefaultMaxSteps:      defSteps,
		AllowOutboundNetwork: opts.AllowOutboundNetwork,
	})

	presets := opts.Presets
	if presets == nil {
		presets = FullPlaygroundPresets()
	}

	base, err := playground.NewServer(playground.Options{
		Addr:             opts.Addr,
		AllowNonLoopback: opts.AllowNonLoopback,
		MaxBodyBytes:     opts.MaxBodyBytes,
		EngineOptions:    engineOpts,
		Presets:          presets,
	})
	if err != nil {
		return nil, err
	}

	s := &FullPlaygroundServer{
		opts:          opts,
		defaultFuel:   defFuel,
		maxFuel:       maxFuel,
		defaultMaxStr: defMaxStr,
		maxStr:        maxStr,
		defaultSteps:  defSteps,
		maxSteps:      maxSteps,
		base:          base,
		engine:        inspect.NewEngine(engineOpts),
	}
	s.handler = s.buildHandler()
	return s, nil
}

// Addr returns the validated listen address configured on the server.
func (s *FullPlaygroundServer) Addr() string {
	return s.opts.Addr
}

// Handler returns the HTTP handler (suitable for httptest.NewServer).
func (s *FullPlaygroundServer) Handler() http.Handler {
	return s.handler
}

// ListenAndServe starts the Playground HTTP server and shuts down cleanly on ctx cancellation.
func (s *FullPlaygroundServer) ListenAndServe(ctx context.Context, onReady func(boundAddr string)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ln, err := net.Listen("tcp", s.opts.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", s.opts.Addr, err)
	}

	httpSrv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- httpSrv.Serve(ln)
	}()

	if onReady != nil {
		onReady(ln.Addr().String())
	}

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		err = <-errCh
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case err = <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func (s *FullPlaygroundServer) buildHandler() http.Handler {
	mux := http.NewServeMux()
	baseHandler := s.base.Handler()

	// Reuse embedded offline Web Playground assets and /api/presets directly.
	mux.Handle("/", baseHandler)

	// Enhance /api/check and /api/run with pipeline-go's real Grok NFA audit
	// (manager.CopyDefalutPatterns() + Arbiter extra_patterns + grok.AnalyzePattern).
	mux.HandleFunc("/api/check", s.withSafety(s.handleCheck))
	mux.HandleFunc("/api/run", s.withSafety(s.handleRun))

	// Expose full 120-builtin discovery & unified pkg/debug JSON APIs.
	mux.HandleFunc("/api/builtins", s.withSafety(s.handleBuiltins))
	mux.HandleFunc("/api/debug/inspect", s.withSafety(s.handleDebugInspect))
	mux.HandleFunc("/api/debug/pipeline", s.withSafety(s.handleDebugPipeline))
	mux.HandleFunc("/api/debug/arbiter", s.withSafety(s.handleDebugArbiter))
	mux.HandleFunc("/api/debug/compare", s.withSafety(s.handleDebugCompare))

	return mux
}

func (s *FullPlaygroundServer) withSafety(next http.HandlerFunc) http.HandlerFunc {
	const csp = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'"

	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", csp)

		defer func() {
			if rec := recover(); rec != nil {
				writePlaygroundJSONError(w, http.StatusInternalServerError, fmt.Sprintf("internal playground error: %v", rec))
			}
		}()

		next(w, r)
	}
}

func (s *FullPlaygroundServer) handleCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writePlaygroundJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	body, status, err := readBoundedPlaygroundBody(r, s.opts.MaxBodyBytes)
	if err != nil {
		writePlaygroundJSONError(w, status, err.Error())
		return
	}
	var req inspect.CheckRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writePlaygroundJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON request: %v", err))
		return
	}
	abi := resolveABI(0, req.Wave1)
	var grokEntries []GrokAuditEntry
	var grokSafety []Diagnostic
	if stmts, _, _ := parseWithDiagnostics(scriptNameOrDefault(req.Name), req.Script, abi); len(stmts) > 0 {
		grokEntries, grokSafety = auditScriptGrokWithSafety(scriptNameOrDefault(req.Name), stmts, nil)
	}
	if len(grokSafety) > 0 {
		diags := make([]inspect.Diagnostic, 0, len(grokSafety))
		for _, d := range grokSafety {
			diags = append(diags, inspect.Diagnostic{Line: d.Line, Col: d.Col, Message: d.Message, Source: d.Source})
		}
		writePlaygroundJSON(w, http.StatusOK, inspect.CheckResult{
			OK:           false,
			Profile:      req.Profile,
			Diagnostics:  diags,
			GrokAnalyses: toInspectGrokAnalyses(grokEntries),
		})
		return
	}
	res := s.engine.Check(req)
	if len(grokEntries) > 0 {
		res.GrokAnalyses = toInspectGrokAnalyses(grokEntries)
	}
	writePlaygroundJSON(w, http.StatusOK, res)
}

func (s *FullPlaygroundServer) handleRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writePlaygroundJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	body, status, err := readBoundedPlaygroundBody(r, s.opts.MaxBodyBytes)
	if err != nil {
		writePlaygroundJSONError(w, status, err.Error())
		return
	}
	var req inspect.RunTraceRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writePlaygroundJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON request: %v", err))
		return
	}
	abi := resolveABI(0, req.Wave1)
	var grokEntries []GrokAuditEntry
	var grokSafety []Diagnostic
	if stmts, _, _ := parseWithDiagnostics(scriptNameOrDefault(req.Name), req.Script, abi); len(stmts) > 0 {
		grokEntries, grokSafety = auditScriptGrokWithSafety(scriptNameOrDefault(req.Name), stmts, nil)
	}
	if len(grokSafety) > 0 {
		writePlaygroundJSON(w, http.StatusOK, inspect.RunTraceResult{
			OK:           false,
			Profile:      req.Profile,
			Error:        grokSafety[0].Message,
			GrokAnalyses: toInspectGrokAnalyses(grokEntries),
		})
		return
	}
	req.Fuel = s.boundFuel(req.Fuel)
	req.MaxSteps = s.boundMaxSteps(req.MaxSteps)
	req.IncludeDisasm = true
	req.IncludeSSA = true
	res := s.engine.RunTraceContext(r.Context(), req)
	if len(grokEntries) > 0 {
		res.GrokAnalyses = toInspectGrokAnalyses(grokEntries)
	}
	writePlaygroundJSON(w, http.StatusOK, res)
}

func (s *FullPlaygroundServer) handleBuiltins(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writePlaygroundJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	res := s.engine.ListBuiltins(inspect.ListBuiltinsRequest{
		Profile: q.Get("profile"),
		Filter:  q.Get("filter"),
	})
	writePlaygroundJSON(w, http.StatusOK, res)
}

type inspectHTTPRequest struct {
	Profile string `json:"profile,omitempty"`
	InspectRequest
}

func (s *FullPlaygroundServer) handleDebugInspect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writePlaygroundJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	body, status, err := readBoundedPlaygroundBody(r, s.opts.MaxBodyBytes)
	if err != nil {
		writePlaygroundJSONError(w, status, err.Error())
		return
	}
	var req inspectHTTPRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writePlaygroundJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON request: %v", err))
		return
	}
	prof, err := vm.ParseEvalProfile(req.Profile, vm.ProfilePipelineV1)
	if err != nil {
		writePlaygroundJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if prof == vm.ProfileArbiterV2 {
		writePlaygroundJSON(w, http.StatusOK, InspectArbiter(req.InspectRequest))
		return
	}
	writePlaygroundJSON(w, http.StatusOK, InspectPipeline(req.InspectRequest))
}

func (s *FullPlaygroundServer) boundFuel(requested int64) int64 {
	if requested <= 0 {
		return s.defaultFuel
	}
	if requested > s.maxFuel {
		return s.maxFuel
	}
	return requested
}

func (s *FullPlaygroundServer) boundMaxStringBytes(requested int) int {
	if requested <= 0 {
		return s.defaultMaxStr
	}
	if requested > s.maxStr {
		return s.maxStr
	}
	return requested
}

func (s *FullPlaygroundServer) boundMaxSteps(requested int) int {
	if requested <= 0 {
		return s.defaultSteps
	}
	if requested > s.maxSteps {
		return s.maxSteps
	}
	return requested
}

func (s *FullPlaygroundServer) handleDebugPipeline(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writePlaygroundJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	body, status, err := readBoundedPlaygroundBody(r, s.opts.MaxBodyBytes)
	if err != nil {
		writePlaygroundJSONError(w, status, err.Error())
		return
	}
	var req PipelineDebugRequest
	if err := decodeJSONPreserveInts(body, &req); err != nil {
		writePlaygroundJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON request: %v", err))
		return
	}
	req.Input.Fields = normalizeJSONNumbersMap(req.Input.Fields)
	req.Fuel = s.boundFuel(req.Fuel)
	req.MaxStringBytes = s.boundMaxStringBytes(req.MaxStringBytes)
	req.MaxSteps = s.boundMaxSteps(req.MaxSteps)
	if !s.opts.AllowOutboundNetwork {
		req.AllowOutboundNetwork = false
	}
	writePlaygroundJSON(w, http.StatusOK, DebugRunPipeline(req))
}

func (s *FullPlaygroundServer) handleDebugArbiter(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writePlaygroundJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	body, status, err := readBoundedPlaygroundBody(r, s.opts.MaxBodyBytes)
	if err != nil {
		writePlaygroundJSONError(w, status, err.Error())
		return
	}
	var req ArbiterDebugRequest
	if err := decodeJSONPreserveInts(body, &req); err != nil {
		writePlaygroundJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON request: %v", err))
		return
	}
	for k, m := range req.DQLMocks {
		req.DQLMocks[k] = normalizeJSONNumbersMap(m)
	}
	req.Fuel = s.boundFuel(req.Fuel)
	req.MaxStringBytes = s.boundMaxStringBytes(req.MaxStringBytes)
	req.MaxSteps = s.boundMaxSteps(req.MaxSteps)
	if !s.opts.AllowOutboundNetwork {
		req.AllowOutboundNetwork = false
	}
	writePlaygroundJSON(w, http.StatusOK, DebugRunArbiter(req))
}

func (s *FullPlaygroundServer) handleDebugCompare(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writePlaygroundJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	body, status, err := readBoundedPlaygroundBody(r, s.opts.MaxBodyBytes)
	if err != nil {
		writePlaygroundJSONError(w, status, err.Error())
		return
	}
	var req BatchCompareRequest
	if err := decodeJSONPreserveInts(body, &req); err != nil {
		writePlaygroundJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON request: %v", err))
		return
	}
	for i := range req.Inputs {
		req.Inputs[i].Fields = normalizeJSONNumbersMap(req.Inputs[i].Fields)
	}
	for i := range req.ArbiterRuns {
		for k, m := range req.ArbiterRuns[i].DQLMocks {
			req.ArbiterRuns[i].DQLMocks[k] = normalizeJSONNumbersMap(m)
		}
	}
	req.Fuel = s.boundFuel(req.Fuel)
	req.MaxStringBytes = s.boundMaxStringBytes(req.MaxStringBytes)
	req.MaxSteps = s.boundMaxSteps(req.MaxSteps)
	writePlaygroundJSON(w, http.StatusOK, DebugBatchCompare(req))
}

// FullPlaygroundPresets returns runnable presets exercising real Guance Cloud
// Pipeline (grok, user_agent, kv_split, Wave 1) and Arbiter (dql, cidr, trigger,
// printf) builtins.
func FullPlaygroundPresets() []playground.Preset {
	_ = parser.LanguageABIWave1
	return []playground.Preset{
		{
			ID:          "pipeline-access-ua-kv",
			Name:        "Pipeline: Access Log + UA + KV",
			Description: "Real Guance Cloud Pipeline builtins: anchored IPv4 grok, user_agent(), kv_split(), set_tag(), strfmt(), and drop_key().",
			Profile:     "pipeline",
			Wave1:       false,
			Script: `# Anchored IPv4 access log + User-Agent + KV enrichment
if grok(_, "^%{IPV4:client_ip} %{WORD:method} %{NOTSPACE:path} %{INT:status:int} %{NUMBER:latency_ms:float}ms$") {
    if status >= 500 {
        add_key(level, "error")
    } elif status >= 400 {
        add_key(level, "warn")
    } else {
        add_key(level, "info")
    }
    strfmt(route_summary, "%s %s -> %d", method, path, status)
    set_tag(service, "edge-gateway")
}
user_agent(ua, prefix="ua_")
kv_split(attrs, include_keys=["env", "region"])
drop_key(debug_raw)
`,
			Input: map[string]any{
				"message":   "198.51.100.19 POST /api/v1/checkout 502 642.5ms",
				"ua":        "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
				"attrs":     "env=prod region=us-west-2 secret=skip",
				"debug_raw": "internal-trace-payload",
			},
		},
		{
			ID:          "pipeline-wave1-fn-while",
			Name:        "Pipeline Wave 1: fn + while + ??",
			Description: "Wave 1 typed user functions with default parameters & multi-return, while loops, ??, and for k, v iteration.",
			Profile:     "pipeline",
			Wave1:       true,
			Script: `fn classify_latency(ms int, warn_ms int = 200) -> (str, int) {
    if ms >= warn_ms * 3 {
        return "critical", 3
    } elif ms >= warn_ms {
        return "degraded", 2
    }
    return "healthy", 1
}

retries = retry_count ?? 0
region_name = region ?? "us-west-2"
tier, severity_code = classify_latency(latency_ms ?? 0, 250)

backoff_ms = 0
attempt = 0
while attempt < retries {
    attempt += 1
    if attempt == 2 {
        continue
    }
    backoff_ms += attempt * 50
    if backoff_ms >= 500 {
        break
    }
}

add_key(region_name, region_name)
add_key(tier, tier)
add_key(severity_code, severity_code)
add_key(backoff_ms, backoff_ms)
`,
			Input: map[string]any{
				"latency_ms":  820,
				"retry_count": 4,
				"region":      nil,
			},
		},
		{
			ID:          "arbiter-dql-cidr-trigger",
			Name:        "Arbiter: DQL + CIDR + Trigger",
			Description: "Real Guance Cloud Arbiter rule using dql() (backed by mocked series in Input JSON), dql_series_get(), cidr(), strfmt(), printf(), and trigger().",
			Profile:     "arbiter",
			Wave1:       true,
			Script: `# Real Arbiter v2 security detection using dql + cidr + trigger
resp = dql("L::re(.*):(client_ip, service, failed_logins) [5m]")
ips = dql_series_get(resp, "client_ip")
svcs = dql_series_get(resp, "service")
fails = dql_series_get(resp, "failed_logins")

if len(ips) > 0 && len(ips[0]) > 0 {
    ip = ips[0][0]
    svc = svcs[0][0]
    cnt = fails[0][0]
    is_internal = cidr(ip, "10.0.0.0/8")

    printf("checked service=%s ip=%s internal=%v fails=%v\n", svc, ip, is_internal, cnt)

    if !is_internal && cnt >= 10 {
        summary = strfmt("external brute force on %s from %s (%v failures)", svc, ip, cnt)
        trigger(
            result=cnt,
            status="high",
            dimension_tags={"service": svc, "client_ip": ip},
            related_data={"summary": summary, "is_internal": is_internal}
        )
    }
}
`,
			Input: map[string]any{
				"dql_mocks": map[string]any{
					"*": map[string]any{
						"status_code": 200,
						"series": []any{
							[]any{
								map[string]any{
									"columns": map[string]any{
										"client_ip":     "203.0.113.77",
										"service":       "auth-api",
										"failed_logins": 25,
									},
								},
							},
						},
					},
				},
			},
		},
		{
			ID:          "grok-nfa-audit",
			Name:        "Grok NFA Risk Audit",
			Description: "Demonstrates pipeline-go's static Grok NFA audit (open Diagnostics tab to compare unanchored IPV6+DATA vs anchored IPV4).",
			Profile:     "pipeline",
			Wave1:       true,
			Script: `add_pattern("REQ_ID", "req-[a-z0-9]+")

# Unanchored IPV6 + multiple DATA wildcards -> flagged HIGH risk in Diagnostics tab!
if grok(_, "%{REQ_ID:req_id} %{IPV6:src_ip} %{DATA:a} %{DATA:b} %{DATA:c}") {
    add_key(matched_ipv6, true)
}

# Anchored IPV4 -> low risk, BitState-friendly!
if grok(_, "^%{REQ_ID:req_id} %{IPV4:src_ip} %{WORD:action}$") {
    add_key(matched_ipv4, true)
}
`,
			Input: map[string]any{
				"message": "req-9f2a1c 198.51.100.42 login",
			},
		},
		{
			ID:          "error-diagnostics-demo",
			Name:        "Multi-Error Diagnostics",
			Description: "Demonstrates multi-error RD parser recovery with line:col gutter markers.",
			Profile:     "pipeline",
			Wave1:       false,
			ExpectError: true,
			Script: `a = 10 +
if status == 500 {
    add_key(level, "error"
}
res = missing_key ?? "fallback"
`,
			Input: map[string]any{
				"status": 500,
			},
		},
	}
}

func readBoundedPlaygroundBody(r *http.Request, maxBytes int64) ([]byte, int, error) {
	if r.Body == nil {
		return nil, http.StatusBadRequest, errors.New("empty request body")
	}
	if r.ContentLength > maxBytes {
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("request body exceeds maximum allowed size of %d bytes", maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("read request body: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("request body exceeds maximum allowed size of %d bytes", maxBytes)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, http.StatusBadRequest, errors.New("empty JSON body")
	}
	return data, http.StatusOK, nil
}

func writePlaygroundJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"ok":false,"error":"failed to encode JSON response"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writePlaygroundJSONError(w http.ResponseWriter, status int, msg string) {
	writePlaygroundJSON(w, status, map[string]any{
		"ok":    false,
		"error": msg,
	})
}
