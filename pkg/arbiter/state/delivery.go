// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package state

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// DeliveryStatus represents the durable delivery lifecycle state of a DeliveryItem.
type DeliveryStatus string

const (
	DeliveryPending   DeliveryStatus = "PENDING"
	DeliverySending   DeliveryStatus = "SENDING"
	DeliveryRetry     DeliveryStatus = "RETRY"
	DeliveryDelivered DeliveryStatus = "DELIVERED"
	DeliveryDead      DeliveryStatus = "DEAD"
)

const (
	// DefaultMaxOutboxItemBytes caps individual outbox items and coalesced callback payloads (2 MiB),
	// independent from KV state_put MaxValueBytes (64 KiB).
	DefaultMaxOutboxItemBytes = 2 * 1024 * 1024

	DeliveryKindCallback = "callback"
	DeliveryKindSignal   = "signal"

	maxDeliveryErrorBytes = 4096
)

var (
	ErrDeliveryNotFound      = errors.New("arbiter state: delivery not found")
	ErrDeliveryClaimConflict = errors.New("arbiter state: delivery already claimed")
	ErrDeliveryInvalidState  = errors.New("arbiter state: invalid delivery state transition")
)

// ParseDeliveryStatus parses and validates a DeliveryStatus string.
func ParseDeliveryStatus(raw string) (DeliveryStatus, error) {
	switch DeliveryStatus(strings.ToUpper(strings.TrimSpace(raw))) {
	case DeliveryPending:
		return DeliveryPending, nil
	case DeliverySending:
		return DeliverySending, nil
	case DeliveryRetry:
		return DeliveryRetry, nil
	case DeliveryDelivered:
		return DeliveryDelivered, nil
	case DeliveryDead:
		return DeliveryDead, nil
	default:
		return "", fmt.Errorf("%w: unsupported delivery status %q", ErrInvalidArgument, raw)
	}
}

// IsActive reports whether the delivery still requires completion (PENDING, SENDING, or RETRY)
// and must be protected from 24h execution/dedup receipt eviction.
func (s DeliveryStatus) IsActive() bool {
	return s == DeliveryPending || s == DeliverySending || s == DeliveryRetry
}

// DeliveryRef uniquely addresses a durable outbox delivery item inside a partition.
type DeliveryRef struct {
	Partition   PartitionKey `json:"partition"`
	ExecutionID string       `json:"execution_id"`
	DeliveryID  string       `json:"delivery_id"`
	Mode        string       `json:"mode"`
	Version     int          `json:"version"`
}

// DeliveryItem stores the durable, idempotent state of a coalesced callback or signal delivery.
type DeliveryItem struct {
	DeliveryID     string         `json:"delivery_id"`
	ExecutionID    string         `json:"execution_id"`
	Kind           string         `json:"kind"` // "callback" | "signal"
	Status         DeliveryStatus `json:"status"`
	Payload        []byte         `json:"payload,omitempty"`
	OrdinalStart   int            `json:"ordinal_start"`
	OrdinalEnd     int            `json:"ordinal_end"`
	AttemptCount   int            `json:"attempt_count"`
	Owner          string         `json:"owner,omitempty"`
	ClaimToken     string         `json:"claim_token,omitempty"`
	ClaimExpiresMS int64          `json:"claim_expires_ms,omitempty"`
	NextAttemptMS  int64          `json:"next_attempt_ms,omitempty"`
	LastError      string         `json:"last_error,omitempty"`
	DeliveredAtMS  int64          `json:"delivered_at_ms,omitempty"`
	CreatedAtMS    int64          `json:"created_at_ms"`
	UpdatedAtMS    int64          `json:"updated_at_ms"`
}

// Clone returns a deep copy of DeliveryItem.
func (d DeliveryItem) Clone() DeliveryItem {
	cp := d
	if d.Payload != nil {
		cp.Payload = make([]byte, len(d.Payload))
		copy(cp.Payload, d.Payload)
	}
	return cp
}

// DeliveryClaim represents an exclusive lease-like claim on a DeliveryItem for outbound delivery.
type DeliveryClaim struct {
	Ref         DeliveryRef  `json:"ref"`
	Item        DeliveryItem `json:"item"`
	ClaimToken  string       `json:"claim_token"`
	Owner       string       `json:"owner"`
	ExpiresAtMS int64        `json:"expires_at_ms"`
}

