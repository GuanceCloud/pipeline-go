// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package state

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// liveRESP2Client is a zero-dependency thread-safe RESP2 client used exclusively
// by integration tests when ARBITER_TEST_REDIS_ADDR is set (e.g., ephemeral redis:7-alpine).
type liveRESP2Client struct {
	addr string
	mu   sync.Mutex
	conn net.Conn
	r    *bufio.Reader
	w    *bufio.Writer
}

func newLiveRESP2Client(t *testing.T, addr string) *liveRESP2Client {
	t.Helper()
	c := &liveRESP2Client{addr: addr}
	require.NoError(t, c.connect())
	t.Cleanup(func() {
		c.close()
	})
	return c
}

func uniqueTestRedisPrefix(tag string) string {
	return fmt.Sprintf("arb_t_%s_%s", tag, randomHexBytes(6))
}

func (c *liveRESP2Client) connect() error {
	conn, err := net.DialTimeout("tcp", c.addr, 3*time.Second)
	if err != nil {
		return err
	}
	c.conn = conn
	c.r = bufio.NewReaderSize(conn, 64*1024)
	c.w = bufio.NewWriterSize(conn, 64*1024)
	return nil
}

func (c *liveRESP2Client) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
}

func (c *liveRESP2Client) do(ctx context.Context, args ...string) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		if err := c.connect(); err != nil {
			return nil, err
		}
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = c.conn.SetDeadline(deadline)
	} else {
		_ = c.conn.SetDeadline(time.Now().Add(10 * time.Second))
	}

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&buf, "$%d\r\n%s\r\n", len(a), a)
	}
	if _, err := c.w.Write(buf.Bytes()); err != nil {
		_ = c.conn.Close()
		c.conn = nil
		return nil, err
	}
	if err := c.w.Flush(); err != nil {
		_ = c.conn.Close()
		c.conn = nil
		return nil, err
	}
	return readRESP2(c.r)
}

func readRESP2(r *bufio.Reader) (any, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 3 || !strings.HasSuffix(line, "\r\n") {
		return nil, fmt.Errorf("malformed RESP2 line: %q", line)
	}
	prefix := line[0]
	body := line[1 : len(line)-2]

	switch prefix {
	case '+':
		return body, nil
	case '-':
		return nil, errors.New(body)
	case ':':
		return strconv.ParseInt(body, 10, 64)
	case '$':
		n, err := strconv.Atoi(body)
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		data := make([]byte, n+2)
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, err
		}
		return string(data[:n]), nil
	case '*':
		n, err := strconv.Atoi(body)
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		arr := make([]any, n)
		for i := 0; i < n; i++ {
			v, err := readRESP2(r)
			if err != nil {
				return nil, err
			}
			arr[i] = v
		}
		return arr, nil
	default:
		return nil, fmt.Errorf("unknown RESP2 prefix %q", prefix)
	}
}

func (c *liveRESP2Client) Eval(ctx context.Context, script string, keys []string, args ...any) (any, error) {
	// Verify zero CROSSSLOT across keys even against standalone Redis.
	if len(keys) > 0 {
		tag0, ok0 := ExtractRedisHashTag(keys[0])
		if !ok0 || tag0 == "" {
			return nil, fmt.Errorf("live redis test: missing hash tag on key %q", keys[0])
		}
		for _, k := range keys[1:] {
			tagK, okK := ExtractRedisHashTag(k)
			if !okK || tagK != tag0 {
				return nil, fmt.Errorf("CROSSSLOT keys %q and %q have different hash tags", keys[0], k)
			}
		}
	}

	cmd := make([]string, 0, 3+len(keys)+len(args))
	cmd = append(cmd, "EVAL", script, strconv.Itoa(len(keys)))
	cmd = append(cmd, keys...)
	for _, a := range args {
		switch v := a.(type) {
		case string:
			cmd = append(cmd, v)
		case []byte:
			cmd = append(cmd, string(v))
		case int:
			cmd = append(cmd, strconv.Itoa(v))
		case int64:
			cmd = append(cmd, strconv.FormatInt(v, 10))
		case uint64:
			cmd = append(cmd, strconv.FormatUint(v, 10))
		default:
			cmd = append(cmd, fmt.Sprint(v))
		}
	}
	return c.do(ctx, cmd...)
}

