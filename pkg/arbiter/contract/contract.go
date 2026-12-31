// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package contract defines declarative Arbiter rule contracts (SIEM & UEBA)
// and static validation checks for contracts and Platypus scripts.
package contract

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/state"
	"gopkg.in/yaml.v2"
)

const (
	millisPerDay = int64(24 * time.Hour / time.Millisecond)
	// MaxDurationMS bounds parsed contract durations to 100 years so timestamp
	// arithmetic (now + ttl) can never overflow int64 milliseconds.
	MaxDurationMS = 100 * 365 * millisPerDay
)

// BoolPtr returns a pointer to v.
func BoolPtr(v bool) *bool { return &v }

// Float64Ptr returns a pointer to v.
func Float64Ptr(v float64) *float64 { return &v }

// IntPtr returns a pointer to v.
func IntPtr(v int) *int { return &v }

// Contract is the declarative specification for an Arbiter detection or judgment rule.
type Contract struct {
	ID         string                `json:"id" yaml:"id"`
	Version    uint64                `json:"version" yaml:"version"`
	StateEpoch uint64                `json:"state_epoch" yaml:"state_epoch"`
	Execution  ExecutionSpec         `json:"execution" yaml:"execution"`
	State      StateSpec             `json:"state,omitempty" yaml:"state,omitempty"`
	Windows    map[string]WindowSpec `json:"windows,omitempty" yaml:"windows,omitempty"`
	Models     map[string]ModelSpec  `json:"models,omitempty" yaml:"models,omitempty"`
	Drifts     map[string]DriftSpec  `json:"drifts,omitempty" yaml:"drifts,omitempty"`
	Outputs    OutputSpec            `json:"outputs,omitempty" yaml:"outputs,omitempty"`
}

// ExecutionSpec describes how and under which execution profile a rule runs.
type ExecutionSpec struct {
	Profile         execctx.ExecutionProfile `json:"profile" yaml:"profile"`
	Trigger         string                   `json:"trigger,omitempty" yaml:"trigger,omitempty"`
	Interval        string                   `json:"interval,omitempty" yaml:"interval,omitempty"`
	AllowedLateness string                   `json:"allowed_lateness,omitempty" yaml:"allowed_lateness,omitempty"`
}

// StateSpec configures persistent key-value state budgets and TTL behavior.
type StateSpec struct {
	TTL      string `json:"ttl,omitempty" yaml:"ttl,omitempty"`
	TTLMode  string `json:"ttl_mode,omitempty" yaml:"ttl_mode,omitempty"`
	MaxKeys  int    `json:"max_keys,omitempty" yaml:"max_keys,omitempty"`
	MaxBytes int64  `json:"max_bytes,omitempty" yaml:"max_bytes,omitempty"`
	Writable *bool  `json:"writable,omitempty" yaml:"writable,omitempty"`
}

// WindowSpec configures a bounded sliding window aggregation ("sum" or "exact_distinct").
type WindowSpec struct {
	Type       string `json:"type" yaml:"type"`
	Duration   string `json:"duration" yaml:"duration"`
	Resolution string `json:"resolution,omitempty" yaml:"resolution,omitempty"`
	MaxMembers int    `json:"max_members,omitempty" yaml:"max_members,omitempty"`
	DedupBy    string `json:"dedup_by,omitempty" yaml:"dedup_by,omitempty"`
	GroupBy    string `json:"group_by,omitempty" yaml:"group_by,omitempty"`
}

// ModelSpec configures a behavioral baseline model (e.g. UEBA entity profile).
type ModelSpec struct {
	Entity       string                 `json:"entity" yaml:"entity"`
	StrictSchema bool                   `json:"strict_schema,omitempty" yaml:"strict_schema,omitempty"`
	Fallback     *FallbackSpec          `json:"fallback,omitempty" yaml:"fallback,omitempty"`
	Features     map[string]FeatureSpec `json:"features,omitempty" yaml:"features,omitempty"`
	Gate         *GateSpec              `json:"gate,omitempty" yaml:"gate,omitempty"`
}

