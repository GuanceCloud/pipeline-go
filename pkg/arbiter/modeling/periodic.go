package modeling

import (
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
)

const DefaultTzOffsetMins int32 = 0

// PeriodicCycle selects the cyclic slot resolution of a PeriodicProfileState.
type PeriodicCycle string

const (
	CycleHourly24         PeriodicCycle = "hourly24"
	CycleWeekdayWeekend48 PeriodicCycle = "weekday_weekend48"
	CycleWeekly168        PeriodicCycle = "weekly168"
)

// Valid reports whether c is a recognized PeriodicCycle.
func (c PeriodicCycle) Valid() bool {
	return c == CycleHourly24 || c == CycleWeekdayWeekend48 || c == CycleWeekly168
}

// NumSlots returns the slot count for c (24, 48, or 168).
func (c PeriodicCycle) NumSlots() int {
	switch c {
	case CycleWeekdayWeekend48:
		return 48
	case CycleWeekly168:
		return 168
	default:
		return 24
	}
}

// SlotIndex maps an epoch millisecond timestamp (including negative pre-1970 timestamps)
// and timezone offset in minutes onto a cyclic slot index via DivEuclid/RemEuclid.
func (c PeriodicCycle) SlotIndex(tsMS int64, tzOffsetMins int32) int {
	localSecs := SaturatingAddInt64(DivEuclid(tsMS, 1000), int64(tzOffsetMins)*60)
	localHours := DivEuclid(localSecs, 3600)
	hour := int(RemEuclid(localHours, 24))
	localDays := DivEuclid(localHours, 24)
	// 1970-01-01 was Thursday (dow=3 when Mon=0..Sun=6)
	dow := int(RemEuclid(localDays+3, 7))
	switch c {
	case CycleWeekdayWeekend48:
		if dow < 5 {
			return hour
		}
		return 24 + hour
	case CycleWeekly168:
		return dow*24 + hour
	default:
		return hour
	}
}

// NeighborSlots returns the (previous, next) cyclic neighbor slot indices for 0.70/0.15/0.15 smoothing.
func (c PeriodicCycle) NeighborSlots(idx int) (prev, next int) {
	switch c {
	case CycleWeekdayWeekend48:
		half := (idx / 24) * 24
		h := idx % 24
		return half + (h+23)%24, half + (h+1)%24
	case CycleWeekly168:
		return (idx + 167) % 168, (idx + 1) % 168
	default:
		return (idx + 23) % 24, (idx + 1) % 24
	}
}

// PeriodicSlot holds per-slot Welford / Kish weighted moments.
type PeriodicSlot struct {
	Count            uint64  `json:"count"`
	Weight           float64 `json:"weight,omitempty"`
	WeightSq         float64 `json:"weight_sq,omitempty"`
	WeightCorrection float64 `json:"weight_correction,omitempty"`
	DecayedStdDev    float64 `json:"decayed_std_dev,omitempty"`
	Mean             float64 `json:"mean"`
	MeanResidual     float64 `json:"mean_residual,omitempty"`
	M2               float64 `json:"m2"`
	// Lazy decay epoch scale (0.0 => 1.0) at which this slot's weight/weight_sq/m2 were last materialized.
	scaleAtSlot float64
}

func (ps *PeriodicSlot) EffectiveWeight() float64 {
	if ps.Weight > 0.0 {
		return ps.Weight
	}
	return float64(ps.Count)
}

func (ps *PeriodicSlot) effectiveWeightSq(w float64) float64 {
	if ps.WeightSq > 0.0 {
		return math.Min(ps.WeightSq, w*w)
	}
	if ps.Count > 1 && w > 0.0 {
		return (w * w) / float64(ps.Count)
	}
	return w * w
}

func (ps *PeriodicSlot) resolvedWeightCorrection() float64 {
	return ResolveWeightCorrection(ps.WeightCorrection, ps.Count, ps.Weight, ps.WeightSq, ps.M2, ps.DecayedStdDev)
}

// StdDev returns the slot's standard deviation (PRIM-01 subnormal safe).
func (ps *PeriodicSlot) StdDev() float64 {
	if ps.Weight > 0.0 {
		if ps.DecayedStdDev > 0.0 {
			return ps.DecayedStdDev
		}
		return StdDevFromM2(ps.M2, ps.Weight*ps.resolvedWeightCorrection())
	}
	return SampleStdDev(ps.M2, ps.Count)
}

func (ps *PeriodicSlot) scaleWeight(gamma float64) {
	weight := ps.EffectiveWeight()
	weightSq := ps.effectiveWeightSq(weight)
	ps.WeightCorrection = ps.resolvedWeightCorrection()
	ps.DecayedStdDev = ps.StdDev()
	ps.Weight = math.Max(weight*gamma, MinPositiveF64)
	ps.WeightSq = ClampWeightSq(weightSq*gamma*gamma, ps.Weight)
	ps.M2 *= gamma
}

