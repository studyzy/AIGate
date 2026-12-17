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

package proxy

// 本文件是运行态策略共用的上游限额过滤 helper：
// 口径与上游限流层一致（本次算入后超过限额才算超限），避免把请求路由到必然 429 的候选。

import (
	"encoding/json"
	"errors"
	"fmt"

	"aigate/internal/model"
)

// errNoCandidateWithinLimits 表示过滤后没有任何候选仍在限额内；
// 策略返回它，调用方按既有不变量兜底到候选集首个。
var errNoCandidateWithinLimits = errors.New("no candidate within upstream rate limits")

// runtimeLimitExceeded 报告候选是否已超过上游 RPM/TPM 限额（Limit=0 表示不限）。
// 判据与限流层的 used + inc > limit 一致：RPM 本次请求加 1，TPM 本次请求加限流准入
// 实际使用的预留量（输入估算 + 输出预留，按最小生效 TPM 上限封顶，见 reserveTokens）。
func runtimeLimitExceeded(c model.Candidate, rt CandidateRuntime, tpmReserve int) bool {
	if c.RPMLimit > 0 && rt.RPM+1 > int64(c.RPMLimit) {
		return true
	}
	if c.TPMLimit > 0 && rt.TPM+int64(tpmReserve) > int64(c.TPMLimit) {
		return true
	}
	return false
}

// filterByUpstreamLimits 过滤掉已超上游限额的候选，保持输入顺序。
func filterByUpstreamLimits(
	candidates []model.Candidate, runtime map[uint]CandidateRuntime, tpmReserve int,
) []model.Candidate {
	out := make([]model.Candidate, 0, len(candidates))
	for _, c := range candidates {
		if runtimeLimitExceeded(c, runtime[c.ProviderModelID], tpmReserve) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// validateEmptyStrategyConfig 校验「无配置项」策略的原始配置：空串或空对象合法，
// 未知字段、非 JSON 值与非对象（含字面量 "null"）一律拒绝；与 simple-shuffle 口径一致。
func validateEmptyStrategyConfig(raw string) error {
	if raw == "" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	if m == nil {
		return errors.New("invalid config: must be a JSON object")
	}
	if len(m) > 0 {
		for k := range m {
			return fmt.Errorf("invalid config: unknown field %q", k)
		}
	}
	return nil
}