// FallbackSpec configures cold-start fallback hierarchy (e.g. entity -> peer group -> tenant).
type FallbackSpec struct {
	PeerGroup            string   `json:"peer_group,omitempty" yaml:"peer_group,omitempty"`
	TenantBaseline       bool     `json:"tenant_baseline,omitempty" yaml:"tenant_baseline,omitempty"`
	MinEntitySamples     uint64   `json:"min_entity_samples,omitempty" yaml:"min_entity_samples,omitempty"`
	MinPeerSamples       uint64   `json:"min_peer_samples,omitempty" yaml:"min_peer_samples,omitempty"`
	Order                []string `json:"order,omitempty" yaml:"order,omitempty"`
	ShrinkageK           float64  `json:"shrinkage_k,omitempty" yaml:"shrinkage_k,omitempty"`
	PeerBlendWeight      float64  `json:"peer_blend_weight,omitempty" yaml:"peer_blend_weight,omitempty"`
	Mode                 string   `json:"mode,omitempty" yaml:"mode,omitempty"`
	ExcludeCurrentEntity bool     `json:"exclude_current_entity,omitempty" yaml:"exclude_current_entity,omitempty"`
}

// FeatureSpec configures an individual feature estimator within a model.
type FeatureSpec struct {
	Type              string   `json:"type" yaml:"type"`
	Field             string   `json:"field,omitempty" yaml:"field,omitempty"`
	Direction         string   `json:"direction,omitempty" yaml:"direction,omitempty"`
	Weight            *float64 `json:"weight,omitempty" yaml:"weight,omitempty"`
	HalfLife          string   `json:"half_life,omitempty" yaml:"half_life,omitempty"`
	HalfLifeSecs      *float64 `json:"half_life_secs,omitempty" yaml:"half_life_secs,omitempty"`
	DecayHalfLifeSecs *float64 `json:"decay_half_life_secs,omitempty" yaml:"decay_half_life_secs,omitempty"`
	MinSamples        uint64   `json:"min_samples,omitempty" yaml:"min_samples,omitempty"`
	GateBehavior      string   `json:"gate_behavior,omitempty" yaml:"gate_behavior,omitempty"`
	MaxCategories     int      `json:"max_categories,omitempty" yaml:"max_categories,omitempty"`
	MaxEntries        int      `json:"max_entries,omitempty" yaml:"max_entries,omitempty"`
	MaxContexts       *int     `json:"max_contexts,omitempty" yaml:"max_contexts,omitempty"`
	MaxCentroids      *int     `json:"max_centroids,omitempty" yaml:"max_centroids,omitempty"`
	Buckets           int      `json:"buckets,omitempty" yaml:"buckets,omitempty"`
	NumBuckets        int      `json:"num_buckets,omitempty" yaml:"num_buckets,omitempty"`
	BucketSecs        uint64   `json:"bucket_secs,omitempty" yaml:"bucket_secs,omitempty"`
	Duration          string   `json:"duration,omitempty" yaml:"duration,omitempty"`
	Resolution        string   `json:"resolution,omitempty" yaml:"resolution,omitempty"`
	Exact             int      `json:"exact,omitempty" yaml:"exact,omitempty"`
	ExactThreshold    int      `json:"exact_threshold,omitempty" yaml:"exact_threshold,omitempty"`
	P                 uint8    `json:"p,omitempty" yaml:"p,omitempty"`
	Precision         uint8    `json:"precision,omitempty" yaml:"precision,omitempty"`
	Cycle             string   `json:"cycle,omitempty" yaml:"cycle,omitempty"`
	Timezone          string   `json:"timezone,omitempty" yaml:"timezone,omitempty"`
	TzOffsetMins      *int32   `json:"tz_offset_mins,omitempty" yaml:"tz_offset_mins,omitempty"`
	ClampSigma        float64  `json:"clamp_sigma,omitempty" yaml:"clamp_sigma,omitempty"`
	DriftK            float64  `json:"drift_k,omitempty" yaml:"drift_k,omitempty"`
	ThresholdH        float64  `json:"threshold_h,omitempty" yaml:"threshold_h,omitempty"`
	PriorAlpha        float64  `json:"prior_alpha,omitempty" yaml:"prior_alpha,omitempty"`
	PriorBeta         float64  `json:"prior_beta,omitempty" yaml:"prior_beta,omitempty"`
	SubkeyTTL         string   `json:"subkey_ttl,omitempty" yaml:"subkey_ttl,omitempty"`
}

