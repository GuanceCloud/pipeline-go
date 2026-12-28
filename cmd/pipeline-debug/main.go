// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

// Command pipeline-debug provides local static inspection (with Grok NFA audit),
// sandboxed 120-builtin run/trace/diff, live builtin discovery, batch oracle
// comparison, and an opt-in loopback Web Playground UI for Guance Cloud
// Pipeline and Arbiter scripts.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	pldebug "github.com/GuanceCloud/pipeline-go/pkg/debug"
	"github.com/GuanceCloud/platypus/pkg/inspect"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

const maxCLIScriptBytes = 4 << 20 // 4 MiB hard cap

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "inspect":
		return runInspect(args[1:], stdin, stdout, stderr)
	case "run":
		return runExec(ctx, args[1:], stdin, stdout, stderr)
	case "builtins":
		return runBuiltins(args[1:], stdout, stderr)
	case "oracle-diff":
		return runOracleDiff(args[1:], stdin, stdout, stderr)
	case "ui":
		return runUI(ctx, args[1:], stderr)
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "unknown subcommand %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `Usage: pipeline-debug <subcommand> [flags]

Subcommands:
  inspect      Statically inspect a Pipeline or Arbiter script (diagnostics, ABI, keys,
               effects, disassembly, SSA IR, and Grok NFA risk audit) as JSON.
  run          Execute a script in the 120-builtin sandbox and emit output, field diff,
               stdout/triggers, and execution trace as JSON.
  builtins     Print live documentation for all 120 real Pipeline & Arbiter builtins as JSON.
  oracle-diff  Batch-compare Legacy AST vs Register VM parity (or old vs new script) as JSON.
  ui           Start the opt-in local Web Playground UI (loopback 127.0.0.1:8788 by default)
               powered by all 120 real Pipeline & Arbiter builtins.
