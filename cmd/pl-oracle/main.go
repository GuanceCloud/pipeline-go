// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/GuanceCloud/cliutils/point"
	"github.com/GuanceCloud/pipeline-go/internal/oracle"
)

func main() {
	dir := flag.String("dir", "", "directory containing .p pipeline scripts to verify")
	message := flag.String("message", `{"status":200,"msg":"ok"}`, "sample message field for corpus scripts")
	flag.Parse()

	if *dir == "" {
		fmt.Fprintln(os.Stderr, "usage: pl-oracle -dir <scripts-dir> [-message <sample>]")
		os.Exit(2)
	}

	matches, err := filepath.Glob(filepath.Join(*dir, "*.p"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "glob error: %v\n", err)
		os.Exit(1)
	}

	cases := make([]oracle.PipelineCase, 0, len(matches))
	for _, fp := range matches {
		src, err := os.ReadFile(fp)
		if err != nil {
			fmt.Fprintf(os.Stderr, "read %s: %v\n", fp, err)
			os.Exit(1)
		}
		name := filepath.Base(fp)
		cases = append(cases, oracle.PipelineCase{
			ID:          name,
			EntryScript: name,
			Scripts:     map[string]string{name: string(src)},
			Category:    point.Logging,
			Measurement: "oracle_check",
			Fields:      map[string]any{"message": *message},
		})
	}

	ref := oracle.LegacyPipelineBackend{}
	rep := oracle.RunPipelineCorpus(context.Background(), ref, []oracle.PipelineBackend{ref}, cases)
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(rep)
	if rep.Failed > 0 {
		os.Exit(1)
	}
}
