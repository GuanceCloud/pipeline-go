package modeling

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
)

const (
	// MaxSafeFinite is the safe upper magnitude bound for numeric observations (1e120),
	// guaranteeing (2e120)^2 = 4e240 < MaxSafeAccum << math.MaxFloat64.
	MaxSafeFinite = 1e120

	// MaxSafeAccum is the safe upper magnitude bound for accumulated second moments,
	// window sums, and decayed weights (1e250).
	MaxSafeAccum = 1e250

	// MaxSafeStd is the safe upper magnitude bound for standard deviations (sqrt(MaxSafeAccum)).
	MaxSafeStd = 1e125

	// MaxTTLSecs is the maximum safe TTL / half-life duration in seconds (100 years).
	MaxTTLSecs uint64 = 100 * 365 * 86400

	// HLLHashSeed is ModelKV's deterministic Murmur3 seed ("MKV_HLL1") for HLL & RollingDistinct.
	HLLHashSeed uint64 = 0x4d4b_565f_484c_4c31

	// MaxItemStrLen is the maximum item token length for sketch primitives.
	MaxItemStrLen = 4096

	// MaxBatchObservations is the maximum number of items in a single batch op.
	MaxBatchObservations = 10000
)

// MinPositiveF64 is the smallest positive normal IEEE-754 binary64 (2^-1022 ≈ 2.2250738585072014e-308),
// matching Rust's f64::MIN_POSITIVE (NOT math.SmallestNonzeroFloat64 which is subnormal 5e-324).
var MinPositiveF64 = math.Float64frombits(0x0010000000000000)

// Float64Epsilon is IEEE-754 binary64 machine epsilon (2^-52 ≈ 2.220446049250313e-16),
// matching Rust's f64::EPSILON.
var Float64Epsilon = math.Float64frombits(0x3cb0000000000000)

var pow2Neg = func() [65]float64 {
	var table [65]float64
	v := 1.0
	for i := range table {
		table[i] = v
		v *= 0.5
	}
	return table
}()

// DivEuclid computes Euclidean division matching Rust's i64::div_euclid so negative
// timestamps align cleanly onto periodic slots and rolling buckets.
func DivEuclid(a, b int64) int64 {
	if b == 0 {
		panic("modeling.DivEuclid: division by zero")
	}
	if a == math.MinInt64 && b == -1 {
		return math.MinInt64
	}
	q := a / b
	r := a % b
	if r < 0 {
		if b > 0 {
			q--
		} else {
			q++
		}
	}
	return q
}

// RemEuclid computes the non-negative Euclidean remainder matching Rust's i64::rem_euclid.
func RemEuclid(a, b int64) int64 {
	if b == 0 {
		panic("modeling.RemEuclid: division by zero")
	}
	if a == math.MinInt64 && b == -1 {
		return 0
	}
	r := a % b
	if r < 0 {
		if b > 0 {
			r += b
		} else {
			r -= b
		}
	}
	return r
}

// SaturatingSubInt64 returns a - b clamped to [math.MinInt64, math.MaxInt64].
func SaturatingSubInt64(a, b int64) int64 {
	diff := a - b
	if ((a ^ b) & (a ^ diff)) < 0 {
		if a < 0 {
			return math.MinInt64
		}
		return math.MaxInt64
	}
	return diff
}

// SaturatingAddInt64 returns a + b clamped to [math.MinInt64, math.MaxInt64].
func SaturatingAddInt64(a, b int64) int64 {
	sum := a + b
	if ((a ^ sum) & (b ^ sum)) < 0 {
		if a < 0 {
			return math.MinInt64
		}
		return math.MaxInt64
	}
	return sum
}

// SaturatingMulInt64 returns a * b clamped to [math.MinInt64, math.MaxInt64].
func SaturatingMulInt64(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a == math.MinInt64 && b == -1 {
		return math.MaxInt64
	}
	if b == math.MinInt64 && a == -1 {
		return math.MaxInt64
	}
	prod := a * b
	if prod/b != a {
		if (a < 0) != (b < 0) {
			return math.MinInt64
		}
		return math.MaxInt64
	}
	return prod
}

