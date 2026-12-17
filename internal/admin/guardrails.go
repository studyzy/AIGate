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

package admin

// 本文件实现护栏管理面 API（设计 §6.3）：CRUD、绑定整体替换、测试面板、能力表、
// 预置模式库与运行记录查询。handler 只做协议编解码与参数校验，持久化经 model.Store，
// 运行态与试运行经 guardrail.Engine；写操作落库成功后必须同步 Reload（设计 §6.4）。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"aigate/internal/auth"
	"aigate/internal/dto"
	"aigate/internal/guardrail"
	"aigate/internal/guardrail/preset"
	"aigate/internal/guardrail/template"
	"aigate/internal/httpx"
	"aigate/internal/model"
	"aigate/internal/queryparams"
)

// ---------------------------------------------------------------------------
// 能力矩阵（设计 §能力矩阵 / §动作优先级 / §失败策略优先级）
// ---------------------------------------------------------------------------

var guardrailEvents = []string{"pre_call", "post_call", "logging_only"}

type guardrailCapability struct {
	actions            []string
	ruleActions        []string
	supportsMask       bool
	failureModes       []string
	defaultFailureMode string
	bufferOK           bool
}

// guardrailCapabilities 是四类内置护栏的静态能力表；写入校验与 /kinds 共用同一份，
// 避免「能保存」与「运行时真会执行」出现两套互相矛盾的规则。
var guardrailCapabilities = map[string]guardrailCapability{
	"keyword": {
		actions:      []string{"allow", "flag", "mask", "block"},
		ruleActions:  []string{"block", "mask", "log", "tokenize"},
		supportsMask: true,
		failureModes: []string{"fail_closed"}, defaultFailureMode: "fail_closed",
	},
	"llm_judge": {
		actions:            []string{"allow", "flag", "block"},
		defaultFailureMode: "fail_open", bufferOK: true,
	},
	"decision_model": {
		actions:            []string{"allow", "flag", "block"},
		failureModes:       []string{"fail_open", "fail_closed"},
		defaultFailureMode: "fail_closed", bufferOK: true,
	},
	"http": {
		actions: []string{"allow", "flag", "mask", "block"}, supportsMask: true,
		failureModes:       []string{"fail_open", "fail_closed"},
		defaultFailureMode: "fail_closed",
	},
}

// defaultGuardrailCapability 用于已注册但能力表尚未收录的类型（保守口径）。
var defaultGuardrailCapability = guardrailCapability{
	actions: []string{"allow", "flag", "block"}, failureModes: []string{"fail_open", "fail_closed"},
	defaultFailureMode: "fail_closed",
}

// guardrailKindDefaultTimeoutMS 是自带 config.timeout 的类型在省略该键时的类型默认值，
// 与各 Kind 的 parseConfig 默认值一致（设计 §6.3「两者都缺省时用类型默认值」）。
var guardrailKindDefaultTimeoutMS = map[string]int{
	"llm_judge":      10000,
	"decision_model": 30000,
	"http":           3000,
}

