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

// 本文件实现护栏引擎：快照加载（含配置校验与流式模式裁决）、TTL 刷新、
// 请求期执行（mask 串行 / 其余并发）、结果聚合与运行记录投递。
//
// 并发模型（设计 §绑定与解析、§6.4）：
//   - 请求路径只做一次 atomic.Pointer 读，无锁；
//   - Reload 用 reloadMu 串行化，加载完成后整体替换快照；
//   - 同一请求内 mask 类护栏串行（后一个看到前一个已脱敏的文本），
//     其余并发且上限为 guardrailMaxConcurrency。
//
// 超时归属：`guardrail.timeout_ms` 是引擎施加的单条护栏预算（未配置时用 5s 兜底）。
// 设计 §6.3 说「kind 配置里自带的 timeout 优先」，那是各 Kind 自己的语义；引擎这层
// 只是可用性兜底——一条卡死的远程护栏不能拖垮整条请求（§安全要求 13）。

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"aigate/internal/model"
	"aigate/internal/piimask"
	"aigate/internal/tokenvault"
)

// tokenizeCapable 由可能产生可逆令牌的护栏类型实现（目前仅 keyword）。
// 快照加载期调用一次，结果缓存在 snapshotEntry.producesTokens 上。
type tokenizeCapable interface {
	HasTokenize(cfg json.RawMessage) bool
}

// 可逆令牌化的默认 TTL（滑动窗口）。session 作用域跨请求共享映射，request 作用域
// 只服务单次请求；护栏配置可覆盖 Put 时的取值。
const (
	defaultSessionTTL = 30 * time.Minute
	defaultRequestTTL = 5 * time.Minute
)

const (
	// GuardrailSnapshotTTL 是后台快照刷新周期，让多实例部署在 30 秒内收敛（§6.4）。
	GuardrailSnapshotTTL = 30 * time.Second
	// guardrailMaxConcurrency 是同一请求内非 mask 类护栏的并发上限（进程级常量）。
	guardrailMaxConcurrency = 8
	// defaultGuardrailTimeout 是 timeout_ms 未配置时的兜底超时（列默认值 5000）。
	defaultGuardrailTimeout = 5 * time.Second
	// guardrailDetailReasonMaxRunes 是 detail.reason 的字符上限（1 KiB）。
	// 远程护栏的 blocked_reason 可能回显远端 body（甚至会话原文），写入前必须截断
	// （设计 §安全要求 3：日志与运行记录都不得成为原文泄漏通道）。
	guardrailDetailReasonMaxRunes = 1024
)

// 护栏失败策略取值（设计 §失败策略优先级）。
const (
	failureModeFailOpen   = "fail_open"
	failureModeFailClosed = "fail_closed"
)

// 流式模式取值（设计 §5.4）。DB 存三个值，运行态可能被降级。
const (
	streamModeOff     = "off"
	streamModeObserve = "observe"
	streamModeBuffer  = "buffer"
)

// bufferAllowedKinds 是「可否 buffer」的类型白名单（设计 §能力矩阵、§5.4 裁决）。
//
// 判据刻意不用 Kind.SupportsMask()：http 类是否改写由远端响应决定，快照期无法静态判定，
// 但它可能经 structured_messages/texts 回写，所以与 keyword 一样不允许 buffer。
// 只有 llm_judge / decision_model 只可能 block/log，可以缓冲到流结束再决定放行或报错。
var bufferAllowedKinds = map[string]bool{
	"llm_judge":      true,
	"decision_model": true,
}

// RuntimeState 是某条护栏在本实例的运行时状态（设计 §6.4）。
// 它不是数据库字段：多实例部署下每个实例各自一份，是「本实例视角」而非全局事实。
type RuntimeState struct {
	// Invalid 表示最近一次快照加载时该护栏的配置校验失败（命中请求按 503 处理）。
	Invalid bool
	// LastError 是最近一次快照加载的校验错误，无则空。
	LastError string
	// EffectiveStreamMode 是快照期裁决后的实际流式模式（可能被降级，见 §5.4）。
	EffectiveStreamMode string
	// DowngradeReason 仅在发生降级时非空。
	DowngradeReason string
}

// runSink 是运行记录的去处（由 GuardrailRunWriter 实现）。
// nil 时引擎跳过写记录：管理面测试接口与单测不需要异步写入器。
type runSink interface {
	Submit(r model.GuardrailRun)
}

// Engine 是护栏执行引擎。
type Engine struct {
	store *model.Store
	deps  *Deps

	snapshot atomic.Pointer[snapshot] // 无锁读，写时整体替换
	reloadMu sync.Mutex

	// runs 是运行记录写入器；nil 表示不记录（管理面测试接口即如此）。
	runs runSink

	startOnce sync.Once
	// startErr 保存首次 Start 的结果。放在字段而不是 Do 闭包局部变量里：
	// 否则第二次 Start 会返回 nil，调用方会以为引擎起来了（实际既没有 TTL 刷新
	// 也没有运行记录写入器），是最难排查的一类「看起来在跑」故障。
	startErr error
	stopOnce sync.Once
	cancel   context.CancelFunc
	done     chan struct{}
}

// NewEngine 创建引擎；Start 之前 Before/After/Observe 视快照为空（不执行任何护栏）。
//
// 运行记录写入器在这里一并装配（任务 5）：Start 启动它、Stop 排空它，
// 调用方（main）无需再单独管理。需要关闭记录时用 setRunSink(nil)。
func NewEngine(store *model.Store) *Engine {
	return &Engine{
		store: store,
		deps:  &Deps{Store: store},
		runs:  NewGuardrailRunWriter(store),
		done:  make(chan struct{}),
	}
}

