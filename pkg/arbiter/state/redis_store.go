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
	"time"

	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/execctx"
)

// RedisClient is the minimal script-execution interface required by RedisStore.
// Adapters for go-redis, rueidis, redigo, or MockRedisClient satisfy this interface cleanly.
type RedisClient interface {
	Eval(ctx context.Context, script string, keys []string, args ...any) (any, error)
}

// Atomic Lua scripts executed by RedisStore.
// All keys passed into every script share the partition's Redis Cluster Hash Tag {ws:rule:part:epoch},
// ensuring single-slot atomicity with zero CROSSSLOT errors in Redis Cluster deployments.
// Every integer written to Redis is formatted via string.format('%.0f', n) within the exact
// Lua 5.1 53-bit safe integer range (<= 9007199254740991) so scientific notation can never occur.
const (
	// LuaAcquireLease atomically acquires an exclusive fenced lease when no unexpired lease exists.
	// Uses Redis server TIME (decoupled from execCtx.NowMS) for lease expiry and fencing.
	// KEYS[1]: metaKey
	// ARGV[1]: owner, ARGV[2]: ttl_ms
	LuaAcquireLease = `
local MAX_SAFE_INT = 9007199254740991
local function fmt_int(n)
  if n == 0 then return '0' end
  return string.format('%.0f', n)
end
local function is_safe_int(n)
  return n ~= nil and n == n and n ~= math.huge and n ~= -math.huge and math.floor(n) == n and n >= -MAX_SAFE_INT and n <= MAX_SAFE_INT
end
local function is_nonneg_int(n)
  return is_safe_int(n) and n >= 0
end
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end
local function parse_nonneg(raw, def)
  if not raw or raw == false or raw == '' then return def, true end
  local n = tonumber(raw)
  if not is_nonneg_int(n) then return 0, false end
  return n, true
end
local function parse_signed(raw, def)
  if not raw or raw == false or raw == '' then return def, true end
  local n = tonumber(raw)
  if not is_safe_int(n) then return 0, false end
  return n, true
end

local meta = KEYS[1]
if not check_type(meta, 'hash') then
  return {'ERR_CORRUPTED_STATE'}
end

local owner = ARGV[1]
local ttl_ms = tonumber(ARGV[2])
if not owner or owner == '' or not is_nonneg_int(ttl_ms) or ttl_ms <= 0 then
  return {'ERR_INVALID_ARG'}
end

local t = redis.call('TIME')
local server_now_ms = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
if not is_nonneg_int(server_now_ms) then
  return {'ERR_INVALID_TIMESTAMP'}
end
local next_exp = server_now_ms + ttl_ms
if not is_nonneg_int(next_exp) then
  return {'ERR_INVALID_TIMESTAMP'}
end

local vals = redis.call('HMGET', meta, 'owner', 'expires_at_ms', 'fence_token', 'watermark_ms', 'cursor', 'recovery_generation')
local cur_owner = vals[1]
local cur_exp, ok1 = parse_nonneg(vals[2], 0)
local cur_fence, ok2 = parse_nonneg(vals[3], 0)
local cur_wm, ok3 = parse_signed(vals[4], 0)
local cur_cursor = vals[5] or ''
local cur_gen, ok4 = parse_nonneg(vals[6], 0)
if not (ok1 and ok2 and ok3 and ok4) then
  return {'ERR_CORRUPTED_STATE'}
end

if cur_owner and cur_owner ~= '' and server_now_ms < cur_exp then
  return {'ERR_FENCED'}
end
if cur_fence >= MAX_SAFE_INT then
  return {'ERR_OVERFLOW'}
end

local next_fence = cur_fence + 1
redis.call('HSET', meta,
  'fence_token', fmt_int(next_fence),
  'recovery_generation', fmt_int(cur_gen),
  'owner', owner,
  'expires_at_ms', fmt_int(next_exp),
  'watermark_ms', fmt_int(cur_wm),
  'cursor', cur_cursor
)
return {'OK', fmt_int(next_fence), fmt_int(next_exp), fmt_int(cur_wm), cur_cursor, fmt_int(cur_gen)}
`

	// LuaRenewLease extends an active lease if owner, fence_token, and recovery_generation match
	// and the lease is unexpired against Redis server TIME. Never shortens an existing lease expiry.
	// KEYS[1]: metaKey
	// ARGV[1]: owner, ARGV[2]: fence_token, ARGV[3]: ttl_ms, ARGV[4]: recovery_gen (optional)
	LuaRenewLease = `
local MAX_SAFE_INT = 9007199254740991
local function fmt_int(n)
  if n == 0 then return '0' end
  return string.format('%.0f', n)
end
local function is_safe_int(n)
  return n ~= nil and n == n and n ~= math.huge and n ~= -math.huge and math.floor(n) == n and n >= -MAX_SAFE_INT and n <= MAX_SAFE_INT
end
local function is_nonneg_int(n)
  return is_safe_int(n) and n >= 0
end
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end
local function parse_nonneg(raw, def)
  if not raw or raw == false or raw == '' then return def, true end
  local n = tonumber(raw)
  if not is_nonneg_int(n) then return 0, false end
  return n, true
end
local function parse_signed(raw, def)
  if not raw or raw == false or raw == '' then return def, true end
  local n = tonumber(raw)
  if not is_safe_int(n) then return 0, false end
  return n, true
end

local meta = KEYS[1]
if not check_type(meta, 'hash') then
  return {'ERR_CORRUPTED_STATE'}
end

local owner = ARGV[1]
local fence = tonumber(ARGV[2])
local ttl_ms = tonumber(ARGV[3])
local req_gen = 0
if ARGV[4] and ARGV[4] ~= '' then
  req_gen = tonumber(ARGV[4])
end
if not owner or owner == '' or not is_nonneg_int(fence) or not is_nonneg_int(ttl_ms) or ttl_ms <= 0 or not is_nonneg_int(req_gen) then
  return {'ERR_INVALID_ARG'}
end

local t = redis.call('TIME')
local server_now_ms = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
if not is_nonneg_int(server_now_ms) then
  return {'ERR_INVALID_TIMESTAMP'}
end
local cand_exp = server_now_ms + ttl_ms
if not is_nonneg_int(cand_exp) then
  return {'ERR_INVALID_TIMESTAMP'}
end

local vals = redis.call('HMGET', meta, 'owner', 'expires_at_ms', 'fence_token', 'watermark_ms', 'cursor', 'recovery_generation')
local cur_owner = vals[1]
local cur_exp, ok1 = parse_nonneg(vals[2], 0)
local cur_fence, ok2 = parse_nonneg(vals[3], 0)
local cur_wm, ok3 = parse_signed(vals[4], 0)
local cur_cursor = vals[5] or ''
local cur_gen, ok4 = parse_nonneg(vals[6], 0)
if not (ok1 and ok2 and ok3 and ok4) then
  return {'ERR_CORRUPTED_STATE'}
end

if cur_owner == owner and cur_fence == fence and cur_gen == req_gen and server_now_ms < cur_exp then
  local next_exp = cand_exp
  if next_exp < cur_exp then
    next_exp = cur_exp
  end
  redis.call('HSET', meta, 'expires_at_ms', fmt_int(next_exp))
  return {1, fmt_int(next_exp), fmt_int(cur_wm), cur_cursor, fmt_int(cur_gen)}
end
return {0}
`

	// LuaGetLifecycleState returns {lifecycle_state, recovery_generation} from metaKey.
	// KEYS[1]: metaKey
	LuaGetLifecycleState = `
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end
local meta = KEYS[1]
if not check_type(meta, 'hash') then
  return {'ERR_CORRUPTED_STATE'}
end
local vals = redis.call('HMGET', meta, 'lifecycle_state', 'recovery_generation')
local st = vals[1]
if not st or st == false or st == '' then st = 'UNINITIALIZED' end
local gen = vals[2]
if not gen or gen == false or gen == '' then gen = '0' end
return {st, gen}
`

	// LuaSetLifecycleState sets lifecycle_state and monotonically raises recovery_generation if > 0.
	// KEYS[1]: metaKey
	// ARGV[1]: lifecycle_state, ARGV[2]: recovery_gen (optional)
	LuaSetLifecycleState = `
local MAX_SAFE_INT = 9007199254740991
local function fmt_int(n)
  if n == 0 then return '0' end
  return string.format('%.0f', n)
end
local function is_nonneg_int(n)
  return n ~= nil and n == n and n ~= math.huge and n ~= -math.huge and math.floor(n) == n and n >= 0 and n <= MAX_SAFE_INT
end
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end
local meta = KEYS[1]
if not check_type(meta, 'hash') then
  return {'ERR_CORRUPTED_STATE'}
end
local st = ARGV[1]
local req_gen = 0
if ARGV[2] and ARGV[2] ~= '' then
  req_gen = tonumber(ARGV[2])
end
if not st or st == '' or not is_nonneg_int(req_gen) then
  return {'ERR_INVALID_ARG'}
end
local cur_gen = tonumber(redis.call('HGET', meta, 'recovery_generation')) or 0
if req_gen > cur_gen then
  redis.call('HSET', meta, 'lifecycle_state', st, 'recovery_generation', fmt_int(req_gen))
else
  redis.call('HSET', meta, 'lifecycle_state', st)
end
return {'OK'}
`

	// LuaReleaseLease releases a lease held by (owner, fence_token, recovery_generation)
	// while keeping fence_token and recovery_generation monotonic.
	// KEYS[1]: metaKey
	// ARGV[1]: owner, ARGV[2]: fence_token, ARGV[3]: recovery_gen (optional)
	LuaReleaseLease = `
local MAX_SAFE_INT = 9007199254740991
local function is_nonneg_int(n)
  return n ~= nil and n == n and n ~= math.huge and n ~= -math.huge and math.floor(n) == n and n >= 0 and n <= MAX_SAFE_INT
end
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end
local function parse_nonneg(raw, def)
  if not raw or raw == false or raw == '' then return def, true end
  local n = tonumber(raw)
  if not is_nonneg_int(n) then return 0, false end
  return n, true
end

local meta = KEYS[1]
if not check_type(meta, 'hash') then
  return {'ERR_CORRUPTED_STATE'}
end

local owner = ARGV[1]
local fence = tonumber(ARGV[2])
local req_gen = 0
if ARGV[3] and ARGV[3] ~= '' then
  req_gen = tonumber(ARGV[3])
end
if not is_nonneg_int(fence) or not is_nonneg_int(req_gen) then
  return {'ERR_INVALID_ARG'}
end

local vals = redis.call('HMGET', meta, 'owner', 'fence_token', 'recovery_generation')
local cur_owner = vals[1]
local cur_fence, ok1 = parse_nonneg(vals[2], 0)
local cur_gen, ok2 = parse_nonneg(vals[3], 0)
if not (ok1 and ok2) then
  return {'ERR_CORRUPTED_STATE'}
end

if not cur_owner or cur_owner == '' then
  return {'OK'}
end
if cur_owner == owner and cur_fence == fence and cur_gen == req_gen then
  redis.call('HSET', meta, 'owner', '', 'expires_at_ms', '0')
  return {'OK'}
end
return {'ERR_FENCED'}
`

	// LuaCheckExecution is a pure read-only check for whether execution_id is retained and unexpired at now_ms.
	// KEYS[1]: execKey
	// ARGV[1]: execution_id, ARGV[2]: now_ms
	LuaCheckExecution = `
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end

local exec_key = KEYS[1]
if not check_type(exec_key, 'hash') then
  return {'ERR_CORRUPTED_STATE'}
end
local exec_id = ARGV[1]
local now_ms = tonumber(ARGV[2]) or 0

local raw = redis.call('HGET', exec_key, exec_id)
if not raw then
  return 0
end
local p1 = string.find(raw, '|', 1, true)
if p1 then
  local retain_until = tonumber(string.sub(raw, 1, p1 - 1)) or 0
  if now_ms > 0 and now_ms >= retain_until then
    return 0
  end
end
return 1
`

	// LuaGetState is a PURE READ-ONLY single-key lookup returning {0} (absent/expired)
	// or {1, raw} (live record), so RESP2 adapters never confuse missing keys with redis.Nil.
	// Physical expiry cleanup occurs exclusively inside lease-fenced LuaAtomicCommit.
	// KEYS[1]: dataKey
	// ARGV[1]: encoded_field, ARGV[2]: now_ms
	LuaGetState = `
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end

local function parse_exp(raw)
  local p1 = string.find(raw, '|', 1, true)
  local p2 = p1 and string.find(raw, '|', p1 + 1, true)
  local p3 = p2 and string.find(raw, '|', p2 + 1, true)
  if not p3 then return 0, false end
  local exp = tonumber(string.sub(raw, p2 + 1, p3 - 1))
  if exp == nil then return 0, false end
  return exp, true
end

local data_key = KEYS[1]
if not check_type(data_key, 'hash') then
  return {'ERR_CORRUPTED_STATE'}
end
local field = ARGV[1]
local now_ms = tonumber(ARGV[2]) or 0

local raw = redis.call('HGET', data_key, field)
if not raw then
  return {0}
end
local exp, ok = parse_exp(raw)
if not ok then
  return {'ERR_CORRUPTED_STATE'}
end
if exp > 0 and now_ms >= exp then
  return {0}
end
return {1, raw}
`

	// LuaMGetState is a PURE READ-ONLY multi-key lookup returning a positional array of raw
	// records or false placeholders for absent/expired entries (never mutating production data).
	// KEYS[1]: dataKey
	// ARGV[1]: now_ms, ARGV[2..N]: encoded_fields
	LuaMGetState = `
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end

local function parse_exp(raw)
  local p1 = string.find(raw, '|', 1, true)
  local p2 = p1 and string.find(raw, '|', p1 + 1, true)
  local p3 = p2 and string.find(raw, '|', p2 + 1, true)
  if not p3 then return 0, false end
  local exp = tonumber(string.sub(raw, p2 + 1, p3 - 1))
  if exp == nil then return 0, false end
  return exp, true
end

local data_key = KEYS[1]
if not check_type(data_key, 'hash') then
  return {'ERR_CORRUPTED_STATE'}
end
local now_ms = tonumber(ARGV[1]) or 0

local out = {}
for i = 2, #ARGV do
  local raw = redis.call('HGET', data_key, ARGV[i])
  if not raw then
    out[i - 1] = false
  else
    local exp, ok = parse_exp(raw)
    if not ok then
      return {'ERR_CORRUPTED_STATE'}
    end
    if exp > 0 and now_ms >= exp then
      out[i - 1] = false
    else
      out[i - 1] = raw
    end
  end
end
return out
`

	// LuaAtomicCommit atomically validates ALL key types, integer/timestamp bounds, lease fencing,
	// READY sentinel, expected watermark/revision CAS, recovery generation, execution/dedup idempotency,
	// per-key CAS (including CAS-delete), monotonic per-key versions, quotas, cooldowns, transactional
	// outbox (independent OutboxMaxItemBytes), and coalesced callback DeliveryItem BEFORE executing
	// a single write command.
	//
	// KEYS[1..12]: metaKey, dataKey, execKey, dedupKey, cooldownKey, ttlKey, verKey, execTTLKey, dedupTTLKey, cooldownTTLKey, deliveryKey, pendingDeliveryKey
	LuaAtomicCommit = `
local MAX_SAFE_INT = 9007199254740991
local MAX_VTYPE_BYTES = 256
local DATA_GC_BATCH = 256
local MAX_DATA_GC_BATCHES = 16
local AUX_GC_BATCH = 128

local function fmt_int(n)
  if n == 0 then return '0' end
  return string.format('%.0f', n)
end
local function is_safe_int(n)
  return n ~= nil and n == n and n ~= math.huge and n ~= -math.huge and math.floor(n) == n and n >= -MAX_SAFE_INT and n <= MAX_SAFE_INT
end
local function is_nonneg_int(n)
  return is_safe_int(n) and n >= 0
end
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end
local function parse_nonneg(raw, def)
  if not raw or raw == false or raw == '' then return def, true end
  local n = tonumber(raw)
  if not is_nonneg_int(n) then return 0, false end
  return n, true
end
local function parse_signed(raw, def)
  if not raw or raw == false or raw == '' then return def, true end
  local n = tonumber(raw)
  if not is_safe_int(n) then return 0, false end
  return n, true
end
local function encode_field(ns, k)
  return fmt_int(#ns) .. ':' .. ns .. ':' .. k
end
local function split_field(f)
  local sep = string.find(f, ':', 1, true)
  if not sep or sep <= 1 then return nil, nil end
  local nslen = tonumber(string.sub(f, 1, sep - 1))
  if not is_nonneg_int(nslen) or nslen > #f - sep - 1 then return nil, nil end
  if string.byte(f, sep + nslen + 1) ~= 58 then return nil, nil end
  return string.sub(f, sep + 1, sep + nslen), string.sub(f, sep + nslen + 2)
end
local function read_lp(s, pos)
  local p = string.find(s, '|', pos, true)
  if not p then return nil, nil end
  local n = tonumber(string.sub(s, pos, p - 1))
  if not is_nonneg_int(n) then return nil, nil end
  local end_idx = p + n
  if end_idx + 1 > #s or string.byte(s, end_idx + 1) ~= 124 then return nil, nil end
  return string.sub(s, p + 1, end_idx), end_idx + 2
end
local function parse_record(raw)
  if not raw then return nil end
  local p1 = string.find(raw, '|', 1, true)
  local p2 = p1 and string.find(raw, '|', p1 + 1, true)
  local p3 = p2 and string.find(raw, '|', p2 + 1, true)
  local p4 = p3 and string.find(raw, '|', p3 + 1, true)
  local p5 = p4 and string.find(raw, '|', p4 + 1, true)
  if not p5 then return nil end
  local ver = tonumber(string.sub(raw, 1, p1 - 1))
  local mode = string.sub(raw, p1 + 1, p2 - 1)
  local exp = tonumber(string.sub(raw, p2 + 1, p3 - 1))
  local upd = tonumber(string.sub(raw, p3 + 1, p4 - 1))
  local vtlen = tonumber(string.sub(raw, p4 + 1, p5 - 1))
  if not (is_nonneg_int(ver) and is_nonneg_int(exp) and is_nonneg_int(upd) and is_nonneg_int(vtlen)) then
    return nil
  end
  if vtlen > #raw - p5 - 1 or string.byte(raw, p5 + vtlen + 1) ~= 124 then
    return nil
  end
  local vtype = string.sub(raw, p5 + 1, p5 + vtlen)
  local val = string.sub(raw, p5 + vtlen + 2)
  return { ver = ver, mode = mode, exp = exp, upd = upd, vtype = vtype, val = val }
end
local function encode_record(ver, mode, exp, upd, vtype, val)
  return fmt_int(ver) .. '|' .. mode .. '|' .. fmt_int(exp) .. '|' .. fmt_int(upd) .. '|' .. fmt_int(#vtype) .. '|' .. vtype .. '|' .. val
end
local function encode_delivery(status, eid, kind, ord_s, ord_e, attempt, claim_exp, next_att, del_at, crt_at, upd_at, owner, token, err_s, payload)
  return status .. '|' ..
    fmt_int(#eid) .. '|' .. eid .. '|' ..
    fmt_int(#kind) .. '|' .. kind .. '|' ..
    fmt_int(ord_s) .. '|' .. fmt_int(ord_e) .. '|' ..
    fmt_int(attempt) .. '|' .. fmt_int(claim_exp) .. '|' ..
    fmt_int(next_att) .. '|' .. fmt_int(del_at) .. '|' ..
    fmt_int(crt_at) .. '|' .. fmt_int(upd_at) .. '|' ..
    fmt_int(#owner) .. '|' .. owner .. '|' ..
    fmt_int(#token) .. '|' .. token .. '|' ..
    fmt_int(#err_s) .. '|' .. err_s .. '|' ..
    fmt_int(#payload) .. '|' .. payload
end
local function parse_delivery_status(raw)
  if not raw then return '' end
  local p1 = string.find(raw, '|', 1, true)
  if not p1 then return '' end
  return string.sub(raw, 1, p1 - 1)
end
local function is_active_delivery_status(st)
  return st == 'PENDING' or st == 'SENDING' or st == 'RETRY'
end
local function parse_receipt(raw)
  local p1 = string.find(raw, '|', 1, true)
  local p2 = p1 and string.find(raw, '|', p1 + 1, true)
  local p3 = p2 and string.find(raw, '|', p2 + 1, true)
  if not p3 then return nil end
  local retain = tonumber(string.sub(raw, 1, p1 - 1))
  local cat = tonumber(string.sub(raw, p1 + 1, p2 - 1))
  local wkeys = tonumber(string.sub(raw, p2 + 1, p3 - 1))
  if not (is_nonneg_int(retain) and is_nonneg_int(cat) and is_nonneg_int(wkeys)) then
    return nil
  end
  local p4 = string.find(raw, '|', p3 + 1, true)
  if not p4 then
    return { retain = retain, cat = cat, wkeys = wkeys, filt = string.sub(raw, p3 + 1), rev = 0, wm = 0, cursor = '', dids = '', ob = '' }
  end
  local filt = string.sub(raw, p3 + 1, p4 - 1)
  local p5 = string.find(raw, '|', p4 + 1, true)
  local p6 = p5 and string.find(raw, '|', p5 + 1, true)
  if not p6 then
    return { retain = retain, cat = cat, wkeys = wkeys, filt = filt, rev = 0, wm = 0, cursor = '', dids = '', ob = string.sub(raw, p4 + 1) }
  end
  local rev = tonumber(string.sub(raw, p4 + 1, p5 - 1))
  local wm = tonumber(string.sub(raw, p5 + 1, p6 - 1))
  if not (is_nonneg_int(rev) and is_safe_int(wm)) then return nil end
  local cursor, pos1 = read_lp(raw, p6 + 1)
  if cursor == nil then return nil end
  local dids, pos2 = read_lp(raw, pos1)
  if dids == nil then return nil end
  local ob = string.sub(raw, pos2)
  return { retain = retain, cat = cat, wkeys = wkeys, filt = filt, rev = rev, wm = wm, cursor = cursor, dids = dids, ob = ob }
end
local function parse_dedup_ptr(raw)
  local p1 = string.find(raw, '|', 1, true)
  if not p1 then return nil, nil end
  local retain = tonumber(string.sub(raw, 1, p1 - 1))
  if not is_nonneg_int(retain) then return nil, nil end
  return retain, string.sub(raw, p1 + 1)
end
local function has_active_delivery_in_csv(delivery_key, dids_csv)
  if not dids_csv or dids_csv == '' then return false end
  local start = 1
  while true do
    local comma = string.find(dids_csv, ',', start, true)
    local did
    if comma then
      did = string.sub(dids_csv, start, comma - 1)
      start = comma + 1
    else
      did = string.sub(dids_csv, start)
    end
    if did ~= '' then
      local draw = redis.call('HGET', delivery_key, did)
      if draw and is_active_delivery_status(parse_delivery_status(draw)) then
        return true
      end
    end
    if not comma then break end
  end
  return false
end

-- 1. Validate KEYS count & Redis key types BEFORE any reads or writes.
if #KEYS < 12 then return {'ERR_INVALID_ARG'} end
local K = {
  meta = KEYS[1], data = KEYS[2], exec = KEYS[3], dedup = KEYS[4], cd = KEYS[5],
  ttl = KEYS[6], ver = KEYS[7], exec_ttl = KEYS[8], dedup_ttl = KEYS[9], cd_ttl = KEYS[10],
  delivery = KEYS[11], pending_delivery = KEYS[12]
}
if not (check_type(K.meta, 'hash') and check_type(K.data, 'hash') and check_type(K.exec, 'hash') and
        check_type(K.dedup, 'hash') and check_type(K.cd, 'hash') and check_type(K.ver, 'hash') and
        check_type(K.delivery, 'hash') and
        check_type(K.ttl, 'zset') and check_type(K.exec_ttl, 'zset') and
        check_type(K.dedup_ttl, 'zset') and check_type(K.cd_ttl, 'zset') and
        check_type(K.pending_delivery, 'zset')) then
  return {'ERR_CORRUPTED_STATE'}
end

-- 2. Validate fixed ARGV bounds BEFORE any writes.
if #ARGV < 26 then return {'ERR_INVALID_ARG'} end
local A = {
  owner = ARGV[1],
  fence = tonumber(ARGV[2]),
  req_gen = tonumber(ARGV[3]),
  now_ms = tonumber(ARGV[4]),
  exec_id = ARGV[5] or '',
  dkey = ARGV[6] or '',
  retain_ms = tonumber(ARGV[7]),
  adv_cp = tonumber(ARGV[8]),
  next_wm = tonumber(ARGV[9]),
  next_cursor = ARGV[10] or '',
  max_key_bytes = tonumber(ARGV[11]),
  max_val_bytes = tonumber(ARGV[12]),
  max_keys = tonumber(ARGV[13]),
  max_bytes = tonumber(ARGV[14]),
  outbox_max_item_bytes = tonumber(ARGV[15]),
  require_ready = tonumber(ARGV[16]),
  has_exp_wm = tonumber(ARGV[17]),
  exp_wm = tonumber(ARGV[18]),
  has_exp_rev = tonumber(ARGV[19]),
  exp_rev = tonumber(ARGV[20]),
  ensure_callback = tonumber(ARGV[21]),
  cb_did = ARGV[22] or '',
  num_muts = tonumber(ARGV[23]),
  num_cds = tonumber(ARGV[24]),
  num_outbox = tonumber(ARGV[25]),
  cd_now_ms = tonumber(ARGV[26])
}
if not (is_nonneg_int(A.fence) and is_nonneg_int(A.req_gen) and is_nonneg_int(A.now_ms) and
        is_nonneg_int(A.cd_now_ms) and
        is_nonneg_int(A.retain_ms) and A.retain_ms > 0 and is_nonneg_int(A.adv_cp) and
        is_safe_int(A.next_wm) and is_nonneg_int(A.max_key_bytes) and is_nonneg_int(A.max_val_bytes) and
        is_nonneg_int(A.max_keys) and is_nonneg_int(A.max_bytes) and
        is_nonneg_int(A.outbox_max_item_bytes) and A.outbox_max_item_bytes > 0 and
        is_nonneg_int(A.require_ready) and is_nonneg_int(A.has_exp_wm) and is_safe_int(A.exp_wm) and
        is_nonneg_int(A.has_exp_rev) and is_nonneg_int(A.exp_rev) and is_nonneg_int(A.ensure_callback) and
        is_nonneg_int(A.num_muts) and is_nonneg_int(A.num_cds) and is_nonneg_int(A.num_outbox)) then
  return {'ERR_INVALID_ARG'}
end
local retain_until = A.now_ms + A.retain_ms
if not is_nonneg_int(retain_until) then
  return {'ERR_INVALID_TIMESTAMP'}
end
if #ARGV ~= 26 + A.num_muts * 10 + A.num_cds * 5 + A.num_outbox * 5 then
  return {'ERR_INVALID_ARG'}
end
if #A.exec_id > A.max_key_bytes or #A.dkey > A.max_key_bytes then
  return {'ERR_KEY_TOO_LARGE'}
end

local t_now = redis.call('TIME')
local server_now_ms = tonumber(t_now[1]) * 1000 + math.floor(tonumber(t_now[2]) / 1000)
if not is_nonneg_int(server_now_ms) then
  return {'ERR_INVALID_TIMESTAMP'}
end

-- 3. Read & verify meta, lease fencing (via Redis TIME), READY sentinel, and recovery generation (read-only).
local mv = redis.call('HMGET', K.meta, 'owner', 'expires_at_ms', 'fence_token', 'watermark_ms', 'cursor', 'active_keys', 'active_bytes', 'recovery_generation', 'commit_revision', 'lifecycle_state')
local M = { owner = mv[1], cursor = mv[5] or '', lifecycle_state = mv[10] or '' }
local ok1, ok2, ok3, ok4, ok5, ok6, ok7
M.exp, ok1 = parse_nonneg(mv[2], 0)
M.fence, ok2 = parse_nonneg(mv[3], 0)
M.wm, ok3 = parse_signed(mv[4], 0)
M.ak, ok4 = parse_nonneg(mv[6], 0)
M.ab, ok5 = parse_nonneg(mv[7], 0)
M.gen, ok6 = parse_nonneg(mv[8], 0)
M.rev, ok7 = parse_nonneg(mv[9], 0)
if not (ok1 and ok2 and ok3 and ok4 and ok5 and ok6 and ok7) then
  return {'ERR_CORRUPTED_STATE'}
end
if not M.owner or M.owner == '' or M.owner ~= A.owner or M.fence ~= A.fence or M.gen ~= A.req_gen or server_now_ms >= M.exp then
  return {'ERR_FENCED'}
end
if A.require_ready == 1 and M.lifecycle_state ~= 'READY' then
  return {'ERR_PARTITION_BLOCKED'}
end

-- 4. Defensive reconciliation & read-only bounded expired-data scan.
local gc_data = {}
local gc_data_set = {}
local gc_ver_floor = {}
local need_reset_ttl = false
local data_exists = redis.call('EXISTS', K.data) == 1
local live_keys = M.ak
local live_bytes = M.ab
local gc_scan_offset = 0
local gc_more_possible = false

local function record_expired_field(ef, parsed)
  if gc_data_set[ef] then return end
  gc_data_set[ef] = true
  gc_data[#gc_data + 1] = ef
  if parsed then
    local ns, k = split_field(ef)
    if ns ~= nil then
      live_keys = live_keys - 1
      live_bytes = live_bytes - (#ns + #k + #parsed.vtype + #parsed.val)
    end
    local prev_v = gc_ver_floor[ef] or 0
    if parsed.ver > prev_v then gc_ver_floor[ef] = parsed.ver end
  end
end

local function scan_expired_data_batch()
  local batch = redis.call('ZRANGEBYSCORE', K.ttl, '-inf', fmt_int(A.now_ms), 'LIMIT', gc_scan_offset, DATA_GC_BATCH)
  gc_scan_offset = gc_scan_offset + #batch
  gc_more_possible = (#batch == DATA_GC_BATCH)
  for i = 1, #batch do
    local ef = batch[i]
    if not gc_data_set[ef] then
      local raw = redis.call('HGET', K.data, ef)
      if not raw then
        gc_data_set[ef] = true
        gc_data[#gc_data + 1] = ef
      else
        local parsed = parse_record(raw)
        if not parsed then return false end
        if parsed.exp > 0 and A.now_ms >= parsed.exp then
          record_expired_field(ef, parsed)
        end
      end
    end
  end
  if live_keys < 0 then live_keys = 0 end
  if live_bytes < 0 then live_bytes = 0 end
  return true
end

if not data_exists then
  live_keys = 0
  live_bytes = 0
  if redis.call('EXISTS', K.ttl) == 1 then
    need_reset_ttl = true
  end
else
  if not scan_expired_data_batch() then
    return {'ERR_CORRUPTED_STATE'}
  end
end

-- 5. Execution & Dedup idempotency check (pure read-only; protects active deliveries past retain_until!).
if A.exec_id ~= '' then
  local eraw = redis.call('HGET', K.exec, A.exec_id)
  if eraw then
    local rcpt = parse_receipt(eraw)
    if not rcpt then return {'ERR_CORRUPTED_STATE'} end
    if A.now_ms < rcpt.retain or has_active_delivery_in_csv(K.delivery, rcpt.dids) then
      return {'ALREADY_COMMITTED', fmt_int(rcpt.cat), fmt_int(rcpt.wkeys), rcpt.filt, fmt_int(live_keys), fmt_int(live_bytes), rcpt.ob, A.exec_id, fmt_int(rcpt.rev), fmt_int(rcpt.wm), rcpt.cursor}
    end
  end
end
if A.dkey ~= '' then
  local draw = redis.call('HGET', K.dedup, A.dkey)
  if draw then
    local retain, canon_eid = parse_dedup_ptr(draw)
    if not retain then return {'ERR_CORRUPTED_STATE'} end
    local eraw = canon_eid ~= '' and redis.call('HGET', K.exec, canon_eid)
    if eraw then
      local rcpt = parse_receipt(eraw)
      if not rcpt then return {'ERR_CORRUPTED_STATE'} end
      if A.now_ms < retain or A.now_ms < rcpt.retain or has_active_delivery_in_csv(K.delivery, rcpt.dids) then
        return {'ALREADY_COMMITTED', fmt_int(rcpt.cat), fmt_int(rcpt.wkeys), rcpt.filt, fmt_int(live_keys), fmt_int(live_bytes), rcpt.ob, canon_eid, fmt_int(rcpt.rev), fmt_int(rcpt.wm), rcpt.cursor}
      end
    elseif A.now_ms < retain then
      return {'ALREADY_COMMITTED', fmt_int(A.now_ms), '0', '', fmt_int(live_keys), fmt_int(live_bytes), '', canon_eid, fmt_int(M.rev), fmt_int(M.wm), M.cursor}
    end
  end
end

-- 5b. Commit CAS checks (ExpectedWatermarkMS & ExpectedRevision).
if A.has_exp_wm == 1 and M.wm ~= A.exp_wm then
  return {'ERR_WATERMARK_CONFLICT'}
end
if A.has_exp_rev == 1 and M.rev ~= A.exp_rev then
  return {'ERR_REVISION_CONFLICT'}
end
if M.rev >= MAX_SAFE_INT then
  return {'ERR_OVERFLOW'}
end
local next_rev = M.rev + 1

-- 6. Dry-run ALL mutations (read-only: validate bounds, CAS, versions, TTLs, quotas).
local staged = {}
local staged_order = {}
local staged_seen = {}
local staged_ver = {}

local function get_staged(field)
  if staged_seen[field] then
    return staged[field], true
  end
  if not data_exists or gc_data_set[field] then
    return nil, true
  end
  local raw = redis.call('HGET', K.data, field)
  if not raw then return nil, true end
  local parsed = parse_record(raw)
  if not parsed then return nil, false end
  if parsed.exp > 0 and A.now_ms >= parsed.exp then
    record_expired_field(field, parsed)
    if live_keys < 0 then live_keys = 0 end
    if live_bytes < 0 then live_bytes = 0 end
    return nil, true
  end
  return parsed, true
end

local function get_ver_floor(field, cur)
  local floor = staged_ver[field] or 0
  if gc_ver_floor[field] and gc_ver_floor[field] > floor then
    floor = gc_ver_floor[field]
  end
  if cur and cur.ver > floor then
    floor = cur.ver
  end
  if staged_ver[field] == nil then
    local vraw = redis.call('HGET', K.ver, field)
    if vraw then
      local vn = tonumber(vraw)
      if not is_nonneg_int(vn) then return nil end
      if vn > floor then floor = vn end
    end
  end
  return floor
end

local idx = 27
for i = 1, A.num_muts do
  local kind = ARGV[idx]
  local ns = ARGV[idx + 1]
  local k = ARGV[idx + 2]
  local has_exp_ver = tonumber(ARGV[idx + 3])
  local exp_ver = tonumber(ARGV[idx + 4])
  local val = ARGV[idx + 5] or ''
  local vtype = ARGV[idx + 6] or ''
  local ttl_mode = ARGV[idx + 7] or 'none'
  local ttl_ms = tonumber(ARGV[idx + 8])
  local explicit_exp = tonumber(ARGV[idx + 9])
  idx = idx + 10

  if not (is_nonneg_int(has_exp_ver) and is_nonneg_int(exp_ver) and is_nonneg_int(ttl_ms) and is_nonneg_int(explicit_exp)) then
    return {'ERR_INVALID_TIMESTAMP'}
  end
  if #k > A.max_key_bytes or #ns > A.max_key_bytes then
    return {'ERR_KEY_TOO_LARGE'}
  end
  if #vtype > MAX_VTYPE_BYTES then
    return {'ERR_VALUE_TOO_LARGE'}
  end

  local field = encode_field(ns, k)
  local cur, ok_cur = get_staged(field)
  if not ok_cur then return {'ERR_CORRUPTED_STATE'} end
  local cur_ver = cur and cur.ver or 0
  local ver_floor = get_ver_floor(field, cur)
  if ver_floor == nil then return {'ERR_CORRUPTED_STATE'} end

  if kind == 'put' or kind == 'cas' then
    if #val > A.max_val_bytes then
      return {'ERR_VALUE_TOO_LARGE'}
    end
    if kind == 'cas' and cur_ver ~= exp_ver then
      return {'ERR_CAS_CONFLICT'}
    end
    local next_exp = 0
    if ttl_mode == 'fixed' then
      if cur and cur.exp > 0 and A.now_ms < cur.exp then
        next_exp = cur.exp
      elseif explicit_exp > 0 then
        next_exp = explicit_exp
      elseif ttl_ms > 0 then
        next_exp = A.now_ms + ttl_ms
        if not is_nonneg_int(next_exp) then return {'ERR_INVALID_TIMESTAMP'} end
      end
    elseif ttl_mode == 'sliding' then
      if ttl_ms > 0 then
        next_exp = A.now_ms + ttl_ms
        if not is_nonneg_int(next_exp) then return {'ERR_INVALID_TIMESTAMP'} end
      elseif explicit_exp > 0 then
        next_exp = explicit_exp
      end
    elseif ttl_mode == 'none' or ttl_mode == '' then
      ttl_mode = 'none'
      next_exp = 0
    else
      return {'ERR_INVALID_MUTATION'}
    end

    if ver_floor >= MAX_SAFE_INT then
      return {'ERR_OVERFLOW'}
    end
    local next_ver = ver_floor + 1

    local new_size = #ns + #k + #vtype + #val
    if not cur then
      live_keys = live_keys + 1
      live_bytes = live_bytes + new_size
    else
      local old_size = #ns + #k + #cur.vtype + #cur.val
      live_bytes = live_bytes + (new_size - old_size)
    end
    if not staged_seen[field] then
      staged_seen[field] = true
      staged_order[#staged_order + 1] = field
    end
    staged[field] = {
      ver = next_ver,
      mode = ttl_mode,
      exp = next_exp,
      upd = A.now_ms,
      vtype = vtype,
      val = val
    }
    staged_ver[field] = next_ver
  elseif kind == 'delete' then
    if (has_exp_ver == 1 or exp_ver > 0) and cur_ver ~= exp_ver then
      return {'ERR_CAS_CONFLICT'}
    end
    if cur then
      live_keys = live_keys - 1
      live_bytes = live_bytes - (#ns + #k + #cur.vtype + #cur.val)
    end
    if not staged_seen[field] then
      staged_seen[field] = true
      staged_order[#staged_order + 1] = field
    end
    staged[field] = nil
    if ver_floor > 0 then
      staged_ver[field] = ver_floor
    end
  else
    return {'ERR_INVALID_MUTATION'}
  end
end

-- Under quota pressure, scan additional expired data batches (capped at MAX_DATA_GC_BATCHES) before rejecting.
local gc_batches = 0
while (live_keys > A.max_keys or live_bytes > A.max_bytes) and data_exists and gc_more_possible and gc_batches < MAX_DATA_GC_BATCHES do
  gc_batches = gc_batches + 1
  if not scan_expired_data_batch() then
    return {'ERR_CORRUPTED_STATE'}
  end
end
if live_keys > A.max_keys or live_bytes > A.max_bytes then
  return {'ERR_QUOTA_EXCEEDED'}
end
if live_keys < 0 then live_keys = 0 end
if live_bytes < 0 then live_bytes = 0 end

-- 7. Dry-run ALL cooldown intents (read-only: validate bounds & compute suppression).
local filtered_list = {}
local filtered_set = {}
local cd_staged = {}
local cd_order = {}
local cd_seen = {}

for i = 1, A.num_cds do
  local rule_id = ARGV[idx]
  local dim_key = ARGV[idx + 1]
  local keepalive_sec = tonumber(ARGV[idx + 2])
  local trig_ms = tonumber(ARGV[idx + 3])
  local ordinal = ARGV[idx + 4]
  idx = idx + 5

  if #rule_id > A.max_key_bytes or #dim_key > A.max_key_bytes then
    return {'ERR_KEY_TOO_LARGE'}
  end
  if not is_nonneg_int(keepalive_sec) or not is_nonneg_int(trig_ms) then
    return {'ERR_INVALID_TIMESTAMP'}
  end
  if keepalive_sec > 0 then
    if trig_ms <= 0 then trig_ms = A.cd_now_ms end
    if keepalive_sec > math.floor(MAX_SAFE_INT / 1000) then
      return {'ERR_INVALID_TIMESTAMP'}
    end
    local new_cd_exp = trig_ms + keepalive_sec * 1000
    if not is_nonneg_int(new_cd_exp) then
      return {'ERR_INVALID_TIMESTAMP'}
    end
    local cfield = encode_field(rule_id, dim_key)
    local cur_cd_exp = cd_staged[cfield]
    if cur_cd_exp == nil then
      local raw_cd = redis.call('HGET', K.cd, cfield)
      local ok_cd
      cur_cd_exp, ok_cd = parse_nonneg(raw_cd, 0)
      if not ok_cd then return {'ERR_CORRUPTED_STATE'} end
    end
    if cur_cd_exp > trig_ms then
      filtered_list[#filtered_list + 1] = tostring(ordinal)
      filtered_set[tostring(ordinal)] = true
    else
      cd_staged[cfield] = new_cd_exp
      if not cd_seen[cfield] then
        cd_seen[cfield] = true
        cd_order[#cd_order + 1] = cfield
      end
    end
  end
end

-- 8. Dry-run ALL outbox items (validate against independent outbox_max_item_bytes & coalesce callback DeliveryItem).
local outbox_parts = {}
local kept_json_elems = {}
local kept_outbox = 0
local ord_start = 0
local ord_end = 0
for i = 1, A.num_outbox do
  local oid = ARGV[idx] or ''
  local okind = ARGV[idx + 1] or ''
  local opayload = ARGV[idx + 2] or ''
  local oord = tonumber(ARGV[idx + 3])
  local oord_str = tostring(ARGV[idx + 3])
  local ojson = ARGV[idx + 4] or '{}'
  idx = idx + 5

  if not is_safe_int(oord) then
    return {'ERR_INVALID_ARG'}
  end
  if #oid > A.max_key_bytes then
    return {'ERR_KEY_TOO_LARGE'}
  end
  if #okind > MAX_VTYPE_BYTES or #opayload > A.outbox_max_item_bytes then
    return {'ERR_VALUE_TOO_LARGE'}
  end
  if not filtered_set[oord_str] then
    kept_outbox = kept_outbox + 1
    outbox_parts[kept_outbox] = fmt_int(oord) .. '|' .. fmt_int(#oid) .. '|' .. oid .. '|' .. fmt_int(#okind) .. '|' .. okind .. '|' .. fmt_int(#opayload) .. '|' .. opayload .. '|'
    kept_json_elems[kept_outbox] = ojson
    if kept_outbox == 1 then
      ord_start = oord
      ord_end = oord
    else
      if oord < ord_start then ord_start = oord end
      if oord > ord_end then ord_end = oord end
    end
  end
end
local outbox_blob = ''
if kept_outbox > 0 then
  outbox_blob = fmt_int(kept_outbox) .. ':' .. table.concat(outbox_parts)
end

local cb_encoded = nil
local dids_csv = ''
if kept_outbox > 0 or A.ensure_callback == 1 then
  if A.exec_id == '' or A.cb_did == '' then
    return {'ERR_INVALID_ARG'}
  end
  local cb_payload = '{"results":[' .. table.concat(kept_json_elems, ',') .. ']}'
  if #cb_payload > A.outbox_max_item_bytes then
    return {'ERR_VALUE_TOO_LARGE'}
  end
  cb_encoded = encode_delivery('PENDING', A.exec_id, 'callback', ord_start, ord_end, 0, 0, A.now_ms, 0, A.now_ms, A.now_ms, '', '', '', cb_payload)
  dids_csv = A.cb_did
end

-- 9. Read bounded GC candidates for exec / dedup / cooldown hashes & protect active deliveries (still read-only!).
local now_str = fmt_int(A.now_ms)
local cd_now_str = fmt_int(A.cd_now_ms)
local gc_exec = redis.call('ZRANGEBYSCORE', K.exec_ttl, '-inf', now_str, 'LIMIT', 0, AUX_GC_BATCH)
local gc_dedup = redis.call('ZRANGEBYSCORE', K.dedup_ttl, '-inf', now_str, 'LIMIT', 0, AUX_GC_BATCH)
local gc_cd = redis.call('ZRANGEBYSCORE', K.cd_ttl, '-inf', cd_now_str, 'LIMIT', 0, AUX_GC_BATCH)

local protected_execs = {}
local gc_exec_parsed = {}
for i = 1, #gc_exec do
  local eid = gc_exec[i]
  if eid ~= A.exec_id then
    local eraw = redis.call('HGET', K.exec, eid)
    if eraw then
      local rcpt = parse_receipt(eraw)
      if rcpt and rcpt.dids ~= '' then
        if has_active_delivery_in_csv(K.delivery, rcpt.dids) then
          protected_execs[eid] = true
        else
          gc_exec_parsed[eid] = rcpt.dids
        end
      end
    end
  end
end
for i = 1, #gc_dedup do
  local dk = gc_dedup[i]
  if dk ~= A.dkey then
    local draw = redis.call('HGET', K.dedup, dk)
    if draw then
      local _, canon_eid = parse_dedup_ptr(draw)
      if canon_eid and canon_eid ~= '' and not protected_execs[canon_eid] then
        local eraw = redis.call('HGET', K.exec, canon_eid)
        if eraw then
          local rcpt = parse_receipt(eraw)
          if rcpt and rcpt.dids ~= '' and has_active_delivery_in_csv(K.delivery, rcpt.dids) then
            protected_execs[canon_eid] = true
          end
        end
      end
    end
  end
end

-- ============================================================================
-- 10. COMMIT PHASE (infallible writes only — all validations have succeeded!)
-- ============================================================================
if need_reset_ttl then
  redis.call('DEL', K.ttl)
end

-- Apply expired data GC (skipping fields overwritten by this commit).
for i = 1, #gc_data do
  local ef = gc_data[i]
  if not staged_seen[ef] then
    redis.call('HDEL', K.data, ef)
    redis.call('ZREM', K.ttl, ef)
    local vf = gc_ver_floor[ef]
    if vf and vf > 0 then
      local cur_vf = tonumber(redis.call('HGET', K.ver, ef)) or 0
      if vf > cur_vf then
        redis.call('HSET', K.ver, ef, fmt_int(vf))
      end
    end
  end
end

-- Apply staged state mutations (NEVER sets whole-key PEXPIRE on data_key/ttl_key!).
for i = 1, #staged_order do
  local field = staged_order[i]
  local rec = staged[field]
  if not rec then
    redis.call('HDEL', K.data, field)
    redis.call('ZREM', K.ttl, field)
    local vf = staged_ver[field]
    if vf and vf > 0 then
      redis.call('HSET', K.ver, field, fmt_int(vf))
    end
  else
    local encoded = encode_record(rec.ver, rec.mode, rec.exp, rec.upd, rec.vtype, rec.val)
    redis.call('HSET', K.data, field, encoded)
    redis.call('HSET', K.ver, field, fmt_int(rec.ver))
    if rec.exp > 0 then
      redis.call('ZADD', K.ttl, rec.exp, field)
    else
      redis.call('ZREM', K.ttl, field)
    end
  end
end

-- Apply cooldown GC and staged cooldown updates.
for i = 1, #gc_cd do
  local cf = gc_cd[i]
  if not cd_seen[cf] then
    redis.call('HDEL', K.cd, cf)
    redis.call('ZREM', K.cd_ttl, cf)
  end
end
for i = 1, #cd_order do
  local cf = cd_order[i]
  local exp = cd_staged[cf]
  redis.call('HSET', K.cd, cf, fmt_int(exp))
  redis.call('ZADD', K.cd_ttl, exp, cf)
end

-- Apply exec & dedup GC (protecting active PENDING/SENDING/RETRY deliveries & bumping ZSET scores to avoid HoL starvation).
local defer_until = math.max(A.now_ms, server_now_ms) + 60000
for i = 1, #gc_exec do
  local eid = gc_exec[i]
  if eid ~= A.exec_id then
    if protected_execs[eid] then
      redis.call('ZADD', K.exec_ttl, defer_until, eid)
    else
      redis.call('HDEL', K.exec, eid)
      redis.call('ZREM', K.exec_ttl, eid)
      local dids = gc_exec_parsed[eid]
      if dids and dids ~= '' then
        local start = 1
        while true do
          local comma = string.find(dids, ',', start, true)
          local did
          if comma then
            did = string.sub(dids, start, comma - 1)
            start = comma + 1
          else
            did = string.sub(dids, start)
          end
          if did ~= '' then
            local draw = redis.call('HGET', K.delivery, did)
            if draw and parse_delivery_status(draw) == 'DELIVERED' then
              redis.call('HDEL', K.delivery, did)
              redis.call('ZREM', K.pending_delivery, did)
            end
          end
          if not comma then break end
        end
      end
    end
  end
end
for i = 1, #gc_dedup do
  local dk = gc_dedup[i]
  if dk ~= A.dkey then
    local draw = redis.call('HGET', K.dedup, dk)
    local is_prot = false
    if draw then
      local _, canon_eid = parse_dedup_ptr(draw)
      if canon_eid and protected_execs[canon_eid] then
        is_prot = true
      end
    end
    if is_prot then
      redis.call('ZADD', K.dedup_ttl, defer_until, dk)
    else
      redis.call('HDEL', K.dedup, dk)
      redis.call('ZREM', K.dedup_ttl, dk)
    end
  end
end

if cb_encoded then
  redis.call('HSET', K.delivery, A.cb_did, cb_encoded)
  redis.call('ZADD', K.pending_delivery, A.now_ms, A.cb_did)
end

local final_wm = M.wm
local final_cursor = M.cursor
if A.adv_cp == 1 and A.next_wm >= M.wm then
  final_wm = A.next_wm
  final_cursor = A.next_cursor
end

local filtered_csv = table.concat(filtered_list, ',')
local written_keys = #staged_order
local receipt = fmt_int(retain_until) .. '|' .. now_str .. '|' .. fmt_int(written_keys) .. '|' .. filtered_csv .. '|' ..
  fmt_int(next_rev) .. '|' .. fmt_int(final_wm) .. '|' .. fmt_int(#final_cursor) .. '|' .. final_cursor .. '|' ..
  fmt_int(#dids_csv) .. '|' .. dids_csv .. '|' .. outbox_blob
if A.exec_id ~= '' then
  redis.call('HSET', K.exec, A.exec_id, receipt)
  redis.call('ZADD', K.exec_ttl, retain_until, A.exec_id)
end
if A.dkey ~= '' then
  redis.call('HSET', K.dedup, A.dkey, fmt_int(retain_until) .. '|' .. A.exec_id)
  redis.call('ZADD', K.dedup_ttl, retain_until, A.dkey)
end

-- Update partition counters, commit_revision, and atomic checkpoint (only when next_wm >= cur_wm).
if A.adv_cp == 1 and A.next_wm >= M.wm then
  redis.call('HSET', K.meta,
    'active_keys', fmt_int(live_keys),
    'active_bytes', fmt_int(live_bytes),
    'commit_revision', fmt_int(next_rev),
    'watermark_ms', fmt_int(final_wm),
    'cursor', final_cursor
  )
else
  redis.call('HSET', K.meta,
    'active_keys', fmt_int(live_keys),
    'active_bytes', fmt_int(live_bytes),
    'commit_revision', fmt_int(next_rev)
  )
end

return {'OK', now_str, fmt_int(written_keys), filtered_csv, fmt_int(live_keys), fmt_int(live_bytes), outbox_blob, A.exec_id, fmt_int(next_rev), fmt_int(final_wm), final_cursor}
`

	// LuaExportPartition atomically exports fence_token, recovery_generation, watermark_ms, cursor,
	// commit_revision, lifecycle_state, live records, live execution receipts, live dedup pointers,
	// live cooldowns, key version floors, and deliveries using 12 same-slot keys.
	// KEYS[1..12]: metaKey, dataKey, execKey, dedupKey, cooldownKey, ttlKey, verKey, execTTLKey, dedupTTLKey, cooldownTTLKey, deliveryKey, pendingDeliveryKey
	// ARGV[1]: now_ms
	LuaExportPartition = `
local MAX_SAFE_INT = 9007199254740991
local function fmt_int(n)
  if n == 0 then return '0' end
  return string.format('%.0f', n)
end
local function is_safe_int(n)
  return n ~= nil and n == n and n ~= math.huge and n ~= -math.huge and math.floor(n) == n and n >= -MAX_SAFE_INT and n <= MAX_SAFE_INT
end
local function is_nonneg_int(n)
  return is_safe_int(n) and n >= 0
end
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end
local function parse_exp(raw)
  local p1 = string.find(raw, '|', 1, true)
  local p2 = p1 and string.find(raw, '|', p1 + 1, true)
  local p3 = p2 and string.find(raw, '|', p2 + 1, true)
  if not p3 then return 0, false end
  local exp = tonumber(string.sub(raw, p2 + 1, p3 - 1))
  if exp == nil then return 0, false end
  return exp, true
end
local function read_lp(s, pos)
  local p = string.find(s, '|', pos, true)
  if not p then return nil, nil end
  local n = tonumber(string.sub(s, pos, p - 1))
  if not is_nonneg_int(n) then return nil, nil end
  local end_idx = p + n
  if end_idx + 1 > #s or string.byte(s, end_idx + 1) ~= 124 then return nil, nil end
  return string.sub(s, p + 1, end_idx), end_idx + 2
end
local function parse_retain_and_dids(raw)
  local p1 = string.find(raw, '|', 1, true)
  if not p1 then return 0, '', false end
  local retain = tonumber(string.sub(raw, 1, p1 - 1))
  if not is_nonneg_int(retain) then return 0, '', false end
  local p2 = string.find(raw, '|', p1 + 1, true)
  local p3 = p2 and string.find(raw, '|', p2 + 1, true)
  local p4 = p3 and string.find(raw, '|', p3 + 1, true)
  local p5 = p4 and string.find(raw, '|', p4 + 1, true)
  local p6 = p5 and string.find(raw, '|', p5 + 1, true)
  if not p6 then return retain, '', true end
  local cursor, pos1 = read_lp(raw, p6 + 1)
  if cursor == nil then return retain, '', true end
  local dids, _ = read_lp(raw, pos1)
  if dids == nil then return retain, '', true end
  return retain, dids, true
end
local function parse_dedup_ptr(raw)
  local p1 = string.find(raw, '|', 1, true)
  if not p1 then return 0, '', false end
  local retain = tonumber(string.sub(raw, 1, p1 - 1))
  if not is_nonneg_int(retain) then return 0, '', false end
  return retain, string.sub(raw, p1 + 1), true
end
local function parse_delivery_status(raw)
  if not raw then return '' end
  local p1 = string.find(raw, '|', 1, true)
  if not p1 then return '' end
  return string.sub(raw, 1, p1 - 1)
end
local function has_active_delivery_in_csv(delivery_key, dids_csv)
  if not dids_csv or dids_csv == '' then return false end
  local start = 1
  while true do
    local comma = string.find(dids_csv, ',', start, true)
    local did
    if comma then
      did = string.sub(dids_csv, start, comma - 1)
      start = comma + 1
    else
      did = string.sub(dids_csv, start)
    end
    if did ~= '' then
      local draw = redis.call('HGET', delivery_key, did)
      if draw then
        local st = parse_delivery_status(draw)
        if st == 'PENDING' or st == 'SENDING' or st == 'RETRY' then
          return true
        end
      end
    end
    if not comma then break end
  end
  return false
end

if #KEYS < 12 then return {'ERR_INVALID_ARG'} end
local meta_key, data_key, exec_key, dedup_key, cd_key = KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5]
local ttl_key, ver_key, exec_ttl_key, dedup_ttl_key, cd_ttl_key = KEYS[6], KEYS[7], KEYS[8], KEYS[9], KEYS[10]
local delivery_key, pending_delivery_key = KEYS[11], KEYS[12]
if not (check_type(meta_key, 'hash') and check_type(data_key, 'hash') and check_type(exec_key, 'hash') and
        check_type(dedup_key, 'hash') and check_type(cd_key, 'hash') and check_type(ver_key, 'hash') and
        check_type(delivery_key, 'hash') and check_type(ttl_key, 'zset') and check_type(exec_ttl_key, 'zset') and
        check_type(dedup_ttl_key, 'zset') and check_type(cd_ttl_key, 'zset') and check_type(pending_delivery_key, 'zset')) then
  return {'ERR_CORRUPTED_STATE'}
end
local now_ms = tonumber(ARGV[1]) or 0

local mv = redis.call('HMGET', meta_key, 'fence_token', 'recovery_generation', 'watermark_ms', 'cursor', 'commit_revision', 'lifecycle_state')
local out = {
  mv[1] or '0',
  mv[2] or '0',
  mv[3] or '0',
  mv[4] or '',
  mv[5] or '0',
  mv[6] or ''
}

local recs = {}
local all_data = redis.call('HGETALL', data_key)
for i = 1, #all_data, 2 do
  local exp, ok = parse_exp(all_data[i + 1])
  if not ok then return {'ERR_CORRUPTED_STATE'} end
  if exp == 0 or now_ms < exp then
    recs[#recs + 1] = all_data[i]
    recs[#recs + 1] = all_data[i + 1]
  end
end
out[#out + 1] = fmt_int(#recs / 2)
for i = 1, #recs do out[#out + 1] = recs[i] end

local exported_execs = {}
local execs = {}
local all_exec = redis.call('HGETALL', exec_key)
for i = 1, #all_exec, 2 do
  local retain, dids, ok = parse_retain_and_dids(all_exec[i + 1])
  if not ok then return {'ERR_CORRUPTED_STATE'} end
  if now_ms < retain or has_active_delivery_in_csv(delivery_key, dids) then
    exported_execs[all_exec[i]] = true
    execs[#execs + 1] = all_exec[i]
    execs[#execs + 1] = all_exec[i + 1]
  end
end
out[#out + 1] = fmt_int(#execs / 2)
for i = 1, #execs do out[#out + 1] = execs[i] end

local dedups = {}
local all_dedup = redis.call('HGETALL', dedup_key)
for i = 1, #all_dedup, 2 do
  local retain, canon_eid, ok = parse_dedup_ptr(all_dedup[i + 1])
  if not ok then return {'ERR_CORRUPTED_STATE'} end
  if now_ms < retain or exported_execs[canon_eid] then
    dedups[#dedups + 1] = all_dedup[i]
    dedups[#dedups + 1] = all_dedup[i + 1]
  end
end
out[#out + 1] = fmt_int(#dedups / 2)
for i = 1, #dedups do out[#out + 1] = dedups[i] end

local cds = {}
local all_cd = redis.call('HGETALL', cd_key)
for i = 1, #all_cd, 2 do
  local exp = tonumber(all_cd[i + 1]) or 0
  if now_ms < exp then
    cds[#cds + 1] = all_cd[i]
    cds[#cds + 1] = all_cd[i + 1]
  end
end
out[#out + 1] = fmt_int(#cds / 2)
for i = 1, #cds do out[#out + 1] = cds[i] end

local vers = redis.call('HGETALL', ver_key)
out[#out + 1] = fmt_int(#vers / 2)
for i = 1, #vers do out[#out + 1] = vers[i] end

local dels = redis.call('HGETALL', delivery_key)
out[#out + 1] = fmt_int(#dels / 2)
for i = 1, #dels do out[#out + 1] = dels[i] end

return out
`

	// LuaImportPartition validates partition safety (rejecting active unexpired leases against Redis TIME
	// and newer watermarks on non-empty partitions), monotonically bumps recovery_generation, and atomically
	// restores records, executions, dedups, cooldowns, key version floors, deliveries, and ZSET indices.
	//
	// KEYS[1..12]: metaKey, dataKey, ttlKey, execKey, dedupKey, cooldownKey, verKey, execTTLKey, dedupTTLKey, cooldownTTLKey, deliveryKey, pendingDeliveryKey
	LuaImportPartition = `
local MAX_SAFE_INT = 9007199254740991
local function fmt_int(n)
  if n == 0 then return '0' end
  return string.format('%.0f', n)
end
local function is_safe_int(n)
  return n ~= nil and n == n and n ~= math.huge and n ~= -math.huge and math.floor(n) == n and n >= -MAX_SAFE_INT and n <= MAX_SAFE_INT
end
local function is_nonneg_int(n)
  return is_safe_int(n) and n >= 0
end
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end
local function parse_nonneg(raw, def)
  if not raw or raw == false or raw == '' then return def, true end
  local n = tonumber(raw)
  if not is_nonneg_int(n) then return 0, false end
  return n, true
end
local function parse_signed(raw, def)
  if not raw or raw == false or raw == '' then return def, true end
  local n = tonumber(raw)
  if not is_safe_int(n) then return 0, false end
  return n, true
end
local function split_field(f)
  local sep = string.find(f, ':', 1, true)
  if not sep or sep <= 1 then return nil, nil end
  local nslen = tonumber(string.sub(f, 1, sep - 1))
  if not is_nonneg_int(nslen) or nslen > #f - sep - 1 then return nil, nil end
  if string.byte(f, sep + nslen + 1) ~= 58 then return nil, nil end
  return string.sub(f, sep + 1, sep + nslen), string.sub(f, sep + nslen + 2)
end
local function parse_record(raw)
  local p1 = string.find(raw, '|', 1, true)
  local p2 = p1 and string.find(raw, '|', p1 + 1, true)
  local p3 = p2 and string.find(raw, '|', p2 + 1, true)
  local p4 = p3 and string.find(raw, '|', p3 + 1, true)
  local p5 = p4 and string.find(raw, '|', p4 + 1, true)
  if not p5 then return nil end
  local ver = tonumber(string.sub(raw, 1, p1 - 1))
  local exp = tonumber(string.sub(raw, p2 + 1, p3 - 1))
  local vtlen = tonumber(string.sub(raw, p4 + 1, p5 - 1))
  if not (is_nonneg_int(ver) and ver > 0 and is_nonneg_int(exp) and is_nonneg_int(vtlen)) then
    return nil
  end
  if vtlen > #raw - p5 - 1 or string.byte(raw, p5 + vtlen + 1) ~= 124 then
    return nil
  end
  local vtype = string.sub(raw, p5 + 1, p5 + vtlen)
  local val = string.sub(raw, p5 + vtlen + 2)
  return { ver = ver, exp = exp, vtype = vtype, val = val }
end

if #KEYS < 12 or #ARGV < 8 then return {'ERR_INVALID_ARG'} end
local K = {
  meta = KEYS[1], data = KEYS[2], ttl = KEYS[3], exec = KEYS[4], dedup = KEYS[5],
  cd = KEYS[6], ver = KEYS[7], exec_ttl = KEYS[8], dedup_ttl = KEYS[9], cd_ttl = KEYS[10],
  delivery = KEYS[11], pending_delivery = KEYS[12]
}
if not (check_type(K.meta, 'hash') and check_type(K.data, 'hash') and check_type(K.exec, 'hash') and
        check_type(K.dedup, 'hash') and check_type(K.cd, 'hash') and check_type(K.ver, 'hash') and
        check_type(K.delivery, 'hash') and
        check_type(K.ttl, 'zset') and check_type(K.exec_ttl, 'zset') and
        check_type(K.dedup_ttl, 'zset') and check_type(K.cd_ttl, 'zset') and
        check_type(K.pending_delivery, 'zset')) then
  return {'ERR_CORRUPTED_STATE'}
end

local now_ms = tonumber(ARGV[1])
local snap_fence = tonumber(ARGV[2])
local snap_gen = tonumber(ARGV[3])
local snap_wm = tonumber(ARGV[4])
local snap_cursor = ARGV[5] or ''
local snap_rev = tonumber(ARGV[6])
local snap_lifecycle = ARGV[7] or ''
if not (is_nonneg_int(now_ms) and is_nonneg_int(snap_fence) and is_nonneg_int(snap_gen) and is_safe_int(snap_wm) and is_nonneg_int(snap_rev)) then
  return {'ERR_INVALID_ARG'}
end

local t_now = redis.call('TIME')
local server_now_ms = tonumber(t_now[1]) * 1000 + math.floor(tonumber(t_now[2]) / 1000)
if not is_nonneg_int(server_now_ms) then
  return {'ERR_INVALID_TIMESTAMP'}
end

-- Check active lease & stale watermark BEFORE mutating any key!
local mv = redis.call('HMGET', K.meta, 'owner', 'expires_at_ms', 'fence_token', 'recovery_generation', 'watermark_ms', 'cursor', 'active_keys', 'commit_revision', 'lifecycle_state')
local cur_owner = mv[1]
local cur_exp, ok1 = parse_nonneg(mv[2], 0)
local cur_fence, ok2 = parse_nonneg(mv[3], 0)
local cur_gen, ok3 = parse_nonneg(mv[4], 0)
local cur_wm, ok4 = parse_signed(mv[5], 0)
local cur_cursor = mv[6] or ''
local cur_ak, ok5 = parse_nonneg(mv[7], 0)
local cur_rev, ok6 = parse_nonneg(mv[8], 0)
local cur_lifecycle = mv[9] or ''
if not (ok1 and ok2 and ok3 and ok4 and ok5 and ok6) then
  return {'ERR_CORRUPTED_STATE'}
end

if cur_owner and cur_owner ~= '' and server_now_ms < cur_exp then
  return {'ERR_FENCED'}
end
local non_empty = (cur_fence > 0 or cur_wm ~= 0 or cur_cursor ~= '' or cur_ak > 0 or
                   redis.call('HLEN', K.data) > 0 or redis.call('HLEN', K.exec) > 0 or
                   redis.call('HLEN', K.dedup) > 0 or redis.call('HLEN', K.cd) > 0 or
                   redis.call('HLEN', K.delivery) > 0)
if non_empty and cur_wm > snap_wm then
  return {'ERR_STALE_SNAPSHOT'}
end

-- Parse & validate all sections BEFORE deleting existing keys!
local idx = 8
local num_recs = tonumber(ARGV[idx])
if not is_nonneg_int(num_recs) or idx + num_recs * 2 > #ARGV then return {'ERR_INVALID_ARG'} end
idx = idx + 1

local seen_fields = {}
local parsed_recs = {}
local ver_map = {}
local active_keys = 0
local active_bytes = 0
for i = 1, num_recs do
  local field = ARGV[idx]
  local raw = ARGV[idx + 1]
  idx = idx + 2
  if seen_fields[field] then return {'ERR_CORRUPTED_SNAPSHOT'} end
  seen_fields[field] = true
  local ns, k = split_field(field)
  local pr = parse_record(raw)
  if ns == nil or not pr then return {'ERR_CORRUPTED_SNAPSHOT'} end
  ver_map[field] = pr.ver
  if pr.exp == 0 or now_ms < pr.exp then
    parsed_recs[#parsed_recs + 1] = { field = field, raw = raw, exp = pr.exp }
    active_keys = active_keys + 1
    active_bytes = active_bytes + #ns + #k + #pr.vtype + #pr.val
  end
end

local num_execs = tonumber(ARGV[idx])
if not is_nonneg_int(num_execs) or idx + num_execs * 3 > #ARGV then return {'ERR_INVALID_ARG'} end
idx = idx + 1
local parsed_execs = {}
for i = 1, num_execs do
  local eid = ARGV[idx]
  local retain = tonumber(ARGV[idx + 1])
  local raw = ARGV[idx + 2]
  idx = idx + 3
  if not is_nonneg_int(retain) then return {'ERR_INVALID_ARG'} end
  parsed_execs[#parsed_execs + 1] = { id = eid, retain = retain, raw = raw }
end

local num_dedups = tonumber(ARGV[idx])
if not is_nonneg_int(num_dedups) or idx + num_dedups * 3 > #ARGV then return {'ERR_INVALID_ARG'} end
idx = idx + 1
local parsed_dedups = {}
for i = 1, num_dedups do
  local dk = ARGV[idx]
  local retain = tonumber(ARGV[idx + 1])
  local raw = ARGV[idx + 2]
  idx = idx + 3
  if not is_nonneg_int(retain) then return {'ERR_INVALID_ARG'} end
  parsed_dedups[#parsed_dedups + 1] = { id = dk, retain = retain, raw = raw }
end

local num_cds = tonumber(ARGV[idx])
if not is_nonneg_int(num_cds) or idx + num_cds * 2 > #ARGV then return {'ERR_INVALID_ARG'} end
idx = idx + 1
local parsed_cds = {}
for i = 1, num_cds do
  local cf = ARGV[idx]
  local exp = tonumber(ARGV[idx + 1])
  idx = idx + 2
  if not is_nonneg_int(exp) then return {'ERR_INVALID_ARG'} end
  if now_ms < exp then
    parsed_cds[#parsed_cds + 1] = { cf = cf, exp = exp }
  end
end

local num_vers = tonumber(ARGV[idx])
if not is_nonneg_int(num_vers) or idx + num_vers * 2 > #ARGV then return {'ERR_INVALID_ARG'} end
idx = idx + 1
for i = 1, num_vers do
  local field = ARGV[idx]
  local v = tonumber(ARGV[idx + 1])
  idx = idx + 2
  if not is_nonneg_int(v) or v == 0 then return {'ERR_INVALID_ARG'} end
  if (ver_map[field] or 0) < v then
    ver_map[field] = v
  end
end

local num_dels = tonumber(ARGV[idx])
if not is_nonneg_int(num_dels) or idx + num_dels * 4 ~= #ARGV then return {'ERR_INVALID_ARG'} end
idx = idx + 1
local parsed_dels = {}
for i = 1, num_dels do
  local did = ARGV[idx]
  local st = ARGV[idx + 1]
  local due_score = tonumber(ARGV[idx + 2])
  local raw = ARGV[idx + 3]
  idx = idx + 4
  if not is_nonneg_int(due_score) then return {'ERR_INVALID_ARG'} end
  parsed_dels[#parsed_dels + 1] = { did = did, st = st, due = due_score, raw = raw }
end

local next_fence = cur_fence
if snap_fence > next_fence then next_fence = snap_fence end
local base_gen = cur_gen
if snap_gen > base_gen then base_gen = snap_gen end
if base_gen >= MAX_SAFE_INT then return {'ERR_OVERFLOW'} end
local next_gen = base_gen + 1
local next_rev = cur_rev
if snap_rev > next_rev then next_rev = snap_rev end

-- Commit restore atomically.
redis.call('DEL', K.data, K.ttl, K.ver, K.exec, K.exec_ttl, K.dedup, K.dedup_ttl, K.cd, K.cd_ttl, K.delivery, K.pending_delivery)

for i = 1, #parsed_recs do
  local r = parsed_recs[i]
  redis.call('HSET', K.data, r.field, r.raw)
  if r.exp > 0 then
    redis.call('ZADD', K.ttl, r.exp, r.field)
  end
end
for field, v in pairs(ver_map) do
  redis.call('HSET', K.ver, field, fmt_int(v))
end
for i = 1, #parsed_execs do
  local e = parsed_execs[i]
  redis.call('HSET', K.exec, e.id, e.raw)
  redis.call('ZADD', K.exec_ttl, e.retain, e.id)
end
for i = 1, #parsed_dedups do
  local d = parsed_dedups[i]
  redis.call('HSET', K.dedup, d.id, d.raw)
  redis.call('ZADD', K.dedup_ttl, d.retain, d.id)
end
for i = 1, #parsed_cds do
  local c = parsed_cds[i]
  redis.call('HSET', K.cd, c.cf, fmt_int(c.exp))
  redis.call('ZADD', K.cd_ttl, c.exp, c.cf)
end
for i = 1, #parsed_dels do
  local dl = parsed_dels[i]
  redis.call('HSET', K.delivery, dl.did, dl.raw)
  if dl.st == 'PENDING' or dl.st == 'RETRY' or dl.st == 'SENDING' then
    redis.call('ZADD', K.pending_delivery, dl.due, dl.did)
  end
end

if snap_lifecycle ~= '' and cur_lifecycle ~= 'HYDRATING' then
  redis.call('HSET', K.meta,
    'fence_token', fmt_int(next_fence),
    'recovery_generation', fmt_int(next_gen),
    'commit_revision', fmt_int(next_rev),
    'lifecycle_state', snap_lifecycle,
    'owner', '',
    'expires_at_ms', '0',
    'watermark_ms', fmt_int(snap_wm),
    'cursor', snap_cursor,
    'active_keys', fmt_int(active_keys),
    'active_bytes', fmt_int(active_bytes)
  )
else
  redis.call('HSET', K.meta,
    'fence_token', fmt_int(next_fence),
    'recovery_generation', fmt_int(next_gen),
    'commit_revision', fmt_int(next_rev),
    'owner', '',
    'expires_at_ms', '0',
    'watermark_ms', fmt_int(snap_wm),
    'cursor', snap_cursor,
    'active_keys', fmt_int(active_keys),
    'active_bytes', fmt_int(active_bytes)
  )
end

return {'OK', fmt_int(next_gen)}
`

	// LuaLookupExecution resolves executionID or dedupKey -> canonical execution receipt + DeliveryItems.
	// KEYS[1..3]: execKey, dedupKey, deliveryKey
	// ARGV[1]: execution_id, ARGV[2]: dedup_key, ARGV[3]: now_ms
	LuaLookupExecution = `
local MAX_SAFE_INT = 9007199254740991
local function is_nonneg_int(n)
  return n ~= nil and n == n and n ~= math.huge and n ~= -math.huge and math.floor(n) == n and n >= 0 and n <= MAX_SAFE_INT
end
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end
local function read_lp(s, pos)
  local p = string.find(s, '|', pos, true)
  if not p then return nil, nil end
  local n = tonumber(string.sub(s, pos, p - 1))
  if not is_nonneg_int(n) then return nil, nil end
  local end_idx = p + n
  if end_idx + 1 > #s or string.byte(s, end_idx + 1) ~= 124 then return nil, nil end
  return string.sub(s, p + 1, end_idx), end_idx + 2
end
local function parse_retain_and_dids(raw)
  local p1 = string.find(raw, '|', 1, true)
  if not p1 then return nil, '' end
  local retain = tonumber(string.sub(raw, 1, p1 - 1))
  if not is_nonneg_int(retain) then return nil, '' end
  local p2 = string.find(raw, '|', p1 + 1, true)
  local p3 = p2 and string.find(raw, '|', p2 + 1, true)
  local p4 = p3 and string.find(raw, '|', p3 + 1, true)
  local p5 = p4 and string.find(raw, '|', p4 + 1, true)
  local p6 = p5 and string.find(raw, '|', p5 + 1, true)
  if not p6 then return retain, '' end
  local cursor, pos1 = read_lp(raw, p6 + 1)
  if cursor == nil then return retain, '' end
  local dids, _ = read_lp(raw, pos1)
  if dids == nil then return retain, '' end
  return retain, dids
end
local function parse_delivery_status(raw)
  if not raw then return '' end
  local p1 = string.find(raw, '|', 1, true)
  if not p1 then return '' end
  return string.sub(raw, 1, p1 - 1)
end

if #KEYS < 3 then return {'ERR_INVALID_ARG'} end
local exec_key, dedup_key, delivery_key = KEYS[1], KEYS[2], KEYS[3]
if not (check_type(exec_key, 'hash') and check_type(dedup_key, 'hash') and check_type(delivery_key, 'hash')) then
  return {'ERR_CORRUPTED_STATE'}
end
local exec_id = ARGV[1] or ''
local dkey = ARGV[2] or ''
local now_ms = tonumber(ARGV[3]) or 0

local canon_id = ''
local eraw = nil
if exec_id ~= '' then
  local candidate = redis.call('HGET', exec_key, exec_id)
  if candidate then
    canon_id = exec_id
    eraw = candidate
  end
end
if not eraw and dkey ~= '' then
  local draw = redis.call('HGET', dedup_key, dkey)
  if draw then
    local p1 = string.find(draw, '|', 1, true)
    if not p1 then return {'ERR_CORRUPTED_STATE'} end
    local ptr_eid = string.sub(draw, p1 + 1)
    if ptr_eid ~= '' then
      local candidate = redis.call('HGET', exec_key, ptr_eid)
      if candidate then
        canon_id = ptr_eid
        eraw = candidate
      end
    end
  end
end
if not eraw then
  return {'NOT_FOUND'}
end

local retain, dids_csv = parse_retain_and_dids(eraw)
if not retain then
  return {'ERR_CORRUPTED_STATE'}
end

local dels = {}
local has_active = false
if dids_csv ~= '' then
  local start = 1
  while true do
    local comma = string.find(dids_csv, ',', start, true)
    local did
    if comma then
      did = string.sub(dids_csv, start, comma - 1)
      start = comma + 1
    else
      did = string.sub(dids_csv, start)
    end
    if did ~= '' then
      local draw = redis.call('HGET', delivery_key, did)
      if draw then
        local st = parse_delivery_status(draw)
        if st == 'PENDING' or st == 'SENDING' or st == 'RETRY' then
          has_active = true
        end
        dels[#dels + 1] = did
        dels[#dels + 1] = draw
      end
    end
    if not comma then break end
  end
end

if now_ms > 0 and now_ms >= retain and not has_active then
  return {'NOT_FOUND'}
end

local out = {'FOUND', canon_id, eraw, tostring(#dels / 2)}
for i = 1, #dels do
  out[#out + 1] = dels[i]
end
return out
`

	// LuaClaimDelivery atomically claims a PENDING, RETRY, or claim-expired SENDING DeliveryItem
	// and sets pending_delivery ZSET score to claim_expires_ms.
	// KEYS[1..2]: deliveryKey, pendingDeliveryKey
	// ARGV[1..5]: delivery_id, expected_exec_id, owner, claim_token, ttl_ms
	LuaClaimDelivery = `
local MAX_SAFE_INT = 9007199254740991
local function fmt_int(n)
  if n == 0 then return '0' end
  return string.format('%.0f', n)
end
local function is_safe_int(n)
  return n ~= nil and n == n and n ~= math.huge and n ~= -math.huge and math.floor(n) == n and n >= -MAX_SAFE_INT and n <= MAX_SAFE_INT
end
local function is_nonneg_int(n)
  return is_safe_int(n) and n >= 0
end
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end
local function read_lp(s, pos)
  local p = string.find(s, '|', pos, true)
  if not p then return nil, nil end
  local n = tonumber(string.sub(s, pos, p - 1))
  if not is_nonneg_int(n) then return nil, nil end
  local end_idx = p + n
  if end_idx + 1 > #s or string.byte(s, end_idx + 1) ~= 124 then return nil, nil end
  return string.sub(s, p + 1, end_idx), end_idx + 2
end
local function read_lp_end(s, pos)
  local p = string.find(s, '|', pos, true)
  if not p then return nil end
  local n = tonumber(string.sub(s, pos, p - 1))
  if not is_nonneg_int(n) then return nil end
  if p + n ~= #s then return nil end
  return string.sub(s, p + 1, p + n)
end
local function parse_delivery(raw)
  local p1 = string.find(raw, '|', 1, true)
  if not p1 then return nil end
  local status = string.sub(raw, 1, p1 - 1)
  local eid, pos = read_lp(raw, p1 + 1)
  if eid == nil then return nil end
  local kind
  kind, pos = read_lp(raw, pos)
  if kind == nil then return nil end
  local q1 = string.find(raw, '|', pos, true)
  local q2 = q1 and string.find(raw, '|', q1 + 1, true)
  local q3 = q2 and string.find(raw, '|', q2 + 1, true)
  local q4 = q3 and string.find(raw, '|', q3 + 1, true)
  local q5 = q4 and string.find(raw, '|', q4 + 1, true)
  local q6 = q5 and string.find(raw, '|', q5 + 1, true)
  local q7 = q6 and string.find(raw, '|', q6 + 1, true)
  local q8 = q7 and string.find(raw, '|', q7 + 1, true)
  if not q8 then return nil end
  local ord_s = tonumber(string.sub(raw, pos, q1 - 1))
  local ord_e = tonumber(string.sub(raw, q1 + 1, q2 - 1))
  local attempt = tonumber(string.sub(raw, q2 + 1, q3 - 1))
  local claim_exp = tonumber(string.sub(raw, q3 + 1, q4 - 1))
  local next_att = tonumber(string.sub(raw, q4 + 1, q5 - 1))
  local del_at = tonumber(string.sub(raw, q5 + 1, q6 - 1))
  local crt_at = tonumber(string.sub(raw, q6 + 1, q7 - 1))
  local upd_at = tonumber(string.sub(raw, q7 + 1, q8 - 1))
  if not (is_safe_int(ord_s) and is_safe_int(ord_e) and is_nonneg_int(attempt) and
          is_nonneg_int(claim_exp) and is_nonneg_int(next_att) and is_nonneg_int(del_at) and
          is_nonneg_int(crt_at) and is_nonneg_int(upd_at)) then
    return nil
  end
  local owner, pos2 = read_lp(raw, q8 + 1)
  if owner == nil then return nil end
  local token, pos3 = read_lp(raw, pos2)
  if token == nil then return nil end
  local err_s, pos4 = read_lp(raw, pos3)
  if err_s == nil then return nil end
  local payload = read_lp_end(raw, pos4)
  if payload == nil then return nil end
  return {
    status = status, eid = eid, kind = kind, ord_s = ord_s, ord_e = ord_e,
    attempt = attempt, claim_exp = claim_exp, next_att = next_att,
    del_at = del_at, crt_at = crt_at, upd_at = upd_at,
    owner = owner, token = token, err_s = err_s, payload = payload
  }
end
local function encode_delivery(d)
  return d.status .. '|' ..
    fmt_int(#d.eid) .. '|' .. d.eid .. '|' ..
    fmt_int(#d.kind) .. '|' .. d.kind .. '|' ..
    fmt_int(d.ord_s) .. '|' .. fmt_int(d.ord_e) .. '|' ..
    fmt_int(d.attempt) .. '|' .. fmt_int(d.claim_exp) .. '|' ..
    fmt_int(d.next_att) .. '|' .. fmt_int(d.del_at) .. '|' ..
    fmt_int(d.crt_at) .. '|' .. fmt_int(d.upd_at) .. '|' ..
    fmt_int(#d.owner) .. '|' .. d.owner .. '|' ..
    fmt_int(#d.token) .. '|' .. d.token .. '|' ..
    fmt_int(#d.err_s) .. '|' .. d.err_s .. '|' ..
    fmt_int(#d.payload) .. '|' .. d.payload
end

if #KEYS < 2 or #ARGV < 5 then return {'ERR_INVALID_ARG'} end
local delivery_key, pending_key = KEYS[1], KEYS[2]
if not (check_type(delivery_key, 'hash') and check_type(pending_key, 'zset')) then
  return {'ERR_CORRUPTED_STATE'}
end
local did = ARGV[1] or ''
local exp_eid = ARGV[2] or ''
local owner = ARGV[3] or ''
local token = ARGV[4] or ''
local ttl_ms = tonumber(ARGV[5])
if did == '' or owner == '' or token == '' or not is_nonneg_int(ttl_ms) or ttl_ms <= 0 then
  return {'ERR_INVALID_ARG'}
end

local t = redis.call('TIME')
local server_now_ms = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local claim_exp = server_now_ms + ttl_ms
if not (is_nonneg_int(server_now_ms) and is_nonneg_int(claim_exp)) then
  return {'ERR_INVALID_TIMESTAMP'}
end

local raw = redis.call('HGET', delivery_key, did)
if not raw then return {'ERR_NOT_FOUND'} end
local d = parse_delivery(raw)
if not d then return {'ERR_CORRUPTED_STATE'} end
if exp_eid ~= '' and d.eid ~= exp_eid then return {'ERR_NOT_FOUND'} end

if d.status == 'DELIVERED' or d.status == 'DEAD' then
  return {'ERR_INVALID_STATE'}
elseif d.status == 'SENDING' then
  if server_now_ms < d.claim_exp then
    return {'ERR_CLAIM_CONFLICT'}
  end
elseif d.status ~= 'PENDING' and d.status ~= 'RETRY' then
  return {'ERR_INVALID_STATE'}
end

d.status = 'SENDING'
d.owner = owner
d.token = token
d.claim_exp = claim_exp
d.attempt = d.attempt + 1
d.upd_at = server_now_ms

local encoded = encode_delivery(d)
redis.call('HSET', delivery_key, did, encoded)
redis.call('ZADD', pending_key, claim_exp, did)
return {'OK', encoded}
`

	// LuaAckDelivery marks a claimed delivery as DELIVERED, trims its payload to empty,
	// and removes it from pending_delivery.
	// KEYS[1..2]: deliveryKey, pendingDeliveryKey
	// ARGV[1..3]: delivery_id, owner, claim_token
	LuaAckDelivery = `
local MAX_SAFE_INT = 9007199254740991
local function fmt_int(n)
  if n == 0 then return '0' end
  return string.format('%.0f', n)
end
local function is_safe_int(n)
  return n ~= nil and n == n and n ~= math.huge and n ~= -math.huge and math.floor(n) == n and n >= -MAX_SAFE_INT and n <= MAX_SAFE_INT
end
local function is_nonneg_int(n)
  return is_safe_int(n) and n >= 0
end
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end
local function read_lp(s, pos)
  local p = string.find(s, '|', pos, true)
  if not p then return nil, nil end
  local n = tonumber(string.sub(s, pos, p - 1))
  if not is_nonneg_int(n) then return nil, nil end
  local end_idx = p + n
  if end_idx + 1 > #s or string.byte(s, end_idx + 1) ~= 124 then return nil, nil end
  return string.sub(s, p + 1, end_idx), end_idx + 2
end
local function read_lp_end(s, pos)
  local p = string.find(s, '|', pos, true)
  if not p then return nil end
  local n = tonumber(string.sub(s, pos, p - 1))
  if not is_nonneg_int(n) then return nil end
  if p + n ~= #s then return nil end
  return string.sub(s, p + 1, p + n)
end
local function parse_delivery(raw)
  local p1 = string.find(raw, '|', 1, true)
  if not p1 then return nil end
  local status = string.sub(raw, 1, p1 - 1)
  local eid, pos = read_lp(raw, p1 + 1)
  if eid == nil then return nil end
  local kind
  kind, pos = read_lp(raw, pos)
  if kind == nil then return nil end
  local q1 = string.find(raw, '|', pos, true)
  local q2 = q1 and string.find(raw, '|', q1 + 1, true)
  local q3 = q2 and string.find(raw, '|', q2 + 1, true)
  local q4 = q3 and string.find(raw, '|', q3 + 1, true)
  local q5 = q4 and string.find(raw, '|', q4 + 1, true)
  local q6 = q5 and string.find(raw, '|', q5 + 1, true)
  local q7 = q6 and string.find(raw, '|', q6 + 1, true)
  local q8 = q7 and string.find(raw, '|', q7 + 1, true)
  if not q8 then return nil end
  local ord_s = tonumber(string.sub(raw, pos, q1 - 1))
  local ord_e = tonumber(string.sub(raw, q1 + 1, q2 - 1))
  local attempt = tonumber(string.sub(raw, q2 + 1, q3 - 1))
  local claim_exp = tonumber(string.sub(raw, q3 + 1, q4 - 1))
  local next_att = tonumber(string.sub(raw, q4 + 1, q5 - 1))
  local del_at = tonumber(string.sub(raw, q5 + 1, q6 - 1))
  local crt_at = tonumber(string.sub(raw, q6 + 1, q7 - 1))
  local upd_at = tonumber(string.sub(raw, q7 + 1, q8 - 1))
  if not (is_safe_int(ord_s) and is_safe_int(ord_e) and is_nonneg_int(attempt) and
          is_nonneg_int(claim_exp) and is_nonneg_int(next_att) and is_nonneg_int(del_at) and
          is_nonneg_int(crt_at) and is_nonneg_int(upd_at)) then
    return nil
  end
  local owner, pos2 = read_lp(raw, q8 + 1)
  if owner == nil then return nil end
  local token, pos3 = read_lp(raw, pos2)
  if token == nil then return nil end
  local err_s, pos4 = read_lp(raw, pos3)
  if err_s == nil then return nil end
  local payload = read_lp_end(raw, pos4)
  if payload == nil then return nil end
  return {
    status = status, eid = eid, kind = kind, ord_s = ord_s, ord_e = ord_e,
    attempt = attempt, claim_exp = claim_exp, next_att = next_att,
    del_at = del_at, crt_at = crt_at, upd_at = upd_at,
    owner = owner, token = token, err_s = err_s, payload = payload
  }
end
local function encode_delivery(d)
  return d.status .. '|' ..
    fmt_int(#d.eid) .. '|' .. d.eid .. '|' ..
    fmt_int(#d.kind) .. '|' .. d.kind .. '|' ..
    fmt_int(d.ord_s) .. '|' .. fmt_int(d.ord_e) .. '|' ..
    fmt_int(d.attempt) .. '|' .. fmt_int(d.claim_exp) .. '|' ..
    fmt_int(d.next_att) .. '|' .. fmt_int(d.del_at) .. '|' ..
    fmt_int(d.crt_at) .. '|' .. fmt_int(d.upd_at) .. '|' ..
    fmt_int(#d.owner) .. '|' .. d.owner .. '|' ..
    fmt_int(#d.token) .. '|' .. d.token .. '|' ..
    fmt_int(#d.err_s) .. '|' .. d.err_s .. '|' ..
    fmt_int(#d.payload) .. '|' .. d.payload
end

if #KEYS < 2 or #ARGV < 3 then return {'ERR_INVALID_ARG'} end
local delivery_key, pending_key = KEYS[1], KEYS[2]
if not (check_type(delivery_key, 'hash') and check_type(pending_key, 'zset')) then
  return {'ERR_CORRUPTED_STATE'}
end
local did = ARGV[1] or ''
local owner = ARGV[2] or ''
local token = ARGV[3] or ''
if did == '' or owner == '' or token == '' then return {'ERR_INVALID_ARG'} end

local t = redis.call('TIME')
local server_now_ms = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)

local raw = redis.call('HGET', delivery_key, did)
if not raw then return {'ERR_NOT_FOUND'} end
local d = parse_delivery(raw)
if not d then return {'ERR_CORRUPTED_STATE'} end
if d.status ~= 'SENDING' then return {'ERR_INVALID_STATE'} end
if d.owner ~= owner or d.token ~= token then return {'ERR_CLAIM_CONFLICT'} end

d.status = 'DELIVERED'
d.del_at = server_now_ms
d.upd_at = server_now_ms
d.token = ''
d.claim_exp = 0
d.payload = ''

redis.call('HSET', delivery_key, did, encode_delivery(d))
redis.call('ZREM', pending_key, did)
return {'OK'}
`

	// LuaRetryDelivery transitions a claimed delivery to RETRY at next_attempt_ms.
	// KEYS[1..2]: deliveryKey, pendingDeliveryKey
	// ARGV[1..5]: delivery_id, owner, claim_token, next_attempt_ms, reason
	LuaRetryDelivery = `
local MAX_SAFE_INT = 9007199254740991
local function fmt_int(n)
  if n == 0 then return '0' end
  return string.format('%.0f', n)
end
local function is_safe_int(n)
  return n ~= nil and n == n and n ~= math.huge and n ~= -math.huge and math.floor(n) == n and n >= -MAX_SAFE_INT and n <= MAX_SAFE_INT
end
local function is_nonneg_int(n)
  return is_safe_int(n) and n >= 0
end
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end
local function read_lp(s, pos)
  local p = string.find(s, '|', pos, true)
  if not p then return nil, nil end
  local n = tonumber(string.sub(s, pos, p - 1))
  if not is_nonneg_int(n) then return nil, nil end
  local end_idx = p + n
  if end_idx + 1 > #s or string.byte(s, end_idx + 1) ~= 124 then return nil, nil end
  return string.sub(s, p + 1, end_idx), end_idx + 2
end
local function read_lp_end(s, pos)
  local p = string.find(s, '|', pos, true)
  if not p then return nil end
  local n = tonumber(string.sub(s, pos, p - 1))
  if not is_nonneg_int(n) then return nil end
  if p + n ~= #s then return nil end
  return string.sub(s, p + 1, p + n)
end
local function parse_delivery(raw)
  local p1 = string.find(raw, '|', 1, true)
  if not p1 then return nil end
  local status = string.sub(raw, 1, p1 - 1)
  local eid, pos = read_lp(raw, p1 + 1)
  if eid == nil then return nil end
  local kind
  kind, pos = read_lp(raw, pos)
  if kind == nil then return nil end
  local q1 = string.find(raw, '|', pos, true)
  local q2 = q1 and string.find(raw, '|', q1 + 1, true)
  local q3 = q2 and string.find(raw, '|', q2 + 1, true)
  local q4 = q3 and string.find(raw, '|', q3 + 1, true)
  local q5 = q4 and string.find(raw, '|', q4 + 1, true)
  local q6 = q5 and string.find(raw, '|', q5 + 1, true)
  local q7 = q6 and string.find(raw, '|', q6 + 1, true)
  local q8 = q7 and string.find(raw, '|', q7 + 1, true)
  if not q8 then return nil end
  local ord_s = tonumber(string.sub(raw, pos, q1 - 1))
  local ord_e = tonumber(string.sub(raw, q1 + 1, q2 - 1))
  local attempt = tonumber(string.sub(raw, q2 + 1, q3 - 1))
  local claim_exp = tonumber(string.sub(raw, q3 + 1, q4 - 1))
  local next_att = tonumber(string.sub(raw, q4 + 1, q5 - 1))
  local del_at = tonumber(string.sub(raw, q5 + 1, q6 - 1))
  local crt_at = tonumber(string.sub(raw, q6 + 1, q7 - 1))
  local upd_at = tonumber(string.sub(raw, q7 + 1, q8 - 1))
  if not (is_safe_int(ord_s) and is_safe_int(ord_e) and is_nonneg_int(attempt) and
          is_nonneg_int(claim_exp) and is_nonneg_int(next_att) and is_nonneg_int(del_at) and
          is_nonneg_int(crt_at) and is_nonneg_int(upd_at)) then
    return nil
  end
  local owner, pos2 = read_lp(raw, q8 + 1)
  if owner == nil then return nil end
  local token, pos3 = read_lp(raw, pos2)
  if token == nil then return nil end
  local err_s, pos4 = read_lp(raw, pos3)
  if err_s == nil then return nil end
  local payload = read_lp_end(raw, pos4)
  if payload == nil then return nil end
  return {
    status = status, eid = eid, kind = kind, ord_s = ord_s, ord_e = ord_e,
    attempt = attempt, claim_exp = claim_exp, next_att = next_att,
    del_at = del_at, crt_at = crt_at, upd_at = upd_at,
    owner = owner, token = token, err_s = err_s, payload = payload
  }
end
local function encode_delivery(d)
  return d.status .. '|' ..
    fmt_int(#d.eid) .. '|' .. d.eid .. '|' ..
    fmt_int(#d.kind) .. '|' .. d.kind .. '|' ..
    fmt_int(d.ord_s) .. '|' .. fmt_int(d.ord_e) .. '|' ..
    fmt_int(d.attempt) .. '|' .. fmt_int(d.claim_exp) .. '|' ..
    fmt_int(d.next_att) .. '|' .. fmt_int(d.del_at) .. '|' ..
    fmt_int(d.crt_at) .. '|' .. fmt_int(d.upd_at) .. '|' ..
    fmt_int(#d.owner) .. '|' .. d.owner .. '|' ..
    fmt_int(#d.token) .. '|' .. d.token .. '|' ..
    fmt_int(#d.err_s) .. '|' .. d.err_s .. '|' ..
    fmt_int(#d.payload) .. '|' .. d.payload
end

if #KEYS < 2 or #ARGV < 5 then return {'ERR_INVALID_ARG'} end
local delivery_key, pending_key = KEYS[1], KEYS[2]
if not (check_type(delivery_key, 'hash') and check_type(pending_key, 'zset')) then
  return {'ERR_CORRUPTED_STATE'}
end
local did = ARGV[1] or ''
local owner = ARGV[2] or ''
local token = ARGV[3] or ''
local next_att = tonumber(ARGV[4])
local reason = ARGV[5] or ''
if did == '' or owner == '' or token == '' or not is_nonneg_int(next_att) then
  return {'ERR_INVALID_ARG'}
end

local t = redis.call('TIME')
local server_now_ms = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)

local raw = redis.call('HGET', delivery_key, did)
if not raw then return {'ERR_NOT_FOUND'} end
local d = parse_delivery(raw)
if not d then return {'ERR_CORRUPTED_STATE'} end
if d.status ~= 'SENDING' then return {'ERR_INVALID_STATE'} end
if d.owner ~= owner or d.token ~= token then return {'ERR_CLAIM_CONFLICT'} end

d.status = 'RETRY'
d.next_att = next_att
d.err_s = reason
d.token = ''
d.claim_exp = 0
d.upd_at = server_now_ms

redis.call('HSET', delivery_key, did, encode_delivery(d))
redis.call('ZADD', pending_key, next_att, did)
return {'OK'}
`

	// LuaDeadLetterDelivery marks a claimed delivery as DEAD and removes it from pending_delivery.
	// KEYS[1..2]: deliveryKey, pendingDeliveryKey
	// ARGV[1..4]: delivery_id, owner, claim_token, reason
	LuaDeadLetterDelivery = `
local MAX_SAFE_INT = 9007199254740991
local function fmt_int(n)
  if n == 0 then return '0' end
  return string.format('%.0f', n)
end
local function is_safe_int(n)
  return n ~= nil and n == n and n ~= math.huge and n ~= -math.huge and math.floor(n) == n and n >= -MAX_SAFE_INT and n <= MAX_SAFE_INT
end
local function is_nonneg_int(n)
  return is_safe_int(n) and n >= 0
end
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end
local function read_lp(s, pos)
  local p = string.find(s, '|', pos, true)
  if not p then return nil, nil end
  local n = tonumber(string.sub(s, pos, p - 1))
  if not is_nonneg_int(n) then return nil, nil end
  local end_idx = p + n
  if end_idx + 1 > #s or string.byte(s, end_idx + 1) ~= 124 then return nil, nil end
  return string.sub(s, p + 1, end_idx), end_idx + 2
end
local function read_lp_end(s, pos)
  local p = string.find(s, '|', pos, true)
  if not p then return nil end
  local n = tonumber(string.sub(s, pos, p - 1))
  if not is_nonneg_int(n) then return nil end
  if p + n ~= #s then return nil end
  return string.sub(s, p + 1, p + n)
end
local function parse_delivery(raw)
  local p1 = string.find(raw, '|', 1, true)
  if not p1 then return nil end
  local status = string.sub(raw, 1, p1 - 1)
  local eid, pos = read_lp(raw, p1 + 1)
  if eid == nil then return nil end
  local kind
  kind, pos = read_lp(raw, pos)
  if kind == nil then return nil end
  local q1 = string.find(raw, '|', pos, true)
  local q2 = q1 and string.find(raw, '|', q1 + 1, true)
  local q3 = q2 and string.find(raw, '|', q2 + 1, true)
  local q4 = q3 and string.find(raw, '|', q3 + 1, true)
  local q5 = q4 and string.find(raw, '|', q4 + 1, true)
  local q6 = q5 and string.find(raw, '|', q5 + 1, true)
  local q7 = q6 and string.find(raw, '|', q6 + 1, true)
  local q8 = q7 and string.find(raw, '|', q7 + 1, true)
  if not q8 then return nil end
  local ord_s = tonumber(string.sub(raw, pos, q1 - 1))
  local ord_e = tonumber(string.sub(raw, q1 + 1, q2 - 1))
  local attempt = tonumber(string.sub(raw, q2 + 1, q3 - 1))
  local claim_exp = tonumber(string.sub(raw, q3 + 1, q4 - 1))
  local next_att = tonumber(string.sub(raw, q4 + 1, q5 - 1))
  local del_at = tonumber(string.sub(raw, q5 + 1, q6 - 1))
  local crt_at = tonumber(string.sub(raw, q6 + 1, q7 - 1))
  local upd_at = tonumber(string.sub(raw, q7 + 1, q8 - 1))
  if not (is_safe_int(ord_s) and is_safe_int(ord_e) and is_nonneg_int(attempt) and
          is_nonneg_int(claim_exp) and is_nonneg_int(next_att) and is_nonneg_int(del_at) and
          is_nonneg_int(crt_at) and is_nonneg_int(upd_at)) then
    return nil
  end
  local owner, pos2 = read_lp(raw, q8 + 1)
  if owner == nil then return nil end
  local token, pos3 = read_lp(raw, pos2)
  if token == nil then return nil end
  local err_s, pos4 = read_lp(raw, pos3)
  if err_s == nil then return nil end
  local payload = read_lp_end(raw, pos4)
  if payload == nil then return nil end
  return {
    status = status, eid = eid, kind = kind, ord_s = ord_s, ord_e = ord_e,
    attempt = attempt, claim_exp = claim_exp, next_att = next_att,
    del_at = del_at, crt_at = crt_at, upd_at = upd_at,
    owner = owner, token = token, err_s = err_s, payload = payload
  }
end
local function encode_delivery(d)
  return d.status .. '|' ..
    fmt_int(#d.eid) .. '|' .. d.eid .. '|' ..
    fmt_int(#d.kind) .. '|' .. d.kind .. '|' ..
    fmt_int(d.ord_s) .. '|' .. fmt_int(d.ord_e) .. '|' ..
    fmt_int(d.attempt) .. '|' .. fmt_int(d.claim_exp) .. '|' ..
    fmt_int(d.next_att) .. '|' .. fmt_int(d.del_at) .. '|' ..
    fmt_int(d.crt_at) .. '|' .. fmt_int(d.upd_at) .. '|' ..
    fmt_int(#d.owner) .. '|' .. d.owner .. '|' ..
    fmt_int(#d.token) .. '|' .. d.token .. '|' ..
    fmt_int(#d.err_s) .. '|' .. d.err_s .. '|' ..
    fmt_int(#d.payload) .. '|' .. d.payload
end

if #KEYS < 2 or #ARGV < 4 then return {'ERR_INVALID_ARG'} end
local delivery_key, pending_key = KEYS[1], KEYS[2]
if not (check_type(delivery_key, 'hash') and check_type(pending_key, 'zset')) then
  return {'ERR_CORRUPTED_STATE'}
end
local did = ARGV[1] or ''
local owner = ARGV[2] or ''
local token = ARGV[3] or ''
local reason = ARGV[4] or ''
if did == '' or owner == '' or token == '' then return {'ERR_INVALID_ARG'} end

local t = redis.call('TIME')
local server_now_ms = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)

local raw = redis.call('HGET', delivery_key, did)
if not raw then return {'ERR_NOT_FOUND'} end
local d = parse_delivery(raw)
if not d then return {'ERR_CORRUPTED_STATE'} end
if d.status ~= 'SENDING' then return {'ERR_INVALID_STATE'} end
if d.owner ~= owner or d.token ~= token then return {'ERR_CLAIM_CONFLICT'} end

d.status = 'DEAD'
d.err_s = reason
d.token = ''
d.claim_exp = 0
d.upd_at = server_now_ms

redis.call('HSET', delivery_key, did, encode_delivery(d))
redis.call('ZREM', pending_key, did)
return {'OK'}
`

	// LuaListDueDeliveries returns up to limit due delivery_ids and their execution_ids from pending_delivery ZSET.
	// KEYS[1..2]: deliveryKey, pendingDeliveryKey
	// ARGV[1..2]: now_ms, limit
	LuaListDueDeliveries = `
local MAX_SAFE_INT = 9007199254740991
local function fmt_int(n)
  if n == 0 then return '0' end
  return string.format('%.0f', n)
end
local function is_nonneg_int(n)
  return n ~= nil and n == n and n ~= math.huge and n ~= -math.huge and math.floor(n) == n and n >= 0 and n <= MAX_SAFE_INT
end
local function check_type(k, expected)
  local t = redis.call('TYPE', k)
  local tn = type(t) == 'table' and t.ok or t
  return tn == 'none' or tn == expected
end
local function read_lp(s, pos)
  local p = string.find(s, '|', pos, true)
  if not p then return nil, nil end
  local n = tonumber(string.sub(s, pos, p - 1))
  if not is_nonneg_int(n) then return nil, nil end
  local end_idx = p + n
  if end_idx + 1 > #s or string.byte(s, end_idx + 1) ~= 124 then return nil, nil end
  return string.sub(s, p + 1, end_idx), end_idx + 2
end

if #KEYS < 2 or #ARGV < 2 then return {'ERR_INVALID_ARG'} end
local delivery_key, pending_key = KEYS[1], KEYS[2]
if not (check_type(delivery_key, 'hash') and check_type(pending_key, 'zset')) then
  return {'ERR_CORRUPTED_STATE'}
end
local now_ms = tonumber(ARGV[1])
local limit = tonumber(ARGV[2])
if not is_nonneg_int(now_ms) or not is_nonneg_int(limit) or limit <= 0 then
  return {'ERR_INVALID_ARG'}
end
local due = redis.call('ZRANGEBYSCORE', pending_key, '-inf', fmt_int(now_ms), 'LIMIT', 0, limit)
local out = {}
for i = 1, #due do
  local did = due[i]
  local raw = redis.call('HGET', delivery_key, did)
  if raw then
    local p1 = string.find(raw, '|', 1, true)
    local eid = p1 and read_lp(raw, p1 + 1)
    if eid ~= nil then
      out[#out + 1] = did
      out[#out + 1] = eid
    end
  end
end
return out
`
)