// GuardrailErrorStatus 把护栏引擎哨兵映射为管理面 HTTP 状态码（设计 §5.6、Task 4 复查裁决）：
// ErrUnknownGuardrail / ErrInvalidConfig → 400；ErrGuardrailUnavailable → 503；其余 → 500。
// 导出供测试面板与其契约测试复用，包装过的错误经 errors.Is 判定。
func GuardrailErrorStatus(err error) int {
	switch {
	case err == nil:
		return http.StatusInternalServerError
	case errors.Is(err, guardrail.ErrUnknownGuardrail), errors.Is(err, guardrail.ErrInvalidConfig):
		return http.StatusBadRequest
	case errors.Is(err, guardrail.ErrGuardrailUnavailable):
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// ---------------------------------------------------------------------------
// 请求结构与归一化
// ---------------------------------------------------------------------------

// guardrailBindingRequest 是绑定替换请求的一项；enabled 省略按 true 处理。
// GuardrailBinding.Enabled 没有 GORM default 标签，必须显式落值。
type guardrailBindingRequest struct {
	Scope    string `json:"scope"`
	TargetID uint   `json:"target_id"`
	Enabled  *bool  `json:"enabled"`
}

// guardrailWriteRequest 是创建与局部更新共用的请求体；指针字段区分「未传」与「零值」。
type guardrailWriteRequest struct {
	Name        *string                    `json:"name"`
	Kind        *string                    `json:"kind"`
	Enabled     *bool                      `json:"enabled"`
	EventHooks  *[]string                  `json:"event_hooks"`
	Action      *string                    `json:"action"`
	FailureMode *string                    `json:"failure_mode"`
	StreamMode  *string                    `json:"stream_mode"`
	TimeoutMS   *int                       `json:"timeout_ms"`
	Config      *json.RawMessage           `json:"config"`
	Bindings    *[]guardrailBindingRequest `json:"bindings"`
}

// guardrailValues 是经校验并可直接落库的归一化字段（全部显式赋值，不依赖列默认值）。
type guardrailValues struct {
	Name, Kind, EventHooks, Action, FailureMode, StreamMode, Config string
	Enabled                                                         bool
	TimeoutMS                                                       int
}

// decodeGuardrailWrite 严格解码写请求：未知字段与尾部多余值都拒绝，避免把笔误静默忽略。
func decodeGuardrailWrite(r *http.Request, v any) error {
	body, err := httpx.ReadBody(r)
	if err != nil {
		if errors.Is(err, httpx.ErrBodyTooLarge) {
			return err
		}
		return fmt.Errorf("read request body: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid json body: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("invalid json body: unexpected trailing data")
	}
	return nil
}

func stringOr(p *string, fallback string) string {
	if p != nil {
		return *p
	}
	return fallback
}

// normalizeGuardrailWrite 校验并归一化写入值：current 为 nil 表示创建，否则为局部更新。
// 「写了即拒绝」的字段（http 的 action、llm_judge 的 failure_mode）靠请求里的指针判定，
// 与更新时从 DB 读回的当前值区分开。
func normalizeGuardrailWrite(ctx context.Context, store *model.Store, req *guardrailWriteRequest, current *model.Guardrail) (*guardrailValues, error) {
	v := &guardrailValues{}
	if current != nil {
		v.Name, v.Kind, v.Action = current.Name, current.Kind, current.Action
		v.FailureMode, v.StreamMode, v.Config = current.FailureMode, current.StreamMode, current.Config
		v.Enabled, v.TimeoutMS = current.Enabled, current.TimeoutMS
	}
	v.Name = strings.TrimSpace(stringOr(req.Name, v.Name))
	v.Kind = strings.TrimSpace(stringOr(req.Kind, v.Kind))
	v.Action = stringOr(req.Action, v.Action)
	v.FailureMode = stringOr(req.FailureMode, v.FailureMode)
	v.StreamMode = stringOr(req.StreamMode, v.StreamMode)
	if v.Action == "" {
		v.Action = "block"
	}
	if v.StreamMode == "" {
		v.StreamMode = "observe"
	}
	if v.TimeoutMS == 0 {
		v.TimeoutMS = 5000
	}
	if req.TimeoutMS != nil {
		v.TimeoutMS = *req.TimeoutMS
	}
	if req.Enabled != nil {
		v.Enabled = *req.Enabled
	} else if current == nil {
		// 列已无 GORM default 标签：未传 enabled 必须由管理面显式解析并落库为 true。
		v.Enabled = true
	}
	if req.Config != nil {
		// GET 的 config 含掩码值，原样回写会把 ap***ey 落成真实凭据键名；
		// 显式 400 优于静默替换，让管理员重填 header_secrets 或干脆省略 config。
		if dto.HasMaskedSecretValue(*req.Config) {
			return nil, errors.New("config contains masked secret values; re-send the original secret keys (e.g. header_secrets) or omit config")
		}
		v.Config = string(*req.Config)
	}

	// name：唯一、长度 1..128（按字符计，与 VARCHAR(128) 口径一致）。
	if v.Name == "" {
		return nil, errors.New("name is required")
	}
	if utf8.RuneCountInString(v.Name) > 128 {
		return nil, errors.New("name must be at most 128 characters")
	}
	if v.Kind == "" {
		return nil, errors.New("kind is required")
	}

	// event_hooks：非空，只含 v1 支持的三个阶段，且不允许重复。
	var hooks []string
	if req.EventHooks != nil {
		hooks = append([]string(nil), (*req.EventHooks)...)
	} else if current != nil {
		if err := json.Unmarshal([]byte(current.EventHooks), &hooks); err != nil {
			return nil, fmt.Errorf("stored event_hooks is not a valid JSON array: %v", err)
		}
	}
	if len(hooks) == 0 {
		return nil, errors.New("event_hooks must not be empty")
	}
	seen := make(map[string]struct{}, len(hooks))
	for _, ev := range hooks {
		switch ev {
		case "pre_call", "post_call", "logging_only":
		default:
			return nil, fmt.Errorf("event_hooks contains unsupported event %q (v1 supports pre_call, post_call, logging_only)", ev)
		}
		if _, dup := seen[ev]; dup {
			return nil, fmt.Errorf("event_hooks contains duplicate event %q", ev)
		}
		seen[ev] = struct{}{}
	}
	encoded, err := json.Marshal(hooks)
	if err != nil {
		return nil, err
	}
	v.EventHooks = string(encoded)

	if v.TimeoutMS < 100 || v.TimeoutMS > 60000 {
		return nil, errors.New("timeout_ms must be between 100 and 60000")
	}

	// action：按 §动作优先级，http 写了即拒绝；llm_judge / decision_model 只接受 block|log。
	capability, catalogued := guardrailCapabilities[v.Kind]
	if !catalogued {
		capability = defaultGuardrailCapability // 与 /kinds 的回退口径一致
	}
	if v.Kind == "http" {
		if req.Action != nil {
			return nil, errors.New("http guardrail does not accept top-level action")
		}
		if current == nil {
			v.Action = "block" // 列 NOT NULL DEFAULT 'block'，运行时忽略
		}
	} else if v.Kind == "llm_judge" || v.Kind == "decision_model" {
		if v.Action != "block" && v.Action != "log" {
			return nil, fmt.Errorf("action %q is not supported for %s guardrail", v.Action, v.Kind)
		}
	} else {
		switch v.Action {
		case "allow", "flag", "block", "log":
		case "mask":
			return nil, fmt.Errorf("%s guardrail does not accept top-level action %q", v.Kind, v.Action)
		default:
			return nil, fmt.Errorf("invalid action %q", v.Action)
		}
	}

	// failure_mode：按 §失败策略优先级，按类型显式落值，绝不依赖列默认值。
	switch v.Kind {
	case "llm_judge":
		if req.FailureMode != nil {
			return nil, errors.New("llm_judge guardrail does not accept failure_mode")
		}
		v.FailureMode = "fail_open" // 裁判恒 fail_open
	case "keyword":
		if v.FailureMode == "" {
			v.FailureMode = "fail_closed"
		}
		if v.FailureMode != "fail_closed" {
			return nil, fmt.Errorf("keyword guardrail only supports failure_mode %q", "fail_closed")
		}
	case "decision_model", "http":
		if v.FailureMode == "" {
			v.FailureMode = capability.defaultFailureMode
		}
		if v.FailureMode != "fail_open" && v.FailureMode != "fail_closed" {
			return nil, fmt.Errorf("invalid failure_mode %q", v.FailureMode)
		}
	default:
		if v.FailureMode == "" {
			v.FailureMode = capability.defaultFailureMode
		}
		if !slices.Contains(capability.failureModes, v.FailureMode) {
			return nil, fmt.Errorf("invalid failure_mode %q for %s guardrail", v.FailureMode, v.Kind)
		}
	}

	switch v.StreamMode {
	case "off", "observe", "buffer":
	default:
		return nil, errors.New("stream_mode must be one of off, observe, buffer")
	}

	if v.Config == "" || !json.Valid([]byte(v.Config)) {
		return nil, errors.New("config must be a valid JSON object")
	}

	// http 的额外校验：禁止递归调用本网关数据面，凭据必须存在。
	if v.Kind == "http" {
		if err := validateHTTPGuardrailConfig(ctx, store, v.Config); err != nil {
			return nil, err
		}
	}

	// 配置校验走对应 Kind 的 Validate（内部用 DisallowUnknownFields），与快照加载期同口径。
	impl, err := guardrail.Open(v.Kind, &guardrail.Deps{Store: store})
	if err != nil {
		return nil, err
	}
	if err := impl.Validate(json.RawMessage(v.Config)); err != nil {
		return nil, fmt.Errorf("invalid %s config: %w", v.Kind, err)
	}
	// kind 配置里的 timeout 优先于顶层 timeout_ms（设计 §6.3）：落库的 timeout_ms
	// 是引擎施加的父 deadline，若仍按 5000ms 兜底会把 Kind 自己的调用侧超时
	// 截断成 min(timeout_ms, cfg.timeout)，配置的 "30s" 实际只有 5s。
	derived, err := deriveTimeoutFromKindConfig(v.Kind, v.Config)
	if err != nil {
		return nil, err
	}
	if derived > 0 {
		v.TimeoutMS = derived
	}
	return v, nil
}

// deriveTimeoutFromKindConfig 按 kind 配置的 timeout 派生 timeout_ms；返回 0 表示该
// 类型没有自带 timeout，顶层 timeout_ms 保持不动。显式 timeout_ms 的 100..60000
// 范围校验已在调用方独立执行，派生值夹紧到同一范围，不绕过列约束。
func deriveTimeoutFromKindConfig(kind, config string) (int, error) {
	var cfg struct {
		Timeout string `json:"timeout"`
	}
	if err := json.Unmarshal([]byte(config), &cfg); err != nil {
		return 0, fmt.Errorf("invalid guardrail config: %v", err)
	}
	if cfg.Timeout == "" {
		return guardrailKindDefaultTimeoutMS[kind], nil
	}
	d, err := time.ParseDuration(cfg.Timeout)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid %s guardrail timeout %q", kind, cfg.Timeout)
	}
	ms := int(d / time.Millisecond)
	if ms < 100 {
		ms = 100
	}
	if ms > 60000 {
		ms = 60000
	}
	return ms, nil
}

// validateHTTPGuardrailConfig 校验远程护栏配置里管理面专属的两条约束。
func validateHTTPGuardrailConfig(ctx context.Context, store *model.Store, cfg string) error {
	var c struct {
		URL          string `json:"url"`
		CredentialID uint   `json:"credential_id"`
	}
	if err := json.Unmarshal([]byte(cfg), &c); err != nil {
		return fmt.Errorf("invalid http guardrail config: %v", err)
	}
	u, err := url.Parse(c.URL)
	if err != nil {
		return fmt.Errorf("invalid http guardrail url: %v", err)
	}
	// 先归一再判，堵住 //v1/...、/foo/../v1/... 与 %2e%2e 绕过前缀检查（设计 §安全要求 12）。
	// Path 已解码、EscapedPath 保留原始转义，两个视角都判才不会被任一种写法绕过。
	for _, raw := range []string{u.Path, u.EscapedPath()} {
		cleanPath := path.Clean(raw)
		if cleanPath == "/v1" || strings.HasPrefix(cleanPath, "/v1/") {
			return errors.New("http guardrail url must not point to /v1/* data plane paths")
		}
	}
	if c.CredentialID != 0 {
		if _, err := store.GetCredentialByID(ctx, c.CredentialID); err != nil {
			if model.IsNotFound(err) {
				return fmt.Errorf("http guardrail credential %d not found", c.CredentialID)
			}
			slog.Error("admin guardrail credential lookup failed", "credential_id", c.CredentialID, "error", err)
			return fmt.Errorf("http guardrail credential %d could not be verified", c.CredentialID)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// 写后 Reload 与响应组装
// ---------------------------------------------------------------------------

// reloadGuardrails 在写成功后同步刷新快照；失败返回 false 并已写出
// guardrail_reload_failed 错误体（数据已落库，30s TTL 会自愈，见设计 §6.4）。
func reloadGuardrails(w http.ResponseWriter, r *http.Request, eng *guardrail.Engine) bool {
	if eng == nil {
		return true
	}
	if err := eng.Reload(r.Context()); err != nil {
		slog.Error("guardrail snapshot reload failed after admin write", "error", err)
		httpx.WriteJSON(w, http.StatusInternalServerError, httpx.ErrorBody{Error: httpx.ErrorDetail{
			Message: "guardrail saved, but this instance failed to reload: " + err.Error(),
			Type:    "guardrail_reload_failed",
			Code:    http.StatusInternalServerError,
		}})
		return false
	}
	return true
}

func runtimeResponse(eng *guardrail.Engine, id uint) dto.GuardrailRuntimeResponse {
	if eng == nil {
		return dto.GuardrailRuntimeResponse{}
	}
	st := eng.RuntimeState(id)
	return dto.GuardrailRuntimeResponse{
		Invalid:             st.Invalid,
		LastError:           st.LastError,
		EffectiveStreamMode: st.EffectiveStreamMode,
		DowngradeReason:     st.DowngradeReason,
	}
}

// writeGuardrailResponse 取回绑定与运行态后写出单条护栏响应。
func writeGuardrailResponse(w http.ResponseWriter, status int, ctx context.Context, store *model.Store, eng *guardrail.Engine, g *model.Guardrail) {
	bindings, err := store.ListGuardrailBindings(ctx, g.ID)
	if err != nil {
		writeInternalError(w, err)
		return
	}
	httpx.WriteJSON(w, status, dto.NewGuardrailResponse(g, bindings, runtimeResponse(eng, g.ID)))
}

func writeNotFoundGuardrail(w http.ResponseWriter, err error) bool {
	if model.IsNotFound(err) {
		httpx.WriteError(w, http.StatusNotFound, "guardrail not found")
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// CRUD
// ---------------------------------------------------------------------------

func handleListGuardrails(store *model.Store, eng *guardrail.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rows, err := store.ListGuardrails(r.Context())
		if err != nil {
			writeInternalError(w, err)
			return
		}
		all, err := store.ListAllGuardrailBindings(r.Context())
		if err != nil {
			writeInternalError(w, err)
			return
		}
		byGuardrail := make(map[uint][]model.GuardrailBinding, len(all))
		for i := range all {
			byGuardrail[all[i].GuardrailID] = append(byGuardrail[all[i].GuardrailID], all[i])
		}
		items := make([]dto.GuardrailResponse, 0, len(rows))
		for i := range rows {
			items = append(items, dto.NewGuardrailResponse(&rows[i], byGuardrail[rows[i].ID], runtimeResponse(eng, rows[i].ID)))
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
	}
}

func handleCreateGuardrail(store *model.Store, eng *guardrail.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req guardrailWriteRequest
		if err := decodeGuardrailWrite(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		v, err := normalizeGuardrailWrite(r.Context(), store, &req, nil)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		g := &model.Guardrail{
			Name: v.Name, Kind: v.Kind, Enabled: v.Enabled, EventHooks: v.EventHooks,
			Action: v.Action, FailureMode: v.FailureMode, StreamMode: v.StreamMode,
			TimeoutMS: v.TimeoutMS, Config: v.Config,
		}
		if err := store.CreateGuardrail(r.Context(), g); err != nil {
			if model.IsDuplicated(err) {
				httpx.WriteError(w, http.StatusBadRequest, "guardrail name already exists")
				return
			}
			writeInternalError(w, err)
			return
		}
		if req.Bindings != nil {
			if err := replaceGuardrailBindings(r.Context(), store, g.ID, *req.Bindings); err != nil {
				// 绑定失败不能留下没有绑定的孤儿护栏：补偿删除（与创建的反向操作一致）。
				if delErr := store.DeleteGuardrail(r.Context(), g.ID); delErr != nil {
					slog.Error("rollback guardrail after binding failure", "guardrail_id", g.ID, "error", delErr)
				}
				writeMutationError(w, err)
				return
			}
		}
		if !reloadGuardrails(w, r, eng) {
			return
		}
		writeGuardrailResponse(w, http.StatusCreated, r.Context(), store, eng, g)
	}
}

func handleGetGuardrail(store *model.Store, eng *guardrail.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid guardrail id")
			return
		}
		g, err := store.GetGuardrail(r.Context(), id)
		if err != nil {
			if writeNotFoundGuardrail(w, err) {
				return
			}
			writeInternalError(w, err)
			return
		}
		writeGuardrailResponse(w, http.StatusOK, r.Context(), store, eng, g)
	}
}

func handleUpdateGuardrail(store *model.Store, eng *guardrail.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid guardrail id")
			return
		}
		current, err := store.GetGuardrail(r.Context(), id)
		if err != nil {
			if writeNotFoundGuardrail(w, err) {
				return
			}
			writeInternalError(w, err)
			return
		}
		var req guardrailWriteRequest
		if err := decodeGuardrailWrite(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		v, err := normalizeGuardrailWrite(r.Context(), store, &req, current)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		// 归一化后整行回写：值来自 DB + 局部覆盖，效果等同局部更新，且显式零值不会被吞。
		g, err := store.UpdateGuardrail(r.Context(), id, map[string]any{
			"name": v.Name, "kind": v.Kind, "enabled": v.Enabled, "event_hooks": v.EventHooks,
			"action": v.Action, "failure_mode": v.FailureMode, "stream_mode": v.StreamMode,
			"timeout_ms": v.TimeoutMS, "config": v.Config,
		})
		if err != nil {
			if model.IsDuplicated(err) {
				httpx.WriteError(w, http.StatusBadRequest, "guardrail name already exists")
				return
			}
			writeInternalError(w, err)
			return
		}
		if req.Bindings != nil {
			if err := replaceGuardrailBindings(r.Context(), store, id, *req.Bindings); err != nil {
				// 护栏行已落库，绑定替换失败只是部分失败：先让本实例快照跟上 DB
				// （否则管理员看到 400，却要等 30s TTL 才收敛），再显式回报部分成功。
				slog.Error("guardrail bindings replacement failed after guardrail update",
					"guardrail_id", id, "error", err)
				if !reloadGuardrails(w, r, eng) {
					return // 已写出 guardrail_reload_failed
				}
				status := http.StatusInternalServerError
				if model.IsValidationError(err) {
					status = http.StatusBadRequest
				}
				httpx.WriteError(w, status,
					fmt.Sprintf("guardrail saved, but bindings were not replaced: %v", err))
				return
			}
		}
		if !reloadGuardrails(w, r, eng) {
			return
		}
		writeGuardrailResponse(w, http.StatusOK, r.Context(), store, eng, g)
	}
}

func handleDeleteGuardrail(store *model.Store, eng *guardrail.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid guardrail id")
			return
		}
		if _, err := store.GetGuardrail(r.Context(), id); err != nil {
			if writeNotFoundGuardrail(w, err) {
				return
			}
			writeInternalError(w, err)
			return
		}
		if err := store.DeleteGuardrail(r.Context(), id); err != nil {
			writeInternalError(w, err)
			return
		}
		if !reloadGuardrails(w, r, eng) {
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// ---------------------------------------------------------------------------
// 绑定
// ---------------------------------------------------------------------------

func replaceGuardrailBindings(ctx context.Context, store *model.Store, id uint, reqs []guardrailBindingRequest) error {
	rows := make([]model.GuardrailBinding, 0, len(reqs))
	for i := range reqs {
		enabled := true
		if reqs[i].Enabled != nil {
			enabled = *reqs[i].Enabled
		}
		rows = append(rows, model.GuardrailBinding{
			GuardrailID: id, Scope: reqs[i].Scope, TargetID: reqs[i].TargetID, Enabled: enabled,
		})
	}
	return store.ReplaceGuardrailBindings(ctx, id, rows)
}

func handleGetGuardrailBindings(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid guardrail id")
			return
		}
		if _, err := store.GetGuardrail(r.Context(), id); err != nil {
			if writeNotFoundGuardrail(w, err) {
				return
			}
			writeInternalError(w, err)
			return
		}
		rows, err := store.ListGuardrailBindings(r.Context(), id)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"bindings": dto.NewGuardrailBindings(rows)})
	}
}

func handlePutGuardrailBindings(store *model.Store, eng *guardrail.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid guardrail id")
			return
		}
		if _, err := store.GetGuardrail(r.Context(), id); err != nil {
			if writeNotFoundGuardrail(w, err) {
				return
			}
			writeInternalError(w, err)
			return
		}
		var req struct {
			Bindings *[]guardrailBindingRequest `json:"bindings"`
		}
		if err := decodeGuardrailWrite(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		if req.Bindings == nil {
			httpx.WriteError(w, http.StatusBadRequest, "bindings is required")
			return
		}
		if err := replaceGuardrailBindings(r.Context(), store, id, *req.Bindings); err != nil {
			writeMutationError(w, err)
			return
		}
		if !reloadGuardrails(w, r, eng) {
			return
		}
		rows, err := store.ListGuardrailBindings(r.Context(), id)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"bindings": dto.NewGuardrailBindings(rows)})
	}
}