// setRunSink 装配运行记录写入器（nil 表示不记录）。
func (e *Engine) setRunSink(sink runSink) {
	e.runs = sink
}

// SetTokenVault 注入映射存储（main 在 Start 之前调用）；nil 时 tokenize 退化为不可逆 mask。
func (e *Engine) SetTokenVault(v tokenvault.Store) {
	// 与 Reload 共用同一把锁：refreshLoop 可能并发 Reload → load → Open(kind, e.deps)，
	// 直接写 e.deps.TokenVault 会构成 data race。
	e.reloadMu.Lock()
	e.deps.TokenVault = v
	e.reloadMu.Unlock()
}

// DetokenizerFor 为本次请求构造响应侧令牌还原器。
//
// 判据按作用域分两种：
//   - request 作用域（SessionID 为空）：producedTokens > 0 且至少一条生效护栏 producesTokens；
//   - session 作用域（SessionID 非空）：只要至少一条生效护栏 producesTokens 即取快照，
//     不要求本次请求产生过令牌——历史轮次的令牌可能被模型在本轮响应中复述。
//
// 生效护栏的解析复用 snapshot.resolve + filterEvent，与 pre_call 实际执行的集合一致。
// scope 取 SessionID 非空时的 session，否则 request(RequestID)；OwnerID 由 Meta.APIKeyID 格式化。
// Snapshot 失败时 slog.Warn 并返回降级还原器（把令牌串替换为 mask_tag），不阻断请求、
// 不把令牌串原样下发给客户端。
func (e *Engine) DetokenizerFor(ctx context.Context, m Meta, producedTokens int) *Detokenizer {
	if e == nil {
		return nil
	}
	// request 作用域没有历史令牌：本次没产生就没什么可还原的。
	if m.SessionID == "" && producedTokens <= 0 {
		return nil
	}
	snap := e.current()
	if snap == nil {
		return nil
	}
	refs, err := snap.resolve(m)
	if err != nil {
		return nil
	}
	refs = filterEvent(refs, EventPreCall, m)
	produces := false
	for _, ref := range refs {
		if ref.entry.producesTokens {
			produces = true
			break
		}
	}
	if !produces {
		return nil
	}
	vault := e.deps.TokenVault
	if vault == nil {
		return nil
	}
	owner := strconv.FormatUint(uint64(m.APIKeyID), 10)
	scope := tokenvault.Scope{Kind: tokenvault.ScopeSession, OwnerID: owner, ID: m.SessionID}
	if m.SessionID == "" {
		scope = tokenvault.Scope{Kind: tokenvault.ScopeRequest, OwnerID: owner, ID: m.RequestID}
	}
	if !scope.Valid() {
		return nil
	}
	// ttl=0：Snapshot 不续期。续期只由 Put 按护栏配置的 TTL 完成，避免这里用默认值
	// 覆盖 keyword 配置的 session_ttl / request_ttl（配置 24h 被缩成 30m、配置 1m 被延长）。
	tokens, err := vault.Snapshot(ctx, scope, 0)
	if err != nil {
		slog.Warn("tokenvault snapshot failed; degrading to mask",
			"error", err, "request_id", m.RequestID, "route", m.Route)
		return NewDegradedDetokenizer()
	}
	if len(tokens) == 0 {
		// 本次确实写了令牌却读不回映射：不能把令牌串原样下发，按降级处理。
		if producedTokens > 0 {
			slog.Warn("tokenvault snapshot is empty after producing tokens; degrading to mask",
				"request_id", m.RequestID, "route", m.Route, "produced_tokens", producedTokens)
			return NewDegradedDetokenizer()
		}
		return nil
	}
	det := NewDetokenizer(tokens)
	// 还原出的原文要登记进日志掩码收集器，否则多轮会话里由历史令牌还原出的原文
	// 会落进响应日志/回调。
	det.SetRecorder(piimask.RecorderFrom(ctx))
	return det
}

// Start 做首次加载并启动后台 TTL 刷新（重复调用为空操作）。
// 首次加载失败直接返回错误：启动期配置问题应暴露，而不是让引擎带着空快照静默运行。
func (e *Engine) Start(ctx context.Context) error {
	e.startOnce.Do(func() {
		if err := e.Reload(ctx); err != nil {
			e.startErr = err
			return
		}
		if w, ok := e.runs.(*GuardrailRunWriter); ok {
			w.Start()
		}
		refreshCtx, cancel := context.WithCancel(context.Background())
		e.cancel = cancel
		go e.refreshLoop(refreshCtx)
	})
	return e.startErr
}

// Stop 停止后台刷新并排空运行记录写入器；重复调用为空操作。
//
// 写入器排空超时的错误原样返回，由调用方只记日志、不阻断 shutdown 其余步骤
// （与 requestlog.Writer / event.Dispatcher 的口径一致）。
func (e *Engine) Stop(ctx context.Context) error {
	var stopErr error
	e.stopOnce.Do(func() {
		if e.cancel != nil {
			e.cancel()
			<-e.done
		}
		if w, ok := e.runs.(*GuardrailRunWriter); ok {
			stopErr = w.Stop(ctx)
		}
	})
	return stopErr
}

