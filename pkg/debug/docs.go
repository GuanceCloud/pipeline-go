// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2025-present Guance, Inc.

package debug

import (
	"sort"
	"strings"
	"sync"

	arbfuncs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	ptfuncs "github.com/GuanceCloud/pipeline-go/ptinput/funcs"
	"github.com/GuanceCloud/platypus/pkg/inspect"
)

var (
	fullBuiltinDocsOnce sync.Once
	fullBuiltinDocs     []inspect.BuiltinDoc
)

// FullBuiltinDocs returns documentation entries for all 120 real Guance Cloud
// builtins (76 Pipeline v1 + 44 Arbiter v2), extracted from ptinput/funcs and
// pkg/arbiter/builtin-funcs with their exact VM effect flags and signatures.
func FullBuiltinDocs() []inspect.BuiltinDoc {
	fullBuiltinDocsOnce.Do(func() {
		fullBuiltinDocs = buildFullBuiltinDocs()
	})
	cp := make([]inspect.BuiltinDoc, len(fullBuiltinDocs))
	copy(cp, fullBuiltinDocs)
	return cp
}

func buildFullBuiltinDocs() []inspect.BuiltinDoc {
	pipeReg := ptfuncs.DefaultPipelineVMRegistry()
	arbReg := arbfuncs.BuildArbiterVMRegistry(nil)

	docs := make([]inspect.BuiltinDoc, 0, len(ptfuncs.FuncsMap)+len(arbfuncs.Funcs))

	// 1. All 76 Pipeline v1 builtins from ptinput/funcs.
	pipeNames := make([]string, 0, len(ptfuncs.FuncsMap))
	for name := range ptfuncs.FuncsMap {
		pipeNames = append(pipeNames, name)
	}
	sort.Strings(pipeNames)

	for _, name := range pipeNames {
		sig, desc, cat := extractPipelineBuiltinDoc(name)
		effects := ""
		if spec, ok := pipeReg.Lookup(name); ok && spec != nil {
			effects = spec.Effects.String()
		}
		docs = append(docs, inspect.BuiltinDoc{
			Name:        name,
			Profile:     "pipeline",
			Signature:   sig,
			Description: desc,
			Effects:     effects,
			Category:    cat,
		})
	}

	// 2. All 44 Arbiter v2 builtins from pkg/arbiter/builtin-funcs.
	arbNames := make([]string, 0, len(arbfuncs.Funcs))
	for name := range arbfuncs.Funcs {
		arbNames = append(arbNames, name)
	}
	sort.Strings(arbNames)

	for _, name := range arbNames {
		fn := arbfuncs.Funcs[name]
		sig := name + "()"
		desc := ""
		if fn != nil {
			if s := strings.TrimSpace(fn.Desc.Signature()); s != "" {
				sig = s
			}
			desc = strings.TrimSpace(fn.Desc.Desc)
		}
		if desc == "" {
			desc = "Arbiter builtin function " + name + "."
		}
		effects := ""
		if spec, ok := arbReg.Lookup(name); ok && spec != nil {
			effects = spec.Effects.String()
		}
		docs = append(docs, inspect.BuiltinDoc{
			Name:        name,
			Profile:     "arbiter",
			Signature:   sig,
			Description: desc,
			Effects:     effects,
			Category:    classifyArbiterCategory(name),
		})
	}

	sort.Slice(docs, func(i, j int) bool {
		if docs[i].Name != docs[j].Name {
			return docs[i].Name < docs[j].Name
		}
		return docs[i].Profile < docs[j].Profile
	})
	return docs
}

func extractPipelineBuiltinDoc(name string) (sig, desc, category string) {
	// Look up English doc first, falling back to Chinese doc.
	docKey := name + "()"
	plDoc := ptfuncs.PipelineFunctionDocsEN[docKey]
	if plDoc == nil {
		plDoc = ptfuncs.PipelineFunctionDocs[docKey]
	}

	if plDoc != nil {
		sig, desc = parsePLDocMarkdown(plDoc.Doc)
		if plDoc.Prototype != "" {
			sig = cleanDocText(plDoc.Prototype)
		}
		if plDoc.Description != "" {
			desc = cleanDocText(plDoc.Description)
		}
		category = extractPLDocCategory(plDoc)
	}

	// Explicit fallbacks for legacy/alias builtins not listed in PipelineFunctionDocs.
	switch name {
	case "default_time_with_fmt":
		if sig == "" {
			sig = "fn default_time_with_fmt(key, go_time_fmt: str, timezone?: str)"
		}
		if desc == "" {
			desc = "Parse a formatted time string field using a Go time layout into Unix nanoseconds (int64) and write it back to key (updating the point timestamp when key is \"time\")."
		}
		if category == "" {
			category = "time"
		}
	case "vaild_json":
		if sig == "" {
			sig = "fn vaild_json(val: str) -> bool"
		}
		if desc == "" {
			desc = "Historical spelling alias of valid_json(); checks whether a string is valid JSON."
		}
		if category == "" {
			category = "json"
		}
	}

	if sig == "" {
		sig = "fn " + name + "(...)"
	}
	if desc == "" {
		desc = "Pipeline builtin function " + name + "."
	}
	if category == "" {
		category = classifyPipelineCategory(name)
	}
	return sig, desc, category
}