func (ps *PeriodicSlot) observe(value float64) error {
	if ps.Count == 0 {
		ps.Count = 1
		ps.Mean = value
		ps.MeanResidual = 0.0
		ps.M2 = 0.0
		return nil
	}
	nextCount, ok := CheckedAddUint64(ps.Count, 1)
	if !ok {
		return fmt.Errorf("periodic_profile slot count overflowed uint64")
	}
	newMean, residual, delta := CombineMeansFrac(ps.Mean, ps.MeanResidual, value, 0.0, 1.0/float64(nextCount))
	newM2 := ps.M2 + delta*delta*(float64(ps.Count)/float64(nextCount))
	if !IsFinite(newMean) || math.Abs(newMean) > MaxSafeFinite || !IsFinite(newM2) || newM2 > MaxSafeAccum {
		return fmt.Errorf("periodic_profile slot overflowed safe finite float range")
	}
	ps.Count = nextCount
	ps.Mean = newMean
	ps.MeanResidual = residual
	ps.M2 = math.Max(newM2, 0.0)
	return nil
}

func (ps *PeriodicSlot) observeWeighted(value, obsWeight float64) error {
	nextCount, ok := CheckedAddUint64(ps.Count, 1)
	if !ok {
		return fmt.Errorf("periodic_profile slot count overflowed uint64")
	}
	if obsWeight <= 0.0 {
		ps.Count = nextCount
		return nil
	}
	prevW := ps.Weight
	if ps.Count == 0 || prevW <= 0.0 {
		ps.Count = nextCount
		ps.Weight = obsWeight
		ps.WeightSq = ClampWeightSq(obsWeight*obsWeight, obsWeight)
		ps.WeightCorrection = 0.0
		ps.DecayedStdDev = 0.0
		ps.Mean = value
		ps.MeanResidual = 0.0
		ps.M2 = 0.0
		return nil
	}
	prevW2 := ps.effectiveWeightSq(prevW)
	nextW := prevW + obsWeight
	nextW2 := prevW2 + obsWeight*obsWeight
	newMean, residual, delta := CombineMeans(ps.Mean, ps.MeanResidual, prevW, value, 0.0, obsWeight)
	rawM2, newStd, correction := MergeWeightedMoments(ps.M2, delta, prevW, ps.resolvedWeightCorrection(), obsWeight, 0.0)
	if !IsFinite(newMean) || math.Abs(newMean) > MaxSafeFinite ||
		!IsFinite(rawM2) || rawM2 < 0.0 || rawM2 > MaxSafeAccum ||
		!IsFinite(newStd) || newStd > MaxSafeStd ||
		!IsFinite(nextW) || nextW > MaxSafeFinite ||
		!IsFinite(nextW2) || nextW2 > MaxSafeAccum {
		return fmt.Errorf("periodic_profile weighted slot overflowed safe finite float range")
	}
	ps.Count = nextCount
	ps.Weight = nextW
	ps.WeightSq = ClampWeightSq(nextW2, nextW)
	ps.WeightCorrection = correction
	ps.DecayedStdDev = newStd
	ps.Mean = newMean
	ps.MeanResidual = residual
	ps.M2 = math.Max(rawM2, 0.0)
	return nil
}

func (ps *PeriodicSlot) mergeFrom(other *PeriodicSlot) error {
	if other.Count == 0 {
		return nil
	}
	if ps.Count == 0 {
		*ps = *other
		return nil
	}
	nextCount, ok := CheckedAddUint64(ps.Count, other.Count)
	if !ok {
		return fmt.Errorf("periodic_profile slot count overflowed uint64")
	}
	na := float64(ps.Count)
	nb := float64(other.Count)
	total := na + nb
	fracB := nb / total
	newMean, residual, delta := CombineMeans(ps.Mean, ps.MeanResidual, na, other.Mean, other.MeanResidual, nb)
	newM2 := ps.M2 + other.M2 + delta*delta*(na*fracB)
	if !IsFinite(newMean) || math.Abs(newMean) > MaxSafeFinite || !IsFinite(newM2) || newM2 < 0.0 || newM2 > MaxSafeAccum {
		return fmt.Errorf("periodic_profile slot merge overflowed safe finite float range")
	}
	ps.Mean = newMean
	ps.MeanResidual = residual
	ps.M2 = math.Max(newM2, 0.0)
	ps.Count = nextCount
	return nil
}

