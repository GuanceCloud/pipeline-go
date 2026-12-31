package modeling

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

const (
	// DefaultHLLPrecision is the default HyperLogLog precision (p=10, m=1024 registers, ~2.2 KiB JSON).
	DefaultHLLPrecision uint8 = 10
	// MinHLLPrecision is the minimum supported HyperLogLog precision (m=256 registers).
	MinHLLPrecision uint8 = 8
	// MaxHLLPrecision is the maximum supported HyperLogLog precision (p=14, m=16384 registers, ~33 KiB JSON < 64 KiB cap).
	MaxHLLPrecision uint8 = 14
)

// HyperLogLogState estimates distinct cardinality with deterministic MurmurHash3-x64-128,
// Ertl's monotonic zero-register correction, O(1) incremental rho histogram tracking,
// mixed-precision register folding, and "registers_hex" JSON wire compatibility.
type HyperLogLogState struct {
	Precision         uint8
	Cardinality       uint64
	TotalObservations uint64
	Registers         []byte
	rhoHist           *[65]uint32
}

type hllWire struct {
	Precision         uint8  `json:"precision"`
	Cardinality       uint64 `json:"cardinality"`
	TotalObservations uint64 `json:"total_observations"`
	RegistersHex      string `json:"registers_hex"`
}

// MarshalJSON encodes Registers as lowercase hex under "registers_hex" for full wire compatibility.
func (s HyperLogLogState) MarshalJSON() ([]byte, error) {
	return json.Marshal(hllWire{
		Precision:         s.Precision,
		Cardinality:       s.Cardinality,
		TotalObservations: s.TotalObservations,
		RegistersHex:      hex.EncodeToString(s.Registers),
	})
}

// UnmarshalJSON decodes an HLL object with "registers_hex", rejecting oversized or malformed hex.
func (s *HyperLogLogState) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("hyperloglog JSON must be an object")
	}
	var wire hllWire
	if err := json.Unmarshal(trimmed, &wire); err != nil {
		return err
	}
	// Max valid HLL p=14 -> 16384 bytes = 32768 hex chars; cap at 65536 hex chars matching Rust hex_vec_serde.
	if len(wire.RegistersHex) > 65536 {
		return fmt.Errorf("hyperloglog registers_hex exceeds 32 KiB limit")
	}
	regs, err := hex.DecodeString(wire.RegistersHex)
	if err != nil {
		return fmt.Errorf("invalid hyperloglog registers_hex: %w", err)
	}
	*s = HyperLogLogState{
		Precision:         wire.Precision,
		Cardinality:       wire.Cardinality,
		TotalObservations: wire.TotalObservations,
		Registers:         regs,
		rhoHist:           nil,
	}
	return nil
}

func validateHLLPrecision(p uint8) error {
	if p < MinHLLPrecision || p > MaxHLLPrecision {
		return fmt.Errorf("HLL precision must be in %d..=%d", MinHLLPrecision, MaxHLLPrecision)
	}
	return nil
}

// NewHyperLogLogState constructs a fresh validated HyperLogLogState with precision p in 8..=14.
func NewHyperLogLogState(precision uint8) (*HyperLogLogState, error) {
	if err := validateHLLPrecision(precision); err != nil {
		return nil, err
	}
	m := 1 << precision
	hist := new([65]uint32)
	hist[0] = uint32(m)
	return &HyperLogLogState{
		Precision:         precision,
		Cardinality:       0,
		TotalObservations: 0,
		Registers:         make([]byte, m),
		rhoHist:           hist,
	}, nil
}

func (s *HyperLogLogState) Type() PrimitiveType        { return PrimitiveHyperLogLog }
func (s *HyperLogLogState) SampleCount() uint64        { return s.TotalObservations }
func (s *HyperLogLogState) MinScorableSamples() uint64 { return 1 }
func (s *HyperLogLogState) IsScorable(_ int64) bool    { return s.TotalObservations >= 1 }
func (s *HyperLogLogState) EstimatedBytes() int        { return 192 + len(s.Registers)*2 }

