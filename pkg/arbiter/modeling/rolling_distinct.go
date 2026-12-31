package modeling

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"sort"
)

const (
	DefaultDistinctBucketSecs      uint64  = 300
	DefaultDistinctNumBuckets      int     = 12
	MaxAllowedDistinctBuckets      int     = 72
	DefaultDistinctExactThreshold  int     = 32
	MinDistinctExactThreshold      int     = 8
	MaxDistinctExactThreshold      int     = 128
	DefaultDistinctPrecision       uint8   = 8
	MinDistinctPrecision           uint8   = 6
	MaxDistinctPrecision           uint8   = 10
	DefaultHistoryClampSigma       float64 = 4.0
	MaxRollingDistinctProductBytes int     = 24576
)

// DistinctBucketMode indicates whether a bucket stores exact sorted 64-bit hashes or HLL registers.
type DistinctBucketMode string

const (
	BucketModeSparse DistinctBucketMode = "sparse"
	BucketModeDense  DistinctBucketMode = "dense"
)

// DistinctBucket represents one aligned time bucket in a RollingDistinctState.
type DistinctBucket struct {
	Mode        DistinctBucketMode
	Count       uint64
	Tainted     bool
	Hashes      []uint64 // sorted unique hashes when Mode == BucketModeSparse
	Cardinality uint64   // Ertl estimate when Mode == BucketModeDense
	Registers   []byte   // 2^p HLL byte registers when Mode == BucketModeDense
}

type sparseBucketJSON struct {
	Mode      DistinctBucketMode `json:"mode"`
	Count     uint64             `json:"count"`
	Tainted   bool               `json:"tainted,omitempty"`
	HashesHex string             `json:"hashes_hex"`
}

type denseBucketJSON struct {
	Mode         DistinctBucketMode `json:"mode"`
	Count        uint64             `json:"count"`
	Tainted      bool               `json:"tainted,omitempty"`
	Cardinality  uint64             `json:"cardinality"`
	RegistersHex string             `json:"registers_hex"`
}

type distinctBucketDecodeJSON struct {
	Mode         DistinctBucketMode `json:"mode"`
	Count        uint64             `json:"count"`
	Tainted      bool               `json:"tainted,omitempty"`
	HashesHex    string             `json:"hashes_hex,omitempty"`
	Cardinality  uint64             `json:"cardinality,omitempty"`
	RegistersHex string             `json:"registers_hex,omitempty"`
}

func (b DistinctBucket) MarshalJSON() ([]byte, error) {
	switch b.Mode {
	case BucketModeSparse:
		raw := make([]byte, len(b.Hashes)*8)
		for i, h := range b.Hashes {
			binary.LittleEndian.PutUint64(raw[i*8:(i+1)*8], h)
		}
		return json.Marshal(sparseBucketJSON{
			Mode:      b.Mode,
			Count:     b.Count,
			Tainted:   b.Tainted,
			HashesHex: hex.EncodeToString(raw),
		})
	case BucketModeDense:
		return json.Marshal(denseBucketJSON{
			Mode:         b.Mode,
			Count:        b.Count,
			Tainted:      b.Tainted,
			Cardinality:  b.Cardinality,
			RegistersHex: hex.EncodeToString(b.Registers),
		})
	default:
		return nil, fmt.Errorf("invalid distinct bucket mode %q", b.Mode)
	}
}

func (b *DistinctBucket) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("distinct bucket JSON must be an object")
	}
	var wire distinctBucketDecodeJSON
	if err := json.Unmarshal(trimmed, &wire); err != nil {
		return err
	}
	decoded := DistinctBucket{
		Mode:    wire.Mode,
		Count:   wire.Count,
		Tainted: wire.Tainted,
	}
	switch wire.Mode {
	case BucketModeSparse:
		if len(wire.HashesHex) > MaxDistinctExactThreshold*16 {
			return fmt.Errorf("rolling_distinct sparse hashes_hex exceeds maximum size")
		}
		raw, err := hex.DecodeString(wire.HashesHex)
		if err != nil {
			return fmt.Errorf("invalid sparse hashes_hex: %w", err)
		}
		if len(raw)%8 != 0 {
			return fmt.Errorf("sparse hashes_hex byte length must be a multiple of 8")
		}
		decoded.Hashes = make([]uint64, len(raw)/8)
		for i := range decoded.Hashes {
			decoded.Hashes[i] = binary.LittleEndian.Uint64(raw[i*8 : (i+1)*8])
		}
	case BucketModeDense:
		if len(wire.RegistersHex) > 65536 {
			return fmt.Errorf("rolling_distinct dense registers_hex exceeds maximum size")
		}
		regs, err := hex.DecodeString(wire.RegistersHex)
		if err != nil {
			return fmt.Errorf("invalid dense registers_hex: %w", err)
		}
		decoded.Registers = regs
		decoded.Cardinality = wire.Cardinality
	default:
		return fmt.Errorf("unknown distinct bucket mode %q", wire.Mode)
	}
	*b = decoded
	return nil
}

func newSparseBucket() *DistinctBucket {
	return &DistinctBucket{Mode: BucketModeSparse}
}

func (b *DistinctBucket) clone() *DistinctBucket {
	if b == nil {
		return nil
	}
	cp := *b
	if len(b.Hashes) > 0 {
		cp.Hashes = append([]uint64(nil), b.Hashes...)
	}
	if len(b.Registers) > 0 {
		cp.Registers = append([]byte(nil), b.Registers...)
	}
	return &cp
}

func (b *DistinctBucket) GetCardinality() uint64 {
	if b.Mode == BucketModeSparse {
		return uint64(len(b.Hashes))
	}
	return b.Cardinality
}

func promoteHashes(hashes []uint64, extra uint64, precision uint8) []byte {
	regs := make([]byte, 1<<precision)
	for _, h := range hashes {
		idx, rho := HLLHash64ToRegister(h, precision)
		if rho > regs[idx] {
			regs[idx] = rho
		}
	}
	idx, rho := HLLHash64ToRegister(extra, precision)
	if rho > regs[idx] {
		regs[idx] = rho
	}
	return regs
}