// mergeWeighted merges decayed slots with CE-9 underflow guard (Weight=MinPositiveF64, WeightSq=0, WeightCorrection=0).
func (ps *PeriodicSlot) mergeWeighted(other *PeriodicSlot, ga, gb float64) error {
	if other.Count == 0 && ps.Count == 0 {
		return nil
	}
	nextCount, ok := CheckedAddUint64(ps.Count, other.Count)
	if !ok {
		return fmt.Errorf("periodic_profile slot count overflowed uint64")
	}
	baseWA := ps.EffectiveWeight()
	baseWB := other.EffectiveWeight()
	wa := baseWA * ga
	wb := baseWB * gb
	w2a := ps.effectiveWeightSq(baseWA) * ga * ga
	w2b := other.effectiveWeightSq(baseWB) * gb * gb
	ma := ps.M2 * ga
	mb := other.M2 * gb
	total := wa + wb
	totalW2 := w2a + w2b
	if total <= 0.0 {
		// CE-9 guard: never set weight_sq = MinPositiveF64 when weight = MinPositiveF64 (violates w2 <= w^2).
		ps.Count = nextCount
		if nextCount > 0 {
			ps.Weight = MinPositiveF64
		} else {
			ps.Weight = 0.0
		}
		ps.WeightSq = 0.0
		ps.WeightCorrection = 0.0
		ps.DecayedStdDev = 0.0
		ps.M2 = 0.0
		return nil
	}
	if wa <= 0.0 {
		*ps = *other
		ps.scaleWeight(gb)
		ps.Count = nextCount
		return nil
	}
	if wb <= 0.0 {
		ps.scaleWeight(ga)
		ps.Count = nextCount
		return nil
	}
	newMean, residual, delta := CombineMeans(ps.Mean, ps.MeanResidual, wa, other.Mean, other.MeanResidual, wb)
	rawM2, newStd, correction := MergeWeightedMoments(ma+mb, delta, wa, ps.resolvedWeightCorrection(), wb, other.resolvedWeightCorrection())
	if !IsFinite(newMean) || math.Abs(newMean) > MaxSafeFinite ||
		!IsFinite(rawM2) || rawM2 < 0.0 || rawM2 > MaxSafeAccum ||
		!IsFinite(newStd) || newStd > MaxSafeStd ||
		!IsFinite(total) || total > MaxSafeFinite ||
		!IsFinite(totalW2) || totalW2 > MaxSafeAccum {
		return fmt.Errorf("periodic_profile weighted slot merge overflowed safe finite float range")
	}
	ps.Count = nextCount
	ps.Weight = total
	ps.WeightSq = ClampWeightSq(totalW2, total)
	ps.WeightCorrection = correction
	ps.DecayedStdDev = newStd
	ps.Mean = newMean
	ps.MeanResidual = residual
	ps.M2 = math.Max(rawM2, 0.0)
	return nil
}

// PeriodicProfileState profiles cyclic time-of-day / day-of-week activity with O(1) lazy global
// decay (materialized on MarshalJSON, U-1), CE-9 underflow safety, and 0.70/0.15/0.15 neighbor smoothing.
type PeriodicProfileState struct {
	Cycle             PeriodicCycle  `json:"cycle"`
	TzOffsetMins      int32          `json:"tz_offset_mins"`
	DecayHalfLifeSecs *float64       `json:"decay_half_life_secs,omitempty"`
	TotalCount        uint64         `json:"total_count"`
	TotalWeight       float64        `json:"total_weight,omitempty"`
	LastTSMS          int64          `json:"last_ts_ms"`
	Slots             []PeriodicSlot `json:"slots"`
	// Lazy global decay scale (0.0 => 1.0) enabling O(1) decayed updates across all slots.
	globalScale float64
}

type periodicProfileWire struct {
	Cycle             PeriodicCycle  `json:"cycle"`
	TzOffsetMins      int32          `json:"tz_offset_mins"`
	DecayHalfLifeSecs *float64       `json:"decay_half_life_secs,omitempty"`
	TotalCount        uint64         `json:"total_count"`
	TotalWeight       float64        `json:"total_weight,omitempty"`
	LastTSMS          int64          `json:"last_ts_ms"`
	Slots             []PeriodicSlot `json:"slots"`
}

// MarshalJSON materializes any pending lazy global decay onto serialized slots without mutating s (U-1).
func (s PeriodicProfileState) MarshalJSON() ([]byte, error) {
	wire := periodicProfileWire{
		Cycle:             s.Cycle,
		TzOffsetMins:      s.TzOffsetMins,
		DecayHalfLifeSecs: s.DecayHalfLifeSecs,
		TotalCount:        s.TotalCount,
		TotalWeight:       s.TotalWeight,
		LastTSMS:          s.LastTSMS,
		Slots:             s.Slots,
	}
	if s.globalScale > 0.0 && s.globalScale < 1.0 {
		slotsCopy := make([]PeriodicSlot, len(s.Slots))
		for i := range s.Slots {
			slot := s.Slots[i]
			r := s.slotRatio(&slot)
			if slot.Count > 0 && r < 1.0 {
				slot.scaleWeight(r)
			}
			slot.scaleAtSlot = 0.0
			slotsCopy[i] = slot
		}
		wire.Slots = slotsCopy
	}
	if wire.Slots == nil {
		wire.Slots = []PeriodicSlot{}
	}
	return json.Marshal(wire)
}

func validatePeriodicTz(tzOffsetMins int32) error {
	if tzOffsetMins < -720 || tzOffsetMins > 840 {
		return fmt.Errorf("tz_offset_mins must be in -720..=840")
	}
	return nil
}

func validatePeriodicHalfLife(hl float64) error {
	if !IsFinite(hl) || hl <= 0.0 || hl > float64(MaxTTLSecs) {
		return fmt.Errorf("periodic_profile decay_half_life_secs must be finite and in (0, %d]", MaxTTLSecs)
	}
	return nil
}