// RedisStoreOption configures a RedisStore.
type RedisStoreOption func(*RedisStore)

// WithRedisQuota overrides the quota configuration enforced by RedisStore.
func WithRedisQuota(q QuotaConfig) RedisStoreOption {
	return func(s *RedisStore) {
		s.quota = normalizeQuota(q)
	}
}

// WithRedisKeyPrefix overrides the Redis key prefix (default "arbiter").
func WithRedisKeyPrefix(prefix string) RedisStoreOption {
	return func(s *RedisStore) {
		if prefix != "" {
			s.prefix = prefix
		}
	}
}

// WithRedisClock attaches an execctx.Clock used when callers omit explicit timestamps
// or call CheckExecution with deterministic timekeeping.
func WithRedisClock(clock execctx.Clock) RedisStoreOption {
	return func(s *RedisStore) {
		s.clock = clock
	}
}

// RedisStore implements SnapshotableStore on top of RedisCluster-safe Lua scripts.
type RedisStore struct {
	client RedisClient
	quota  QuotaConfig
	prefix string
	clock  execctx.Clock
}

var (
	_ SnapshotableStore       = (*RedisStore)(nil)
	_ DeliveryStore           = (*RedisStore)(nil)
	_ PartitionLifecycleStore = (*RedisStore)(nil)
)