// WipePrefix safely removes only keys matching "<prefix>:*" using SCAN+DEL.
// FLUSHDB is only permitted when ARBITER_TEST_REDIS_ALLOW_FLUSH=1 is explicitly set.
func (c *liveRESP2Client) WipePrefix(t *testing.T, prefix string) {
	t.Helper()
	if prefix == "" {
		require.Equal(t, "1", os.Getenv("ARBITER_TEST_REDIS_ALLOW_FLUSH"), "refusing FLUSHDB without ARBITER_TEST_REDIS_ALLOW_FLUSH=1")
		_, err := c.do(context.Background(), "FLUSHDB")
		require.NoError(t, err)
		return
	}
	ctx := context.Background()
	cursor := "0"
	pattern := prefix + ":*"
	for {
		res, err := c.do(ctx, "SCAN", cursor, "MATCH", pattern, "COUNT", "200")
		require.NoError(t, err)
		arr, ok := res.([]any)
		require.True(t, ok && len(arr) == 2)
		cursor = toString(arr[0])
		keySlice, _ := arr[1].([]any)
		if len(keySlice) > 0 {
			delArgs := make([]string, 0, 1+len(keySlice))
			delArgs = append(delArgs, "DEL")
			for _, k := range keySlice {
				delArgs = append(delArgs, toString(k))
			}
			_, err := c.do(ctx, delArgs...)
			require.NoError(t, err)
		}
		if cursor == "0" {
			break
		}
	}
}

func (c *liveRESP2Client) PTTL(t *testing.T, key string) int64 {
	t.Helper()
	v, err := c.do(context.Background(), "PTTL", key)
	require.NoError(t, err)
	n, ok := v.(int64)
	require.True(t, ok, "expected int64 PTTL, got %T", v)
	return n
}

func (c *liveRESP2Client) HLen(t *testing.T, key string) int64 {
	t.Helper()
	v, err := c.do(context.Background(), "HLEN", key)
	require.NoError(t, err)
	n, ok := v.(int64)
	require.True(t, ok, "expected int64 HLEN, got %T", v)
	return n
}

func (c *liveRESP2Client) ZCard(t *testing.T, key string) int64 {
	t.Helper()
	v, err := c.do(context.Background(), "ZCARD", key)
	require.NoError(t, err)
	n, ok := v.(int64)
	require.True(t, ok, "expected int64 ZCARD, got %T", v)
	return n
}

func (c *liveRESP2Client) HGet(t *testing.T, key, field string) string {
	t.Helper()
	v, err := c.do(context.Background(), "HGET", key, field)
	require.NoError(t, err)
	return toString(v)
}

