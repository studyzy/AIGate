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

package guardrail

// 本文件实现绑定解析与快照结构（设计 §绑定与解析、§6.4）。
//
// 一次请求的生效护栏由四个来源合并（顺序即执行顺序）：
//  1. scope=site 且 enabled 的绑定；
//  2. scope=model 且 target_id=Meta.ServiceModelID 的绑定（target 是 ai_model 的 down 行 id）；
//  3. scope=key 且 target_id=Meta.APIKeyID 的绑定；
//  4. 请求 body metadata.guardrails 点名的护栏（只启用，绝不关闭）。
// 同一护栏被多层绑定时只运行一次，绑定层级只影响审计来源；同层按护栏 ID 升序。
//
// 快照一经发布即只读：解析结果用值类型 bindingRef 承载，绝不在请求路径上写
// snapshotEntry 的字段，否则并发请求会踩同一个指针（-race 会直接报错）。

import (
	"encoding/json"
	"fmt"
	"sort"

	"aigate/internal/model"
)

// bindingLayer 是一次绑定的来源层级。数值即执行顺序，也决定同名去重时保留哪一层。
type bindingLayer int

const (
	layerSite  bindingLayer = iota // 站点级绑定
	layerModel                     // 模型级绑定（Meta.ServiceModelID，下游维度）
	layerKey                       // 密钥级绑定（Meta.APIKeyID）
	layerNamed                     // metadata.guardrails 点名启用
)

// String 返回层级的审计用名称（写运行记录 detail 与日志）。
func (l bindingLayer) String() string {
	switch l {
	case layerSite:
		return "site"
	case layerModel:
		return "model"
	case layerKey:
		return "key"
	case layerNamed:
		return "named"
	default:
		return "unknown"
	}
}

// bindingRef 是「某条护栏以某一层级生效」的只读引用。
// 用值类型而不是给 snapshotEntry 打层级标记，保证请求路径不改共享快照。
type bindingRef struct {
	entry *snapshotEntry
	layer bindingLayer
}

// snapshotEntry 是快照里的一条护栏：存储态（DB 行）与运行态（校验结论、有效流式模式）合并。
//
// 无论护栏是否启用都会建条目（byID/byName），因为管理面的测试接口要求
// 「enabled=false 也可测试」；只有启用的条目会进入分层列表参与请求期解析。
type snapshotEntry struct {
	id   uint
	name string
	kind string
	impl Kind

	enabled bool
	hooks   map[Event]struct{}
	config  json.RawMessage
	// action 是顶层动作（guardrails.action 列）。快照期从 DB 读入，请求期由
	// evaluate 填入 EvalInput.Action，避免共享快照与共享 EvalInput 被改写。
	action      string
	timeoutMS   int
	failureMode string // 归一化后的存储态：fail_closed / fail_open（空值与非法值按 fail_closed）
	failClosed  bool   // 失败时是否阻断

	streamMode string // DB 里的存储态（off/observe/buffer）
	// effectiveStreamMode 是快照期裁决后的运行态（§5.4：keyword/http + buffer 降级 observe）。
	effectiveStreamMode string
	downgradeReason     string

	invalid   bool
	lastError string

	// producesTokens 是「配置级」判据：该护栏类型实现 tokenizeCapable、配置里存在
	// tokenize 规则、且 event_hooks 含 pre_call（只有 pre_call 产生令牌）。
	// 快照加载期算一次，请求期只读。
	producesTokens bool
}

// allowsEvent 报告该护栏是否在给定阶段执行（event_hooks 决定）。
func (e *snapshotEntry) allowsEvent(ev Event) bool {
	_, ok := e.hooks[ev]
	return ok
}

// runtimeState 把内部条目折算成管理面可见的运行态（设计 §6.4）。
// 多实例部署下每个实例各自一份，是「本实例视角」而非全局事实。
func (e *snapshotEntry) runtimeState() RuntimeState {
	return RuntimeState{
		Invalid:             e.invalid,
		LastError:           e.lastError,
		EffectiveStreamMode: e.effectiveStreamMode,
		DowngradeReason:     e.downgradeReason,
	}
}

// snapshot 是引擎的只读配置快照：请求路径只做一次 atomic 读，无锁。
// Reload 整体替换而非原地修改，避免读写竞争。
type snapshot struct {
	site  []bindingRef
	model map[uint][]bindingRef
	key   map[uint][]bindingRef

	byName map[string]*snapshotEntry
	byID   map[uint]*snapshotEntry
	// runtime 是给管理面的运行态副本（与条目内容一致，读出时无需再持锁）。
	runtime map[uint]RuntimeState
}

// newSnapshot 创建空快照（Reload 时逐项填充）。
func newSnapshot() *snapshot {
	return &snapshot{
		model:   map[uint][]bindingRef{},
		key:     map[uint][]bindingRef{},
		byName:  map[string]*snapshotEntry{},
		byID:    map[uint]*snapshotEntry{},
		runtime: map[uint]RuntimeState{},
	}
}