// NewPeriodicProfileState constructs a PeriodicProfileState without decay.
func NewPeriodicProfileState(cycle PeriodicCycle, tzOffsetMins int32) (*PeriodicProfileState, error) {
	return NewPeriodicProfileStateWithDecay(cycle, tzOffsetMins, nil)
}

// NewPeriodicProfileStateWithDecay constructs a validated PeriodicProfileState with optional decay.
func NewPeriodicProfileStateWithDecay(cycle PeriodicCycle, tzOffsetMins int32, decayHalfLifeSecs *float64) (*PeriodicProfileState, error) {
	if cycle == "" {
		cycle = CycleHourly24
	}
	if !cycle.Valid() {
		return nil, fmt.Errorf("invalid periodic cycle %q", cycle)
	}
	if err := validatePeriodicTz(tzOffsetMins); err != nil {
		return nil, err
	}
	var hlCopy *float64
	if decayHalfLifeSecs != nil {
		if err := validatePeriodicHalfLife(*decayHalfLifeSecs); err != nil {
			return nil, err
		}
		v := *decayHalfLifeSecs
		hlCopy = &v
	}
	return &PeriodicProfileState{
		Cycle:             cycle,
		TzOffsetMins:      tzOffsetMins,
		DecayHalfLifeSecs: hlCopy,
		Slots:             make([]PeriodicSlot, cycle.NumSlots()),
	}, nil
}

func (s *PeriodicProfileState) Type() PrimitiveType        { return PrimitivePeriodicProfile }
func (s *PeriodicProfileState) SampleCount() uint64        { return s.TotalCount }
func (s *PeriodicProfileState) MinScorableSamples() uint64 { return 3 }
func (s *PeriodicProfileState) EstimatedBytes() int        { return 224 + len(s.Slots)*140 }

func (s *PeriodicProfileState) Clone() FeatureState {
	if s == nil {
		return nil
	}
	cp := *s
	if s.DecayHalfLifeSecs != nil {
		v := *s.DecayHalfLifeSecs
		cp.DecayHalfLifeSecs = &v
	}
	cp.Slots = append([]PeriodicSlot(nil), s.Slots...)
	return &cp
}

func (s *PeriodicProfileState) gscale() float64 {
	if s.globalScale > 0.0 && s.globalScale < 1.0 {
		return s.globalScale
	}
	return 1.0
}

func (s *PeriodicProfileState) slotRatio(slot *PeriodicSlot) float64 {
	gs := s.gscale()
	ss := 1.0
	if slot.scaleAtSlot > 0.0 {
		ss = slot.scaleAtSlot
	}
	if gs == ss {
		return 1.0
	}
	return gs / ss
}

func (s *PeriodicProfileState) slotTrueWeight(slot *PeriodicSlot) float64 {
	if slot.Count == 0 {
		return 0.0
	}
	r := s.slotRatio(slot)
	base := slot.EffectiveWeight()
	if r < 1.0 {
		return math.Max(base*r, MinPositiveF64)
	}
	return base
}

func (s *PeriodicProfileState) materializePendingDecay() {
	if s.globalScale > 0.0 && s.globalScale < 1.0 {
		gs := s.globalScale
		for i := range s.Slots {
			slot := &s.Slots[i]
			if slot.Count > 0 {
				ss := 1.0
				if slot.scaleAtSlot > 0.0 {
					ss = slot.scaleAtSlot
				}
				r := gs / ss
				if r < 1.0 {
					slot.scaleWeight(r)
				}
			}
			slot.scaleAtSlot = 0.0
		}
		s.globalScale = 0.0
	}
}

