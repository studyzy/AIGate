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

package routemetrics

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// routeKeyPrefix 是运行态指标在共享 Redis 中的固定前缀，避免与其它业务 key 冲突。
const routeKeyPrefix = "aigate:route:"

// beginScript 原子写入一条在途租约并刷新集合 key 的 TTL。
// 租约过期时间由调用方按注入时钟计算后传入（Lua 内不调用 TIME，避免多实例时钟漂移），
// 与 Snapshot 里 ZREMRANGEBYSCORE 的清理口径一致。
// KEYS[1]=inflight；ARGV[1]=租约过期毫秒时间戳，ARGV[2]=租约 ID，ARGV[3]=inflight key TTL(ms)。
const beginScript = `
redis.call('ZADD', KEYS[1], ARGV[1], ARGV[2])
redis.call('PEXPIRE', KEYS[1], ARGV[3])
return 1
`

// finishScript 原子释放租约并更新失败计数/冷却。
// KEYS 分别为 inflight/fail/cool；ARGV=leaseID,outcome,failureWindowSec,threshold,cooldownSec。
const finishScript = `
redis.call('ZREM', KEYS[1], ARGV[1])
local outcome = ARGV[2] -- success | failure | neutral
if outcome == 'success' then
  redis.call('DEL', KEYS[2])
  redis.call('DEL', KEYS[3])
elseif outcome == 'failure' then
  local cur = tonumber(redis.call('GET', KEYS[2])) or 0
  cur = cur + 1
  redis.call('SET', KEYS[2], cur, 'EX', ARGV[3])
  if cur >= tonumber(ARGV[4]) then
    redis.call('SET', KEYS[3], '1', 'EX', ARGV[5])
    redis.call('DEL', KEYS[2])
  end
end
return 1
`

var (
	beginLua  = redis.NewScript(beginScript)
	finishLua = redis.NewScript(finishScript)
)

// modelKeySuffix 返回模型 ID 的 key 片段。
func modelKeySuffix(providerModelID uint) string {
	return strconv.FormatUint(uint64(providerModelID), 10)
}

// inflightKey 是在途租约集合 key（ZSET：member=租约 ID，score=租约过期毫秒时间戳）。
func inflightKey(providerModelID uint) string {
	return routeKeyPrefix + "inflight:" + modelKeySuffix(providerModelID)
}

// latencyKey 是延迟样本 key（LIST：旧→新，最多 MaxLatencySamples 条）。
func latencyKey(providerModelID uint, kind LatencyKind) string {
	return routeKeyPrefix + "lat:" + modelKeySuffix(providerModelID) + ":" + string(kind)
}

// failKey 是失败计数 key（STRING，60s 窗口 TTL）。
func failKey(providerModelID uint) string {
	return routeKeyPrefix + "fail:" + modelKeySuffix(providerModelID)
}

// coolKey 是健康冷却标记 key（STRING，冷却期间存在）。
func coolKey(providerModelID uint) string {
	return routeKeyPrefix + "cool:" + modelKeySuffix(providerModelID)
}

// redisMetrics 是多实例共享的运行态实现；所有命令错误都按 fail-open 处理，
// 绝不向调用方返回错误：置位 5s 命令冷却并限频告警，期间读写入口直接跳过 Redis。
type redisMetrics struct {
	client *redis.Client
	owned  bool // 仅自建 client 才在 Close 时关闭，外部借用的 client 不关闭。

	now func() time.Time
	seq atomic.Uint64 // crypto/rand 退化时保证进程内租约 ID 唯一

	mu            sync.Mutex // 保护 cooldownUntil/lastWarn
	cooldownUntil time.Time
	lastWarn      time.Time
}

// nextLeaseID 生成进程内唯一的租约 ID。
func (r *redisMetrics) nextLeaseID() string {
	return newLeaseID() + "-" + strconv.FormatUint(r.seq.Add(1), 10)
}

