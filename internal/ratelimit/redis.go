//
//
// Tencent is pleased to support the open source community by making Tencent Cloud AIGate available.
//
// Copyright (C) 2026 Tencent.
// All rights reserved.
//
// If you have downloaded a copy of the Tencent Cloud AIGate source code from Tencent,
// please note that Tencent Cloud AIGate source code is licensed under the Apache 2.0 License,
// A copy of the Apache 2.0 License is included in this file.
//
//

package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// reserveScript 是 TTL 驱动的固定窗口原子占用脚本：先全检查、后全写入，
// 窗口起点为本窗口首次写入时刻（Lua 内不调用 TIME，避免多实例时钟漂移）。
// KEYS 按 scopes 顺序为 KeyPrefix+Scope.Key；
// ARGV[1]=tpmTokens，ARGV[2]=windowMs，ARGV[3..2+n]=kind，ARGV[3+n..2+2n]=limit。
// 返回 {允许, 命中 key, 命中序号(1 起), limit, used, 剩余窗口 ms}。
const reserveScript = `
local tpmTokens = tonumber(ARGV[1])
local windowMs = tonumber(ARGV[2])
local n = #KEYS

-- 阶段一：只检查，不写任何 key（包括不提前提交新窗口）。
for i = 1, n do
  local cur = tonumber(redis.call('GET', KEYS[i])) or 0
  local inc = 1
  if ARGV[2 + i] == 'tpm' then
    inc = tpmTokens
  end
  local limit = tonumber(ARGV[2 + n + i])
  if limit > 0 and cur + inc > limit then
    local pttl = tonumber(redis.call('PTTL', KEYS[i]))
    if pttl < 0 then
      pttl = windowMs
    end
    return {0, KEYS[i], i, limit, cur + inc, pttl}
  end
end

-- 阶段二：全部通过后才写入；INCRBY 首次写入时设置窗口 TTL。
for i = 1, n do
  local inc = 1
  if ARGV[2 + i] == 'tpm' then
    inc = tpmTokens
  end
  redis.call('INCRBY', KEYS[i], inc)
  if tonumber(redis.call('PTTL', KEYS[i])) < 0 then
    redis.call('PEXPIRE', KEYS[i], windowMs)
  end
end
return {1, '', 0, 0, 0, 0}
`

// settleScript 只调整已存在的 TPM key：INCRBY 保留 TTL，不改窗口起点，
// 计数不小于 0，且绝不创建缺失的 key。KEYS 为调用方传入的 TPM scope key，ARGV[1]=delta。
const settleScript = `
local delta = tonumber(ARGV[1])
for i = 1, #KEYS do
  if redis.call('EXISTS', KEYS[i]) == 1 then
    local cur = tonumber(redis.call('GET', KEYS[i])) or 0
    local nxt = cur + delta
    if nxt < 0 then
      nxt = 0
    end
    if nxt ~= cur then
      redis.call('INCRBY', KEYS[i], nxt - cur)
    end
  end
end
return 1
`

// reserveTimeout 限制占用命令的等待时间：Redis 网络分区（丢包而非拒绝连接）时
// go-redis 默认重试与读超时会拖住每个推理请求，必须先超时再由 proxy 侧 fail-open。
const reserveTimeout = 500 * time.Millisecond

var (
	reserveLua = redis.NewScript(reserveScript)
	settleLua  = redis.NewScript(settleScript)
)

// redisLimiter 是多实例共享计数的 Redis 实现；命令错误原样上抛，由调用方 fail-open。
type redisLimiter struct {
	client *redis.Client
	owned  bool // 仅自建 client 才在 Close 时关闭，外部借用的 client 不关闭。
}

// NewRedis 用 go-redis 选项构造 Redis 限流器（供测试直接传 miniredis 地址）。
func NewRedis(opts *redis.Options) Limiter {
	// 开启后 ctx deadline 才会成为 socket 读写 deadline，Reserve 的 reserveTimeout 方能生效。
	opts.ContextTimeoutEnabled = true
	return &redisLimiter{client: redis.NewClient(opts), owned: true}
}