// Validate checks all structural, weight, and variance invariants across all slots.
func (s *PeriodicProfileState) Validate() error {
	if !s.Cycle.Valid() {
		return fmt.Errorf("invalid periodic cycle %q", s.Cycle)
	}
	if err := validatePeriodicTz(s.TzOffsetMins); err != nil {
		return err
	}
	if s.DecayHalfLifeSecs != nil {
		if err := validatePeriodicHalfLife(*s.DecayHalfLifeSecs); err != nil {
			return err
		}
	}
	if !IsFinite(s.TotalWeight) || s.TotalWeight < 0.0 || s.TotalWeight > MaxSafeFinite {
		return fmt.Errorf("periodic_profile total_weight must be finite and within safe bounds")
	}
	if s.DecayHalfLifeSecs == nil && s.TotalWeight > 0.0 {
		return fmt.Errorf("periodic_profile total_weight requires decay_half_life_secs")
	}
	if len(s.Slots) != s.Cycle.NumSlots() {
		return fmt.Errorf("periodic_profile slots len %d != expected %d", len(s.Slots), s.Cycle.NumSlots())
	}
	var slotCountLo, slotCountHi uint64
	var slotWeightSum float64
	for i := range s.Slots {
		slot := &s.Slots[i]
		var carry uint64
		slotCountLo, carry = bits.Add64(slotCountLo, slot.Count, 0)
		slotCountHi += carry
		if err := ValidateSafeF64("periodic_profile.slot.mean", slot.Mean); err != nil {
			return err
		}
		if !ValidMeanResidual(slot.Mean, slot.MeanResidual) {
			return fmt.Errorf("invalid periodic slot mean residual")
		}
		if !IsFinite(slot.M2) || slot.M2 < 0.0 || slot.M2 > MaxSafeAccum {
			return fmt.Errorf("periodic_profile slot m2 must be finite and within safe bounds")
		}
		if !IsFinite(slot.Weight) || slot.Weight < 0.0 || slot.Weight > MaxSafeFinite ||
			!IsFinite(slot.WeightSq) || slot.WeightSq < 0.0 || slot.WeightSq > MaxSafeAccum ||
			!ValidWeightCorrection(slot.WeightCorrection, slot.Count, slot.Weight) ||
			!IsFinite(slot.DecayedStdDev) || slot.DecayedStdDev < 0.0 || slot.DecayedStdDev > MaxSafeStd {
			return fmt.Errorf("periodic_profile slot weight/std_dev must be finite and within safe bounds")
		}
		if s.DecayHalfLifeSecs == nil && (slot.Weight > 0.0 || slot.WeightSq > 0.0 || slot.DecayedStdDev > 0.0) {
			return fmt.Errorf("periodic_profile slot decay fields require decay_half_life_secs")
		}
		if !ValidWeightSquare(slot.Weight, slot.WeightSq) {
			return fmt.Errorf("periodic_profile slot weight_sq cannot exceed weight^2")
		}
		slotWeightSum += s.slotTrueWeight(slot)
	}
	if slotCountHi > 0 || slotCountLo > s.TotalCount {
		return fmt.Errorf("periodic_profile sum(slot.count) cannot exceed total_count")
	}
	if s.DecayHalfLifeSecs != nil && s.TotalWeight > 0.0 && slotWeightSum > 0.0 {
		tol := math.Max(math.Max(s.TotalWeight, slotWeightSum)*1e-4, 1e-6)
		if math.Abs(s.TotalWeight-slotWeightSum) > tol {
			return fmt.Errorf("periodic_profile total_weight does not match sum of slot weights")
		}
	}
	return nil
}

// IsScorable returns true when total_count >= 10 or the active slot at evalTSMS has >= 3 observations.
func (s *PeriodicProfileState) IsScorable(evalTSMS int64) bool {
	if s.Validate() != nil {
		return false
	}
	idx := s.Cycle.SlotIndex(evalTSMS, s.TzOffsetMins)
	return s.TotalCount >= 10 || s.Slots[idx].Count >= 3
}

// Observe records a value at tsMS without changing decay config.
func (s *PeriodicProfileState) Observe(value float64, tsMS int64) error {
	return s.ObserveWithDecay(value, tsMS, nil)
}