// coolingDown 报告是否处于命令失败后的 fail-open 冷却期。
func (r *redisMetrics) coolingDown() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.now().Before(r.cooldownUntil)
}

// trip 记录一次 Redis 命令失败：置位 failCooldown 冷却，告警按 warnInterval 限频。
func (r *redisMetrics) trip(err error) {
	r.mu.Lock()
	now := r.now()
	r.cooldownUntil = now.Add(failCooldown)
	warn := r.lastWarn.IsZero() || !now.Before(r.lastWarn.Add(warnInterval))
	if warn {
		r.lastWarn = now
	}
	r.mu.Unlock()
	if warn {
		slog.Warn("routemetrics redis command failed; failing open", "error", err, "cooldown", failCooldown)
	}
}

// Begin 记录一次尝试开始：写入 10m 租约并刷新 inflight key TTL；
// fail-open 冷却中返回空句柄，不发送命令。
func (r *redisMetrics) Begin(ctx context.Context, providerModelID uint) Attempt {
	if r.coolingDown() {
		return noopAttempt{}
	}
	now := r.now()
	leaseID := r.nextLeaseID()
	// 内部超时是 fail-open 的唯一判定依据：调用方取消/超时不得触发全模型 5s 冷却。
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	err := beginLua.Run(cctx, r.client, []string{inflightKey(providerModelID)},
		now.Add(leaseTTL).UnixMilli(), leaseID, inflightKeyTTL.Milliseconds()).Err()
	if err != nil {
		r.trip(err)
		return noopAttempt{}
	}
	return &redisAttempt{metrics: r, providerModelID: providerModelID, leaseID: leaseID}
}

// ObserveLatency 记录一次延迟样本（毫秒，负值钳制为 0）：pipeline 追加、裁剪并刷新 1h TTL；
// fail-open 冷却中直接跳过。
func (r *redisMetrics) ObserveLatency(ctx context.Context, providerModelID uint, kind LatencyKind, d time.Duration) {
	if kind != LatencyTTFT && kind != LatencyTotal {
		return
	}
	if r.coolingDown() {
		return
	}
	ms := d.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	key := latencyKey(providerModelID, kind)
	// 内部超时是 fail-open 的唯一判定依据：调用方取消/超时不得触发全模型 5s 冷却。
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	pipe := r.client.Pipeline()
	pipe.RPush(cctx, key, ms)
	pipe.LTrim(cctx, key, -MaxLatencySamples, -1)
	pipe.Expire(cctx, key, latencyKeyTTL)
	if _, err := pipe.Exec(cctx); err != nil {
		r.trip(err)
	}
}

// Snapshot 读取请求模型的运行态：先清理过期租约，再读取在途数、延迟样本与冷却标记。
// fail-open 冷却中或任一命令失败返回空 map；命令错误绝不返回给调用方。
func (r *redisMetrics) Snapshot(ctx context.Context, providerModelIDs []uint) map[uint]State {
	if r.coolingDown() || len(providerModelIDs) == 0 {
		return map[uint]State{}
	}
	// 内部超时是 fail-open 的唯一判定依据：调用方取消/超时不得触发全模型 5s 冷却。
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
	defer cancel()

	type snapshotCmds struct {
		inflight *redis.IntCmd
		ttft     *redis.StringSliceCmd
		total    *redis.StringSliceCmd
		cooldown *redis.IntCmd
	}
	nowMs := strconv.FormatInt(r.now().UnixMilli(), 10)
	pipe := r.client.Pipeline()
	cmds := make([]snapshotCmds, len(providerModelIDs))
	for i, id := range providerModelIDs {
		inflight := inflightKey(id)
		pipe.ZRemRangeByScore(cctx, inflight, "-inf", nowMs)
		cmds[i].inflight = pipe.ZCard(cctx, inflight)
		cmds[i].ttft = pipe.LRange(cctx, latencyKey(id, LatencyTTFT), 0, -1)
		cmds[i].total = pipe.LRange(cctx, latencyKey(id, LatencyTotal), 0, -1)
		cmds[i].cooldown = pipe.Exists(cctx, coolKey(id))
	}
	if _, err := pipe.Exec(cctx); err != nil {
		r.trip(err)
		return map[uint]State{}
	}

	out := make(map[uint]State, len(providerModelIDs))
	for _, id := range providerModelIDs {
		out[id] = State{}
	}
	for i, id := range providerModelIDs {
		state := out[id]
		if n, err := cmds[i].inflight.Result(); err != nil {
			slog.Warn("routemetrics: read inflight count failed", "provider_model_id", id, "error", err)
		} else {
			state.Inflight = int(n)
		}
		state.TTFT = parseLatencySamples(cmds[i].ttft, id, LatencyTTFT)
		state.Total = parseLatencySamples(cmds[i].total, id, LatencyTotal)
		if n, err := cmds[i].cooldown.Result(); err != nil {
			slog.Warn("routemetrics: read cooldown state failed", "provider_model_id", id, "error", err)
		} else {
			state.Cooldown = n > 0
		}
		out[id] = state
	}
	return out
}

