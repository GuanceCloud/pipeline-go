// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"maps"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
)

var (
	profileFuncsLegacy map[string]*runtimev2.Fn
	profileFuncsDetect map[string]*runtimev2.Fn
	profileFuncsJudge  map[string]*runtimev2.Fn
	profileFuncsReplay map[string]*runtimev2.Fn
	profileFuncsShadow map[string]*runtimev2.Fn
)

func init() {
	detectDeniedFuncs := map[string]struct{}{
		FnPushLogDesc.Name:     {},
		FnHTTPRequestDesc.Name: {},
		FnCallFuncDesc.Name:    {},
	}

	judgeDeniedFuncs := map[string]struct{}{
		FnStatePutDesc.Name:        {},
		FnStateDelDesc.Name:        {},
		FnModelEvalUpdateDesc.Name: {},
		FnSignalEmitDesc.Name:      {},
		FnHTTPRequestDesc.Name:     {},
		FnCallFuncDesc.Name:        {},
		FnPushLogDesc.Name:         {},
		FnTriggerDesc.Name:         {},
	}

	isolatedDeniedFuncs := map[string]struct{}{
		FnHTTPRequestDesc.Name: {},
		FnCallFuncDesc.Name:    {},
	}

	profileFuncsLegacy = buildProfileFuncs(Funcs, nil, nil)
	profileFuncsDetect = buildProfileFuncs(Funcs, statefulFuncs, detectDeniedFuncs)
	profileFuncsJudge = buildProfileFuncs(Funcs, statefulFuncs, judgeDeniedFuncs)
	profileFuncsReplay = buildProfileFuncs(Funcs, statefulFuncs, isolatedDeniedFuncs)
	profileFuncsShadow = buildProfileFuncs(Funcs, statefulFuncs, isolatedDeniedFuncs)
}

// buildProfileFuncs merges base and extra function tables excluding denied
// names while preserving exact *runtimev2.Fn pointer identity so VM registry
// promotion checks and ProgramCache fingerprinting remain consistent.
func buildProfileFuncs(
	base map[string]*runtimev2.Fn,
	extra map[string]*runtimev2.Fn,
	excluded map[string]struct{},
) map[string]*runtimev2.Fn {
	dst := make(map[string]*runtimev2.Fn, len(base)+len(extra))
	for name, fn := range base {
		if _, skip := excluded[name]; skip {
			continue
		}
		dst[name] = fn
	}
	for name, fn := range extra {
		if _, skip := excluded[name]; skip {
			continue
		}
		dst[name] = fn
	}
	return dst
}

func profileFuncsInternal(p execctx.ExecutionProfile) map[string]*runtimev2.Fn {
	switch p {
	case execctx.ProfileLegacy:
		return profileFuncsLegacy
	case execctx.ProfileDetect:
		return profileFuncsDetect
	case execctx.ProfileJudge:
		return profileFuncsJudge
	case execctx.ProfileReplay:
		return profileFuncsReplay
	case execctx.ProfileShadow:
		return profileFuncsShadow
	default:
		return nil
	}
}

func cloneFnMap(src map[string]*runtimev2.Fn) map[string]*runtimev2.Fn {
	dst := make(map[string]*runtimev2.Fn, len(src))
	for k, v := range src {
		dst[k] = cloneFn(v)
	}
	return dst
}

func cloneFn(fn *runtimev2.Fn) *runtimev2.Fn {
	if fn == nil {
		return nil
	}
	cp := *fn
	if fn.Cat != nil {
		cp.Cat = append([]string(nil), fn.Cat...)
	}
	cp.Desc.Params = cloneParams(fn.Desc.Params)
	cp.Desc.Returns = cloneParams(fn.Desc.Returns)
	return &cp
}

func cloneParams(src []*runtimev2.Param) []*runtimev2.Param {
	if src == nil {
		return nil
	}
	dst := make([]*runtimev2.Param, len(src))
	for i, p := range src {
		if p == nil {
			continue
		}
		pCopy := *p
		if p.Typs != nil {
			pCopy.Typs = append([]ast.DType(nil), p.Typs...)
		}
		dst[i] = &pCopy
	}
	return dst
}

// FuncsForProfile returns a shallow copy of the immutable internal function
// table for the given ExecutionProfile, preserving exact *runtimev2.Fn pointer
// identity for VM registry promotion and ProgramCache fingerprinting.
// Unknown profiles fail closed with an empty map.
func FuncsForProfile(p execctx.ExecutionProfile) map[string]*runtimev2.Fn {
	internal := profileFuncsInternal(p)
	if len(internal) == 0 {
		return map[string]*runtimev2.Fn{}
	}
	return maps.Clone(internal)
}

// ExportProfileFuncsForDocs returns a deep-copied function table safe for
// doc/inspection endpoints that may traverse or annotate Fn/Param metadata.
func ExportProfileFuncsForDocs(p execctx.ExecutionProfile) map[string]*runtimev2.Fn {
	internal := profileFuncsInternal(p)
	if len(internal) == 0 {
		return map[string]*runtimev2.Fn{}
	}
	return cloneFnMap(internal)
}