// ---------------------------------------------------------------------------
// 测试面板、能力表、预置库
// ---------------------------------------------------------------------------

const guardrailTestNote = "test is not restricted by event_hooks; it does not write guardrail_runs or send webhooks, and judge/decision/http guardrails may call upstream services"

// /test 会真实调用裁判/决策/远程上游（设计 §6.3:1223）：进程内按管理员用户 ID
// 固定计数窗口限流，避免管理员 token 无限次触发调用形成成本放大/DoS 面。
// stdlib 即可，不引依赖、不阻塞数据面。
const (
	guardrailTestRateLimit  = 20
	guardrailTestRateWindow = time.Minute
)

type guardrailTestWindow struct {
	start time.Time
	count int
}

type guardrailTestLimiter struct {
	mu      sync.Mutex
	windows map[uint]guardrailTestWindow
}

func newGuardrailTestLimiter() *guardrailTestLimiter {
	return &guardrailTestLimiter{windows: make(map[uint]guardrailTestWindow)}
}

// allow 判定某管理员在窗口内是否还能再触发一次真实上游调用。
func (l *guardrailTestLimiter) allow(userID uint, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.windows[userID]
	if w.start.IsZero() || now.Sub(w.start) >= guardrailTestRateWindow {
		w = guardrailTestWindow{start: now}
		// 顺手清掉过期桶：管理员数量有限，不让窗口表随进程时间无界增长。
		for id, old := range l.windows {
			if now.Sub(old.start) >= guardrailTestRateWindow {
				delete(l.windows, id)
			}
		}
	}
	if w.count >= guardrailTestRateLimit {
		l.windows[userID] = w
		return false
	}
	w.count++
	l.windows[userID] = w
	return true
}

