// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package manager for managing pipeline scripts
package manager

import (
	"github.com/GuanceCloud/cliutils/point"
)

func ptGetString(pt *point.Point, k string) (string, bool) {
	if kv := pt.KVs().Get(k); kv != nil {
		if s, ok := kv.Val.(*point.Field_S); ok {
			return s.S, true
		}
	}
	return "", false
}

func _rumSName(pt *point.Point) string {
	if rumID, ok := ptGetString(pt, "app_id"); ok {
		return rumID + "_" + pt.Name()
	}
	return ""
}

func _llmSName(pt *point.Point) string {
	if appID, ok := ptGetString(pt, "app_id"); ok {
		return appID + "_" + pt.Name()
	}
	return ""
}

func _securitySName(pt *point.Point) string {
	if cat, ok := ptGetString(pt, "category"); ok {
		return cat
	}
	return ""
}

func _apmSName(pt *point.Point) string {
	if svc, ok := ptGetString(pt, "service"); ok {
		return svc
	}
	return ""
}

func _eventSName(pt *point.Point) string {
	if cat, ok := ptGetString(pt, "df_source"); ok {
		return cat
	}
	return ""
}

func _defaultCatSName(pt *point.Point) string {
	return pt.Name()
}

func ScriptName(relation *ScriptRelation, cat point.Category, pt *point.Point, scriptMap map[string]string) (string, bool) {
	if pt == nil {
		return "", false
	}

	var scriptName string

	// built-in rules last
	switch cat { //nolint:exhaustive
	case point.RUM:
		scriptName = _rumSName(pt)
	case point.LLM:
		scriptName = _llmSName(pt)
	case point.Security:
		scriptName = _securitySName(pt)
	case point.Tracing, point.Profiling:
		scriptName = _apmSName(pt)
	case point.KeyEvent:
		scriptName = _eventSName(pt)
	default:
		scriptName = _defaultCatSName(pt)
	}

	if scriptName == "" {
		return "", false
	}

	// remote relation first
	if relation != nil {
		if sName, ok := relation.Query(cat, scriptName); ok {
			return sName, true
		}
	}

	// config rules second
	if sName, ok := scriptMap[scriptName]; ok {
		switch sName {
		case "-":
			return "", false
		case "":
		default:
			return sName, true
		}
	}

	// built-in rule last
	return scriptName + ".p", true
}