func TestLiveRedis_AllLuaScriptsBinaryAndHardenedSemantics(t *testing.T) {
	addr := os.Getenv("ARBITER_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("ARBITER_TEST_REDIS_ADDR not set; skipping live Redis Lua 5.1 test")
	}

	cli := newLiveRESP2Client(t, addr)
	prefix := uniqueTestRedisPrefix("live51")
	t.Cleanup(func() { cli.WipePrefix(t, prefix) })

	store := NewRedisStore(cli, WithRedisKeyPrefix(prefix))
	ctx := context.Background()
	part := testPartition("live-lua-51")
	nowMS := time.Now().UnixMilli()

	// 1. Acquire, Renew, Release, Re-acquire (monotonic fence token).
	lease1, err := store.AcquireLease(ctx, part, "w1", 10*time.Second, nowMS)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), lease1.FenceToken)

	renewed1, ok, err := store.RenewLease(ctx, lease1, 20*time.Second)
	require.NoError(t, err)
	assert.True(t, ok)
	require.NotNil(t, renewed1)

	require.NoError(t, store.ReleaseLease(ctx, renewed1))

	lease2, err := store.AcquireLease(ctx, part, "w2", 30*time.Second, nowMS+2000)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), lease2.FenceToken)

	// 2. Binary payload containing null bytes, non-UTF8 bytes, delimiters '|', ':', '\r\n',
	// plus transactional outbox with binary payload and cooldown intent.
	trickyBinary := []byte{0x1f, 0x8b, 0x08, 0x00, 0xff, 0xfe, '|', ':', '\r', '\n', 0x00, 0x7f, 0x80}
	res, err := store.Commit(ctx, CommitRequest{
		Lease:       lease2,
		ExecutionID: "live-exec-1",
		DedupKey:    "live-dedup-1",
		Mutations: []Mutation{
			{
				Kind:      OpPut,
				Namespace: "rule:live",
				Key:       "bin:key|with:delims",
				Value:     trickyBinary,
				ValueType: "gzip_blob",
				TTLMode:   TTLFixed,
				TTLMS:     60_000,
			},
		},
		Cooldowns: []CooldownIntent{
			{RuleID: "r1", DimKey: "k=v", KeepaliveSec: 120, TriggerMS: nowMS + 2000, Ordinal: 0},
			{RuleID: "r1", DimKey: "k=v", KeepaliveSec: 120, TriggerMS: nowMS + 2000, Ordinal: 1},
		},
		Outbox: []OutboxItem{
			{OutputID: "out-0", Kind: "signal", Payload: trickyBinary, Ordinal: 0},
			{OutputID: "out-1-suppressed", Kind: "signal", Payload: []byte("suppressed"), Ordinal: 1},
		},
		NextWatermarkMS:   nowMS + 2000,
		NextCursor:        "cur-live-1",
		AdvanceCheckpoint: true,
		NowMS:             nowMS + 2000,
	})
	require.NoError(t, err)
	assert.False(t, res.AlreadyCommitted)
	assert.Equal(t, 1, res.WrittenKeys)
	assert.False(t, res.FilteredOrdinals[0])
	assert.True(t, res.FilteredOrdinals[1])
	require.Len(t, res.CommittedOutbox, 1)
	assert.Equal(t, "out-0", res.CommittedOutbox[0].OutputID)
	assert.Equal(t, trickyBinary, res.CommittedOutbox[0].Payload)

	// 3. P0-01: data_key, ttl_key, meta_key, ver_key MUST NOT have whole-key PEXPIRE (PTTL == -1)!
	metaKey, dataKey, execKey, dedupKey, cooldownKey, ttlKey := store.partitionKeys(part)
	verKey, execTTLKey, dedupTTLKey, cdTTLKey := store.extraPartitionKeys(part)
	assert.Equal(t, int64(-1), cli.PTTL(t, metaKey), "meta key must remain persistent")
	assert.Equal(t, int64(-1), cli.PTTL(t, dataKey), "data key must NOT use whole-key PEXPIRE")
	assert.Equal(t, int64(-1), cli.PTTL(t, ttlKey), "ttl zset must NOT use whole-key PEXPIRE")
	assert.Equal(t, int64(-1), cli.PTTL(t, verKey), "version sequence key must remain persistent")
	assert.Equal(t, int64(1), cli.ZCard(t, ttlKey))
	assert.Equal(t, int64(1), cli.ZCard(t, execTTLKey))
	assert.Equal(t, int64(1), cli.ZCard(t, dedupTTLKey))
	assert.Equal(t, int64(1), cli.ZCard(t, cdTTLKey))
	assert.Equal(t, int64(1), cli.HLen(t, execKey))
	assert.Equal(t, int64(1), cli.HLen(t, dedupKey))
	assert.Equal(t, int64(1), cli.HLen(t, cooldownKey))

	// 4. P0-02 & P1-06: Future-clock Replay read MUST NOT delete production data,
	// and LuaGetState returns {0} (non-nil RESP2 array!) for absent/expired keys.
	_, err = store.Get(ctx, part, "rule:live", "bin:key|with:delims", nowMS+86_400_000)
	assert.ErrorIs(t, err, ErrKeyNotFound)
	mFuture, err := store.MGet(ctx, part, "rule:live", []string{"bin:key|with:delims"}, nowMS+86_400_000)
	require.NoError(t, err)
	assert.Empty(t, mFuture)
	assert.Equal(t, int64(1), cli.HLen(t, dataKey), "future-clock read must NEVER delete production record")
	assert.Equal(t, int64(1), cli.ZCard(t, ttlKey), "future-clock read must NEVER mutate ttl index")
	assert.Equal(t, "1", cli.HGet(t, metaKey, "active_keys"), "future-clock read must NEVER decrement active_keys")

	// Direct LuaGetState check: returns {0} array (never RESP2 nil).
	rawMiss, err := cli.Eval(ctx, LuaGetState, []string{dataKey}, encodeRedisField("rule:live", "missing"), strconv.FormatInt(nowMS+3000, 10))
	require.NoError(t, err)
	assert.Equal(t, []any{int64(0)}, rawMiss)

	// Bit-exact binary readback still works at present time!
	rec, err := store.Get(ctx, part, "rule:live", "bin:key|with:delims", nowMS+3000)
	require.NoError(t, err)
	assert.Equal(t, trickyBinary, rec.Value)
	assert.Equal(t, uint64(1), rec.Version)

	recs, err := store.MGet(ctx, part, "rule:live", []string{"bin:key|with:delims", "missing-key"}, nowMS+3000)
	require.NoError(t, err)
	require.Contains(t, recs, "bin:key|with:delims")
	assert.Equal(t, trickyBinary, recs["bin:key|with:delims"].Value)
	assert.NotContains(t, recs, "missing-key")

	// 5. Verify CheckExecution via LuaCheckExecution.
	committed, err := store.CheckExecution(ctx, part, "live-exec-1")
	require.NoError(t, err)
	assert.True(t, committed)

	// 6. Retry lost-response commit recovers CommittedOutbox identically!
	retryRes, err := store.Commit(ctx, CommitRequest{
		Lease:       lease2,
		ExecutionID: "live-exec-1",
		NowMS:       nowMS + 3000,
	})
	require.NoError(t, err)
	assert.True(t, retryRes.AlreadyCommitted)
	require.Len(t, retryRes.CommittedOutbox, 1)
	assert.Equal(t, trickyBinary, retryRes.CommittedOutbox[0].Payload)

	// 7. ExportPartition -> isolated WipePrefix -> ImportPartition -> verify binary payload,
	// executions, dedups, cooldowns, outbox, and monotonic RecoveryGeneration fencing!
	snap, err := store.ExportPartition(ctx, part, nowMS+4000)
	require.NoError(t, err)
	assert.Equal(t, SnapshotSchemaVersion, snap.SchemaVersion)
	require.Len(t, snap.Records, 1)
	require.Len(t, snap.Executions, 1)
	require.Len(t, snap.Dedups, 1)
	require.Len(t, snap.Cooldowns, 1)
	assert.Equal(t, trickyBinary, snap.Records[0].Value)
	assert.Equal(t, nowMS+2000, snap.WatermarkMS)

	cli.WipePrefix(t, prefix)
	_, err = store.Get(ctx, part, "rule:live", "bin:key|with:delims", nowMS+4000)
	assert.ErrorIs(t, err, ErrKeyNotFound)

	require.NoError(t, store.ImportPartition(ctx, snap, nowMS+4000))
	restored, err := store.Get(ctx, part, "rule:live", "bin:key|with:delims", nowMS+4000)
	require.NoError(t, err)
	assert.Equal(t, trickyBinary, restored.Value)
	assert.Equal(t, uint64(1), restored.Version)

	// Acquire new lease after recovery -> RecoveryGeneration bumped to 1!
	lease3, err := store.AcquireLease(ctx, part, "w2", 30*time.Second, nowMS+4000)
	require.NoError(t, err)
	assert.Equal(t, uint64(3), lease3.FenceToken)
	assert.Equal(t, uint64(1), lease3.RecoveryGeneration)

	// Pre-crash lease with forged matching FenceToken=3 and Owner="w2" but old RecoveryGeneration=0 MUST be fenced!
	forgedPreCrash := lease3.Clone()
	forgedPreCrash.RecoveryGeneration = 0
	_, err = store.Commit(ctx, CommitRequest{
		Lease:       forgedPreCrash,
		ExecutionID: "zombie-commit",
		NowMS:       nowMS + 4100,
	})
	assert.ErrorIs(t, err, ErrFenced)

	// Retrying live-exec-1 after snapshot restore returns AlreadyCommitted + preserved CommittedOutbox!
	postRestoreRetry, err := store.Commit(ctx, CommitRequest{
		Lease:       lease3,
		ExecutionID: "live-exec-1",
		NowMS:       nowMS + 4200,
	})
	require.NoError(t, err)
	assert.True(t, postRestoreRetry.AlreadyCommitted)
	require.Len(t, postRestoreRetry.CommittedOutbox, 1)
	assert.Equal(t, trickyBinary, postRestoreRetry.CommittedOutbox[0].Payload)

	// Cooldown preserved across snapshot restore!
	postRestoreCD, err := store.Commit(ctx, CommitRequest{
		Lease:       lease3,
		ExecutionID: "live-exec-after-restore",
		Cooldowns: []CooldownIntent{
			{RuleID: "r1", DimKey: "k=v", KeepaliveSec: 120, TriggerMS: nowMS + 4300, Ordinal: 0},
		},
		NowMS: nowMS + 4300,
	})
	require.NoError(t, err)
	assert.True(t, postRestoreCD.FilteredOrdinals[0], "cooldown must survive snapshot restore")
}