func (s *HyperLogLogState) Clone() FeatureState {
	if s == nil {
		return nil
	}
	cp := HyperLogLogState{
		Precision:         s.Precision,
		Cardinality:       s.Cardinality,
		TotalObservations: s.TotalObservations,
	}
	if s.Registers != nil {
		cp.Registers = append([]byte(nil), s.Registers...)
	}
	if s.rhoHist != nil {
		h := *s.rhoHist
		cp.rhoHist = &h
	}
	return &cp
}

// Validate checks precision range, register slice length, and per-register max rho bounds.
func (s *HyperLogLogState) Validate() error {
	if err := validateHLLPrecision(s.Precision); err != nil {
		return err
	}
	m := 1 << s.Precision
	if len(s.Registers) != m {
		return fmt.Errorf("HLL registers length %d does not match 2^%d = %d", len(s.Registers), s.Precision, m)
	}
	maxRho := (64 - s.Precision) + 1
	for _, r := range s.Registers {
		if r > maxRho {
			return fmt.Errorf("HLL register value exceeds maximum valid rho (%d) for precision %d", maxRho, s.Precision)
		}
	}
	return nil
}

func (s *HyperLogLogState) ensureValidForWrite() error {
	if s.rhoHist != nil &&
		s.Precision >= MinHLLPrecision && s.Precision <= MaxHLLPrecision &&
		len(s.Registers) == (1<<s.Precision) {
		return nil
	}
	return s.Validate()
}

// Observe hashes item and updates its HLL register in O(1), returning true if the register advanced.
func (s *HyperLogLogState) Observe(item string) (bool, error) {
	if len(item) > MaxItemStrLen {
		return false, fmt.Errorf("hll item length must be <= %d", MaxItemStrLen)
	}
	if err := s.ensureValidForWrite(); err != nil {
		return false, err
	}
	idx, rho := HLLHash64ToRegister(HLLHash64(item), s.Precision)
	s.TotalObservations = SaturatingAddUint64(s.TotalObservations, 1)
	oldRho := s.Registers[idx]
	if rho > oldRho {
		if s.rhoHist == nil {
			h := BuildRhoHist(s.Registers)
			s.rhoHist = &h
		}
		s.Registers[idx] = rho
		oldIdx := int(oldRho)
		if oldIdx > 64 {
			oldIdx = 64
		}
		newIdx := int(rho)
		if newIdx > 64 {
			newIdx = 64
		}
		s.rhoHist[oldIdx]--
		s.rhoHist[newIdx]++
		s.Cardinality = EstimateHLLCardinalityFromHist(s.rhoHist, s.Precision)
		return true, nil
	}
	if s.rhoHist == nil {
		s.FinalizeMerge()
	}
	return false, nil
}

// ObserveBatch atomically validates and ingests up to MaxBatchObservations items.
func (s *HyperLogLogState) ObserveBatch(items []string) error {
	if len(items) == 0 {
		return nil
	}
	if len(items) > MaxBatchObservations {
		return fmt.Errorf("observe_hll_batch supports at most %d items per op", MaxBatchObservations)
	}
	if err := s.ensureValidForWrite(); err != nil {
		return err
	}
	for _, item := range items {
		if len(item) > MaxItemStrLen {
			return fmt.Errorf("hll item length must be <= %d", MaxItemStrLen)
		}
	}
	if s.rhoHist != nil {
		anyChanged := false
		for _, item := range items {
			idx, rho := HLLHash64ToRegister(HLLHash64(item), s.Precision)
			oldRho := s.Registers[idx]
			if rho > oldRho {
				s.Registers[idx] = rho
				oldIdx := int(oldRho)
				if oldIdx > 64 {
					oldIdx = 64
				}
				newIdx := int(rho)
				if newIdx > 64 {
					newIdx = 64
				}
				s.rhoHist[oldIdx]--
				s.rhoHist[newIdx]++
				anyChanged = true
			}
		}
		s.TotalObservations = SaturatingAddUint64(s.TotalObservations, uint64(len(items)))
		if anyChanged {
			s.Cardinality = EstimateHLLCardinalityFromHist(s.rhoHist, s.Precision)
		}
	} else {
		for _, item := range items {
			idx, rho := HLLHash64ToRegister(HLLHash64(item), s.Precision)
			if rho > s.Registers[idx] {
				s.Registers[idx] = rho
			}
		}
		s.TotalObservations = SaturatingAddUint64(s.TotalObservations, uint64(len(items)))
		s.FinalizeMerge()
	}
	return nil
}