// resolve 解析一次请求的生效护栏，按「站点 → 模型 → 密钥 → 点名」排序，同层按 ID 升序。
//
// metadata 只能点名启用：Meta.Guardrails 里出现不存在或未启用的名字一律返回
// ErrUnknownGuardrail（设计 §绑定与解析：未知名字返回 400）。Meta 里没有任何
// 「关闭护栏」的字段，请求方因此无法削弱站点策略。
func (s *snapshot) resolve(m Meta) ([]bindingRef, error) {
	out := make([]bindingRef, 0, len(s.site)+4)
	seen := make(map[uint]struct{}, len(s.site)+4)

	appendLayer := func(refs []bindingRef) {
		for _, ref := range refs {
			if _, dup := seen[ref.entry.id]; dup {
				continue // 同一护栏多层绑定只跑一次，保留最靠前的层级
			}
			seen[ref.entry.id] = struct{}{}
			out = append(out, ref)
		}
	}

	appendLayer(s.site)
	appendLayer(s.model[m.ServiceModelID])
	appendLayer(s.key[m.APIKeyID])

	// 点名层同样按护栏 ID 升序：X-AIGate-Guardrails 头要求 ID 升序（§5.6），
	// 且命名层参与 mask 串行时，客户端不能靠枚举顺序改变脱敏的先后。
	named := make([]bindingRef, 0, len(m.Guardrails))
	for _, name := range m.Guardrails {
		entry, ok := s.byName[name]
		if !ok || !entry.enabled {
			return nil, fmt.Errorf("%w: %q", ErrUnknownGuardrail, name)
		}
		named = append(named, bindingRef{entry: entry, layer: layerNamed})
	}
	sortRefsByID(named)
	appendLayer(named)
	return out, nil
}

// filterEvent 只保留在给定阶段执行、且不会被流式模式排除的护栏；保持传入顺序。
//
// 无效配置的条目要小心处理：若它的 event_hooks 完全无法解析（一个可用 hooks 都没有），
// 我们就无从判断它该在哪个阶段跑。此时**不按 hooks 过滤**，让它流到 firstInvalid
// 兜成 503——否则它会在过滤这一步被静默丢弃，请求被 fail-open 放行，
// 违反「不允许静默跳过」。若还能解析出部分合法 hooks，则仍按这些 hooks 过滤：
// 一条「只在 post_call 配的坏护栏」不该把 pre_call 流量也 503 掉。
func filterEvent(refs []bindingRef, ev Event, m Meta) []bindingRef {
	out := make([]bindingRef, 0, len(refs))
	for _, ref := range refs {
		entry := ref.entry
		unknownStage := entry.invalid && len(entry.hooks) == 0
		if !entry.allowsEvent(ev) && !unknownStage {
			continue
		}
		// stream_mode=off 的语义是「不扫描响应」（设计 §5.4 表格）；
		// 请求侧预检不受它影响，logging_only 也不归它管。
		if ev == EventPostCall && m.Stream && entry.effectiveStreamMode == streamModeOff {
			continue
		}
		out = append(out, ref)
	}
	return out
}

// firstInvalid 返回第一条配置无效的护栏（无则 nil）。
// 命中无效配置的请求整条按 guardrail_unavailable 处理，不允许静默跳过该护栏。
func firstInvalid(refs []bindingRef) *snapshotEntry {
	for _, ref := range refs {
		if ref.entry.invalid {
			return ref.entry
		}
	}
	return nil
}

// attachBindings 把启用且绑定的护栏挂到快照的分层列表上。
// 绑定行的 enabled=false 与护栏行的 enabled=false 都视为「不生效」。
func (s *snapshot) attachBindings(bindings []model.GuardrailBinding) {
	for _, b := range bindings {
		if !b.Enabled {
			continue
		}
		entry, ok := s.byID[b.GuardrailID]
		if !ok || !entry.enabled {
			continue
		}
		ref := bindingRef{entry: entry}
		switch b.Scope {
		case model.GuardrailScopeSite:
			ref.layer = layerSite
			s.site = append(s.site, ref)
		case model.GuardrailScopeModel:
			ref.layer = layerModel
			s.model[b.TargetID] = append(s.model[b.TargetID], ref)
		case model.GuardrailScopeKey:
			ref.layer = layerKey
			s.key[b.TargetID] = append(s.key[b.TargetID], ref)
		}
	}

	sortRefsByID(s.site)
	for target := range s.model {
		sortRefsByID(s.model[target])
	}
	for target := range s.key {
		sortRefsByID(s.key[target])
	}
}

// sortRefsByID 按护栏 ID 升序排序（同层执行顺序与响应头顺序的单一事实源）。
func sortRefsByID(refs []bindingRef) {
	sort.Slice(refs, func(i, j int) bool { return refs[i].entry.id < refs[j].entry.id })
}
