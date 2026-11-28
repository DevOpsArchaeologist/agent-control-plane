// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"agentgw/internal/config"

	"github.com/redis/go-redis/v9"
)

const quotaPrefix = "agentgw:{quotas}:"

var quotaCheckScript = redis.NewScript(`
local n = #KEYS
local reserve = ARGV[1] == "1"
local audit = ARGV[2] == "1"
local now = tonumber(ARGV[3])
local failed = 0
local fr, ft, fc, fe = 0, 0, 0, 0
for i = 1, n do
  local a = 4 + (i - 1) * 4
  local maxr, maxt, maxc, ends = tonumber(ARGV[a]), tonumber(ARGV[a + 1]), tonumber(ARGV[a + 2]), tonumber(ARGV[a + 3])
  local r = tonumber(redis.call("HGET", KEYS[i], "requests")) or 0
  local t = tonumber(redis.call("HGET", KEYS[i], "tokens")) or 0
  local c = tonumber(redis.call("HGET", KEYS[i], "cost_micros")) or 0
  if (maxr > 0 and r >= maxr) or (maxt > 0 and t >= maxt) or (maxc > 0 and c >= maxc) then
    failed, fr, ft, fc, fe = i, r, t, c, ends
    break
  end
end
if failed > 0 and (not reserve or not audit) then
  return {0, failed, fr, ft, fc, fe}
end
local out = {1, failed}
for i = 1, n do
  local a = 4 + (i - 1) * 4
  local ends = tonumber(ARGV[a + 3])
  local r = tonumber(redis.call("HGET", KEYS[i], "requests")) or 0
  local t = tonumber(redis.call("HGET", KEYS[i], "tokens")) or 0
  local c = tonumber(redis.call("HGET", KEYS[i], "cost_micros")) or 0
  local nr = r
  if reserve then nr = r + 1 end
  if reserve then
    redis.call("HSET", KEYS[i], "requests", nr, "reset_at", ends)
    redis.call("PEXPIRE", KEYS[i], math.max(ends - now, 1))
  end
  table.insert(out, r)
  table.insert(out, nr)
  table.insert(out, t)
  table.insert(out, t)
  table.insert(out, c)
  table.insert(out, c)
end
return out
`)

var quotaUsageScript = redis.NewScript(`
local out = {1}
local now = tonumber(ARGV[1])
local include_requests = ARGV[2] == "1"
for i = 1, #KEYS do
  local a = 3 + (i - 1) * 3
  local add_tokens, add_cost, ends = tonumber(ARGV[a]), tonumber(ARGV[a + 1]), tonumber(ARGV[a + 2])
  local r = tonumber(redis.call("HGET", KEYS[i], "requests")) or 0
  local t = tonumber(redis.call("HGET", KEYS[i], "tokens")) or 0
  local c = tonumber(redis.call("HGET", KEYS[i], "cost_micros")) or 0
  local nr = r
  if include_requests then nr = r + 1 end
  local nt, nc = t + add_tokens, c + add_cost
  redis.call("HSET", KEYS[i], "requests", nr, "tokens", nt, "cost_micros", nc, "reset_at", ends)
  redis.call("PEXPIRE", KEYS[i], math.max(ends - now, 1))
  table.insert(out, r)
  table.insert(out, nr)
  table.insert(out, t)
  table.insert(out, nt)
  table.insert(out, c)
  table.insert(out, nc)
end
return out
`)

type redisBucket struct {
	key   string
	rule  Rule
	scope string
	end   time.Time
}

// NewRedis builds a tracker whose usage is shared through Redis.
func NewRedis(rules []Rule, now func() time.Time, client redis.UniversalClient) *Tracker {
	t := New(rules, now)
	t.client = client
	return t
}

// FromConfigRedis builds a Redis-backed tracker from gateway configuration.
func FromConfigRedis(qs []config.Quota, now func() time.Time, client redis.UniversalClient) *Tracker {
	rules := make([]Rule, len(qs))
	for i, q := range qs {
		rules[i] = Rule{Name: q.Name, Scope: Scope(q.Scope), Period: Period(q.Period), Agents: q.Agents,
			MaxRequests: q.MaxRequests, MaxTokens: q.MaxTokens, MaxCostUSD: q.MaxCostUSD}
	}
	return NewRedis(rules, now, client)
}

func (t *Tracker) redisBuckets(agent, user string, now time.Time) []redisBucket {
	var out []redisBucket
	for i, rule := range t.rules {
		k, end, ok := t.key(i, agent, user, now)
		if !ok {
			continue
		}
		key := quotaPrefix + base64.RawURLEncoding.EncodeToString([]byte(rule.Name)) + ":" +
			base64.RawURLEncoding.EncodeToString([]byte(k.key)) + ":" + strconv.FormatInt(k.start.UnixNano(), 10)
		out = append(out, redisBucket{key: key, rule: rule, scope: k.key, end: end})
	}
	return out
}