type guardrailTestMetadata struct {
	Model     string `json:"model"`
	Stage     string `json:"stage"`
	Route     string `json:"route"`
	InputType string `json:"input_type"`
	RequestID string `json:"request_id"`
	Stream    bool   `json:"stream"`
}

func handleGuardrailTest(eng *guardrail.Engine) http.HandlerFunc {
	limiter := newGuardrailTestLimiter() // 每次路由装配一个实例，生产即进程内单例
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid guardrail id")
			return
		}
		var req struct {
			Texts    *[]string             `json:"texts"`
			Metadata guardrailTestMetadata `json:"metadata"`
		}
		if err := decodeGuardrailWrite(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		if req.Texts == nil || len(*req.Texts) == 0 {
			httpx.WriteError(w, http.StatusBadRequest, "texts is required")
			return
		}
		stage := req.Metadata.Stage
		if stage == "" {
			stage = "pre_call"
		}
		switch stage {
		case "pre_call", "post_call", "logging_only":
		default:
			httpx.WriteError(w, http.StatusBadRequest, "metadata.stage must be one of pre_call, post_call, logging_only")
			return
		}
		if eng == nil {
			httpx.WriteError(w, http.StatusServiceUnavailable, "guardrail engine is not available")
			return
		}
		// 限流排在基本校验之后、真实调用之前：畸形请求与 503 不消耗配额。
		// 路由恒经 RequireAdmin；异常缺失用户时按共享桶计，绝不退化成无限流。
		var userID uint
		if u, ok := auth.UserFromContext(r.Context()); ok {
			userID = u.ID
		}
		if !limiter.allow(userID, time.Now()) {
			httpx.WriteError(w, http.StatusTooManyRequests,
				"guardrail test rate limit exceeded; try again later")
			return
		}
		dec, err := eng.Test(r.Context(), id, *req.Texts, guardrail.Meta{
			Event: guardrail.Event(stage), Route: req.Metadata.Route, InputType: req.Metadata.InputType,
			RequestID: req.Metadata.RequestID, Model: req.Metadata.Model, Stream: req.Metadata.Stream,
		})
		if err != nil {
			status := GuardrailErrorStatus(err)
			if status == http.StatusInternalServerError {
				writeInternalError(w, err)
				return
			}
			httpx.WriteError(w, status, err.Error())
			return
		}
		results := make([]dto.GuardrailResultResponse, 0, len(dec.Results))
		for i := range dec.Results {
			results = append(results, dto.GuardrailResultResponse{
				GuardrailName: dec.Results[i].GuardrailName,
				Kind:          dec.Results[i].Kind,
				Action:        string(dec.Results[i].Action),
				Event:         string(dec.Results[i].Event),
				Reason:        dec.Results[i].Reason,
				Categories:    dec.Results[i].Categories,
				Score:         dec.Results[i].Score,
				LatencyMS:     dec.Results[i].LatencyMS,
			})
		}
		httpx.WriteJSON(w, http.StatusOK, dto.GuardrailTestResponse{
			Action: string(dec.Action), Results: results, Note: guardrailTestNote,
		})
	}
}

