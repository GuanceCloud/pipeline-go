package modeling

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
)

// PeerRollupHashSeed is the fixed deterministic Murmur3 seed ("MKV_ROLL") used to sample
// eligible peer members without lexicographic prefix bias when capping at max_members.
const PeerRollupHashSeed uint64 = 0x4d4b_565f_524f_4c4c

// PeerLookup resolves a peer/rollup EntityState by key (returns nil if absent).
type PeerLookup func(peerKey string) *EntityState

// EvalRequest specifies inputs for read-only Engine.Evaluate.
type EvalRequest struct {
	EntityKey    string
	Observations map[string]Observation
	FallbackKeys []string
	EventTSMS    int64
}

// EvalUpdateRequest specifies inputs for Engine.EvalAndUpdate and Engine.DryRun.
type EvalUpdateRequest struct {
	EntityKey       string
	Observations    map[string]Observation
	Ops             map[string]FeatureOp
	FallbackKeys    []string
	EventTSMS       int64
	NowMS           int64
	HasMetaMutation bool
}

// GateInput carries all inputs for the unified fail-closed 8-rule UpdateGate.
type GateInput struct {
	Spec            ModelSpec
	Gate            *UpdateGateSpec
	Entity          *EntityState
	Eval            *EvalResult
	Observations    map[string]Observation
	Ops             map[string]FeatureOp
	FallbackKeys    []string
	Peers           PeerLookup
	HasMetaMutation bool
}

// GateDecision is the exact output of EvaluateUpdateGate, shared identically by online
// EvalAndUpdate and read-only DryRun/Replay (eliminating CE-28 divergence).
type GateDecision struct {
	Blocked         bool    `json:"blocked"`
	AllowWindowOnly bool    `json:"allow_window_only"`
	Rule            string  `json:"rule,omitempty"`
	EffectiveScore  float64 `json:"effective_score"`
	ColdExempt      bool    `json:"cold_exempt"`
}

// PeerRollupOptions configures ComputePeerRollup.
type PeerRollupOptions struct {
	MaxMembers       int
	MinMembers       int
	ExcludeEntityKey string
	ExcludePrefixes  []string
	FeatureNames     []string
	NowMS            int64
}

// PeerRollupReport summarizes a peer-group rollup execution.
type PeerRollupReport struct {
	TargetKey       string `json:"target_key"`
	EligibleMembers int    `json:"eligible_members"`
	IncludedMembers int    `json:"included_members"`
	Capped          bool   `json:"capped"`
}

// Engine is a stateless evaluator, anti-poisoning gatekeeper, and rollup aggregator.
type Engine struct{}

// NewEngine returns a stateless modeling Engine.
func NewEngine() *Engine { return &Engine{} }

func resolvePeerKeys(spec ModelSpec, entityKey string, reqFallbacks []string) []string {
	var excludeCurrent bool
	var specOrder []string
	if spec.PeerFallback != nil {
		excludeCurrent = spec.PeerFallback.ExcludeCurrentEntity
		specOrder = spec.PeerFallback.Order
	}
	if len(reqFallbacks) == 0 && len(specOrder) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(reqFallbacks)+len(specOrder))
	out := make([]string, 0, len(reqFallbacks)+len(specOrder))
	add := func(k string) {
		if k == "" {
			return
		}
		if excludeCurrent && k == entityKey {
			return
		}
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	for _, k := range reqFallbacks {
		add(k)
	}
	for _, k := range specOrder {
		add(k)
	}
	return out
}

func isScorableForObs(st FeatureState, obs Observation, evalTSMS int64) bool {
	if st == nil {
		return false
	}
	if cn, ok := st.(*ContextualNumericState); ok && obs.Kind == ObsContextual {
		return cn.IsScorableForContext(obs.Context)
	}
	return st.IsScorable(evalTSMS)
}

func peerFeatureCompatible(primary FeatureState, spec *FeatureSpec, peer FeatureState) bool {
	if primary != nil {
		if primary.Type() != peer.Type() {
			return false
		}
		switch p := primary.(type) {
		case *PeriodicProfileState:
			q := peer.(*PeriodicProfileState)
			return p.Cycle == q.Cycle && p.TzOffsetMins == q.TzOffsetMins
		case *RollingWindowState:
			q := peer.(*RollingWindowState)
			return p.BucketSecs == q.BucketSecs && p.NumBuckets == q.NumBuckets
		case *RollingDistinctState:
			q := peer.(*RollingDistinctState)
			return p.BucketSecs == q.BucketSecs && p.NumBuckets == q.NumBuckets
		}
		return true
	}
	if spec != nil {
		if spec.Type != "" && spec.Type != peer.Type() {
			return false
		}
		switch q := peer.(type) {
		case *PeriodicProfileState:
			if spec.Cycle != "" && spec.Cycle != q.Cycle {
				return false
			}
			if spec.TzOffsetMins != nil && *spec.TzOffsetMins != q.TzOffsetMins {
				return false
			}
		case *RollingWindowState:
			if spec.BucketSecs != nil && *spec.BucketSecs != q.BucketSecs {
				return false
			}
			if spec.NumBuckets != nil && *spec.NumBuckets != q.NumBuckets {
				return false
			}
		case *RollingDistinctState:
			if spec.BucketSecs != nil && *spec.BucketSecs != q.BucketSecs {
				return false
			}
			if spec.NumBuckets != nil && *spec.NumBuckets != q.NumBuckets {
				return false
			}
		}
	}
	return true
}

func entityHasFeature(e *EntityState, fname string) bool {
	if e == nil {
		return false
	}
	if st, ok := e.Features[fname]; ok && st != nil {
		return true
	}
	if e.Meta != nil {
		_, ok := e.Meta.FeatureManifest[fname]
		return ok
	}
	return false
}

func isExecutableWindowOnlyOp(op FeatureOp) bool {
	switch op.Kind {
	case OpObserveWindow, OpObserveRollingDistinct:
		return true
	case OpObserveRollingDistinctBatch:
		return len(op.Items) > 0
	default:
		return false
	}
}

func matchesTargetPrefix(entityKey, targetKey string) bool {
	if entityKey == targetKey {
		return true
	}
	if strings.HasSuffix(targetKey, ":") || strings.HasSuffix(targetKey, "/") {
		return strings.HasPrefix(entityKey, targetKey)
	}
	return strings.HasPrefix(entityKey, targetKey+":") || strings.HasPrefix(entityKey, targetKey+"/")
}

func isUninitializedEntity(e *EntityState) bool {
	if e == nil || e.Meta == nil {
		return true
	}
	return e.Meta.Version == 0 && len(e.Features) == 0 && len(e.Meta.FeatureManifest) == 0
}

