// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package state

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
)

// MockRedisClient is a thread-safe, in-process RedisClient implementation for running
// RedisStore end-to-end without an external Redis server.
//
// It strictly enforces Redis Cluster single-slot hash tag validation across ALL KEYS
// in every Eval call and deterministically executes the exact semantics of Arbiter's
// exported Lua scripts (including simulated Redis server TIME via injectable Clock).
type MockRedisClient struct {
	mu        sync.Mutex
	clock     execctx.Clock
	hashes    map[string]map[string]string
	zsets     map[string]map[string]int64
	pttls     map[string]int64
	evalCount int64
}

var _ RedisClient = (*MockRedisClient)(nil)

// MockRedisOption configures a MockRedisClient.
type MockRedisOption func(*MockRedisClient)

// WithMockClock attaches an execctx.Clock used to simulate Redis server TIME.
func WithMockClock(clock execctx.Clock) MockRedisOption {
	return func(m *MockRedisClient) {
		m.clock = clock
	}
}

// NewMockRedisClient creates an empty in-process MockRedisClient.
func NewMockRedisClient(opts ...MockRedisOption) *MockRedisClient {
	m := &MockRedisClient{
		hashes: make(map[string]map[string]string),
		zsets:  make(map[string]map[string]int64),
		pttls:  make(map[string]int64),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

// SetClock attaches or updates the Clock used to simulate Redis server TIME.
func (m *MockRedisClient) SetClock(clock execctx.Clock) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clock = clock
}

func (m *MockRedisClient) serverNowMSLocked() int64 {
	if m.clock != nil {
		return m.clock.Now().UnixMilli()
	}
	return time.Now().UnixMilli()
}

// FlushAll wipes all Redis keys, simulating a Redis server restart or volatile state loss.
func (m *MockRedisClient) FlushAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hashes = make(map[string]map[string]string)
	m.zsets = make(map[string]map[string]int64)
	m.pttls = make(map[string]int64)
}

// DeleteKey removes a single key from the mock store (useful for testing defensive reconciliation).
func (m *MockRedisClient) DeleteKey(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.hashes, key)
	delete(m.zsets, key)
	delete(m.pttls, key)
}

// HashLen returns the current number of fields stored in a Redis Hash key (test inspection helper).
func (m *MockRedisClient) HashLen(key string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.hashes[key])
}

// ZCard returns the current number of members stored in a Redis ZSET key (test inspection helper).
func (m *MockRedisClient) ZCard(key string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.zsets[key])
}

// EvalCount returns the total number of Eval invocations executed.
func (m *MockRedisClient) EvalCount() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.evalCount
}

// KeyPTTL returns the recorded PEXPIRE duration (ms) for key, or -1 if persistent / unset.
func (m *MockRedisClient) KeyPTTL(key string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.pttls[key]; ok {
		return v
	}
	return -1
}