// Reserve 在单个 Lua 脚本内完成全部 scope 的检查与写入；now 在 Redis 实现中不使用。
func (r *redisLimiter) Reserve(ctx context.Context, scopes []Scope, tpmTokens int, now time.Time) (Decision, error) {
	if len(scopes) == 0 {
		return Decision{Allowed: true}, nil
	}

	keys := make([]string, len(scopes))
	for i, s := range scopes {
		keys[i] = KeyPrefix + s.Key
	}
	args := make([]any, 0, 2+2*len(scopes))
	args = append(args, tpmTokens, int(Window/time.Millisecond))
	for _, s := range scopes {
		args = append(args, string(s.Kind))
	}
	for _, s := range scopes {
		args = append(args, s.Limit)
	}

	// 命令错误原样返回，由 proxy 侧 fail-open，本包不吞错、不放行。
	ctx, cancel := context.WithTimeout(ctx, reserveTimeout)
	defer cancel()
	res, err := reserveLua.Run(ctx, r.client, keys, args...).Result()
	if err != nil {
		return Decision{}, err
	}
	arr, ok := res.([]interface{})
	if !ok || len(arr) < 6 {
		return Decision{}, fmt.Errorf("ratelimit: unexpected reserve reply: %v", res)
	}
	allowed, err := scriptInt(arr[0])
	if err != nil {
		return Decision{}, err
	}
	if allowed == 1 {
		return Decision{Allowed: true}, nil
	}

	key, err := scriptString(arr[1])
	if err != nil {
		return Decision{}, err
	}
	hit, err := scriptInt(arr[2])
	if err != nil {
		return Decision{}, err
	}
	if hit < 1 || hit > int64(len(scopes)) {
		return Decision{}, fmt.Errorf("ratelimit: unexpected hit index: %d", hit)
	}
	used, err := scriptInt(arr[4])
	if err != nil {
		return Decision{}, err
	}
	remaining, err := scriptInt(arr[5])
	if err != nil {
		return Decision{}, err
	}
	s := scopes[hit-1]
	return Decision{
		Scope:      strings.TrimPrefix(key, KeyPrefix),
		Class:      s.Class,
		Kind:       s.Kind,
		Limit:      s.Limit,
		Used:       int(used),
		RetryAfter: RetryAfter(time.Duration(remaining) * time.Millisecond),
	}, nil
}

// Settle 按实际用量调整调用方传入的 TPM scope（通常由 TpmScopes 过滤），错误原样返回。
func (r *redisLimiter) Settle(ctx context.Context, scopes []Scope, delta int64) error {
	if delta == 0 || len(scopes) == 0 {
		return nil
	}
	keys := make([]string, len(scopes))
	for i, s := range scopes {
		keys[i] = KeyPrefix + s.Key
	}
	return settleLua.Run(ctx, r.client, keys, delta).Err()
}

// Snapshot 用 pipeline GET 只读读取各 scope 当前窗口已用量：不创建 key、不改 TTL；
// 缺失（redis.Nil）视为 0（不出现在结果中），命令错误原样返回由调用方 fail-open。
// now 在 Redis 实现中不使用（窗口由 key TTL 决定）。
func (r *redisLimiter) Snapshot(ctx context.Context, scopes []Scope, now time.Time) (map[string]int64, error) {
	used := make(map[string]int64, len(scopes))
	if len(scopes) == 0 {
		return used, nil
	}
	cmds := make([]*redis.StringCmd, len(scopes))
	pipe := r.client.Pipeline()
	for i, s := range scopes {
		cmds[i] = pipe.Get(ctx, KeyPrefix+s.Key)
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	for i, s := range scopes {
		v, err := cmds[i].Int64()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if v > 0 {
			used[s.Key] = v
		}
	}
	return used, nil
}

// Close 仅在自有 client 时释放 Redis 连接；外部借用的 client 由调用方负责关闭。
func (r *redisLimiter) Close() error {
	if !r.owned {
		return nil
	}
	return r.client.Close()
}

// scriptInt 兼容 go-redis 脚本数组里的 int64 与字符串元素。
func scriptInt(v any) (int64, error) {
	switch x := v.(type) {
	case int64:
		return x, nil
	case int:
		return int64(x), nil
	case string:
		n, err := strconv.ParseInt(x, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("ratelimit: invalid script number %q: %w", x, err)
		}
		return n, nil
	case []byte:
		n, err := strconv.ParseInt(string(x), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("ratelimit: invalid script number %q: %w", x, err)
		}
		return n, nil
	default:
		return 0, fmt.Errorf("ratelimit: unexpected script number type %T", v)
	}
}

// scriptString 兼容 go-redis 脚本数组里的字符串与字节串元素。
func scriptString(v any) (string, error) {
	switch x := v.(type) {
	case string:
		return x, nil
	case []byte:
		return string(x), nil
	default:
		return "", fmt.Errorf("ratelimit: unexpected script string type %T", v)
	}
}