// EvaluateUpdateGate executes the unified 8-rule fail-closed anti-poisoning gate (G1..G8),
// shared identically by online EvalAndUpdate and read-only DryRun/Replay (CE-1, CE-28, CE-30).
func EvaluateUpdateGate(in GateInput) GateDecision {
	if in.Gate == nil {
		return GateDecision{Blocked: false}
	}
	if in.Eval == nil {
		return GateDecision{Blocked: true, Rule: "G1_non_finite", EffectiveScore: 1.0}
	}

	evalGateScore := in.Eval.Score
	if in.Eval.GateScore != nil {
		evalGateScore = *in.Eval.GateScore
	}
	// G1: Fail closed on any NaN or Inf score.
	if !IsFinite(evalGateScore) || !IsFinite(in.Eval.Score) {
		return GateDecision{
			Blocked:        true,
			Rule:           "G1_non_finite",
			EffectiveScore: 1.0,
		}
	}

	entityKey := in.Eval.EntityKey
	if entityKey == "" && in.Entity != nil && in.Entity.Meta != nil {
		entityKey = in.Entity.Meta.EntityKey
	}
	fallbackKeys := resolvePeerKeys(in.Spec, entityKey, in.FallbackKeys)

	// O(1) check via EntityMeta.NonColdFeatureCount (+ loaded/manifest reconciliation).
	entityAnyNonCold := in.Entity.AnyNonCold(in.Spec)
	mutatedExistingNonCold := (in.HasMetaMutation || in.Eval.InGateScoredCount == 0) && entityAnyNonCold

	missingSet := make(map[string]struct{}, len(in.Eval.MissingFeatures))
	for _, mf := range in.Eval.MissingFeatures {
		missingSet[mf] = struct{}{}
	}

	opNames := make([]string, 0, len(in.Ops))
	for fname := range in.Ops {
		opNames = append(opNames, fname)
	}
	sort.Strings(opNames)

	hasUnobservedGatedMutation := false
	violationRule := ""
	mutatedMissingFeature := false
	hasWindowOnlyOp := false

	for _, fname := range opNames {
		op := in.Ops[fname]
		if in.Spec.GateBehaviorFor(fname) == GateWindowOnly && isExecutableWindowOnlyOp(op) {
			hasWindowOnlyOp = true
		}
		_, observed := in.Observations[fname]

		if _, isMiss := missingSet[fname]; isMiss {
			mutatedMissingFeature = true
		}

		// Probe feature maturity via loaded state or O(1) EntityMeta.FeatureManifest (CE-30).
		if _, mat, exists := in.Entity.ProbeFeatureMaturity(fname, in.Spec); exists {
			if mat.Rank() > MaturityCold.Rank() {
				mutatedExistingNonCold = true
				// G3: Block unobserved mutation (including Reset) on any non-cold feature (CE-30).
				if !observed {
					hasUnobservedGatedMutation = true
					if violationRule == "" {
						violationRule = "G3_unobserved_non_cold_feature"
					}
				}
			}
		}

		// G2: Block unobserved mutation under cold_bypass=false, or any non-Reset unobserved
		// mutation on a non-cold entity (CE-1A, CE-30).
		if !observed && (!in.Gate.ColdBypass || (op.Kind != OpReset && entityAnyNonCold)) {
			hasUnobservedGatedMutation = true
			if violationRule == "" {
				violationRule = "G2_unobserved_mutation"
			}
		}

		// G4: Block unobserved mutation when a configured peer fallback carries a baseline for fname.
		if !observed && in.Peers != nil && len(fallbackKeys) > 0 {
			for _, fk := range fallbackKeys {
				if peer := in.Peers(fk); entityHasFeature(peer, fname) {
					hasUnobservedGatedMutation = true
					if violationRule == "" {
						violationRule = "G4_unobserved_peer_baseline"
					}
					break
				}
			}
		}
	}

	// G5: Fail closed when mutating an existing entity without scoring ANY in-gate feature.
	if in.Entity != nil &&
		in.Eval.InGateScoredCount == 0 &&
		(len(in.Ops) > 0 || in.HasMetaMutation) &&
		((len(in.Observations) == 0 && (entityAnyNonCold || !in.Gate.ColdBypass)) ||
			((in.HasMetaMutation || !mutatedMissingFeature) &&
				(mutatedExistingNonCold || !in.Gate.ColdBypass || len(fallbackKeys) > 0))) {
		hasUnobservedGatedMutation = true
		if violationRule == "" {
			violationRule = "G5_zero_in_gate_scored"
		}
	}

	// G6: Block empty observations when peer fallbacks are configured alongside mutations.
	bypassedFallbackWithEmptyObs := len(in.Observations) == 0 &&
		len(fallbackKeys) > 0 &&
		(len(in.Ops) > 0 || in.HasMetaMutation)
	if bypassedFallbackWithEmptyObs && violationRule == "" {
		violationRule = "G6_empty_obs_with_fallback"
	}

	if hasUnobservedGatedMutation || bypassedFallbackWithEmptyObs {
		return GateDecision{
			Blocked:         true,
			AllowWindowOnly: false,
			Rule:            violationRule,
			EffectiveScore:  evalGateScore,
		}
	}

	// Cold exemption requires ALL 5 conditions to hold simultaneously (CE-1B).
	coldExempt := in.Gate.ColdBypass &&
		in.Eval.Maturity == MaturityCold &&
		in.Eval.FallbackUsed == "" &&
		!mutatedExistingNonCold &&
		!entityAnyNonCold

	// G7: Whenever not cold-exempt, a mutated missing feature carries at least UnknownEntityScore.
	effScore := evalGateScore
	unknownScore := in.Spec.EffectiveUnknownEntityScore()
	liftedByUnknown := false
	if mutatedMissingFeature && unknownScore > effScore {
		effScore = unknownScore
		liftedByUnknown = true
	}

	// G8: Threshold comparison + WindowOnly tainted routing.
	blocked := !coldExempt && effScore > in.Gate.MaxAnomalyScore
	rule := ""
	if blocked {
		if liftedByUnknown {
			rule = "G7_missing_feature_unknown_floor"
		} else {
			rule = "G8_score_threshold"
		}
	}
	return GateDecision{
		Blocked:         blocked,
		AllowWindowOnly: blocked && hasWindowOnlyOp,
		Rule:            rule,
		EffectiveScore:  effScore,
		ColdExempt:      coldExempt,
	}
}

type scoredItem struct {
	score      float64
	weight     float64
	elevThresh float64
	inGate     bool
}

func aggregateScores(items []scoredItem, spec ModelSpec, gateOnly bool) float64 {
	any := false
	maxWeighted := 0.0
	sumWeighted := 0.0
	sumWeights := 0.0
	elevatedCount := 0
	weightedItems := make([]scoredItem, 0, len(items))

	for _, it := range items {
		if it.weight <= 0.0 || (gateOnly && !it.inGate) {
			continue
		}
		any = true
		s := ClampF64(it.score, 0.0, 1.0)
		ws := ClampF64(it.weight*s, 0.0, 1.0)
		if ws > maxWeighted {
			maxWeighted = ws
		}
		sumWeighted += ws
		sumWeights += it.weight
		if ws >= it.elevThresh {
			elevatedCount++
		}
		weightedItems = append(weightedItems, scoredItem{score: ws, weight: it.weight})
	}
	if !any {
		return 0.0
	}

	var score float64
	switch spec.EffectiveAggregation() {
	case AggMax:
		score = maxWeighted
	case AggMaxWithBoost:
		boost := 0.0
		if elevatedCount >= 2 {
			boost = spec.EffectiveBoostPerExtraElevated() * float64(elevatedCount-1)
		}
		score = maxWeighted + boost
	case AggWeightedMean:
		if sumWeights > 0.0 {
			score = sumWeighted / sumWeights
		}
	case AggSoftMax:
		temp := spec.EffectiveSoftMaxTemp()
		var num, den float64
		for _, it := range weightedItems {
			ew := it.weight * math.Exp((it.score-maxWeighted)/temp)
			num += ew * it.score
			den += ew
		}
		if den > 0.0 {
			score = num / den
		} else {
			score = maxWeighted
		}
	default:
		score = maxWeighted
	}
	if !IsFinite(score) {
		return 1.0
	}
	return ClampF64(score, 0.0, 1.0)
}