func (t *Tracker) checkRedis(agent, user string) error {
	now := t.now()
	buckets := t.redisBuckets(agent, user, now)
	if len(buckets) == 0 {
		return nil
	}
	result, err := t.runQuotaCheck(buckets, false, false, now)
	if err != nil {
		return err
	}
	if result.exceeded != nil {
		return result.exceeded
	}
	return nil
}

func (t *Tracker) reserveRedis(agent, user string, auditOnly bool) ([]Change, error) {
	now := t.now()
	buckets := t.redisBuckets(agent, user, now)
	if len(buckets) == 0 {
		return nil, nil
	}
	result, err := t.runQuotaCheck(buckets, true, auditOnly, now)
	if err != nil {
		return nil, err
	}
	if result.exceeded != nil {
		return result.changes, result.exceeded
	}
	return result.changes, nil
}

type checkResult struct {
	changes  []Change
	exceeded *Exceeded
}

func (t *Tracker) runQuotaCheck(buckets []redisBucket, reserve, auditOnly bool, now time.Time) (checkResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	keys := make([]string, len(buckets))
	args := []any{boolInt(reserve), boolInt(auditOnly), now.UnixMilli()}
	for i, b := range buckets {
		keys[i] = b.key
		args = append(args, b.rule.MaxRequests, b.rule.MaxTokens, costMicros(b.rule.MaxCostUSD), b.end.UnixMilli())
	}
	raw, err := quotaCheckScript.Run(ctx, t.client, keys, args...).Result()
	if err != nil {
		return checkResult{}, err
	}
	values, ok := raw.([]interface{})
	if !ok || len(values) < 2 {
		return checkResult{}, errors.New("invalid Redis quota check result")
	}
	status, err := redisInt(values[0])
	if err != nil {
		return checkResult{}, err
	}
	failIndex, err := redisInt(values[1])
	if err != nil {
		return checkResult{}, err
	}
	result := checkResult{}
	if status == 0 {
		if failIndex < 1 || failIndex > int64(len(buckets)) || len(values) < 6 {
			return checkResult{}, errors.New("invalid Redis quota rejection result")
		}
		req, e1 := redisInt(values[2])
		tokens, e2 := redisInt(values[3])
		cost, e3 := redisInt(values[4])
		reset, e4 := redisInt(values[5])
		if err := firstError(e1, e2, e3, e4); err != nil {
			return checkResult{}, err
		}
		b := buckets[failIndex-1]
		result.exceeded = quotaExceeded(b, req, tokens, cost, time.UnixMilli(reset))
		return result, nil
	}
	if len(values) != 2+len(buckets)*6 {
		return checkResult{}, errors.New("invalid Redis quota usage result")
	}
	for i, b := range buckets {
		offset := 2 + i*6
		beforeReq, e1 := redisInt(values[offset])
		afterReq, e2 := redisInt(values[offset+1])
		beforeTokens, e3 := redisInt(values[offset+2])
		afterTokens, e4 := redisInt(values[offset+3])
		beforeCost, e5 := redisInt(values[offset+4])
		afterCost, e6 := redisInt(values[offset+5])
		if err := firstError(e1, e2, e3, e4, e5, e6); err != nil {
			return checkResult{}, err
		}
		result.changes = append(result.changes, Change{
			Rule: b.rule, Key: b.scope,
			Before: Usage{Requests: beforeReq, Tokens: beforeTokens, CostUSD: float64(beforeCost) / 1e6},
			After:  Usage{Requests: afterReq, Tokens: afterTokens, CostUSD: float64(afterCost) / 1e6},
		})
	}
	if failIndex > 0 {
		b := buckets[failIndex-1]
		change := result.changes[failIndex-1]
		result.exceeded = quotaExceeded(b, change.After.Requests-1, change.After.Tokens, int64(math.Round(change.After.CostUSD*1e6)), b.end)
	}
	return result, nil
}

func quotaExceeded(b redisBucket, requests, tokens, cost int64, reset time.Time) *Exceeded {
	limit := ""
	switch {
	case b.rule.MaxRequests > 0 && requests >= b.rule.MaxRequests:
		limit = fmt.Sprintf("%d requests", b.rule.MaxRequests)
	case b.rule.MaxTokens > 0 && tokens >= b.rule.MaxTokens:
		limit = fmt.Sprintf("%d tokens", b.rule.MaxTokens)
	case b.rule.MaxCostUSD > 0 && float64(cost)/1e6 >= b.rule.MaxCostUSD:
		limit = fmt.Sprintf("$%.2f", b.rule.MaxCostUSD)
	}
	return &Exceeded{Rule: b.rule.Name, Scope: b.rule.Scope, Key: b.scope, Limit: limit, Period: b.rule.Period, ResetAt: reset}
}