// GateSpec configures anti-poisoning update gating for baseline writes.
type GateSpec struct {
	Mode            string   `json:"mode,omitempty" yaml:"mode,omitempty"`
	AllowUpdate     *bool    `json:"allow_update,omitempty" yaml:"allow_update,omitempty"`
	MaxAnomalyScore *float64 `json:"max_anomaly_score,omitempty" yaml:"max_anomaly_score,omitempty"`
	ColdBypass      bool     `json:"cold_bypass,omitempty" yaml:"cold_bypass,omitempty"`
	SkipOnAlert     bool     `json:"skip_on_alert,omitempty" yaml:"skip_on_alert,omitempty"`
	MinInterval     string   `json:"min_interval,omitempty" yaml:"min_interval,omitempty"`
	QuarantineTTL   string   `json:"quarantine_ttl,omitempty" yaml:"quarantine_ttl,omitempty"`
}

// DriftSpec configures distribution drift detection between two cohorts or windows.
type DriftSpec struct {
	Model      string   `json:"model" yaml:"model"`
	Left       string   `json:"left" yaml:"left"`
	Right      string   `json:"right" yaml:"right"`
	Features   []string `json:"features,omitempty" yaml:"features,omitempty"`
	MinSamples uint64   `json:"min_samples,omitempty" yaml:"min_samples,omitempty"`
}

// OutputSpec configures declared rule outputs such as correlated signals.
type OutputSpec struct {
	Signals map[string]SignalSpec `json:"signals,omitempty" yaml:"signals,omitempty"`
}

// SignalSpec configures an emitted signal with cooldown and hop limits to prevent loops.
type SignalSpec struct {
	Cooldown string `json:"cooldown,omitempty" yaml:"cooldown,omitempty"`
	Stage    uint8  `json:"stage,omitempty" yaml:"stage,omitempty"`
	MaxHops  uint8  `json:"max_hops,omitempty" yaml:"max_hops,omitempty"`
}

// ParseYAML parses a YAML-encoded Contract strictly, rejecting unknown fields.
func ParseYAML(data []byte) (*Contract, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("empty yaml contract")
	}
	var c Contract
	if err := yaml.UnmarshalStrict(data, &c); err != nil {
		return nil, fmt.Errorf("parse yaml contract: %w", err)
	}
	return &c, nil
}

// ParseJSON parses a JSON-encoded Contract strictly, rejecting unknown fields
// and trailing tokens.
func ParseJSON(data []byte) (*Contract, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("empty json contract")
	}
	var c Contract
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse json contract: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, errors.New("parse json contract: unexpected trailing tokens")
		}
		return nil, fmt.Errorf("parse json contract: unexpected trailing tokens: %w", err)
	}
	return &c, nil
}

// ParseTTLMode strictly validates and normalizes a TTL mode string.
// Empty input returns ("", nil). Accepted non-empty modes (case-insensitive) are
// "none", "fixed", and "sliding". Any other value (including "absolute") fails.
func ParseTTLMode(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	switch trimmed {
	case "", "none", "fixed", "sliding":
		return trimmed, nil
	default:
		return "", fmt.Errorf("unsupported ttl_mode %q (expected sliding|fixed|none)", raw)
	}
}

// CeilDiv computes ceil(a / b) safely without int64 overflow for positive a, b.
func CeilDiv(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	return 1 + (a-1)/b
}

// ParseDurationMS parses a duration string into milliseconds.
// It supports all standard Go duration units (ns, us/µs, ms, s, m, h) as well as
// a leading day suffix `d` (e.g., "24h", "7d", "90d", "1d12h", "5m", "1h").
// Durations exceeding +/- MaxDurationMS (100 years) are rejected.
func ParseDurationMS(s string) (int64, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return 0, errors.New("empty duration")
	}

	if !strings.ContainsRune(raw, 'd') {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q: %w", s, err)
		}
		ms := d.Milliseconds()
		if ms > MaxDurationMS || ms < -MaxDurationMS {
			return 0, fmt.Errorf("duration %q exceeds maximum allowed duration (100y)", s)
		}
		return ms, nil
	}

	neg := false
	body := raw
	if body[0] == '-' || body[0] == '+' {
		neg = body[0] == '-'
		body = body[1:]
	}
	if body == "" {
		return 0, fmt.Errorf("invalid duration %q", s)
	}

	idx := strings.IndexByte(body, 'd')
	if idx <= 0 {
		return 0, fmt.Errorf("invalid duration %q: missing day value", s)
	}
	dayPart := body[:idx]
	rest := body[idx+1:]

	dayMS, err := parseDayPartMS(dayPart)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", s, err)
	}

	var restMS int64
	if rest != "" {
		if rest[0] == '+' || rest[0] == '-' || strings.ContainsRune(rest, 'd') {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		d, err := time.ParseDuration(rest)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q: %w", s, err)
		}
		restMS = d.Milliseconds()
		if restMS < 0 || restMS > MaxDurationMS {
			return 0, fmt.Errorf("duration %q exceeds maximum allowed duration (100y)", s)
		}
	}

	if dayMS > MaxDurationMS-restMS {
		return 0, fmt.Errorf("duration %q exceeds maximum allowed duration (100y)", s)
	}
	total := dayMS + restMS
	if neg {
		total = -total
	}
	return total, nil
}