// MergeBuffered performs register-wise max merge for identical precision without recomputing cardinality.
// Call FinalizeMerge once after a batch of buffered merges.
func (s *HyperLogLogState) MergeBuffered(other *HyperLogLogState) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if other == nil {
		return nil
	}
	if err := other.Validate(); err != nil {
		return err
	}
	if s.Precision != other.Precision {
		return fmt.Errorf("cannot merge HLL of precision %d into precision %d", other.Precision, s.Precision)
	}
	for i, b := range other.Registers {
		if b > s.Registers[i] {
			s.Registers[i] = b
		}
	}
	s.rhoHist = nil
	s.TotalObservations = SaturatingAddUint64(s.TotalObservations, other.TotalObservations)
	return nil
}

// MergeUnionBuffered merges another HLL of equal or different precision by folding the higher-precision
// registers down to min(s.Precision, other.Precision), deferring cardinality recomputation until FinalizeMerge.
func (s *HyperLogLogState) MergeUnionBuffered(other *HyperLogLogState) error {
	if other == nil {
		return nil
	}
	if s.Precision == other.Precision {
		return s.MergeBuffered(other)
	}
	if err := s.Validate(); err != nil {
		return err
	}
	if err := other.Validate(); err != nil {
		return err
	}
	if s.Precision > other.Precision {
		regs := append([]byte(nil), other.Registers...)
		foldHLLRegistersInto(regs, s.Registers, s.Precision-other.Precision)
		s.Precision = other.Precision
		s.Registers = regs
	} else {
		foldHLLRegistersInto(s.Registers, other.Registers, other.Precision-s.Precision)
	}
	s.rhoHist = nil
	s.TotalObservations = SaturatingAddUint64(s.TotalObservations, other.TotalObservations)
	return nil
}

// FinalizeMerge rebuilds rhoHist and recomputes Ertl cardinality from raw Registers.
func (s *HyperLogLogState) FinalizeMerge() {
	if s.Validate() == nil {
		hist := BuildRhoHist(s.Registers)
		s.Cardinality = EstimateHLLCardinalityFromHist(&hist, s.Precision)
		s.rhoHist = &hist
	}
}

// Merge implements FeatureState.Merge (strict same-precision register union).
func (s *HyperLogLogState) Merge(other FeatureState) error {
	if other == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	o, ok := other.(*HyperLogLogState)
	if !ok {
		return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, s.Type(), other.Type())
	}
	if o == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	return s.MergeHLL(o)
}

// MergeHLL merges another HyperLogLogState of identical precision and refreshes Cardinality and rhoHist.
func (s *HyperLogLogState) MergeHLL(other *HyperLogLogState) error {
	if err := s.MergeBuffered(other); err != nil {
		return err
	}
	hist := BuildRhoHist(s.Registers)
	s.Cardinality = EstimateHLLCardinalityFromHist(&hist, s.Precision)
	s.rhoHist = &hist
	return nil
}

// FoldRegisters returns a folded copy of s.Registers at targetPrecision <= s.Precision.
func (s *HyperLogLogState) FoldRegisters(targetPrecision uint8) ([]byte, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if err := validateHLLPrecision(targetPrecision); err != nil {
		return nil, err
	}
	return FoldHLLRegisters(s.Registers, targetPrecision)
}

// CardinalityAtPrecision returns the estimated cardinality at precision p <= s.Precision,
// folding registers bijectively when p < s.Precision.
func (s *HyperLogLogState) CardinalityAtPrecision(p uint8) (uint64, bool) {
	if err := s.Validate(); err != nil {
		return 0, false
	}
	if p == s.Precision {
		if s.rhoHist != nil {
			return s.Cardinality, true
		}
		return EstimateHLLCardinality(s.Registers), true
	}
	if p > s.Precision || validateHLLPrecision(p) != nil {
		return 0, false
	}
	regs := make([]byte, 1<<p)
	foldHLLRegistersInto(regs, s.Registers, s.Precision-p)
	return EstimateHLLCardinality(regs), true
}