// Evaluate performs read-only scoring of observations against primary entity + Empirical Bayes peer fallback.
func (eng *Engine) Evaluate(spec ModelSpec, primary *EntityState, req EvalRequest, peers PeerLookup) (*EvalResult, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if err := validateEntityKey(req.EntityKey); err != nil {
		return nil, err
	}
	if err := validateFallbackKeys(req.FallbackKeys); err != nil {
		return nil, err
	}
	for fname, obs := range req.Observations {
		if err := validateFeatureName(fname); err != nil {
			return nil, fmt.Errorf("observation %q: %w", fname, err)
		}
		if err := obs.Validate(); err != nil {
			return nil, fmt.Errorf("observation %q: %w", fname, err)
		}
	}

	fallbackKeys := resolvePeerKeys(spec, req.EntityKey, req.FallbackKeys)
	if len(fallbackKeys) > MaxFallbackKeys {
		return nil, fmt.Errorf("resolved fallback_keys count (%d) exceeds maximum %d", len(fallbackKeys), MaxFallbackKeys)
	}
	shrinkK := spec.PeerFallback.EffectiveShrinkageK()
	peerBlendWeight := spec.PeerFallback.EffectivePeerBlendWeight()
	peerMode := spec.PeerFallback.EffectiveMode()
	var minPeerSamples uint64
	if spec.PeerFallback != nil {
		minPeerSamples = spec.PeerFallback.MinPeerSamples
	}

	obsNames := make([]string, 0, len(req.Observations))
	for fname := range req.Observations {
		obsNames = append(obsNames, fname)
	}
	sort.Strings(obsNames)

	featuresOut := make(map[string]*FeatureEval, len(obsNames))
	scored := make([]scoredItem, 0, len(obsNames))
	var missingFeatures []string
	var reasons []string
	bestPrimaryMaturity := MaturityCold
	fallbackKeyUsed := ""

	for _, fname := range obsNames {
		obs := req.Observations[fname]
		fspec, hasSpec := spec.SpecFor(fname)
		var fspecPtr *FeatureSpec
		if hasSpec {
			fspecPtr = &fspec
		}
		minSamples := fspec.MinSamples
		weight := fspec.EffectiveWeight()
		includeInGate := fspec.EffectiveIncludeInGate()
		elevThresh := spec.EffectiveElevatedThreshold()
		if fspec.ElevatedThreshold != nil {
			elevThresh = *fspec.ElevatedThreshold
		}
		dir := fspec.Direction

		if primary.isManifestUnloaded(fname) {
			return nil, fmt.Errorf("evaluate feature %q: %w", fname, ErrUnloadedFeature)
		}

		var primarySt FeatureState
		if primary != nil && primary.Features != nil {
			primarySt = primary.Features[fname]
		}
		if dir == "" && primarySt != nil {
			dir = primarySt.Type().DefaultDirection()
		} else if dir == "" && fspec.Type != "" {
			dir = fspec.Type.DefaultDirection()
		}

		var primaryFE *FeatureEval
		if primarySt != nil {
			var err error
			primaryFE, err = primarySt.Evaluate(fname, obs, req.EventTSMS, minSamples, dir)
			if err != nil {
				return nil, fmt.Errorf("evaluate feature %q: %w", fname, err)
			}
		}

		evaluatePeer := func() (string, *FeatureEval, bool, error) {
			if peers == nil || len(fallbackKeys) == 0 {
				return "", nil, false, nil
			}
			var globalKey string
			var globalFE *FeatureEval
			for _, fk := range fallbackKeys {
				peerEnt := peers(fk)
				if peerEnt == nil {
					continue
				}
				if peerEnt.isManifestUnloaded(fname) {
					return "", nil, false, fmt.Errorf("evaluate peer %q feature %q: %w", fk, fname, ErrUnloadedFeature)
				}
				if peerEnt.Features == nil {
					continue
				}
				peerSt, ok := peerEnt.Features[fname]
				if !ok || peerSt == nil {
					continue
				}
				if !peerFeatureCompatible(primarySt, fspecPtr, peerSt) {
					continue
				}
				obsScorable := isScorableForObs(peerSt, obs, req.EventTSMS)
				generalScorable := obsScorable || peerSt.IsScorable(req.EventTSMS)
				if !generalScorable {
					continue
				}
				if minPeerSamples > 0 && peerSt.SampleCount() < minPeerSamples {
					continue
				}
				peerDir := dir
				if peerDir == "" {
					peerDir = peerSt.Type().DefaultDirection()
				}

				var peerFE *FeatureEval
				var err error
				// RollingDistinct item/batch projection: project primary's current-bucket distinctness
				// and evaluate that numeric count against the peer's per-bucket cardinality distribution.
				if primaryRD, okP := primarySt.(*RollingDistinctState); okP {
					if peerRD, okR := peerSt.(*RollingDistinctState); okR && obs.Kind == ObsCategory {
						proj, perr := primaryRD.ProjectItemBucketDistinct(obs.Category, req.EventTSMS)
						if perr != nil {
							return "", nil, false, perr
						}
						peerFE, err = peerRD.EvaluateCount(fname, float64(proj), req.EventTSMS, minSamples, peerDir)
					} else if peerRD, okR := peerSt.(*RollingDistinctState); okR && obs.Kind == ObsCategoryBatch {
						proj, perr := primaryRD.ProjectBatchDistinct(obs.BatchItems, req.EventTSMS)
						if perr != nil {
							return "", nil, false, perr
						}
						peerFE, err = peerRD.EvaluateCount(fname, float64(proj), req.EventTSMS, minSamples, peerDir)
					} else {
						peerFE, err = peerSt.Evaluate(fname, obs, req.EventTSMS, minSamples, peerDir)
					}
				} else {
					peerFE, err = peerSt.Evaluate(fname, obs, req.EventTSMS, minSamples, peerDir)
				}
				if err != nil {
					if errors.Is(err, ErrFeatureTypeMismatch) {
						continue
					}
					return "", nil, false, fmt.Errorf("evaluate peer %q feature %q: %w", fk, fname, err)
				}
				if obsScorable {
					return fk, peerFE, true, nil
				}
				if globalFE == nil {
					globalKey = fk
					globalFE = peerFE
				}
			}
			if globalFE != nil {
				return globalKey, globalFE, false, nil
			}
			return "", nil, false, nil
		}

		if primaryFE != nil {
			if !IsFinite(primaryFE.Score) {
				primaryFE.Score = 1.0
			}
			primaryFE.InGate = includeInGate
			if primaryFE.Maturity.Rank() > bestPrimaryMaturity.Rank() {
				bestPrimaryMaturity = primaryFE.Maturity
			}
			minScorable := primarySt.MinScorableSamples()
			primaryGloballyScorable := primarySt.IsScorable(req.EventTSMS)
			primaryUnscorable := !isScorableForObs(primarySt, obs, req.EventTSMS)
			primaryFE.Unscorable = primaryUnscorable
			n := float64(primaryFE.EffectiveSamples)

			// Floor effShrinkK for Cold or unscorable primary baselines so tiny caller shrinkage_k
			// cannot disable peer fallback before primary becomes scorable.
			effShrinkK := shrinkK
			if primaryFE.Maturity == MaturityCold || primaryUnscorable {
				minS := uint64(5)
				if minSamples != nil {
					minS = *minSamples
				}
				floor := minS
				if minScorable > floor {
					floor = minScorable
				}
				if float64(floor) > effShrinkK {
					effShrinkK = float64(floor)
				}
			}
			isColdOrWarming := primaryUnscorable ||
				primaryFE.Maturity == MaturityCold ||
				(primaryFE.Maturity.Rank() < MaturityMature.Rank() && n < effShrinkK)
			shouldEvalPeer := len(fallbackKeys) > 0 && (isColdOrWarming || peerMode != PeerColdOnly)

			if shouldEvalPeer {
				fk, peerFE, peerObsScorable, err := evaluatePeer()
				if err != nil {
					return nil, err
				}
				if peerFE != nil {
					// When a peer also lacks context-specific stats (!peerObsScorable) and the primary
					// entity is already globally mature, do NOT override primary's global score with peer's global.
					primaryMatureGlobal := primaryGloballyScorable &&
						primaryFE.Maturity.Rank() >= MaturityMature.Rank() &&
						n >= effShrinkK
					skipGlobalPeerOverride := !peerObsScorable &&
						primaryMatureGlobal &&
						peerMode == PeerColdOnly
					if !skipGlobalPeerOverride {
						if !IsFinite(peerFE.Score) {
							peerFE.Score = 1.0
						}
						effPrimaryUnscorable := primaryUnscorable && (peerObsScorable || !primaryGloballyScorable)
						effColdOrWarming := effPrimaryUnscorable ||
							primaryFE.Maturity == MaturityCold ||
							(primaryFE.Maturity.Rank() < MaturityMature.Rank() && n < effShrinkK)
						selfScore := primaryFE.Score
						peerScore := peerFE.Score
						var w, blended float64
						switch peerMode {
						case PeerColdOnly:
							if effPrimaryUnscorable {
								w = 0.0
							} else {
								w = n / (n + effShrinkK)
							}
							blended = ClampF64(w*selfScore+(1.0-w)*peerScore, 0.0, 1.0)
						case PeerAlwaysBlend:
							if effPrimaryUnscorable {
								w = 0.0
							} else {
								w = math.Min(n/(n+effShrinkK), 1.0-peerBlendWeight)
							}
							blended = ClampF64(w*selfScore+(1.0-w)*peerScore, 0.0, 1.0)
						case PeerDualMax:
							if effColdOrWarming {
								if effPrimaryUnscorable {
									w = 0.0
								} else {
									w = n / (n + effShrinkK)
								}
								blended = ClampF64(w*selfScore+(1.0-w)*peerScore, 0.0, 1.0)
							} else {
								w = 1.0
								scaledPeer := ClampF64(peerBlendWeight*peerScore, 0.0, 1.0)
								blended = ClampF64(math.Max(selfScore, scaledPeer), 0.0, 1.0)
							}
						}
						if !IsFinite(blended) {
							blended = 1.0
						}
						if fallbackKeyUsed == "" {
							fallbackKeyUsed = fk
						}
						if primaryFE.Metrics == nil {
							primaryFE.Metrics = make(map[string]any)
						}
						primaryFE.Metrics["fallback_used"] = true
						primaryFE.Metrics["fallback_key"] = fk
						primaryFE.Metrics["peer_mode"] = string(peerMode)
						primaryFE.Metrics["entity_weight"] = w
						primaryFE.Metrics["self_score"] = selfScore
						primaryFE.Metrics["peer_score"] = peerScore
						if w == 0.0 {
							primaryFE.Reasons = nil
							primaryFE.Unscorable = false
						}
						if peerScore >= elevThresh {
							for _, pr := range peerFE.Reasons {
								primaryFE.Reasons = append(primaryFE.Reasons, fmt.Sprintf("peer_fallback(%s): %s", fk, pr))
							}
						}
						primaryFE.Score = blended
						primaryFE.Status = "ok"
					}
				}
			}

			primaryFE.Severity = SeverityFromScore(primaryFE.Score)
			scored = append(scored, scoredItem{
				score:      primaryFE.Score,
				weight:     weight,
				elevThresh: elevThresh,
				inGate:     includeInGate,
			})
			for _, r := range primaryFE.Reasons {
				reasons = append(reasons, fmt.Sprintf("%s: %s", fname, r))
			}
			featuresOut[fname] = primaryFE
		} else {
			fk, peerFE, _, err := evaluatePeer()
			if err != nil {
				return nil, err
			}
			if peerFE != nil {
				if !IsFinite(peerFE.Score) {
					peerFE.Score = 1.0
				}
				peerFE.Severity = SeverityFromScore(peerFE.Score)
				peerFE.InGate = includeInGate
				peerFE.Unscorable = false
				peerFE.Status = "ok"
				if fallbackKeyUsed == "" {
					fallbackKeyUsed = fk
				}
				if peerFE.Metrics == nil {
					peerFE.Metrics = make(map[string]any)
				}
				peerFE.Metrics["fallback_used"] = true
				peerFE.Metrics["fallback_key"] = fk
				peerFE.Metrics["entity_weight"] = 0.0
				scored = append(scored, scoredItem{
					score:      peerFE.Score,
					weight:     weight,
					elevThresh: elevThresh,
					inGate:     includeInGate,
				})
				for _, r := range peerFE.Reasons {
					reasons = append(reasons, fmt.Sprintf("%s [peer=%s]: %s", fname, fk, r))
				}
				featuresOut[fname] = peerFE
			} else {
				missingFeatures = append(missingFeatures, fname)
			}
		}
	}

	if primary == nil && len(featuresOut) == 0 {
		overall := spec.EffectiveUnknownEntityScore()
		return &EvalResult{
			EntityKey:         req.EntityKey,
			Status:            "cold",
			Score:             overall,
			Severity:          SeverityFromScore(overall),
			Maturity:          MaturityCold,
			IsUnknown:         true,
			Learning:          "skipped",
			Reasons:           []string{"unknown_entity: no historical baseline exists"},
			MissingFeatures:   obsNames,
			InGateScoredCount: 0,
			Features:          featuresOut,
			Metrics:           map[string]any{"unknown_entity": true},
		}, nil
	}

	inGateScoredCount := 0
	for _, it := range scored {
		if it.weight > 0.0 && it.inGate {
			inGateScoredCount++
		}
	}
	overall := aggregateScores(scored, spec, false)
	gateVal := overall
	if inGateScoredCount != len(scored) {
		gateVal = aggregateScores(scored, spec, true)
	}
	var gateScorePtr *float64
	if math.Abs(gateVal-overall) > 1e-12 {
		v := gateVal
		gateScorePtr = &v
	}

	status := "ok"
	if bestPrimaryMaturity == MaturityCold && fallbackKeyUsed == "" {
		status = "cold"
	}
	return &EvalResult{
		EntityKey:         req.EntityKey,
		Status:            status,
		Score:             overall,
		GateScore:         gateScorePtr,
		Severity:          SeverityFromScore(overall),
		Maturity:          bestPrimaryMaturity,
		IsUnknown:         primary == nil,
		Learning:          "skipped",
		FallbackUsed:      fallbackKeyUsed,
		Reasons:           reasons,
		MissingFeatures:   missingFeatures,
		InGateScoredCount: inGateScoredCount,
		Features:          featuresOut,
		Metrics: map[string]any{
			"in_gate_scored_count": inGateScoredCount,
			"scored_features":      len(scored),
			"missing_features":     len(missingFeatures),
		},
	}, nil
}