func TestLiveRedis_P0HardeningSuite(t *testing.T) {
	addr := os.Getenv("ARBITER_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("ARBITER_TEST_REDIS_ADDR not set; skipping live Redis P0 hardening suite")
	}

	ctx := context.Background()

	t.Run("P0-01_DefensiveDataKeyReconciliationAndTTLQuota", func(t *testing.T) {
		cli := newLiveRESP2Client(t, addr)
		prefix := uniqueTestRedisPrefix("p001")
		t.Cleanup(func() { cli.WipePrefix(t, prefix) })

		store := NewRedisStore(cli, WithRedisKeyPrefix(prefix), WithRedisQuota(QuotaConfig{
			MaxKeyBytes:          64,
			MaxValueBytes:        256,
			MaxKeysPerPartition:  1,
			MaxBytesPerPartition: 1024,
		}))
		part := testPartition("p001-reconcile")
		t0 := time.Now().UnixMilli()
		lease, err := store.AcquireLease(ctx, part, "w1", 30*time.Second, t0)
		require.NoError(t, err)

		// Fill the single allowed slot with a short TTL key.
		res, err := store.Commit(ctx, CommitRequest{
			Lease:       lease,
			ExecutionID: "e1",
			Mutations: []Mutation{
				{Kind: OpPut, Namespace: "ns", Key: "k1", Value: []byte("v1"), TTLMode: TTLFixed, TTLMS: 1000},
			},
			NowMS: t0,
		})
		require.NoError(t, err)
		assert.Equal(t, 1, res.ActiveKeys)

		// Simulate external disappearance of data_key while meta_key still holds active_keys=1!
		_, dataKey, _, _, _, ttlKey := store.partitionKeys(part)
		_, err = cli.do(ctx, "DEL", dataKey)
		require.NoError(t, err)
		assert.Equal(t, int64(1), cli.ZCard(t, ttlKey))

		// Next commit MUST reconcile active_keys=0/active_bytes=0, clear stale ttl_key, and succeed!
		res2, err := store.Commit(ctx, CommitRequest{
			Lease:       lease,
			ExecutionID: "e2",
			Mutations: []Mutation{
				{Kind: OpPut, Namespace: "ns", Key: "k2", Value: []byte("v2"), TTLMode: TTLFixed, TTLMS: 1000},
			},
			NowMS: t0 + 100,
		})
		require.NoError(t, err)
		assert.Equal(t, 1, res2.ActiveKeys)
		assert.Equal(t, int64(1), cli.ZCard(t, ttlKey))
	})

	t.Run("P0-08_ValidateBeforeAnyWrite_WrongTypeAndOverflow", func(t *testing.T) {
		cli := newLiveRESP2Client(t, addr)
		prefix := uniqueTestRedisPrefix("p008")
		t.Cleanup(func() { cli.WipePrefix(t, prefix) })

		store := NewRedisStore(cli, WithRedisKeyPrefix(prefix))
		part := testPartition("p008-atomic")
		t0 := time.Now().UnixMilli()
		lease, err := store.AcquireLease(ctx, part, "w1", 30*time.Second, t0)
		require.NoError(t, err)

		// 1. Overflowing ExecutionRetainMS rejected before any Redis write.
		_, err = store.Commit(ctx, CommitRequest{
			Lease:             lease,
			ExecutionID:       "e-overflow",
			ExecutionRetainMS: math.MaxInt64,
			Mutations: []Mutation{
				{Kind: OpPut, Namespace: "ns", Key: "should-not-exist", Value: []byte("bad")},
			},
			NowMS: t0,
		})
		require.Error(t, err)
		_, err = store.Get(ctx, part, "ns", "should-not-exist", t0)
		assert.ErrorIs(t, err, ErrKeyNotFound)

		// 1b. Bypass Go pre-validation and invoke LuaAtomicCommit directly with overflowing retain_ms
		// -> Lua itself MUST reject with ERR_INVALID_TIMESTAMP before executing any write!
		keys := store.allPartitionKeys(part)
		dataKey := keys[1]
		cdKey := keys[4]
		rawReply, err := cli.Eval(ctx, LuaAtomicCommit,
			keys,
			lease.Owner, strconv.FormatUint(lease.FenceToken, 10), strconv.FormatUint(lease.RecoveryGeneration, 10),
			strconv.FormatInt(t0, 10), "raw-ovf", "", strconv.FormatInt(maxSafeLuaInt, 10),
			"0", "0", "", "512", "65536", "50000", "67108864", strconv.Itoa(DefaultMaxOutboxItemBytes),
			"0", "0", "0", "0", "0", "0", "", "1", "0", "0", strconv.FormatInt(t0, 10),
			"put", "ns", "raw-should-not-exist", "0", "0", "bad", "string", "none", "0", "0",
		)
		require.NoError(t, err)
		assert.Equal(t, []any{"ERR_INVALID_TIMESTAMP"}, rawReply)
		assert.Equal(t, int64(0), cli.HLen(t, dataKey))

		// 2. Corrupt cooldown_key to a STRING (WRONGTYPE) -> Lua MUST fail before mutating data_key!
		_, err = cli.do(ctx, "SET", cdKey, "corrupted-string-type")
		require.NoError(t, err)

		_, err = store.Commit(ctx, CommitRequest{
			Lease:       lease,
			ExecutionID: "e-wrongtype",
			Mutations: []Mutation{
				{Kind: OpPut, Namespace: "ns", Key: "k-atomic", Value: []byte("must-not-write")},
			},
			Cooldowns: []CooldownIntent{
				{RuleID: "r1", DimKey: "d1", KeepaliveSec: 60, TriggerMS: t0, Ordinal: 0},
			},
			NowMS: t0,
		})
		require.ErrorIs(t, err, ErrStorageUnavailable)
		assert.Equal(t, int64(0), cli.HLen(t, dataKey), "WRONGTYPE on cooldown_key must leave ZERO partial writes in data_key")
	})

	t.Run("P1-05_LargeSafeIntegersNoScientificNotation", func(t *testing.T) {
		cli := newLiveRESP2Client(t, addr)
		prefix := uniqueTestRedisPrefix("p105")
		t.Cleanup(func() { cli.WipePrefix(t, prefix) })

		store := NewRedisStore(cli, WithRedisKeyPrefix(prefix))
		part := testPartition("p105-bigint")
		t0 := int64(1_700_000_000_000)

		// 1e14 causes Lua 5.1 tostring() to emit "1e+14", which breaks Go ParseUint!
		const bigVer uint64 = 100_000_000_000_000
		snap := &PartitionSnapshot{
			SchemaVersion: SnapshotSchemaVersion,
			Partition:     part,
			FenceToken:    bigVer,
			WatermarkMS:   t0,
			Records: []Record{
				{
					Namespace:   "ns",
					Key:         "big",
					Value:       []byte("v1"),
					Version:     bigVer,
					TTLMode:     TTLNone,
					UpdatedAtMS: t0,
				},
			},
			CreatedAtMS: t0,
		}
		require.NoError(t, store.ImportPartition(ctx, snap, t0))

		lease, err := store.AcquireLease(ctx, part, "w1", 30*time.Second, t0)
		require.NoError(t, err)
		assert.Equal(t, bigVer+1, lease.FenceToken)

		_, err = store.Commit(ctx, CommitRequest{
			Lease:       lease,
			ExecutionID: "e-big-1",
			Mutations: []Mutation{
				{Kind: OpCAS, Namespace: "ns", Key: "big", ExpectedVersion: bigVer, Value: []byte("v2")},
			},
			NowMS: t0,
		})
		require.NoError(t, err)

		rec, err := store.Get(ctx, part, "ns", "big", t0)
		require.NoError(t, err)
		assert.Equal(t, bigVer+1, rec.Version)
		assert.Equal(t, []byte("v2"), rec.Value)
	})

	t.Run("P1-01_P1-02_CheckExecutionFieldRetentionAndBoundedGC", func(t *testing.T) {
		cli := newLiveRESP2Client(t, addr)
		prefix := uniqueTestRedisPrefix("p101")
		t.Cleanup(func() { cli.WipePrefix(t, prefix) })

		vc := execctx.NewVirtualClock(time.UnixMilli(5_000_000))
		store := NewRedisStore(cli, WithRedisKeyPrefix(prefix), WithRedisClock(vc))
		part := testPartition("p101-gc")
		lease, err := store.AcquireLease(ctx, part, "w1", 10*time.Minute, 0)
		require.NoError(t, err)

		// Commit E1 with 1s retention + 1s cooldown, E2 with 24h retention.
		_, err = store.Commit(ctx, CommitRequest{
			Lease:             lease,
			ExecutionID:       "e-short",
			DedupKey:          "d-short",
			ExecutionRetainMS: 1_000,
			Cooldowns: []CooldownIntent{
				{RuleID: "r1", DimKey: "short", KeepaliveSec: 1, TriggerMS: vc.Now().UnixMilli(), Ordinal: 0},
			},
		})
		require.NoError(t, err)

		_, err = store.Commit(ctx, CommitRequest{
			Lease:             lease,
			ExecutionID:       "e-long",
			DedupKey:          "d-long",
			ExecutionRetainMS: 86_400_000,
		})
		require.NoError(t, err)

		vc.Advance(2 * time.Second)
		seenShort, err := store.CheckExecution(ctx, part, "e-short")
		require.NoError(t, err)
		assert.False(t, seenShort, "e-short must expire after 2s even while e-long has 24h retention")

		seenLong, err := store.CheckExecution(ctx, part, "e-long")
		require.NoError(t, err)
		assert.True(t, seenLong)

		// Next Commit triggers bounded GC on exec/dedup/cooldown hashes!
		_, err = store.Commit(ctx, CommitRequest{
			Lease:       lease,
			ExecutionID: "e-gc-trigger",
		})
		require.NoError(t, err)

		_, _, execKey, dedupKey, cdKey, _ := store.partitionKeys(part)
		assert.Equal(t, int64(2), cli.HLen(t, execKey), "expired e-short must be GC'd from exec hash")
		assert.Equal(t, int64(1), cli.HLen(t, dedupKey), "expired d-short must be GC'd from dedup hash")
		assert.Equal(t, int64(0), cli.HLen(t, cdKey), "expired short cooldown must be GC'd from cooldown hash")
	})
}