func parsePLDocMarkdown(md string) (sig, desc string) {
	if md == "" {
		return "", ""
	}
	md = strings.ReplaceAll(md, "\r\n", "\n")
	for _, line := range strings.Split(md, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "Function prototype:"):
			sig = cleanDocText(strings.TrimPrefix(trimmed, "Function prototype:"))
		case strings.HasPrefix(trimmed, "函数原型："):
			if sig == "" {
				sig = cleanDocText(strings.TrimPrefix(trimmed, "函数原型："))
			}
		case strings.HasPrefix(trimmed, "Function description:"):
			desc = cleanDocText(strings.TrimPrefix(trimmed, "Function description:"))
		case strings.HasPrefix(trimmed, "函数说明："):
			if desc == "" {
				desc = cleanDocText(strings.TrimPrefix(trimmed, "函数说明："))
			}
		}
		if sig != "" && desc != "" {
			break
		}
	}
	return sig, desc
}

func cleanDocText(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "`")
	return strings.TrimSpace(s)
}

func extractPLDocCategory(plDoc *ptfuncs.PLDoc) string {
	if plDoc == nil || len(plDoc.FnCategory) == 0 {
		return ""
	}
	for _, langKey := range []string{"en-US", "en", "zh-CN"} {
		if cats := plDoc.FnCategory[langKey]; len(cats) > 0 && strings.TrimSpace(cats[0]) != "" {
			return normalizeCategoryName(cats[0])
		}
	}
	return ""
}

func normalizeCategoryName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.Contains(s, "grok") || strings.Contains(s, "regex"):
		return "grok"
	case strings.Contains(s, "json"):
		return "json"
	case strings.Contains(s, "time"):
		return "time"
	case strings.Contains(s, "point"):
		return "point"
	case strings.Contains(s, "string"):
		return "string"
	case strings.Contains(s, "network") || strings.Contains(s, "ip"):
		return "network"
	case strings.Contains(s, "type") || strings.Contains(s, "convert"):
		return "convert"
	case strings.Contains(s, "mask") || strings.Contains(s, "desensit") || strings.Contains(s, "security"):
		return "security"
	default:
		return s
	}
}

func classifyPipelineCategory(name string) string {
	switch name {
	case "grok", "add_pattern", "match", "kv_split":
		return "grok"
	case "json", "json_all", "load_json", "gjson", "valid_json", "vaild_json":
		return "json"
	case "add_key", "drop_key", "drop", "drop_origin_data", "get_key", "rename", "set_tag",
		"set_measurement", "pt_name", "create_point", "pt_kvs_set", "pt_kvs_set_map",
		"pt_kvs_get", "pt_kvs_del", "pt_kvs_keys", "setopt":
		return "point"
	case "datetime", "default_time", "default_time_with_fmt", "adjust_timezone",
		"parse_date", "parse_duration", "duration_precision", "timestamp":
		return "time"
	case "agg_create", "agg_metric", "point_window", "window_hit", "cache_get", "cache_set":
		return "state"
	case "geoip", "cidr", "http_request", "url_parse", "url_decode", "user_agent":
		return "network"
	case "cover", "sql_cover", "hash", "b64enc", "b64dec":
		return "security"
	case "use", "exit", "sample":
		return "control"
	default:
		return "string"
	}
}

func classifyArbiterCategory(name string) string {
	switch name {
	case "dql", "dql_series_get", "dql_series_first", "dql_timerange_get":
		return "dql"
	case "trigger", "setopt":
		return "alert"
	case "push_log":
		return "logging"
	case "grok", "match", "replace":
		return "grok"
	case "load_json", "dump_json", "valid_json", "gjson":
		return "json"
	case "cidr", "geoip", "http_request", "call_func", "url_parse", "url_decode", "user_agent":
		return "network"
	case "parse_date", "parse_duration", "time_now":
		return "time"
	case "b64enc", "b64dec", "hash", "sql_cover":
		return "security"
	case "append", "delete", "len":
		return "container"
	case "printf":
		return "debug"
	case "exit", "value_type", "cast":
		return "core"
	default:
		return "string"
	}
}