// DryRun simulates EvalAndUpdate without mutating primary, running the exact same
// Evaluate + EvaluateUpdateGate path to guarantee zero Online-vs-DryRun divergence (CE-28).
func (eng *Engine) DryRun(spec ModelSpec, primary *EntityState, req EvalUpdateRequest, peers PeerLookup) (*EvalResult, GateDecision, error) {
	for fname := range req.Ops {
		if err := validateFeatureName(fname); err != nil {
			return nil, GateDecision{}, fmt.Errorf("op %q: %w", fname, err)
		}
	}
	eval, err := eng.Evaluate(spec, primary, EvalRequest{
		EntityKey:    req.EntityKey,
		Observations: req.Observations,
		FallbackKeys: req.FallbackKeys,
		EventTSMS:    req.EventTSMS,
	}, peers)
	if err != nil {
		return nil, GateDecision{}, err
	}
	decision := EvaluateUpdateGate(GateInput{
		Spec:            spec,
		Gate:            spec.UpdateGate,
		Entity:          primary,
		Eval:            eval,
		Observations:    req.Observations,
		Ops:             req.Ops,
		FallbackKeys:    req.FallbackKeys,
		Peers:           peers,
		HasMetaMutation: req.HasMetaMutation,
	})
	eval.Gated = decision.Blocked
	eval.WindowOnly = decision.AllowWindowOnly
	if decision.Blocked {
		if decision.AllowWindowOnly {
			eval.Learning = "window_only"
		} else {
			eval.Learning = "blocked"
		}
	} else if len(req.Ops) > 0 {
		eval.Learning = "applied"
	} else {
		eval.Learning = "skipped"
	}
	if eval.Metrics == nil {
		eval.Metrics = make(map[string]any)
	}
	if decision.Rule != "" {
		eval.Metrics["gate_rule"] = decision.Rule
	}
	eval.Metrics["gate_effective_score"] = decision.EffectiveScore
	return eval, decision, nil
}