// ObserveWithDecay records a value at tsMS with optional half-life decay (using O(1) lazy global scale).
func (s *PeriodicProfileState) ObserveWithDecay(value float64, tsMS int64, decayHalfLifeSecs *float64) error {
	if err := ValidateSafeF64("periodic observation value", value); err != nil {
		return err
	}
	if decayHalfLifeSecs != nil {
		if err := validatePeriodicHalfLife(*decayHalfLifeSecs); err != nil {
			return err
		}
	}
	if err := s.Validate(); err != nil {
		return err
	}
	effHL := decayHalfLifeSecs
	if effHL == nil {
		effHL = s.DecayHalfLifeSecs
	}
	nextTotal, ok := CheckedAddUint64(s.TotalCount, 1)
	if !ok {
		return fmt.Errorf("periodic_profile total_count overflowed uint64")
	}
	idx := s.Cycle.SlotIndex(tsMS, s.TzOffsetMins)

	if effHL != nil {
		hl := *effHL
		needBootstrap := s.TotalCount > 0 && s.TotalWeight <= 0.0
		targetSlot := s.Slots[idx]

		var hasGammaAll bool
		var gammaAll float64
		var obsW float64
		var nextLastTS int64
		if s.TotalCount > 0 && tsMS > s.LastTSMS {
			dtSecs := float64(SaturatingSubInt64(tsMS, s.LastTSMS)) / 1000.0
			gammaAll = math.Exp2(-ClampF64(dtSecs/hl, 0.0, 1000.0))
			hasGammaAll = true
			obsW = 1.0
			nextLastTS = tsMS
		} else if s.TotalCount > 0 && tsMS < s.LastTSMS {
			dtSecs := float64(SaturatingSubInt64(s.LastTSMS, tsMS)) / 1000.0
			obsW = math.Exp2(-ClampF64(dtSecs/hl, 0.0, 1000.0))
			nextLastTS = s.LastTSMS
		} else {
			obsW = 1.0
			if s.TotalCount == 0 || tsMS > s.LastTSMS {
				nextLastTS = tsMS
			} else {
				nextLastTS = s.LastTSMS
			}
		}

		if !needBootstrap {
			gamma := 1.0
			if hasGammaAll {
				gamma = gammaAll
			}
			newGS := s.gscale() * gamma
			if newGS > 1e-100 && s.TotalWeight*gamma > 1e-200 {
				prevSS := 1.0
				if targetSlot.scaleAtSlot > 0.0 {
					prevSS = targetSlot.scaleAtSlot
				}
				if targetSlot.Count > 0 {
					ratio := newGS / prevSS
					if ratio < 1.0 {
						targetSlot.scaleWeight(ratio)
					}
				}
				targetSlot.scaleAtSlot = newGS
				if err := targetSlot.observeWeighted(value, obsW); err != nil {
					return err
				}
				nextTotalWeight := s.TotalWeight*gamma + obsW
				if !IsFinite(nextTotalWeight) || nextTotalWeight > MaxSafeFinite {
					return fmt.Errorf("periodic_profile total_weight overflowed safe finite float range")
				}
				s.Slots[idx] = targetSlot
				if newGS < 1.0 {
					s.globalScale = newGS
				} else {
					s.globalScale = 0.0
				}
				s.TotalWeight = nextTotalWeight
				s.LastTSMS = nextLastTS
				hlCopy := hl
				s.DecayHalfLifeSecs = &hlCopy
				s.TotalCount = nextTotal
				return nil
			}
		}

		s.materializePendingDecay()
		targetSlot = s.Slots[idx]
		if targetSlot.Count > 0 && (needBootstrap || hasGammaAll) {
			g := 1.0
			if hasGammaAll {
				g = gammaAll
			}
			targetSlot.scaleWeight(g)
		}
		if err := targetSlot.observeWeighted(value, obsW); err != nil {
			return err
		}

		var nextTotalWeight float64
		if hasGammaAll {
			for i := range s.Slots {
				if i == idx {
					nextTotalWeight += targetSlot.Weight
				} else if s.Slots[i].Count > 0 {
					nextTotalWeight += math.Max(s.Slots[i].EffectiveWeight()*gammaAll, MinPositiveF64)
				}
			}
		} else if needBootstrap {
			for i := range s.Slots {
				if i == idx {
					nextTotalWeight += targetSlot.Weight
				} else if s.Slots[i].Count > 0 {
					nextTotalWeight += s.Slots[i].EffectiveWeight()
				}
			}
		} else {
			nextTotalWeight = s.TotalWeight + obsW
		}
		if !IsFinite(nextTotalWeight) || nextTotalWeight > MaxSafeFinite {
			return fmt.Errorf("periodic_profile total_weight overflowed safe finite float range")
		}

		if needBootstrap || hasGammaAll {
			g := 1.0
			if hasGammaAll {
				g = gammaAll
			}
			for i := range s.Slots {
				if i != idx && s.Slots[i].Count > 0 {
					s.Slots[i].scaleWeight(g)
				}
			}
		}
		s.Slots[idx] = targetSlot
		s.TotalWeight = nextTotalWeight
		s.LastTSMS = nextLastTS
		hlCopy := hl
		s.DecayHalfLifeSecs = &hlCopy
		s.TotalCount = nextTotal
		return nil
	}

	if err := s.Slots[idx].observe(value); err != nil {
		return err
	}
	if s.TotalCount == 0 || tsMS > s.LastTSMS {
		s.LastTSMS = tsMS
	}
	s.TotalCount = nextTotal
	return nil
}

// Merge implements FeatureState.Merge.
func (s *PeriodicProfileState) Merge(other FeatureState) error {
	if other == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	o, ok := other.(*PeriodicProfileState)
	if !ok {
		return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, s.Type(), other.Type())
	}
	if o == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	return s.MergePeriodic(o)
}