`)
}

func runInspect(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	fs.SetOutput(stderr)

	profile := fs.String("profile", "pipeline", "Evaluation profile: pipeline or arbiter")
	scriptPath := fs.String("script", "", "Path to script file (or '-' / omitted to read from stdin)")
	nameFlag := fs.String("name", "", "Logical script filename for diagnostics")
	wave1 := fs.Bool("wave1", true, "Enable Wave 1 syntax extensions")
	includeDisasm := fs.Bool("disasm", true, "Include unoptimized vs optimized bytecode disassembly")
	includeSSA := fs.Bool("ssa", true, "Include CFG + SSA middle-end IR dump")
	failOnRisk := fs.String("fail-on-risk", "", "Exit non-zero if any Grok call reaches this risk level (low|medium|high|critical)")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	src, name, err := readScriptInput(*scriptPath, *nameFlag, fs.Args(), stdin)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return 2
	}

	prof, err := vm.ParseEvalProfile(*profile, vm.ProfilePipelineV1)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "invalid --profile: %v\n", err)
		return 2
	}

	minRiskThreshold := -1
	if strings.TrimSpace(*failOnRisk) != "" {
		r, ok := parseRiskRank(*failOnRisk)
		if !ok {
			_, _ = fmt.Fprintf(stderr, "invalid --fail-on-risk %q (expected low, medium, high, or critical)\n", *failOnRisk)
			return 2
		}
		minRiskThreshold = r
	}

	req := pldebug.InspectRequest{
		Name:          name,
		Script:        src,
		Wave1:         wave1,
		IncludeDisasm: includeDisasm,
		IncludeSSA:    includeSSA,
	}

	var report pldebug.InspectReport
	if prof == vm.ProfileArbiterV2 {
		report = pldebug.InspectArbiter(req)
	} else {
		report = pldebug.InspectPipeline(req)
	}

	if err := writeJSONOut(stdout, report); err != nil {
		_, _ = fmt.Fprintf(stderr, "encode JSON report: %v\n", err)
		return 1
	}

	if !report.OK {
		return 1
	}
	if minRiskThreshold >= 0 {
		for _, g := range report.GrokAudit {
			if rank, ok := parseRiskRank(g.Risk); ok && rank >= minRiskThreshold {
				return 1
			}
		}
	}
	return 0
}

func runExec(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)

	profile := fs.String("profile", "pipeline", "Evaluation profile: pipeline or arbiter")
	scriptPath := fs.String("script", "", "Path to script file (or '-' / omitted to read from stdin)")
	nameFlag := fs.String("name", "", "Logical script filename for diagnostics")
	inputArg := fs.String("input", "", "Path to JSON input file, or inline JSON object")
	wave1 := fs.Bool("wave1", true, "Enable Wave 1 syntax extensions")
	fuel := fs.Int64("fuel", pldebug.DefaultFuel, "VM fuel budget")
	maxSteps := fs.Int("max-steps", pldebug.DefaultMaxSteps, "Max recorded trace steps")
	maxStrBytes := fs.Int("max-string-bytes", pldebug.DefaultMaxStringBytes, "Max VM string allocation budget in bytes")
	snapshotLocals := fs.Bool("snapshot-locals", false, "Capture full local snapshots on every trace step")
	includeDisasm := fs.Bool("disasm", false, "Include unoptimized vs optimized bytecode disassembly")
	includeSSA := fs.Bool("ssa", false, "Include CFG + SSA middle-end IR dump")
	allowNet := fs.Bool("allow-outbound-network", false, "Allow outbound HTTP requests from http_request()")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	if _, err := vm.ParseEvalProfile(*profile, vm.ProfilePipelineV1); err != nil {
		_, _ = fmt.Fprintf(stderr, "invalid --profile: %v\n", err)
		return 2
	}

	src, name, err := readScriptInput(*scriptPath, *nameFlag, fs.Args(), stdin)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return 2
	}

	inputRaw, err := loadJSONArg(*inputArg)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "load --input: %v\n", err)
		return 2
	}

	eng := pldebug.NewFullEngine(pldebug.FullEngineOptions{
		DefaultFuel:          *fuel,
		MaxStringBytes:       *maxStrBytes,
		DefaultMaxSteps:      *maxSteps,
		AllowOutboundNetwork: *allowNet,
	})
	res := eng.RunTraceContext(ctx, inspect.RunTraceRequest{
		Script:         src,
		Input:          inputRaw,
		Profile:        *profile,
		Wave1:          wave1,
		Fuel:           *fuel,
		MaxSteps:       *maxSteps,
		SnapshotLocals: *snapshotLocals,
		IncludeDisasm:  *includeDisasm,
		IncludeSSA:     *includeSSA,
		Name:           name,
	})

	if err := writeJSONOut(stdout, res); err != nil {
		_, _ = fmt.Fprintf(stderr, "encode JSON result: %v\n", err)
		return 1
	}
	if !res.OK {
		return 1
	}
	return 0
}

func runBuiltins(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("builtins", flag.ContinueOnError)
	fs.SetOutput(stderr)

	profile := fs.String("profile", "", "Optional profile filter: pipeline or arbiter")
	filter := fs.String("filter", "", "Optional substring filter on name, signature, description, or category")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	eng := pldebug.NewFullEngine(pldebug.FullEngineOptions{})
	res := eng.ListBuiltins(inspect.ListBuiltinsRequest{
		Profile: *profile,
		Filter:  *filter,
	})

	if err := writeJSONOut(stdout, res); err != nil {
		_, _ = fmt.Fprintf(stderr, "encode JSON builtins: %v\n", err)
		return 1
	}
	return 0
}

func runOracleDiff(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("oracle-diff", flag.ContinueOnError)
	fs.SetOutput(stderr)

	profile := fs.String("profile", "pipeline", "Evaluation profile: pipeline or arbiter")
	scriptPath := fs.String("script", "", "Path to baseline script file (or '-' / omitted to read from stdin)")
	newScriptPath := fs.String("new-script", "", "Optional candidate script file for VM-vs-VM A/B rule diff")
	inputsPath := fs.String("inputs", "", "Path to JSON array, JSON object, or NDJSON file of input cases (defaults to [{}])")
	wave1 := fs.Bool("wave1", false, "Override Wave 1 syntax setting (defaults to false for legacy_vs_vm, true for --new-script)")
	fuel := fs.Int64("fuel", pldebug.DefaultFuel, "VM fuel budget per case")
	maxStrBytes := fs.Int("max-string-bytes", pldebug.DefaultMaxStringBytes, "Max VM string allocation budget in bytes")
	allowNet := fs.Bool("allow-outbound-network", false, "Allow outbound HTTP requests from http_request()")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	if _, err := vm.ParseEvalProfile(*profile, vm.ProfilePipelineV1); err != nil {
		_, _ = fmt.Fprintf(stderr, "invalid --profile: %v\n", err)
		return 2
	}

	baseSrc, _, err := readScriptInput(*scriptPath, "", fs.Args(), stdin)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return 2
	}

	var newSrc string
	if p := strings.TrimSpace(*newScriptPath); p != "" {
		raw, rErr := readBoundedFile(p, maxCLIScriptBytes)
		if rErr != nil {
			_, _ = fmt.Fprintf(stderr, "read --new-script %q: %v\n", p, rErr)
			return 2
		}
		newSrc = string(raw)
	}

	inputs, err := loadInputsBatch(*inputsPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "load --inputs: %v\n", err)
		return 2
	}

	var wave1Ptr *bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "wave1" {
			v := *wave1
			wave1Ptr = &v
		}
	})

	eng := pldebug.NewFullEngine(pldebug.FullEngineOptions{
		DefaultFuel:          *fuel,
		MaxStringBytes:       *maxStrBytes,
		AllowOutboundNetwork: *allowNet,
	})
	res := eng.OracleDiff(inspect.OracleDiffRequest{
		Script:    baseSrc,
		NewScript: newSrc,
		Inputs:    inputs,
		Profile:   *profile,
		Wave1:     wave1Ptr,
		Fuel:      *fuel,
	})

	if err := writeJSONOut(stdout, res); err != nil {
		_, _ = fmt.Fprintf(stderr, "encode JSON oracle diff: %v\n", err)
		return 1
	}
	if !res.OK || res.Mismatches > 0 {
		return 1
	}
	return 0
}

func runUI(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("ui", flag.ContinueOnError)
	fs.SetOutput(stderr)

	addr := fs.String("addr", pldebug.DefaultPlaygroundAddr, "Loopback HTTP listen address")
	allowNonLoopback := fs.Bool("allow-non-loopback", false, "Allow binding to non-loopback network interfaces")
	fuel := fs.Int64("fuel", pldebug.DefaultFuel, "Default VM fuel budget")
	maxSteps := fs.Int("max-steps", pldebug.DefaultMaxSteps, "Default max recorded trace steps")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	srv, err := pldebug.NewFullPlaygroundServer(pldebug.PlaygroundOptions{
		Addr:             *addr,
		AllowNonLoopback: *allowNonLoopback,
		DefaultFuel:      *fuel,
		DefaultMaxSteps:  *maxSteps,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "playground config error: %v\n", err)
		return 2
	}

	err = srv.ListenAndServe(ctx, func(boundAddr string) {
		_, _ = fmt.Fprintf(stderr, "pipeline-debug playground listening on http://%s (120 builtins)\n", boundAddr)
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "playground server error: %v\n", err)
		return 1
	}
	return 0
}

func readScriptInput(scriptFlag, nameFlag string, positional []string, stdin io.Reader) (string, string, error) {
	path := strings.TrimSpace(scriptFlag)
	if path == "" && len(positional) > 0 {
		path = positional[0]
	}
	name := strings.TrimSpace(nameFlag)

	if path == "" || path == "-" {
		srcBytes, err := readBoundedScript(stdin, maxCLIScriptBytes)
		if err != nil {
			return "", "", fmt.Errorf("read stdin: %w", err)
		}
		if name == "" {
			name = "stdin.p"
		}
		return string(srcBytes), name, nil
	}

	srcBytes, err := readBoundedFile(path, maxCLIScriptBytes)
	if err != nil {
		return "", "", fmt.Errorf("read script %q: %w", path, err)
	}
	if name == "" {
		name = path
	}
	return string(srcBytes), name, nil
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	if fi, statErr := f.Stat(); statErr == nil && fi.Size() > maxBytes {
		return nil, fmt.Errorf("script size %d bytes exceeds limit %d bytes", fi.Size(), maxBytes)
	}
	return readBoundedScript(f, maxBytes)
}

func readBoundedScript(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("script exceeds maximum allowed size of %d bytes", maxBytes)
	}
	return data, nil
}

func loadJSONArg(arg string) (json.RawMessage, error) {
	trimmed := strings.TrimSpace(arg)
	if trimmed == "" {
		return json.RawMessage(`{}`), nil
	}
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "\"") {
		return json.RawMessage(trimmed), nil
	}
	data, err := readBoundedFile(trimmed, maxCLIScriptBytes)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(bytes.TrimSpace(data)), nil
}

func loadInputsBatch(path string) ([]json.RawMessage, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return []json.RawMessage{json.RawMessage(`{}`)}, nil
	}
	var data []byte
	if strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{") {
		data = []byte(trimmed)
	} else {
		var err error
		data, err = readBoundedFile(trimmed, maxCLIScriptBytes)
		if err != nil {
			return nil, err
		}
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil, fmt.Errorf("empty inputs payload")
	}

	if data[0] == '[' {
		var arr []json.RawMessage
		if err := json.Unmarshal(data, &arr); err != nil {
			return nil, fmt.Errorf("parse JSON array: %w", err)
		}
		return arr, nil
	}

	// Single JSON object vs NDJSON lines.
	var single map[string]any
	if err := json.Unmarshal(data, &single); err == nil {
		return []json.RawMessage{json.RawMessage(data)}, nil
	}

	var out []json.RawMessage
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), int(maxCLIScriptBytes))
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		cp := make([]byte, len(line))
		copy(cp, line)
		out = append(out, json.RawMessage(cp))
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func writeJSONOut(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func parseRiskRank(risk string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(risk)) {
	case "low":
		return 0, true
	case "medium":
		return 1, true
	case "high":
		return 2, true
	case "critical":
		return 3, true
	default:
		return -1, false
	}
}