// Eval validates Redis Cluster Hash Tag slot alignment across all keys and executes script.
func (m *MockRedisClient) Eval(ctx context.Context, script string, keys []string, args ...any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("CROSSSLOT script requires at least one key with a hash tag")
	}

	tag, ok := ExtractRedisHashTag(keys[0])
	if !ok {
		return nil, fmt.Errorf("CROSSSLOT key %q is missing a valid Redis Cluster {hash_tag}", keys[0])
	}
	for i := 1; i < len(keys); i++ {
		otherTag, ok := ExtractRedisHashTag(keys[i])
		if !ok {
			return nil, fmt.Errorf("CROSSSLOT key %q is missing a valid Redis Cluster {hash_tag}", keys[i])
		}
		if otherTag != tag {
			return nil, fmt.Errorf("CROSSSLOT Keys in request don't hash to the same slot: {%s} vs {%s}", tag, otherTag)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.evalCount++

	switch script {
	case LuaAcquireLease:
		return m.evalAcquireLeaseLocked(keys, args)
	case LuaRenewLease:
		return m.evalRenewLeaseLocked(keys, args)
	case LuaReleaseLease:
		return m.evalReleaseLeaseLocked(keys, args)
	case LuaGetLifecycleState:
		return m.evalGetLifecycleStateLocked(keys)
	case LuaSetLifecycleState:
		return m.evalSetLifecycleStateLocked(keys, args)
	case LuaCheckExecution:
		return m.evalCheckExecutionLocked(keys, args)
	case LuaGetState:
		return m.evalGetStateLocked(keys, args)
	case LuaMGetState:
		return m.evalMGetStateLocked(keys, args)
	case LuaAtomicCommit:
		return m.evalAtomicCommitLocked(keys, args)
	case LuaExportPartition:
		return m.evalExportPartitionLocked(keys, args)
	case LuaImportPartition:
		return m.evalImportPartitionLocked(keys, args)
	case LuaLookupExecution:
		return m.evalLookupExecutionLocked(keys, args)
	case LuaClaimDelivery:
		return m.evalClaimDeliveryLocked(keys, args)
	case LuaAckDelivery:
		return m.evalAckDeliveryLocked(keys, args)
	case LuaRetryDelivery:
		return m.evalRetryDeliveryLocked(keys, args)
	case LuaDeadLetterDelivery:
		return m.evalDeadLetterDeliveryLocked(keys, args)
	case LuaListDueDeliveries:
		return m.evalListDueDeliveriesLocked(keys, args)
	default:
		return nil, fmt.Errorf("mock redis: unsupported Lua script")
	}
}

func (m *MockRedisClient) hashLocked(key string) map[string]string {
	h, ok := m.hashes[key]
	if !ok {
		h = make(map[string]string)
		m.hashes[key] = h
	}
	return h
}

func (m *MockRedisClient) zsetLocked(key string) map[string]int64 {
	z, ok := m.zsets[key]
	if !ok {
		z = make(map[string]int64)
		m.zsets[key] = z
	}
	return z
}

func (m *MockRedisClient) evalGetLifecycleStateLocked(keys []string) (any, error) {
	if len(keys) < 1 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	meta := m.hashes[keys[0]]
	st := "UNINITIALIZED"
	gen := "0"
	if meta != nil {
		if v := meta["lifecycle_state"]; v != "" {
			st = v
		}
		if g := meta["recovery_generation"]; g != "" {
			gen = g
		}
	}
	return []any{st, gen}, nil
}

func (m *MockRedisClient) evalSetLifecycleStateLocked(keys []string, args []any) (any, error) {
	if len(keys) < 1 || len(args) < 1 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	st := toString(args[0])
	if st == "" {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	var reqGen uint64
	if len(args) >= 2 && toString(args[1]) != "" {
		var err error
		reqGen, err = toUint64(args[1])
		if err != nil {
			return []any{"ERR_INVALID_ARG"}, nil
		}
	}
	meta := m.hashLocked(keys[0])
	meta["lifecycle_state"] = st
	curGen, _ := strconv.ParseUint(meta["recovery_generation"], 10, 64)
	if reqGen > curGen {
		meta["recovery_generation"] = strconv.FormatUint(reqGen, 10)
	}
	return []any{"OK"}, nil
}

func (m *MockRedisClient) evalAcquireLeaseLocked(keys []string, args []any) (any, error) {
	if len(keys) < 1 || len(args) < 2 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	owner := toString(args[0])
	ttlMS, err1 := toInt64(args[1])
	serverNowMS := m.serverNowMSLocked()
	if owner == "" || err1 != nil || ttlMS <= 0 || serverNowMS < 0 || serverNowMS > maxSafeLuaInt || ttlMS > maxSafeLuaInt {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	nextExp, ok := checkedAddSafeLuaNonNeg(serverNowMS, ttlMS)
	if !ok {
		return []any{"ERR_INVALID_TIMESTAMP"}, nil
	}

	meta := m.hashLocked(keys[0])
	curOwner := meta["owner"]
	curExp, _ := strconv.ParseInt(meta["expires_at_ms"], 10, 64)
	curFence, _ := strconv.ParseUint(meta["fence_token"], 10, 64)
	curWM, _ := strconv.ParseInt(meta["watermark_ms"], 10, 64)
	curCursor := meta["cursor"]
	curGen, _ := strconv.ParseUint(meta["recovery_generation"], 10, 64)

	if curOwner != "" && serverNowMS < curExp {
		return []any{"ERR_FENCED"}, nil
	}
	if curFence >= maxSafeLuaUint {
		return []any{"ERR_OVERFLOW"}, nil
	}

	nextFence := curFence + 1
	meta["fence_token"] = strconv.FormatUint(nextFence, 10)
	meta["recovery_generation"] = strconv.FormatUint(curGen, 10)
	meta["owner"] = owner
	meta["expires_at_ms"] = strconv.FormatInt(nextExp, 10)
	meta["watermark_ms"] = strconv.FormatInt(curWM, 10)
	meta["cursor"] = curCursor

	return []any{
		"OK",
		strconv.FormatUint(nextFence, 10),
		strconv.FormatInt(nextExp, 10),
		strconv.FormatInt(curWM, 10),
		curCursor,
		strconv.FormatUint(curGen, 10),
	}, nil
}

func (m *MockRedisClient) evalRenewLeaseLocked(keys []string, args []any) (any, error) {
	if len(keys) < 1 || len(args) < 3 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	owner := toString(args[0])
	fence, err1 := toUint64(args[1])
	ttlMS, err2 := toInt64(args[2])
	serverNowMS := m.serverNowMSLocked()
	var reqGen uint64
	if len(args) >= 4 && toString(args[3]) != "" {
		var err3 error
		reqGen, err3 = toUint64(args[3])
		if err3 != nil {
			return []any{"ERR_INVALID_ARG"}, nil
		}
	}
	if owner == "" || err1 != nil || err2 != nil || ttlMS <= 0 || serverNowMS < 0 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	candExp, ok := checkedAddSafeLuaNonNeg(serverNowMS, ttlMS)
	if !ok {
		return []any{"ERR_INVALID_TIMESTAMP"}, nil
	}

	meta := m.hashLocked(keys[0])
	curOwner := meta["owner"]
	curExp, _ := strconv.ParseInt(meta["expires_at_ms"], 10, 64)
	curFence, _ := strconv.ParseUint(meta["fence_token"], 10, 64)
	curWM, _ := strconv.ParseInt(meta["watermark_ms"], 10, 64)
	curCursor := meta["cursor"]
	curGen, _ := strconv.ParseUint(meta["recovery_generation"], 10, 64)

	if curOwner == owner && curFence == fence && curGen == reqGen && serverNowMS < curExp {
		nextExp := candExp
		if nextExp < curExp {
			nextExp = curExp
		}
		meta["expires_at_ms"] = strconv.FormatInt(nextExp, 10)
		return []any{
			int64(1),
			strconv.FormatInt(nextExp, 10),
			strconv.FormatInt(curWM, 10),
			curCursor,
			strconv.FormatUint(curGen, 10),
		}, nil
	}
	return []any{int64(0)}, nil
}

func (m *MockRedisClient) evalReleaseLeaseLocked(keys []string, args []any) (any, error) {
	if len(keys) < 1 || len(args) < 2 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	meta := m.hashLocked(keys[0])
	owner := toString(args[0])
	fence, err := toUint64(args[1])
	if err != nil {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	var reqGen uint64
	if len(args) >= 3 && toString(args[2]) != "" {
		reqGen, err = toUint64(args[2])
		if err != nil {
			return []any{"ERR_INVALID_ARG"}, nil
		}
	}

	curOwner := meta["owner"]
	curFence, _ := strconv.ParseUint(meta["fence_token"], 10, 64)
	curGen, _ := strconv.ParseUint(meta["recovery_generation"], 10, 64)
	if curOwner == "" {
		return []any{"OK"}, nil
	}
	if curOwner == owner && curFence == fence && curGen == reqGen {
		meta["owner"] = ""
		meta["expires_at_ms"] = "0"
		return []any{"OK"}, nil
	}
	return []any{"ERR_FENCED"}, nil
}

func (m *MockRedisClient) evalCheckExecutionLocked(keys []string, args []any) (any, error) {
	if len(keys) < 1 || len(args) < 2 {
		return nil, fmt.Errorf("mock redis: CheckExecution invalid arguments")
	}
	execHash, ok := m.hashes[keys[0]]
	if !ok {
		return int64(0), nil
	}
	execID := toString(args[0])
	nowMS, _ := toInt64(args[1])

	raw, exists := execHash[execID]
	if !exists {
		return int64(0), nil
	}
	rcpt, err := decodeRedisReceipt(raw)
	if err != nil {
		return []any{"ERR_CORRUPTED_STATE"}, nil
	}
	if nowMS > 0 && nowMS >= rcpt.RetainUntilMS {
		return int64(0), nil
	}
	return int64(1), nil
}

func (m *MockRedisClient) evalGetStateLocked(keys []string, args []any) (any, error) {
	if len(keys) < 1 || len(args) < 2 {
		return nil, fmt.Errorf("mock redis: GetState invalid arguments")
	}
	dataKey := keys[0]
	field := toString(args[0])
	nowMS, _ := toInt64(args[1])

	dataHash, ok := m.hashes[dataKey]
	if !ok {
		return []any{int64(0)}, nil
	}
	raw, exists := dataHash[field]
	if !exists {
		return []any{int64(0)}, nil
	}
	ns, k, err := decodeRedisField(field)
	if err != nil {
		return []any{"ERR_CORRUPTED_STATE"}, nil
	}
	rec, err := decodeRedisRecord(ns, k, raw)
	if err != nil {
		return []any{"ERR_CORRUPTED_STATE"}, nil
	}
	if rec.IsExpired(nowMS) {
		return []any{int64(0)}, nil
	}
	return []any{int64(1), raw}, nil
}

func (m *MockRedisClient) evalMGetStateLocked(keys []string, args []any) (any, error) {
	if len(keys) < 1 || len(args) < 1 {
		return nil, fmt.Errorf("mock redis: MGetState invalid arguments")
	}
	dataKey := keys[0]
	nowMS, _ := toInt64(args[0])

	out := make([]any, len(args)-1)
	dataHash := m.hashes[dataKey]

	for i := 1; i < len(args); i++ {
		if dataHash == nil {
			out[i-1] = false
			continue
		}
		field := toString(args[i])
		raw, exists := dataHash[field]
		if !exists {
			out[i-1] = false
			continue
		}
		ns, k, err := decodeRedisField(field)
		if err != nil {
			return []any{"ERR_CORRUPTED_STATE"}, nil
		}
		rec, err := decodeRedisRecord(ns, k, raw)
		if err != nil {
			return []any{"ERR_CORRUPTED_STATE"}, nil
		}
		if rec.IsExpired(nowMS) {
			out[i-1] = false
			continue
		}
		out[i-1] = raw
	}
	return out, nil
}

func (m *MockRedisClient) hasActiveDeliveryInListLocked(deliveryKey string, dids []string) bool {
	dh := m.hashes[deliveryKey]
	if dh == nil {
		return false
	}
	for _, did := range dids {
		if raw, ok := dh[did]; ok {
			if p1 := strings.IndexByte(raw, '|'); p1 > 0 {
				st := DeliveryStatus(raw[:p1])
				if st.IsActive() {
					return true
				}
			}
		}
	}
	return false
}

func (m *MockRedisClient) evalAtomicCommitLocked(keys []string, args []any) (any, error) {
	if len(keys) < 12 || len(args) < 26 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	metaKey, dataKey, execKey, dedupKey, cooldownKey := keys[0], keys[1], keys[2], keys[3], keys[4]
	ttlKey, verKey, execTTLKey, dedupTTLKey, cdTTLKey := keys[5], keys[6], keys[7], keys[8], keys[9]
	deliveryKey, pendingDeliveryKey := keys[10], keys[11]

	owner := toString(args[0])
	fence, err1 := toUint64(args[1])
	reqGen, err2 := toUint64(args[2])
	nowMS, err3 := toInt64(args[3])
	execID := toString(args[4])
	dkey := toString(args[5])
	execRetainMS, err4 := toInt64(args[6])
	advCP, err5 := toInt64(args[7])
	nextWM, err6 := toInt64(args[8])
	nextCursor := toString(args[9])
	maxKeyBytes, err7 := toInt64(args[10])
	maxValBytes, err8 := toInt64(args[11])
	maxKeys, err9 := toInt64(args[12])
	maxBytes, err10 := toInt64(args[13])
	outboxMaxItemBytes, err11 := toInt64(args[14])
	requireReady, err12 := toInt64(args[15])
	hasExpWM, err13 := toInt64(args[16])
	expWM, err14 := toInt64(args[17])
	hasExpRev, err15 := toInt64(args[18])
	expRev, err16 := toUint64(args[19])
	ensureCB, err17 := toInt64(args[20])
	cbDID := toString(args[21])
	numMuts, err18 := toInt64(args[22])
	numCDs, err19 := toInt64(args[23])
	numOutbox, err20 := toInt64(args[24])
	cdNowMS, err21 := toInt64(args[25])

	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil || err6 != nil ||
		err7 != nil || err8 != nil || err9 != nil || err10 != nil || err11 != nil || err12 != nil ||
		err13 != nil || err14 != nil || err15 != nil || err16 != nil || err17 != nil || err18 != nil ||
		err19 != nil || err20 != nil || err21 != nil ||
		nowMS < 0 || cdNowMS < 0 || execRetainMS <= 0 || outboxMaxItemBytes <= 0 ||
		numMuts < 0 || numCDs < 0 || numOutbox < 0 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	retainUntil, ok := checkedAddSafeLuaNonNeg(nowMS, execRetainMS)
	if !ok {
		return []any{"ERR_INVALID_TIMESTAMP"}, nil
	}
	if int64(len(args)) != 26+numMuts*10+numCDs*5+numOutbox*5 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	if int64(len(execID)) > maxKeyBytes || int64(len(dkey)) > maxKeyBytes {
		return []any{"ERR_KEY_TOO_LARGE"}, nil
	}

	serverNowMS := m.serverNowMSLocked()

	meta := m.hashes[metaKey]
	if meta == nil {
		return []any{"ERR_FENCED"}, nil
	}
	curOwner := meta["owner"]
	curExp, _ := strconv.ParseInt(meta["expires_at_ms"], 10, 64)
	curFence, _ := strconv.ParseUint(meta["fence_token"], 10, 64)
	curGen, _ := strconv.ParseUint(meta["recovery_generation"], 10, 64)
	curWM, _ := strconv.ParseInt(meta["watermark_ms"], 10, 64)
	curCursor := meta["cursor"]
	activeKeys, _ := strconv.ParseInt(meta["active_keys"], 10, 64)
	activeBytes, _ := strconv.ParseInt(meta["active_bytes"], 10, 64)
	curRev, _ := strconv.ParseUint(meta["commit_revision"], 10, 64)
	curLifecycle := meta["lifecycle_state"]

	// 1. Fence check against simulated Redis server TIME.
	if curOwner == "" || curOwner != owner || curFence != fence || curGen != reqGen || serverNowMS >= curExp {
		return []any{"ERR_FENCED"}, nil
	}
	if requireReady == 1 && curLifecycle != string(PartitionReady) {
		return []any{"ERR_PARTITION_BLOCKED"}, nil
	}

	// 2. Defensive reconciliation & read-only expired data scan.
	dataHash, dataExists := m.hashes[dataKey]
	if len(dataHash) == 0 {
		dataExists = false
	}
	needResetTTL := false
	liveKeys := activeKeys
	liveBytes := activeBytes
	gcData := make([]string, 0)
	gcDataSet := make(map[string]bool)
	gcVerFloor := make(map[string]uint64)

	recordExpired := func(ef string, rec *Record) {
		if gcDataSet[ef] {
			return
		}
		gcDataSet[ef] = true
		gcData = append(gcData, ef)
		if rec != nil {
			liveKeys--
			liveBytes -= recordByteSize(rec.Namespace, rec.Key, rec.Value, rec.ValueType)
			if rec.Version > gcVerFloor[ef] {
				gcVerFloor[ef] = rec.Version
			}
		}
	}

	if !dataExists {
		liveKeys = 0
		liveBytes = 0
		if _, hasTTL := m.zsets[ttlKey]; hasTTL {
			needResetTTL = true
		}
	} else {
		if tz, ok := m.zsets[ttlKey]; ok {
			scanned := 0
			const maxScan = 256 * 16
			for ef, expScore := range tz {
				if expScore <= nowMS {
					scanned++
					if scanned > maxScan {
						break
					}
					raw, exists := dataHash[ef]
					if !exists {
						gcDataSet[ef] = true
						gcData = append(gcData, ef)
						continue
					}
					ns, k, err := decodeRedisField(ef)
					if err != nil {
						return []any{"ERR_CORRUPTED_STATE"}, nil
					}
					rec, err := decodeRedisRecord(ns, k, raw)
					if err != nil {
						return []any{"ERR_CORRUPTED_STATE"}, nil
					}
					if rec.IsExpired(nowMS) {
						recordExpired(ef, rec)
					}
				}
			}
		}
		if liveKeys < 0 {
			liveKeys = 0
		}
		if liveBytes < 0 {
			liveBytes = 0
		}
	}

	// 3. Execution / Dedup idempotency check (read-only; protects active deliveries past RetainUntilMS!).
	if execID != "" {
		if eh, ok := m.hashes[execKey]; ok {
			if eraw, exists := eh[execID]; exists {
				rcpt, err := decodeRedisReceipt(eraw)
				if err != nil {
					return []any{"ERR_CORRUPTED_STATE"}, nil
				}
				if nowMS < rcpt.RetainUntilMS || m.hasActiveDeliveryInListLocked(deliveryKey, rcpt.DeliveryIDs) {
					return []any{
						"ALREADY_COMMITTED",
						strconv.FormatInt(rcpt.CommittedAtMS, 10),
						strconv.Itoa(rcpt.WrittenKeys),
						formatFilteredOrdinalsCSV(rcpt.FilteredOrdinals),
						strconv.FormatInt(liveKeys, 10),
						strconv.FormatInt(liveBytes, 10),
						encodeOutboxBlob(rcpt.CommittedOutbox),
						execID,
						strconv.FormatUint(rcpt.CommitRevision, 10),
						strconv.FormatInt(rcpt.WatermarkMS, 10),
						rcpt.Cursor,
					}, nil
				}
			}
		}
	}
	if dkey != "" {
		if dh, ok := m.hashes[dedupKey]; ok {
			if draw, exists := dh[dkey]; exists {
				retain, canonEID, err := decodeRedisDedupPtr(draw)
				if err != nil {
					return []any{"ERR_CORRUPTED_STATE"}, nil
				}
				if eh := m.hashes[execKey]; eh != nil && canonEID != "" {
					if eraw, okExec := eh[canonEID]; okExec {
						rcpt, err := decodeRedisReceipt(eraw)
						if err != nil {
							return []any{"ERR_CORRUPTED_STATE"}, nil
						}
						if nowMS < retain || nowMS < rcpt.RetainUntilMS || m.hasActiveDeliveryInListLocked(deliveryKey, rcpt.DeliveryIDs) {
							return []any{
								"ALREADY_COMMITTED",
								strconv.FormatInt(rcpt.CommittedAtMS, 10),
								strconv.Itoa(rcpt.WrittenKeys),
								formatFilteredOrdinalsCSV(rcpt.FilteredOrdinals),
								strconv.FormatInt(liveKeys, 10),
								strconv.FormatInt(liveBytes, 10),
								encodeOutboxBlob(rcpt.CommittedOutbox),
								canonEID,
								strconv.FormatUint(rcpt.CommitRevision, 10),
								strconv.FormatInt(rcpt.WatermarkMS, 10),
								rcpt.Cursor,
							}, nil
						}
					}
				} else if nowMS < retain {
					return []any{
						"ALREADY_COMMITTED",
						strconv.FormatInt(nowMS, 10),
						"0",
						"",
						strconv.FormatInt(liveKeys, 10),
						strconv.FormatInt(liveBytes, 10),
						"",
						canonEID,
						strconv.FormatUint(curRev, 10),
						strconv.FormatInt(curWM, 10),
						curCursor,
					}, nil
				}
			}
		}
	}

	// 3b. Commit CAS checks.
	if hasExpWM == 1 && curWM != expWM {
		return []any{"ERR_WATERMARK_CONFLICT"}, nil
	}
	if hasExpRev == 1 && curRev != expRev {
		return []any{"ERR_REVISION_CONFLICT"}, nil
	}
	if curRev >= maxSafeLuaUint {
		return []any{"ERR_OVERFLOW"}, nil
	}
	nextRev := curRev + 1

	// 4. Dry-run ALL mutations (read-only).
	staged := make(map[string]*Record)
	stagedSeen := make(map[string]bool)
	stagedOrder := make([]string, 0, numMuts)
	stagedVer := make(map[string]uint64)
	verHash := m.hashes[verKey]

	getStaged := func(field, ns, k string) (*Record, bool) {
		if stagedSeen[field] {
			return staged[field], true
		}
		if !dataExists || gcDataSet[field] {
			return nil, true
		}
		raw, exists := dataHash[field]
		if !exists {
			return nil, true
		}
		rec, err := decodeRedisRecord(ns, k, raw)
		if err != nil {
			return nil, false
		}
		if rec.IsExpired(nowMS) {
			recordExpired(field, rec)
			if liveKeys < 0 {
				liveKeys = 0
			}
			if liveBytes < 0 {
				liveBytes = 0
			}
			return nil, true
		}
		return rec, true
	}

	getVerFloor := func(field string, cur *Record) uint64 {
		floor := stagedVer[field]
		if gcVerFloor[field] > floor {
			floor = gcVerFloor[field]
		}
		if cur != nil && cur.Version > floor {
			floor = cur.Version
		}
		if _, inStage := stagedVer[field]; !inStage && verHash != nil {
			if vstr, ok := verHash[field]; ok {
				if vn, err := strconv.ParseUint(vstr, 10, 64); err == nil && vn > floor {
					floor = vn
				}
			}
		}
		return floor
	}

	idx := 26
	for i := int64(0); i < numMuts; i++ {
		kind := OpKind(toString(args[idx]))
		ns := toString(args[idx+1])
		k := toString(args[idx+2])
		hasExpVer, errA := toInt64(args[idx+3])
		expVer, errB := toUint64(args[idx+4])
		val := []byte(toString(args[idx+5]))
		vtype := toString(args[idx+6])
		ttlModeStr := toString(args[idx+7])
		ttlMS, errC := toInt64(args[idx+8])
		explicitExp, errD := toInt64(args[idx+9])
		idx += 10

		if errA != nil || errB != nil || errC != nil || errD != nil ||
			hasExpVer < 0 || ttlMS < 0 || explicitExp < 0 || ttlMS > maxSafeLuaInt || explicitExp > maxSafeLuaInt {
			return []any{"ERR_INVALID_TIMESTAMP"}, nil
		}
		if int64(len(k)) > maxKeyBytes || int64(len(ns)) > maxKeyBytes {
			return []any{"ERR_KEY_TOO_LARGE"}, nil
		}
		if len(vtype) > MaxValueTypeBytes {
			return []any{"ERR_VALUE_TOO_LARGE"}, nil
		}

		field := encodeRedisField(ns, k)
		cur, okCur := getStaged(field, ns, k)
		if !okCur {
			return []any{"ERR_CORRUPTED_STATE"}, nil
		}
		var curVer uint64
		if cur != nil {
			curVer = cur.Version
		}
		verFloor := getVerFloor(field, cur)

		switch kind {
		case OpPut, OpCAS:
			if int64(len(val)) > maxValBytes {
				return []any{"ERR_VALUE_TOO_LARGE"}, nil
			}
			if kind == OpCAS && curVer != expVer {
				return []any{"ERR_CAS_CONFLICT"}, nil
			}
			mode, err := ParseTTLMode(ttlModeStr)
			if err != nil {
				return []any{"ERR_INVALID_MUTATION"}, nil
			}
			nextExp, err := checkedComputeExpiresAtMS(mode, ttlMS, explicitExp, nowMS, cur)
			if err != nil {
				return []any{"ERR_INVALID_TIMESTAMP"}, nil
			}
			if verFloor >= maxSafeLuaUint {
				return []any{"ERR_OVERFLOW"}, nil
			}
			nextVer := verFloor + 1
			nextRec := &Record{
				Namespace:   ns,
				Key:         k,
				Value:       val,
				ValueType:   vtype,
				Version:     nextVer,
				TTLMode:     mode,
				ExpiresAtMS: nextExp,
				UpdatedAtMS: nowMS,
			}
			newSize := recordByteSize(ns, k, val, vtype)
			if cur == nil {
				liveKeys++
				liveBytes += newSize
			} else {
				liveBytes += newSize - recordByteSize(ns, k, cur.Value, cur.ValueType)
			}
			if !stagedSeen[field] {
				stagedSeen[field] = true
				stagedOrder = append(stagedOrder, field)
			}
			staged[field] = nextRec
			stagedVer[field] = nextVer

		case OpDelete:
			if (hasExpVer == 1 || expVer > 0) && curVer != expVer {
				return []any{"ERR_CAS_CONFLICT"}, nil
			}
			if cur != nil {
				liveKeys--
				liveBytes -= recordByteSize(cur.Namespace, cur.Key, cur.Value, cur.ValueType)
			}
			if !stagedSeen[field] {
				stagedSeen[field] = true
				stagedOrder = append(stagedOrder, field)
			}
			staged[field] = nil
			if verFloor > 0 {
				stagedVer[field] = verFloor
			}

		default:
			return []any{"ERR_INVALID_MUTATION"}, nil
		}
	}

	if liveKeys > maxKeys || liveBytes > maxBytes {
		return []any{"ERR_QUOTA_EXCEEDED"}, nil
	}
	if liveKeys < 0 {
		liveKeys = 0
	}
	if liveBytes < 0 {
		liveBytes = 0
	}

	// 5. Dry-run cooldowns.
	cdHashRead := m.hashes[cooldownKey]
	cdStaged := make(map[string]int64)
	cdOrder := make([]string, 0, numCDs)
	cdSeen := make(map[string]bool)
	filteredSet := make(map[string]bool)
	filteredMap := make(map[int]bool)

	for i := int64(0); i < numCDs; i++ {
		ruleID := toString(args[idx])
		dimKey := toString(args[idx+1])
		keepaliveSec, errA := toInt64(args[idx+2])
		trigMS, errB := toInt64(args[idx+3])
		ordStr := toString(args[idx+4])
		idx += 5

		if int64(len(ruleID)) > maxKeyBytes || int64(len(dimKey)) > maxKeyBytes {
			return []any{"ERR_KEY_TOO_LARGE"}, nil
		}
		if errA != nil || errB != nil || keepaliveSec < 0 || trigMS < 0 {
			return []any{"ERR_INVALID_TIMESTAMP"}, nil
		}
		if keepaliveSec == 0 {
			continue
		}
		if trigMS <= 0 {
			trigMS = cdNowMS
		}
		keepaliveMS, ok1 := checkedMulSafeLuaNonNeg(keepaliveSec, 1000)
		newCDExp, ok2 := checkedAddSafeLuaNonNeg(trigMS, keepaliveMS)
		if !ok1 || !ok2 {
			return []any{"ERR_INVALID_TIMESTAMP"}, nil
		}
		cfield := encodeRedisField(ruleID, dimKey)
		curCDExp, inStage := cdStaged[cfield]
		if !inStage && cdHashRead != nil {
			curCDExp, _ = strconv.ParseInt(cdHashRead[cfield], 10, 64)
		}
		if curCDExp > trigMS {
			filteredSet[ordStr] = true
			if ordInt, err := strconv.Atoi(ordStr); err == nil {
				filteredMap[ordInt] = true
			}
			continue
		}
		cdStaged[cfield] = newCDExp
		if !cdSeen[cfield] {
			cdSeen[cfield] = true
			cdOrder = append(cdOrder, cfield)
		}
	}

	// 6. Dry-run outbox + coalesced callback DeliveryItem.
	var keptOutbox []OutboxItem
	var keptJSONElems []string
	var ordStart, ordEnd int
	for i := int64(0); i < numOutbox; i++ {
		oid := toString(args[idx])
		okind := toString(args[idx+1])
		opayload := []byte(toString(args[idx+2]))
		ordStr := toString(args[idx+3])
		ojson := toString(args[idx+4])
		ordInt, err := strconv.Atoi(ordStr)
		idx += 5

		if err != nil {
			return []any{"ERR_INVALID_ARG"}, nil
		}
		if int64(len(oid)) > maxKeyBytes {
			return []any{"ERR_KEY_TOO_LARGE"}, nil
		}
		if len(okind) > MaxValueTypeBytes || int64(len(opayload)) > outboxMaxItemBytes {
			return []any{"ERR_VALUE_TOO_LARGE"}, nil
		}
		if !filteredSet[ordStr] {
			if len(keptOutbox) == 0 {
				ordStart, ordEnd = ordInt, ordInt
			} else {
				if ordInt < ordStart {
					ordStart = ordInt
				}
				if ordInt > ordEnd {
					ordEnd = ordInt
				}
			}
			keptOutbox = append(keptOutbox, OutboxItem{
				OutputID: oid,
				Kind:     okind,
				Payload:  opayload,
				Ordinal:  ordInt,
			})
			keptJSONElems = append(keptJSONElems, ojson)
		}
	}

	var cbItem *DeliveryItem
	var dids []string
	if len(keptOutbox) > 0 || ensureCB == 1 {
		if execID == "" || cbDID == "" {
			return []any{"ERR_INVALID_ARG"}, nil
		}
		cbPayload := []byte(`{"results":[` + strings.Join(keptJSONElems, ",") + `]}`)
		if int64(len(cbPayload)) > outboxMaxItemBytes {
			return []any{"ERR_VALUE_TOO_LARGE"}, nil
		}
		cbItem = &DeliveryItem{
			DeliveryID:    cbDID,
			ExecutionID:   execID,
			Kind:          DeliveryKindCallback,
			Status:        DeliveryPending,
			Payload:       cbPayload,
			OrdinalStart:  ordStart,
			OrdinalEnd:    ordEnd,
			AttemptCount:  0,
			NextAttemptMS: nowMS,
			CreatedAtMS:   nowMS,
			UpdatedAtMS:   nowMS,
		}
		dids = []string{cbDID}
	}

	// 7. COMMIT PHASE (infallible writes).
	if needResetTTL {
		delete(m.zsets, ttlKey)
	}
	dataHash = m.hashLocked(dataKey)
	ttlZSet := m.zsetLocked(ttlKey)
	verHash = m.hashLocked(verKey)

	for _, ef := range gcData {
		if !stagedSeen[ef] {
			delete(dataHash, ef)
			delete(ttlZSet, ef)
			if vf := gcVerFloor[ef]; vf > 0 {
				curVF, _ := strconv.ParseUint(verHash[ef], 10, 64)
				if vf > curVF {
					verHash[ef] = strconv.FormatUint(vf, 10)
				}
			}
		}
	}

	for _, field := range stagedOrder {
		rec := staged[field]
		if rec == nil {
			delete(dataHash, field)
			delete(ttlZSet, field)
			if vf := stagedVer[field]; vf > 0 {
				verHash[field] = strconv.FormatUint(vf, 10)
			}
		} else {
			dataHash[field] = encodeRedisRecord(rec)
			verHash[field] = strconv.FormatUint(rec.Version, 10)
			if rec.ExpiresAtMS > 0 {
				ttlZSet[field] = rec.ExpiresAtMS
			} else {
				delete(ttlZSet, field)
			}
		}
	}

	// Cooldown GC + writes (strictly in cdNowMS domain).
	cdHash := m.hashLocked(cooldownKey)
	cdTTL := m.zsetLocked(cdTTLKey)
	for cf, exp := range cdTTL {
		if exp <= cdNowMS && !cdSeen[cf] {
			delete(cdHash, cf)
			delete(cdTTL, cf)
		}
	}
	for _, cf := range cdOrder {
		cdHash[cf] = strconv.FormatInt(cdStaged[cf], 10)
		cdTTL[cf] = cdStaged[cf]
	}

	// Exec & Dedup GC with active-delivery protection and ZSET score bump.
	execHash := m.hashLocked(execKey)
	execTTL := m.zsetLocked(execTTLKey)
	dedupHash := m.hashLocked(dedupKey)
	dedupTTL := m.zsetLocked(dedupTTLKey)
	deliveryHash := m.hashLocked(deliveryKey)
	pendingZSet := m.zsetLocked(pendingDeliveryKey)

	deferUntil := nowMS
	if serverNowMS > deferUntil {
		deferUntil = serverNowMS
	}
	deferUntil += 60_000

	protectedExecs := make(map[string]bool)
	for eid, exp := range execTTL {
		if exp <= nowMS && eid != execID {
			if eraw, exists := execHash[eid]; exists {
				if rcpt, err := decodeRedisReceipt(eraw); err == nil && len(rcpt.DeliveryIDs) > 0 {
					if m.hasActiveDeliveryInListLocked(deliveryKey, rcpt.DeliveryIDs) {
						protectedExecs[eid] = true
						execTTL[eid] = deferUntil
						continue
					}
					for _, did := range rcpt.DeliveryIDs {
						if draw, ok := deliveryHash[did]; ok {
							if p1 := strings.IndexByte(draw, '|'); p1 > 0 && DeliveryStatus(draw[:p1]) == DeliveryDelivered {
								delete(deliveryHash, did)
								delete(pendingZSet, did)
							}
						}
					}
				}
			}
			delete(execHash, eid)
			delete(execTTL, eid)
		}
	}
	for dk, exp := range dedupTTL {
		if exp <= nowMS && dk != dkey {
			isProt := false
			if draw, exists := dedupHash[dk]; exists {
				if _, canonEID, err := decodeRedisDedupPtr(draw); err == nil && canonEID != "" {
					if protectedExecs[canonEID] {
						isProt = true
					} else if eraw, okExec := execHash[canonEID]; okExec {
						if rcpt, err := decodeRedisReceipt(eraw); err == nil && m.hasActiveDeliveryInListLocked(deliveryKey, rcpt.DeliveryIDs) {
							isProt = true
						}
					}
				}
			}
			if isProt {
				dedupTTL[dk] = deferUntil
				continue
			}
			delete(dedupHash, dk)
			delete(dedupTTL, dk)
		}
	}

	if cbItem != nil {
		deliveryHash[cbItem.DeliveryID] = encodeRedisDelivery(cbItem)
		pendingZSet[cbItem.DeliveryID] = nowMS
	}

	finalWM := curWM
	finalCursor := curCursor
	if advCP == 1 && nextWM >= curWM {
		finalWM = nextWM
		finalCursor = nextCursor
	}

	writtenKeys := len(stagedOrder)
	filteredCSV := formatFilteredOrdinalsCSV(filteredMap)
	outboxBlob := encodeOutboxBlob(keptOutbox)
	receipt := encodeRedisReceipt(retainUntil, nowMS, writtenKeys, filteredMap, nextRev, finalWM, finalCursor, dids, keptOutbox)
	if execID != "" {
		execHash[execID] = receipt
		execTTL[execID] = retainUntil
	}
	if dkey != "" {
		dedupHash[dkey] = encodeRedisDedupPtr(retainUntil, execID)
		dedupTTL[dkey] = retainUntil
	}

	meta["active_keys"] = strconv.FormatInt(liveKeys, 10)
	meta["active_bytes"] = strconv.FormatInt(liveBytes, 10)
	meta["commit_revision"] = strconv.FormatUint(nextRev, 10)
	meta["watermark_ms"] = strconv.FormatInt(finalWM, 10)
	meta["cursor"] = finalCursor

	return []any{
		"OK",
		strconv.FormatInt(nowMS, 10),
		strconv.Itoa(writtenKeys),
		filteredCSV,
		strconv.FormatInt(liveKeys, 10),
		strconv.FormatInt(liveBytes, 10),
		outboxBlob,
		execID,
		strconv.FormatUint(nextRev, 10),
		strconv.FormatInt(finalWM, 10),
		finalCursor,
	}, nil
}

func (m *MockRedisClient) evalExportPartitionLocked(keys []string, args []any) (any, error) {
	if len(keys) < 12 || len(args) < 1 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	metaKey, dataKey, execKey, dedupKey, cdKey := keys[0], keys[1], keys[2], keys[3], keys[4]
	verKey, deliveryKey := keys[6], keys[10]
	nowMS, _ := toInt64(args[0])

	meta := m.hashes[metaKey]
	fence := "0"
	gen := "0"
	wm := "0"
	cursor := ""
	rev := "0"
	lifecycle := ""
	if meta != nil {
		if v := meta["fence_token"]; v != "" {
			fence = v
		}
		if v := meta["recovery_generation"]; v != "" {
			gen = v
		}
		if v := meta["watermark_ms"]; v != "" {
			wm = v
		}
		cursor = meta["cursor"]
		if v := meta["commit_revision"]; v != "" {
			rev = v
		}
		lifecycle = meta["lifecycle_state"]
	}

	out := []any{fence, gen, wm, cursor, rev, lifecycle}

	// 1. Live records.
	var recs []any
	if dh := m.hashes[dataKey]; len(dh) > 0 {
		for _, f := range sortedMapKeys(dh) {
			ns, k, err := decodeRedisField(f)
			if err != nil {
				return []any{"ERR_CORRUPTED_STATE"}, nil
			}
			rec, err := decodeRedisRecord(ns, k, dh[f])
			if err != nil {
				return []any{"ERR_CORRUPTED_STATE"}, nil
			}
			if !rec.IsExpired(nowMS) {
				recs = append(recs, f, dh[f])
			}
		}
	}
	out = append(out, strconv.Itoa(len(recs)/2))
	out = append(out, recs...)

	// 2. Live executions (including active-delivery protected).
	exportedExecs := make(map[string]bool)
	var execs []any
	if eh := m.hashes[execKey]; len(eh) > 0 {
		for _, id := range sortedMapKeys(eh) {
			rcpt, err := decodeRedisReceipt(eh[id])
			if err != nil {
				return []any{"ERR_CORRUPTED_STATE"}, nil
			}
			if nowMS < rcpt.RetainUntilMS || m.hasActiveDeliveryInListLocked(deliveryKey, rcpt.DeliveryIDs) {
				exportedExecs[id] = true
				execs = append(execs, id, eh[id])
			}
		}
	}
	out = append(out, strconv.Itoa(len(execs)/2))
	out = append(out, execs...)

	// 3. Live dedups.
	var dedups []any
	if ddh := m.hashes[dedupKey]; len(ddh) > 0 {
		for _, dk := range sortedMapKeys(ddh) {
			retain, canonEID, err := decodeRedisDedupPtr(ddh[dk])
			if err != nil {
				return []any{"ERR_CORRUPTED_STATE"}, nil
			}
			if nowMS < retain || exportedExecs[canonEID] {
				dedups = append(dedups, dk, ddh[dk])
			}
		}
	}
	out = append(out, strconv.Itoa(len(dedups)/2))
	out = append(out, dedups...)

	// 4. Live cooldowns.
	var cds []any
	if ch := m.hashes[cdKey]; len(ch) > 0 {
		for _, cf := range sortedMapKeys(ch) {
			exp, _ := strconv.ParseInt(ch[cf], 10, 64)
			if nowMS < exp {
				cds = append(cds, cf, ch[cf])
			}
		}
	}
	out = append(out, strconv.Itoa(len(cds)/2))
	out = append(out, cds...)

	// 5. Key versions.
	var vers []any
	if vh := m.hashes[verKey]; len(vh) > 0 {
		for _, f := range sortedMapKeys(vh) {
			vers = append(vers, f, vh[f])
		}
	}
	out = append(out, strconv.Itoa(len(vers)/2))
	out = append(out, vers...)

	// 6. Deliveries.
	var dels []any
	if dlh := m.hashes[deliveryKey]; len(dlh) > 0 {
		for _, did := range sortedMapKeys(dlh) {
			dels = append(dels, did, dlh[did])
		}
	}
	out = append(out, strconv.Itoa(len(dels)/2))
	out = append(out, dels...)

	return out, nil
}

func (m *MockRedisClient) evalImportPartitionLocked(keys []string, args []any) (any, error) {
	if len(keys) < 12 || len(args) < 8 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	metaKey, dataKey, ttlKey, execKey, dedupKey := keys[0], keys[1], keys[2], keys[3], keys[4]
	cooldownKey, verKey, execTTLKey, dedupTTLKey, cdTTLKey := keys[5], keys[6], keys[7], keys[8], keys[9]
	deliveryKey, pendingDeliveryKey := keys[10], keys[11]

	nowMS, err1 := toInt64(args[0])
	snapFence, err2 := toUint64(args[1])
	snapGen, err3 := toUint64(args[2])
	snapWM, err4 := toInt64(args[3])
	snapCursor := toString(args[4])
	snapRev, err5 := toUint64(args[5])
	snapLifecycle := toString(args[6])
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil {
		return []any{"ERR_INVALID_ARG"}, nil
	}

	serverNowMS := m.serverNowMSLocked()

	meta := m.hashes[metaKey]
	var curOwner, curCursor string
	var curExp, curWM, curAK int64
	var curFence, curGen, curRev uint64
	curLifecycle := ""
	if meta != nil {
		curOwner = meta["owner"]
		curExp, _ = strconv.ParseInt(meta["expires_at_ms"], 10, 64)
		curFence, _ = strconv.ParseUint(meta["fence_token"], 10, 64)
		curGen, _ = strconv.ParseUint(meta["recovery_generation"], 10, 64)
		curWM, _ = strconv.ParseInt(meta["watermark_ms"], 10, 64)
		curCursor = meta["cursor"]
		curAK, _ = strconv.ParseInt(meta["active_keys"], 10, 64)
		curRev, _ = strconv.ParseUint(meta["commit_revision"], 10, 64)
		curLifecycle = meta["lifecycle_state"]
	}

	if curOwner != "" && serverNowMS < curExp {
		return []any{"ERR_FENCED"}, nil
	}
	nonEmpty := curFence > 0 || curWM != 0 || curCursor != "" || curAK > 0 ||
		len(m.hashes[dataKey]) > 0 || len(m.hashes[execKey]) > 0 ||
		len(m.hashes[dedupKey]) > 0 || len(m.hashes[cooldownKey]) > 0 ||
		len(m.hashes[deliveryKey]) > 0
	if nonEmpty && curWM > snapWM {
		return []any{"ERR_STALE_SNAPSHOT"}, nil
	}

	idx := 7
	numRecs, err := toInt64(args[idx])
	if err != nil || numRecs < 0 || idx+1+int(numRecs)*2 > len(args) {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	idx++

	type parsedRec struct {
		field string
		raw   string
		exp   int64
	}
	seenFields := make(map[string]bool)
	parsedRecs := make([]parsedRec, 0, numRecs)
	verMap := make(map[string]uint64)
	var activeKeys, activeBytes int64
	for i := int64(0); i < numRecs; i++ {
		f := toString(args[idx])
		raw := toString(args[idx+1])
		idx += 2
		if seenFields[f] {
			return []any{"ERR_CORRUPTED_SNAPSHOT"}, nil
		}
		seenFields[f] = true
		ns, k, err := decodeRedisField(f)
		if err != nil {
			return []any{"ERR_CORRUPTED_SNAPSHOT"}, nil
		}
		rec, err := decodeRedisRecord(ns, k, raw)
		if err != nil || rec.Version == 0 {
			return []any{"ERR_CORRUPTED_SNAPSHOT"}, nil
		}
		verMap[f] = rec.Version
		if !rec.IsExpired(nowMS) {
			parsedRecs = append(parsedRecs, parsedRec{field: f, raw: raw, exp: rec.ExpiresAtMS})
			activeKeys++
			activeBytes += recordByteSize(ns, k, rec.Value, rec.ValueType)
		}
	}

	numExecs, err := toInt64(args[idx])
	if err != nil || numExecs < 0 || idx+1+int(numExecs)*3 > len(args) {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	idx++
	type parsedReceipt struct {
		id     string
		retain int64
		raw    string
	}
	parsedExecs := make([]parsedReceipt, 0, numExecs)
	for i := int64(0); i < numExecs; i++ {
		id := toString(args[idx])
		retain, err := toInt64(args[idx+1])
		raw := toString(args[idx+2])
		idx += 3
		if err != nil || retain < 0 {
			return []any{"ERR_INVALID_ARG"}, nil
		}
		parsedExecs = append(parsedExecs, parsedReceipt{id: id, retain: retain, raw: raw})
	}

	numDedups, err := toInt64(args[idx])
	if err != nil || numDedups < 0 || idx+1+int(numDedups)*3 > len(args) {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	idx++
	parsedDedups := make([]parsedReceipt, 0, numDedups)
	for i := int64(0); i < numDedups; i++ {
		id := toString(args[idx])
		retain, err := toInt64(args[idx+1])
		raw := toString(args[idx+2])
		idx += 3
		if err != nil || retain < 0 {
			return []any{"ERR_INVALID_ARG"}, nil
		}
		parsedDedups = append(parsedDedups, parsedReceipt{id: id, retain: retain, raw: raw})
	}

	numCDs, err := toInt64(args[idx])
	if err != nil || numCDs < 0 || idx+1+int(numCDs)*2 > len(args) {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	idx++
	type parsedCD struct {
		cf  string
		exp int64
	}
	parsedCDs := make([]parsedCD, 0, numCDs)
	for i := int64(0); i < numCDs; i++ {
		cf := toString(args[idx])
		exp, err := toInt64(args[idx+1])
		idx += 2
		if err != nil || exp < 0 {
			return []any{"ERR_INVALID_ARG"}, nil
		}
		if nowMS < exp {
			parsedCDs = append(parsedCDs, parsedCD{cf: cf, exp: exp})
		}
	}

	numVers, err := toInt64(args[idx])
	if err != nil || numVers < 0 || idx+1+int(numVers)*2 > len(args) {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	idx++
	for i := int64(0); i < numVers; i++ {
		f := toString(args[idx])
		v, err := toUint64(args[idx+1])
		idx += 2
		if err != nil || v == 0 {
			return []any{"ERR_INVALID_ARG"}, nil
		}
		if verMap[f] < v {
			verMap[f] = v
		}
	}

	numDels, err := toInt64(args[idx])
	if err != nil || numDels < 0 || idx+1+int(numDels)*4 != len(args) {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	idx++
	type parsedDel struct {
		did string
		st  DeliveryStatus
		due int64
		raw string
	}
	parsedDels := make([]parsedDel, 0, numDels)
	for i := int64(0); i < numDels; i++ {
		did := toString(args[idx])
		st := DeliveryStatus(toString(args[idx+1]))
		due, err := toInt64(args[idx+2])
		raw := toString(args[idx+3])
		idx += 4
		if err != nil || due < 0 {
			return []any{"ERR_INVALID_ARG"}, nil
		}
		parsedDels = append(parsedDels, parsedDel{did: did, st: st, due: due, raw: raw})
	}

	nextFence := curFence
	if snapFence > nextFence {
		nextFence = snapFence
	}
	baseGen := curGen
	if snapGen > baseGen {
		baseGen = snapGen
	}
	if baseGen >= maxSafeLuaUint {
		return []any{"ERR_OVERFLOW"}, nil
	}
	nextGen := baseGen + 1
	nextRev := curRev
	if snapRev > nextRev {
		nextRev = snapRev
	}

	delete(m.hashes, dataKey)
	delete(m.zsets, ttlKey)
	delete(m.hashes, verKey)
	delete(m.hashes, execKey)
	delete(m.zsets, execTTLKey)
	delete(m.hashes, dedupKey)
	delete(m.zsets, dedupTTLKey)
	delete(m.hashes, cooldownKey)
	delete(m.zsets, cdTTLKey)
	delete(m.hashes, deliveryKey)
	delete(m.zsets, pendingDeliveryKey)

	dataHash := m.hashLocked(dataKey)
	ttlZSet := m.zsetLocked(ttlKey)
	verHash := m.hashLocked(verKey)
	execHash := m.hashLocked(execKey)
	execTTL := m.zsetLocked(execTTLKey)
	dedupHash := m.hashLocked(dedupKey)
	dedupTTL := m.zsetLocked(dedupTTLKey)
	cdHash := m.hashLocked(cooldownKey)
	cdTTL := m.zsetLocked(cdTTLKey)
	delHash := m.hashLocked(deliveryKey)
	pendingZSet := m.zsetLocked(pendingDeliveryKey)

	for _, r := range parsedRecs {
		dataHash[r.field] = r.raw
		if r.exp > 0 {
			ttlZSet[r.field] = r.exp
		}
	}
	for f, v := range verMap {
		verHash[f] = strconv.FormatUint(v, 10)
	}
	for _, e := range parsedExecs {
		execHash[e.id] = e.raw
		execTTL[e.id] = e.retain
	}
	for _, d := range parsedDedups {
		dedupHash[d.id] = d.raw
		dedupTTL[d.id] = d.retain
	}
	for _, c := range parsedCDs {
		cdHash[c.cf] = strconv.FormatInt(c.exp, 10)
		cdTTL[c.cf] = c.exp
	}
	for _, dl := range parsedDels {
		delHash[dl.did] = dl.raw
		if dl.st.IsActive() {
			pendingZSet[dl.did] = dl.due
		}
	}

	meta = m.hashLocked(metaKey)
	meta["fence_token"] = strconv.FormatUint(nextFence, 10)
	meta["recovery_generation"] = strconv.FormatUint(nextGen, 10)
	meta["commit_revision"] = strconv.FormatUint(nextRev, 10)
	if snapLifecycle != "" && curLifecycle != string(PartitionHydrating) {
		meta["lifecycle_state"] = snapLifecycle
	}
	meta["owner"] = ""
	meta["expires_at_ms"] = "0"
	meta["watermark_ms"] = strconv.FormatInt(snapWM, 10)
	meta["cursor"] = snapCursor
	meta["active_keys"] = strconv.FormatInt(activeKeys, 10)
	meta["active_bytes"] = strconv.FormatInt(activeBytes, 10)

	return []any{"OK", strconv.FormatUint(nextGen, 10)}, nil
}

func (m *MockRedisClient) evalLookupExecutionLocked(keys []string, args []any) (any, error) {
	if len(keys) < 3 || len(args) < 3 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	execKey, dedupKey, deliveryKey := keys[0], keys[1], keys[2]
	execID := toString(args[0])
	dkey := toString(args[1])
	nowMS, _ := toInt64(args[2])

	execHash := m.hashes[execKey]
	dedupHash := m.hashes[dedupKey]
	delHash := m.hashes[deliveryKey]

	var canonID, eraw string
	if execID != "" && execHash != nil {
		if candidate, ok := execHash[execID]; ok {
			canonID = execID
			eraw = candidate
		}
	}
	if eraw == "" && dkey != "" && dedupHash != nil {
		if draw, ok := dedupHash[dkey]; ok {
			_, ptrEID, err := decodeRedisDedupPtr(draw)
			if err != nil {
				return []any{"ERR_CORRUPTED_STATE"}, nil
			}
			if ptrEID != "" && execHash != nil {
				if candidate, okExec := execHash[ptrEID]; okExec {
					canonID = ptrEID
					eraw = candidate
				}
			}
		}
	}
	if eraw == "" {
		return []any{"NOT_FOUND"}, nil
	}

	rcpt, err := decodeRedisReceipt(eraw)
	if err != nil {
		return []any{"ERR_CORRUPTED_STATE"}, nil
	}
	var dels []any
	hasActive := false
	for _, did := range rcpt.DeliveryIDs {
		if delHash != nil {
			if draw, ok := delHash[did]; ok {
				if p1 := strings.IndexByte(draw, '|'); p1 > 0 && DeliveryStatus(draw[:p1]).IsActive() {
					hasActive = true
				}
				dels = append(dels, did, draw)
			}
		}
	}
	if nowMS > 0 && nowMS >= rcpt.RetainUntilMS && !hasActive {
		return []any{"NOT_FOUND"}, nil
	}
	out := []any{"FOUND", canonID, eraw, strconv.Itoa(len(dels) / 2)}
	out = append(out, dels...)
	return out, nil
}

func (m *MockRedisClient) evalClaimDeliveryLocked(keys []string, args []any) (any, error) {
	if len(keys) < 2 || len(args) < 5 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	deliveryKey, pendingKey := keys[0], keys[1]
	did := toString(args[0])
	expEID := toString(args[1])
	owner := toString(args[2])
	token := toString(args[3])
	ttlMS, err := toInt64(args[4])
	if did == "" || owner == "" || token == "" || err != nil || ttlMS <= 0 {
		return []any{"ERR_INVALID_ARG"}, nil
	}

	serverNowMS := m.serverNowMSLocked()
	claimExp, ok := checkedAddSafeLuaNonNeg(serverNowMS, ttlMS)
	if !ok {
		return []any{"ERR_INVALID_TIMESTAMP"}, nil
	}

	delHash := m.hashes[deliveryKey]
	if delHash == nil {
		return []any{"ERR_NOT_FOUND"}, nil
	}
	raw, exists := delHash[did]
	if !exists {
		return []any{"ERR_NOT_FOUND"}, nil
	}
	d, err := decodeRedisDelivery(did, raw)
	if err != nil {
		return []any{"ERR_CORRUPTED_STATE"}, nil
	}
	if expEID != "" && d.ExecutionID != expEID {
		return []any{"ERR_NOT_FOUND"}, nil
	}
	switch d.Status {
	case DeliveryDelivered, DeliveryDead:
		return []any{"ERR_INVALID_STATE"}, nil
	case DeliverySending:
		if serverNowMS < d.ClaimExpiresMS {
			return []any{"ERR_CLAIM_CONFLICT"}, nil
		}
	case DeliveryPending, DeliveryRetry:
	default:
		return []any{"ERR_INVALID_STATE"}, nil
	}

	d.Status = DeliverySending
	d.Owner = owner
	d.ClaimToken = token
	d.ClaimExpiresMS = claimExp
	d.AttemptCount++
	d.UpdatedAtMS = serverNowMS

	encoded := encodeRedisDelivery(d)
	delHash[did] = encoded
	m.zsetLocked(pendingKey)[did] = claimExp
	return []any{"OK", encoded}, nil
}

func (m *MockRedisClient) evalAckDeliveryLocked(keys []string, args []any) (any, error) {
	if len(keys) < 2 || len(args) < 3 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	deliveryKey, pendingKey := keys[0], keys[1]
	did := toString(args[0])
	owner := toString(args[1])
	token := toString(args[2])
	if did == "" || owner == "" || token == "" {
		return []any{"ERR_INVALID_ARG"}, nil
	}

	serverNowMS := m.serverNowMSLocked()
	delHash := m.hashes[deliveryKey]
	if delHash == nil {
		return []any{"ERR_NOT_FOUND"}, nil
	}
	raw, exists := delHash[did]
	if !exists {
		return []any{"ERR_NOT_FOUND"}, nil
	}
	d, err := decodeRedisDelivery(did, raw)
	if err != nil {
		return []any{"ERR_CORRUPTED_STATE"}, nil
	}
	if d.Status != DeliverySending {
		return []any{"ERR_INVALID_STATE"}, nil
	}
	if d.Owner != owner || d.ClaimToken != token {
		return []any{"ERR_CLAIM_CONFLICT"}, nil
	}

	d.Status = DeliveryDelivered
	d.DeliveredAtMS = serverNowMS
	d.UpdatedAtMS = serverNowMS
	d.ClaimToken = ""
	d.ClaimExpiresMS = 0
	d.Payload = nil

	delHash[did] = encodeRedisDelivery(d)
	if pz := m.zsets[pendingKey]; pz != nil {
		delete(pz, did)
	}
	return []any{"OK"}, nil
}

func (m *MockRedisClient) evalRetryDeliveryLocked(keys []string, args []any) (any, error) {
	if len(keys) < 2 || len(args) < 5 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	deliveryKey, pendingKey := keys[0], keys[1]
	did := toString(args[0])
	owner := toString(args[1])
	token := toString(args[2])
	nextAtt, err := toInt64(args[3])
	reason := toString(args[4])
	if did == "" || owner == "" || token == "" || err != nil || nextAtt < 0 {
		return []any{"ERR_INVALID_ARG"}, nil
	}

	serverNowMS := m.serverNowMSLocked()
	delHash := m.hashes[deliveryKey]
	if delHash == nil {
		return []any{"ERR_NOT_FOUND"}, nil
	}
	raw, exists := delHash[did]
	if !exists {
		return []any{"ERR_NOT_FOUND"}, nil
	}
	d, err := decodeRedisDelivery(did, raw)
	if err != nil {
		return []any{"ERR_CORRUPTED_STATE"}, nil
	}
	if d.Status != DeliverySending {
		return []any{"ERR_INVALID_STATE"}, nil
	}
	if d.Owner != owner || d.ClaimToken != token {
		return []any{"ERR_CLAIM_CONFLICT"}, nil
	}

	d.Status = DeliveryRetry
	d.NextAttemptMS = nextAtt
	d.LastError = reason
	d.ClaimToken = ""
	d.ClaimExpiresMS = 0
	d.UpdatedAtMS = serverNowMS

	delHash[did] = encodeRedisDelivery(d)
	m.zsetLocked(pendingKey)[did] = nextAtt
	return []any{"OK"}, nil
}

func (m *MockRedisClient) evalDeadLetterDeliveryLocked(keys []string, args []any) (any, error) {
	if len(keys) < 2 || len(args) < 4 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	deliveryKey, pendingKey := keys[0], keys[1]
	did := toString(args[0])
	owner := toString(args[1])
	token := toString(args[2])
	reason := toString(args[3])
	if did == "" || owner == "" || token == "" {
		return []any{"ERR_INVALID_ARG"}, nil
	}

	serverNowMS := m.serverNowMSLocked()
	delHash := m.hashes[deliveryKey]
	if delHash == nil {
		return []any{"ERR_NOT_FOUND"}, nil
	}
	raw, exists := delHash[did]
	if !exists {
		return []any{"ERR_NOT_FOUND"}, nil
	}
	d, err := decodeRedisDelivery(did, raw)
	if err != nil {
		return []any{"ERR_CORRUPTED_STATE"}, nil
	}
	if d.Status != DeliverySending {
		return []any{"ERR_INVALID_STATE"}, nil
	}
	if d.Owner != owner || d.ClaimToken != token {
		return []any{"ERR_CLAIM_CONFLICT"}, nil
	}

	d.Status = DeliveryDead
	d.LastError = reason
	d.ClaimToken = ""
	d.ClaimExpiresMS = 0
	d.UpdatedAtMS = serverNowMS

	delHash[did] = encodeRedisDelivery(d)
	if pz := m.zsets[pendingKey]; pz != nil {
		delete(pz, did)
	}
	return []any{"OK"}, nil
}

func (m *MockRedisClient) evalListDueDeliveriesLocked(keys []string, args []any) (any, error) {
	if len(keys) < 2 || len(args) < 2 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	deliveryKey, pendingKey := keys[0], keys[1]
	nowMS, err1 := toInt64(args[0])
	limit, err2 := toInt64(args[1])
	if err1 != nil || err2 != nil || nowMS < 0 || limit <= 0 {
		return []any{"ERR_INVALID_ARG"}, nil
	}
	pz := m.zsets[pendingKey]
	dh := m.hashes[deliveryKey]
	if len(pz) == 0 || len(dh) == 0 {
		return []any{}, nil
	}
	type item struct {
		did   string
		score int64
	}
	var due []item
	for did, score := range pz {
		if score <= nowMS {
			due = append(due, item{did: did, score: score})
		}
	}
	sort.Slice(due, func(i, j int) bool {
		if due[i].score != due[j].score {
			return due[i].score < due[j].score
		}
		return due[i].did < due[j].did
	})
	if int64(len(due)) > limit {
		due = due[:limit]
	}
	out := make([]any, 0, len(due)*2)
	for _, it := range due {
		if raw, ok := dh[it.did]; ok {
			if d, err := decodeRedisDelivery(it.did, raw); err == nil {
				out = append(out, it.did, d.ExecutionID)
			}
		}
	}
	return out, nil
}

func sortedMapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
