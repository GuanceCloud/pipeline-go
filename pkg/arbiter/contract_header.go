// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package arbiter

import (
	"fmt"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/contract"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
)

func headerProfileCompatible(contractProfile, callerProfile execctx.ExecutionProfile) bool {
	if callerProfile == "" || callerProfile == contractProfile {
		return true
	}
	switch contractProfile {
	case execctx.ProfileDetect:
		return callerProfile == execctx.ProfileJudge ||
			callerProfile == execctx.ProfileReplay ||
			callerProfile == execctx.ProfileShadow
	case execctx.ProfileReplay, execctx.ProfileShadow:
		return callerProfile == execctx.ProfileJudge
	default:
		return false
	}
}

// CompileWithContractHeader extracts any embedded `# @arbiter-contract` YAML
// header from script, statically checks the script against that contract via
// contract.CheckScript, binds the contract's Execution.Profile and Digest, and
// compiles the script.
//
// When no header is present, it delegates directly to Compile(name, script, opt...)
// and returns (compiled, nil, nil). Any malformed header, profile escalation or
// digest conflict with caller options, or static CheckScript failure fails closed.
func CompileWithContractHeader(name, script string, opt ...Opt) (*CompiledScript, *contract.Contract, error) {
	c, found, err := contract.ExtractHeaderContract(script)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		cs, err := Compile(name, script, opt...)
		if err != nil {
			return nil, nil, err
		}
		return cs, nil, nil
	}

	preCfg, _, err := configure(nil, opt)
	if err != nil {
		return nil, nil, err
	}
	if preCfg.engine.Profile != "" && !headerProfileCompatible(c.Execution.Profile, preCfg.engine.Profile) {
		return nil, nil, fmt.Errorf(
			"arbiter compile: profile mismatch: caller profile %q incompatible with header contract profile %q",
			preCfg.engine.Profile, c.Execution.Profile,
		)
	}

	digest := c.Digest()
	if preCfg.engine.ContractDigest != "" && digest != "" && preCfg.engine.ContractDigest != digest {
		return nil, nil, fmt.Errorf("arbiter compile: contract digest mismatch with header contract")
	}

	effectiveOpts := make([]Opt, 0, len(opt)+2)
	if preCfg.engine.Profile == "" {
		effectiveOpts = append(effectiveOpts, WithProfile(c.Execution.Profile))
	}
	if digest != "" {
		effectiveOpts = append(effectiveOpts, WithContractDigest(digest))
	}
	effectiveOpts = append(effectiveOpts, opt...)

	cfg, _, err := configure(nil, effectiveOpts)
	if err != nil {
		return nil, nil, err
	}
	if report := contract.CheckScript(c, script, cfg.Fn); !report.Valid {
		if len(report.Issues) > 0 {
			return nil, nil, fmt.Errorf(
				"arbiter compile: contract check failed (%s): %s",
				report.Issues[0].Code, report.Issues[0].Message,
			)
		}
		return nil, nil, fmt.Errorf("arbiter compile: contract check failed")
	}

	cs, err := Compile(name, script, effectiveOpts...)
	if err != nil {
		return nil, nil, err
	}
	return cs, c, nil
}