// NewRedisStore creates a RedisStore backed by client.
func NewRedisStore(client RedisClient, opts ...RedisStoreOption) *RedisStore {
	s := &RedisStore{
		client: client,
		quota:  DefaultQuotaConfig(),
		prefix: "arbiter",
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (s *RedisStore) resolveNowMS(nowMS int64) int64 {
	if nowMS > 0 {
		return nowMS
	}
	if s.clock != nil {
		return s.clock.Now().UnixMilli()
	}
	return time.Now().UnixMilli()
}

func (s *RedisStore) partitionKeys(key PartitionKey) (meta, data, exec, dedup, cooldown, ttl string) {
	tag := key.HashTag()
	base := s.prefix + ":" + tag + ":"
	return base + "meta", base + "data", base + "exec", base + "dedup", base + "cooldown", base + "ttl"
}

func (s *RedisStore) extraPartitionKeys(key PartitionKey) (ver, execTTL, dedupTTL, cooldownTTL string) {
	tag := key.HashTag()
	base := s.prefix + ":" + tag + ":"
	return base + "ver", base + "exec_ttl", base + "dedup_ttl", base + "cooldown_ttl"
}

func (s *RedisStore) deliveryPartitionKeys(key PartitionKey) (delivery, pendingDelivery string) {
	tag := key.HashTag()
	base := s.prefix + ":" + tag + ":"
	return base + "delivery", base + "pending_delivery"
}

func (s *RedisStore) allPartitionKeys(key PartitionKey) []string {
	metaKey, dataKey, execKey, dedupKey, cooldownKey, ttlKey := s.partitionKeys(key)
	verKey, execTTLKey, dedupTTLKey, cooldownTTLKey := s.extraPartitionKeys(key)
	deliveryKey, pendingDeliveryKey := s.deliveryPartitionKeys(key)
	return []string{
		metaKey, dataKey, execKey, dedupKey, cooldownKey, ttlKey,
		verKey, execTTLKey, dedupTTLKey, cooldownTTLKey,
		deliveryKey, pendingDeliveryKey,
	}
}

// GetLifecycleState returns the partition's current 4-state cold-recovery lifecycle state
// and recovery generation.
func (s *RedisStore) GetLifecycleState(ctx context.Context, key PartitionKey) (PartitionLifecycleState, uint64, error) {
	if err := ctx.Err(); err != nil {
		return PartitionUninitialized, 0, err
	}
	if s.client == nil {
		return PartitionUninitialized, 0, ErrStorageUnavailable
	}
	metaKey, _, _, _, _, _ := s.partitionKeys(key)
	raw, err := s.client.Eval(ctx, LuaGetLifecycleState, []string{metaKey})
	if err != nil {
		return PartitionUninitialized, 0, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	arr, ok := toAnySlice(raw)
	if !ok || len(arr) < 1 {
		return PartitionUninitialized, 0, fmt.Errorf("%w: unexpected GetLifecycleState reply", ErrStorageUnavailable)
	}
	stStr := toString(arr[0])
	if strings.HasPrefix(stStr, "ERR_") {
		return PartitionUninitialized, 0, fmt.Errorf("%w: GetLifecycleState failed: %s", ErrStorageUnavailable, stStr)
	}
	var gen uint64
	if len(arr) >= 2 {
		gen, err = toUint64(arr[1])
		if err != nil {
			return PartitionUninitialized, 0, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
		}
	}
	if stStr == "" {
		return PartitionUninitialized, gen, nil
	}
	return PartitionLifecycleState(stStr), gen, nil
}

// SetLifecycleState updates the partition's lifecycle state and monotonically raises recoveryGen if > 0.
func (s *RedisStore) SetLifecycleState(ctx context.Context, key PartitionKey, st PartitionLifecycleState, recoveryGen uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.client == nil {
		return ErrStorageUnavailable
	}
	if st == "" {
		return fmt.Errorf("%w: lifecycle state must not be empty", ErrInvalidArgument)
	}
	if err := validateSafeUint64("recovery_generation", recoveryGen); err != nil {
		return err
	}
	metaKey, _, _, _, _, _ := s.partitionKeys(key)
	raw, err := s.client.Eval(ctx, LuaSetLifecycleState, []string{metaKey}, string(st), strconv.FormatUint(recoveryGen, 10))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	arr, ok := toAnySlice(raw)
	if !ok || len(arr) == 0 {
		return fmt.Errorf("%w: unexpected SetLifecycleState reply", ErrStorageUnavailable)
	}
	if toString(arr[0]) != "OK" {
		return fmt.Errorf("%w: SetLifecycleState failed: %s", ErrStorageUnavailable, toString(arr[0]))
	}
	return nil
}

// AcquireLease atomically acquires a monotonically fenced lease on partition key using Redis server TIME.
func (s *RedisStore) AcquireLease(ctx context.Context, key PartitionKey, owner string, ttl time.Duration, _ int64) (*Lease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.client == nil {
		return nil, ErrStorageUnavailable
	}
	ttlMS, err := validateLeaseParams(owner, ttl)
	if err != nil {
		return nil, err
	}
	metaKey, _, _, _, _, _ := s.partitionKeys(key)

	raw, err := s.client.Eval(ctx, LuaAcquireLease, []string{metaKey}, owner, strconv.FormatInt(ttlMS, 10))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	arr, ok := toAnySlice(raw)
	if !ok || len(arr) == 0 {
		return nil, fmt.Errorf("%w: unexpected AcquireLease reply", ErrStorageUnavailable)
	}
	status := toString(arr[0])
	switch status {
	case "ERR_FENCED":
		return nil, ErrFenced
	case "ERR_INVALID_ARG", "ERR_INVALID_TIMESTAMP", "ERR_OVERFLOW":
		return nil, fmt.Errorf("%w: AcquireLease rejected: %s", ErrInvalidArgument, status)
	case "OK":
		if len(arr) < 5 {
			return nil, fmt.Errorf("%w: malformed AcquireLease reply length %d", ErrStorageUnavailable, len(arr))
		}
	default:
		return nil, fmt.Errorf("%w: AcquireLease failed: %s", ErrStorageUnavailable, status)
	}

	fence, err := toUint64(arr[1])
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	expMS, err := toInt64(arr[2])
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	wmMS, err := toInt64(arr[3])
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	cursor := toString(arr[4])
	var gen uint64
	if len(arr) >= 6 {
		gen, err = toUint64(arr[5])
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
		}
	}

	return &Lease{
		Partition:          key,
		FenceToken:         fence,
		RecoveryGeneration: gen,
		Owner:              owner,
		ExpiresAtMS:        expMS,
		WatermarkMS:        wmMS,
		Cursor:             cursor,
	}, nil
}

// RenewLease extends an active lease if held by the matching owner, fence token, and recovery generation
// against Redis server TIME, returning a freshly allocated *Lease instead of mutating in place.
func (s *RedisStore) RenewLease(ctx context.Context, lease *Lease, ttl time.Duration) (*Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if s.client == nil {
		return nil, false, ErrStorageUnavailable
	}
	if lease == nil {
		return nil, false, nil
	}
	ttlMS, err := validateLeaseParams(lease.Owner, ttl)
	if err != nil {
		return nil, false, err
	}
	if err := validateSafeUint64("fence_token", lease.FenceToken); err != nil {
		return nil, false, err
	}
	if err := validateSafeUint64("recovery_generation", lease.RecoveryGeneration); err != nil {
		return nil, false, err
	}
	metaKey, _, _, _, _, _ := s.partitionKeys(lease.Partition)

	raw, err := s.client.Eval(ctx, LuaRenewLease, []string{metaKey},
		lease.Owner,
		strconv.FormatUint(lease.FenceToken, 10),
		strconv.FormatInt(ttlMS, 10),
		strconv.FormatUint(lease.RecoveryGeneration, 10),
	)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	arr, ok := toAnySlice(raw)
	if !ok || len(arr) == 0 {
		return nil, false, fmt.Errorf("%w: unexpected RenewLease reply", ErrStorageUnavailable)
	}
	if s0, isStr := arr[0].(string); isStr && strings.HasPrefix(s0, "ERR_") {
		return nil, false, fmt.Errorf("%w: RenewLease failed: %s", ErrStorageUnavailable, s0)
	}
	okInt, err := toInt64(arr[0])
	if err != nil {
		return nil, false, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	if okInt == 0 {
		return nil, false, nil
	}
	if len(arr) < 4 {
		return nil, false, fmt.Errorf("%w: malformed RenewLease reply length %d", ErrStorageUnavailable, len(arr))
	}
	expMS, err := toInt64(arr[1])
	if err != nil {
		return nil, false, fmt.Errorf("%w: invalid RenewLease expires_at_ms: %v", ErrStorageUnavailable, err)
	}
	wmMS, err := toInt64(arr[2])
	if err != nil {
		return nil, false, fmt.Errorf("%w: invalid RenewLease watermark_ms: %v", ErrStorageUnavailable, err)
	}
	cursor := toString(arr[3])
	gen := lease.RecoveryGeneration
	if len(arr) >= 5 {
		gen, err = toUint64(arr[4])
		if err != nil {
			return nil, false, fmt.Errorf("%w: invalid RenewLease recovery_generation: %v", ErrStorageUnavailable, err)
		}
	}
	renewed := &Lease{
		Partition:          lease.Partition,
		FenceToken:         lease.FenceToken,
		RecoveryGeneration: gen,
		Owner:              lease.Owner,
		ExpiresAtMS:        expMS,
		WatermarkMS:        wmMS,
		Cursor:             cursor,
	}
	return renewed, true, nil
}

// ReleaseLease releases a lease held by lease while preserving monotonic fence tokens and generations.
func (s *RedisStore) ReleaseLease(ctx context.Context, lease *Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.client == nil {
		return ErrStorageUnavailable
	}
	if lease == nil {
		return ErrFenced
	}
	if err := validateSafeUint64("fence_token", lease.FenceToken); err != nil {
		return err
	}
	if err := validateSafeUint64("recovery_generation", lease.RecoveryGeneration); err != nil {
		return err
	}
	metaKey, _, _, _, _, _ := s.partitionKeys(lease.Partition)
	raw, err := s.client.Eval(ctx, LuaReleaseLease, []string{metaKey},
		lease.Owner,
		strconv.FormatUint(lease.FenceToken, 10),
		strconv.FormatUint(lease.RecoveryGeneration, 10),
	)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	arr, ok := toAnySlice(raw)
	if !ok || len(arr) == 0 {
		return fmt.Errorf("%w: unexpected ReleaseLease reply", ErrStorageUnavailable)
	}
	switch toString(arr[0]) {
	case "OK":
		return nil
	case "ERR_FENCED":
		return ErrFenced
	default:
		return fmt.Errorf("%w: ReleaseLease failed: %s", ErrStorageUnavailable, toString(arr[0]))
	}
}

// CheckExecution reports whether executionID has already been committed and retained.
// Always evaluates against the store's current clock (or real wall clock), never skipping field retention.
func (s *RedisStore) CheckExecution(ctx context.Context, key PartitionKey, executionID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s.client == nil {
		return false, ErrStorageUnavailable
	}
	if executionID == "" {
		return false, nil
	}
	_, _, execKey, _, _, _ := s.partitionKeys(key)
	nowArg := s.resolveNowMS(0)
	raw, err := s.client.Eval(ctx, LuaCheckExecution, []string{execKey}, executionID, strconv.FormatInt(nowArg, 10))
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	if arr, isSlice := toAnySlice(raw); isSlice && len(arr) > 0 {
		return false, fmt.Errorf("%w: CheckExecution failed: %s", ErrStorageUnavailable, toString(arr[0]))
	}
	v, err := toInt64(raw)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	return v != 0, nil
}

// Get performs a pure read-only lookup of a single live state record at nowMS.
func (s *RedisStore) Get(ctx context.Context, key PartitionKey, namespace, stateKey string, nowMS int64) (*Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.client == nil {
		return nil, ErrStorageUnavailable
	}
	nowMS = s.resolveNowMS(nowMS)
	if err := validateSafeNonNegInt64("now_ms", nowMS); err != nil {
		return nil, err
	}
	_, dataKey, _, _, _, _ := s.partitionKeys(key)
	field := encodeRedisField(namespace, stateKey)

	raw, err := s.client.Eval(ctx, LuaGetState, []string{dataKey}, field, strconv.FormatInt(nowMS, 10))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	if raw == nil {
		return nil, ErrKeyNotFound
	}
	arr, ok := toAnySlice(raw)
	if !ok || len(arr) == 0 {
		return nil, fmt.Errorf("%w: unexpected Get reply", ErrStorageUnavailable)
	}
	if s0, isStr := arr[0].(string); isStr && strings.HasPrefix(s0, "ERR_") {
		return nil, fmt.Errorf("%w: Get failed: %s", ErrStorageUnavailable, s0)
	}
	found, err := toInt64(arr[0])
	if err != nil {
		return nil, fmt.Errorf("%w: invalid Get reply status: %v", ErrStorageUnavailable, err)
	}
	if found == 0 {
		return nil, ErrKeyNotFound
	}
	if len(arr) < 2 {
		return nil, fmt.Errorf("%w: truncated Get reply", ErrStorageUnavailable)
	}
	encoded := toString(arr[1])
	if encoded == "" {
		return nil, ErrKeyNotFound
	}
	rec, err := decodeRedisRecord(namespace, stateKey, encoded)
	if err != nil {
		return nil, err
	}
	if rec.IsExpired(nowMS) {
		return nil, ErrKeyNotFound
	}
	return rec, nil
}

// MGet performs a pure read-only lookup of multiple live state records within namespace at nowMS.
func (s *RedisStore) MGet(ctx context.Context, key PartitionKey, namespace string, stateKeys []string, nowMS int64) (map[string]*Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.client == nil {
		return nil, ErrStorageUnavailable
	}
	result := make(map[string]*Record, len(stateKeys))
	if len(stateKeys) == 0 {
		return result, nil
	}
	nowMS = s.resolveNowMS(nowMS)
	if err := validateSafeNonNegInt64("now_ms", nowMS); err != nil {
		return nil, err
	}
	_, dataKey, _, _, _, _ := s.partitionKeys(key)

	args := make([]any, 0, len(stateKeys)+1)
	args = append(args, strconv.FormatInt(nowMS, 10))
	for _, k := range stateKeys {
		args = append(args, encodeRedisField(namespace, k))
	}

	raw, err := s.client.Eval(ctx, LuaMGetState, []string{dataKey}, args...)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	arr, ok := toAnySlice(raw)
	if !ok {
		return nil, fmt.Errorf("%w: unexpected MGet reply", ErrStorageUnavailable)
	}
	if len(arr) == 1 {
		if s0, isStr := arr[0].(string); isStr && strings.HasPrefix(s0, "ERR_") {
			return nil, fmt.Errorf("%w: MGet failed: %s", ErrStorageUnavailable, s0)
		}
	}
	for i, k := range stateKeys {
		if i >= len(arr) || arr[i] == nil {
			continue
		}
		if b, isBool := arr[i].(bool); isBool && !b {
			continue
		}
		encoded := toString(arr[i])
		if encoded == "" {
			continue
		}
		rec, err := decodeRedisRecord(namespace, k, encoded)
		if err != nil {
			return nil, err
		}
		if !rec.IsExpired(nowMS) {
			result[k] = rec
		}
	}
	return result, nil
}

// Commit executes LuaAtomicCommit to atomically verify lease fencing, recovery generation,
// execution/dedup idempotency, CAS versions, effective quotas, cooldown suppression,
// transactional outbox persistence, and checkpoint advancement in a single Redis round-trip.
func (s *RedisStore) Commit(ctx context.Context, req CommitRequest) (*CommitResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.client == nil {
		return nil, ErrStorageUnavailable
	}
	if req.Lease == nil {
		return nil, ErrFenced
	}

	nowMS := s.resolveNowMS(req.NowMS)
	if err := validateSafeNonNegInt64("now_ms", nowMS); err != nil {
		return nil, err
	}
	cdNowMS := req.CooldownNowMS
	if cdNowMS <= 0 {
		cdNowMS = nowMS
	}
	if err := validateSafeNonNegInt64("cooldown_now_ms", cdNowMS); err != nil {
		return nil, err
	}
	if err := validateSafeUint64("fence_token", req.Lease.FenceToken); err != nil {
		return nil, err
	}
	if err := validateSafeUint64("recovery_generation", req.Lease.RecoveryGeneration); err != nil {
		return nil, err
	}

	retainMS := req.ExecutionRetainMS
	if retainMS <= 0 {
		retainMS = DefaultExecutionRetainMS
	}
	if _, ok := checkedAddSafeLuaNonNeg(nowMS, retainMS); !ok {
		return nil, fmt.Errorf("%w: execution_retain_ms overflow", ErrInvalidArgument)
	}
	if err := validateSafeSignedInt64("next_watermark_ms", req.NextWatermarkMS); err != nil {
		return nil, err
	}
	if req.HasExpectedWatermark {
		if err := validateSafeSignedInt64("expected_watermark_ms", req.ExpectedWatermarkMS); err != nil {
			return nil, err
		}
	}
	if req.HasExpectedRevision {
		if err := validateSafeUint64("expected_revision", req.ExpectedRevision); err != nil {
			return nil, err
		}
	}
	if err := validateUTF8Identity("execution_id", req.ExecutionID); err != nil {
		return nil, err
	}
	if err := validateUTF8Identity("dedup_key", req.DedupKey); err != nil {
		return nil, err
	}
	if err := validateUTF8Identity("next_cursor", req.NextCursor); err != nil {
		return nil, err
	}

	canonicalExecID := req.ExecutionID
	if canonicalExecID == "" && req.DedupKey != "" {
		canonicalExecID = "dedup:" + req.DedupKey
	}
	if req.EnsureCallbackOutbox && canonicalExecID == "" {
		return nil, fmt.Errorf("%w: EnsureCallbackOutbox requires execution_id or dedup_key", ErrInvalidArgument)
	}

	outboxMaxItemBytes := req.OutboxMaxItemBytes
	if outboxMaxItemBytes <= 0 {
		outboxMaxItemBytes = DefaultMaxOutboxItemBytes
	}

	q := effectiveQuota(s.quota, req.EffectiveQuota)
	if len(canonicalExecID) > q.MaxKeyBytes || len(req.DedupKey) > q.MaxKeyBytes {
		return nil, ErrKeyTooLarge
	}

	// Pre-validate ALL mutation, cooldown, and outbox parameters BEFORE touching Redis.
	for _, m := range req.Mutations {
		if err := validateUTF8Identity("namespace", m.Namespace); err != nil {
			return nil, err
		}
		if err := validateUTF8Identity("key", m.Key); err != nil {
			return nil, err
		}
		if err := validateUTF8Identity("value_type", m.ValueType); err != nil {
			return nil, err
		}
		if len(m.Namespace) > q.MaxKeyBytes || len(m.Key) > q.MaxKeyBytes {
			return nil, ErrKeyTooLarge
		}
		if len(m.ValueType) > MaxValueTypeBytes {
			return nil, ErrValueTooLarge
		}
		if err := validateSafeUint64("expected_version", m.ExpectedVersion); err != nil {
			return nil, err
		}
		switch m.Kind {
		case OpPut, OpCAS:
			if len(m.Value) > q.MaxValueBytes {
				return nil, ErrValueTooLarge
			}
			mode, err := ParseTTLMode(string(m.TTLMode))
			if err != nil {
				return nil, err
			}
			if _, err := checkedComputeExpiresAtMS(mode, m.TTLMS, m.ExpiresAtMS, nowMS, nil); err != nil {
				return nil, err
			}
		case OpDelete:
		default:
			return nil, fmt.Errorf("%w: unsupported mutation kind %q", ErrInvalidArgument, m.Kind)
		}
	}

	for _, cd := range req.Cooldowns {
		if err := validateUTF8Identity("cooldown rule_id", cd.RuleID); err != nil {
			return nil, err
		}
		if err := validateUTF8Identity("cooldown dim_key", cd.DimKey); err != nil {
			return nil, err
		}
		if len(cd.RuleID) > q.MaxKeyBytes || len(cd.DimKey) > q.MaxKeyBytes {
			return nil, ErrKeyTooLarge
		}
		if cd.KeepaliveSec < 0 {
			return nil, fmt.Errorf("%w: negative cooldown keepalive_sec %d", ErrInvalidArgument, cd.KeepaliveSec)
		}
		if cd.KeepaliveSec > 0 {
			trigMS := cd.TriggerMS
			if trigMS <= 0 {
				trigMS = cdNowMS
			}
			if err := validateSafeNonNegInt64("cooldown trigger_ms", trigMS); err != nil {
				return nil, err
			}
			keepaliveMS, ok := checkedMulSafeLuaNonNeg(cd.KeepaliveSec, 1000)
			if !ok {
				return nil, fmt.Errorf("%w: cooldown keepalive overflow", ErrInvalidArgument)
			}
			if _, ok := checkedAddSafeLuaNonNeg(trigMS, keepaliveMS); !ok {
				return nil, fmt.Errorf("%w: cooldown expiry overflow", ErrInvalidArgument)
			}
		}
	}

	outboxJSONElems := make([]string, len(req.Outbox))
	for i, item := range req.Outbox {
		if err := validateUTF8Identity("outbox output_id", item.OutputID); err != nil {
			return nil, err
		}
		if err := validateUTF8Identity("outbox kind", item.Kind); err != nil {
			return nil, err
		}
		if len(item.OutputID) > q.MaxKeyBytes {
			return nil, ErrKeyTooLarge
		}
		if len(item.Kind) > MaxValueTypeBytes || len(item.Payload) > outboxMaxItemBytes {
			return nil, ErrValueTooLarge
		}
		elem, err := outboxItemToJSONElement(item)
		if err != nil {
			return nil, err
		}
		outboxJSONElems[i] = elem
	}

	advCP := "0"
	if req.AdvanceCheckpoint {
		advCP = "1"
	}
	reqReady := "0"
	if req.RequireReadySentinel {
		reqReady = "1"
	}
	hasExpWM := "0"
	if req.HasExpectedWatermark {
		hasExpWM = "1"
	}
	hasExpRev := "0"
	if req.HasExpectedRevision {
		hasExpRev = "1"
	}
	ensureCB := "0"
	var cbDeliveryID string
	if req.EnsureCallbackOutbox {
		ensureCB = "1"
	}
	if len(req.Outbox) > 0 || req.EnsureCallbackOutbox {
		if canonicalExecID == "" {
			return nil, fmt.Errorf("%w: outbox delivery requires execution_id or dedup_key", ErrInvalidArgument)
		}
		cbDeliveryID = deterministicCallbackDeliveryID(req.Lease.Partition, canonicalExecID)
	}

	keys := s.allPartitionKeys(req.Lease.Partition)

	args := make([]any, 0, 26+len(req.Mutations)*10+len(req.Cooldowns)*5+len(req.Outbox)*5)
	args = append(args,
		req.Lease.Owner,
		strconv.FormatUint(req.Lease.FenceToken, 10),
		strconv.FormatUint(req.Lease.RecoveryGeneration, 10),
		strconv.FormatInt(nowMS, 10),
		canonicalExecID,
		req.DedupKey,
		strconv.FormatInt(retainMS, 10),
		advCP,
		strconv.FormatInt(req.NextWatermarkMS, 10),
		req.NextCursor,
		strconv.Itoa(q.MaxKeyBytes),
		strconv.Itoa(q.MaxValueBytes),
		strconv.Itoa(q.MaxKeysPerPartition),
		strconv.FormatInt(q.MaxBytesPerPartition, 10),
		strconv.Itoa(outboxMaxItemBytes),
		reqReady,
		hasExpWM,
		strconv.FormatInt(req.ExpectedWatermarkMS, 10),
		hasExpRev,
		strconv.FormatUint(req.ExpectedRevision, 10),
		ensureCB,
		cbDeliveryID,
		strconv.Itoa(len(req.Mutations)),
		strconv.Itoa(len(req.Cooldowns)),
		strconv.Itoa(len(req.Outbox)),
		strconv.FormatInt(cdNowMS, 10),
	)

	for _, m := range req.Mutations {
		hasExp := "0"
		if m.HasExpectedVersion {
			hasExp = "1"
		}
		mode, _ := ParseTTLMode(string(m.TTLMode))
		if mode == "" {
			mode = TTLNone
		}
		args = append(args,
			string(m.Kind),
			m.Namespace,
			m.Key,
			hasExp,
			strconv.FormatUint(m.ExpectedVersion, 10),
			string(m.Value),
			m.ValueType,
			string(mode),
			strconv.FormatInt(m.TTLMS, 10),
			strconv.FormatInt(m.ExpiresAtMS, 10),
		)
	}
	for _, cd := range req.Cooldowns {
		args = append(args,
			cd.RuleID,
			cd.DimKey,
			strconv.FormatInt(cd.KeepaliveSec, 10),
			strconv.FormatInt(cd.TriggerMS, 10),
			strconv.Itoa(cd.Ordinal),
		)
	}
	for i, item := range req.Outbox {
		args = append(args,
			item.OutputID,
			item.Kind,
			string(item.Payload),
			strconv.Itoa(item.Ordinal),
			outboxJSONElems[i],
		)
	}

	raw, err := s.client.Eval(ctx, LuaAtomicCommit, keys, args...)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	arr, ok := toAnySlice(raw)
	if !ok || len(arr) == 0 {
		return nil, fmt.Errorf("%w: unexpected Commit reply", ErrStorageUnavailable)
	}

	switch code := toString(arr[0]); code {
	case "OK", "ALREADY_COMMITTED":
		if len(arr) < 11 {
			return nil, fmt.Errorf("%w: malformed Commit reply length %d", ErrStorageUnavailable, len(arr))
		}
		committedAt, err := toInt64(arr[1])
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
		}
		writtenKeys, err := toInt64(arr[2])
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
		}
		filtered := parseFilteredOrdinalsCSV(toString(arr[3]))
		activeKeys, err := toInt64(arr[4])
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
		}
		activeBytes, err := toInt64(arr[5])
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
		}
		outbox, err := decodeOutboxBlob(toString(arr[6]))
		if err != nil {
			return nil, err
		}
		resCanonID := toString(arr[7])
		commitRev, err := toUint64(arr[8])
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
		}
		resWM, err := toInt64(arr[9])
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
		}
		resCursor := toString(arr[10])
		return &CommitResult{
			AlreadyCommitted:     code == "ALREADY_COMMITTED",
			CanonicalExecutionID: resCanonID,
			CommitRevision:       commitRev,
			WatermarkMS:          resWM,
			Cursor:               resCursor,
			FilteredOrdinals:     filtered,
			CommittedOutbox:      outbox,
			CommittedAtMS:        committedAt,
			WrittenKeys:          int(writtenKeys),
			ActiveKeys:           int(activeKeys),
			ActiveBytes:          activeBytes,
		}, nil

	case "ERR_FENCED":
		return nil, ErrFenced
	case "ERR_PARTITION_BLOCKED":
		return nil, ErrPartitionBlocked
	case "ERR_WATERMARK_CONFLICT":
		return nil, ErrWatermarkConflict
	case "ERR_REVISION_CONFLICT":
		return nil, ErrRevisionConflict
	case "ERR_CAS_CONFLICT":
		return nil, ErrCASConflict
	case "ERR_QUOTA_EXCEEDED":
		return nil, ErrQuotaExceeded
	case "ERR_KEY_TOO_LARGE":
		return nil, ErrKeyTooLarge
	case "ERR_VALUE_TOO_LARGE":
		return nil, ErrValueTooLarge
	case "ERR_INVALID_ARG", "ERR_INVALID_TIMESTAMP", "ERR_INVALID_MUTATION", "ERR_OVERFLOW":
		return nil, fmt.Errorf("%w: commit rejected: %s", ErrInvalidArgument, code)
	default:
		return nil, fmt.Errorf("%w: commit rejected: %s", ErrStorageUnavailable, code)
	}
}

