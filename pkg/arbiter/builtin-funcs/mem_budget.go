// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"sync/atomic"

	"github.com/GuanceCloud/platypus/pkg/vm"
)

// MemBudget tracks cumulative host-builtin byte allocations for a single
// Arbiter VM execution without adding accounting overhead to platypus/pkg/vm.
type MemBudget struct {
	limit int64
	used  atomic.Int64
}

// NewMemBudget returns a per-execution byte budget capped at limit bytes.
// Non-positive limits disable accounting.
func NewMemBudget(limit int64) *MemBudget {
	return &MemBudget{limit: limit}
}

// Charge reserves n bytes against b, returning vm.ErrMemoryLimitExceeded if
// the cumulative total would exceed the configured limit.
func (b *MemBudget) Charge(n int64) error {
	if b == nil || b.limit <= 0 || n <= 0 {
		return nil
	}
	for {
		cur := b.used.Load()
		if n > b.limit-cur {
			return vm.ErrMemoryLimitExceeded
		}
		if b.used.CompareAndSwap(cur, cur+n) {
			return nil
		}
	}
}

// Used returns the cumulative bytes charged against b.
func (b *MemBudget) Used() int64 {
	if b == nil {
		return 0
	}
	return b.used.Load()
}

func chargeVMMemory(v *vm.VM, n int64) error {
	if v == nil || n <= 0 {
		return nil
	}
	pv, ok := v.PrivateV2(PMemBudget)
	if !ok || pv == nil {
		return nil
	}
	b, ok := pv.(*MemBudget)
	if !ok || b == nil {
		return nil
	}
	return b.Charge(n)
}