// MergePeriodic algebraically merges two PeriodicProfileStates (CE-9 underflow safe).
func (s *PeriodicProfileState) MergePeriodic(other *PeriodicProfileState) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if other == nil {
		return nil
	}
	if err := other.Validate(); err != nil {
		return err
	}
	if s.Cycle != other.Cycle || s.TzOffsetMins != other.TzOffsetMins {
		return fmt.Errorf("cannot merge periodic_profile states with different cycle or tz_offset_mins")
	}
	if other.TotalCount == 0 {
		return nil
	}
	if !floatPtrEqual(s.DecayHalfLifeSecs, other.DecayHalfLifeSecs) && (s.TotalCount > 0 || s.DecayHalfLifeSecs != nil) {
		return fmt.Errorf("cannot merge periodic_profile states with different decay_half_life_secs")
	}
	effHL := s.DecayHalfLifeSecs
	if effHL == nil {
		effHL = other.DecayHalfLifeSecs
	}
	if effHL != nil {
		hl := *effHL
		if err := validatePeriodicHalfLife(hl); err != nil {
			return err
		}
		s.materializePendingDecay()
		if s.TotalCount == 0 {
			cp := other.Clone().(*PeriodicProfileState)
			cp.materializePendingDecay()
			*s = *cp
			hlCopy := hl
			s.DecayHalfLifeSecs = &hlCopy
			if s.TotalWeight <= 0.0 {
				var sumW float64
				for i := range s.Slots {
					if s.Slots[i].Count > 0 {
						s.Slots[i].scaleWeight(1.0)
						sumW += s.Slots[i].Weight
					}
				}
				s.TotalWeight = sumW
			}
			return nil
		}
		nextTotal, ok := CheckedAddUint64(s.TotalCount, other.TotalCount)
		if !ok {
			return fmt.Errorf("periodic_profile total_count overflowed uint64")
		}
		targetTS := s.LastTSMS
		if other.LastTSMS > targetTS {
			targetTS = other.LastTSMS
		}
		ga := math.Exp2(-ClampF64(float64(SaturatingSubInt64(targetTS, s.LastTSMS))/1000.0/hl, 0.0, 1000.0))
		gb := math.Exp2(-ClampF64(float64(SaturatingSubInt64(targetTS, other.LastTSMS))/1000.0/hl, 0.0, 1000.0))
		nextSlots := append([]PeriodicSlot(nil), s.Slots...)
		var sumW float64
		for i := range nextSlots {
			gbSlot := gb * other.slotRatio(&other.Slots[i])
			if err := nextSlots[i].mergeWeighted(&other.Slots[i], ga, gbSlot); err != nil {
				return err
			}
			nextSlots[i].scaleAtSlot = 0.0
			sumW += nextSlots[i].Weight
		}
		if !IsFinite(sumW) || sumW > MaxSafeFinite {
			return fmt.Errorf("periodic_profile merged total_weight overflowed safe finite float range")
		}
		s.Slots = nextSlots
		s.TotalCount = nextTotal
		s.TotalWeight = sumW
		hlCopy := hl
		s.DecayHalfLifeSecs = &hlCopy
		s.LastTSMS = targetTS
		return nil
	}

	nextTotal, ok := CheckedAddUint64(s.TotalCount, other.TotalCount)
	if !ok {
		return fmt.Errorf("periodic_profile total_count overflowed uint64")
	}
	// Pre-validate all slot merges before mutating.
	for i := range s.Slots {
		a := &s.Slots[i]
		b := &other.Slots[i]
		if b.Count == 0 || a.Count == 0 {
			continue
		}
		if _, ok := CheckedAddUint64(a.Count, b.Count); !ok {
			return fmt.Errorf("periodic_profile slot count overflowed uint64")
		}
		na := float64(a.Count)
		nb := float64(b.Count)
		total := na + nb
		fracB := nb / total
		newMean, _, delta := CombineMeans(a.Mean, a.MeanResidual, na, b.Mean, b.MeanResidual, nb)
		newM2 := a.M2 + b.M2 + delta*delta*(na*fracB)
		if !IsFinite(newMean) || math.Abs(newMean) > MaxSafeFinite || !IsFinite(newM2) || newM2 > MaxSafeAccum {
			return fmt.Errorf("periodic_profile slot merge overflowed safe finite float range")
		}
	}
	for i := range s.Slots {
		if err := s.Slots[i].mergeFrom(&other.Slots[i]); err != nil {
			return err
		}
	}
	if s.TotalCount == 0 || other.LastTSMS > s.LastTSMS {
		s.LastTSMS = other.LastTSMS
	}
	s.TotalCount = nextTotal
	return nil
}

// SlotProbabilities returns normalized probabilities across all cycle slots (for JSD/PSI drift).
func (s *PeriodicProfileState) SlotProbabilities() []float64 {
	n := len(s.Slots)
	probs := make([]float64, n)
	if s.DecayHalfLifeSecs != nil && s.TotalWeight > 0.0 {
		var sumW float64
		for i := range s.Slots {
			sumW += s.slotTrueWeight(&s.Slots[i])
		}
		if sumW > 0.0 {
			for i := range s.Slots {
				probs[i] = s.slotTrueWeight(&s.Slots[i]) / sumW
			}
			return probs
		}
	}
	var sumLo, sumHi uint64
	for i := range s.Slots {
		var carry uint64
		sumLo, carry = bits.Add64(sumLo, s.Slots[i].Count, 0)
		sumHi += carry
	}
	if sumLo == 0 && sumHi == 0 {
		return probs
	}
	sum := float64(sumLo) + float64(sumHi)*math.Exp2(64)
	for i := range s.Slots {
		probs[i] = float64(s.Slots[i].Count) / sum
	}
	return probs
}

// ActiveSlotCount returns the number of slots with count > 0.
func (s *PeriodicProfileState) ActiveSlotCount() int {
	n := 0
	for i := range s.Slots {
		if s.Slots[i].Count > 0 {
			n++
		}
	}
	return n
}

// Evaluate implements FeatureState.Evaluate.
func (s *PeriodicProfileState) Evaluate(feature string, obs Observation, evalTSMS int64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if obs.Kind != ObsNumeric {
		return nil, fmt.Errorf("%w: periodic_profile expects numeric observation, got %s", ErrFeatureTypeMismatch, obs.Kind)
	}
	if dir == "" {
		dir = DirectionBoth
	}
	return s.EvaluateValue(feature, obs.Value, evalTSMS, minSamples, dir)
}