func handleGuardrailKinds() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		names := guardrail.Registered() // 已排序
		items := make([]dto.GuardrailKindResponse, 0, len(names))
		for _, name := range names {
			capability, ok := guardrailCapabilities[name]
			if !ok {
				capability = defaultGuardrailCapability
			}
			items = append(items, dto.GuardrailKindResponse{
				Name:               name,
				Actions:            append([]string(nil), capability.actions...),
				RuleActions:        append([]string(nil), capability.ruleActions...),
				SupportsMask:       capability.supportsMask,
				Events:             append([]string(nil), guardrailEvents...),
				FailureModes:       append([]string(nil), capability.failureModes...),
				DefaultFailureMode: capability.defaultFailureMode,
				BufferOK:           capability.bufferOK,
			})
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
	}
}

func handleGuardrailPresets() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		names := preset.Names() // 已排序
		items := make([]dto.GuardrailPresetResponse, 0, len(names))
		for _, name := range names {
			m, ok := preset.Lookup(name)
			if !ok {
				continue
			}
			items = append(items, dto.GuardrailPresetResponse{
				Name:          m.Name(),
				Category:      m.Category(),
				Description:   m.Description(),
				Embedded:      true,
				Contextual:    m.Contextual(),
				DefaultAction: m.DefaultAction(),
			})
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
	}
}