// Clone returns a deep copy of DeliveryClaim.
func (c *DeliveryClaim) Clone() *DeliveryClaim {
	if c == nil {
		return nil
	}
	cp := *c
	cp.Item = c.Item.Clone()
	return &cp
}

// DeliveryStore manages Option C durable callback/signal outbox delivery lifecycles
// within the partition's single-slot Redis Hash Tag (or in-memory partition).
type DeliveryStore interface {
	// LookupExecution resolves executionID or dedupKey -> canonical execution receipt + live DeliveryItems.
	// Returns (nil, nil) when neither executionID nor dedupKey has a live committed receipt.
	LookupExecution(ctx context.Context, key PartitionKey, executionID, dedupKey string) (*ExecutionReceipt, error)
	ClaimDelivery(ctx context.Context, ref DeliveryRef, owner string, ttl time.Duration) (*DeliveryClaim, error)
	AckDelivery(ctx context.Context, claim *DeliveryClaim) error
	RetryDelivery(ctx context.Context, claim *DeliveryClaim, nextAttemptMS int64, reason string) error
	DeadLetterDelivery(ctx context.Context, claim *DeliveryClaim, reason string) error
	// ListDueDeliveries returns due PENDING, RETRY, or claim-expired SENDING deliveries (bounded by limit).
	ListDueDeliveries(ctx context.Context, key PartitionKey, nowMS int64, limit int) ([]DeliveryRef, error)
}

func deterministicCallbackDeliveryID(part PartitionKey, executionID string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(part.HashTag()))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(executionID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(DeliveryKindCallback))
	sum := h.Sum(nil)
	return "dlv_" + hex.EncodeToString(sum[:16])
}

func outboxItemToJSONElement(item OutboxItem) (string, error) {
	trimmed := bytes.TrimSpace(item.Payload)
	if len(trimmed) > 0 && json.Valid(trimmed) {
		var compact bytes.Buffer
		if err := json.Compact(&compact, trimmed); err == nil {
			return compact.String(), nil
		}
	}
	wrapper := struct {
		OutputID string `json:"output_id"`
		Kind     string `json:"kind"`
		Ordinal  int    `json:"ordinal"`
		RawB64   string `json:"payload_base64,omitempty"`
	}{
		OutputID: item.OutputID,
		Kind:     item.Kind,
		Ordinal:  item.Ordinal,
	}
	if len(item.Payload) > 0 {
		wrapper.RawB64 = base64.StdEncoding.EncodeToString(item.Payload)
	}
	encoded, err := json.Marshal(wrapper)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func buildCoalescedCallbackPayload(items []OutboxItem) ([]byte, int, int, error) {
	if len(items) == 0 {
		return []byte(`{"results":[]}`), 0, 0, nil
	}
	var b strings.Builder
	b.WriteString(`{"results":[`)
	ordStart := items[0].Ordinal
	ordEnd := items[0].Ordinal
	for i, it := range items {
		if it.Ordinal < ordStart {
			ordStart = it.Ordinal
		}
		if it.Ordinal > ordEnd {
			ordEnd = it.Ordinal
		}
		elem, err := outboxItemToJSONElement(it)
		if err != nil {
			return nil, 0, 0, err
		}
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(elem)
	}
	b.WriteString(`]}`)
	return []byte(b.String()), ordStart, ordEnd, nil
}

func truncateDeliveryError(reason string) string {
	if len(reason) <= maxDeliveryErrorBytes {
		return reason
	}
	// Cut at UTF-8 rune boundary.
	cut := maxDeliveryErrorBytes
	for cut > 0 && !utf8.RuneStart(reason[cut]) {
		cut--
	}
	return reason[:cut]
}

func validateDeliveryClaim(claim *DeliveryClaim) error {
	if claim == nil {
		return fmt.Errorf("%w: nil delivery claim", ErrInvalidArgument)
	}
	if claim.Ref.DeliveryID == "" {
		return fmt.Errorf("%w: delivery_id must not be empty", ErrInvalidArgument)
	}
	if claim.Owner == "" || claim.ClaimToken == "" {
		return fmt.Errorf("%w: claim owner and token must not be empty", ErrInvalidArgument)
	}
	if err := validateUTF8Identity("delivery_id", claim.Ref.DeliveryID); err != nil {
		return err
	}
	if err := validateUTF8Identity("owner", claim.Owner); err != nil {
		return err
	}
	if err := validateUTF8Identity("claim_token", claim.ClaimToken); err != nil {
		return err
	}
	return nil
}