func parseDayPartMS(dayPart string) (int64, error) {
	if dayPart == "." {
		return 0, errors.New("invalid day number")
	}
	dots := 0
	for i := 0; i < len(dayPart); i++ {
		c := dayPart[i]
		if c == '.' {
			dots++
			if dots > 1 {
				return 0, errors.New("invalid day number")
			}
		} else if c < '0' || c > '9' {
			return 0, errors.New("invalid day number")
		}
	}

	maxDays := MaxDurationMS / millisPerDay
	if dots == 0 {
		days, err := strconv.ParseInt(dayPart, 10, 64)
		if err != nil {
			return 0, err
		}
		if days < 0 || days > maxDays {
			return 0, errors.New("day duration exceeds maximum allowed duration (100y)")
		}
		return days * millisPerDay, nil
	}

	daysF, err := strconv.ParseFloat(dayPart, 64)
	if err != nil || math.IsNaN(daysF) || math.IsInf(daysF, 0) || daysF < 0 {
		return 0, errors.New("invalid day number")
	}
	msF := math.Round(daysF * float64(millisPerDay))
	if msF >= 0x1p63 || msF > float64(MaxDurationMS) {
		return 0, errors.New("day duration exceeds maximum allowed duration (100y)")
	}
	return int64(msF), nil
}

// Digest returns a deterministic SHA-256 hex digest of the contract, or "" if nil.
func (c *Contract) Digest() string {
	if c == nil {
		return ""
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ShrinkQuota returns the element-wise minimum of ceiling and req for positive
// bounds in req. Zero or negative bounds in req leave ceiling unchanged so a
// user or tenant config can only shrink limits, never expand them.
func ShrinkQuota(ceiling, req state.QuotaConfig) state.QuotaConfig {
	if req.MaxKeyBytes > 0 && (ceiling.MaxKeyBytes <= 0 || req.MaxKeyBytes < ceiling.MaxKeyBytes) {
		ceiling.MaxKeyBytes = req.MaxKeyBytes
	}
	if req.MaxValueBytes > 0 && (ceiling.MaxValueBytes <= 0 || req.MaxValueBytes < ceiling.MaxValueBytes) {
		ceiling.MaxValueBytes = req.MaxValueBytes
	}
	if req.MaxKeysPerPartition > 0 && (ceiling.MaxKeysPerPartition <= 0 || req.MaxKeysPerPartition < ceiling.MaxKeysPerPartition) {
		ceiling.MaxKeysPerPartition = req.MaxKeysPerPartition
	}
	if req.MaxBytesPerPartition > 0 && (ceiling.MaxBytesPerPartition <= 0 || req.MaxBytesPerPartition < ceiling.MaxBytesPerPartition) {
		ceiling.MaxBytesPerPartition = req.MaxBytesPerPartition
	}
	return ceiling
}

// ClampQuota returns the effective quota clamped below store and optional
// tenant ceilings. User contracts can only shrink quota limits, never expand them.
func ClampQuota(store state.QuotaConfig, tenant *state.QuotaConfig, c *Contract) state.QuotaConfig {
	def := state.DefaultQuotaConfig()
	q := store
	if q.MaxKeyBytes <= 0 {
		q.MaxKeyBytes = def.MaxKeyBytes
	}
	if q.MaxValueBytes <= 0 {
		q.MaxValueBytes = def.MaxValueBytes
	}
	if q.MaxKeysPerPartition <= 0 {
		q.MaxKeysPerPartition = def.MaxKeysPerPartition
	}
	if q.MaxBytesPerPartition <= 0 {
		q.MaxBytesPerPartition = def.MaxBytesPerPartition
	}
	if tenant != nil {
		q = ShrinkQuota(q, *tenant)
	}
	if c != nil {
		q = ShrinkQuota(q, state.QuotaConfig{
			MaxKeysPerPartition:  c.State.MaxKeys,
			MaxBytesPerPartition: c.State.MaxBytes,
		})
	}
	return q
}