func binarySearchUint64(s []uint64, target uint64) (int, bool) {
	lo, hi := 0, len(s)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if s[mid] < target {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo, lo < len(s) && s[lo] == target
}

func projectSparse(hashes []uint64, h uint64, threshold int, precision uint8) (bool, uint64) {
	if _, found := binarySearchUint64(hashes, h); found {
		return false, uint64(len(hashes))
	}
	if len(hashes) < threshold {
		return true, uint64(len(hashes)) + 1
	}
	regs := promoteHashes(hashes, h, precision)
	return true, EstimateHLLCardinality(regs)
}

func (b *DistinctBucket) insertHashDeferred(h uint64, exactThreshold int, precision uint8) bool {
	b.Count = SaturatingAddUint64(b.Count, 1)
	if b.Mode == BucketModeSparse {
		pos, found := binarySearchUint64(b.Hashes, h)
		if found {
			return false
		}
		if len(b.Hashes) < exactThreshold {
			b.Hashes = append(b.Hashes, 0)
			copy(b.Hashes[pos+1:], b.Hashes[pos:])
			b.Hashes[pos] = h
			return false
		}
		b.Registers = promoteHashes(b.Hashes, h, precision)
		b.Hashes = nil
		b.Mode = BucketModeDense
		b.Cardinality = 0
		return true
	}
	idx, rho := HLLHash64ToRegister(h, precision)
	if rho > b.Registers[idx] {
		b.Registers[idx] = rho
		return true
	}
	return false
}

func (b *DistinctBucket) recomputeDenseCardinality(precision uint8) {
	if b.Mode == BucketModeDense {
		hist := BuildRhoHist(b.Registers)
		b.Cardinality = EstimateHLLCardinalityFromHist(&hist, precision)
	}
}

func (b *DistinctBucket) projectHash(h uint64, threshold int, precision uint8) (bool, uint64) {
	if b.Mode == BucketModeSparse {
		return projectSparse(b.Hashes, h, threshold, precision)
	}
	idx, rho := HLLHash64ToRegister(h, precision)
	oldRho := b.Registers[idx]
	if rho <= oldRho {
		return false, b.Cardinality
	}
	hist := BuildRhoHist(b.Registers)
	oldIdx := int(oldRho)
	if oldIdx > 64 {
		oldIdx = 64
	}
	newIdx := int(rho)
	if newIdx > 64 {
		newIdx = 64
	}
	hist[oldIdx]--
	hist[newIdx]++
	return true, EstimateHLLCardinalityFromHist(&hist, precision)
}

func (b *DistinctBucket) foldPrecision(targetPrecision uint8) {
	if b.Mode != BucketModeDense {
		return
	}
	targetM := 1 << targetPrecision
	if len(b.Registers) > targetM {
		curP := uint8(bits.TrailingZeros(uint(len(b.Registers))))
		low := make([]byte, targetM)
		foldHLLRegistersInto(low, b.Registers, curP-targetPrecision)
		hist := BuildRhoHist(low)
		b.Cardinality = EstimateHLLCardinalityFromHist(&hist, targetPrecision)
		b.Registers = low
	}
}

func (b *DistinctBucket) mergeUnion(other *DistinctBucket, exactThreshold int, precision uint8) {
	mergedCount := SaturatingAddUint64(b.Count, other.Count)
	mergedTainted := b.Tainted || other.Tainted
	if b.Mode == BucketModeSparse && other.Mode == BucketModeSparse {
		a, c := b.Hashes, other.Hashes
		merged := make([]uint64, 0, min(len(a)+len(c), exactThreshold+1))
		i, j := 0, 0
		for i < len(a) && j < len(c) {
			if a[i] < c[j] {
				merged = append(merged, a[i])
				i++
			} else if a[i] > c[j] {
				merged = append(merged, c[j])
				j++
			} else {
				merged = append(merged, a[i])
				i++
				j++
			}
			if len(merged) > exactThreshold {
				break
			}
		}
		for i < len(a) && len(merged) <= exactThreshold {
			merged = append(merged, a[i])
			i++
		}
		for j < len(c) && len(merged) <= exactThreshold {
			merged = append(merged, c[j])
			j++
		}
		if len(merged) <= exactThreshold {
			b.Mode = BucketModeSparse
			b.Count = mergedCount
			b.Tainted = mergedTainted
			b.Hashes = merged
			b.Registers = nil
			b.Cardinality = 0
			return
		}
		regs := make([]byte, 1<<precision)
		for _, h := range a {
			idx, rho := HLLHash64ToRegister(h, precision)
			if rho > regs[idx] {
				regs[idx] = rho
			}
		}
		for _, h := range c {
			idx, rho := HLLHash64ToRegister(h, precision)
			if rho > regs[idx] {
				regs[idx] = rho
			}
		}
		b.Mode = BucketModeDense
		b.Count = mergedCount
		b.Tainted = mergedTainted
		b.Hashes = nil
		b.Registers = regs
		b.Cardinality = EstimateHLLCardinality(regs)
		return
	}

	m := 1 << precision
	regs := make([]byte, m)
	for _, src := range [2]*DistinctBucket{b, other} {
		if src.Mode == BucketModeSparse {
			for _, h := range src.Hashes {
				idx, rho := HLLHash64ToRegister(h, precision)
				if rho > regs[idx] {
					regs[idx] = rho
				}
			}
		} else {
			if len(src.Registers) == m {
				for idx, r := range src.Registers {
					if r > regs[idx] {
						regs[idx] = r
					}
				}
			} else if len(src.Registers) > m {
				srcP := uint8(bits.TrailingZeros(uint(len(src.Registers))))
				foldHLLRegistersInto(regs, src.Registers, srcP-precision)
			}
		}
	}
	b.Mode = BucketModeDense
	b.Count = mergedCount
	b.Tainted = mergedTainted
	b.Hashes = nil
	b.Registers = regs
	b.Cardinality = EstimateHLLCardinality(regs)
}

func (b *DistinctBucket) estimatedBytes() int {
	if b.Mode == BucketModeSparse {
		return 84 + len(b.Hashes)*16
	}
	return 112 + len(b.Registers)*2
}

// HistoryCardStats tracks Welford moments over closed clean per-bucket distinct cardinalities.
type HistoryCardStats struct {
	ClosedBuckets  uint64  `json:"closed_buckets"`
	Mean           float64 `json:"mean"`
	MeanResidual   float64 `json:"mean_residual,omitempty"`
	M2             float64 `json:"m2"`
	Max            uint64  `json:"max"`
	ClampedBuckets uint64  `json:"clamped_buckets"`
}

func (h HistoryCardStats) StdDev() float64 {
	return SampleStdDev(h.M2, h.ClosedBuckets)
}

func (h *HistoryCardStats) Observe(card uint64, clampSigma *float64) {
	v := float64(card)
	if clampSigma != nil && h.ClosedBuckets >= 5 {
		k := *clampSigma
		sd := h.StdDev()
		if sd > 0.0 {
			lo := math.Max(h.Mean-k*sd, 0.0)
			hi := h.Mean + k*sd
			if v < lo {
				v = lo
				h.ClampedBuckets = SaturatingAddUint64(h.ClampedBuckets, 1)
			} else if v > hi {
				v = hi
				h.ClampedBuckets = SaturatingAddUint64(h.ClampedBuckets, 1)
			}
		}
	}
	nextN := SaturatingAddUint64(h.ClosedBuckets, 1)
	if h.ClosedBuckets == 0 {
		h.ClosedBuckets = 1
		h.Mean = v
		h.MeanResidual = 0.0
		h.M2 = 0.0
		h.Max = card
		return
	}
	newMean, newResidual, delta := CombineMeansFrac(h.Mean, h.MeanResidual, v, 0.0, 1.0/float64(nextN))
	delta2 := (v - newMean) - newResidual
	rawM2 := h.M2 + delta*delta2
	if IsFinite(newMean) && math.Abs(newMean) <= MaxSafeFinite && IsFinite(rawM2) && rawM2 <= MaxSafeAccum {
		h.ClosedBuckets = nextN
		h.Mean = newMean
		h.MeanResidual = newResidual
		h.M2 = math.Max(rawM2, 0.0)
		clampedCard := roundSaturatingUint64(math.Max(v, 0.0))
		if clampedCard > h.Max {
			h.Max = clampedCard
		}
	}
}

func (h *HistoryCardStats) Merge(other *HistoryCardStats) error {
	if other == nil || other.ClosedBuckets == 0 {
		return nil
	}
	if h.ClosedBuckets == 0 {
		*h = *other
		return nil
	}
	nextCount, ok := CheckedAddUint64(h.ClosedBuckets, other.ClosedBuckets)
	if !ok {
		return fmt.Errorf("rolling_distinct history closed_buckets overflowed")
	}
	na := float64(h.ClosedBuckets)
	nb := float64(other.ClosedBuckets)
	total := na + nb
	newMean, newResidual, delta := CombineMeans(h.Mean, h.MeanResidual, na, other.Mean, other.MeanResidual, nb)
	newM2 := h.M2 + other.M2 + delta*delta*(na*nb/total)
	if !IsFinite(newMean) || math.Abs(newMean) > MaxSafeFinite || !IsFinite(newM2) || newM2 > MaxSafeAccum {
		return fmt.Errorf("rolling_distinct history merge overflowed safe float range")
	}
	h.ClosedBuckets = nextCount
	h.Mean = newMean
	h.MeanResidual = newResidual
	h.M2 = math.Max(newM2, 0.0)
	if other.Max > h.Max {
		h.Max = other.Max
	}
	h.ClampedBuckets = SaturatingAddUint64(h.ClampedBuckets, other.ClampedBuckets)
	return nil
}

func (h *HistoryCardStats) Validate() error {
	if err := ValidateSafeF64("rolling_distinct.history.mean", h.Mean); err != nil {
		return err
	}
	if h.Mean < 0.0 {
		return fmt.Errorf("rolling_distinct.history.mean must be >= 0")
	}
	if !ValidMeanResidual(h.Mean, h.MeanResidual) {
		return fmt.Errorf("invalid rolling_distinct history mean residual")
	}
	if !IsFinite(h.M2) || h.M2 < 0.0 || h.M2 > MaxSafeAccum {
		return fmt.Errorf("rolling_distinct.history.m2 must be finite and within safe bounds")
	}
	if h.ClosedBuckets <= 1 && h.M2 > 0.0 {
		return fmt.Errorf("rolling_distinct.history.m2 must be 0 when closed_buckets <= 1")
	}
	return nil
}

func validateRollingDistinctProductCap(numBuckets, exactThreshold int, precision uint8) error {
	sparseBytes := exactThreshold * 8
	denseBytes := 1 << precision
	perBucket := sparseBytes
	if denseBytes > perBucket {
		perBucket = denseBytes
	}
	product := numBuckets * perBucket
	if product > MaxRollingDistinctProductBytes {
		return fmt.Errorf("rolling_distinct quota exceeded: num_buckets(%d) * max(exact_threshold*8=%d, 1<<precision=%d) = %d > %d",
			numBuckets, sparseBytes, denseBytes, product, MaxRollingDistinctProductBytes)
	}
	return nil
}

func validateRollingDistinctParams(bucketSecs uint64, numBuckets, exactThreshold int, precision uint8, historyClampSigma *float64) error {
	if bucketSecs == 0 || bucketSecs > 86400 {
		return fmt.Errorf("rolling_distinct bucket_secs must be in 1..=86400")
	}
	if numBuckets <= 0 || numBuckets > MaxAllowedDistinctBuckets {
		return fmt.Errorf("rolling_distinct num_buckets must be in 1..=%d", MaxAllowedDistinctBuckets)
	}
	if exactThreshold < MinDistinctExactThreshold || exactThreshold > MaxDistinctExactThreshold {
		return fmt.Errorf("rolling_distinct exact_threshold must be in %d..=%d", MinDistinctExactThreshold, MaxDistinctExactThreshold)
	}
	if precision < MinDistinctPrecision || precision > MaxDistinctPrecision {
		return fmt.Errorf("rolling_distinct precision must be in %d..=%d", MinDistinctPrecision, MaxDistinctPrecision)
	}
	if historyClampSigma != nil && (!IsFinite(*historyClampSigma) || *historyClampSigma < 1.0) {
		return fmt.Errorf("rolling_distinct history_clamp_sigma must be finite and >= 1.0")
	}
	return validateRollingDistinctProductCap(numBuckets, exactThreshold, precision)
}

// RollingDistinctState tracks distinct item counts per sliding time bucket using exact sorted
// Murmur3 hashes that promote seamlessly to Ertl HLL registers, with WindowOnly taint isolation
// and peer cardinality distribution rollup (CE-16, PRIM-10).
type RollingDistinctState struct {
	BucketSecs            uint64                    `json:"bucket_secs"`
	NumBuckets            int                       `json:"num_buckets"`
	ExactThreshold        int                       `json:"exact_threshold"`
	Precision             uint8                     `json:"precision"`
	HistoryClampSigma     *float64                  `json:"history_clamp_sigma,omitempty"`
	LastTSMS              int64                     `json:"last_ts_ms"`
	TotalObservations     uint64                    `json:"total_observations"`
	WindowDistinct        uint64                    `json:"window_distinct"`
	CurrentBucketDistinct uint64                    `json:"current_bucket_distinct"`
	BucketMean            float64                   `json:"bucket_mean"`
	BucketStdDev          float64                   `json:"bucket_std_dev"`
	History               HistoryCardStats          `json:"history"`
	Buckets               map[int64]*DistinctBucket `json:"buckets"`
}

type rollingDistinctWire struct {
	BucketSecs            uint64                    `json:"bucket_secs"`
	NumBuckets            int                       `json:"num_buckets"`
	ExactThreshold        int                       `json:"exact_threshold"`
	Precision             uint8                     `json:"precision"`
	HistoryClampSigma     *float64                  `json:"history_clamp_sigma,omitempty"`
	LastTSMS              int64                     `json:"last_ts_ms"`
	TotalObservations     uint64                    `json:"total_observations"`
	WindowDistinct        uint64                    `json:"window_distinct"`
	CurrentBucketDistinct uint64                    `json:"current_bucket_distinct"`
	BucketMean            float64                   `json:"bucket_mean"`
	BucketStdDev          float64                   `json:"bucket_std_dev"`
	History               HistoryCardStats          `json:"history"`
	Buckets               map[int64]*DistinctBucket `json:"buckets"`
}

// MarshalJSON ensures Buckets serializes as {} instead of null when nil.
func (s RollingDistinctState) MarshalJSON() ([]byte, error) {
	wire := rollingDistinctWire(s)
	if wire.Buckets == nil {
		wire.Buckets = make(map[int64]*DistinctBucket)
	}
	return json.Marshal(wire)
}

// NewRollingDistinctState constructs a validated RollingDistinctState enforcing the 24 KiB product cap.
func NewRollingDistinctState(bucketSecs uint64, numBuckets, exactThreshold int, precision uint8, historyClampSigma *float64) (*RollingDistinctState, error) {
	if err := validateRollingDistinctParams(bucketSecs, numBuckets, exactThreshold, precision, historyClampSigma); err != nil {
		return nil, err
	}
	var cs *float64
	if historyClampSigma != nil {
		v := *historyClampSigma
		cs = &v
	}
	return &RollingDistinctState{
		BucketSecs:        bucketSecs,
		NumBuckets:        numBuckets,
		ExactThreshold:    exactThreshold,
		Precision:         precision,
		HistoryClampSigma: cs,
		Buckets:           make(map[int64]*DistinctBucket),
	}, nil
}

func (s *RollingDistinctState) Type() PrimitiveType        { return PrimitiveRollingDistinct }
func (s *RollingDistinctState) SampleCount() uint64        { return s.EffectiveBucketSamples() }
func (s *RollingDistinctState) MinScorableSamples() uint64 { return 3 }

func (s *RollingDistinctState) EstimatedBytes() int {
	total := 384
	for _, b := range s.Buckets {
		if b != nil {
			total += b.estimatedBytes()
		}
	}
	return total
}

func (s *RollingDistinctState) Clone() FeatureState {
	if s == nil {
		return nil
	}
	cp := *s
	if s.HistoryClampSigma != nil {
		v := *s.HistoryClampSigma
		cp.HistoryClampSigma = &v
	}
	cp.Buckets = make(map[int64]*DistinctBucket, len(s.Buckets))
	for k, b := range s.Buckets {
		cp.Buckets[k] = b.clone()
	}
	return &cp
}

func (s *RollingDistinctState) Validate() error {
	if err := validateRollingDistinctParams(s.BucketSecs, s.NumBuckets, s.ExactThreshold, s.Precision, s.HistoryClampSigma); err != nil {
		return err
	}
	if len(s.Buckets) > s.NumBuckets {
		return fmt.Errorf("rolling_distinct buckets count exceeds num_buckets")
	}
	if !IsFinite(s.BucketMean) || s.BucketMean < 0.0 || s.BucketMean > MaxSafeFinite ||
		!IsFinite(s.BucketStdDev) || s.BucketStdDev < 0.0 || s.BucketStdDev > MaxSafeStd {
		return fmt.Errorf("rolling_distinct bucket_mean/bucket_std_dev must be finite and within safe bounds")
	}
	if err := s.History.Validate(); err != nil {
		return err
	}
	expectedM := 1 << s.Precision
	maxRho := (64 - s.Precision) + 1
	for _, b := range s.Buckets {
		if b == nil {
			return fmt.Errorf("rolling_distinct contains nil bucket")
		}
		switch b.Mode {
		case BucketModeSparse:
			if len(b.Hashes) > s.ExactThreshold {
				return fmt.Errorf("rolling_distinct sparse bucket exceeds exact_threshold")
			}
			if b.Count < uint64(len(b.Hashes)) {
				return fmt.Errorf("rolling_distinct sparse bucket count cannot be less than distinct hashes")
			}
			for i := 1; i < len(b.Hashes); i++ {
				if b.Hashes[i-1] >= b.Hashes[i] {
					return fmt.Errorf("rolling_distinct sparse bucket hashes must be strictly sorted and unique")
				}
			}
		case BucketModeDense:
			if len(b.Registers) != expectedM {
				return fmt.Errorf("rolling_distinct dense registers length %d does not match 2^%d = %d", len(b.Registers), s.Precision, expectedM)
			}
			for _, r := range b.Registers {
				if r > maxRho {
					return fmt.Errorf("rolling_distinct dense register exceeds max rho (%d)", maxRho)
				}
			}
		default:
			return fmt.Errorf("rolling_distinct invalid bucket mode %q", b.Mode)
		}
	}
	return nil
}

func (s *RollingDistinctState) hasData() bool {
	return len(s.Buckets) > 0 || s.TotalObservations > 0 || s.History.ClosedBuckets > 0
}

func (s *RollingDistinctState) effectiveRef(tsMS int64) int64 {
	if s.hasData() && s.LastTSMS > tsMS {
		return s.LastTSMS
	}
	return tsMS
}

// AlignBucketSec aligns tsMS (including negative timestamps) onto bucket start epoch seconds via DivEuclid.
func (s *RollingDistinctState) AlignBucketSec(tsMS int64) int64 {
	secs := DivEuclid(tsMS, 1000)
	b := int64(s.BucketSecs)
	if b < 1 {
		b = 1
	}
	return SaturatingMulInt64(DivEuclid(secs, b), b)
}

func (s *RollingDistinctState) cutoffBucketSec(refTSMS int64) int64 {
	latest := s.AlignBucketSec(refTSMS)
	nb := s.NumBuckets
	if nb < 1 {
		nb = 1
	}
	b := int64(s.BucketSecs)
	if b < 1 {
		b = 1
	}
	span := SaturatingMulInt64(int64(nb-1), b)
	return SaturatingSubInt64(latest, span)
}

func (s *RollingDistinctState) sortedBucketKeysAsc() []int64 {
	keys := make([]int64, 0, len(s.Buckets))
	for k := range s.Buckets {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	return keys
}

func (s *RollingDistinctState) evictBefore(cutoff int64) bool {
	keys := s.sortedBucketKeysAsc()
	evicted := false
	for _, k := range keys {
		if k >= cutoff {
			break
		}
		bucket := s.Buckets[k]
		delete(s.Buckets, k)
		evicted = true
		if bucket != nil && !bucket.Tainted {
			s.History.Observe(bucket.GetCardinality(), s.HistoryClampSigma)
		}
	}
	return evicted
}

func (s *RollingDistinctState) trimExcessBuckets() bool {
	if len(s.Buckets) <= s.NumBuckets {
		return false
	}
	keys := s.sortedBucketKeysAsc()
	trimmed := false
	for len(s.Buckets) > s.NumBuckets && len(keys) > 0 {
		oldest := keys[0]
		keys = keys[1:]
		bucket := s.Buckets[oldest]
		delete(s.Buckets, oldest)
		trimmed = true
		if bucket != nil && !bucket.Tainted {
			s.History.Observe(bucket.GetCardinality(), s.HistoryClampSigma)
		}
	}
	return trimmed
}

// Observe records a clean item into the aligned bucket.
func (s *RollingDistinctState) Observe(item string, tsMS int64) error {
	return s.observeInner(item, tsMS, false)
}

// ObserveTainted records an item under gate_behavior: window_only, marking the bucket tainted
// so it counts toward active distinct fanout while never entering closed History.
func (s *RollingDistinctState) ObserveTainted(item string, tsMS int64) error {
	return s.observeInner(item, tsMS, true)
}

func (s *RollingDistinctState) observeInner(item string, tsMS int64, taintBucket bool) error {
	if len(item) > MaxItemStrLen {
		return fmt.Errorf("rolling_distinct item length must be <= %d", MaxItemStrLen)
	}
	if err := s.Validate(); err != nil {
		return err
	}
	if s.Buckets == nil {
		s.Buckets = make(map[int64]*DistinctBucket)
	}
	nextLastTS := s.effectiveRef(tsMS)
	bucketStart := s.AlignBucketSec(tsMS)
	cutoff := s.cutoffBucketSec(nextLastTS)

	s.evictBefore(cutoff)
	s.LastTSMS = nextLastTS
	s.TotalObservations = SaturatingAddUint64(s.TotalObservations, 1)

	if bucketStart >= cutoff {
		b, ok := s.Buckets[bucketStart]
		if !ok || b == nil {
			b = newSparseBucket()
			s.Buckets[bucketStart] = b
		}
		h := HLLHash64(item)
		if b.insertHashDeferred(h, s.ExactThreshold, s.Precision) {
			b.recomputeDenseCardinality(s.Precision)
		}
		if taintBucket {
			b.Tainted = true
		}
		s.trimExcessBuckets()
	}
	s.refreshCachedSummaries()
	return nil
}

// ObserveBatch records multiple clean items at timestamp tsMS.
func (s *RollingDistinctState) ObserveBatch(items []string, tsMS int64) error {
	return s.observeBatchInner(items, tsMS, false)
}

// ObserveTaintedBatch records multiple tainted items at timestamp tsMS (WindowOnly).
func (s *RollingDistinctState) ObserveTaintedBatch(items []string, tsMS int64) error {
	return s.observeBatchInner(items, tsMS, true)
}

func (s *RollingDistinctState) observeBatchInner(items []string, tsMS int64, taintBucket bool) error {
	if len(items) > MaxBatchObservations {
		return fmt.Errorf("rolling_distinct batch length %d exceeds maximum %d", len(items), MaxBatchObservations)
	}
	for _, item := range items {
		if len(item) > MaxItemStrLen {
			return fmt.Errorf("rolling_distinct item length must be <= %d", MaxItemStrLen)
		}
	}
	if err := s.Validate(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	if s.Buckets == nil {
		s.Buckets = make(map[int64]*DistinctBucket)
	}
	nextLastTS := s.effectiveRef(tsMS)
	bucketStart := s.AlignBucketSec(tsMS)
	cutoff := s.cutoffBucketSec(nextLastTS)

	s.evictBefore(cutoff)
	s.LastTSMS = nextLastTS
	s.TotalObservations = SaturatingAddUint64(s.TotalObservations, uint64(len(items)))

	if bucketStart >= cutoff {
		b, ok := s.Buckets[bucketStart]
		if !ok || b == nil {
			b = newSparseBucket()
			s.Buckets[bucketStart] = b
		}
		denseDirty := false
		for _, item := range items {
			if b.insertHashDeferred(HLLHash64(item), s.ExactThreshold, s.Precision) {
				denseDirty = true
			}
		}
		if denseDirty {
			b.recomputeDenseCardinality(s.Precision)
		}
		if taintBucket {
			b.Tainted = true
		}
		s.trimExcessBuckets()
	}
	s.refreshCachedSummaries()
	return nil
}

func (s *RollingDistinctState) activeWindowDistinctPair(refTSMS int64, extraHash *uint64) (base, projected uint64, isNew bool) {
	cutoff := s.cutoffBucketSec(refTSMS)
	latest := s.AlignBucketSec(refTSMS)

	anyActive := false
	allSparse := true
	for k, b := range s.Buckets {
		if k < cutoff || k > latest || b == nil {
			continue
		}
		anyActive = true
		if b.Mode != BucketModeSparse {
			allSparse = false
			break
		}
	}
	if !anyActive {
		if extraHash != nil {
			return 0, 1, true
		}
		return 0, 0, false
	}

	if allSparse {
		merged := make([]uint64, 0, s.ExactThreshold+1)
		overflowed := false
		for _, k := range s.sortedBucketKeysAsc() {
			if k < cutoff || k > latest {
				continue
			}
			b := s.Buckets[k]
			for _, h := range b.Hashes {
				pos, found := binarySearchUint64(merged, h)
				if !found {
					merged = append(merged, 0)
					copy(merged[pos+1:], merged[pos:])
					merged[pos] = h
					if len(merged) > s.ExactThreshold {
						overflowed = true
						break
					}
				}
			}
			if overflowed {
				break
			}
		}
		if !overflowed {
			base = uint64(len(merged))
			if extraHash != nil {
				isNew, projected = projectSparse(merged, *extraHash, s.ExactThreshold, s.Precision)
				return base, projected, isNew
			}
			return base, base, false
		}
	}

	regs := make([]byte, 1<<s.Precision)
	for k, b := range s.Buckets {
		if k < cutoff || k > latest || b == nil {
			continue
		}
		if b.Mode == BucketModeSparse {
			for _, h := range b.Hashes {
				idx, rho := HLLHash64ToRegister(h, s.Precision)
				if rho > regs[idx] {
					regs[idx] = rho
				}
			}
		} else {
			for idx, r := range b.Registers {
				if r > regs[idx] {
					regs[idx] = r
				}
			}
		}
	}
	hist := BuildRhoHist(regs)
	base = EstimateHLLCardinalityFromHist(&hist, s.Precision)
	if extraHash == nil {
		return base, base, false
	}
	idx, rho := HLLHash64ToRegister(*extraHash, s.Precision)
	oldRho := regs[idx]
	if rho > oldRho {
		tmpHist := hist
		oldIdx := int(oldRho)
		if oldIdx > 64 {
			oldIdx = 64
		}
		newIdx := int(rho)
		if newIdx > 64 {
			newIdx = 64
		}
		tmpHist[oldIdx]--
		tmpHist[newIdx]++
		return base, EstimateHLLCardinalityFromHist(&tmpHist, s.Precision), true
	}
	return base, base, false
}

// ActiveWindowDistinct computes exact (when sparse) or HLL-merged distinct count across active buckets.
func (s *RollingDistinctState) ActiveWindowDistinct(refTSMS int64, extraHash *uint64) (uint64, bool) {
	_, proj, isNew := s.activeWindowDistinctPair(refTSMS, extraHash)
	return proj, isNew
}

// BaselineDistribution combines archived History with non-tainted active buckets
// (optionally excluding excludeBucket) to obtain the per-bucket cardinality distribution.
func (s *RollingDistinctState) BaselineDistribution(excludeBucket *int64) HistoryCardStats {
	combined := s.History
	for _, bSec := range s.sortedBucketKeysAsc() {
		if excludeBucket != nil && *excludeBucket == bSec {
			continue
		}
		b := s.Buckets[bSec]
		if b == nil || b.Tainted {
			continue
		}
		combined.Observe(b.GetCardinality(), nil)
	}
	return combined
}

// EffectiveBucketSamples returns closed_buckets + active non-tainted bucket count.
func (s *RollingDistinctState) EffectiveBucketSamples() uint64 {
	var activeClean uint64
	for _, b := range s.Buckets {
		if b != nil && !b.Tainted {
			activeClean++
		}
	}
	return SaturatingAddUint64(s.History.ClosedBuckets, activeClean)
}

// IsScorable returns true when >= 3 clean buckets (excluding current eval bucket) exist.
func (s *RollingDistinctState) IsScorable(evalTSMS int64) bool {
	if s.Validate() != nil {
		return false
	}
	if s.History.ClosedBuckets >= 3 {
		return true
	}
	cur := s.AlignBucketSec(evalTSMS)
	total := s.History.ClosedBuckets
	for bSec, b := range s.Buckets {
		if bSec != cur && b != nil && !b.Tainted {
			total = SaturatingAddUint64(total, 1)
			if total >= 3 {
				return true
			}
		}
	}
	return false
}

func (s *RollingDistinctState) refreshCachedSummaries() {
	if len(s.Buckets) == 0 {
		s.WindowDistinct = 0
		s.CurrentBucketDistinct = 0
	} else {
		winD, _ := s.ActiveWindowDistinct(s.LastTSMS, nil)
		s.WindowDistinct = winD
		cur := s.AlignBucketSec(s.LastTSMS)
		if b, ok := s.Buckets[cur]; ok && b != nil {
			s.CurrentBucketDistinct = b.GetCardinality()
		} else {
			s.CurrentBucketDistinct = 0
		}
	}
	dist := s.BaselineDistribution(nil)
	s.BucketMean = dist.Mean
	s.BucketStdDev = dist.StdDev()
}

// Merge implements FeatureState.Merge using same-entity algebraic union merge.
func (s *RollingDistinctState) Merge(other FeatureState) error {
	if other == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	o, ok := other.(*RollingDistinctState)
	if !ok {
		return fmt.Errorf("%w: expected %s, got %s", ErrFeatureTypeMismatch, s.Type(), other.Type())
	}
	if o == nil {
		return fmt.Errorf("%w: expected %s, got nil", ErrFeatureTypeMismatch, s.Type())
	}
	return s.MergeUnion(o)
}

// MergeUnion merges two RollingDistinctStates of the same entity (bucket-wise set/HLL union).
func (s *RollingDistinctState) MergeUnion(other *RollingDistinctState) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if other == nil {
		return nil
	}
	if err := other.Validate(); err != nil {
		return err
	}
	if s.BucketSecs != other.BucketSecs || s.NumBuckets != other.NumBuckets {
		return fmt.Errorf("cannot merge rolling_distinct states with different bucket_secs or num_buckets")
	}
	if !other.hasData() {
		return nil
	}
	nextHistory := s.History
	if err := nextHistory.Merge(&other.History); err != nil {
		return err
	}
	nextLastTS := s.effectiveRef(other.LastTSMS)
	targetPrecision := s.Precision
	if other.Precision < targetPrecision {
		targetPrecision = other.Precision
	}
	if s.Precision > targetPrecision {
		for _, b := range s.Buckets {
			b.foldPrecision(targetPrecision)
		}
		s.Precision = targetPrecision
	}
	if s.Buckets == nil {
		s.Buckets = make(map[int64]*DistinctBucket)
	}
	s.History = nextHistory
	s.TotalObservations = SaturatingAddUint64(s.TotalObservations, other.TotalObservations)
	s.LastTSMS = nextLastTS

	for bSec, ob := range other.Buckets {
		if existing, ok := s.Buckets[bSec]; ok && existing != nil {
			existing.mergeUnion(ob, s.ExactThreshold, s.Precision)
		} else {
			var cloned *DistinctBucket
			if ob.Mode == BucketModeSparse && len(ob.Hashes) > s.ExactThreshold {
				regs := make([]byte, 1<<s.Precision)
				for _, h := range ob.Hashes {
					idx, rho := HLLHash64ToRegister(h, s.Precision)
					if rho > regs[idx] {
						regs[idx] = rho
					}
				}
				cloned = &DistinctBucket{
					Mode:        BucketModeDense,
					Count:       ob.Count,
					Tainted:     ob.Tainted,
					Cardinality: EstimateHLLCardinality(regs),
					Registers:   regs,
				}
			} else {
				cloned = ob.clone()
			}
			if other.Precision > s.Precision {
				cloned.foldPrecision(s.Precision)
			} else if cloned.Mode == BucketModeDense {
				cloned.recomputeDenseCardinality(s.Precision)
			}
			s.Buckets[bSec] = cloned
		}
	}
	if len(s.Buckets) > 0 {
		cutoff := s.cutoffBucketSec(s.LastTSMS)
		s.evictBefore(cutoff)
		s.trimExcessBuckets()
	}
	s.refreshCachedSummaries()
	return nil
}

// IntoPeerSummary converts a member entity's RollingDistinctState into a peer-rollup summary
// (empty active Buckets, History populated from all clean buckets).
func (s *RollingDistinctState) IntoPeerSummary() (*RollingDistinctState, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	peer, err := NewRollingDistinctState(s.BucketSecs, s.NumBuckets, s.ExactThreshold, s.Precision, s.HistoryClampSigma)
	if err != nil {
		return nil, err
	}
	if err := peer.MergeForPeerRollup(s); err != nil {
		return nil, err
	}
	return peer, nil
}

// MergeForPeerRollup merges another entity's per-bucket cardinality distribution into s.History
// rather than unioning distinct items across distinct entities.
func (s *RollingDistinctState) MergeForPeerRollup(other *RollingDistinctState) error {
	if other == nil {
		return nil
	}
	if err := s.Validate(); err != nil {
		return err
	}
	if err := other.Validate(); err != nil {
		return err
	}
	if s.BucketSecs != other.BucketSecs || s.NumBuckets != other.NumBuckets {
		return fmt.Errorf("cannot rollup rolling_distinct states with different bucket_secs or num_buckets")
	}
	if !other.hasData() {
		return nil
	}
	nextLastTS := s.effectiveRef(other.LastTSMS)
	otherDist := other.BaselineDistribution(nil)
	if err := s.History.Merge(&otherDist); err != nil {
		return err
	}
	s.TotalObservations = SaturatingAddUint64(s.TotalObservations, other.TotalObservations)
	s.LastTSMS = nextLastTS
	s.Buckets = make(map[int64]*DistinctBucket)
	s.refreshCachedSummaries()
	return nil
}

// ProjectItemBucketDistinct projects what this entity's current-bucket distinct count will be
// if item is observed at evalTSMS (used by peer fallback to evaluate against peer cardinality baselines).
func (s *RollingDistinctState) ProjectItemBucketDistinct(item string, evalTSMS int64) (uint64, error) {
	if len(item) > MaxItemStrLen {
		return 0, fmt.Errorf("rolling_distinct item length must be <= %d", MaxItemStrLen)
	}
	if err := s.Validate(); err != nil {
		return 0, err
	}
	h := HLLHash64(item)
	effectiveRef := s.effectiveRef(evalTSMS)
	curBucketSec := s.AlignBucketSec(evalTSMS)
	cutoff := s.cutoffBucketSec(effectiveRef)
	if curBucketSec < cutoff {
		return 0, nil
	}
	if b, ok := s.Buckets[curBucketSec]; ok && b != nil {
		_, proj := b.projectHash(h, s.ExactThreshold, s.Precision)
		return proj, nil
	}
	return 1, nil
}

// ProjectBatchDistinct projects what this entity's current-bucket distinct count will be
// if all items in the batch are observed at evalTSMS (read-only, zero state mutation).
func (s *RollingDistinctState) ProjectBatchDistinct(items []string, evalTSMS int64) (uint64, error) {
	if len(items) > MaxBatchObservations {
		return 0, fmt.Errorf("rolling_distinct batch length %d exceeds maximum %d", len(items), MaxBatchObservations)
	}
	for _, item := range items {
		if len(item) > MaxItemStrLen {
			return 0, fmt.Errorf("rolling_distinct item length must be <= %d", MaxItemStrLen)
		}
	}
	if err := s.Validate(); err != nil {
		return 0, err
	}
	effectiveRef := s.effectiveRef(evalTSMS)
	curBucketSec := s.AlignBucketSec(evalTSMS)
	cutoff := s.cutoffBucketSec(effectiveRef)
	if curBucketSec < cutoff {
		return 0, nil
	}
	var tmp *DistinctBucket
	if b, ok := s.Buckets[curBucketSec]; ok && b != nil {
		tmp = b.clone()
	} else {
		tmp = newSparseBucket()
	}
	if len(items) == 0 {
		return tmp.GetCardinality(), nil
	}
	denseDirty := false
	for _, item := range items {
		if tmp.insertHashDeferred(HLLHash64(item), s.ExactThreshold, s.Precision) {
			denseDirty = true
		}
	}
	if denseDirty {
		tmp.recomputeDenseCardinality(s.Precision)
	}
	return tmp.GetCardinality(), nil
}

func (s *RollingDistinctState) projectActiveWindowDistinctBatch(refTSMS int64, hashes []uint64) (base, projected uint64, anyNew bool) {
	cutoff := s.cutoffBucketSec(refTSMS)
	latest := s.AlignBucketSec(refTSMS)

	tmp := newSparseBucket()
	anyActive := false
	for _, k := range s.sortedBucketKeysAsc() {
		if k < cutoff || k > latest {
			continue
		}
		b := s.Buckets[k]
		if b == nil {
			continue
		}
		if !anyActive {
			tmp = b.clone()
			anyActive = true
		} else {
			tmp.mergeUnion(b, s.ExactThreshold, s.Precision)
		}
	}
	base = tmp.GetCardinality()
	if len(hashes) == 0 {
		return base, base, false
	}
	denseDirty := false
	for _, h := range hashes {
		if tmp.Mode == BucketModeSparse {
			if _, found := binarySearchUint64(tmp.Hashes, h); !found {
				anyNew = true
			}
		}
		if tmp.insertHashDeferred(h, s.ExactThreshold, s.Precision) {
			denseDirty = true
			anyNew = true
		}
	}
	if denseDirty {
		tmp.recomputeDenseCardinality(s.Precision)
	}
	return base, tmp.GetCardinality(), anyNew
}

// Evaluate implements FeatureState.Evaluate (ObsCategory -> EvaluateItem, ObsCategoryBatch -> EvaluateBatch, ObsNumeric -> EvaluateCount).
func (s *RollingDistinctState) Evaluate(feature string, obs Observation, evalTSMS int64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if dir == "" {
		dir = DirectionUpper
	}
	switch obs.Kind {
	case ObsCategory:
		return s.EvaluateItem(feature, obs.Category, evalTSMS, minSamples, dir)
	case ObsCategoryBatch:
		return s.EvaluateBatch(feature, obs.BatchItems, evalTSMS, minSamples, dir)
	case ObsNumeric:
		return s.EvaluateCount(feature, obs.Value, evalTSMS, minSamples, dir)
	default:
		return nil, fmt.Errorf("%w: rolling_distinct expects category, category_batch, or numeric observation, got %s", ErrFeatureTypeMismatch, obs.Kind)
	}
}

// EvaluateBatch projects an entire batch of items into the current bucket (read-only) and scores
// the resulting full projected bucket distinct count against the clean per-bucket baseline.
func (s *RollingDistinctState) EvaluateBatch(feature string, items []string, evalTSMS int64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if len(items) == 0 {
		return nil, fmt.Errorf("rolling_distinct EvaluateBatch requires at least 1 item")
	}
	if len(items) > MaxBatchObservations {
		return nil, fmt.Errorf("rolling_distinct batch length %d exceeds maximum %d", len(items), MaxBatchObservations)
	}
	for _, item := range items {
		if len(item) > MaxItemStrLen {
			return nil, fmt.Errorf("rolling_distinct item length must be <= %d", MaxItemStrLen)
		}
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if dir == "" {
		dir = DirectionUpper
	}
	hashes := make([]uint64, len(items))
	for i, item := range items {
		hashes[i] = HLLHash64(item)
	}

	effectiveRef := s.effectiveRef(evalTSMS)
	curBucketSec := s.AlignBucketSec(evalTSMS)
	cutoff := s.cutoffBucketSec(effectiveRef)

	var isNewInBucket bool
	var projectedBucketDistinct, curBucketDistinct uint64
	if curBucketSec >= cutoff {
		var tmp *DistinctBucket
		if b, ok := s.Buckets[curBucketSec]; ok && b != nil {
			curBucketDistinct = b.GetCardinality()
			tmp = b.clone()
		} else {
			curBucketDistinct = 0
			tmp = newSparseBucket()
		}
		denseDirty := false
		for _, h := range hashes {
			if tmp.Mode == BucketModeSparse {
				if _, found := binarySearchUint64(tmp.Hashes, h); !found {
					isNewInBucket = true
				}
			}
			if tmp.insertHashDeferred(h, s.ExactThreshold, s.Precision) {
				denseDirty = true
				isNewInBucket = true
			}
		}
		if denseDirty {
			tmp.recomputeDenseCardinality(s.Precision)
		}
		projectedBucketDistinct = tmp.GetCardinality()
	}

	var windowDistinctNow, projectedWindowDistinct uint64
	var isNewInWindow bool
	if curBucketSec >= cutoff {
		windowDistinctNow, projectedWindowDistinct, isNewInWindow = s.projectActiveWindowDistinctBatch(effectiveRef, hashes)
	} else {
		windowDistinctNow, projectedWindowDistinct, isNewInWindow = s.activeWindowDistinctPair(effectiveRef, nil)
	}

	dist := s.BaselineDistribution(&curBucketSec)
	score, zScore, ratio, reasons := scoreCardinality(float64(projectedBucketDistinct), &dist, dir)
	mat := MaturityFromSamples(dist.ClosedBuckets, minSamples)
	status := "ok"
	if mat == MaturityCold {
		status = "cold"
	}
	return &FeatureEval{
		Feature:          feature,
		PrimitiveType:    PrimitiveRollingDistinct,
		Status:           status,
		Maturity:         mat,
		EffectiveSamples: dist.ClosedBuckets,
		Score:            score,
		Severity:         SeverityFromScore(score),
		Reasons:          reasons,
		Unscorable:       dist.ClosedBuckets < 3,
		InGate:           true,
		Metrics: map[string]any{
			"batch_size":                len(items),
			"projected_bucket_distinct": projectedBucketDistinct,
			"current_bucket_distinct":   curBucketDistinct,
			"projected_window_distinct": projectedWindowDistinct,
			"window_distinct":           windowDistinctNow,
			"is_new_in_bucket":          isNewInBucket,
			"is_new_in_window":          isNewInWindow,
			"bucket_mean":               dist.Mean,
			"bucket_std_dev":            dist.StdDev(),
			"bucket_max":                dist.Max,
			"baseline_buckets":          dist.ClosedBuckets,
			"z_score":                   zScore,
			"ratio":                     ratio,
			"bucket_secs":               s.BucketSecs,
			"num_buckets":               s.NumBuckets,
			"direction":                 string(dir),
		},
	}, nil
}

// EvaluateItem projects item into the current bucket and scores projected bucket distinctness.
func (s *RollingDistinctState) EvaluateItem(feature, item string, evalTSMS int64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if len(item) > MaxItemStrLen {
		return nil, fmt.Errorf("rolling_distinct item length must be <= %d", MaxItemStrLen)
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if dir == "" {
		dir = DirectionUpper
	}
	h := HLLHash64(item)
	effectiveRef := s.effectiveRef(evalTSMS)
	curBucketSec := s.AlignBucketSec(evalTSMS)
	cutoff := s.cutoffBucketSec(effectiveRef)

	var isNewInBucket bool
	var projectedBucketDistinct, curBucketDistinct uint64
	if curBucketSec >= cutoff {
		if b, ok := s.Buckets[curBucketSec]; ok && b != nil {
			isNewInBucket, projectedBucketDistinct = b.projectHash(h, s.ExactThreshold, s.Precision)
			curBucketDistinct = b.GetCardinality()
		} else {
			isNewInBucket = true
			projectedBucketDistinct = 1
			curBucketDistinct = 0
		}
	}

	var extraPtr *uint64
	if curBucketSec >= cutoff {
		extraPtr = &h
	}
	windowDistinctNow, projectedWindowDistinct, isNewInWindow := s.activeWindowDistinctPair(effectiveRef, extraPtr)

	dist := s.BaselineDistribution(&curBucketSec)
	score, zScore, ratio, reasons := scoreCardinality(float64(projectedBucketDistinct), &dist, dir)
	mat := MaturityFromSamples(dist.ClosedBuckets, minSamples)
	status := "ok"
	if mat == MaturityCold {
		status = "cold"
	}
	return &FeatureEval{
		Feature:          feature,
		PrimitiveType:    PrimitiveRollingDistinct,
		Status:           status,
		Maturity:         mat,
		EffectiveSamples: dist.ClosedBuckets,
		Score:            score,
		Severity:         SeverityFromScore(score),
		Reasons:          reasons,
		Unscorable:       dist.ClosedBuckets < 3,
		InGate:           true,
		Metrics: map[string]any{
			"observed_item":             item,
			"projected_bucket_distinct": projectedBucketDistinct,
			"current_bucket_distinct":   curBucketDistinct,
			"projected_window_distinct": projectedWindowDistinct,
			"window_distinct":           windowDistinctNow,
			"is_new_in_bucket":          isNewInBucket,
			"is_new_in_window":          isNewInWindow,
			"bucket_mean":               dist.Mean,
			"bucket_std_dev":            dist.StdDev(),
			"bucket_max":                dist.Max,
			"baseline_buckets":          dist.ClosedBuckets,
			"z_score":                   zScore,
			"ratio":                     ratio,
			"bucket_secs":               s.BucketSecs,
			"num_buckets":               s.NumBuckets,
			"direction":                 string(dir),
		},
	}, nil
}

// EvaluateCount scores a numeric distinct count directly against the per-bucket cardinality distribution.
func (s *RollingDistinctState) EvaluateCount(feature string, observedCount float64, evalTSMS int64, minSamples *uint64, dir ScoreDirection) (*FeatureEval, error) {
	if err := ValidateSafeF64("rolling_distinct observed count", observedCount); err != nil {
		return nil, err
	}
	if observedCount < 0.0 {
		return nil, fmt.Errorf("rolling_distinct observed count must be >= 0")
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if dir == "" {
		dir = DirectionUpper
	}
	curBucketSec := s.AlignBucketSec(evalTSMS)
	dist := s.BaselineDistribution(&curBucketSec)
	score, zScore, ratio, reasons := scoreCardinality(observedCount, &dist, dir)
	mat := MaturityFromSamples(dist.ClosedBuckets, minSamples)
	status := "ok"
	if mat == MaturityCold {
		status = "cold"
	}
	return &FeatureEval{
		Feature:          feature,
		PrimitiveType:    PrimitiveRollingDistinct,
		Status:           status,
		Maturity:         mat,
		EffectiveSamples: dist.ClosedBuckets,
		Score:            score,
		Severity:         SeverityFromScore(score),
		Reasons:          reasons,
		Unscorable:       dist.ClosedBuckets < 3,
		InGate:           true,
		Metrics: map[string]any{
			"observed":         observedCount,
			"bucket_mean":      dist.Mean,
			"bucket_std_dev":   dist.StdDev(),
			"bucket_max":       dist.Max,
			"baseline_buckets": dist.ClosedBuckets,
			"z_score":          zScore,
			"ratio":            ratio,
			"window_distinct":  s.WindowDistinct,
			"bucket_secs":      s.BucketSecs,
			"num_buckets":      s.NumBuckets,
			"direction":        string(dir),
		},
	}, nil
}

func scoreCardinality(observed float64, dist *HistoryCardStats, dir ScoreDirection) (score, zScore, ratio float64, reasons []string) {
	sd := dist.StdDev()
	residual := (observed - dist.Mean) - dist.MeanResidual
	if dist.ClosedBuckets >= 2 {
		zScore = StandardizedDeviation(residual, sd, 6.0)
	}
	if dist.Mean > 0.0 {
		ratio = ClampF64(observed/dist.Mean, 0.0, 1e6)
	} else if observed > 0.0 {
		ratio = 4.0
	} else {
		ratio = 1.0
	}

	var dirZ float64
	switch dir {
	case DirectionUpper:
		dirZ = math.Max(zScore, 0.0)
	case DirectionLower:
		dirZ = math.Max(-zScore, 0.0)
	default:
		dirZ = math.Abs(zScore)
	}
	checkUpper := dir == DirectionBoth || dir == DirectionUpper
	checkLower := dir == DirectionBoth || dir == DirectionLower

	if dist.ClosedBuckets < 3 {
		return 0.0, zScore, ratio, nil
	}
	if dirZ > 0.0 {
		score = 1.0 - math.Exp(-dirZ*dirZ/7.5)
	}
	if dirZ >= 3.0 {
		reasons = append(reasons, fmt.Sprintf("rolling_distinct_z_spike (obs=%.0f, mean=%.2f, z=%.2f)", observed, dist.Mean, zScore))
	} else if dirZ >= 2.0 {
		reasons = append(reasons, fmt.Sprintf("rolling_distinct_z_elevated (obs=%.0f, mean=%.2f, z=%.2f)", observed, dist.Mean, zScore))
	}
	if checkUpper && dist.ClosedBuckets >= 5 && observed > float64(dist.Max) {
		score = math.Max(score, 0.55)
		reasons = append(reasons, fmt.Sprintf("exceeds_historical_bucket_max (obs=%.0f, max=%d)", observed, dist.Max))
	}
	if checkUpper && ratio >= 5.0 && observed >= 3.0 {
		score = math.Max(score, 0.85)
		reasons = append(reasons, fmt.Sprintf("rolling_distinct_surge (obs=%.0f, mean=%.2f, ratio=%.2fx)", observed, dist.Mean, ratio))
	}
	if checkLower && dist.Mean >= 3.0 && ratio <= 0.10 {
		score = math.Max(score, 0.80)
		reasons = append(reasons, fmt.Sprintf("rolling_distinct_drop (obs=%.0f, mean=%.2f, ratio=%.2fx)", observed, dist.Mean, ratio))
	}
	return ClampF64(score, 0.0, 1.0), zScore, ratio, reasons
}
