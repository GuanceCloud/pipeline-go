// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

// Command pipeline-debug provides local static inspection (with Grok NFA audit),
// a full 120-builtin stdio MCP server, and a loopback local Web Playground UI
// for Guance Cloud Pipeline and Arbiter scripts.
package main

import (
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
	"github.com/GuanceCloud/platypus/pkg/vm"
)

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
	case "mcp":
		return runMCP(ctx, args[1:], stdin, stdout, stderr)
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
  inspect   Statically inspect a Pipeline or Arbiter script (diagnostics, ABI, keys,
            effects, disassembly, SSA IR, and Grok NFA risk audit) as JSON.
  mcp       Run the full 120-builtin (76 Pipeline + 44 Arbiter) stdio MCP server.
  ui        Start the local Web Playground UI (loopback 127.0.0.1:8788 by default)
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

	path := strings.TrimSpace(*scriptPath)
	if path == "" && fs.NArg() > 0 {
		path = fs.Arg(0)
	}

	var (
		srcBytes []byte
		err      error
		name     = strings.TrimSpace(*nameFlag)
	)
	const maxInspectScriptBytes = 4 << 20 // 4 MiB hard cap
	if path == "" || path == "-" {
		srcBytes, err = readBoundedScript(stdin, maxInspectScriptBytes)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "read stdin: %v\n", err)
			return 2
		}
		if name == "" {
			name = "stdin.p"
		}
	} else {
		f, openErr := os.Open(path)
		if openErr != nil {
			_, _ = fmt.Fprintf(stderr, "read script %q: %v\n", path, openErr)
			return 2
		}
		if fi, statErr := f.Stat(); statErr == nil && fi.Size() > maxInspectScriptBytes {
			_ = f.Close()
			_, _ = fmt.Fprintf(stderr, "read script %q: script size %d bytes exceeds limit %d bytes\n", path, fi.Size(), maxInspectScriptBytes)
			return 2
		}
		srcBytes, err = readBoundedScript(f, maxInspectScriptBytes)
		_ = f.Close()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "read script %q: %v\n", path, err)
			return 2
		}
		if name == "" {
			name = path
		}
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
		Script:        string(srcBytes),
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

	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(report); err != nil {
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

func runMCP(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fuel := fs.Int64("fuel", pldebug.DefaultFuel, "Default VM fuel budget")
	maxSteps := fs.Int("max-steps", pldebug.DefaultMaxSteps, "Default max recorded trace steps")
	maxStrBytes := fs.Int("max-string-bytes", pldebug.DefaultMaxStringBytes, "Max VM string allocation budget in bytes")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	srv := pldebug.NewFullMCPServer(pldebug.FullMCPOptions{
		DefaultFuel:     *fuel,
		DefaultMaxSteps: *maxSteps,
		MaxStringBytes:  *maxStrBytes,
	})
	if err := srv.Serve(ctx, stdin, stdout); err != nil && err != context.Canceled {
		_, _ = fmt.Fprintf(stderr, "mcp server error: %v\n", err)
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