// ExportPartition atomically exports a consistent PartitionSnapshot (schema v2) from Redis,
// including live records, unexpired execution/dedup receipts (with committed outbox),
// unexpired cooldowns, recovery generation, commit revision, lifecycle state, deliveries,
// and monotonic key version floors using 12 same-slot keys.
func (s *RedisStore) ExportPartition(ctx context.Context, key PartitionKey, nowMS int64) (*PartitionSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.client == nil {
		return nil, ErrStorageUnavailable
	}
	nowMS = s.resolveNowMS(nowMS)
	if err := validateSafeNonNegInt64("now_ms", nowMS); err != nil {
		return nil, err
	}
	keys := s.allPartitionKeys(key)

	raw, err := s.client.Eval(ctx, LuaExportPartition, keys, strconv.FormatInt(nowMS, 10))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	arr, ok := toAnySlice(raw)
	if !ok || len(arr) < 1 {
		return nil, fmt.Errorf("%w: unexpected ExportPartition reply", ErrStorageUnavailable)
	}
	if s0, isStr := arr[0].(string); isStr && strings.HasPrefix(s0, "ERR_") {
		return nil, fmt.Errorf("%w: ExportPartition failed: %s", ErrStorageUnavailable, s0)
	}
	if len(arr) < 12 {
		return nil, fmt.Errorf("%w: truncated ExportPartition reply length %d", ErrStorageUnavailable, len(arr))
	}

	fence, err := toUint64(arr[0])
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	gen, err := toUint64(arr[1])
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	wm, err := toInt64(arr[2])
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	cursor := toString(arr[3])
	commitRev, err := toUint64(arr[4])
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	lifecycleState := PartitionLifecycleState(toString(arr[5]))

	pos := 6
	readCount := func() (int, error) {
		if pos >= len(arr) {
			return 0, fmt.Errorf("%w: truncated ExportPartition section count", ErrStorageUnavailable)
		}
		n, err := toInt64(arr[pos])
		if err != nil || n < 0 {
			return 0, fmt.Errorf("%w: invalid ExportPartition section count", ErrStorageUnavailable)
		}
		pos++
		return int(n), nil
	}

	// 1. Records.
	numRecs, err := readCount()
	if err != nil {
		return nil, err
	}
	if numRecs > (len(arr)-pos)/2 {
		return nil, fmt.Errorf("%w: truncated ExportPartition records", ErrStorageUnavailable)
	}
	recs := make([]Record, 0, numRecs)
	for i := 0; i < numRecs; i++ {
		ns, k, err := decodeRedisField(toString(arr[pos]))
		if err != nil {
			return nil, err
		}
		rec, err := decodeRedisRecord(ns, k, toString(arr[pos+1]))
		if err != nil {
			return nil, err
		}
		pos += 2
		if rec.IsExpired(nowMS) {
			continue
		}
		recs = append(recs, *rec)
	}
	sort.Slice(recs, func(i, j int) bool {
		if recs[i].Namespace != recs[j].Namespace {
			return recs[i].Namespace < recs[j].Namespace
		}
		return recs[i].Key < recs[j].Key
	})

	// 2. Executions.
	numExecs, err := readCount()
	if err != nil {
		return nil, err
	}
	if numExecs > (len(arr)-pos)/2 {
		return nil, fmt.Errorf("%w: truncated ExportPartition executions", ErrStorageUnavailable)
	}
	rawExecs := make(map[string]*execReceipt, numExecs)
	for i := 0; i < numExecs; i++ {
		eid := toString(arr[pos])
		rcpt, err := decodeRedisReceipt(toString(arr[pos+1]))
		if err != nil {
			return nil, err
		}
		pos += 2
		rawExecs[eid] = rcpt
	}

	// 3. Dedups.
	numDedups, err := readCount()
	if err != nil {
		return nil, err
	}
	if numDedups > (len(arr)-pos)/2 {
		return nil, fmt.Errorf("%w: truncated ExportPartition dedups", ErrStorageUnavailable)
	}
	type rawDedup struct {
		dk     string
		retain int64
		canon  string
	}
	rawDedups := make([]rawDedup, 0, numDedups)
	for i := 0; i < numDedups; i++ {
		dk := toString(arr[pos])
		retain, canon, err := decodeRedisDedupPtr(toString(arr[pos+1]))
		if err != nil {
			return nil, err
		}
		pos += 2
		rawDedups = append(rawDedups, rawDedup{dk: dk, retain: retain, canon: canon})
	}

	// 4. Cooldowns.
	numCDs, err := readCount()
	if err != nil {
		return nil, err
	}
	if numCDs > (len(arr)-pos)/2 {
		return nil, fmt.Errorf("%w: truncated ExportPartition cooldowns", ErrStorageUnavailable)
	}
	var cds []CooldownEntry
	for i := 0; i < numCDs; i++ {
		ruleID, dimKey, err := decodeRedisField(toString(arr[pos]))
		if err != nil {
			return nil, err
		}
		expMS, err := toInt64(arr[pos+1])
		if err != nil {
			return nil, fmt.Errorf("%w: invalid cooldown expiry: %v", ErrStorageUnavailable, err)
		}
		pos += 2
		if nowMS >= expMS {
			continue
		}
		cds = append(cds, CooldownEntry{
			RuleID:      ruleID,
			DimKey:      dimKey,
			ExpiresAtMS: expMS,
		})
	}
	sort.Slice(cds, func(i, j int) bool {
		if cds[i].RuleID != cds[j].RuleID {
			return cds[i].RuleID < cds[j].RuleID
		}
		return cds[i].DimKey < cds[j].DimKey
	})

	// 5. KeyVersions.
	numVers, err := readCount()
	if err != nil {
		return nil, err
	}
	if numVers > (len(arr)-pos)/2 {
		return nil, fmt.Errorf("%w: truncated ExportPartition key_versions", ErrStorageUnavailable)
	}
	verMap := make(map[stateMapKey]uint64, numVers+len(recs))
	for i := 0; i < numVers; i++ {
		ns, k, err := decodeRedisField(toString(arr[pos]))
		if err != nil {
			return nil, err
		}
		v, err := toUint64(arr[pos+1])
		if err != nil {
			return nil, fmt.Errorf("%w: invalid key version: %v", ErrStorageUnavailable, err)
		}
		pos += 2
		if v > 0 {
			verMap[stateMapKey{ns: ns, key: k}] = v
		}
	}
	for i := range recs {
		mk := stateMapKey{ns: recs[i].Namespace, key: recs[i].Key}
		if recs[i].Version > verMap[mk] {
			verMap[mk] = recs[i].Version
		}
	}
	var kvs []KeyVersionEntry
	if len(verMap) > 0 {
		kvs = make([]KeyVersionEntry, 0, len(verMap))
		for mk, v := range verMap {
			kvs = append(kvs, KeyVersionEntry{Namespace: mk.ns, Key: mk.key, Version: v})
		}
		sort.Slice(kvs, func(i, j int) bool {
			if kvs[i].Namespace != kvs[j].Namespace {
				return kvs[i].Namespace < kvs[j].Namespace
			}
			return kvs[i].Key < kvs[j].Key
		})
	}

	// 6. Deliveries.
	numDels, err := readCount()
	if err != nil {
		return nil, err
	}
	if numDels > (len(arr)-pos)/2 {
		return nil, fmt.Errorf("%w: truncated ExportPartition deliveries", ErrStorageUnavailable)
	}
	delsMap := make(map[string]DeliveryItem, numDels)
	var dels []DeliveryItem
	activeExecs := make(map[string]bool)
	for i := 0; i < numDels; i++ {
		did := toString(arr[pos])
		item, err := decodeRedisDelivery(did, toString(arr[pos+1]))
		if err != nil {
			return nil, err
		}
		pos += 2
		delsMap[did] = *item
		dels = append(dels, *item)
		if item.Status.IsActive() && item.ExecutionID != "" {
			activeExecs[item.ExecutionID] = true
		}
	}
	sort.Slice(dels, func(i, j int) bool { return dels[i].DeliveryID < dels[j].DeliveryID })

	var execs []ExecutionReceipt
	exportedExecs := make(map[string]bool, len(rawExecs))
	for eid, rcpt := range rawExecs {
		if nowMS >= rcpt.RetainUntilMS && !activeExecs[eid] {
			continue
		}
		exportedExecs[eid] = true
		var exDels []DeliveryItem
		for _, did := range rcpt.DeliveryIDs {
			if di, ok := delsMap[did]; ok {
				exDels = append(exDels, di.Clone())
			}
		}
		execs = append(execs, ExecutionReceipt{
			ExecutionID:          eid,
			CanonicalExecutionID: eid,
			CommittedAtMS:        rcpt.CommittedAtMS,
			RetainUntilMS:        rcpt.RetainUntilMS,
			WatermarkMS:          rcpt.WatermarkMS,
			Cursor:               rcpt.Cursor,
			CommitRevision:       rcpt.CommitRevision,
			FilteredOrdinals:     rcpt.FilteredOrdinals,
			WrittenKeys:          rcpt.WrittenKeys,
			CommittedOutbox:      rcpt.CommittedOutbox,
			Deliveries:           exDels,
		})
	}
	sort.Slice(execs, func(i, j int) bool { return execs[i].ExecutionID < execs[j].ExecutionID })

	var dedups []DedupEntry
	for _, rd := range rawDedups {
		if nowMS >= rd.retain && !exportedExecs[rd.canon] {
			continue
		}
		entry := DedupEntry{
			DedupKey:             rd.dk,
			CanonicalExecutionID: rd.canon,
			RetainUntilMS:        rd.retain,
		}
		if rcpt, ok := rawExecs[rd.canon]; ok {
			entry.CommittedAtMS = rcpt.CommittedAtMS
			entry.FilteredOrdinals = cloneIntBoolMap(rcpt.FilteredOrdinals)
			entry.WrittenKeys = rcpt.WrittenKeys
			entry.CommittedOutbox = cloneOutbox(rcpt.CommittedOutbox)
		}
		dedups = append(dedups, entry)
	}
	sort.Slice(dedups, func(i, j int) bool { return dedups[i].DedupKey < dedups[j].DedupKey })

	snap := &PartitionSnapshot{
		SchemaVersion:      SnapshotSchemaVersion,
		Partition:          key,
		RecoveryGeneration: gen,
		FenceToken:         fence,
		CommitRevision:     commitRev,
		LifecycleState:     lifecycleState,
		WatermarkMS:        wm,
		Cursor:             cursor,
		Records:            recs,
		Executions:         execs,
		Dedups:             dedups,
		Cooldowns:          cds,
		KeyVersions:        kvs,
		Deliveries:         dels,
		CreatedAtMS:        nowMS,
	}
	digest, err := snap.ComputeSHA256()
	if err != nil {
		return nil, err
	}
	snap.SHA256 = digest
	return snap, nil
}