// Reload 重新加载快照并整体替换（管理面写入后同步调用；后台 TTL 也走这里）。
// reloadMu 串行化：并发 Reload 会互相覆盖，加载本身是「读全量 + 构造新快照」。
func (e *Engine) Reload(ctx context.Context) error {
	e.reloadMu.Lock()
	defer e.reloadMu.Unlock()

	snap, err := e.load(ctx)
	if err != nil {
		return err
	}
	e.snapshot.Store(snap)
	return nil
}

// refreshLoop 每 GuardrailSnapshotTTL 刷新一次；失败只记日志、保留旧快照
// （数据库是事实源，下一次刷新自愈）。
func (e *Engine) refreshLoop(ctx context.Context) {
	defer close(e.done)
	ticker := time.NewTicker(GuardrailSnapshotTTL)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := e.Reload(ctx); err != nil {
				slog.Warn("guardrail snapshot refresh failed, keeping previous snapshot", "error", err)
			}
		case <-ctx.Done():
			return
		}
	}
}

// current 返回当前快照；未加载时返回空快照（调用方无需判空）。
func (e *Engine) current() *snapshot {
	if snap := e.snapshot.Load(); snap != nil {
		return snap
	}
	return newSnapshot()
}

// RuntimeState 返回某条护栏在本实例的运行态；快照里没有该护栏时返回零值
// （管理面据此把「本实例未加载」与「加载且有错误」区分开）。
func (e *Engine) RuntimeState(id uint) RuntimeState {
	return e.current().runtime[id]
}

// Before 执行 pre_call 阶段的护栏（上游调用前，可 block/mask）。
// Meta.Event 未被调用方显式指定时按 pre_call 处理。
func (e *Engine) Before(ctx context.Context, s Surface, m Meta) (*Decision, error) {
	if m.Event == "" {
		m.Event = EventPreCall
	}
	return e.run(ctx, s, m, false)
}

// After 执行 post_call 阶段的护栏（上游返回后，可 block/mask）。
func (e *Engine) After(ctx context.Context, s Surface, m Meta) (*Decision, error) {
	if m.Event == "" {
		m.Event = EventPostCall
	}
	return e.run(ctx, s, m, false)
}

// Observe 在流式响应结束后对累积文本做 post_call / logging_only 判定。
//
// 流式写出层在 v1 固定 block_only（§5.4），原文本已经流向客户端，因此这里必须
// 把两个动作按写出层语义收敛（否则运行记录会与客户端实际收到内容不一致）：
//   - mask：裁决仍是 mask（不改成 flag），但丢弃改写、View 恒为 MaskedNone，
//     detail 里写 dropped_rewrite=true，供集成测试断言「改写被丢弃」；
//   - block：降级为 flag——内容已流出，拦不住，只能记录。
func (e *Engine) Observe(ctx context.Context, s Surface, m Meta) (*Decision, error) {
	if m.Event == "" {
		m.Event = EventPostCall
	}
	dec, err := e.run(ctx, s, m, true /* dropRewrite */)
	if dec != nil {
		dec.View = MaskedNone
		dec.MaskedTexts = nil
		dec.MaskedRows = nil
		if dec.Action == ActionBlock {
			dec.Action = ActionFlag
		}
	}
	return dec, err
}

// Test 用护栏当前配置试运行：不写 guardrail_runs、不发 webhook、不影响流量。
//
// 即使护栏 enabled=false 也可测试；也不按 event_hooks 过滤——管理面要能在保存前
// 试跑任意阶段。阶段取自 Meta.Event（缺省 pre_call），因为 llm_judge 对请求侧与
// 响应侧取文方式不同，测试面板必须能分别验证。
func (e *Engine) Test(ctx context.Context, id uint, texts []string, m Meta) (*Decision, error) {
	snap := e.current()
	entry, ok := snap.byID[id]
	if !ok {
		return nil, fmt.Errorf("%w: guardrail %d not loaded", ErrGuardrailUnavailable, id)
	}
	if entry.invalid {
		return nil, invalidGuardrailError(entry)
	}

	if m.Event == "" {
		m.Event = EventPreCall
	}
	in := &EvalInput{
		Texts:     append([]string(nil), texts...),
		Units:     make([]TextUnit, len(texts)),
		Event:     m.Event,
		Action:    entry.action,
		Route:     m.Route,
		RequestID: m.RequestID,
		SessionID: m.SessionID,
		OwnerID:   strconv.FormatUint(uint64(m.APIKeyID), 10),
		APIKeyID:  m.APIKeyID,
		UserID:    m.UserID,
		GroupID:   m.GroupID,
		Model:     m.Model,
		Stream:    m.Stream,
		InputType: inputTypeFor(m),
	}
	for i, text := range texts {
		in.Units[i] = TextUnit{Path: fmt.Sprintf("texts.%d", i), Text: text}
	}

	outcome := e.evaluate(ctx, entry, in, layerNamed, false /* submit */, false /* dropRewrite */)
	if outcome.hardFail {
		// 契约违约在测试接口上也应显式失败，否则管理员会以为配置能跑。
		return nil, fmt.Errorf("%w: guardrail %q: %s",
			ErrInvalidConfig, entry.name, outcome.result.Reason)
	}
	dec := &Decision{Results: []Result{outcome.result}, Action: outcome.result.Action}
	if outcome.decision != nil {
		dec.View = outcome.decision.View
		dec.MaskedTexts = outcome.decision.MaskedTexts
		dec.MaskedRows = outcome.decision.MaskedRows
		dec.ProducedTokens = outcome.decision.ProducedTokens
	}
	return dec, nil
}

