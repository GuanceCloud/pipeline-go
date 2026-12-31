// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package contract

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
)

const (
	// Hard resource bounds enforced by the contract static checker.
	MaxWindowBuckets          = 288
	MaxExactDistinctMembers   = 10000
	MaxCategoryFreqCategories = 256
	MaxRollingWindowBuckets   = 288
	MaxRollingDistinctProduct = 24576
	MinHLLPrecision           = 8
	MaxHLLPrecision           = 14
	MinContextualMaxContexts  = 2
	MaxContextualMaxContexts  = 64
	MinQuantileCentroids      = 8
	MaxQuantileCentroids      = 512
	MaxSignalHops             = 2
	MaxASTNodes               = 50000
	MaxASTDepth               = 128

	LayerContract  = "contract"
	LayerSyntax    = "syntax"
	LayerAST       = "ast"
	LayerProfile   = "profile"
	LayerReference = "reference"

	SeverityError   = "error"
	SeverityWarning = "warning"
)

// Issue describes a single validation or static analysis finding.
type Issue struct {
	Layer    string `json:"layer"`
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

// CheckReport aggregates validation findings for a contract and optional script.
type CheckReport struct {
	Valid  bool    `json:"valid"`
	Issues []Issue `json:"issues,omitempty"`
}

func newReport() *CheckReport {
	return &CheckReport{Valid: true}
}

func (r *CheckReport) addError(layer, code, format string, args ...any) {
	r.Valid = false
	r.Issues = append(r.Issues, Issue{
		Layer:    layer,
		Code:     code,
		Severity: SeverityError,
		Message:  fmt.Sprintf(format, args...),
	})
}

var judgeForbiddenFuncs = map[string]struct{}{
	"state_put":         {},
	"state_del":         {},
	"model_eval_update": {},
	"signal_emit":       {},
	"http_request":      {},
	"call_func":         {},
}

// ValidateContract statically validates a Contract's profile, bounds, anti-loop
// limits, and profile-specific write restrictions.
func ValidateContract(c *Contract) *CheckReport {
	report := newReport()
	if c == nil {
		report.addError(LayerContract, "CONTRACT_NIL", "contract must not be nil")
		return report
	}

	if !c.Execution.Profile.Valid() {
		report.addError(LayerContract, "INVALID_PROFILE",
			"unsupported execution profile %q (expected legacy|detect|judge|replay|shadow)",
			c.Execution.Profile)
	}

	if c.Execution.Interval != "" {
		if ms, err := ParseDurationMS(c.Execution.Interval); err != nil || ms <= 0 {
			report.addError(LayerContract, "INVALID_INTERVAL",
				"execution.interval %q must be a positive duration", c.Execution.Interval)
		}
	}
	if c.Execution.AllowedLateness != "" {
		if ms, err := ParseDurationMS(c.Execution.AllowedLateness); err != nil || ms < 0 {
			report.addError(LayerContract, "INVALID_ALLOWED_LATENESS",
				"execution.allowed_lateness %q must be a non-negative duration", c.Execution.AllowedLateness)
		}
	}

	validateState(c, report)
	validateWindows(c, report)
	validateModels(c, report)
	validateDrifts(c, report)
	validateOutputs(c, report)

	return report
}

func validateState(c *Contract, report *CheckReport) {
	if c.State.TTL != "" {
		if ms, err := ParseDurationMS(c.State.TTL); err != nil || ms <= 0 {
			report.addError(LayerContract, "INVALID_STATE_TTL",
				"state.ttl %q must be a positive duration", c.State.TTL)
		}
	}
	if c.State.TTLMode != "" {
		if _, err := ParseTTLMode(c.State.TTLMode); err != nil {
			report.addError(LayerContract, "INVALID_STATE_TTL_MODE",
				"state.ttl_mode %q must be one of sliding|fixed|none", c.State.TTLMode)
		}
	}
	if c.State.MaxKeys < 0 {
		report.addError(LayerContract, "INVALID_STATE_MAX_KEYS",
			"state.max_keys (%d) must be non-negative", c.State.MaxKeys)
	}
	if c.State.MaxBytes < 0 {
		report.addError(LayerContract, "INVALID_STATE_MAX_BYTES",
			"state.max_bytes (%d) must be non-negative", c.State.MaxBytes)
	}

	if c.Execution.Profile == execctx.ProfileJudge && stateDeclaresWrite(c.State) {
		report.addError(LayerProfile, "JUDGE_STATE_WRITE_FORBIDDEN",
			"judge profile cannot declare mutable state writes (state ttl/max_keys/max_bytes/writable)")
	}
}

func stateDeclaresWrite(st StateSpec) bool {
	return (st.Writable != nil && *st.Writable) || st.MaxKeys > 0 || st.MaxBytes > 0 || st.TTL != "" || st.TTLMode != ""
}

func gateDeclaresWrite(g *GateSpec) bool {
	if g == nil {
		return false
	}
	if g.AllowUpdate != nil && !*g.AllowUpdate {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(g.Mode), "readonly") {
		return false
	}
	return true
}

func validateWindows(c *Contract, report *CheckReport) {
	names := sortedKeys(c.Windows)
	for _, name := range names {
		w := c.Windows[name]
		durMS, durErr := ParseDurationMS(w.Duration)
		if durErr != nil || durMS <= 0 {
			report.addError(LayerContract, "INVALID_WINDOW_DURATION",
				"window %q has invalid duration %q", name, w.Duration)
		}

		switch w.Type {
		case "sum":
			resMS, resErr := ParseDurationMS(w.Resolution)
			if resErr != nil || resMS <= 0 {
				report.addError(LayerContract, "INVALID_WINDOW_RESOLUTION",
					"sum window %q has invalid resolution %q", name, w.Resolution)
				continue
			}
			if durErr == nil && durMS > 0 {
				if resMS > durMS {
					report.addError(LayerContract, "WINDOW_RESOLUTION_EXCEEDS_DURATION",
						"sum window %q resolution (%s) exceeds duration (%s)", name, w.Resolution, w.Duration)
					continue
				}
				buckets := ceilDiv(durMS, resMS)
				if buckets > MaxWindowBuckets {
					report.addError(LayerContract, "WINDOW_BUCKETS_EXCEEDED",
						"sum window %q requires %d buckets (%s / %s), exceeding limit %d",
						name, buckets, w.Duration, w.Resolution, MaxWindowBuckets)
				}
			}

		case "exact_distinct":
			if w.MaxMembers <= 0 || w.MaxMembers > MaxExactDistinctMembers {
				report.addError(LayerContract, "WINDOW_MAX_MEMBERS_INVALID",
					"exact_distinct window %q max_members (%d) must be in (0, %d]",
					name, w.MaxMembers, MaxExactDistinctMembers)
			}
			if w.Resolution != "" {
				resMS, resErr := ParseDurationMS(w.Resolution)
				if resErr != nil || resMS <= 0 {
					report.addError(LayerContract, "INVALID_WINDOW_RESOLUTION",
						"exact_distinct window %q has invalid resolution %q", name, w.Resolution)
				} else if durErr == nil && durMS > 0 {
					if resMS > durMS {
						report.addError(LayerContract, "WINDOW_RESOLUTION_EXCEEDS_DURATION",
							"exact_distinct window %q resolution (%s) exceeds duration (%s)",
							name, w.Resolution, w.Duration)
					} else if buckets := ceilDiv(durMS, resMS); buckets > MaxWindowBuckets {
						report.addError(LayerContract, "WINDOW_BUCKETS_EXCEEDED",
							"exact_distinct window %q requires %d buckets, exceeding limit %d",
							name, buckets, MaxWindowBuckets)
					}
				}
			}

		default:
			report.addError(LayerContract, "INVALID_WINDOW_TYPE",
				"window %q has unsupported type %q (expected sum|exact_distinct)", name, w.Type)
		}
	}
}

func validateModels(c *Contract, report *CheckReport) {
	modelNames := sortedKeys(c.Models)
	for _, modelName := range modelNames {
		m := c.Models[modelName]

		if c.Execution.Profile == execctx.ProfileJudge && gateDeclaresWrite(m.Gate) {
			report.addError(LayerProfile, "JUDGE_GATE_WRITE_FORBIDDEN",
				"judge profile cannot declare baseline update gate on model %q", modelName)
		}

		if m.Gate != nil {
			mode := strings.ToLower(strings.TrimSpace(m.Gate.Mode))
			switch mode {
			case "", "normal", "readonly", "block":
			default:
				report.addError(LayerContract, "INVALID_GATE_MODE",
					"model %q gate.mode %q must be one of normal|readonly|block", modelName, m.Gate.Mode)
			}
			if m.Gate.MaxAnomalyScore != nil {
				v := *m.Gate.MaxAnomalyScore
				if math.IsNaN(v) || math.IsInf(v, 0) || v < 0.0 || v > 1.0 {
					report.addError(LayerContract, "INVALID_GATE_MAX_ANOMALY_SCORE",
						"model %q gate.max_anomaly_score (%v) must be finite and in [0.0, 1.0]", modelName, v)
				}
			}
			if m.Gate.SkipOnAlert {
				report.addError(LayerContract, "UNSUPPORTED_GATE_FIELD",
					"model %q gate.skip_on_alert is not supported", modelName)
			}
			if strings.TrimSpace(m.Gate.MinInterval) != "" {
				report.addError(LayerContract, "UNSUPPORTED_GATE_FIELD",
					"model %q gate.min_interval is not supported", modelName)
			}
			if strings.TrimSpace(m.Gate.QuarantineTTL) != "" {
				report.addError(LayerContract, "UNSUPPORTED_GATE_FIELD",
					"model %q gate.quarantine_ttl is not supported", modelName)
			}
		}

		featureNames := sortedKeys(m.Features)
		for _, featName := range featureNames {
			f := m.Features[featName]
			if f.Type != "" && !isSupportedFeatureType(f.Type) {
				report.addError(LayerContract, "INVALID_FEATURE_TYPE",
					"model %q feature %q has unsupported type %q",
					modelName, featName, f.Type)
			}
			if f.Direction != "" {
				switch f.Direction {
				case "both", "upper", "lower":
					if f.Direction != "both" && f.Type != "" && !featureTypeSupportsDirection(f.Type) {
						report.addError(LayerContract, "INVALID_FEATURE_DIRECTION",
							"model %q feature %q direction %q is not supported for type %q",
							modelName, featName, f.Direction, f.Type)
					}
				default:
					report.addError(LayerContract, "INVALID_FEATURE_DIRECTION",
						"model %q feature %q has invalid direction %q (expected both|upper|lower)",
						modelName, featName, f.Direction)
				}
			}
			if f.GateBehavior != "" {
				switch f.GateBehavior {
				case "normal", "block":
				case "window_only":
					if f.Type != "" && f.Type != "rolling_window" && f.Type != "rolling_distinct" {
						report.addError(LayerContract, "INVALID_FEATURE_GATE_BEHAVIOR",
							"model %q feature %q gate_behavior 'window_only' is only valid for rolling_window and rolling_distinct (got %q)",
							modelName, featName, f.Type)
					}
				default:
					report.addError(LayerContract, "INVALID_FEATURE_GATE_BEHAVIOR",
						"model %q feature %q has invalid gate_behavior %q",
						modelName, featName, f.GateBehavior)
				}
			}
			if f.Weight != nil {
				w := *f.Weight
				if math.IsNaN(w) || math.IsInf(w, 0) || w < 0.0 || w > 1.0 {
					report.addError(LayerContract, "INVALID_FEATURE_WEIGHT",
						"model %q feature %q weight (%v) must be finite and in [0.0, 1.0]",
						modelName, featName, w)
				}
			}
			if f.ClampSigma != 0 {
				if math.IsNaN(f.ClampSigma) || math.IsInf(f.ClampSigma, 0) || f.ClampSigma < 1.0 {
					report.addError(LayerContract, "INVALID_FEATURE_CLAMP_SIGMA",
						"model %q feature %q clamp_sigma (%v) must be finite and >= 1.0",
						modelName, featName, f.ClampSigma)
				}
			}
			maxHalfLifeSecs := float64(MaxDurationMS) / 1000.0
			var parsedHalfLifeSecs *float64
			if f.HalfLife != "" {
				if ms, err := ParseDurationMS(f.HalfLife); err != nil || ms <= 0 {
					report.addError(LayerContract, "INVALID_FEATURE_HALFLIFE",
						"model %q feature %q half_life %q must be a positive duration",
						modelName, featName, f.HalfLife)
				} else {
					secs := float64(ms) / 1000.0
					parsedHalfLifeSecs = &secs
				}
			}
			if f.HalfLifeSecs != nil {
				hl := *f.HalfLifeSecs
				if math.IsNaN(hl) || math.IsInf(hl, 0) || hl <= 0.0 || hl > maxHalfLifeSecs {
					report.addError(LayerContract, "INVALID_FEATURE_HALFLIFE",
						"model %q feature %q half_life_secs (%v) must be finite and in (0, %v]",
						modelName, featName, hl, maxHalfLifeSecs)
				}
			}
			if f.DecayHalfLifeSecs != nil {
				hl := *f.DecayHalfLifeSecs
				if math.IsNaN(hl) || math.IsInf(hl, 0) || hl <= 0.0 || hl > maxHalfLifeSecs {
					report.addError(LayerContract, "INVALID_FEATURE_HALFLIFE",
						"model %q feature %q decay_half_life_secs (%v) must be finite and in (0, %v]",
						modelName, featName, hl, maxHalfLifeSecs)
				}
			}
			if parsedHalfLifeSecs != nil && f.HalfLifeSecs != nil && math.Abs(*parsedHalfLifeSecs-*f.HalfLifeSecs) > 1e-6 {
				report.addError(LayerContract, "MODEL_FEATURE_ALIAS_CONFLICT",
					"model %q feature %q specifies conflicting half_life (%s) and half_life_secs (%v)",
					modelName, featName, f.HalfLife, *f.HalfLifeSecs)
			}
			if parsedHalfLifeSecs != nil && f.DecayHalfLifeSecs != nil && math.Abs(*parsedHalfLifeSecs-*f.DecayHalfLifeSecs) > 1e-6 {
				report.addError(LayerContract, "MODEL_FEATURE_ALIAS_CONFLICT",
					"model %q feature %q specifies conflicting half_life (%s) and decay_half_life_secs (%v)",
					modelName, featName, f.HalfLife, *f.DecayHalfLifeSecs)
			}
			if f.HalfLifeSecs != nil && f.DecayHalfLifeSecs != nil && math.Abs(*f.HalfLifeSecs-*f.DecayHalfLifeSecs) > 1e-6 {
				report.addError(LayerContract, "MODEL_FEATURE_ALIAS_CONFLICT",
					"model %q feature %q specifies conflicting half_life_secs (%v) and decay_half_life_secs (%v)",
					modelName, featName, *f.HalfLifeSecs, *f.DecayHalfLifeSecs)
			}
			if f.MaxContexts != nil {
				mc := *f.MaxContexts
				if mc < MinContextualMaxContexts || mc > MaxContextualMaxContexts {
					report.addError(LayerContract, "MODEL_CONTEXTUAL_MAX_CONTEXTS_INVALID",
						"model %q feature %q max_contexts (%d) must be in [%d, %d]",
						modelName, featName, mc, MinContextualMaxContexts, MaxContextualMaxContexts)
				}
			}
			if f.MaxCentroids != nil {
				mc := *f.MaxCentroids
				if mc < MinQuantileCentroids || mc > MaxQuantileCentroids {
					report.addError(LayerContract, "MODEL_QUANTILE_MAX_CENTROIDS_INVALID",
						"model %q feature %q max_centroids (%d) must be in [%d, %d]",
						modelName, featName, mc, MinQuantileCentroids, MaxQuantileCentroids)
				}
			}
			if f.Buckets > 0 && f.NumBuckets > 0 && f.Buckets != f.NumBuckets {
				report.addError(LayerContract, "MODEL_FEATURE_ALIAS_CONFLICT",
					"model %q feature %q specifies conflicting buckets (%d) and num_buckets (%d)",
					modelName, featName, f.Buckets, f.NumBuckets)
			}
			if f.Exact > 0 && f.ExactThreshold > 0 && f.Exact != f.ExactThreshold {
				report.addError(LayerContract, "MODEL_FEATURE_ALIAS_CONFLICT",
					"model %q feature %q specifies conflicting exact (%d) and exact_threshold (%d)",
					modelName, featName, f.Exact, f.ExactThreshold)
			}
			if f.P > 0 && f.Precision > 0 && f.P != f.Precision {
				report.addError(LayerContract, "MODEL_FEATURE_ALIAS_CONFLICT",
					"model %q feature %q specifies conflicting p (%d) and precision (%d)",
					modelName, featName, f.P, f.Precision)
			}
			if f.MaxCategories > 0 && f.MaxEntries > 0 && f.MaxCategories != f.MaxEntries {
				report.addError(LayerContract, "MODEL_FEATURE_ALIAS_CONFLICT",
					"model %q feature %q specifies conflicting max_categories (%d) and max_entries (%d)",
					modelName, featName, f.MaxCategories, f.MaxEntries)
			}

			switch f.Type {
			case "hyperloglog":
				p := f.P
				if p == 0 {
					p = f.Precision
				}
				if p > 0 && (p < MinHLLPrecision || p > MaxHLLPrecision) {
					report.addError(LayerContract, "MODEL_HLL_PRECISION_INVALID",
						"model %q feature %q hyperloglog precision (%d) must be in [%d, %d]",
						modelName, featName, p, MinHLLPrecision, MaxHLLPrecision)
				}

			case "category_freq":
				maxCat := f.MaxCategories
				if f.MaxEntries < 0 || f.MaxEntries > maxCat {
					maxCat = f.MaxEntries
				}
				if f.MaxCategories < 0 || f.MaxEntries < 0 || maxCat > MaxCategoryFreqCategories {
					report.addError(LayerContract, "MODEL_CATEGORY_FREQ_EXCEEDED",
						"model %q feature %q category_freq max_categories (%d) must be in [0, %d]",
						modelName, featName, maxCat, MaxCategoryFreqCategories)
				}

			case "rolling_window":
				buckets, err := resolveFeatureBuckets(f)
				if err != nil {
					report.addError(LayerContract, "MODEL_ROLLING_WINDOW_INVALID",
						"model %q feature %q rolling_window: %v", modelName, featName, err)
				} else if buckets > MaxRollingWindowBuckets {
					report.addError(LayerContract, "MODEL_ROLLING_WINDOW_BUCKETS_EXCEEDED",
						"model %q feature %q rolling_window buckets (%d) exceeds limit %d",
						modelName, featName, buckets, MaxRollingWindowBuckets)
				}

			case "rolling_distinct":
				buckets, err := resolveFeatureBuckets(f)
				if err != nil {
					report.addError(LayerContract, "MODEL_ROLLING_DISTINCT_INVALID",
						"model %q feature %q rolling_distinct: %v", modelName, featName, err)
					continue
				}
				if f.Exact < 0 || f.ExactThreshold < 0 {
					report.addError(LayerContract, "MODEL_ROLLING_DISTINCT_INVALID",
						"model %q feature %q rolling_distinct exact must be non-negative",
						modelName, featName)
					continue
				}
				exact := f.Exact
				if exact == 0 {
					exact = f.ExactThreshold
				}
				p := f.P
				if p == 0 {
					p = f.Precision
				}
				if p > 20 || int64(exact) > MaxRollingDistinctProduct/8 {
					report.addError(LayerContract, "MODEL_ROLLING_DISTINCT_BUDGET_EXCEEDED",
						"model %q feature %q rolling_distinct exact=%d precision p=%d exceeds budget cap %d",
						modelName, featName, exact, p, MaxRollingDistinctProduct)
					continue
				}
				exactBytes := int64(exact) * 8
				hllBytes := int64(1) << p
				perBucket := exactBytes
				if hllBytes > perBucket {
					perBucket = hllBytes
				}
				if perBucket > 0 && buckets > MaxRollingDistinctProduct/perBucket {
					report.addError(LayerContract, "MODEL_ROLLING_DISTINCT_BUDGET_EXCEEDED",
						"model %q feature %q rolling_distinct buckets(%d) * max(exact(%d)*8, 1<<%d) exceeds cap %d",
						modelName, featName, buckets, exact, p, MaxRollingDistinctProduct)
				}
			}
		}
	}
}

func isSupportedFeatureType(ft string) bool {
	switch ft {
	case "numeric_stats",
		"rate_stats",
		"change_point",
		"rolling_window",
		"rolling_distinct",
		"periodic_profile",
		"category_freq",
		"ema",
		"hyperloglog",
		"contextual_numeric",
		"quantile":
		return true
	default:
		return false
	}
}

func featureTypeSupportsDirection(ft string) bool {
	switch ft {
	case "numeric_stats",
		"rate_stats",
		"change_point",
		"rolling_window",
		"rolling_distinct",
		"periodic_profile",
		"ema",
		"contextual_numeric",
		"quantile":
		return true
	default:
		return false
	}
}

func resolveFeatureBuckets(f FeatureSpec) (int64, error) {
	if f.Buckets < 0 || f.NumBuckets < 0 {
		return 0, fmt.Errorf("buckets must be positive")
	}
	explicitBuckets := f.Buckets
	if explicitBuckets == 0 {
		explicitBuckets = f.NumBuckets
	}
	if explicitBuckets > 0 {
		if f.Duration != "" || f.Resolution != "" {
			if durMS, err := ParseDurationMS(f.Duration); err != nil || durMS <= 0 {
				return 0, fmt.Errorf("invalid duration %q", f.Duration)
			} else if resMS, err := ParseDurationMS(f.Resolution); err != nil || resMS <= 0 {
				return 0, fmt.Errorf("invalid resolution %q", f.Resolution)
			} else if resMS > durMS {
				return 0, fmt.Errorf("resolution %q exceeds duration %q", f.Resolution, f.Duration)
			}
		}
		return int64(explicitBuckets), nil
	}

	if f.Duration == "" || f.Resolution == "" {
		return 0, fmt.Errorf("must specify positive buckets or duration+resolution")
	}
	durMS, err := ParseDurationMS(f.Duration)
	if err != nil || durMS <= 0 {
		return 0, fmt.Errorf("invalid duration %q", f.Duration)
	}
	resMS, err := ParseDurationMS(f.Resolution)
	if err != nil || resMS <= 0 {
		return 0, fmt.Errorf("invalid resolution %q", f.Resolution)
	}
	if resMS > durMS {
		return 0, fmt.Errorf("resolution %q exceeds duration %q", f.Resolution, f.Duration)
	}
	return ceilDiv(durMS, resMS), nil
}

func validateDrifts(c *Contract, report *CheckReport) {
	names := sortedKeys(c.Drifts)
	for _, name := range names {
		d := c.Drifts[name]
		if d.Model == "" {
			report.addError(LayerReference, "DRIFT_UNKNOWN_MODEL",
				"drift %q must reference a declared model", name)
		} else if model, ok := c.Models[d.Model]; !ok {
			report.addError(LayerReference, "DRIFT_UNKNOWN_MODEL",
				"drift %q references undeclared model %q", name, d.Model)
		} else if len(d.Features) > 0 && len(model.Features) > 0 {
			for _, feat := range d.Features {
				if _, ok := model.Features[feat]; !ok {
					report.addError(LayerReference, "DRIFT_UNKNOWN_FEATURE",
						"drift %q references undeclared feature %q in model %q", name, feat, d.Model)
				}
			}
		}
		if strings.TrimSpace(d.Left) == "" || strings.TrimSpace(d.Right) == "" {
			report.addError(LayerContract, "DRIFT_COHORT_REQUIRED",
				"drift %q must specify both left and right windows/cohorts", name)
		}
	}
}

func validateOutputs(c *Contract, report *CheckReport) {
	names := sortedKeys(c.Outputs.Signals)
	for _, name := range names {
		sig := c.Outputs.Signals[name]
		if sig.MaxHops > MaxSignalHops {
			report.addError(LayerContract, "SIGNAL_MAX_HOPS_EXCEEDED",
				"signal %q max_hops (%d) exceeds anti-loop limit %d",
				name, sig.MaxHops, MaxSignalHops)
		}
		if sig.Cooldown != "" {
			if ms, err := ParseDurationMS(sig.Cooldown); err != nil || ms < 0 {
				report.addError(LayerContract, "INVALID_SIGNAL_COOLDOWN",
					"signal %q cooldown %q must be a non-negative duration", name, sig.Cooldown)
			}
		}
	}
}

// CheckScript validates the contract and statically analyzes the Platypus script
// for syntax/function validity, AST complexity bounds, profile enforcement,
// and contract reference integrity.
func CheckScript(c *Contract, script string, allowedFuncs map[string]*runtimev2.Fn) *CheckReport {
	report := ValidateContract(c)

	scriptName := "contract.p"
	if c != nil && c.ID != "" {
		scriptName = c.ID
	}

	parsed, err := engine.ParseV2(scriptName, script, allowedFuncs)
	if err != nil {
		report.addError(LayerSyntax, "SCRIPT_PARSE_ERROR", "%v", err)
		return report
	}

	w := &astWalker{
		contract: c,
		report:   report,
	}
	w.walkStmts(parsed.Stmts, 1)

	return report
}

type astWalker struct {
	contract       *Contract
	report         *CheckReport
	nodeCount      int
	nodeLimitHit   bool
	depthLimitHit  bool
}

func (w *astWalker) walkStmts(stmts ast.Stmts, depth int) {
	for _, n := range stmts {
		if w.nodeLimitHit {
			return
		}
		w.walkNode(n, depth)
	}
}

func (w *astWalker) walkNode(node *ast.Node, depth int) {
	if node == nil || w.nodeLimitHit {
		return
	}

	w.nodeCount++
	if w.nodeCount > MaxASTNodes {
		w.nodeLimitHit = true
		w.report.addError(LayerAST, "AST_NODE_LIMIT_EXCEEDED",
			"script AST node count exceeds limit %d", MaxASTNodes)
		return
	}

	if depth > MaxASTDepth {
		if !w.depthLimitHit {
			w.depthLimitHit = true
			w.report.addError(LayerAST, "AST_DEPTH_LIMIT_EXCEEDED",
				"script AST nesting depth (%d) exceeds limit %d", depth, MaxASTDepth)
		}
		return
	}

	nextDepth := depth + 1

	switch node.NodeType {
	case ast.TypeInvalid,
		ast.TypeIdentifier,
		ast.TypeStringLiteral,
		ast.TypeIntegerLiteral,
		ast.TypeFloatLiteral,
		ast.TypeBoolLiteral,
		ast.TypeNilLiteral,
		ast.TypeContinueStmt,
		ast.TypeBreakStmt:
		return

	case ast.TypeListLiteral:
		if expr := node.ListLiteral(); expr != nil {
			for _, item := range expr.List {
				w.walkNode(item, nextDepth)
			}
		}

	case ast.TypeMapLiteral:
		if expr := node.MapLiteral(); expr != nil {
			for _, kv := range expr.KeyValeList {
				w.walkNode(kv[0], nextDepth)
				w.walkNode(kv[1], nextDepth)
			}
		}

	case ast.TypeInExpr:
		if expr := node.InExpr(); expr != nil {
			w.walkNode(expr.LHS, nextDepth)
			w.walkNode(expr.RHS, nextDepth)
		}

	case ast.TypeParenExpr:
		if expr := node.ParenExpr(); expr != nil {
			w.walkNode(expr.Param, nextDepth)
		}

	case ast.TypeAttrExpr:
		if expr := node.AttrExpr(); expr != nil {
			w.walkNode(expr.Obj, nextDepth)
			w.walkNode(expr.Attr, nextDepth)
		}

	case ast.TypeIndexExpr:
		if expr := node.IndexExpr(); expr != nil {
			if expr.Obj != nil {
				w.nodeCount++
				if w.nodeCount > MaxASTNodes && !w.nodeLimitHit {
					w.nodeLimitHit = true
					w.report.addError(LayerAST, "AST_NODE_LIMIT_EXCEEDED",
						"script AST node count exceeds limit %d", MaxASTNodes)
					return
				}
			}
			for _, idx := range expr.Index {
				w.walkNode(idx, nextDepth)
			}
		}

	case ast.TypeUnaryExpr:
		if expr := node.UnaryExpr(); expr != nil {
			w.walkNode(expr.RHS, nextDepth)
		}

	case ast.TypeArithmeticExpr:
		if expr := node.ArithmeticExpr(); expr != nil {
			w.walkNode(expr.LHS, nextDepth)
			w.walkNode(expr.RHS, nextDepth)
		}

	case ast.TypeConditionalExpr:
		if expr := node.ConditionalExpr(); expr != nil {
			w.walkNode(expr.LHS, nextDepth)
			w.walkNode(expr.RHS, nextDepth)
		}

	case ast.TypeAssignmentExpr:
		if expr := node.AssignmentExpr(); expr != nil {
			for _, lhs := range expr.LHS {
				w.walkNode(lhs, nextDepth)
			}
			for _, rhs := range expr.RHS {
				w.walkNode(rhs, nextDepth)
			}
		}

	case ast.TypeCallExpr:
		if expr := node.CallExpr(); expr != nil {
			w.checkCallExpr(expr)
			for _, arg := range expr.Param {
				w.walkNode(arg, nextDepth)
			}
		}

	case ast.TypeSliceExpr:
		if expr := node.SliceExpr(); expr != nil {
			w.walkNode(expr.Obj, nextDepth)
			w.walkNode(expr.Start, nextDepth)
			w.walkNode(expr.End, nextDepth)
			w.walkNode(expr.Step, nextDepth)
		}

	case ast.TypeBlockStmt:
		if stmt := node.BlockStmt(); stmt != nil {
			w.walkStmts(stmt.Stmts, nextDepth)
		}

	case ast.TypeIfelseStmt:
		if stmt := node.IfelseStmt(); stmt != nil {
			for _, elem := range stmt.IfList {
				if elem == nil {
					continue
				}
				w.walkNode(elem.Condition, nextDepth)
				if elem.Block != nil {
					w.walkStmts(elem.Block.Stmts, nextDepth)
				}
			}
			if stmt.Else != nil {
				w.walkStmts(stmt.Else.Stmts, nextDepth)
			}
		}

	case ast.TypeForStmt:
		if stmt := node.ForStmt(); stmt != nil {
			w.walkNode(stmt.Init, nextDepth)
			w.walkNode(stmt.Cond, nextDepth)
			w.walkNode(stmt.Loop, nextDepth)
			if stmt.Body != nil {
				w.walkStmts(stmt.Body.Stmts, nextDepth)
			}
		}

	case ast.TypeForInStmt:
		if stmt := node.ForInStmt(); stmt != nil {
			w.walkNode(stmt.Varb, nextDepth)
			w.walkNode(stmt.Iter, nextDepth)
			if stmt.Body != nil {
				w.walkStmts(stmt.Body.Stmts, nextDepth)
			}
		}
	}
}

func (w *astWalker) checkCallExpr(call *ast.CallExpr) {
	if w.contract == nil || call == nil {
		return
	}

	if w.contract.Execution.Profile == execctx.ProfileJudge {
		if _, banned := judgeForbiddenFuncs[call.Name]; banned {
			w.report.addError(LayerProfile, "JUDGE_FUNC_FORBIDDEN",
				"judge profile forbids calling %q", call.Name)
		}
	}

	switch call.Name {
	case "win_sum", "win_uniq":
		if ref, ok := firstStringArg(call, "view_name", "name", "window"); ok {
			if _, exists := w.contract.Windows[ref]; !exists {
				w.report.addError(LayerReference, "UNKNOWN_WINDOW_REF",
					"%s references undeclared window %q", call.Name, ref)
			}
		}

	case "model_eval", "model_eval_update":
		if ref, ok := firstStringArg(call, "model_name", "name", "model"); ok {
			if _, exists := w.contract.Models[ref]; !exists {
				w.report.addError(LayerReference, "UNKNOWN_MODEL_REF",
					"%s references undeclared model %q", call.Name, ref)
			}
		}

	case "model_drift":
		if ref, ok := firstStringArg(call, "drift_name", "name", "drift"); ok {
			if _, exists := w.contract.Drifts[ref]; !exists {
				w.report.addError(LayerReference, "UNKNOWN_DRIFT_REF",
					"%s references undeclared drift %q", call.Name, ref)
			}
		}

	case "signal_emit":
		if ref, ok := firstStringArg(call, "signal_name", "name", "signal"); ok {
			if _, exists := w.contract.Outputs.Signals[ref]; !exists {
				w.report.addError(LayerReference, "UNKNOWN_SIGNAL_REF",
					"%s references undeclared signal %q", call.Name, ref)
			}
		}
	}
}

func firstStringArg(call *ast.CallExpr, preferredNames ...string) (string, bool) {
	if call == nil {
		return "", false
	}
	if len(call.ParamNormalized) > 0 && call.ParamNormalized[0] != nil {
		return unwrapStringLiteral(call.ParamNormalized[0])
	}
	if len(call.Param) == 0 {
		return "", false
	}

	// If named arguments were not normalized (e.g. minimal check stub), look for
	// preferred parameter names before falling back to positional argument 0.
	if len(preferredNames) > 0 {
		for _, p := range call.Param {
			if p == nil || p.NodeType != ast.TypeAssignmentExpr {
				continue
			}
			ass := p.AssignmentExpr()
			if ass == nil || len(ass.LHS) != 1 || len(ass.RHS) != 1 || ass.LHS[0].NodeType != ast.TypeIdentifier {
				continue
			}
			ident := ass.LHS[0].Identifier()
			if ident == nil {
				continue
			}
			for _, name := range preferredNames {
				if ident.Name == name {
					return unwrapStringLiteral(ass.RHS[0])
				}
			}
		}
	}

	first := call.Param[0]
	if first != nil && first.NodeType == ast.TypeAssignmentExpr {
		ass := first.AssignmentExpr()
		if ass != nil && len(ass.RHS) == 1 {
			first = ass.RHS[0]
		}
	}
	return unwrapStringLiteral(first)
}

func unwrapStringLiteral(node *ast.Node) (string, bool) {
	for node != nil && node.NodeType == ast.TypeParenExpr {
		p := node.ParenExpr()
		if p == nil {
			return "", false
		}
		node = p.Param
	}
	if node == nil || node.NodeType != ast.TypeStringLiteral {
		return "", false
	}
	sl := node.StringLiteral()
	if sl == nil {
		return "", false
	}
	return sl.Val, true
}

func ceilDiv(a, b int64) int64 {
	return CeilDiv(a, b)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