// EvalAndUpdate atomically evaluates observations against the BEFORE state, runs the unified
// 8-rule UpdateGate, and applies either full feature ops (when ungated) or WindowOnly tainted
// ops (when gated with AllowWindowOnly). Returns the (possibly newly created) EntityState and EvalResult.
func (eng *Engine) EvalAndUpdate(spec ModelSpec, primary *EntityState, req EvalUpdateRequest, peers PeerLookup) (*EntityState, *EvalResult, error) {
	eval, decision, err := eng.DryRun(spec, primary, req, peers)
	if err != nil {
		return primary, nil, err
	}
	nowMS := req.NowMS
	if nowMS == 0 {
		nowMS = req.EventTSMS
	}

	isNewEntity := isUninitializedEntity(primary)

	if decision.Blocked {
		if !decision.AllowWindowOnly {
			return primary, eval, nil
		}
		// Apply WindowOnly tainted ops onto a copy first so validation failures remain atomic.
		var target *EntityState
		if primary == nil {
			target = NewEntityState(req.EntityKey)
		} else {
			target = primary.Clone()
			if target.Meta == nil {
				target.Meta = &EntityMeta{
					EntityKey:       req.EntityKey,
					FeatureManifest: make(map[string]FeatureManifestEntry),
				}
			}
		}
		applied, err := ApplyWindowOnlyOps(target, req.Ops, req.EventTSMS, spec)
		if err != nil {
			return primary, nil, err
		}
		if !applied {
			eval.WindowOnly = false
			eval.Learning = "blocked"
			return primary, eval, nil
		}
		if err := target.Validate(); err != nil {
			return primary, nil, err
		}
		if isNewEntity {
			target.Meta.FirstSeenMS = req.EventTSMS
			target.Meta.LastSeenMS = req.EventTSMS
		} else {
			if req.EventTSMS < target.Meta.FirstSeenMS {
				target.Meta.FirstSeenMS = req.EventTSMS
			}
			if req.EventTSMS > target.Meta.LastSeenMS {
				target.Meta.LastSeenMS = req.EventTSMS
			}
		}
		target.Meta.UpdatedAtMS = nowMS
		target.Meta.Version++
		target.SyncMeta(spec)
		return target, eval, nil
	}

	if len(req.Ops) == 0 {
		return primary, eval, nil
	}

	var target *EntityState
	if primary == nil {
		target = NewEntityState(req.EntityKey)
	} else {
		target = primary.Clone()
		if target.Meta == nil {
			target.Meta = &EntityMeta{
				EntityKey:       req.EntityKey,
				FeatureManifest: make(map[string]FeatureManifestEntry),
			}
		}
	}
	if err := ApplyFeatureOps(target, req.Ops, req.EventTSMS, spec); err != nil {
		return primary, nil, err
	}
	if err := target.Validate(); err != nil {
		return primary, nil, err
	}
	if isNewEntity {
		target.Meta.FirstSeenMS = req.EventTSMS
		target.Meta.LastSeenMS = req.EventTSMS
	} else {
		if req.EventTSMS < target.Meta.FirstSeenMS {
			target.Meta.FirstSeenMS = req.EventTSMS
		}
		if req.EventTSMS > target.Meta.LastSeenMS {
			target.Meta.LastSeenMS = req.EventTSMS
		}
	}
	target.Meta.UpdatedAtMS = nowMS
	target.Meta.Version++
	target.SyncMeta(spec)
	return target, eval, nil
}

// ApplyFeatureOps validates and applies feature mutations onto entity atomically in deterministic key order.
// On any error, entity is left completely unchanged (zero partial writes or ghost features).
func ApplyFeatureOps(entity *EntityState, ops map[string]FeatureOp, eventTSMS int64, spec ModelSpec) error {
	if entity == nil {
		return fmt.Errorf("cannot apply ops to nil entity")
	}
	staged := entity.Clone()
	if staged.Features == nil {
		staged.Features = make(map[string]FeatureState)
	}
	names := make([]string, 0, len(ops))
	for k := range ops {
		names = append(names, k)
	}
	sort.Strings(names)

	for _, fname := range names {
		op := ops[fname]
		if err := applySingleOp(staged, fname, op, eventTSMS, spec); err != nil {
			return fmt.Errorf("feature %q: %w", fname, err)
		}
	}
	staged.SyncMeta(spec)
	*entity = *staged
	return nil
}

func validateOpAgainstSchema(fname string, op FeatureOp, spec ModelSpec) error {
	if err := validateFeatureName(fname); err != nil {
		return err
	}
	// OpReset is always permitted under strict_schema so deprecated/legacy features can be cleaned up
	// (UpdateGate G2/G3 still protects non-cold or unobserved features before ops run).
	if op.Kind == OpReset {
		return nil
	}
	fspec, declared := spec.SpecFor(fname)
	if spec.StrictSchema && !declared {
		return fmt.Errorf("undeclared feature %q rejected under strict_schema", fname)
	}
	if declared && fspec.Type != "" {
		if targetType, ok := op.TargetType(); ok && targetType != fspec.Type {
			return fmt.Errorf("%w: schema declares %s, op targets %s", ErrFeatureTypeMismatch, fspec.Type, targetType)
		}
	}
	return nil
}