// inputTypeOrDefault 归一化 Meta.InputType：非法值按调用阶段的口径兜底。
func inputTypeOrDefault(inputType string) string {
	if inputType == "response" {
		return "response"
	}
	return "request"
}

// inputTypeFor 按 Meta 决定输入侧别：显式给了就照用，否则按阶段推断
// （post_call 是响应侧，pre_call 是请求侧；logging_only 由调用方显式指定）。
func inputTypeFor(m Meta) string {
	if m.InputType != "" {
		return inputTypeOrDefault(m.InputType)
	}
	if m.Event == EventPostCall {
		return "response"
	}
	return "request"
}

// invalidGuardrailError 把「配置无效」折成 guardrail_unavailable（设计 §5.6：503）。
func invalidGuardrailError(entry *snapshotEntry) error {
	return fmt.Errorf("%w: guardrail %q: %s", ErrGuardrailUnavailable, entry.name, entry.lastError)
}

// run 是一次请求期执行的公共路径：解析生效护栏 → 校验 → 执行 → 聚合 → 写运行记录。
func (e *Engine) run(ctx context.Context, s Surface, m Meta, dropRewrite bool) (*Decision, error) {
	if s == nil {
		return nil, fmt.Errorf("%w: surface is nil", ErrInvalidConfig)
	}
	snap := e.current()
	refs, err := snap.resolve(m)
	if err != nil {
		return nil, err
	}
	refs = filterEvent(refs, m.Event, m)
	if len(refs) == 0 {
		return &Decision{Action: ActionAllow}, nil
	}
	// 命中无效配置的护栏：整条请求按 guardrail_unavailable 处理，绝不静默跳过。
	if bad := firstInvalid(refs); bad != nil {
		return nil, invalidGuardrailError(bad)
	}

	in := &EvalInput{
		Units:     s.Units(),
		Messages:  s.Messages(),
		Event:     m.Event,
		Route:     m.Route,
		RequestID: m.RequestID,
		SessionID: m.SessionID,
		OwnerID:   strconv.FormatUint(uint64(m.APIKeyID), 10),
		APIKeyID:  m.APIKeyID,
		UserID:    m.UserID,
		GroupID:   m.GroupID,
		Model:     m.Model,
		Stream:    m.Stream,
		InputType: inputTypeFor(m),
	}
	in.Texts = make([]string, len(in.Units))
	for i := range in.Units {
		in.Texts[i] = in.Units[i].Text
	}

	return e.evaluateAll(ctx, refs, in, dropRewrite)
}

// evalOutcome 是单条护栏的执行结果：Result 进 Decision，decision 携带改写通道。
//
// hardFail 标记「护栏实现违反契约」（改写长度不匹配、声称 mask 却无改写、未知动作、
// 返回 nil verdict）。这类失败是**实现缺陷**，必须硬失败 503，不受该护栏
// failure_mode 削弱——fail_open 只用于「护栏跑不动」（超时、上游故障），
// 不能用来放过一个语义上说不通的结果（设计 §内置护栏规格 4、§安全要求 5）。
type evalOutcome struct {
	result   Result
	decision *Decision
	hardFail bool
}

// maskChain 是一次请求里 mask 串行链的最终结果。
// texts 与 rows 各自独立：同一条护栏只改写其中一条通道，因此两者可能都有值，
// 由 aggregate 的「结构化胜出」规则挑一个回写，另一个丢弃并 Warn。
type maskChain struct {
	texts []string
	rows  []Message
}

// evaluateAll 先串行跑 mask 类护栏（后者看到前者已脱敏的文本），其余并发跑。
//
// 顺序与设计一致：mask 串行按「站点 → 模型 → 密钥 → 点名」、同层 ID 升序；
// 非 mask 并发上限 guardrailMaxConcurrency。Results 按 refs 顺序归位，顺序稳定可断言。
func (e *Engine) evaluateAll(ctx context.Context, refs []bindingRef, in *EvalInput, dropRewrite bool) (*Decision, error) {
	outcomes := make([]evalOutcome, len(refs))

	// mask 串行链：每轮的输入是上一轮的回写结果，**链尾**才是最终要回写给客户端的内容。
	// texts/units 与 messages 是两条独立推进的链（同一条护栏只改写其中一条），
	// 由 aggregate 的「结构化胜出」规则二选一，绝不在这里合并。
	//
	// 聚合取值必须用这里的链尾，不能在 aggregate 里从 outcomes 挑「第一条」——
	// 那会让后序护栏的脱敏被静默丢弃（站点 PII + 模型词表叠绑会漏脱敏）。
	texts, units := in.Texts, in.Units
	messages := in.Messages
	chain := maskChain{}
	for i, ref := range refs {
		if ref.entry.impl == nil || !ref.entry.impl.SupportsMask() {
			continue
		}
		round := *in
		round.Texts, round.Units, round.Messages = texts, units, messages
		outcomes[i] = e.evaluate(ctx, ref.entry, &round, ref.layer, true /* submit */, dropRewrite)
		if outcomes[i].result.Action != ActionMask || outcomes[i].decision == nil {
			continue
		}
		switch outcomes[i].decision.View {
		case MaskedUnits:
			texts = outcomes[i].decision.MaskedTexts
			units = maskedUnits(units, texts)
			chain.texts = texts
		case MaskedMessages:
			messages = outcomes[i].decision.MaskedRows
			chain.rows = messages
		}
	}

	// 非 mask 并发：每个护栏看到的都是同一份原文（它们不改写内容）。
	var wg sync.WaitGroup
	sem := make(chan struct{}, guardrailMaxConcurrency)
	for i, ref := range refs {
		if ref.entry.impl != nil && ref.entry.impl.SupportsMask() {
			continue
		}
		wg.Add(1)
		go func(i int, ref bindingRef) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			outcomes[i] = e.evaluate(ctx, ref.entry, in, ref.layer, true /* submit */, dropRewrite)
		}(i, ref)
	}
	wg.Wait()

	// 契约违约（实现缺陷）必须硬失败：不受 failure_mode 削弱，也不允许静默放行。
	// 两个例外都在「改写已经不可能生效」的路径上，此时阻断只会把可用性问题
	// 变成更大故障，因此只记录：
	//   - logging_only：审计事件，设计明令永不改变流量（§5.5）；
	//   - dropRewrite（流式 observe）：响应已经流完，拦不住任何内容（§5.4）。
	if !hardFailAllowed(in.Event, dropRewrite) {
		for _, o := range outcomes {
			if o.hardFail {
				return nil, fmt.Errorf("%w: guardrail %q: %s",
					ErrGuardrailUnavailable, o.result.GuardrailName, o.result.Reason)
			}
		}
	}
	return aggregate(refs, outcomes, chain, in), nil
}