// ---------------------------------------------------------------------------
// 模板（设计 §6.3 模板路由 / §内置护栏规格 5）
// ---------------------------------------------------------------------------

// templateInstantiateRequest 是批量实例化请求体；model_id 与 name_prefix 可选。
type templateInstantiateRequest struct {
	Parameters map[string]string `json:"parameters"`
	ModelID    uint              `json:"model_id"`
	NamePrefix string            `json:"name_prefix"`
}

// handleGuardrailTemplates 列出 16 个内嵌模板的展示信息与可用性；lang 选择展示字段语言。
func handleGuardrailTemplates() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		items := template.List(r.URL.Query().Get("lang"))
		if items == nil {
			// 内嵌数据不可解析时不能用 200 {"items":null} 假装「没有模板」。
			slog.Error("guardrail policy templates are unavailable")
			httpx.WriteError(w, http.StatusServiceUnavailable, "policy templates are unavailable")
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
	}
}

// handleInstantiateGuardrailTemplate 在单事务里批量创建模板定义。
// 写成功后同步 Reload 引擎快照，与护栏 CRUD 的口径一致。
func handleInstantiateGuardrailTemplate(store *model.Store, eng *guardrail.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req templateInstantiateRequest
		if err := decodeGuardrailWrite(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		result, err := template.Instantiate(r.Context(), store, r.PathValue("id"),
			req.Parameters, req.ModelID, req.NamePrefix)
		if err != nil {
			writeTemplateError(w, err)
			return
		}
		if !reloadGuardrails(w, r, eng) {
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"created": result.Created,
			"skipped": result.Skipped,
			// UI 提示：产出恒停用且无绑定；llm_enrichment 失败会整体回滚，不会留下空词表护栏。
			"note": "created guardrails are disabled and unbound; review and enable them individually; " +
				"llm_enrichment failure aborts the whole instantiation (rolled back)",
		})
	}
}