// ImportPartition validates snap and atomically imports it into Redis using 12 same-slot keys,
// rejecting active unexpired leases (against Redis server TIME) and stale watermarks,
// bumping recovery_generation monotonically, and restoring records, executions, dedups,
// cooldowns, key version floors, deliveries, and rebuilding pending_delivery ZSET.
func (s *RedisStore) ImportPartition(ctx context.Context, snap *PartitionSnapshot, nowMS int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.client == nil {
		return ErrStorageUnavailable
	}
	nowMS = s.resolveNowMS(nowMS)
	if err := validateSafeNonNegInt64("now_ms", nowMS); err != nil {
		return err
	}
	if err := ValidateSnapshot(snap, s.quota, nowMS); err != nil {
		return err
	}

	metaKey, dataKey, execKey, dedupKey, cooldownKey, ttlKey := s.partitionKeys(snap.Partition)
	verKey, execTTLKey, dedupTTLKey, cooldownTTLKey := s.extraPartitionKeys(snap.Partition)
	deliveryKey, pendingDeliveryKey := s.deliveryPartitionKeys(snap.Partition)
	keys := []string{
		metaKey, dataKey, ttlKey, execKey, dedupKey, cooldownKey,
		verKey, execTTLKey, dedupTTLKey, cooldownTTLKey,
		deliveryKey, pendingDeliveryKey,
	}

	liveRecs := make([]Record, 0, len(snap.Records))
	verMap := make(map[stateMapKey]uint64, len(snap.Records)+len(snap.KeyVersions))
	for i := range snap.Records {
		mk := stateMapKey{ns: snap.Records[i].Namespace, key: snap.Records[i].Key}
		if snap.Records[i].Version > verMap[mk] {
			verMap[mk] = snap.Records[i].Version
		}
		if !snap.Records[i].IsExpired(nowMS) {
			liveRecs = append(liveRecs, snap.Records[i])
		}
	}
	for _, kv := range snap.KeyVersions {
		mk := stateMapKey{ns: kv.Namespace, key: kv.Key}
		if kv.Version > verMap[mk] {
			verMap[mk] = kv.Version
		}
	}

	activeExecs := make(map[string]bool)
	execDIDs := make(map[string][]string)
	for i := range snap.Deliveries {
		d := &snap.Deliveries[i]
		if d.ExecutionID != "" {
			execDIDs[d.ExecutionID] = append(execDIDs[d.ExecutionID], d.DeliveryID)
			if d.Status.IsActive() {
				activeExecs[d.ExecutionID] = true
			}
		}
	}

	liveExecs := make([]ExecutionReceipt, 0, len(snap.Executions))
	seenExecs := make(map[string]bool, len(snap.Executions))
	for _, ex := range snap.Executions {
		if nowMS >= ex.RetainUntilMS && !activeExecs[ex.ExecutionID] {
			continue
		}
		seenExecs[ex.ExecutionID] = true
		liveExecs = append(liveExecs, ex)
	}
	liveDedups := make([]DedupEntry, 0, len(snap.Dedups))
	for _, dd := range snap.Dedups {
		canonID := dd.CanonicalExecutionID
		if canonID == "" {
			canonID = "dedup:" + dd.DedupKey
			if !seenExecs[canonID] && nowMS < dd.RetainUntilMS {
				seenExecs[canonID] = true
				liveExecs = append(liveExecs, ExecutionReceipt{
					ExecutionID:          canonID,
					CanonicalExecutionID: canonID,
					CommittedAtMS:        dd.CommittedAtMS,
					RetainUntilMS:        dd.RetainUntilMS,
					FilteredOrdinals:     dd.FilteredOrdinals,
					WrittenKeys:          dd.WrittenKeys,
					CommittedOutbox:      dd.CommittedOutbox,
				})
			}
			dd.CanonicalExecutionID = canonID
		}
		if nowMS >= dd.RetainUntilMS && !activeExecs[canonID] {
			continue
		}
		liveDedups = append(liveDedups, dd)
	}
	liveCDs := make([]CooldownEntry, 0, len(snap.Cooldowns))
	for _, cd := range snap.Cooldowns {
		if nowMS < cd.ExpiresAtMS {
			liveCDs = append(liveCDs, cd)
		}
	}

	args := make([]any, 0, 14+len(liveRecs)*2+len(liveExecs)*3+len(liveDedups)*3+len(liveCDs)*2+len(verMap)*2+len(snap.Deliveries)*4)
	args = append(args,
		strconv.FormatInt(nowMS, 10),
		strconv.FormatUint(snap.FenceToken, 10),
		strconv.FormatUint(snap.RecoveryGeneration, 10),
		strconv.FormatInt(snap.WatermarkMS, 10),
		snap.Cursor,
		strconv.FormatUint(snap.CommitRevision, 10),
		string(snap.LifecycleState),
	)

	// Records section.
	args = append(args, strconv.Itoa(len(liveRecs)))
	for i := range liveRecs {
		rec := &liveRecs[i]
		args = append(args, encodeRedisField(rec.Namespace, rec.Key), encodeRedisRecord(rec))
	}

	// Executions section.
	args = append(args, strconv.Itoa(len(liveExecs)))
	for i := range liveExecs {
		ex := &liveExecs[i]
		dids := execDIDs[ex.ExecutionID]
		if len(dids) == 0 && len(ex.Deliveries) > 0 {
			for j := range ex.Deliveries {
				dids = append(dids, ex.Deliveries[j].DeliveryID)
			}
		}
		args = append(args,
			ex.ExecutionID,
			strconv.FormatInt(ex.RetainUntilMS, 10),
			encodeRedisReceipt(ex.RetainUntilMS, ex.CommittedAtMS, ex.WrittenKeys, ex.FilteredOrdinals, ex.CommitRevision, ex.WatermarkMS, ex.Cursor, dids, ex.CommittedOutbox),
		)
	}

	// Dedups section.
	args = append(args, strconv.Itoa(len(liveDedups)))
	for i := range liveDedups {
		dd := &liveDedups[i]
		args = append(args,
			dd.DedupKey,
			strconv.FormatInt(dd.RetainUntilMS, 10),
			encodeRedisDedupPtr(dd.RetainUntilMS, dd.CanonicalExecutionID),
		)
	}

	// Cooldowns section.
	args = append(args, strconv.Itoa(len(liveCDs)))
	for i := range liveCDs {
		cd := &liveCDs[i]
		args = append(args,
			encodeRedisField(cd.RuleID, cd.DimKey),
			strconv.FormatInt(cd.ExpiresAtMS, 10),
		)
	}

	// KeyVersions section.
	kvKeys := make([]stateMapKey, 0, len(verMap))
	for mk := range verMap {
		kvKeys = append(kvKeys, mk)
	}
	sort.Slice(kvKeys, func(i, j int) bool {
		if kvKeys[i].ns != kvKeys[j].ns {
			return kvKeys[i].ns < kvKeys[j].ns
		}
		return kvKeys[i].key < kvKeys[j].key
	})
	args = append(args, strconv.Itoa(len(kvKeys)))
	for _, mk := range kvKeys {
		args = append(args, encodeRedisField(mk.ns, mk.key), strconv.FormatUint(verMap[mk], 10))
	}

	// Deliveries section.
	args = append(args, strconv.Itoa(len(snap.Deliveries)))
	for i := range snap.Deliveries {
		d := &snap.Deliveries[i]
		var dueScore int64
		if d.Status == DeliverySending {
			dueScore = d.ClaimExpiresMS
		} else {
			dueScore = d.NextAttemptMS
		}
		args = append(args,
			d.DeliveryID,
			string(d.Status),
			strconv.FormatInt(dueScore, 10),
			encodeRedisDelivery(d),
		)
	}

	raw, err := s.client.Eval(ctx, LuaImportPartition, keys, args...)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	arr, ok := toAnySlice(raw)
	if !ok || len(arr) == 0 {
		return fmt.Errorf("%w: unexpected ImportPartition reply", ErrStorageUnavailable)
	}
	switch code := toString(arr[0]); code {
	case "OK":
		return nil
	case "ERR_FENCED":
		return ErrFenced
	case "ERR_STALE_SNAPSHOT":
		return ErrStaleSnapshot
	case "ERR_CORRUPTED_SNAPSHOT":
		return ErrCorruptedSnapshot
	case "ERR_INVALID_ARG", "ERR_OVERFLOW":
		return fmt.Errorf("%w: ImportPartition rejected: %s", ErrInvalidArgument, code)
	default:
		return fmt.Errorf("%w: ImportPartition failed: %s", ErrStorageUnavailable, code)
	}
}