// hardFailAllowed 报告契约违约在本次执行里是否可以只记录、不阻断请求。
func hardFailAllowed(ev Event, dropRewrite bool) bool {
	return ev == EventLoggingOnly || dropRewrite
}

// aggregate 汇总单条结果并裁决回写通道（设计 §核心类型「引擎聚合规则」）。
//
//  1. 任一 block → block；任一 error 且该护栏 fail_closed → error；
//     否则任一 mask → mask；否则任一 flag → flag；否则 allow。
//  2. 结构化（MaskedMessages）胜出时丢弃同批次的 MaskedTexts 并记 Warn：
//     两条视图不可同时回写。
//  3. logging_only 永不阻断：命中降级为 flag、失败也不升级为 error（§5.5）。
func aggregate(refs []bindingRef, outcomes []evalOutcome, chain maskChain, in *EvalInput) *Decision {
	dec := &Decision{Results: make([]Result, 0, len(outcomes))}
	failClosed := make(map[uint]bool, len(refs))
	for _, ref := range refs {
		failClosed[ref.entry.id] = ref.entry.failClosed
	}

	// 取值一律用串行链尾（chain）；这里只统计动作优先级与哪条通道胜出。
	// ProducedTokens 按 outcome 求和：同一次请求可能有多条 keyword 护栏各自令牌化。
	var sawBlock, sawError, sawMask, sawFlag bool
	totalProduced := 0
	for _, o := range outcomes {
		dec.Results = append(dec.Results, o.result)
		totalProduced += o.result.ProducedTokens
		switch o.result.Action {
		case ActionBlock:
			sawBlock = true
		case ActionError:
			// 契约违约（实现缺陷）不受 failure_mode 削弱，必须算作阻断。
			if o.hardFail || failClosed[o.result.GuardrailID] {
				sawError = true
			}
		case ActionMask:
			sawMask = true
		case ActionFlag:
			sawFlag = true
		}
	}

	switch {
	case sawBlock:
		dec.Action = ActionBlock
	case sawError:
		dec.Action = ActionError
	case sawMask:
		dec.Action = ActionMask
	case sawFlag:
		dec.Action = ActionFlag
	default:
		dec.Action = ActionAllow
	}

	// logging_only 是审计事件：永不改写、永不阻断，裁决只可能是 allow / flag。
	if in.Event == EventLoggingOnly {
		if dec.Action != ActionAllow {
			dec.Action = ActionFlag
		}
		return dec
	}

	dec.ProducedTokens = totalProduced

	switch {
	case len(chain.rows) > 0:
		dec.View = MaskedMessages
		dec.MaskedRows = chain.rows
		// 结构化胜出：同批次的 texts 链必须丢弃，两条视图不能同时回写。
		if len(chain.texts) > 0 {
			slog.Warn("guardrail produced masked texts alongside masked messages, dropping texts",
				"request_id", in.RequestID, "route", in.Route, "event", in.Event)
		}
	case len(chain.texts) > 0:
		dec.View = MaskedUnits
		dec.MaskedTexts = chain.texts
	}
	return dec
}