func applySingleOp(entity *EntityState, fname string, op FeatureOp, eventTSMS int64, spec ModelSpec) error {
	if err := validateOpAgainstSchema(fname, op, spec); err != nil {
		return err
	}
	if op.Kind == OpReset {
		delete(entity.Features, fname)
		if entity.Meta != nil && entity.Meta.FeatureManifest != nil {
			delete(entity.Meta.FeatureManifest, fname)
		}
		return nil
	}
	if entity.isManifestUnloaded(fname) {
		return ErrUnloadedFeature
	}
	if !entityHasFeature(entity, fname) && entity.TotalFeatureCount() >= MaxFeaturesPerEntity {
		return fmt.Errorf("entity exceeds maximum of %d features", MaxFeaturesPerEntity)
	}
	fspec, _ := spec.SpecFor(fname)
	existing := entity.Features[fname]

	switch op.Kind {
	case OpMergeState:
		if op.State == nil {
			return fmt.Errorf("merge_state requires non-nil state")
		}
		if err := op.State.Validate(); err != nil {
			return err
		}
		incoming := op.State.Clone()
		refreshDerivedCaches(incoming)
		if existing != nil {
			return existing.Merge(incoming)
		}
		entity.Features[fname] = incoming
		return nil

	case OpObserveNumeric:
		effClamp := op.ClampSigma
		if effClamp == nil {
			effClamp = fspec.ClampSigma
		}
		effDecay := op.DecayHalfLifeSecs
		if effDecay == nil {
			effDecay = fspec.DecayHalfLifeSecs
		}
		if existing != nil {
			s, ok := existing.(*NumericStatsState)
			if !ok {
				return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, existing.Type(), PrimitiveNumericStats)
			}
			return s.ObserveWithOptions(op.Value, eventTSMS, effClamp, effDecay)
		}
		s := &NumericStatsState{}
		if err := s.ObserveWithOptions(op.Value, eventTSMS, effClamp, effDecay); err != nil {
			return err
		}
		entity.Features[fname] = s
		return nil

	case OpObserveNumericBatch:
		effDecay := fspec.DecayHalfLifeSecs
		if existing != nil {
			s, ok := existing.(*NumericStatsState)
			if !ok {
				return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, existing.Type(), PrimitiveNumericStats)
			}
			return s.ObserveBatch(op.BatchCount, op.BatchMean, op.BatchM2, op.BatchMin, op.BatchMax, op.BatchLast, eventTSMS)
		}
		s, err := NewNumericStatsState(effDecay)
		if err != nil {
			return err
		}
		if err := s.ObserveBatch(op.BatchCount, op.BatchMean, op.BatchM2, op.BatchMin, op.BatchMax, op.BatchLast, eventTSMS); err != nil {
			return err
		}
		entity.Features[fname] = s
		return nil

	case OpUpdateEMA:
		if existing != nil {
			s, ok := existing.(*EmaState)
			if !ok {
				return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, existing.Type(), PrimitiveEMA)
			}
			return s.Update(op.Value, op.HalfLifeSecs, eventTSMS)
		}
		effHL := DefaultEMAHalfLifeSecs
		if op.HalfLifeSecs != nil {
			effHL = *op.HalfLifeSecs
		} else if fspec.HalfLifeSecs != nil {
			effHL = *fspec.HalfLifeSecs
		} else if fspec.DecayHalfLifeSecs != nil {
			effHL = *fspec.DecayHalfLifeSecs
		}
		s, err := NewEmaState(op.Value, effHL, eventTSMS)
		if err != nil {
			return err
		}
		entity.Features[fname] = s
		return nil

	case OpObserveHLL, OpObserveHLLBatch:
		if existing != nil {
			s, ok := existing.(*HyperLogLogState)
			if !ok {
				return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, existing.Type(), PrimitiveHyperLogLog)
			}
			if op.Kind == OpObserveHLLBatch {
				if len(op.Items) == 0 {
					return nil
				}
				return s.ObserveBatch(op.Items)
			}
			_, err := s.Observe(op.Item)
			return err
		}
		if op.Kind == OpObserveHLLBatch && len(op.Items) == 0 {
			return nil
		}
		p := DefaultHLLPrecision
		if op.Precision != nil {
			p = *op.Precision
		} else if fspec.Precision != nil {
			p = *fspec.Precision
		}
		s, err := NewHyperLogLogState(p)
		if err != nil {
			return err
		}
		if op.Kind == OpObserveHLLBatch {
			if err := s.ObserveBatch(op.Items); err != nil {
				return err
			}
		} else {
			if _, err := s.Observe(op.Item); err != nil {
				return err
			}
		}
		entity.Features[fname] = s
		return nil

	case OpObserveContextualNumeric:
		effMax := DefaultMaxContexts
		if op.MaxContexts != nil {
			effMax = *op.MaxContexts
		} else if fspec.MaxContexts != nil {
			effMax = *fspec.MaxContexts
		}
		effClamp := op.ClampSigma
		if effClamp == nil {
			effClamp = fspec.ClampSigma
		}
		effDecay := op.DecayHalfLifeSecs
		if effDecay == nil {
			effDecay = fspec.DecayHalfLifeSecs
		}
		if existing != nil {
			s, ok := existing.(*ContextualNumericState)
			if !ok {
				return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, existing.Type(), PrimitiveContextualNumeric)
			}
			if op.MaxContexts != nil {
				if err := validateContextualParams(*op.MaxContexts, nil, nil); err != nil {
					return err
				}
			}
			return s.Observe(op.Context, op.Value, eventTSMS, effClamp, effDecay)
		}
		s, err := NewContextualNumericState(effMax, effClamp, effDecay)
		if err != nil {
			return err
		}
		if err := s.Observe(op.Context, op.Value, eventTSMS, effClamp, effDecay); err != nil {
			return err
		}
		entity.Features[fname] = s
		return nil

	case OpObserveQuantile, OpObserveQuantileBatch:
		if existing != nil {
			s, ok := existing.(*QuantileState)
			if !ok {
				return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, existing.Type(), PrimitiveQuantile)
			}
			if op.MaxCentroids != nil {
				if err := s.SetMaxCentroids(*op.MaxCentroids); err != nil {
					return err
				}
			}
			if op.Kind == OpObserveQuantileBatch {
				return s.ObserveBatch(op.Values)
			}
			return s.Observe(op.Value)
		}
		if op.Kind == OpObserveQuantileBatch && len(op.Values) == 0 {
			return nil
		}
		effMC := DefaultMaxCentroids
		if op.MaxCentroids != nil {
			effMC = *op.MaxCentroids
		} else if fspec.MaxCentroids != nil {
			effMC = *fspec.MaxCentroids
		}
		s, err := NewQuantileState(effMC)
		if err != nil {
			return err
		}
		if op.Kind == OpObserveQuantileBatch {
			if err := s.ObserveBatch(op.Values); err != nil {
				return err
			}
		} else {
			if err := s.Observe(op.Value); err != nil {
				return err
			}
		}
		entity.Features[fname] = s
		return nil

	case OpObserveRate:
		effAlpha := op.PriorAlpha
		if effAlpha == nil {
			effAlpha = fspec.PriorAlpha
		}
		effBeta := op.PriorBeta
		if effBeta == nil {
			effBeta = fspec.PriorBeta
		}
		effDecay := op.DecayHalfLifeSecs
		if effDecay == nil {
			effDecay = fspec.DecayHalfLifeSecs
		}
		if existing != nil {
			s, ok := existing.(*RateStatsState)
			if !ok {
				return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, existing.Type(), PrimitiveRateStats)
			}
			return s.Observe(op.Successes, op.Trials, eventTSMS, op.PriorAlpha, op.PriorBeta, effDecay)
		}
		s, err := NewRateStatsState(effAlpha, effBeta, effDecay)
		if err != nil {
			return err
		}
		if err := s.Observe(op.Successes, op.Trials, eventTSMS, nil, nil, nil); err != nil {
			return err
		}
		entity.Features[fname] = s
		return nil

	case OpObserveChangePoint:
		if existing != nil {
			s, ok := existing.(*ChangePointState)
			if !ok {
				return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, existing.Type(), PrimitiveChangePoint)
			}
			_, err := s.Observe(op.Value, eventTSMS, op.DriftK, op.ThresholdH, op.AutoReset)
			return err
		}
		dk := DefaultCusumDriftK
		if op.DriftK != nil {
			dk = *op.DriftK
		} else if fspec.DriftK != nil {
			dk = *fspec.DriftK
		}
		th := DefaultCusumThresholdH
		if op.ThresholdH != nil {
			th = *op.ThresholdH
		} else if fspec.ThresholdH != nil {
			th = *fspec.ThresholdH
		}
		ar := false
		if op.AutoReset != nil {
			ar = *op.AutoReset
		} else if fspec.AutoReset != nil {
			ar = *fspec.AutoReset
		}
		s, err := NewChangePointState(dk, th, ar)
		if err != nil {
			return err
		}
		if _, err := s.Observe(op.Value, eventTSMS, nil, nil, nil); err != nil {
			return err
		}
		entity.Features[fname] = s
		return nil

	case OpObserveWindow:
		if existing != nil {
			s, ok := existing.(*RollingWindowState)
			if !ok {
				return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, existing.Type(), PrimitiveRollingWindow)
			}
			return s.Observe(op.Value, eventTSMS)
		}
		bs := DefaultWindowBucketSecs
		if op.BucketSecs != nil {
			bs = *op.BucketSecs
		} else if fspec.BucketSecs != nil {
			bs = *fspec.BucketSecs
		}
		nb := DefaultWindowNumBuckets
		if op.NumBuckets != nil {
			nb = *op.NumBuckets
		} else if fspec.NumBuckets != nil {
			nb = *fspec.NumBuckets
		}
		s, err := NewRollingWindowState(bs, nb)
		if err != nil {
			return err
		}
		if err := s.Observe(op.Value, eventTSMS); err != nil {
			return err
		}
		entity.Features[fname] = s
		return nil

	case OpObserveRollingDistinct, OpObserveRollingDistinctBatch:
		if existing != nil {
			s, ok := existing.(*RollingDistinctState)
			if !ok {
				return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, existing.Type(), PrimitiveRollingDistinct)
			}
			if op.Kind == OpObserveRollingDistinctBatch && len(op.Items) == 0 {
				return nil
			}
			if op.Kind == OpObserveRollingDistinct {
				return s.Observe(op.Item, eventTSMS)
			}
			return s.ObserveBatch(op.Items, eventTSMS)
		}
		if op.Kind == OpObserveRollingDistinctBatch && len(op.Items) == 0 {
			return nil
		}
		s, err := newRollingDistinctFromOp(op, fspec)
		if err != nil {
			return err
		}
		if op.Kind == OpObserveRollingDistinct {
			if err := s.Observe(op.Item, eventTSMS); err != nil {
				return err
			}
		} else {
			if err := s.ObserveBatch(op.Items, eventTSMS); err != nil {
				return err
			}
		}
		entity.Features[fname] = s
		return nil

	case OpObservePeriodic:
		effDecay := op.DecayHalfLifeSecs
		if effDecay == nil {
			effDecay = fspec.DecayHalfLifeSecs
		}
		if existing != nil {
			s, ok := existing.(*PeriodicProfileState)
			if !ok {
				return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, existing.Type(), PrimitivePeriodicProfile)
			}
			return s.ObserveWithDecay(op.Value, eventTSMS, effDecay)
		}
		cycle := op.Cycle
		if cycle == "" {
			cycle = fspec.Cycle
		}
		if cycle == "" {
			cycle = CycleHourly24
		}
		tz := DefaultTzOffsetMins
		if op.TzOffsetMins != nil {
			tz = *op.TzOffsetMins
		} else if fspec.TzOffsetMins != nil {
			tz = *fspec.TzOffsetMins
		}
		s, err := NewPeriodicProfileStateWithDecay(cycle, tz, effDecay)
		if err != nil {
			return err
		}
		if err := s.ObserveWithDecay(op.Value, eventTSMS, nil); err != nil {
			return err
		}
		entity.Features[fname] = s
		return nil

	case OpObserveCategory:
		cnt := uint64(1)
		if op.Count != nil {
			cnt = *op.Count
		}
		if existing != nil {
			s, ok := existing.(*CategoryFreqState)
			if !ok {
				return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, existing.Type(), PrimitiveCategoryFreq)
			}
			return s.Observe(op.Key, cnt, op.MaxEntries, op.SubkeyTTLSecs, op.DecayHalfLifeSecs, eventTSMS)
		}
		maxE := DefaultMaxCategoryEntries
		if op.MaxEntries != nil {
			maxE = *op.MaxEntries
		} else if fspec.MaxEntries != nil {
			maxE = *fspec.MaxEntries
		}
		ttl := op.SubkeyTTLSecs
		if ttl == nil {
			ttl = fspec.SubkeyTTLSecs
		}
		hl := op.DecayHalfLifeSecs
		if hl == nil {
			hl = fspec.DecayHalfLifeSecs
		}
		s, err := NewCategoryFreqState(maxE, ttl, hl)
		if err != nil {
			return err
		}
		if err := s.Observe(op.Key, cnt, nil, nil, nil, eventTSMS); err != nil {
			return err
		}
		entity.Features[fname] = s
		return nil

	default:
		return fmt.Errorf("unknown feature op kind %q", op.Kind)
	}
}

