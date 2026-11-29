// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package ratelimit

import (
	"context"
	"encoding/base64"
	"fmt"
	"time"

	"agentgw/internal/config"

	"github.com/redis/go-redis/v9"
)

// The hash tag keeps every bucket in one Redis Cluster slot, so one script
// can check and take from all of a call's buckets atomically.
const redisPrefix = "agentgw:{ratelimits}:"

// Each bucket is a hash with its level and the time it was last refilled,
// in milliseconds. A bucket expires once it would have refilled completely,
// which is the same as never having been used.
//
// allowScript: ARGV[1] is now; then for each key, its per-minute limit and
// what the call needs from it: 1 for a request bucket (take one), 0 for a
// token bucket (must be above zero). It returns {1} and takes from the
// request buckets, or {0, i, wait_ms} for the bucket with the longest wait
// and changes nothing.
var allowScript = redis.NewScript(`
local now = tonumber(ARGV[1])
local levels, lasts = {}, {}
local worst, worst_wait = 0, -1
for i = 1, #KEYS do
  local cap, need = tonumber(ARGV[2 * i]), tonumber(ARGV[2 * i + 1])
  local level = tonumber(redis.call("HGET", KEYS[i], "level"))
  local last = tonumber(redis.call("HGET", KEYS[i], "last"))
  if level == nil or last == nil then level, last = cap, now end
  if now > last then
    level = math.min(cap, level + cap * (now - last) / 60000)
    last = now
  end
  levels[i], lasts[i] = level, last
  if (need == 1 and level < 1) or (need == 0 and level <= 0) then
    local wait = math.ceil((need - level) / cap * 60000) + 1
    if wait > worst_wait then worst, worst_wait = i, wait end
  end
end
if worst > 0 then return {0, worst, worst_wait} end
for i = 1, #KEYS do
  local cap, need = tonumber(ARGV[2 * i]), tonumber(ARGV[2 * i + 1])
  local level = levels[i] - need
  redis.call("HSET", KEYS[i], "level", string.format("%.17g", level), "last", lasts[i])
  redis.call("PEXPIRE", KEYS[i], math.ceil((cap - level) / cap * 60000) + 1000)
end
return {1}
`)

// addScript: ARGV[1] is now, ARGV[2] the tokens a finished call used, then
// each token bucket's per-minute limit.
var addScript = redis.NewScript(`
local now, tokens = tonumber(ARGV[1]), tonumber(ARGV[2])
for i = 1, #KEYS do
  local cap = tonumber(ARGV[2 + i])
  local level = tonumber(redis.call("HGET", KEYS[i], "level"))
  local last = tonumber(redis.call("HGET", KEYS[i], "last"))
  if level == nil or last == nil then level, last = cap, now end
  if now > last then
    level = math.min(cap, level + cap * (now - last) / 60000)
    last = now
  end
  level = level - tokens
  redis.call("HSET", KEYS[i], "level", string.format("%.17g", level), "last", last)
  redis.call("PEXPIRE", KEYS[i], math.ceil((cap - level) / cap * 60000) + 1000)
end
return 1
`)

// NewRedis builds a limiter whose buckets are shared through Redis, so
// every replica counts against the same limits.
func NewRedis(rules []Rule, now func() time.Time, client redis.UniversalClient) *Limiter {
	l := New(rules, now)
	l.client = client
	return l
}

// FromConfigRedis builds a Redis-backed limiter from the configured rate limits.
func FromConfigRedis(rs []config.RateLimit, now func() time.Time, client redis.UniversalClient) *Limiter {
	l := FromConfig(rs, now)
	l.client = client
	return l
}

type redisBucket struct {
	key     string
	rule    Rule
	scope   string // the agent or user the bucket counts
	kind    string // requests or tokens
	perMin  int64
	needOne bool
}

func (l *Limiter) redisKey(r Rule, kind, scope string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return redisPrefix + enc([]byte(r.Name)) + ":" + kind + ":" + enc([]byte(scope))
}

func (l *Limiter) allowRedis(agent, user string) error {
	var buckets []redisBucket
	for i, r := range l.rules {
		k, ok := l.keyFor(i, agent, user)
		if !ok {
			continue
		}
		if r.RequestsPerMinute > 0 {
			buckets = append(buckets, redisBucket{l.redisKey(r, "requests", k.key), r, k.key, "requests", r.RequestsPerMinute, true})
		}
		if r.TokensPerMinute > 0 {
			buckets = append(buckets, redisBucket{l.redisKey(r, "tokens", k.key), r, k.key, "tokens", r.TokensPerMinute, false})
		}
	}
	if len(buckets) == 0 {
		return nil
	}
	keys := make([]string, len(buckets))
	args := []any{l.now().UnixMilli()}
	for i, b := range buckets {
		keys[i] = b.key
		need := 0
		if b.needOne {
			need = 1
		}
		args = append(args, b.perMin, need)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := allowScript.Run(ctx, l.client, keys, args...).Int64Slice()
	if err != nil {
		return fmt.Errorf("shared rate limit state: %w", err)
	}
	if len(res) == 1 && res[0] == 1 {
		return nil
	}
	if len(res) != 3 || res[1] < 1 || int(res[1]) > len(buckets) {
		return fmt.Errorf("shared rate limit state: unexpected reply %v", res)
	}
	b := buckets[res[1]-1]
	return &Limited{Rule: b.rule.Name, Scope: b.rule.Scope, Key: b.scope, Kind: b.kind,
		Limit: b.perMin, RetryAfter: time.Duration(res[2]) * time.Millisecond}
}

func (l *Limiter) addRedis(agent, user string, tokens int64) error {
	var keys []string
	args := []any{l.now().UnixMilli(), tokens}
	for i, r := range l.rules {
		if r.TokensPerMinute <= 0 {
			continue
		}
		if k, ok := l.keyFor(i, agent, user); ok {
			keys = append(keys, l.redisKey(r, "tokens", k.key))
			args = append(args, r.TokensPerMinute)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := addScript.Run(ctx, l.client, keys, args...).Err(); err != nil {
		return fmt.Errorf("shared rate limit state: %w", err)
	}
	return nil
}
