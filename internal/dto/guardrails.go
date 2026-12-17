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

package dto

import (
	"encoding/json"
	"strings"
	"time"

	"aigate/internal/model"
)

// GuardrailBindingResponse 是一条护栏绑定的对外表示。
type GuardrailBindingResponse struct {
	ID          uint      `json:"id"`
	GuardrailID uint      `json:"guardrail_id"`
	Scope       string    `json:"scope"`
	TargetID    uint      `json:"target_id"`
	Enabled     bool      `json:"enabled"`
	CreatedAt   time.Time `json:"created_at"`
}

// GuardrailRuntimeResponse 是本实例的运行态（设计 §6.4）：不是数据库字段，
// 多实例部署下每个实例各自一份；未装配引擎时全为零值。
type GuardrailRuntimeResponse struct {
	Invalid             bool   `json:"invalid"`
	LastError           string `json:"last_error,omitempty"`
	EffectiveStreamMode string `json:"effective_stream_mode"`
	DowngradeReason     string `json:"downgrade_reason,omitempty"`
}

// GuardrailResponse 是护栏的对外表示：配置里的密钥类字段一律脱敏后返回。
//
// ActionEffective=false 表示顶层 action 只是展示用的默认值，运行时不参与判定
// （见设计 §动作优先级）；llm_judge 类型例外，其顶层 action 才是动作来源。
type GuardrailResponse struct {
	ID              uint                       `json:"id"`
	Name            string                     `json:"name"`
	Kind            string                     `json:"kind"`
	Enabled         bool                       `json:"enabled"`
	EventHooks      []string                   `json:"event_hooks"`
	Action          string                     `json:"action"`
	ActionEffective bool                       `json:"action_effective"`
	FailureMode     string                     `json:"failure_mode"`
	StreamMode      string                     `json:"stream_mode"`
	TimeoutMS       int                        `json:"timeout_ms"`
	Config          json.RawMessage            `json:"config"`
	Bindings        []GuardrailBindingResponse `json:"bindings"`
	Runtime         GuardrailRuntimeResponse   `json:"runtime"`
	CreatedAt       time.Time                  `json:"created_at"`
	UpdatedAt       time.Time                  `json:"updated_at"`
}

// GuardrailKindResponse 是 /admin/guardrails/kinds 的一项（设计 §能力矩阵）。
type GuardrailKindResponse struct {
	Name               string   `json:"name"`
	Actions            []string `json:"actions"`
	RuleActions        []string `json:"rule_actions,omitempty"`
	SupportsMask       bool     `json:"supports_mask"`
	Events             []string `json:"events"`
	FailureModes       []string `json:"failure_modes"`
	DefaultFailureMode string   `json:"default_failure_mode"`
	BufferOK           bool     `json:"buffer_ok"`
}

// GuardrailPresetResponse 是 /admin/guardrails/presets 的一项（预置模式库）。
type GuardrailPresetResponse struct {
	Name          string `json:"name"`
	Category      string `json:"category"`
	Description   string `json:"description"`
	Embedded      bool   `json:"embedded"`
	Contextual    bool   `json:"contextual"`
	DefaultAction string `json:"default_action"`
}

// GuardrailRunResponse 是运行记录的对外表示；Detail 是结构化细节 JSON，绝不含原文。
type GuardrailRunResponse struct {
	ID            uint            `json:"id"`
	RequestID     string          `json:"request_id"`
	APIKeyID      uint            `json:"api_key_id"`
	UserID        uint            `json:"user_id"`
	GroupID       uint            `json:"group_id"`
	Model         string          `json:"model"`
	GuardrailID   uint            `json:"guardrail_id"`
	GuardrailName string          `json:"guardrail_name"`
	Kind          string          `json:"kind"`
	Stage         string          `json:"stage"`
	Action        string          `json:"action"`
	LatencyMS     int             `json:"latency_ms"`
	Score         *float64        `json:"score"`
	Detail        json.RawMessage `json:"detail"`
	CreatedAt     time.Time       `json:"created_at"`
}

// GuardrailResultResponse 是测试面板的单条护栏结果。
type GuardrailResultResponse struct {
	GuardrailName string   `json:"guardrail_name"`
	Kind          string   `json:"kind"`
	Action        string   `json:"action"`
	Event         string   `json:"event,omitempty"`
	Reason        string   `json:"reason"`
	Categories    []string `json:"categories,omitempty"`
	Score         *float64 `json:"score,omitempty"`
	LatencyMS     int      `json:"latency_ms"`
}

// GuardrailTestResponse 是测试面板的响应；Note 明确写出该接口不受 event_hooks 限制、
// 不落运行记录，且远程类护栏会真实消耗上游。
type GuardrailTestResponse struct {
	Action  string                    `json:"action"`
	Results []GuardrailResultResponse `json:"results"`
	Note    string                    `json:"note"`
}