func newRollingDistinctFromOp(op FeatureOp, fspec FeatureSpec) (*RollingDistinctState, error) {
	bs := DefaultDistinctBucketSecs
	if op.BucketSecs != nil {
		bs = *op.BucketSecs
	} else if fspec.BucketSecs != nil {
		bs = *fspec.BucketSecs
	}
	nb := DefaultDistinctNumBuckets
	if op.NumBuckets != nil {
		nb = *op.NumBuckets
	} else if fspec.NumBuckets != nil {
		nb = *fspec.NumBuckets
	}
	et := DefaultDistinctExactThreshold
	if op.ExactThreshold != nil {
		et = *op.ExactThreshold
	} else if fspec.ExactThreshold != nil {
		et = *fspec.ExactThreshold
	}
	p := DefaultDistinctPrecision
	if op.Precision != nil {
		p = *op.Precision
	} else if fspec.Precision != nil {
		p = *fspec.Precision
	}
	cs := op.HistoryClampSigma
	if cs == nil {
		cs = fspec.HistoryClampSigma
	}
	if cs == nil {
		d := DefaultHistoryClampSigma
		cs = &d
	}
	return NewRollingDistinctState(bs, nb, et, p, cs)
}

// ApplyWindowOnlyOps applies ONLY gate_behavior: window_only ops onto entity atomically using tainted writes,
// protecting clean baselines while still accumulating active attack counts / distinct fanout.
// On any error, entity is left completely unchanged.
func ApplyWindowOnlyOps(entity *EntityState, ops map[string]FeatureOp, eventTSMS int64, spec ModelSpec) (bool, error) {
	if entity == nil {
		return false, fmt.Errorf("cannot apply window_only ops to nil entity")
	}
	staged := entity.Clone()
	if staged.Features == nil {
		staged.Features = make(map[string]FeatureState)
	}
	names := make([]string, 0, len(ops))
	for k := range ops {
		names = append(names, k)
	}
	sort.Strings(names)

	appliedAny := false
	for _, fname := range names {
		if spec.GateBehaviorFor(fname) != GateWindowOnly {
			continue
		}
		op := ops[fname]
		if err := validateOpAgainstSchema(fname, op, spec); err != nil {
			return false, fmt.Errorf("feature %q: %w", fname, err)
		}
		if op.Kind == OpObserveWindow || op.Kind == OpObserveRollingDistinct || op.Kind == OpObserveRollingDistinctBatch {
			if staged.isManifestUnloaded(fname) {
				return false, fmt.Errorf("feature %q: %w", fname, ErrUnloadedFeature)
			}
		}
		if !entityHasFeature(staged, fname) && staged.TotalFeatureCount() >= MaxFeaturesPerEntity {
			return false, fmt.Errorf("entity exceeds maximum of %d features", MaxFeaturesPerEntity)
		}
		fspec, _ := spec.SpecFor(fname)
		existing := staged.Features[fname]

		switch op.Kind {
		case OpObserveWindow:
			if existing != nil {
				s, ok := existing.(*RollingWindowState)
				if !ok {
					return false, fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, existing.Type(), PrimitiveRollingWindow)
				}
				if err := s.ObserveTainted(op.Value, eventTSMS); err != nil {
					return false, err
				}
			} else {
				bs := DefaultWindowBucketSecs
				if op.BucketSecs != nil {
					bs = *op.BucketSecs
				} else if fspec.BucketSecs != nil {
					bs = *fspec.BucketSecs
				}
				nb := DefaultWindowNumBuckets
				if op.NumBuckets != nil {
					nb = *op.NumBuckets
				} else if fspec.NumBuckets != nil {
					nb = *fspec.NumBuckets
				}
				s, err := NewRollingWindowState(bs, nb)
				if err != nil {
					return false, err
				}
				if err := s.ObserveTainted(op.Value, eventTSMS); err != nil {
					return false, err
				}
				staged.Features[fname] = s
			}
			appliedAny = true

		case OpObserveRollingDistinct:
			if existing != nil {
				s, ok := existing.(*RollingDistinctState)
				if !ok {
					return false, fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, existing.Type(), PrimitiveRollingDistinct)
				}
				if err := s.ObserveTainted(op.Item, eventTSMS); err != nil {
					return false, err
				}
			} else {
				s, err := newRollingDistinctFromOp(op, fspec)
				if err != nil {
					return false, err
				}
				if err := s.ObserveTainted(op.Item, eventTSMS); err != nil {
					return false, err
				}
				staged.Features[fname] = s
			}
			appliedAny = true

		case OpObserveRollingDistinctBatch:
			if existing != nil {
				s, ok := existing.(*RollingDistinctState)
				if !ok {
					return false, fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, existing.Type(), PrimitiveRollingDistinct)
				}
				if len(op.Items) == 0 {
					continue
				}
				if err := s.ObserveTaintedBatch(op.Items, eventTSMS); err != nil {
					return false, err
				}
			} else {
				if len(op.Items) == 0 {
					continue
				}
				s, err := newRollingDistinctFromOp(op, fspec)
				if err != nil {
					return false, err
				}
				if err := s.ObserveTaintedBatch(op.Items, eventTSMS); err != nil {
					return false, err
				}
				staged.Features[fname] = s
			}
			appliedAny = true
		}
	}
	if appliedAny {
		staged.SyncMeta(spec)
		*entity = *staged
	}
	return appliedAny, nil
}

type hashedRollupMember struct {
	key string
	h1  uint64
	h2  uint64
	ent *EntityState
}