// LookupExecution resolves executionID or dedupKey -> canonical execution receipt + live DeliveryItems.
// Returns (nil, nil) if neither has a live committed receipt.
func (s *RedisStore) LookupExecution(ctx context.Context, key PartitionKey, executionID, dedupKey string) (*ExecutionReceipt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.client == nil {
		return nil, ErrStorageUnavailable
	}
	if executionID == "" && dedupKey == "" {
		return nil, nil
	}
	_, _, execKey, dedupKeyName, _, _ := s.partitionKeys(key)
	deliveryKey, _ := s.deliveryPartitionKeys(key)
	nowMS := s.resolveNowMS(0)

	raw, err := s.client.Eval(ctx, LuaLookupExecution,
		[]string{execKey, dedupKeyName, deliveryKey},
		executionID, dedupKey, strconv.FormatInt(nowMS, 10),
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	arr, ok := toAnySlice(raw)
	if !ok || len(arr) == 0 {
		return nil, fmt.Errorf("%w: unexpected LookupExecution reply", ErrStorageUnavailable)
	}
	switch toString(arr[0]) {
	case "NOT_FOUND":
		return nil, nil
	case "FOUND":
		if len(arr) < 4 {
			return nil, fmt.Errorf("%w: truncated LookupExecution reply", ErrStorageUnavailable)
		}
	default:
		return nil, fmt.Errorf("%w: LookupExecution failed: %s", ErrStorageUnavailable, toString(arr[0]))
	}

	canonID := toString(arr[1])
	rcpt, err := decodeRedisReceipt(toString(arr[2]))
	if err != nil {
		return nil, err
	}
	numDels, err := toInt64(arr[3])
	if err != nil || numDels < 0 {
		return nil, fmt.Errorf("%w: invalid LookupExecution delivery count", ErrStorageUnavailable)
	}
	pos := 4
	if int(numDels) > (len(arr)-pos)/2 {
		return nil, fmt.Errorf("%w: truncated LookupExecution deliveries", ErrStorageUnavailable)
	}
	var dels []DeliveryItem
	for i := 0; i < int(numDels); i++ {
		did := toString(arr[pos])
		item, err := decodeRedisDelivery(did, toString(arr[pos+1]))
		if err != nil {
			return nil, err
		}
		pos += 2
		dels = append(dels, *item)
	}
	return &ExecutionReceipt{
		ExecutionID:          canonID,
		CanonicalExecutionID: canonID,
		CommittedAtMS:        rcpt.CommittedAtMS,
		RetainUntilMS:        rcpt.RetainUntilMS,
		WatermarkMS:          rcpt.WatermarkMS,
		Cursor:               rcpt.Cursor,
		CommitRevision:       rcpt.CommitRevision,
		FilteredOrdinals:     rcpt.FilteredOrdinals,
		WrittenKeys:          rcpt.WrittenKeys,
		CommittedOutbox:      rcpt.CommittedOutbox,
		Deliveries:           dels,
	}, nil
}

// ClaimDelivery atomically claims a PENDING, RETRY, or claim-expired SENDING DeliveryItem
// and updates pending_delivery ZSET score to claim_expires_ms.
func (s *RedisStore) ClaimDelivery(ctx context.Context, ref DeliveryRef, owner string, ttl time.Duration) (*DeliveryClaim, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.client == nil {
		return nil, ErrStorageUnavailable
	}
	if ref.DeliveryID == "" {
		return nil, fmt.Errorf("%w: delivery_id must not be empty", ErrInvalidArgument)
	}
	ttlMS, err := validateLeaseParams(owner, ttl)
	if err != nil {
		return nil, err
	}
	deliveryKey, pendingKey := s.deliveryPartitionKeys(ref.Partition)
	claimToken := randomHexBytes(16)

	raw, err := s.client.Eval(ctx, LuaClaimDelivery,
		[]string{deliveryKey, pendingKey},
		ref.DeliveryID,
		ref.ExecutionID,
		owner,
		claimToken,
		strconv.FormatInt(ttlMS, 10),
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	arr, ok := toAnySlice(raw)
	if !ok || len(arr) == 0 {
		return nil, fmt.Errorf("%w: unexpected ClaimDelivery reply", ErrStorageUnavailable)
	}
	switch code := toString(arr[0]); code {
	case "OK":
		if len(arr) < 2 {
			return nil, fmt.Errorf("%w: malformed ClaimDelivery reply", ErrStorageUnavailable)
		}
		item, err := decodeRedisDelivery(ref.DeliveryID, toString(arr[1]))
		if err != nil {
			return nil, err
		}
		claimRef := ref
		claimRef.ExecutionID = item.ExecutionID
		if claimRef.Mode == "" {
			claimRef.Mode = ref.Partition.Mode
		}
		if claimRef.Version <= 0 {
			claimRef.Version = 1
		}
		return &DeliveryClaim{
			Ref:         claimRef,
			Item:        *item,
			ClaimToken:  claimToken,
			Owner:       owner,
			ExpiresAtMS: item.ClaimExpiresMS,
		}, nil
	case "ERR_NOT_FOUND":
		return nil, ErrDeliveryNotFound
	case "ERR_CLAIM_CONFLICT":
		return nil, ErrDeliveryClaimConflict
	case "ERR_INVALID_STATE":
		return nil, ErrDeliveryInvalidState
	case "ERR_INVALID_ARG", "ERR_INVALID_TIMESTAMP":
		return nil, fmt.Errorf("%w: ClaimDelivery rejected: %s", ErrInvalidArgument, code)
	default:
		return nil, fmt.Errorf("%w: ClaimDelivery failed: %s", ErrStorageUnavailable, code)
	}
}

// AckDelivery marks a claimed delivery as DELIVERED, trims its Payload to empty,
// and removes it from pending_delivery ZSET.
func (s *RedisStore) AckDelivery(ctx context.Context, claim *DeliveryClaim) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.client == nil {
		return ErrStorageUnavailable
	}
	if err := validateDeliveryClaim(claim); err != nil {
		return err
	}
	deliveryKey, pendingKey := s.deliveryPartitionKeys(claim.Ref.Partition)
	raw, err := s.client.Eval(ctx, LuaAckDelivery,
		[]string{deliveryKey, pendingKey},
		claim.Ref.DeliveryID, claim.Owner, claim.ClaimToken,
	)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	return mapDeliveryMutationReply("AckDelivery", raw)
}

// RetryDelivery transitions a claimed delivery to RETRY at nextAttemptMS and updates pending_delivery ZSET.
func (s *RedisStore) RetryDelivery(ctx context.Context, claim *DeliveryClaim, nextAttemptMS int64, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.client == nil {
		return ErrStorageUnavailable
	}
	if err := validateDeliveryClaim(claim); err != nil {
		return err
	}
	if err := validateSafeNonNegInt64("next_attempt_ms", nextAttemptMS); err != nil {
		return err
	}
	deliveryKey, pendingKey := s.deliveryPartitionKeys(claim.Ref.Partition)
	raw, err := s.client.Eval(ctx, LuaRetryDelivery,
		[]string{deliveryKey, pendingKey},
		claim.Ref.DeliveryID, claim.Owner, claim.ClaimToken,
		strconv.FormatInt(nextAttemptMS, 10),
		truncateDeliveryError(reason),
	)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	return mapDeliveryMutationReply("RetryDelivery", raw)
}

// DeadLetterDelivery permanently marks a claimed delivery as DEAD and removes it from pending_delivery ZSET.
func (s *RedisStore) DeadLetterDelivery(ctx context.Context, claim *DeliveryClaim, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.client == nil {
		return ErrStorageUnavailable
	}
	if err := validateDeliveryClaim(claim); err != nil {
		return err
	}
	deliveryKey, pendingKey := s.deliveryPartitionKeys(claim.Ref.Partition)
	raw, err := s.client.Eval(ctx, LuaDeadLetterDelivery,
		[]string{deliveryKey, pendingKey},
		claim.Ref.DeliveryID, claim.Owner, claim.ClaimToken,
		truncateDeliveryError(reason),
	)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	return mapDeliveryMutationReply("DeadLetterDelivery", raw)
}

// ListDueDeliveries returns up to limit due PENDING, RETRY, or claim-expired SENDING deliveries.
func (s *RedisStore) ListDueDeliveries(ctx context.Context, key PartitionKey, nowMS int64, limit int) ([]DeliveryRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.client == nil {
		return nil, ErrStorageUnavailable
	}
	if nowMS <= 0 {
		nowMS = s.resolveNowMS(0)
	}
	if err := validateSafeNonNegInt64("now_ms", nowMS); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	deliveryKey, pendingKey := s.deliveryPartitionKeys(key)
	raw, err := s.client.Eval(ctx, LuaListDueDeliveries,
		[]string{deliveryKey, pendingKey},
		strconv.FormatInt(nowMS, 10), strconv.Itoa(limit),
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	arr, ok := toAnySlice(raw)
	if !ok {
		return nil, fmt.Errorf("%w: unexpected ListDueDeliveries reply", ErrStorageUnavailable)
	}
	if len(arr) > 0 && strings.HasPrefix(toString(arr[0]), "ERR_") {
		return nil, fmt.Errorf("%w: ListDueDeliveries failed: %s", ErrStorageUnavailable, toString(arr[0]))
	}
	out := make([]DeliveryRef, 0, len(arr)/2)
	for i := 0; i+1 < len(arr); i += 2 {
		out = append(out, DeliveryRef{
			Partition:   key,
			ExecutionID: toString(arr[i+1]),
			DeliveryID:  toString(arr[i]),
			Mode:        key.Mode,
			Version:     1,
		})
	}
	return out, nil
}

func mapDeliveryMutationReply(op string, raw any) error {
	arr, ok := toAnySlice(raw)
	if !ok || len(arr) == 0 {
		return fmt.Errorf("%w: unexpected %s reply", ErrStorageUnavailable, op)
	}
	switch code := toString(arr[0]); code {
	case "OK":
		return nil
	case "ERR_NOT_FOUND":
		return ErrDeliveryNotFound
	case "ERR_CLAIM_CONFLICT":
		return ErrDeliveryClaimConflict
	case "ERR_INVALID_STATE":
		return ErrDeliveryInvalidState
	case "ERR_INVALID_ARG", "ERR_INVALID_TIMESTAMP":
		return fmt.Errorf("%w: %s rejected: %s", ErrInvalidArgument, op, code)
	default:
		return fmt.Errorf("%w: %s failed: %s", ErrStorageUnavailable, op, code)
	}
}

// ExtractRedisHashTag implements the exact Redis Cluster keyHashSlot hash-tag rule:
// it returns the non-empty substring between the first '{' and the first subsequent '}'.
func ExtractRedisHashTag(key string) (string, bool) {
	start := strings.IndexByte(key, '{')
	if start < 0 {
		return "", false
	}
	end := strings.IndexByte(key[start+1:], '}')
	if end <= 0 {
		return "", false
	}
	return key[start+1 : start+1+end], true
}

func encodeRedisField(ns, key string) string {
	return strconv.Itoa(len(ns)) + ":" + ns + ":" + key
}

// decodeRedisField decodes a length-prefixed "<nsLen>:<ns>:<key>" field using
// subtraction-safe bounds checking and strict separator verification (P1-09).
func decodeRedisField(field string) (string, string, error) {
	sep := strings.IndexByte(field, ':')
	if sep <= 0 {
		return "", "", fmt.Errorf("%w: malformed redis field", ErrStorageUnavailable)
	}
	nsLen, err := strconv.Atoi(field[:sep])
	rem := len(field) - sep - 1
	if err != nil || nsLen < 0 || rem < 1 || nsLen > rem-1 {
		return "", "", fmt.Errorf("%w: invalid redis field namespace length", ErrStorageUnavailable)
	}
	colonIdx := sep + 1 + nsLen
	if field[colonIdx] != ':' {
		return "", "", fmt.Errorf("%w: missing redis field separator", ErrStorageUnavailable)
	}
	return field[sep+1 : colonIdx], field[colonIdx+1:], nil
}

func encodeRedisRecord(rec *Record) string {
	var b strings.Builder
	vtype := rec.ValueType
	b.Grow(64 + len(vtype) + len(rec.Value))
	b.WriteString(strconv.FormatUint(rec.Version, 10))
	b.WriteByte('|')
	b.WriteString(string(rec.TTLMode.Normalize()))
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(rec.ExpiresAtMS, 10))
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(rec.UpdatedAtMS, 10))
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(len(vtype)))
	b.WriteByte('|')
	b.WriteString(vtype)
	b.WriteByte('|')
	b.Write(rec.Value)
	return b.String()
}