// evaluate 执行单条护栏并把失败折成 ActionError，绝不返回 error：
// 单条失败不该中断整批护栏，聚合阶段再按该护栏的 failure_mode 裁决。
func (e *Engine) evaluate(
	ctx context.Context,
	entry *snapshotEntry,
	in *EvalInput,
	layer bindingLayer,
	submit, dropRewrite bool,
) evalOutcome {
	started := time.Now()
	timeout := time.Duration(entry.timeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = defaultGuardrailTimeout
	}
	evalCtx, cancel := context.WithTimeout(ctx, timeout)
	// 顶层 action 按条目判定：非 mask 类护栏并发共享同一个 in，绝不能原地改写它，
	// 否则不同护栏会互相串值且在 -race 下踩数据竞争。用浅拷贝逐条填入。
	evalIn := *in
	evalIn.Action = entry.action
	verdict, err := entry.impl.Evaluate(evalCtx, &evalIn, entry.config)
	// 必须在 cancel 之前取 ctx 的终止原因：cancel() 会把 Err 改写成 Canceled，
	// 之后就无法区分「超时」与「调用方取消」。
	ctxErr := evalCtx.Err()
	cancel()
	latencyMS := int(time.Since(started).Milliseconds())

	action := ActionError
	reason := ""
	errType := ""
	var score *float64
	var categories []string
	var detail map[string]any
	var decision *Decision

	hardFail := false
	switch {
	case err != nil:
		// 超时与取消归到独立类型，便于运维区分「上游慢」与「配置错」。
		// 运行期失败由该护栏的 failure_mode 裁决（fail_open 可放行）。
		errType = "evaluate_error"
		if ctxErr == context.DeadlineExceeded {
			errType = "timeout"
		} else if ctxErr != nil {
			errType = "canceled"
		}
		reason = err.Error()
		slog.Error("guardrail evaluate failed",
			"guardrail", entry.name, "kind", entry.kind, "stage", in.Event,
			"input_type", in.InputType, "stream", in.Stream,
			"request_id", in.RequestID, "model", in.Model, "error_type", errType, "error", err)
	case verdict == nil:
		// 返回 nil verdict 是实现缺陷，不是运行期故障 → 硬失败。
		hardFail = true
		errType = "nil_verdict"
		reason = "guardrail returned a nil verdict"
		slog.Error("guardrail returned nil verdict",
			"guardrail", entry.name, "kind", entry.kind, "stage", in.Event,
			"request_id", in.RequestID, "model", in.Model)
	default:
		action, err = normalizeVerdict(entry, in, verdict)
		if err != nil {
			hardFail = true
			errType, reason = "invalid_verdict", err.Error()
			slog.Error("guardrail returned an unusable verdict",
				"guardrail", entry.name, "kind", entry.kind, "stage", in.Event,
				"request_id", in.RequestID, "model", in.Model, "error", err)
		} else {
			reason = verdict.Reason
			score = verdict.Score
			categories = verdict.Categories
			detail = verdict.Detail
			decision = verdictToDecision(action, verdict)
		}
	}

	// logging_only 永不改写内容：block/mask 一律按 flag 记录并丢弃改写（§5.5）。
	if in.Event == EventLoggingOnly && action != ActionAllow && action != ActionError {
		action = ActionFlag
		decision = nil
	}
	// 流式 observe 的写出层语义（§5.4）：block 拦不住已流出的内容，降级为 flag；
	// mask 的裁决保留，只丢弃改写（在 run/Observe 层置 View=MaskedNone）。
	if dropRewrite && action == ActionBlock {
		action = ActionFlag
		decision = nil
	}
	// ProducedTokens 必须与「真正会装还原器」的路径一致：logging_only 与流式 observe
	// 上护栏可能已经跑过 Evaluate，若不清零，数据面会为一个不存在的还原器去取快照。
	producedTokens := 0
	if decision != nil {
		producedTokens = decision.ProducedTokens
	}
	if in.Event == EventLoggingOnly || dropRewrite {
		producedTokens = 0
		if decision != nil {
			decision.ProducedTokens = 0
		}
	}

	result := Result{
		GuardrailID:    entry.id,
		GuardrailName:  entry.name,
		Kind:           entry.kind,
		Event:          in.Event,
		Action:         action,
		Reason:         reason,
		Categories:     categories,
		Score:          score,
		LatencyMS:      latencyMS,
		ProducedTokens: producedTokens,
	}
	e.logOutcome(entry, in, result)

	if submit {
		payload := buildDetail(in, entry, layer, result, detail, errType, dropRewrite)
		e.submitRun(entry, in, result, payload)
	}
	// 流式观察下 mask 改写被丢弃：告警一次并让 detail 可断言（§可观测性与事件）。
	if dropRewrite && action == ActionMask {
		slog.Warn("guardrail mask rewrite dropped in streaming observe mode",
			"guardrail", entry.name, "kind", entry.kind, "stage", in.Event,
			"request_id", in.RequestID, "model", in.Model, "dropped_rewrite", true)
	}
	return evalOutcome{result: result, decision: decision, hardFail: hardFail}
}

// normalizeVerdict 把 Verdict 折成聚合用的 Action，并校验改写通道的自洽性。
// 返回错误表示护栏实现违反契约，按该护栏失败处理（设计 §核心类型 聚合规则 3）。
func normalizeVerdict(entry *snapshotEntry, in *EvalInput, v *Verdict) (Action, error) {
	switch v.Action {
	case ActionAllow, ActionFlag, ActionBlock:
		return v.Action, nil
	case ActionError:
		return ActionError, nil
	case ActionMask:
		// 结构化视图优先：MaskedMessages 非空即胜出（同批聚合规则 1 的口径）。
		if len(v.MaskedMessages) > 0 {
			if len(v.MaskedMessages) != len(in.Messages) {
				return ActionError, fmt.Errorf(
					"%w: guardrail %q returned %d masked messages for %d input messages",
					ErrInvalidConfig, entry.name, len(v.MaskedMessages), len(in.Messages))
			}
			return ActionMask, nil
		}
		if len(v.MaskedTexts) > 0 {
			if len(v.MaskedTexts) != len(in.Texts) {
				return ActionError, fmt.Errorf(
					"%w: guardrail %q returned %d masked texts for %d input texts",
					ErrInvalidConfig, entry.name, len(v.MaskedTexts), len(in.Texts))
			}
			return ActionMask, nil
		}
		// 声称 mask 却没有任何改写内容：按失败处理，不静默降级为 flag。
		return ActionError, fmt.Errorf(
			"%w: guardrail %q returned action=mask without any masked content",
			ErrInvalidConfig, entry.name)
	default:
		return ActionError, fmt.Errorf(
			"%w: guardrail %q returned unknown action %q", ErrInvalidConfig, entry.name, v.Action)
	}
}