// NewGuardrailBindings 把存储层绑定行映射为对外表示；空输入返回空数组（不是 null）。
func NewGuardrailBindings(rows []model.GuardrailBinding) []GuardrailBindingResponse {
	out := make([]GuardrailBindingResponse, 0, len(rows))
	for i := range rows {
		out = append(out, GuardrailBindingResponse{
			ID:          rows[i].ID,
			GuardrailID: rows[i].GuardrailID,
			Scope:       rows[i].Scope,
			TargetID:    rows[i].TargetID,
			Enabled:     rows[i].Enabled,
			CreatedAt:   rows[i].CreatedAt,
		})
	}
	return out
}

// NewGuardrailResponse 由存储态、绑定与运行态组装响应。
func NewGuardrailResponse(g *model.Guardrail, bindings []model.GuardrailBinding, runtime GuardrailRuntimeResponse) GuardrailResponse {
	var hooks []string
	if err := json.Unmarshal([]byte(g.EventHooks), &hooks); err != nil {
		hooks = []string{}
	}
	return GuardrailResponse{
		ID:              g.ID,
		Name:            g.Name,
		Kind:            g.Kind,
		Enabled:         g.Enabled,
		EventHooks:      hooks,
		Action:          g.Action,
		ActionEffective: g.Kind == "llm_judge",
		FailureMode:     g.FailureMode,
		StreamMode:      g.StreamMode,
		TimeoutMS:       g.TimeoutMS,
		Config:          maskGuardrailConfig(g.Config),
		Bindings:        NewGuardrailBindings(bindings),
		Runtime:         runtime,
		CreatedAt:       g.CreatedAt,
		UpdatedAt:       g.UpdatedAt,
	}
}

// maskGuardrailConfig 递归掩码配置里的密钥类字符串值；配置非法时返回 `{}`，
// 绝不让管理面详情成为明文密钥的读回通道（设计 §6.3「密钥已脱敏」）。
func maskGuardrailConfig(raw string) json.RawMessage {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return json.RawMessage(`{}`)
	}
	out, err := json.Marshal(maskSecretValues(v))
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return out
}

func maskSecretValues(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, item := range x {
			if s, ok := item.(string); ok && isSecretKey(k) {
				x[k] = model.MaskSecret(s)
				continue
			}
			x[k] = maskSecretValues(item)
		}
		return x
	case []any:
		for i := range x {
			x[i] = maskSecretValues(x[i])
		}
		return x
	default:
		return v
	}
}

func isSecretKey(key string) bool {
	k := strings.ToLower(key)
	for _, suffix := range []string{"secret", "token", "api_key", "password", "authorization"} {
		if k == suffix || strings.HasSuffix(k, "_"+suffix) {
			return true
		}
	}
	return false
}

// HasMaskedSecretValue 判断一份写请求 config 里是否含脱敏后的密钥值。
// 详情接口的 config 是掩码后的展示值（如 header_secrets 的 api_key → ap***ey），
// 不是可直接回写的 payload：管理面写库前用它拒绝，避免掩码值被当作真实凭据键名
// 落库后运行期报 has no usable header secret（设计 §6.3「密钥已脱敏」）。
func HasMaskedSecretValue(raw json.RawMessage) bool {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return false // 非法 JSON 交给后续 config 校验报错
	}
	return containsMaskedSecretValue(v)
}

func containsMaskedSecretValue(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		for k, item := range x {
			if s, ok := item.(string); ok && isSecretKey(k) && isMaskedSecretString(s) {
				return true
			}
			if containsMaskedSecretValue(item) {
				return true
			}
		}
	case []any:
		for _, item := range x {
			if containsMaskedSecretValue(item) {
				return true
			}
		}
	}
	return false
}

// isMaskedSecretString 判定字符串是否是 model.MaskSecret 的产物：≤4 字符全为 *，
// 更长时首 2 与末 2 之外全为 *（中间必然至少一个 *）。
func isMaskedSecretString(s string) bool {
	r := []rune(s)
	if len(r) == 0 {
		return false
	}
	for i, c := range r {
		if c == '*' {
			continue
		}
		if len(r) > 4 && (i < 2 || i >= len(r)-2) {
			continue
		}
		return false
	}
	return true
}

// NewGuardrailRunResponse 把运行记录映射为对外表示；detail 非法时退化为 `{}`。
func NewGuardrailRunResponse(r *model.GuardrailRun) GuardrailRunResponse {
	detail := json.RawMessage(r.Detail)
	if !json.Valid(detail) {
		detail = json.RawMessage(`{}`)
	}
	return GuardrailRunResponse{
		ID:            r.ID,
		RequestID:     r.RequestID,
		APIKeyID:      r.APIKeyID,
		UserID:        r.UserID,
		GroupID:       r.GroupID,
		Model:         r.Model,
		GuardrailID:   r.GuardrailID,
		GuardrailName: r.GuardrailName,
		Kind:          r.Kind,
		Stage:         r.Stage,
		Action:        r.Action,
		LatencyMS:     r.LatencyMS,
		Score:         r.Score,
		Detail:        detail,
		CreatedAt:     r.CreatedAt,
	}
}