// decodeRedisRecord decodes a binary-safe length-prefixed Redis record using
// subtraction-safe bounds checks and strict separator verification (P1-09).
func decodeRedisRecord(ns, key, raw string) (*Record, error) {
	p1 := strings.IndexByte(raw, '|')
	if p1 <= 0 {
		return nil, fmt.Errorf("%w: invalid encoded record", ErrStorageUnavailable)
	}
	p2 := indexByteFrom(raw, '|', p1+1)
	p3 := indexByteFrom(raw, '|', p2+1)
	p4 := indexByteFrom(raw, '|', p3+1)
	p5 := indexByteFrom(raw, '|', p4+1)
	if p2 < 0 || p3 < 0 || p4 < 0 || p5 < 0 {
		return nil, fmt.Errorf("%w: truncated encoded record", ErrStorageUnavailable)
	}
	ver, err := strconv.ParseUint(raw[:p1], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid record version: %v", ErrStorageUnavailable, err)
	}
	mode, err := ParseTTLMode(raw[p1+1 : p2])
	if err != nil {
		return nil, fmt.Errorf("%w: invalid record ttl_mode: %v", ErrStorageUnavailable, err)
	}
	exp, err := strconv.ParseInt(raw[p2+1:p3], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid record expires_at_ms: %v", ErrStorageUnavailable, err)
	}
	upd, err := strconv.ParseInt(raw[p3+1:p4], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid record updated_at_ms: %v", ErrStorageUnavailable, err)
	}
	vtLen, err := strconv.Atoi(raw[p4+1 : p5])
	rem := len(raw) - p5 - 1
	if err != nil || vtLen < 0 || rem < 1 || vtLen > rem-1 {
		return nil, fmt.Errorf("%w: invalid record value_type length", ErrStorageUnavailable)
	}
	sepIdx := p5 + 1 + vtLen
	if raw[sepIdx] != '|' {
		return nil, fmt.Errorf("%w: missing record value_type separator", ErrStorageUnavailable)
	}
	vtype := raw[p5+1 : sepIdx]
	valBytes := []byte(raw[sepIdx+1:])
	return &Record{
		Namespace:   ns,
		Key:         key,
		Value:       valBytes,
		ValueType:   vtype,
		Version:     ver,
		TTLMode:     mode,
		ExpiresAtMS: exp,
		UpdatedAtMS: upd,
	}, nil
}