// verdictToDecision 把单条 mask 裁决转成带回写通道的 Decision（allow/flag/block 无改写）。
func verdictToDecision(action Action, v *Verdict) *Decision {
	if action != ActionMask {
		return nil
	}
	if len(v.MaskedMessages) > 0 {
		return &Decision{Action: ActionMask, View: MaskedMessages, MaskedRows: v.MaskedMessages, ProducedTokens: v.ProducedTokens}
	}
	return &Decision{Action: ActionMask, View: MaskedUnits, MaskedTexts: v.MaskedTexts, ProducedTokens: v.ProducedTokens}
}

// logOutcome 按设计 §可观测性与事件 打结构化日志：
// 命中 block 用 Warn，护栏失败用 Error，mask/flag 用 Info，放行用 Debug。
func (e *Engine) logOutcome(entry *snapshotEntry, in *EvalInput, r Result) {
	attrs := []any{
		"guardrail", entry.name, "kind", entry.kind, "stage", in.Event,
		"action", r.Action, "latency_ms", r.LatencyMS,
		"request_id", in.RequestID, "model", in.Model,
		"input_type", in.InputType, "stream", in.Stream,
	}
	switch r.Action {
	case ActionBlock:
		slog.Warn("guardrail blocked content", attrs...)
	case ActionError:
		// 失败已在 evaluate 里按 Error 记录，这里只留 Debug 避免重复告警。
		slog.Debug("guardrail failed", attrs...)
	case ActionAllow:
		slog.Debug("guardrail allowed content", attrs...)
	default:
		slog.Info("guardrail flagged content", attrs...)
	}
}

// buildDetail 组装 guardrail_runs.detail：只存规则名、分类、分数、耗时、错误类型，
// 绝不存原文或脱敏前的值。input_type 与 stream 是必须项——表里没有这两列，
// 而同一个 request_id 会同时产生请求侧/响应侧、流式/非流式的多行记录。
func buildDetail(
	in *EvalInput,
	entry *snapshotEntry,
	layer bindingLayer,
	r Result,
	extra map[string]any,
	errType string,
	dropRewrite bool,
) string {
	detail := make(map[string]any, len(extra)+8)
	// Kind 自带的细节（规则名、preset 名等）先落，引擎字段随后覆盖，避免实现污染契约字段。
	for k, v := range extra {
		detail[k] = v
	}
	detail["input_type"] = in.InputType
	detail["stream"] = in.Stream
	detail["latency_ms"] = r.LatencyMS
	detail["binding"] = layer.String()
	if r.Reason != "" {
		// 不可信外部文本：截断后再入库（见 guardrailDetailReasonMaxRunes）。
		detail["reason"] = truncateRunes(r.Reason, guardrailDetailReasonMaxRunes)
	}
	if len(r.Categories) > 0 {
		detail["categories"] = r.Categories
	}
	if r.Score != nil {
		detail["score"] = *r.Score
	}
	if errType != "" {
		detail["error_type"] = errType
	}
	if dropRewrite && r.Action == ActionMask {
		detail["dropped_rewrite"] = true
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		// map[string]any 里出现不可序列化值属实现缺陷：退化成只含必然可序列化字段的 detail。
		slog.Error("encode guardrail run detail failed",
			"guardrail", entry.name, "kind", entry.kind, "request_id", in.RequestID, "error", err)
		fallback, _ := json.Marshal(map[string]any{
			"input_type": in.InputType,
			"stream":     in.Stream,
			"latency_ms": r.LatencyMS,
			"error_type": "detail_encode_failed",
		})
		return string(fallback)
	}
	return string(raw)
}

// submitRun 把一条执行结果投给写入器；写入器缺失时跳过（管理面测试接口即如此）。
// CreatedAt 不在这里打戳：写入器在 Submit 时统一打戳，否则一批刷写会共享同一时间戳。
func (e *Engine) submitRun(entry *snapshotEntry, in *EvalInput, r Result, detail string) {
	if e.runs == nil {
		return
	}
	e.runs.Submit(model.GuardrailRun{
		RequestID:     in.RequestID,
		APIKeyID:      in.APIKeyID,
		UserID:        in.UserID,
		GroupID:       in.GroupID,
		Model:         in.Model,
		GuardrailID:   entry.id,
		GuardrailName: entry.name,
		Kind:          entry.kind,
		Stage:         string(in.Event),
		Action:        string(r.Action),
		LatencyMS:     r.LatencyMS,
		Score:         r.Score,
		Detail:        detail,
	})
}

// truncateRunes 按字符（而非字节）截断字符串，避免把多字节 UTF-8 切成乱码。
func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit])
}

// maskedUnits 用脱敏后的文本重建 units 视图（保留 Path/Role，只换 Text）。
func maskedUnits(units []TextUnit, masked []string) []TextUnit {
	if len(units) != len(masked) {
		return units
	}
	out := make([]TextUnit, len(units))
	copy(out, units)
	for i := range out {
		out[i].Text = masked[i]
	}
	return out
}