func (t *Tracker) addUsageRedis(agent, user string, tokens int64, costUSD float64) ([]Change, error) {
	return t.runUsageRedis(agent, user, tokens, costUSD, false)
}

func (t *Tracker) addRedis(agent, user string, tokens int64, costUSD float64) ([]Change, error) {
	return t.runUsageRedis(agent, user, tokens, costUSD, true)
}

func (t *Tracker) runUsageRedis(agent, user string, tokens int64, costUSD float64, includeRequests bool) ([]Change, error) {
	now := t.now()
	buckets := t.redisBuckets(agent, user, now)
	if len(buckets) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	keys := make([]string, len(buckets))
	args := []any{now.UnixMilli(), boolInt(includeRequests)}
	for i, b := range buckets {
		keys[i] = b.key
		args = append(args, tokens, costMicros(costUSD), b.end.UnixMilli())
	}
	raw, err := quotaUsageScript.Run(ctx, t.client, keys, args...).Result()
	if err != nil {
		return nil, err
	}
	values, ok := raw.([]interface{})
	if !ok || len(values) != 1+len(buckets)*6 {
		return nil, errors.New("invalid Redis quota update result")
	}
	var changes []Change
	for i, b := range buckets {
		offset := 1 + i*6
		beforeReq, e1 := redisInt(values[offset])
		afterReq, e2 := redisInt(values[offset+1])
		beforeTokens, e3 := redisInt(values[offset+2])
		afterTokens, e4 := redisInt(values[offset+3])
		beforeCost, e5 := redisInt(values[offset+4])
		afterCost, e6 := redisInt(values[offset+5])
		if err := firstError(e1, e2, e3, e4, e5, e6); err != nil {
			return nil, err
		}
		changes = append(changes, Change{Rule: b.rule, Key: b.scope,
			Before: Usage{Requests: beforeReq, Tokens: beforeTokens, CostUSD: float64(beforeCost) / 1e6},
			After:  Usage{Requests: afterReq, Tokens: afterTokens, CostUSD: float64(afterCost) / 1e6}})
	}
	return changes, nil
}

func (t *Tracker) entriesRedis() ([]Entry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var out []Entry
	iter := t.client.Scan(ctx, 0, quotaPrefix+"*", 100).Iterator()
	for iter.Next(ctx) {
		key := iter.Val()
		name, scope, _, err := parseQuotaKey(key)
		if err != nil {
			return nil, err
		}
		rule, ok := t.ruleByName(name)
		if !ok {
			return nil, fmt.Errorf("redis quota key has unknown rule %q", name)
		}
		values, err := t.client.HGetAll(ctx, key).Result()
		if err != nil {
			return nil, err
		}
		requests, err := parseHashInt(values, "requests")
		if err != nil {
			return nil, err
		}
		tokens, err := parseHashInt(values, "tokens")
		if err != nil {
			return nil, err
		}
		cost, err := parseHashInt(values, "cost_micros")
		if err != nil {
			return nil, err
		}
		reset, err := parseHashInt(values, "reset_at")
		if err != nil {
			return nil, err
		}
		if reset <= t.now().UnixMilli() {
			continue
		}
		out = append(out, Entry{Rule: rule.Name, Scope: rule.Scope, Key: scope,
			Used:    Usage{Requests: requests, Tokens: tokens, CostUSD: float64(cost) / 1e6},
			ResetAt: time.UnixMilli(reset)})
	}
	if err := iter.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Rule != out[j].Rule {
			return out[i].Rule < out[j].Rule
		}
		return out[i].Key < out[j].Key
	})
	return out, nil
}

func (t *Tracker) ruleByName(name string) (Rule, bool) {
	for _, rule := range t.rules {
		if rule.Name == name {
			return rule, true
		}
	}
	return Rule{}, false
}

func parseQuotaKey(key string) (string, string, time.Time, error) {
	parts := strings.Split(strings.TrimPrefix(key, quotaPrefix), ":")
	if len(parts) != 3 {
		return "", "", time.Time{}, fmt.Errorf("invalid Redis quota key %q", key)
	}
	name, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", "", time.Time{}, err
	}
	scope, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", "", time.Time{}, err
	}
	start, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return "", "", time.Time{}, err
	}
	return string(name), string(scope), time.Unix(0, start), nil
}

func costMicros(cost float64) int64 { return int64(math.Round(cost * 1e6)) }

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func redisInt(v interface{}) (int64, error) {
	switch n := v.(type) {
	case int64:
		return n, nil
	case string:
		return strconv.ParseInt(n, 10, 64)
	case []byte:
		return strconv.ParseInt(string(n), 10, 64)
	default:
		return 0, fmt.Errorf("unexpected Redis quota number type %T", v)
	}
}

func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func parseHashInt(values map[string]string, name string) (int64, error) {
	raw := values[name]
	if raw == "" {
		return 0, nil
	}
	return strconv.ParseInt(raw, 10, 64)
}