func encodeOutboxBlob(items []OutboxItem) string {
	if len(items) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(strconv.Itoa(len(items)))
	b.WriteByte(':')
	for _, it := range items {
		b.WriteString(strconv.Itoa(it.Ordinal))
		b.WriteByte('|')
		b.WriteString(strconv.Itoa(len(it.OutputID)))
		b.WriteByte('|')
		b.WriteString(it.OutputID)
		b.WriteByte('|')
		b.WriteString(strconv.Itoa(len(it.Kind)))
		b.WriteByte('|')
		b.WriteString(it.Kind)
		b.WriteByte('|')
		b.WriteString(strconv.Itoa(len(it.Payload)))
		b.WriteByte('|')
		b.Write(it.Payload)
		b.WriteByte('|')
	}
	return b.String()
}

func decodeOutboxBlob(blob string) ([]OutboxItem, error) {
	if blob == "" {
		return nil, nil
	}
	colon := strings.IndexByte(blob, ':')
	if colon <= 0 {
		return nil, fmt.Errorf("%w: malformed outbox blob header", ErrStorageUnavailable)
	}
	count, err := strconv.Atoi(blob[:colon])
	if err != nil || count < 0 {
		return nil, fmt.Errorf("%w: invalid outbox item count", ErrStorageUnavailable)
	}
	if count == 0 {
		if colon+1 != len(blob) {
			return nil, fmt.Errorf("%w: trailing bytes in empty outbox blob", ErrStorageUnavailable)
		}
		return nil, nil
	}
	// Each item requires at least 7 separator bytes ("0|0||0||0||").
	if count > (len(blob)-colon-1)/7 {
		return nil, fmt.Errorf("%w: outbox count exceeds blob size", ErrStorageUnavailable)
	}

	readLenPrefixed := func(pos int) (string, int, error) {
		p := indexByteFrom(blob, '|', pos)
		if p < 0 {
			return "", 0, fmt.Errorf("%w: truncated outbox field length", ErrStorageUnavailable)
		}
		n, err := strconv.Atoi(blob[pos:p])
		rem := len(blob) - p - 1
		if err != nil || n < 0 || rem < 1 || n > rem-1 {
			return "", 0, fmt.Errorf("%w: invalid outbox field length", ErrStorageUnavailable)
		}
		end := p + 1 + n
		if blob[end] != '|' {
			return "", 0, fmt.Errorf("%w: missing outbox field delimiter", ErrStorageUnavailable)
		}
		return blob[p+1 : end], end + 1, nil
	}

	items := make([]OutboxItem, 0, count)
	pos := colon + 1
	for i := 0; i < count; i++ {
		pOrd := indexByteFrom(blob, '|', pos)
		if pOrd < 0 {
			return nil, fmt.Errorf("%w: truncated outbox ordinal", ErrStorageUnavailable)
		}
		ord, err := strconv.Atoi(blob[pos:pOrd])
		if err != nil {
			return nil, fmt.Errorf("%w: invalid outbox ordinal", ErrStorageUnavailable)
		}
		pos = pOrd + 1

		oid, nextPos, err := readLenPrefixed(pos)
		if err != nil {
			return nil, err
		}
		kind, nextPos, err := readLenPrefixed(nextPos)
		if err != nil {
			return nil, err
		}
		payloadStr, nextPos, err := readLenPrefixed(nextPos)
		if err != nil {
			return nil, err
		}
		pos = nextPos

		var payload []byte
		if len(payloadStr) > 0 {
			payload = []byte(payloadStr)
		}
		items = append(items, OutboxItem{
			OutputID: oid,
			Kind:     kind,
			Payload:  payload,
			Ordinal:  ord,
		})
	}
	if pos != len(blob) {
		return nil, fmt.Errorf("%w: trailing bytes in outbox blob", ErrStorageUnavailable)
	}
	return items, nil
}

func formatFilteredOrdinalsCSV(filtered map[int]bool) string {
	if len(filtered) == 0 {
		return ""
	}
	ords := make([]int, 0, len(filtered))
	for k, v := range filtered {
		if v {
			ords = append(ords, k)
		}
	}
	sort.Ints(ords)
	parts := make([]string, len(ords))
	for i, o := range ords {
		parts[i] = strconv.Itoa(o)
	}
	return strings.Join(parts, ",")
}

func encodeRedisDedupPtr(retainUntilMS int64, canonicalExecID string) string {
	return strconv.FormatInt(retainUntilMS, 10) + "|" + canonicalExecID
}

func decodeRedisDedupPtr(raw string) (int64, string, error) {
	p1 := strings.IndexByte(raw, '|')
	if p1 <= 0 {
		return 0, "", fmt.Errorf("%w: malformed redis dedup pointer", ErrStorageUnavailable)
	}
	retain, err := strconv.ParseInt(raw[:p1], 10, 64)
	if err != nil {
		return 0, "", fmt.Errorf("%w: invalid dedup retain_until: %v", ErrStorageUnavailable, err)
	}
	return retain, raw[p1+1:], nil
}

func encodeRedisReceipt(retainUntilMS, committedAtMS int64, writtenKeys int, filtered map[int]bool, commitRev uint64, wm int64, cursor string, dids []string, outbox []OutboxItem) string {
	didsCSV := strings.Join(dids, ",")
	var b strings.Builder
	b.WriteString(strconv.FormatInt(retainUntilMS, 10))
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(committedAtMS, 10))
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(writtenKeys))
	b.WriteByte('|')
	b.WriteString(formatFilteredOrdinalsCSV(filtered))
	b.WriteByte('|')
	b.WriteString(strconv.FormatUint(commitRev, 10))
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(wm, 10))
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(len(cursor)))
	b.WriteByte('|')
	b.WriteString(cursor)
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(len(didsCSV)))
	b.WriteByte('|')
	b.WriteString(didsCSV)
	b.WriteByte('|')
	b.WriteString(encodeOutboxBlob(outbox))
	return b.String()
}

func decodeRedisReceipt(raw string) (*execReceipt, error) {
	p1 := strings.IndexByte(raw, '|')
	p2 := indexByteFrom(raw, '|', p1+1)
	p3 := indexByteFrom(raw, '|', p2+1)
	if p1 <= 0 || p2 < 0 || p3 < 0 {
		return nil, fmt.Errorf("%w: malformed redis receipt", ErrStorageUnavailable)
	}
	retain, err := strconv.ParseInt(raw[:p1], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid receipt retain_until: %v", ErrStorageUnavailable, err)
	}
	cat, err := strconv.ParseInt(raw[p1+1:p2], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid receipt committed_at: %v", ErrStorageUnavailable, err)
	}
	wkeys, err := strconv.Atoi(raw[p2+1 : p3])
	if err != nil {
		return nil, fmt.Errorf("%w: invalid receipt written_keys: %v", ErrStorageUnavailable, err)
	}
	p4 := indexByteFrom(raw, '|', p3+1)
	if p4 < 0 {
		return &execReceipt{
			CommittedAtMS:    cat,
			RetainUntilMS:    retain,
			FilteredOrdinals: parseFilteredOrdinalsCSV(raw[p3+1:]),
			WrittenKeys:      wkeys,
		}, nil
	}
	filtCSV := raw[p3+1 : p4]

	p5 := indexByteFrom(raw, '|', p4+1)
	p6 := indexByteFrom(raw, '|', p5+1)
	if p5 > p4 && p6 > p5 {
		if rev, errRev := strconv.ParseUint(raw[p4+1:p5], 10, 64); errRev == nil {
			if wm, errWM := strconv.ParseInt(raw[p5+1:p6], 10, 64); errWM == nil {
				if cursor, pos1, errCur := readRedisLenPrefixed(raw, p6+1); errCur == nil {
					if didsCSV, pos2, errDids := readRedisLenPrefixed(raw, pos1); errDids == nil {
						outbox, errOB := decodeOutboxBlob(raw[pos2:])
						if errOB != nil {
							return nil, errOB
						}
						var dids []string
						if didsCSV != "" {
							for _, d := range strings.Split(didsCSV, ",") {
								if d != "" {
									dids = append(dids, d)
								}
							}
						}
						return &execReceipt{
							CommittedAtMS:    cat,
							RetainUntilMS:    retain,
							CommitRevision:   rev,
							WatermarkMS:      wm,
							Cursor:           cursor,
							FilteredOrdinals: parseFilteredOrdinalsCSV(filtCSV),
							WrittenKeys:      wkeys,
							DeliveryIDs:      dids,
							CommittedOutbox:  outbox,
						}, nil
					}
				}
			}
		}
	}

	outbox, err := decodeOutboxBlob(raw[p4+1:])
	if err != nil {
		return nil, err
	}
	return &execReceipt{
		CommittedAtMS:    cat,
		RetainUntilMS:    retain,
		FilteredOrdinals: parseFilteredOrdinalsCSV(filtCSV),
		WrittenKeys:      wkeys,
		CommittedOutbox:  outbox,
	}, nil
}

func readRedisLenPrefixed(s string, pos int) (string, int, error) {
	p := indexByteFrom(s, '|', pos)
	if p < 0 {
		return "", 0, fmt.Errorf("%w: truncated length-prefixed field", ErrStorageUnavailable)
	}
	n, err := strconv.Atoi(s[pos:p])
	rem := len(s) - p - 1
	if err != nil || n < 0 || rem < 1 || n > rem-1 {
		return "", 0, fmt.Errorf("%w: invalid length-prefixed field length", ErrStorageUnavailable)
	}
	end := p + 1 + n
	if s[end] != '|' {
		return "", 0, fmt.Errorf("%w: missing length-prefixed field delimiter", ErrStorageUnavailable)
	}
	return s[p+1 : end], end + 1, nil
}

func readRedisLenPrefixedEnd(s string, pos int) (string, error) {
	p := indexByteFrom(s, '|', pos)
	if p < 0 {
		return "", fmt.Errorf("%w: truncated trailing length-prefixed field", ErrStorageUnavailable)
	}
	n, err := strconv.Atoi(s[pos:p])
	rem := len(s) - p - 1
	if err != nil || n < 0 || n != rem {
		return "", fmt.Errorf("%w: invalid trailing length-prefixed field length", ErrStorageUnavailable)
	}
	return s[p+1:], nil
}

func encodeRedisDelivery(d *DeliveryItem) string {
	var b strings.Builder
	b.Grow(128 + len(d.ExecutionID) + len(d.Kind) + len(d.Owner) + len(d.ClaimToken) + len(d.LastError) + len(d.Payload))
	b.WriteString(string(d.Status))
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(len(d.ExecutionID)))
	b.WriteByte('|')
	b.WriteString(d.ExecutionID)
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(len(d.Kind)))
	b.WriteByte('|')
	b.WriteString(d.Kind)
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(d.OrdinalStart))
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(d.OrdinalEnd))
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(d.AttemptCount))
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(d.ClaimExpiresMS, 10))
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(d.NextAttemptMS, 10))
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(d.DeliveredAtMS, 10))
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(d.CreatedAtMS, 10))
	b.WriteByte('|')
	b.WriteString(strconv.FormatInt(d.UpdatedAtMS, 10))
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(len(d.Owner)))
	b.WriteByte('|')
	b.WriteString(d.Owner)
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(len(d.ClaimToken)))
	b.WriteByte('|')
	b.WriteString(d.ClaimToken)
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(len(d.LastError)))
	b.WriteByte('|')
	b.WriteString(d.LastError)
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(len(d.Payload)))
	b.WriteByte('|')
	b.Write(d.Payload)
	return b.String()
}

func decodeRedisDelivery(deliveryID, raw string) (*DeliveryItem, error) {
	p1 := strings.IndexByte(raw, '|')
	if p1 <= 0 {
		return nil, fmt.Errorf("%w: malformed redis delivery", ErrStorageUnavailable)
	}
	status, err := ParseDeliveryStatus(raw[:p1])
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageUnavailable, err)
	}
	eid, pos, err := readRedisLenPrefixed(raw, p1+1)
	if err != nil {
		return nil, err
	}
	kind, pos, err := readRedisLenPrefixed(raw, pos)
	if err != nil {
		return nil, err
	}
	q1 := indexByteFrom(raw, '|', pos)
	q2 := indexByteFrom(raw, '|', q1+1)
	q3 := indexByteFrom(raw, '|', q2+1)
	q4 := indexByteFrom(raw, '|', q3+1)
	q5 := indexByteFrom(raw, '|', q4+1)
	q6 := indexByteFrom(raw, '|', q5+1)
	q7 := indexByteFrom(raw, '|', q6+1)
	q8 := indexByteFrom(raw, '|', q7+1)
	if q1 < 0 || q2 < 0 || q3 < 0 || q4 < 0 || q5 < 0 || q6 < 0 || q7 < 0 || q8 < 0 {
		return nil, fmt.Errorf("%w: truncated delivery numeric fields", ErrStorageUnavailable)
	}
	ordStart, err1 := strconv.Atoi(raw[pos:q1])
	ordEnd, err2 := strconv.Atoi(raw[q1+1 : q2])
	attempt, err3 := strconv.Atoi(raw[q2+1 : q3])
	claimExp, err4 := strconv.ParseInt(raw[q3+1:q4], 10, 64)
	nextAtt, err5 := strconv.ParseInt(raw[q4+1:q5], 10, 64)
	delAt, err6 := strconv.ParseInt(raw[q5+1:q6], 10, 64)
	crtAt, err7 := strconv.ParseInt(raw[q6+1:q7], 10, 64)
	updAt, err8 := strconv.ParseInt(raw[q7+1:q8], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil || err6 != nil || err7 != nil || err8 != nil {
		return nil, fmt.Errorf("%w: invalid delivery numeric field", ErrStorageUnavailable)
	}
	owner, pos, err := readRedisLenPrefixed(raw, q8+1)
	if err != nil {
		return nil, err
	}
	token, pos, err := readRedisLenPrefixed(raw, pos)
	if err != nil {
		return nil, err
	}
	lastErr, pos, err := readRedisLenPrefixed(raw, pos)
	if err != nil {
		return nil, err
	}
	payloadStr, err := readRedisLenPrefixedEnd(raw, pos)
	if err != nil {
		return nil, err
	}
	var payload []byte
	if len(payloadStr) > 0 {
		payload = []byte(payloadStr)
	}
	return &DeliveryItem{
		DeliveryID:     deliveryID,
		ExecutionID:    eid,
		Kind:           kind,
		Status:         status,
		Payload:        payload,
		OrdinalStart:   ordStart,
		OrdinalEnd:     ordEnd,
		AttemptCount:   attempt,
		Owner:          owner,
		ClaimToken:     token,
		ClaimExpiresMS: claimExp,
		NextAttemptMS:  nextAtt,
		LastError:      lastErr,
		DeliveredAtMS:  delAt,
		CreatedAtMS:    crtAt,
		UpdatedAtMS:    updAt,
	}, nil
}

func indexByteFrom(s string, c byte, from int) int {
	if from < 0 || from >= len(s) {
		return -1
	}
	i := strings.IndexByte(s[from:], c)
	if i < 0 {
		return -1
	}
	return from + i
}

func parseFilteredOrdinalsCSV(csv string) map[int]bool {
	out := make(map[int]bool)
	if csv == "" {
		return out
	}
	for _, part := range strings.Split(csv, ",") {
		if part == "" {
			continue
		}
		if ord, err := strconv.Atoi(part); err == nil {
			out[ord] = true
		}
	}
	return out
}

func toAnySlice(v any) ([]any, bool) {
	if v == nil {
		return nil, false
	}
	switch s := v.(type) {
	case []any:
		return s, true
	case []string:
		out := make([]any, len(s))
		for i, x := range s {
			out[i] = x
		}
		return out, true
	default:
		return nil, false
	}
}

func toString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case uint64:
		return strconv.FormatUint(x, 10)
	default:
		return fmt.Sprint(x)
	}
}

func toInt64(v any) (int64, error) {
	switch x := v.(type) {
	case int64:
		return x, nil
	case int:
		return int64(x), nil
	case uint64:
		if x > uint64(maxSafeLuaInt) {
			return 0, fmt.Errorf("arbiter state: uint64 %d overflows int64", x)
		}
		return int64(x), nil
	case string:
		return strconv.ParseInt(x, 10, 64)
	case []byte:
		return strconv.ParseInt(string(x), 10, 64)
	default:
		return 0, fmt.Errorf("arbiter state: cannot convert %T to int64", v)
	}
}

func toUint64(v any) (uint64, error) {
	switch x := v.(type) {
	case uint64:
		return x, nil
	case int64:
		if x < 0 {
			return 0, fmt.Errorf("arbiter state: negative uint64 value %d", x)
		}
		return uint64(x), nil
	case int:
		if x < 0 {
			return 0, fmt.Errorf("arbiter state: negative uint64 value %d", x)
		}
		return uint64(x), nil
	case string:
		return strconv.ParseUint(x, 10, 64)
	case []byte:
		return strconv.ParseUint(string(x), 10, 64)
	default:
		return 0, fmt.Errorf("arbiter state: cannot convert %T to uint64", v)
	}
}