// Evaluate implements FeatureState.Evaluate, accepting single-item ObsCategory or batch ObsCategoryBatch.
func (s *HyperLogLogState) Evaluate(feature string, obs Observation, _ int64, minSamples *uint64, _ ScoreDirection) (*FeatureEval, error) {
	switch obs.Kind {
	case ObsCategory:
		return s.EvaluateItem(feature, obs.Category, minSamples)
	case ObsCategoryBatch:
		return s.EvaluateBatch(feature, obs.BatchItems, minSamples)
	default:
		return nil, fmt.Errorf("%w: hyperloglog expects category or category_batch observation, got %s", ErrFeatureTypeMismatch, obs.Kind)
	}
}

// EvaluateItem scores a single item against the HLL sketch (0.45 if it would advance a register
// on a non-empty sketch, 0.05 otherwise).
func (s *HyperLogLogState) EvaluateItem(feature, item string, minSamples *uint64) (*FeatureEval, error) {
	if len(item) > MaxItemStrLen {
		return nil, fmt.Errorf("hll item length must be <= %d", MaxItemStrLen)
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	idx, rho := HLLHash64ToRegister(HLLHash64(item), s.Precision)
	wouldAdvance := rho > s.Registers[idx]
	anomalyScore := 0.05
	if wouldAdvance && s.Cardinality > 0 {
		anomalyScore = 0.45
	}
	var reasons []string
	if wouldAdvance {
		reasons = append(reasons, fmt.Sprintf("hll_register_advanced (est_cardinality=%d)", s.Cardinality))
	}
	mat := MaturityFromSamples(s.TotalObservations, minSamples)
	status := "ok"
	if mat == MaturityCold {
		status = "cold"
	}
	return &FeatureEval{
		Feature:          feature,
		PrimitiveType:    PrimitiveHyperLogLog,
		Status:           status,
		Maturity:         mat,
		EffectiveSamples: s.TotalObservations,
		Score:            anomalyScore,
		Severity:         SeverityFromScore(anomalyScore),
		Reasons:          reasons,
		Unscorable:       s.TotalObservations < 1,
		InGate:           true,
		Metrics: map[string]any{
			"observed":               item,
			"estimated_cardinality":  s.Cardinality,
			"total_observations":     s.TotalObservations,
			"would_advance_register": wouldAdvance,
			"precision":              int(s.Precision),
		},
	}, nil
}

// EvaluateBatch scores a batch of items read-only against the HLL sketch without mutating state.
func (s *HyperLogLogState) EvaluateBatch(feature string, items []string, minSamples *uint64) (*FeatureEval, error) {
	if len(items) == 0 {
		return nil, fmt.Errorf("hll batch observation requires at least 1 item")
	}
	if len(items) > MaxBatchObservations {
		return nil, fmt.Errorf("hll batch observation length (%d) exceeds maximum %d", len(items), MaxBatchObservations)
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	advancing := 0
	for _, item := range items {
		if len(item) > MaxItemStrLen {
			return nil, fmt.Errorf("hll item length must be <= %d", MaxItemStrLen)
		}
		idx, rho := HLLHash64ToRegister(HLLHash64(item), s.Precision)
		if rho > s.Registers[idx] {
			advancing++
		}
	}
	wouldAdvance := advancing > 0
	anomalyScore := 0.05
	if wouldAdvance && s.Cardinality > 0 {
		anomalyScore = 0.45
	}
	var reasons []string
	if wouldAdvance {
		reasons = append(reasons, fmt.Sprintf("hll_register_advanced (est_cardinality=%d)", s.Cardinality))
	}
	mat := MaturityFromSamples(s.TotalObservations, minSamples)
	status := "ok"
	if mat == MaturityCold {
		status = "cold"
	}
	return &FeatureEval{
		Feature:          feature,
		PrimitiveType:    PrimitiveHyperLogLog,
		Status:           status,
		Maturity:         mat,
		EffectiveSamples: s.TotalObservations,
		Score:            anomalyScore,
		Severity:         SeverityFromScore(anomalyScore),
		Reasons:          reasons,
		Unscorable:       s.TotalObservations < 1,
		InGate:           true,
		Metrics: map[string]any{
			"observed":               items,
			"batch_size":             len(items),
			"advancing_items":        advancing,
			"estimated_cardinality":  s.Cardinality,
			"total_observations":     s.TotalObservations,
			"would_advance_register": wouldAdvance,
			"precision":              int(s.Precision),
		},
	}, nil
}