// writeTemplateError 把模板层的哨兵映射为管理面状态码：
// 未知模板 404、依赖不可用 503、参数/模型校验 400、llm_enrichment 失败 502、其余 500。
func writeTemplateError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, template.ErrUnknownTemplate):
		httpx.WriteError(w, http.StatusNotFound, err.Error())
	// 模板层用双 %w 同时包了 ErrInvalidParameter 与底层 ErrGuardrailUnavailable，
	// 可用性哨兵必须先判，否则 DB/依赖瞬时故障会被误归成 400。
	case errors.Is(err, guardrail.ErrGuardrailUnavailable):
		httpx.WriteError(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, template.ErrInvalidParameter), errors.Is(err, guardrail.ErrInvalidConfig):
		httpx.WriteError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, template.ErrEnrichment):
		httpx.WriteError(w, http.StatusBadGateway, err.Error())
	default:
		writeInternalError(w, err)
	}
}

// ---------------------------------------------------------------------------
// 运行记录
// ---------------------------------------------------------------------------

func handleGuardrailRuns(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 复用既有过滤解析：start/end 归一为半开 UTC 区间，page/page_size 按统一口径校验。
		f, err := queryparams.ParseRequestLogFilter(r)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		var guardrailID uint
		if s := strings.TrimSpace(r.URL.Query().Get("guardrail_id")); s != "" {
			n, err := strconv.ParseUint(s, 10, 64)
			if err != nil {
				httpx.WriteError(w, http.StatusBadRequest, "invalid guardrail_id")
				return
			}
			guardrailID = uint(n)
		}
		q := model.GuardrailRunQuery{
			RequestID:   strings.TrimSpace(r.URL.Query().Get("request_id")),
			GuardrailID: guardrailID,
			Action:      strings.TrimSpace(r.URL.Query().Get("action")),
			Page:        f.Page,
			PageSize:    f.PageSize,
		}
		if f.Start != nil {
			q.Start = *f.Start
		}
		if f.End != nil {
			q.End = *f.End
		}
		rows, total, err := store.ListGuardrailRuns(r.Context(), q)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		runs := make([]dto.GuardrailRunResponse, 0, len(rows))
		for i := range rows {
			runs = append(runs, dto.NewGuardrailRunResponse(&rows[i]))
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"runs": runs, "total": total, "page": f.Page, "page_size": f.PageSize,
		})
	}
}

func handleGuardrailRunDetail(store *model.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid guardrail run id")
			return
		}
		run, err := store.GetGuardrailRun(r.Context(), id)
		if err != nil {
			if model.IsNotFound(err) {
				httpx.WriteError(w, http.StatusNotFound, "guardrail run not found")
				return
			}
			writeInternalError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, dto.NewGuardrailRunResponse(run))
	}
}