// SaturatingAddUint64 returns a + b saturating at math.MaxUint64.
func SaturatingAddUint64(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

// SaturatingSubUint64 returns a - b saturating at 0.
func SaturatingSubUint64(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}

// CheckedAddUint64 returns (a + b, true) if no overflow occurs, or (0, false) on overflow.
func CheckedAddUint64(a, b uint64) (uint64, bool) {
	if a > math.MaxUint64-b {
		return 0, false
	}
	return a + b, true
}

// IsFinite reports whether v is neither NaN nor Inf.
func IsFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// IsNormal reports whether v is a finite normal binary64 (|v| >= MinPositiveF64),
// matching Rust's f64::is_normal().
func IsNormal(v float64) bool {
	return IsFinite(v) && math.Abs(v) >= MinPositiveF64
}

// ValidateSafeF64 validates that v is finite and |v| <= MaxSafeFinite.
func ValidateSafeF64(name string, v float64) error {
	if !IsFinite(v) || math.Abs(v) > MaxSafeFinite {
		return fmt.Errorf("%s must be finite with |value| <= 1e120", name)
	}
	return nil
}

// ClampF64 clamps v into [lo, hi].
func ClampF64(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// ValidMeanResidual checks that |residual| <= max(|mean|, MinPositiveF64) * Float64Epsilon.
func ValidMeanResidual(mean, residual float64) bool {
	if !IsFinite(mean) || !IsFinite(residual) {
		return false
	}
	return math.Abs(residual) <= math.Max(math.Abs(mean), MinPositiveF64)*Float64Epsilon
}

// ClampWeightSq bounds wSq against w^2 while preventing CE-9 subnormal underflow violations.
// If w^2 is not normal, returns 0 so weight_sq never exceeds w^2.
func ClampWeightSq(wSq, w float64) float64 {
	maxW2 := w * w
	if !IsNormal(maxW2) {
		return 0.0
	}
	if !IsFinite(wSq) || wSq <= 0.0 {
		return math.Min(maxW2, MinPositiveF64)
	}
	return math.Min(wSq, maxW2)
}

// ValidWeightSquare validates that wSq <= (w*w) * (1 + 1e-6).
func ValidWeightSquare(weight, weightSq float64) bool {
	return weightSq <= (weight*weight)*(1.0+1e-6)
}

// ResolveWeightCorrection resolves the scale-invariant Kish correction C = 1 - sum((w_i/W)^2),
// recovering legacy states when stored == 0.
func ResolveWeightCorrection(stored float64, count uint64, weight, weightSq, m2, stdDev float64) float64 {
	if count < 2 {
		return 0.0
	}
	if stored > 0.0 {
		return stored
	}
	uniform := float64(count-1) / float64(count)
	if weight <= 0.0 {
		return uniform
	}
	correction := uniform
	if IsNormal(weightSq) {
		correction = math.Max((weight-weightSq/weight)/weight, 0.0)
	}
	if (!IsNormal(weightSq) || correction < math.Sqrt(Float64Epsilon)) && m2 > 0.0 && stdDev > 0.0 {
		ratio := math.Sqrt(m2) / stdDev / math.Sqrt(weight)
		if IsFinite(ratio) && ratio <= 1.0 {
			return math.Min(ratio*ratio, uniform)
		}
	}
	return math.Min(correction, uniform)
}

// ValidWeightCorrection checks structural invariants on the Kish weight correction factor.
func ValidWeightCorrection(correction float64, count uint64, weight float64) bool {
	if !IsFinite(correction) {
		return false
	}
	if correction == 0.0 {
		return true
	}
	return count > 1 &&
		weight > 0.0 &&
		correction >= 0.0 &&
		correction <= 1.0 &&
		correction <= float64(count-1)/float64(count)+1e-6
}

// StdDevFromM2 computes sqrt(m2) / sqrt(denom) (PRIM-01), avoiding subnormal underflow
// that occurs when dividing m2 / denom before taking the square root.
func StdDevFromM2(m2, denom float64) float64 {
	if m2 > 0.0 && denom > 0.0 && IsFinite(denom) {
		return math.Sqrt(m2) / math.Sqrt(denom)
	}
	return 0.0
}

// SampleStdDev returns the unbiased sample standard deviation from M2 and sample count.
func SampleStdDev(m2 float64, count uint64) float64 {
	if count < 2 {
		return 0.0
	}
	return StdDevFromM2(m2, float64(count-1))
}

// RecoverSampleStdDev recovers positive dispersion from a legacy zero cached std_dev
// when m2 is a positive subnormal.
func RecoverSampleStdDev(cached, m2 float64, count uint64) float64 {
	if cached == 0.0 && m2 > 0.0 {
		return SampleStdDev(m2, count)
	}
	return cached
}

// StandardizedDeviation computes residual / scale clamped to [-MaxFloat64, MaxFloat64],
// falling back to signed constantScore when scale == 0 and residual != 0.
func StandardizedDeviation(residual, scale, constantScore float64) float64 {
	if scale > 0.0 {
		return ClampF64(residual/scale, -math.MaxFloat64, math.MaxFloat64)
	}
	if residual == 0.0 {
		return 0.0
	}
	return math.Copysign(constantScore, residual)
}

// AddWithResidual performs Knuth's error-free TwoSum returning (sum, err) with a + b = sum + err exactly.
func AddWithResidual(left, right float64) (float64, float64) {
	sum := left + right
	roundedRight := sum - left
	err := (left - (sum - roundedRight)) + (right - roundedRight)
	return sum, err
}

// CombineMeansFrac combines two compensated centers (l0, l1) and (r0, r1) with weight fraction
// rightFraction for the right center, using math.FMA + TwoSum residual (PRIM-02/03).
func CombineMeansFrac(l0, l1, r0, r1, rightFraction float64) (mean, residual, delta float64) {
	d, dRoundoff := AddWithResidual(r0, -l0)
	dResidual := dRoundoff + (r1 - l1)
	increment := d * rightFraction
	incrementResidual := math.FMA(d, rightFraction, -increment) + dResidual*rightFraction
	sum, roundoff := AddWithResidual(l0, increment)
	mean, residual = AddWithResidual(sum, roundoff+(l1+incrementResidual))
	return mean, residual, d + dResidual
}

// CombineMeans merges two weighted compensated means (m1, r1, w1) and (m2, r2, w2) starting
// from the heavier center so tiny weights survive extreme decay or large batch merges (PRIM-02/03).
func CombineMeans(m1, r1, w1, m2, r2, w2 float64) (mean, residual, delta float64) {
	total := w1 + w2
	if total == 0.0 {
		return 0.0, 0.0, 0.0
	}
	if w2 > w1 {
		m, r, d := CombineMeansFrac(m2, r2, m1, r1, w1/total)
		return m, r, -d
	}
	return CombineMeansFrac(m1, r1, m2, r2, w2/total)
}

// MergeWeightedMoments computes merged M2, standard deviation, and scale-invariant Kish
// unbiased variance correction C = 1 - sum((w_i/W)^2) without catastrophic cancellation (PRIM-04).
func MergeWeightedMoments(sumM2, delta, wa, ca, wb, cb float64) (m2, stdDev, correction float64) {
	total := wa + wb
	a := wa / total
	b := wb / total
	var cross float64
	if wa >= wb {
		cross = a * wb
	} else {
		cross = b * wa
	}
	m2 = sumM2 + delta*delta*cross
	denom := a*(wa*ca) + b*(wb*cb) + 2.0*cross
	correction = math.Min(denom/total, 1.0)
	stdDev = StdDevFromM2(m2, denom)
	return m2, stdDev, correction
}

// CompensatedSum is a Shewchuk non-overlapping binary64 floating-point expansion
// compressed to <= 40 terms with Priest exact midpoint rounding (PRIM-09, sum.rs).
type CompensatedSum struct {
	terms []float64
}

// Add incorporates value into the expansion, compressing if the term count exceeds 40.
func (cs *CompensatedSum) Add(value float64) {
	used := 0
	for i := 0; i < len(cs.terms); i++ {
		term := cs.terms[i]
		if math.Abs(value) < math.Abs(term) {
			value, term = term, value
		}
		sum := value + term
		err := term - (sum - value)
		if err != 0.0 {
			cs.terms[used] = err
			used++
		}
		value = sum
	}
	cs.terms = cs.terms[:used]
	if value != 0.0 {
		cs.terms = append(cs.terms, value)
	}
	if len(cs.terms) > 40 {
		cs.Compress()
	}
}

// Compress executes Shewchuk's exact two-pass expansion compression, eliminating overlapping
// or zero components while keeping the expansion in strictly increasing magnitude order.
func (cs *CompensatedSum) Compress() {
	n := len(cs.terms)
	if n <= 2 {
		return
	}
	// Pass 1 (top-down): sweep largest -> smallest
	q := cs.terms[n-1]
	bottom := n - 1
	for i := n - 2; i >= 0; i-- {
		big, err := AddWithResidual(q, cs.terms[i])
		if err != 0.0 {
			cs.terms[bottom] = big
			bottom--
			q = err
		} else {
			q = big
		}
	}
	cs.terms[bottom] = q

	// Pass 2 (bottom-up): sweep smallest -> largest
	top := 0
	for i := bottom + 1; i < n; i++ {
		big, err := AddWithResidual(cs.terms[i], q)
		if err != 0.0 {
			cs.terms[top] = err
			top++
		}
		q = big
	}
	if q != 0.0 {
		cs.terms[top] = q
		top++
	}
	cs.terms = cs.terms[:top]

	// Defensive canonicalization if extreme cancellation left adjacent terms non-increasing.
	needsCanon := false
	for i := 0; i+1 < len(cs.terms); i++ {
		if math.Abs(cs.terms[i]) >= math.Abs(cs.terms[i+1]) {
			needsCanon = true
			break
		}
	}
	if needsCanon {
		snapshot := append([]float64(nil), cs.terms...)
		cs.terms = cs.terms[:0]
		for _, t := range snapshot {
			if t != 0.0 {
				v := t
				used := 0
				for i := 0; i < len(cs.terms); i++ {
					term := cs.terms[i]
					if math.Abs(v) < math.Abs(term) {
						v, term = term, v
					}
					sum, err := AddWithResidual(v, term)
					if err != 0.0 {
						cs.terms[used] = err
						used++
					}
					v = sum
				}
				cs.terms = cs.terms[:used]
				if v != 0.0 {
					cs.terms = append(cs.terms, v)
				}
			}
		}
	}
}

// Extend adds all slice terms into the expansion.
func (cs *CompensatedSum) Extend(terms []float64) {
	for _, t := range terms {
		cs.Add(t)
	}
}

// Terms returns the underlying non-overlapping expansion terms in increasing magnitude order.
func (cs *CompensatedSum) Terms() []float64 {
	return cs.terms
}

// Value returns the exact round-to-nearest-even float64 sum using Priest's midpoint adjustment.
func (cs *CompensatedSum) Value() float64 {
	n := len(cs.terms)
	if n == 0 {
		return 0.0
	}
	value := cs.terms[n-1]
	for i := n - 2; i >= 0; i-- {
		term := cs.terms[i]
		sum := value + term
		err := term - (sum - value)
		value = sum
		if err != 0.0 {
			if i > 0 {
				next := cs.terms[i-1]
				// Same sign as err pushes an exact midpoint across the rounding boundary.
				if (!math.Signbit(next)) == (!math.Signbit(err)) {
					twiceErr := err + err
					rounded := value + twiceErr
					if rounded-value == twiceErr {
						value = rounded
					}
				}
			}
			break
		}
	}
	return value
}

// LnGammaLanczos computes ln(Gamma(z)) for z > 0 via Paul Godfrey's Lanczos approximation
// (g = 7, N = 9), accurate to ~15 significant digits across the positive real line.
func LnGammaLanczos(z float64) float64 {
	if z < 1.0 {
		return LnGammaLanczos(z+1.0) - math.Log(z)
	}
	const g = 7.0
	coeffs := [9]float64{
		0.999_999_999_999_809_9,
		676.520_368_121_885_1,
		-1_259.139_216_722_402_8,
		771.323_428_777_653_1,
		-176.615_029_162_140_6,
		12.507_343_278_686_905,
		-0.138_571_095_265_720_12,
		9.984_369_578_019_572e-6,
		1.505_632_735_149_311_6e-7,
	}
	zm := z - 1.0
	x := coeffs[0]
	for i := 1; i < len(coeffs); i++ {
		x += coeffs[i] / (zm + float64(i))
	}
	t := zm + g + 0.5
	return 0.5*math.Log(2.0*math.Pi) + (zm+0.5)*math.Log(t) - t + math.Log(x)
}

// LogGammaRatioExcess computes ln(Gamma(x + mf) / Gamma(x)) - mf * ln(x) without
// catastrophic cancellation across both small x and enormous priors (x up to 1e120).
func LogGammaRatioExcess(x, mf float64) float64 {
	if x < 16.0 {
		return LnGammaLanczos(x+mf) - LnGammaLanczos(x) - mf*math.Log(x)
	}
	u := mf / x
	ln1pU := math.Log1p(u)
	var deltaMain float64
	if u <= 1e-3 {
		deltaMain = -mf * u * (0.5 - u*(1.0/3.0-u*(0.25-u*(0.2-u/6.0))))
	} else {
		deltaMain = x*ln1pU - mf
	}
	xm := x + mf
	invX := 1.0 / x
	invXM := 1.0 / xm
	invX2 := invX * invX
	invXM2 := invXM * invXM
	t1 := -mf * invX * invXM / 12.0
	t3 := (invX*invX2 - invXM*invXM2) / 360.0
	t5 := (invXM*invXM2*invXM2 - invX*invX2*invX2) / 1260.0
	t7 := (invX*invX2*invX2*invX2 - invXM*invXM2*invXM2*invXM2) / 1680.0
	return (mf-0.5)*ln1pU + deltaMain + t1 + t3 + t5 + t7
}

// LnPochhammerExcess computes ln(Gamma(x + m) / Gamma(x)) - m * ln(x) in O(1) without cancellation.
func LnPochhammerExcess(x float64, m uint64) float64 {
	if m == 0 {
		return 0.0
	}
	if m <= 12 {
		acc := 0.0
		for i := uint64(1); i < m; i++ {
			acc += math.Log1p(float64(i) / x)
		}
		return acc
	}
	return LogGammaRatioExcess(x, float64(m))
}

// LogZeroProbability computes ln P(K=0) = ln((beta)_n / (alpha + beta)_n) for Beta-Binomial,
// factoring the smaller increment to avoid subtracting nearly equal log-gammas.
func LogZeroProbability(n uint64, alpha, beta float64) float64 {
	if n == 0 {
		return 0.0
	}
	nf := float64(n)
	step := math.Min(alpha, nf)
	offset := math.Max(alpha, nf)
	base := -step * math.Log1p(offset/beta)
	if step == 1.0 {
		return base
	}
	return math.Min(base+LogGammaRatioExcess(beta, step)-LogGammaRatioExcess(beta+offset, step), 0.0)
}

// ErfcAS computes the complementary error function erfc(x) using Abramowitz & Stegun 7.1.26
// (max absolute error < 1.5e-7).
func ErfcAS(x float64) float64 {
	if x < 0.0 {
		return 2.0 - ErfcAS(-x)
	}
	t := 1.0 / (1.0 + 0.327_591_1*x)
	poly := t * (0.254_829_592 +
		t*(-0.284_496_736+
			t*(1.421_413_741+
				t*(-1.453_152_027+t*1.061_405_429))))
	return poly * math.Exp(-x*x)
}

// Murmur3X64_128 implements deterministic MurmurHash3-x64-128 matching ModelKV's bloom.rs bit-for-bit.
func Murmur3X64_128(data []byte, seed uint64) (uint64, uint64) {
	const (
		c1 uint64 = 0x87c3_7b91_1142_53d5
		c2 uint64 = 0x4cf5_ad43_2745_937f
	)
	h1 := seed
	h2 := seed
	nblocks := len(data) / 16

	for i := 0; i < nblocks; i++ {
		base := i * 16
		k1 := binary.LittleEndian.Uint64(data[base : base+8])
		k2 := binary.LittleEndian.Uint64(data[base+8 : base+16])

		k1 = bits.RotateLeft64(k1*c1, 31) * c2
		h1 ^= k1
		h1 = bits.RotateLeft64(h1, 27)
		h1 += h2
		h1 = h1*5 + 0x52dc_e729

		k2 = bits.RotateLeft64(k2*c2, 33) * c1
		h2 ^= k2
		h2 = bits.RotateLeft64(h2, 31)
		h2 += h1
		h2 = h2*5 + 0x3849_5ab5
	}

	tail := data[nblocks*16:]
	var k1, k2 uint64
	for idx, b := range tail {
		if idx < 8 {
			k1 |= uint64(b) << (uint(idx) * 8)
		} else {
			k2 |= uint64(b) << (uint(idx-8) * 8)
		}
	}
	if len(tail) > 8 {
		k2 = bits.RotateLeft64(k2*c2, 33) * c1
		h2 ^= k2
	}
	if len(tail) > 0 {
		k1 = bits.RotateLeft64(k1*c1, 31) * c2
		h1 ^= k1
	}

	length := uint64(len(data))
	h1 ^= length
	h2 ^= length
	h1 += h2
	h2 += h1
	h1 = fmix64(h1)
	h2 = fmix64(h2)
	h1 += h2
	h2 += h1
	return h1, h2
}

func fmix64(k uint64) uint64 {
	k ^= k >> 33
	k *= 0xff51_afd7_ed55_8ccd
	k ^= k >> 33
	k *= 0xc4ce_b9fe_1a85_ec53
	k ^= k >> 33
	return k
}

// HLLHash64 hashes an item string with ModelKV's HLLHashSeed using the first 64-bit lane of Murmur3.
func HLLHash64(item string) uint64 {
	h1, _ := Murmur3X64_128([]byte(item), HLLHashSeed)
	return h1
}

// HLLHash64ToRegister maps a 64-bit hash into an HLL (register index, 1-based rho rank) for precision p.
func HLLHash64ToRegister(h uint64, p uint8) (int, uint8) {
	idx := int(h >> (64 - p))
	remaining := (h << p) | (uint64(1) << (p - 1))
	rho := uint8(bits.LeadingZeros64(remaining)) + 1
	return idx, rho
}

// BuildRhoHist builds an exact register rank histogram [count of registers with rho == r].
// Uses uint32 counters to prevent uint16 overflow at precision p >= 16 (65536 registers).
func BuildRhoHist(regs []byte) [65]uint32 {
	var hist [65]uint32
	for _, r := range regs {
		idx := int(r)
		if idx > 64 {
			idx = 64
		}
		hist[idx]++
	}
	return hist
}

// roundSaturatingUint64 converts a float64 to uint64 using round-half-away-from-zero,
// saturating at 0 and math.MaxUint64 cleanly across all CPU architectures.
func roundSaturatingUint64(v float64) uint64 {
	if math.IsNaN(v) || v <= 0.0 {
		return 0
	}
	r := math.Round(v)
	// 0x1p64 == 2^64 is exact in IEEE-754 binary64; any float64 < 0x1p64 fits strictly in uint64.
	if math.IsInf(r, 1) || r >= 0x1p64 {
		return math.MaxUint64
	}
	return uint64(r)
}

// EstimateHLLCardinalityFromHist implements Ertl's monotonic zero-register correction
// (arXiv:1706.07290, Section 4) with ModelKV's finite-size alpha factor (CE-16, PRIM-10).
func EstimateHLLCardinalityFromHist(hist *[65]uint32, p uint8) uint64 {
	if p == 0 || p > 30 {
		return 0
	}
	m := float64(uint64(1) << p)
	alpha := 0.7213 / (1.0 + 1.079/m)
	x := float64(hist[0]) / m
	if x >= 1.0 {
		return 0
	}
	sigma := x
	weight := 1.0
	for {
		x *= x
		next := sigma + weight*x
		if next == sigma {
			break
		}
		sigma = next
		weight *= 2.0
	}
	sum := m * sigma
	for r := 1; r < len(hist); r++ {
		c := hist[r]
		if c != 0 {
			sum += float64(c) * pow2Neg[r]
		}
	}
	if sum <= 0.0 {
		return math.MaxUint64
	}
	return roundSaturatingUint64(alpha * m * m / sum)
}

// EstimateHLLCardinality estimates distinct cardinality from raw HLL byte registers (len == 2^p)
// using Ertl's monotonic estimator (CE-16).
func EstimateHLLCardinality(regs []byte) uint64 {
	n := len(regs)
	if n < 2 || (n&(n-1)) != 0 {
		return 0
	}
	p := uint8(bits.TrailingZeros(uint(n)))
	hist := BuildRhoHist(regs)
	return EstimateHLLCardinalityFromHist(&hist, p)
}

// foldHLLRegistersInto folds high-precision HLL registers into a lower-precision register slice
// in place, bijectively matching direct insertion at the lower precision (PRIM-10).
func foldHLLRegistersInto(low, high []byte, droppedBits uint8) {
	suffixMask := (1 << droppedBits) - 1
	for index, rank := range high {
		if rank == 0 {
			continue
		}
		suffix := index & suffixMask
		var lowRank uint8
		if suffix == 0 {
			lowRank = droppedBits + rank
		} else {
			// bits.Len(uint(suffix)) - 1 == floor(log2(suffix)) == Rust suffix.ilog2()
			lowRank = droppedBits - uint8(bits.Len(uint(suffix))-1)
		}
		dstIdx := index >> droppedBits
		if lowRank > low[dstIdx] {
			low[dstIdx] = lowRank
		}
	}
}

// FoldHLLRegisters folds src HLL registers (len == 2^srcP) down to precision dstP (dstP <= srcP).
func FoldHLLRegisters(src []byte, dstP uint8) ([]byte, error) {
	n := len(src)
	if n < 2 || (n&(n-1)) != 0 {
		return nil, fmt.Errorf("invalid HLL registers length %d: must be power of two >= 2", n)
	}
	srcP := uint8(bits.TrailingZeros(uint(n)))
	if srcP > 30 {
		return nil, fmt.Errorf("invalid source HLL precision %d", srcP)
	}
	if dstP < 1 || dstP > srcP {
		return nil, fmt.Errorf("invalid target HLL precision %d for source precision %d", dstP, srcP)
	}
	maxRho := (64 - srcP) + 1
	for i, r := range src {
		if r > maxRho {
			return nil, fmt.Errorf("HLL register[%d] = %d exceeds max rho %d for precision %d", i, r, maxRho, srcP)
		}
	}
	if dstP == srcP {
		out := make([]byte, n)
		copy(out, src)
		return out, nil
	}
	out := make([]byte, 1<<dstP)
	foldHLLRegistersInto(out, src, srcP-dstP)
	return out, nil
}

// totalCmpF64 implements IEEE-754 totalOrder comparison matching Rust's f64::total_cmp.
func totalCmpF64(a, b float64) int {
	ia := int64(math.Float64bits(a))
	ib := int64(math.Float64bits(b))
	if ia < 0 {
		ia ^= 0x7fffffffffffffff
	}
	if ib < 0 {
		ib ^= 0x7fffffffffffffff
	}
	if ia < ib {
		return -1
	}
	if ia > ib {
		return 1
	}
	return 0
}