// parseLatencySamples 解析 LRANGE 结果（旧→新）；非数字样本跳过并告警，绝不 panic。
func parseLatencySamples(cmd *redis.StringSliceCmd, providerModelID uint, kind LatencyKind) []int64 {
	vals, err := cmd.Result()
	if err != nil {
		slog.Warn("routemetrics: read latency samples failed", "provider_model_id", providerModelID, "kind", string(kind), "error", err)
		return nil
	}
	if len(vals) == 0 {
		return nil
	}
	samples := make([]int64, 0, len(vals))
	for _, v := range vals {
		ms, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			slog.Warn("routemetrics: skip malformed latency sample", "provider_model_id", providerModelID, "kind", string(kind), "value", v, "error", err)
			continue
		}
		samples = append(samples, ms)
	}
	return samples
}

// finish 执行结束脚本；fail-open 冷却中跳过。
func (r *redisMetrics) finish(providerModelID uint, leaseID string, outcome Outcome) {
	if r.coolingDown() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), finishTimeout)
	defer cancel()
	keys := []string{inflightKey(providerModelID), failKey(providerModelID), coolKey(providerModelID)}
	args := []any{
		leaseID,
		outcomeName(outcome),
		int(failureWindow / time.Second),
		failureThreshold,
		int(cooldownTTL / time.Second),
	}
	if err := finishLua.Run(ctx, r.client, keys, args...).Err(); err != nil {
		r.trip(err)
	}
}

// outcomeName 把 Outcome 映射为脚本参数；未知值按 neutral 处理。
func outcomeName(outcome Outcome) string {
	switch outcome {
	case OutcomeSuccess:
		return "success"
	case OutcomeFailure:
		return "failure"
	default:
		return "neutral"
	}
}

// Close 仅在自有 client 时释放 Redis 连接；外部借用的 client 由调用方负责关闭。
func (r *redisMetrics) Close() error {
	if !r.owned {
		return nil
	}
	return r.client.Close()
}

// redisAttempt 是一次尝试的结束句柄。
type redisAttempt struct {
	metrics         *redisMetrics
	providerModelID uint
	leaseID         string
	once            sync.Once
}

// Finish 释放租约并按结果更新健康状态；重复调用只生效一次。
func (a *redisAttempt) Finish(outcome Outcome) {
	a.once.Do(func() {
		a.metrics.finish(a.providerModelID, a.leaseID, outcome)
	})
}

// noopAttempt 是 fail-open 冷却期间返回的空句柄：不产生任何 Redis 命令。
type noopAttempt struct{}

// Finish 不做任何事。
func (noopAttempt) Finish(Outcome) {}