// load 读取全部护栏与绑定并构造新快照（设计 §6.4）。
//
// 每条护栏都建条目（含 enabled=false 的），因为管理面测试接口要求「停用也可测试」；
// 只有启用且有启用绑定的条目会被挂到分层列表上参与请求期解析。
func (e *Engine) load(ctx context.Context) (*snapshot, error) {
	rows, err := e.store.ListGuardrails(ctx)
	if err != nil {
		return nil, err
	}
	bindings, err := e.store.ListAllGuardrailBindings(ctx)
	if err != nil {
		return nil, err
	}

	snap := newSnapshot()
	for i := range rows {
		entry := e.buildEntry(&rows[i])
		snap.byID[entry.id] = entry
		snap.byName[entry.name] = entry
		snap.runtime[entry.id] = entry.runtimeState()
		if entry.downgradeReason != "" {
			slog.Warn("guardrail stream mode degraded",
				"guardrail", entry.name, "kind", entry.kind,
				"stored_stream_mode", entry.streamMode,
				"effective_stream_mode", entry.effectiveStreamMode,
				"reason", entry.downgradeReason)
		}
	}
	snap.attachBindings(bindings)
	return snap, nil
}

// buildEntry 把一行 guardrails 折成快照条目：解析事件、校验配置、裁决有效流式模式。
//
// 校验失败（未注册类型、配置非法、failure_mode 空或非法、event_hooks 非法）时
// 条目仍然保留并标记 invalid：命中它的请求按 guardrail_unavailable 处理，
// 不允许静默跳过（设计 §6.4、§安全要求 5）。
func (e *Engine) buildEntry(g *model.Guardrail) *snapshotEntry {
	entry := &snapshotEntry{
		id:         g.ID,
		name:       g.Name,
		kind:       g.Kind,
		enabled:    g.Enabled,
		config:     json.RawMessage(g.Config),
		action:     strings.TrimSpace(g.Action),
		timeoutMS:  g.TimeoutMS,
		streamMode: strings.TrimSpace(g.StreamMode),
	}

	// failure_mode：空串与非法值一律按 fail_closed 处理并判为无效配置。
	// Task 1 的数据层刻意不给列默认值，漏填时落的是空串——静默 fail-open 会让
	// 护栏抖动变成安全缺口，因此这里显式收紧。
	switch strings.TrimSpace(g.FailureMode) {
	case failureModeFailOpen:
		entry.failureMode = failureModeFailOpen
	case failureModeFailClosed:
		entry.failureMode = failureModeFailClosed
		entry.failClosed = true
	default:
		entry.failureMode = failureModeFailClosed
		entry.failClosed = true
		entry.invalid = true
		entry.lastError = fmt.Sprintf("invalid failure_mode %q, treated as fail_closed", g.FailureMode)
	}

	hooks, eventErr := parseEventHooks(g.EventHooks)
	entry.hooks = hooks
	entry.effectiveStreamMode, entry.downgradeReason = effectiveStreamMode(entry.streamMode, g.Kind)

	impl, err := Open(g.Kind, e.deps)
	switch {
	case err != nil:
		entry.invalid = true
		entry.lastError = err.Error()
		return entry
	case !json.Valid(entry.config):
		entry.invalid = true
		entry.lastError = "config is not valid JSON"
		return entry
	}
	entry.impl = impl
	if err := impl.Validate(entry.config); err != nil {
		entry.invalid = true
		entry.lastError = err.Error()
	}
	if eventErr != "" && entry.lastError == "" {
		entry.invalid = true
		entry.lastError = eventErr
	}
	// producesTokens 是配置级必要条件：实现 tokenizeCapable、配置含 tokenize 规则、
	// 且 event_hooks 含 pre_call（只有 pre_call 产生令牌）。无效配置不置位。
	if !entry.invalid {
		if tc, ok := impl.(tokenizeCapable); ok && entry.allowsEvent(EventPreCall) && tc.HasTokenize(entry.config) {
			entry.producesTokens = true
		}
	}
	return entry
}

// parseEventHooks 解析 event_hooks（JSON 字符串数组），并拒绝空列表与未知事件：
// 空列表意味着这条护栏永远不执行，属静默失效，必须暴露成配置错误。
func parseEventHooks(raw string) (map[Event]struct{}, string) {
	var names []string
	if err := json.Unmarshal([]byte(raw), &names); err != nil {
		return nil, fmt.Sprintf("event_hooks is not a valid JSON array of events: %v", err)
	}
	if len(names) == 0 {
		return nil, "event_hooks is empty"
	}
	hooks := make(map[Event]struct{}, len(names))
	for _, name := range names {
		ev := Event(name)
		switch ev {
		case EventPreCall, EventPostCall, EventLoggingOnly:
			hooks[ev] = struct{}{}
		default:
			// 保留已解析出的合法 hooks：不认识的是这一个取值，不是整条配置。
			// 全部非法时 hooks 为空，filterEvent 会用「阶段未知」的宽松规则兜住。
			return hooks, fmt.Sprintf("event_hooks contains unsupported event %q", name)
		}
	}
	return hooks, ""
}

// effectiveStreamMode 按设计 §5.4 的类型白名单裁决运行态流式模式：
// keyword / http 会改写响应内容，与 buffer 互斥（buffered replay 只能放行原始
// chunks，会泄漏未脱敏内容），因此降级为 observe 并记录原因。DB 里的值保持不动。
func effectiveStreamMode(stored, kind string) (string, string) {
	switch stored {
	case "":
		return streamModeObserve, ""
	case streamModeOff, streamModeObserve:
		return stored, ""
	case streamModeBuffer:
		if bufferAllowedKinds[kind] {
			return streamModeBuffer, ""
		}
		return streamModeObserve, fmt.Sprintf(
			"kind %q may rewrite response content, buffer degraded to observe", kind)
	default:
		return streamModeObserve, fmt.Sprintf(
			"unknown stream_mode %q, degraded to observe", stored)
	}
}