// ComputePeerRollup aggregates eligible member entities into a deterministic peer-group rollup
// EntityState enforcing the N_max = 4000 member cap (via unbiased Murmur3 hash-ordered sampling),
// deduplication by EntityKey, prefix exclusion, minMembers >= 3 floor, and full output validation.
func (eng *Engine) ComputePeerRollup(spec ModelSpec, targetKey string, members []*EntityState, opts *PeerRollupOptions) (*EntityState, *PeerRollupReport, error) {
	if err := validateEntityKey(targetKey); err != nil {
		return nil, nil, fmt.Errorf("rollup targetKey: %w", err)
	}
	if err := spec.Validate(); err != nil {
		return nil, nil, err
	}
	maxMembers := DefaultRollupMaxMembers
	minMembers := DefaultRollupMinMembers
	excludeKey := ""
	var excludePrefixes []string
	var featureFilter map[string]struct{}
	var nowMS int64
	if opts != nil {
		if opts.MaxMembers < 0 {
			return nil, nil, fmt.Errorf("rollup max_members (%d) must be >= 0", opts.MaxMembers)
		}
		if opts.MaxMembers > 0 {
			if opts.MaxMembers > DefaultRollupMaxMembers {
				return nil, nil, fmt.Errorf("rollup max_members (%d) exceeds deterministic cap %d", opts.MaxMembers, DefaultRollupMaxMembers)
			}
			maxMembers = opts.MaxMembers
		}
		if opts.MinMembers != 0 {
			if opts.MinMembers < DefaultRollupMinMembers {
				return nil, nil, fmt.Errorf("rollup min_members (%d) must be >= %d", opts.MinMembers, DefaultRollupMinMembers)
			}
			minMembers = opts.MinMembers
		}
		if minMembers > maxMembers {
			return nil, nil, fmt.Errorf("rollup min_members (%d) cannot exceed max_members (%d)", minMembers, maxMembers)
		}
		if opts.ExcludeEntityKey != "" {
			if err := validateEntityKey(opts.ExcludeEntityKey); err != nil {
				return nil, nil, fmt.Errorf("rollup exclude_entity_key: %w", err)
			}
		}
		excludeKey = opts.ExcludeEntityKey
		excludePrefixes = opts.ExcludePrefixes
		nowMS = opts.NowMS
		if len(opts.FeatureNames) > 0 {
			featureFilter = make(map[string]struct{}, len(opts.FeatureNames))
			for _, f := range opts.FeatureNames {
				if err := validateFeatureName(f); err != nil {
					return nil, nil, fmt.Errorf("rollup feature_names: %w", err)
				}
				featureFilter[f] = struct{}{}
			}
		}
	}

	seenIdx := make(map[string]int, len(members))
	eligible := make([]hashedRollupMember, 0, len(members))
	for _, m := range members {
		if m == nil || m.Meta == nil || m.Meta.EntityKey == "" {
			continue
		}
		if m.Meta.IsRollup {
			continue
		}
		key := m.Meta.EntityKey
		if matchesTargetPrefix(key, targetKey) || (excludeKey != "" && key == excludeKey) {
			continue
		}
		excludedByPrefix := false
		for _, pfx := range excludePrefixes {
			if pfx != "" && strings.HasPrefix(key, pfx) {
				excludedByPrefix = true
				break
			}
		}
		if excludedByPrefix {
			continue
		}
		if idx, dup := seenIdx[key]; dup {
			prev := eligible[idx].ent
			if m.Meta.Version > prev.Meta.Version ||
				(m.Meta.Version == prev.Meta.Version && m.Meta.UpdatedAtMS > prev.Meta.UpdatedAtMS) {
				eligible[idx].ent = m
			}
			continue
		}
		h1, h2 := Murmur3X64_128([]byte(key), PeerRollupHashSeed)
		seenIdx[key] = len(eligible)
		eligible = append(eligible, hashedRollupMember{
			key: key,
			h1:  h1,
			h2:  h2,
			ent: m,
		})
	}

	// Deterministic hash-ordered selection eliminates lexicographic prefix bias when capping at maxMembers.
	sort.Slice(eligible, func(i, j int) bool {
		if eligible[i].h1 != eligible[j].h1 {
			return eligible[i].h1 < eligible[j].h1
		}
		if eligible[i].h2 != eligible[j].h2 {
			return eligible[i].h2 < eligible[j].h2
		}
		return eligible[i].key < eligible[j].key
	})

	report := &PeerRollupReport{
		TargetKey:       targetKey,
		EligibleMembers: len(eligible),
	}
	if len(eligible) < minMembers {
		return nil, report, fmt.Errorf("%w: got %d eligible members, need >= %d", ErrInsufficientRollupMembers, len(eligible), minMembers)
	}
	selected := eligible
	if len(selected) > maxMembers {
		selected = selected[:maxMembers]
		report.Capped = true
	}
	if len(selected) < minMembers {
		return nil, report, fmt.Errorf("%w: got %d selected members, need >= %d", ErrInsufficientRollupMembers, len(selected), minMembers)
	}
	report.IncludedMembers = len(selected)

	rollup := NewEntityState(targetKey)
	rollup.Meta.IsRollup = true
	hasSeenBounds := false

	for _, item := range selected {
		m := item.ent
		if m.Meta != nil && (m.Meta.Version > 0 || m.Meta.FirstSeenMS != 0 || m.Meta.LastSeenMS != 0) {
			if !hasSeenBounds {
				rollup.Meta.FirstSeenMS = m.Meta.FirstSeenMS
				rollup.Meta.LastSeenMS = m.Meta.LastSeenMS
				hasSeenBounds = true
			} else {
				if m.Meta.FirstSeenMS < rollup.Meta.FirstSeenMS {
					rollup.Meta.FirstSeenMS = m.Meta.FirstSeenMS
				}
				if m.Meta.LastSeenMS > rollup.Meta.LastSeenMS {
					rollup.Meta.LastSeenMS = m.Meta.LastSeenMS
				}
			}
		}
		fnames := make([]string, 0, len(m.Features))
		for fn := range m.Features {
			fnames = append(fnames, fn)
		}
		sort.Strings(fnames)

		for _, fname := range fnames {
			fstate := m.Features[fname]
			if fstate == nil {
				continue
			}
			if featureFilter != nil {
				if _, ok := featureFilter[fname]; !ok {
					continue
				}
			}
			fspec, declared := spec.SpecFor(fname)
			if spec.StrictSchema && !declared {
				continue
			}
			if declared && fspec.Type != "" && fspec.Type != fstate.Type() {
				continue
			}
			if err := fstate.Validate(); err != nil {
				return nil, report, fmt.Errorf("rollup member feature %q invalid: %w", fname, err)
			}

			cleaned := fstate.Clone()
			refreshDerivedCaches(cleaned)

			existing, exists := rollup.Features[fname]
			if !exists {
				if len(rollup.Features) >= MaxFeaturesPerEntity {
					return nil, report, fmt.Errorf("rollup entity exceeds maximum of %d features", MaxFeaturesPerEntity)
				}
				switch seededSrc := cleaned.(type) {
				case *RollingDistinctState:
					seeded, err := seededSrc.IntoPeerSummary()
					if err != nil {
						return nil, report, fmt.Errorf("rollup feature %q: %w", fname, err)
					}
					rollup.Features[fname] = seeded
				case *ContextualNumericState:
					seededSrc.MaxContexts = MaxAllowedContexts
					rollup.Features[fname] = seededSrc
				default:
					rollup.Features[fname] = cleaned
				}
				continue
			}

			switch dst := existing.(type) {
			case *RollingDistinctState:
				srcRD, ok2 := cleaned.(*RollingDistinctState)
				if !ok2 {
					return nil, report, fmt.Errorf("rollup feature %q: %w", fname, ErrFeatureTypeMismatch)
				}
				if err := dst.MergeForPeerRollup(srcRD); err != nil {
					return nil, report, fmt.Errorf("rollup feature %q: %w", fname, err)
				}
			case *HyperLogLogState:
				srcHLL, ok2 := cleaned.(*HyperLogLogState)
				if !ok2 {
					return nil, report, fmt.Errorf("rollup feature %q: %w", fname, ErrFeatureTypeMismatch)
				}
				if err := dst.MergeUnionBuffered(srcHLL); err != nil {
					return nil, report, fmt.Errorf("rollup feature %q: %w", fname, err)
				}
			case *QuantileState:
				srcQ, ok2 := cleaned.(*QuantileState)
				if !ok2 {
					return nil, report, fmt.Errorf("rollup feature %q: %w", fname, ErrFeatureTypeMismatch)
				}
				dst.MergeBuffered(srcQ)
			default:
				if err := existing.Merge(cleaned); err != nil {
					return nil, report, fmt.Errorf("rollup feature %q: %w", fname, err)
				}
			}
		}
	}

	for _, st := range rollup.Features {
		switch s := st.(type) {
		case *HyperLogLogState:
			s.FinalizeMerge()
		case *QuantileState:
			s.FinalizeMerge()
		}
	}

	rollup.Meta.UpdatedAtMS = nowMS
	rollup.Meta.Version = 1
	rollup.SyncMeta(spec)
	if err := rollup.Validate(); err != nil {
		return nil, report, fmt.Errorf("rollup entity validation failed: %w", err)
	}
	return rollup, report, nil
}