// EvaluateValue scores (value, evalTSMS) combining 0.70/0.15/0.15 neighbor-smoothed time rarity
// and within-slot magnitude Z-score.
func (s *PeriodicProfileState) EvaluateValue(feature string, value float64, evalTSMS int64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if err := ValidateSafeF64("periodic evaluation value", value); err != nil {
		return nil, err
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if dir == "" {
		dir = DirectionBoth
	}
	idx := s.Cycle.SlotIndex(evalTSMS, s.TzOffsetMins)
	prevIdx, nextIdx := s.Cycle.NeighborSlots(idx)
	slot := &s.Slots[idx]
	nSlots := float64(len(s.Slots))

	useDecay := s.DecayHalfLifeSecs != nil && s.TotalWeight > 0.0
	var slotMass, prevMass, nextMass, totalMass float64
	if useDecay {
		slotMass = s.slotTrueWeight(slot)
		prevMass = s.slotTrueWeight(&s.Slots[prevIdx])
		nextMass = s.slotTrueWeight(&s.Slots[nextIdx])
		totalMass = s.TotalWeight
	} else {
		slotMass = float64(slot.Count)
		prevMass = float64(s.Slots[prevIdx].Count)
		nextMass = float64(s.Slots[nextIdx].Count)
		totalMass = float64(s.TotalCount)
	}

	smoothedCount := 0.70*slotMass + 0.15*prevMass + 0.15*nextMass
	smoothedShare := 1.0 / nSlots
	rawShare := 0.0
	if totalMass > 0.0 {
		smoothedShare = (smoothedCount + 0.25) / (totalMass + 0.25*nSlots)
		rawShare = slotMass / totalMass
	}

	var reasons []string
	var timeScore float64
	if s.TotalCount < 10 {
		timeScore = 0.0
	} else if slot.Count == 0 && smoothedCount < 0.5 && s.TotalCount >= 20 {
		reasons = append(reasons, fmt.Sprintf("off_hours_never_seen_slot (slot=%d, total_obs=%d)", idx, s.TotalCount))
		timeScore = 0.86
	} else if slot.Count == 0 && s.TotalCount >= 10 {
		reasons = append(reasons, fmt.Sprintf("unseen_periodic_slot (slot=%d, neighbor_smoothed=%.2f)", idx, smoothedCount))
		timeScore = 0.58
	} else if s.TotalCount >= 20 && rawShare < (0.15/math.Max(nSlots, 1.0)) {
		reasons = append(reasons, fmt.Sprintf("rare_periodic_slot (slot=%d, share=%.2f%%)", idx, rawShare*100.0))
		timeScore = 0.52
	} else {
		timeScore = 0.05 * ClampF64(1.0-smoothedShare, 0.0, 1.0)
	}

	slotStd := slot.StdDev()
	residual := (value - slot.Mean) - slot.MeanResidual
	slotZ := 0.0
	if slot.Count >= 2 {
		slotZ = StandardizedDeviation(residual, slotStd, 5.0)
	}
	var dirZ float64
	switch dir {
	case DirectionUpper:
		dirZ = math.Max(slotZ, 0.0)
	case DirectionLower:
		dirZ = math.Max(-slotZ, 0.0)
	default:
		dirZ = math.Abs(slotZ)
	}

	magScore := 0.0
	if slot.Count >= 3 && dirZ > 0.0 {
		if dirZ >= 3.0 {
			reasons = append(reasons, fmt.Sprintf("slot_z_score_spike (slot=%d, z=%.2f, mean=%.2f)", idx, slotZ, slot.Mean))
		} else if dirZ >= 2.0 {
			reasons = append(reasons, fmt.Sprintf("slot_z_score_elevated (slot=%d, z=%.2f)", idx, slotZ))
		}
		magScore = 1.0 - math.Exp(-dirZ*dirZ/7.5)
	}

	anomalyScore := ClampF64(math.Max(timeScore, magScore), 0.0, 1.0)
	mat := MaturityFromSamples(s.TotalCount, minSamples)
	status := "ok"
	if mat == MaturityCold {
		status = "cold"
	}
	var decayVal any
	if s.DecayHalfLifeSecs != nil {
		decayVal = *s.DecayHalfLifeSecs
	}
	return &FeatureEval{
		Feature:          feature,
		PrimitiveType:    PrimitivePeriodicProfile,
		Status:           status,
		Maturity:         mat,
		EffectiveSamples: s.TotalCount,
		Score:            anomalyScore,
		Severity:         SeverityFromScore(anomalyScore),
		Reasons:          reasons,
		Unscorable:       !(s.TotalCount >= 10 || slot.Count >= 3),
		InGate:           true,
		Metrics: map[string]any{
			"observed":             value,
			"cycle":                string(s.Cycle),
			"tz_offset_mins":       s.TzOffsetMins,
			"decay_half_life_secs": decayVal,
			"slot_index":           idx,
			"slot_count":           slot.Count,
			"slot_weight":          slotMass,
			"slot_share":           rawShare,
			"smoothed_slot_share":  smoothedShare,
			"slot_mean":            slot.Mean,
			"slot_std_dev":         slotStd,
			"slot_z_score":         slotZ,
			"total_count":          s.TotalCount,
			"active_slots":         s.ActiveSlotCount(),
			"direction":            string(dir),
		},
	}, nil
}
