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

// 白盒单测：引擎的绑定解析、快照加载裁决、mask 串行/其余并发、聚合优先级、
// 运行记录内容。这些都无法只用导出接口断言（快照结构、并发计数、队列行为），
// 因此放在同包。
//
// 夹具复用 guardrail_internal_test.go 里的 contractSurface（不重建同名类型）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aigate/internal/model"
)

// ---------------------------------------------------------------------------
// 夹具
// ---------------------------------------------------------------------------

// newEngineTestStore 建一个临时 SQLite 库并完成建表。
func newEngineTestStore(t *testing.T) *model.Store {
	t.Helper()
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "engine.db"))
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		_ = store.Close()
		t.Fatalf("automigrate: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// engineTestKind 是引擎测试用的可编程 Kind。
//
// evaluate 在调用时执行（拿得到 EvalInput），evalCount 记录调用次数，
// 便于断言「同一护栏多层绑定只跑一次」「并发上限」。
type engineTestKind struct {
	name string
	mask bool

	mu    sync.Mutex
	seen  []*EvalInput // 每次 Evaluate 收到的输入快照
	evalN atomic.Int32

	// evaluate 为 nil 时按 defAction 返回。
	evaluate func(in *EvalInput) (*Verdict, error)
	// validateErr 非空时 Validate 失败（用于快照加载期校验失败用例）。
	validateErr error
}

func (k *engineTestKind) Name() string { return k.name }
func (k *engineTestKind) Validate(json.RawMessage) error {
	return k.validateErr
}
func (k *engineTestKind) SupportsMask() bool { return k.mask }

func (k *engineTestKind) Evaluate(_ context.Context, in *EvalInput, _ json.RawMessage) (*Verdict, error) {
	k.evalN.Add(1)
	clone := &EvalInput{
		Texts:     append([]string(nil), in.Texts...),
		Units:     append([]TextUnit(nil), in.Units...),
		Messages:  append([]Message(nil), in.Messages...),
		Event:     in.Event,
		Action:    in.Action,
		Route:     in.Route,
		RequestID: in.RequestID,
		Model:     in.Model,
		Stream:    in.Stream,
		InputType: in.InputType,
	}
	k.mu.Lock()
	k.seen = append(k.seen, clone)
	k.mu.Unlock()

	if k.evaluate != nil {
		return k.evaluate(in)
	}
	return &Verdict{Action: ActionAllow}, nil
}

// lastSeen 返回最近一次 Evaluate 收到的输入（无则 nil）。
func (k *engineTestKind) lastSeen() *EvalInput {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.seen) == 0 {
		return nil
	}
	return k.seen[len(k.seen)-1]
}

// registerEngineKind 注册一个测试类型名。
func registerEngineKind(t *testing.T, k *engineTestKind, kind string) *engineTestKind {
	t.Helper()
	if kind == "" {
		kind = k.name
	}
	Register(kind, func(*Deps) Kind { return k })
	return k
}

// seedGuardrail 入库一条启用护栏并返回其 ID。
func seedGuardrail(t *testing.T, store *model.Store, g model.Guardrail) uint {
	t.Helper()
	if g.EventHooks == "" {
		g.EventHooks = `["pre_call","post_call","logging_only"]`
	}
	if g.Action == "" {
		g.Action = "block"
	}
	if g.FailureMode == "" {
		g.FailureMode = failureModeFailClosed
	}
	if g.StreamMode == "" {
		g.StreamMode = streamModeObserve
	}
	if g.TimeoutMS == 0 {
		g.TimeoutMS = 5000
	}
	if g.Config == "" {
		g.Config = `{}`
	}
	row := g
	if err := store.CreateGuardrail(context.Background(), &row); err != nil {
		t.Fatalf("create guardrail %q: %v", g.Name, err)
	}
	return row.ID
}

// bindGuardrail 用 ReplaceGuardrailBindings 写入一条绑定。
func bindGuardrail(t *testing.T, store *model.Store, guardrailID uint, scope string, targetID uint) {
	t.Helper()
	err := store.ReplaceGuardrailBindings(context.Background(), guardrailID, []model.GuardrailBinding{
		{Scope: scope, TargetID: targetID, Enabled: true},
	})
	if err != nil {
		t.Fatalf("bind guardrail %d (%s/%d): %v", guardrailID, scope, targetID, err)
	}
}

// newLoadedEngine 构造引擎并加载快照（不启动 TTL 后台循环，测试自己控制时机）。
func newLoadedEngine(t *testing.T, store *model.Store) *Engine {
	t.Helper()
	e := NewEngine(store)
	if err := e.Reload(context.Background()); err != nil {
		t.Fatalf("reload: %v", err)
	}
	return e
}

// testSurface 构造一个带 units 与 messages 的 Surface。
func testSurface(texts ...string) *contractSurface {
	units := make([]TextUnit, len(texts))
	msgs := make([]Message, len(texts))
	for i, text := range texts {
		units[i] = TextUnit{Path: fmt.Sprintf("messages.%d.content", i), Text: text, Role: "user"}
		msgs[i] = Message{Role: "user", Content: text}
	}
	return &contractSurface{route: "chat.completions", units: units, messages: msgs}
}

// testModelID / testKeyID 是 testMeta 使用的固定目标 ID。
// 绑定行有外键式校验（Store 会查目标是否存在），因此测试必须先建出这两行。
const (
	testModelID = 100
	testKeyID   = 200
)

// testMeta 是 pre_call 阶段的默认 Meta。
func testMeta() Meta {
	return Meta{
		RequestID: "req-1",
		Route:     "chat.completions",
		Event:     EventPreCall,
		InputType: "request",
		Model:     "gpt-4o",
		AIModelID: testModelID,
		APIKeyID:  testKeyID,
	}
}

// ensureBindingTargets 建出模型/密钥绑定的目标行（已存在时直接返回）。
// 返回的 ID 与 testMeta 的 AIModelID/APIKeyID 一致，便于断言。
func ensureBindingTargets(t *testing.T, store *model.Store) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.GetAIModel(ctx, testModelID); err != nil {
		m := &model.AIModel{
			ID: testModelID, Provider: "test", ModelID: "gpt-4o", ModelName: "gpt-4o",
			URL: "https://upstream.test/v1", APIKey: "k", ModelType: model.ModelTypeOpenAI,
			QuotaDay: -1, Enabled: true, CustomHTTPHeaders: "{}", CompatOptions: "{}",
		}
		if err := store.CreateAIModel(ctx, m); err != nil {
			t.Fatalf("create binding target model: %v", err)
		}
	}
	if _, err := store.GetAPIKeyByID(ctx, testKeyID); err != nil {
		k := &model.APIKey{
			ID: testKeyID, Name: "binding-target",
			ProxyTokenHash: "hash-" + fmt.Sprint(testKeyID), ProxyTokenPrefix: "sk-test",
			Enabled: true,
		}
		if err := store.CreateAPIKey(ctx, k, nil); err != nil {
			t.Fatalf("create binding target key: %v", err)
		}
	}
}

// bindModel / bindKey 建目标行后写一条模型级 / 密钥级绑定。
func bindModel(t *testing.T, store *model.Store, guardrailID uint) {
	t.Helper()
	ensureBindingTargets(t, store)
	bindGuardrail(t, store, guardrailID, model.GuardrailScopeModel, testModelID)
}

func bindKey(t *testing.T, store *model.Store, guardrailID uint) {
	t.Helper()
	ensureBindingTargets(t, store)
	bindGuardrail(t, store, guardrailID, model.GuardrailScopeKey, testKeyID)
}

// ---------------------------------------------------------------------------
// 绑定解析
// ---------------------------------------------------------------------------

// TestResolveBindings 覆盖四来源合并与顺序：站点 → 模型 → 密钥 → metadata 点名，
// 同层按护栏 ID 升序；同一护栏多层绑定只运行一次。
func TestResolveBindings(t *testing.T) {
	store := newEngineTestStore(t)
	ctx := context.Background()

	// 同层两条（站点），验证按 ID 升序而非入库/绑定顺序。
	siteFirst := registerEngineKind(t, &engineTestKind{name: "site_first_probe"}, "")
	seedGuardrail(t, store, model.Guardrail{Name: "site-a", Kind: siteFirst.name, Enabled: true})
	siteSecond := registerEngineKind(t, &engineTestKind{name: "site_second_probe"}, "")
	seedGuardrail(t, store, model.Guardrail{Name: "site-b", Kind: siteSecond.name, Enabled: true})
	modelKind := registerEngineKind(t, &engineTestKind{name: "model_probe"}, "")
	seedGuardrail(t, store, model.Guardrail{Name: "model-g", Kind: modelKind.name, Enabled: true})
	keyKind := registerEngineKind(t, &engineTestKind{name: "key_probe"}, "")
	seedGuardrail(t, store, model.Guardrail{Name: "key-g", Kind: keyKind.name, Enabled: true})
	namedKind := registerEngineKind(t, &engineTestKind{name: "named_probe"}, "")
	seedGuardrail(t, store, model.Guardrail{Name: "named-g", Kind: namedKind.name, Enabled: true})

	rows, err := store.ListGuardrails(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	byName := map[string]uint{}
	for _, row := range rows {
		byName[row.Name] = row.ID
	}
	// 故意逆序绑定，验证最终顺序由护栏 ID 决定。
	bindGuardrail(t, store, byName["site-b"], model.GuardrailScopeSite, 0)
	bindGuardrail(t, store, byName["site-a"], model.GuardrailScopeSite, 0)
	bindModel(t, store, byName["model-g"])
	bindKey(t, store, byName["key-g"])

	e := newLoadedEngine(t, store)
	m := testMeta()
	m.Guardrails = []string{"named-g"}

	snap := e.current()
	refs, err := snap.resolve(m)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}

	want := []string{"site-a", "site-b", "model-g", "key-g", "named-g"}
	if len(refs) != len(want) {
		t.Fatalf("resolve() 得到 %d 条护栏，want %d: %+v", len(refs), len(want), refs)
	}
	for i, name := range want {
		if refs[i].entry.name != name {
			t.Errorf("第 %d 条 = %q, want %q（顺序应为 站点→模型→密钥→点名、同层 ID 升序）",
				i, refs[i].entry.name, name)
		}
	}
	wantLayers := []bindingLayer{layerSite, layerSite, layerModel, layerKey, layerNamed}
	for i, layer := range wantLayers {
		if refs[i].layer != layer {
			t.Errorf("第 %d 条层级 = %s, want %s", i, refs[i].layer, layer)
		}
	}
}

// TestResolveBindingsDedupAcrossLayers 钉住「同一护栏多层绑定只跑一次」且保留最靠前层级。
func TestResolveBindingsDedupAcrossLayers(t *testing.T) {
	store := newEngineTestStore(t)
	ctx := context.Background()

	k := registerEngineKind(t, &engineTestKind{name: "dedup_probe"}, "")
	id := seedGuardrail(t, store, model.Guardrail{Name: "dedup-g", Kind: k.name, Enabled: true})
	// 同一护栏同时站点、模型、密钥三层绑定 + 点名。
	ensureBindingTargets(t, store)
	if err := store.ReplaceGuardrailBindings(ctx, id, []model.GuardrailBinding{
		{Scope: model.GuardrailScopeSite, TargetID: 0, Enabled: true},
		{Scope: model.GuardrailScopeModel, TargetID: testModelID, Enabled: true},
		{Scope: model.GuardrailScopeKey, TargetID: testKeyID, Enabled: true},
	}); err != nil {
		t.Fatalf("bind: %v", err)
	}

	e := newLoadedEngine(t, store)
	m := testMeta()
	m.Guardrails = []string{"dedup-g"}

	refs, err := e.current().resolve(m)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(refs) != 1 {
		t.Fatalf("同一护栏多层绑定应只解析出 1 条，实得 %d: %+v", len(refs), refs)
	}
	if refs[0].layer != layerSite {
		t.Errorf("去重后应保留最靠前层级 site，实得 %s", refs[0].layer)
	}

	dec, err := e.Before(ctx, testSurface("hello"), m)
	if err != nil {
		t.Fatalf("Before: %v", err)
	}
	if got := k.evalN.Load(); got != 1 {
		t.Errorf("Evaluate 调用次数 = %d, want 1（多层绑定只跑一次）", got)
	}
	if len(dec.Results) != 1 {
		t.Errorf("Decision.Results 长度 = %d, want 1", len(dec.Results))
	}
}

// TestResolveBindingsDisabledSkipped 钉住绑定行与护栏行的 enabled 都生效。
func TestResolveBindingsDisabledSkipped(t *testing.T) {
	store := newEngineTestStore(t)
	ctx := context.Background()

	k := registerEngineKind(t, &engineTestKind{name: "disabled_bind_probe"}, "")
	id := seedGuardrail(t, store, model.Guardrail{Name: "disabled-bind", Kind: k.name, Enabled: true})
	// 绑定行 enabled=false。
	if err := store.ReplaceGuardrailBindings(ctx, id, []model.GuardrailBinding{
		{Scope: model.GuardrailScopeSite, TargetID: 0, Enabled: false},
	}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	e := newLoadedEngine(t, store)
	refs, err := e.current().resolve(testMeta())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(refs) != 0 {
		t.Errorf("停用的绑定不应生效，实得 %d 条", len(refs))
	}
}

// TestMetadataCannotDisable 钉住「metadata 只能点名启用，不能关闭」：
// 即使 Meta 里塞了 disable/opt-out 类字段，站点护栏照常执行。
func TestMetadataCannotDisable(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{name: "cannot_disable_probe"}, "")
	seedGuardrail(t, store, model.Guardrail{Name: "always-on", Kind: k.name, Enabled: true})
	rows, _ := store.ListGuardrails(context.Background())
	bindGuardrail(t, store, rows[0].ID, model.GuardrailScopeSite, 0)

	e := newLoadedEngine(t, store)
	// Meta 里没有任何关闭字段（类型层面就没有），点名列表只用于额外启用。
	m := testMeta()
	if _, err := e.Before(context.Background(), testSurface("hello"), m); err != nil {
		t.Fatalf("Before: %v", err)
	}
	if got := k.evalN.Load(); got != 1 {
		t.Fatalf("站点护栏应始终执行，Evaluate 调用次数 = %d", got)
	}

	// 点名一个不存在的护栏必须报 ErrUnknownGuardrail（不是静默忽略）。
	m.Guardrails = []string{"no-such-guardrail"}
	_, err := e.Before(context.Background(), testSurface("hello"), m)
	if !errors.Is(err, ErrUnknownGuardrail) {
		t.Fatalf("点名不存在的护栏 error = %v, want ErrUnknownGuardrail", err)
	}
}

// TestMetadataCannotDisableNamedDisabled 钉住「点名一条 enabled=false 的护栏」也按未知处理。
func TestMetadataCannotDisableNamedDisabled(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{name: "named_disabled_probe"}, "")
	seedGuardrail(t, store, model.Guardrail{Name: "stopped-g", Kind: k.name, Enabled: false})

	e := newLoadedEngine(t, store)
	m := testMeta()
	m.Guardrails = []string{"stopped-g"}
	_, err := e.Before(context.Background(), testSurface("hello"), m)
	if !errors.Is(err, ErrUnknownGuardrail) {
		t.Fatalf("点名停用的护栏 error = %v, want ErrUnknownGuardrail", err)
	}
}

// TestEventHooksFilter 钉住阶段过滤：只配 pre_call 的护栏不在 post_call 执行。
func TestEventHooksFilter(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{name: "hooks_probe"}, "")
	seedGuardrail(t, store, model.Guardrail{
		Name: "pre-only", Kind: k.name, Enabled: true, EventHooks: `["pre_call"]`,
	})
	rows, _ := store.ListGuardrails(context.Background())
	bindGuardrail(t, store, rows[0].ID, model.GuardrailScopeSite, 0)

	e := newLoadedEngine(t, store)
	if _, err := e.Before(context.Background(), testSurface("a"), testMeta()); err != nil {
		t.Fatalf("Before: %v", err)
	}
	if got := k.evalN.Load(); got != 1 {
		t.Fatalf("pre_call 应执行，调用次数 = %d", got)
	}
	m := testMeta()
	m.Event = EventPostCall
	if _, err := e.After(context.Background(), testSurface("a"), m); err != nil {
		t.Fatalf("After: %v", err)
	}
	if got := k.evalN.Load(); got != 1 {
		t.Errorf("只配 pre_call 的护栏不应在 post_call 执行，调用次数 = %d", got)
	}
}

// ---------------------------------------------------------------------------
// 快照加载期裁决
// ---------------------------------------------------------------------------

// TestSnapshotInvalidConfigKeepsEntry：Validate 失败 → 保留条目 + invalid + last_error，
// 命中请求返回 ErrGuardrailUnavailable（不静默跳过）。
func TestSnapshotInvalidConfigKeepsEntry(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{
		name:        "invalid_cfg_probe",
		validateErr: errors.New("words must not be empty"),
	}, "")
	id := seedGuardrail(t, store, model.Guardrail{Name: "bad-cfg", Kind: k.name, Enabled: true})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	e := newLoadedEngine(t, store)

	state := e.RuntimeState(id)
	if !state.Invalid {
		t.Fatal("配置校验失败应标记 RuntimeState.Invalid")
	}
	if !strings.Contains(state.LastError, "words must not be empty") {
		t.Errorf("RuntimeState.LastError = %q, 应含校验错误", state.LastError)
	}

	dec, err := e.Before(context.Background(), testSurface("hello"), testMeta())
	if !errors.Is(err, ErrGuardrailUnavailable) {
		t.Fatalf("命中无效配置的请求 error = %v, want ErrGuardrailUnavailable", err)
	}
	if dec != nil {
		t.Errorf("无效配置时 Decision 应为 nil，实得 %+v", dec)
	}
	if got := k.evalN.Load(); got != 0 {
		t.Errorf("无效配置的护栏不应被执行，Evaluate 调用次数 = %d", got)
	}
}

// TestSnapshotEmptyFailureModeFailsClosed：failure_mode 空串按 fail_closed 处理并判无效。
func TestSnapshotEmptyFailureModeFailsClosed(t *testing.T) {
	store := newEngineTestStore(t)
	ctx := context.Background()

	k := registerEngineKind(t, &engineTestKind{name: "empty_fm_probe"}, "")
	// 直接建行（不经过 seedGuardrail 的默认值兜底），复现 Task 1 允许写入空串的情形。
	row := &model.Guardrail{
		Name: "empty-fm", Kind: k.name, Enabled: true,
		EventHooks: `["pre_call"]`, Action: "block",
		FailureMode: "", StreamMode: streamModeObserve, TimeoutMS: 5000, Config: `{}`,
	}
	if err := store.CreateGuardrail(ctx, row); err != nil {
		t.Fatalf("create: %v", err)
	}
	bindGuardrail(t, store, row.ID, model.GuardrailScopeSite, 0)

	e := newLoadedEngine(t, store)
	state := e.RuntimeState(row.ID)
	if !state.Invalid {
		t.Error("空 failure_mode 应标记 invalid（不能静默 fail-open）")
	}
	if !strings.Contains(state.LastError, "failure_mode") {
		t.Errorf("LastError 应点明 failure_mode，实得 %q", state.LastError)
	}
	if _, err := e.Before(ctx, testSurface("x"), testMeta()); !errors.Is(err, ErrGuardrailUnavailable) {
		t.Errorf("空 failure_mode 的护栏命中时应 503，实得 %v", err)
	}
}

// TestSnapshotUnknownKindInvalid：未注册的 kind → invalid，命中按 unavailable。
func TestSnapshotUnknownKindInvalid(t *testing.T) {
	store := newEngineTestStore(t)

	id := seedGuardrail(t, store, model.Guardrail{Name: "unknown-kind", Kind: "no_such_kind", Enabled: true})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	e := newLoadedEngine(t, store)
	state := e.RuntimeState(id)
	if !state.Invalid {
		t.Fatal("未注册的 kind 应标记 invalid")
	}
	if !strings.Contains(state.LastError, "unknown guardrail kind") {
		t.Errorf("LastError = %q, 应含未知类型信息", state.LastError)
	}
	if _, err := e.Before(context.Background(), testSurface("x"), testMeta()); !errors.Is(err, ErrGuardrailUnavailable) {
		t.Errorf("error = %v, want ErrGuardrailUnavailable", err)
	}
}

// TestSnapshotEventHooksInvalid：空 event_hooks 与未知事件都判无效（静默失效必须暴露）。
func TestSnapshotEventHooksInvalid(t *testing.T) {
	store := newEngineTestStore(t)
	ctx := context.Background()

	k := registerEngineKind(t, &engineTestKind{name: "empty_hooks_probe"}, "")
	empty := &model.Guardrail{
		Name: "empty-hooks", Kind: k.name, Enabled: true, EventHooks: `[]`,
		FailureMode: failureModeFailClosed, StreamMode: streamModeObserve, TimeoutMS: 5000, Config: `{}`,
	}
	if err := store.CreateGuardrail(ctx, empty); err != nil {
		t.Fatalf("create: %v", err)
	}
	unknown := &model.Guardrail{
		Name: "unknown-hooks", Kind: k.name, Enabled: true, EventHooks: `["during_call"]`,
		FailureMode: failureModeFailClosed, StreamMode: streamModeObserve, TimeoutMS: 5000, Config: `{}`,
	}
	if err := store.CreateGuardrail(ctx, unknown); err != nil {
		t.Fatalf("create: %v", err)
	}

	e := newLoadedEngine(t, store)
	for _, id := range []uint{empty.ID, unknown.ID} {
		if state := e.RuntimeState(id); !state.Invalid {
			t.Errorf("护栏 %d 的 event_hooks 非法，应标记 invalid，实得 %+v", id, state)
		}
	}
}

// TestEffectiveStreamModeBufferWhitelist 钉住「buffer 降级是类型白名单，不是 SupportsMask()」：
// keyword/http（可能改写）→ observe + reason；llm_judge/decision_model → buffer 保留。
func TestEffectiveStreamModeBufferWhitelist(t *testing.T) {
	cases := []struct {
		kind        string
		mask        bool // 该类型是否 SupportsMask（用于证明判据不是它）
		stored      string
		wantMode    string
		wantReason  bool
		description string
	}{
		{"keyword", true, streamModeBuffer, streamModeObserve, true, "keyword 会改写，降级"},
		{"kw_no_mask", false, streamModeBuffer, streamModeObserve, true,
			"即使 SupportsMask()=false，非白名单类型仍降级（判据是类型名）"},
		{"http", true, streamModeBuffer, streamModeObserve, true, "http 可经远端改写，降级"},
		{"llm_judge", false, streamModeBuffer, streamModeBuffer, false, "裁判只 block/log，可 buffer"},
		{"decision_model", false, streamModeBuffer, streamModeBuffer, false, "决策模型可 buffer"},
	}

	for _, c := range cases {
		t.Run(c.kind, func(t *testing.T) {
			store := newEngineTestStore(t)
			k := registerEngineKind(t, &engineTestKind{name: c.kind, mask: c.mask}, "")
			id := seedGuardrail(t, store, model.Guardrail{
				Name: "sm-" + c.kind, Kind: k.name, Enabled: true, StreamMode: c.stored,
			})

			e := newLoadedEngine(t, store)
			state := e.RuntimeState(id)
			if state.EffectiveStreamMode != c.wantMode {
				t.Errorf("EffectiveStreamMode = %q, want %q（%s）",
					state.EffectiveStreamMode, c.wantMode, c.description)
			}
			if c.wantReason && state.DowngradeReason == "" {
				t.Error("降级时应记录 DowngradeReason")
			}
			if !c.wantReason && state.DowngradeReason != "" {
				t.Errorf("未降级不应有 DowngradeReason，实得 %q", state.DowngradeReason)
			}

			// DB 存储态不能被改写（§6.4：DB 仍存 buffer）。
			row, err := store.GetGuardrail(context.Background(), id)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if row.StreamMode != c.stored {
				t.Errorf("DB 的 stream_mode 被改写为 %q, want %q", row.StreamMode, c.stored)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 聚合优先级
// ---------------------------------------------------------------------------

// TestAggregatePrecedence 逐条钉住设计 §绑定与解析 的优先级。
func TestAggregatePrecedence(t *testing.T) {
	cases := []struct {
		name  string
		build func(t *testing.T, store *model.Store) Meta
		want  Action
	}{
		{
			name: "任一 block 压过 mask/flag/error",
			build: func(t *testing.T, store *model.Store) Meta {
				m := testMeta()
				addKindGuardrail(t, store, "kw_block", ActionBlock, "")
				addKindGuardrail(t, store, "kw_mask", ActionMask, "")
				addKindGuardrail(t, store, "kw_flag", ActionFlag, "")
				addKindGuardrail(t, store, "kw_err_closed", ActionError, failureModeFailClosed)
				return m
			},
			want: ActionBlock,
		},
		{
			name: "error+fail_closed 压过 mask/flag",
			build: func(t *testing.T, store *model.Store) Meta {
				addKindGuardrail(t, store, "kw_mask2", ActionMask, "")
				addKindGuardrail(t, store, "kw_flag2", ActionFlag, "")
				addKindGuardrail(t, store, "kw_err_closed2", ActionError, failureModeFailClosed)
				return testMeta()
			},
			want: ActionError,
		},
		{
			name: "error+fail_open 不阻断，mask 胜出",
			build: func(t *testing.T, store *model.Store) Meta {
				addKindGuardrail(t, store, "kw_mask3", ActionMask, "")
				addKindGuardrail(t, store, "kw_err_open", ActionError, failureModeFailOpen)
				return testMeta()
			},
			want: ActionMask,
		},
		{
			name: "error+fail_open 不阻断，flag 胜出",
			build: func(t *testing.T, store *model.Store) Meta {
				addKindGuardrail(t, store, "kw_flag3", ActionFlag, "")
				addKindGuardrail(t, store, "kw_err_open2", ActionError, failureModeFailOpen)
				return testMeta()
			},
			want: ActionFlag,
		},
		{
			name: "mask 压过 flag",
			build: func(t *testing.T, store *model.Store) Meta {
				addKindGuardrail(t, store, "kw_mask4", ActionMask, "")
				addKindGuardrail(t, store, "kw_flag4", ActionFlag, "")
				return testMeta()
			},
			want: ActionMask,
		},
		{
			name: "全 allow → allow",
			build: func(t *testing.T, store *model.Store) Meta {
				addKindGuardrail(t, store, "kw_allow1", ActionAllow, "")
				addKindGuardrail(t, store, "kw_allow2", ActionAllow, "")
				return testMeta()
			},
			want: ActionAllow,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := newEngineTestStore(t)
			m := c.build(t, store)
			e := newLoadedEngine(t, store)

			dec, err := e.Before(context.Background(), testSurface("hello"), m)
			if err != nil {
				t.Fatalf("Before: %v", err)
			}
			if dec.Action != c.want {
				t.Errorf("Decision.Action = %q, want %q（results=%+v）", dec.Action, c.want, dec.Results)
			}
		})
	}
}

// addKindGuardrail 注册（幂等）一个返回固定动作的护栏并做站点绑定。
func addKindGuardrail(t *testing.T, store *model.Store, name string, action Action, failureMode string) {
	t.Helper()
	kindName := "kind_" + name
	k := &engineTestKind{
		name: name,
		evaluate: func(in *EvalInput) (*Verdict, error) {
			if action == ActionError {
				return nil, errors.New("boom")
			}
			v := &Verdict{Action: action, Reason: string(action)}
			if action == ActionMask {
				v.MaskedTexts = make([]string, len(in.Texts))
				for i := range v.MaskedTexts {
					v.MaskedTexts[i] = "[redacted]"
				}
			}
			return v, nil
		},
	}
	// 每个用例的 kind 名唯一（重名会 panic，正好暴露夹具写错）。
	Register(kindName, func(*Deps) Kind { return k })
	id := seedGuardrail(t, store, model.Guardrail{
		Name: name, Kind: kindName, Enabled: true, FailureMode: failureMode,
	})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)
}

// TestMaskedViewMutualExclusion：结构化胜出、文本被丢弃、留 Warn。
func TestMaskedViewMutualExclusion(t *testing.T) {
	store := newEngineTestStore(t)

	textsKind := registerEngineKind(t, &engineTestKind{
		name: "mask_texts_probe", mask: true,
		evaluate: func(in *EvalInput) (*Verdict, error) {
			masked := make([]string, len(in.Texts))
			for i := range masked {
				masked[i] = "[texts]"
			}
			return &Verdict{Action: ActionMask, MaskedTexts: masked}, nil
		},
	}, "")
	msgsKind := registerEngineKind(t, &engineTestKind{
		name: "mask_msgs_probe", mask: true,
		evaluate: func(in *EvalInput) (*Verdict, error) {
			masked := make([]Message, len(in.Messages))
			for i := range masked {
				masked[i] = Message{Role: in.Messages[i].Role, Content: "[messages]"}
			}
			return &Verdict{Action: ActionMask, MaskedMessages: masked}, nil
		},
	}, "")

	textsID := seedGuardrail(t, store, model.Guardrail{Name: "mask-texts", Kind: textsKind.name, Enabled: true})
	msgsID := seedGuardrail(t, store, model.Guardrail{Name: "mask-msgs", Kind: msgsKind.name, Enabled: true})
	if textsID >= msgsID {
		t.Fatalf("夹具假设 mask-texts 的 ID 更小，实得 %d vs %d", textsID, msgsID)
	}
	bindGuardrail(t, store, textsID, model.GuardrailScopeSite, 0)
	bindModel(t, store, msgsID)

	warned := captureWarnLogs(t)
	e := newLoadedEngine(t, store)
	dec, err := e.Before(context.Background(), testSurface("secret"), testMeta())
	if err != nil {
		t.Fatalf("Before: %v", err)
	}
	if dec.View != MaskedMessages {
		t.Errorf("View = %q, want %q（结构化应胜出）", dec.View, MaskedMessages)
	}
	if len(dec.MaskedTexts) != 0 {
		t.Errorf("结构化胜出时 MaskedTexts 必须为空，实得 %v", dec.MaskedTexts)
	}
	if len(dec.MaskedRows) != 1 || dec.MaskedRows[0].Content != "[messages]" {
		t.Errorf("MaskedRows = %+v, want 结构化的脱敏结果", dec.MaskedRows)
	}
	if !strings.Contains(warned(), "dropping texts") {
		t.Errorf("结构化胜出时应打 Warn，实得日志 %q", warned())
	}
}

// TestMaskWithoutRewriteFailsClosed：声称 mask 却没有任何改写 → 硬失败 503。
//
// 这是契约违约（实现缺陷），不是「护栏跑不动」，因此不受 failure_mode 削弱，
// 也不会被静默降级为 flag（设计 §核心类型 聚合规则 3、§内置护栏规格 4）。
func TestMaskWithoutRewriteFailsClosed(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{
		name: "mask_empty_probe", mask: true,
		evaluate: func(*EvalInput) (*Verdict, error) {
			return &Verdict{Action: ActionMask}, nil // 两类改写都缺失
		},
	}, "")
	id := seedGuardrail(t, store, model.Guardrail{
		Name: "mask-empty", Kind: k.name, Enabled: true, FailureMode: failureModeFailClosed,
	})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	e := newLoadedEngine(t, store)
	dec, err := e.Before(context.Background(), testSurface("secret"), testMeta())
	if !errors.Is(err, ErrGuardrailUnavailable) {
		t.Fatalf("契约违约应 503，实得 err=%v dec=%+v", err, dec)
	}
	if dec != nil {
		t.Errorf("硬失败时不应返回 Decision，实得 %+v", dec)
	}
}

// TestMaskLengthMismatchFailsClosed：改写长度与输入不一致 → 硬失败 503。
func TestMaskLengthMismatchFailsClosed(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{
		name: "mask_len_probe", mask: true,
		evaluate: func(*EvalInput) (*Verdict, error) {
			return &Verdict{Action: ActionMask, MaskedTexts: []string{"only-one"}}, nil
		},
	}, "")
	id := seedGuardrail(t, store, model.Guardrail{Name: "mask-len", Kind: k.name, Enabled: true})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	e := newLoadedEngine(t, store)
	dec, err := e.Before(context.Background(), testSurface("a", "b"), testMeta())
	if !errors.Is(err, ErrGuardrailUnavailable) {
		t.Fatalf("长度不匹配应 503，实得 err=%v dec=%+v", err, dec)
	}
}

// TestMaskSerialOrder：站点 mask 把 "abc" → "***"，模型级 mask 必须看到 "***"，
// 且最终回写的是**串行链尾**（[REDACTED]），不是链首。
//
// 两个护栏都产出改写是关键：若只有站点改写、模型返回 allow，
// 「取第一条」与「取链尾」都会绿，这个用例就钉不住 C1。
func TestMaskSerialOrder(t *testing.T) {
	store := newEngineTestStore(t)

	site := registerEngineKind(t, &engineTestKind{
		name: "site_mask_probe", mask: true,
		evaluate: func(in *EvalInput) (*Verdict, error) {
			masked := make([]string, len(in.Texts))
			for i, text := range in.Texts {
				masked[i] = strings.ReplaceAll(text, "abc", "***")
			}
			return &Verdict{Action: ActionMask, MaskedTexts: masked}, nil
		},
	}, "")
	modelLevel := registerEngineKind(t, &engineTestKind{
		name: "model_mask_probe", mask: true,
		evaluate: func(in *EvalInput) (*Verdict, error) {
			masked := make([]string, len(in.Texts))
			for i, text := range in.Texts {
				masked[i] = strings.ReplaceAll(text, "***", "[REDACTED]")
			}
			return &Verdict{Action: ActionMask, MaskedTexts: masked}, nil
		},
	}, "")

	siteID := seedGuardrail(t, store, model.Guardrail{Name: "site-mask", Kind: site.name, Enabled: true})
	modelID := seedGuardrail(t, store, model.Guardrail{Name: "model-mask", Kind: modelLevel.name, Enabled: true})
	bindGuardrail(t, store, siteID, model.GuardrailScopeSite, 0)
	bindModel(t, store, modelID)

	e := newLoadedEngine(t, store)
	dec, err := e.Before(context.Background(), testSurface("abc"), testMeta())
	if err != nil {
		t.Fatalf("Before: %v", err)
	}
	seen := modelLevel.lastSeen()
	if seen == nil {
		t.Fatal("模型级护栏未被调用")
	}
	if len(seen.Texts) != 1 || seen.Texts[0] != "***" {
		t.Errorf("模型级 mask 看到的文本 = %v, want [\"***\"]（mask 必须串行）", seen.Texts)
	}
	if len(seen.Units) != 1 || seen.Units[0].Text != "***" {
		t.Errorf("模型级 mask 看到的 units = %v, want Text=\"***\"", seen.Units)
	}
	// 链尾才是要回写给客户端的内容。
	if dec.View != MaskedUnits {
		t.Fatalf("最终改写 view = %q, want units", dec.View)
	}
	if len(dec.MaskedTexts) != 1 || dec.MaskedTexts[0] != "[REDACTED]" {
		t.Errorf("最终回写 = %v, want [\"[REDACTED]\"]（必须是串行链尾，不是链首）", dec.MaskedTexts)
	}
}

// TestMaskSerialOrderMessages 是 C2 的结构化对称用例：
// 两条 MaskedMessages 改写必须串行传递，且回写链尾。
func TestMaskSerialOrderMessages(t *testing.T) {
	store := newEngineTestStore(t)

	site := registerEngineKind(t, &engineTestKind{
		name: "site_msgs_probe", mask: true,
		evaluate: func(in *EvalInput) (*Verdict, error) {
			rows := make([]Message, len(in.Messages))
			for i, m := range in.Messages {
				rows[i] = Message{Role: m.Role, Content: strings.ReplaceAll(m.Content, "abc", "***")}
			}
			return &Verdict{Action: ActionMask, MaskedMessages: rows}, nil
		},
	}, "")
	modelLevel := registerEngineKind(t, &engineTestKind{
		name: "model_msgs_probe", mask: true,
		evaluate: func(in *EvalInput) (*Verdict, error) {
			rows := make([]Message, len(in.Messages))
			for i, m := range in.Messages {
				rows[i] = Message{Role: m.Role, Content: strings.ReplaceAll(m.Content, "***", "[REDACTED]")}
			}
			return &Verdict{Action: ActionMask, MaskedMessages: rows}, nil
		},
	}, "")

	siteID := seedGuardrail(t, store, model.Guardrail{Name: "site-msgs", Kind: site.name, Enabled: true})
	modelID := seedGuardrail(t, store, model.Guardrail{Name: "model-msgs", Kind: modelLevel.name, Enabled: true})
	bindGuardrail(t, store, siteID, model.GuardrailScopeSite, 0)
	bindModel(t, store, modelID)

	e := newLoadedEngine(t, store)
	dec, err := e.Before(context.Background(), testSurface("abc"), testMeta())
	if err != nil {
		t.Fatalf("Before: %v", err)
	}
	seen := modelLevel.lastSeen()
	if seen == nil {
		t.Fatal("模型级护栏未被调用")
	}
	if len(seen.Messages) != 1 || seen.Messages[0].Content != "***" {
		t.Errorf("模型级 mask 看到的 messages = %+v, want Content=\"***\"（结构化通道也必须串行）",
			seen.Messages)
	}
	if dec.View != MaskedMessages {
		t.Fatalf("最终 view = %q, want messages", dec.View)
	}
	if len(dec.MaskedRows) != 1 || dec.MaskedRows[0].Content != "[REDACTED]" {
		t.Errorf("最终回写 rows = %+v, want Content=\"[REDACTED]\"（串行链尾）", dec.MaskedRows)
	}
}

// ---------------------------------------------------------------------------
// 并发
// ---------------------------------------------------------------------------

// TestNonMaskConcurrencyCap 证明非 mask 护栏真的并发了，且上限是 8。
func TestNonMaskConcurrencyCap(t *testing.T) {
	store := newEngineTestStore(t)

	var current, peak atomic.Int32
	const guardrails = 20
	release := make(chan struct{})
	// 所有护栏都阻塞到 release 关闭：如果并发上限正确，阻塞数会停在 8。
	k := &engineTestKind{name: "concurrency_probe"}
	k.evaluate = func(*EvalInput) (*Verdict, error) {
		n := current.Add(1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
		<-release
		current.Add(-1)
		return &Verdict{Action: ActionAllow}, nil
	}
	registerEngineKind(t, k, "")
	for i := 0; i < guardrails; i++ {
		id := seedGuardrail(t, store, model.Guardrail{
			Name: fmt.Sprintf("conc-%02d", i), Kind: k.name, Enabled: true,
		})
		bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)
	}

	e := newLoadedEngine(t, store)

	// 先让并发爬满，再放行：peak 必须 == guardrailMaxConcurrency。
	done := make(chan struct{})
	var dec *Decision
	var err error
	go func() {
		defer close(done)
		dec, err = e.Before(context.Background(), testSurface("hello"), testMeta())
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if peak.Load() >= guardrailMaxConcurrency {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	// 给潜在的超限执行一点时间暴露出来（若没有上限，peak 会到 20）。
	time.Sleep(50 * time.Millisecond)
	close(release)
	<-done

	if err != nil {
		t.Fatalf("Before: %v", err)
	}
	if got := peak.Load(); got != guardrailMaxConcurrency {
		t.Errorf("并发峰值 = %d, want %d（并发上限常量）", got, guardrailMaxConcurrency)
	}
	if len(dec.Results) != guardrails {
		t.Errorf("Decision.Results 长度 = %d, want %d", len(dec.Results), guardrails)
	}
	if got := k.evalN.Load(); got != guardrails {
		t.Errorf("Evaluate 调用次数 = %d, want %d", got, guardrails)
	}
}

// TestConcurrentRequestsRaceFree 在 -race 下压一遍共享快照的并发读。
func TestConcurrentRequestsRaceFree(t *testing.T) {
	store := newEngineTestStore(t)

	mk := registerEngineKind(t, &engineTestKind{name: "race_mask_probe", mask: true,
		evaluate: func(in *EvalInput) (*Verdict, error) {
			masked := make([]string, len(in.Texts))
			for i := range masked {
				masked[i] = "[m]"
			}
			return &Verdict{Action: ActionMask, MaskedTexts: masked}, nil
		}}, "")
	ak := registerEngineKind(t, &engineTestKind{name: "race_allow_probe"}, "")

	maskedID := seedGuardrail(t, store, model.Guardrail{Name: "race-mask", Kind: mk.name, Enabled: true})
	allowID := seedGuardrail(t, store, model.Guardrail{Name: "race-allow", Kind: ak.name, Enabled: true})
	bindGuardrail(t, store, maskedID, model.GuardrailScopeSite, 0)
	bindModel(t, store, allowID)

	e := newLoadedEngine(t, store)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			m := testMeta()
			m.RequestID = fmt.Sprintf("req-%d", i)
			dec, err := e.Before(context.Background(), testSurface("secret"), m)
			if err != nil {
				t.Errorf("Before: %v", err)
				return
			}
			if dec.View != MaskedUnits {
				t.Errorf("View = %q, want units", dec.View)
			}
		}(i)
	}
	wg.Wait()
}

// ---------------------------------------------------------------------------
// Observe / logging_only / Test
// ---------------------------------------------------------------------------

// TestObserveNeverMasks：流式观察下 View 恒为 MaskedNone，detail 带 dropped_rewrite。
func TestObserveNeverMasks(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{
		name: "observe_mask_probe", mask: true,
		evaluate: func(in *EvalInput) (*Verdict, error) {
			masked := make([]string, len(in.Texts))
			for i := range masked {
				masked[i] = "[m]"
			}
			return &Verdict{Action: ActionMask, MaskedTexts: masked}, nil
		},
	}, "")
	id := seedGuardrail(t, store, model.Guardrail{Name: "observe-mask", Kind: k.name, Enabled: true})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	sink := &captureSink{}
	e := newLoadedEngine(t, store)
	e.setRunSink(sink)

	m := testMeta()
	m.Event = EventPostCall
	m.Stream = true
	dec, err := e.Observe(context.Background(), testSurface("secret"), m)
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if dec.View != MaskedNone || len(dec.MaskedTexts) != 0 || len(dec.MaskedRows) != 0 {
		t.Errorf("Observe 的 View 必须恒为 MaskedNone，实得 %q %v %v",
			dec.View, dec.MaskedTexts, dec.MaskedRows)
	}
	// 裁决仍是 mask（不把裁决本身改成 flag），只是不改写。
	if dec.Action != ActionMask {
		t.Errorf("Observe 的 Action = %q, want mask（裁决不变，只是丢弃改写）", dec.Action)
	}
	runs := sink.runs()
	if len(runs) != 1 {
		t.Fatalf("运行记录条数 = %d, want 1", len(runs))
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(runs[0].Detail), &detail); err != nil {
		t.Fatalf("detail 不是 JSON: %v", err)
	}
	if detail["dropped_rewrite"] != true {
		t.Errorf("detail.dropped_rewrite = %v, want true", detail["dropped_rewrite"])
	}
}

// TestLoggingOnlyNeverBlocksOrMasks：logging_only 只记录 allow/flag，永不改写/阻断。
func TestLoggingOnlyNeverBlocksOrMasks(t *testing.T) {
	store := newEngineTestStore(t)

	block := registerEngineKind(t, &engineTestKind{name: "logging_block_probe",
		evaluate: func(*EvalInput) (*Verdict, error) {
			return &Verdict{Action: ActionBlock, Reason: "hit"}, nil
		}}, "")
	mask := registerEngineKind(t, &engineTestKind{name: "logging_mask_probe", mask: true,
		evaluate: func(in *EvalInput) (*Verdict, error) {
			masked := make([]string, len(in.Texts))
			for i := range masked {
				masked[i] = "[m]"
			}
			return &Verdict{Action: ActionMask, MaskedTexts: masked}, nil
		}}, "")

	bID := seedGuardrail(t, store, model.Guardrail{Name: "log-block", Kind: block.name, Enabled: true})
	mID := seedGuardrail(t, store, model.Guardrail{Name: "log-mask", Kind: mask.name, Enabled: true})
	bindGuardrail(t, store, bID, model.GuardrailScopeSite, 0)
	bindModel(t, store, mID)

	sink := &captureSink{}
	e := newLoadedEngine(t, store)
	e.setRunSink(sink)

	m := testMeta()
	m.Event = EventLoggingOnly
	m.InputType = "response"
	dec, err := e.run(context.Background(), testSurface("secret"), m, false)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if dec.Action != ActionFlag {
		t.Errorf("logging_only 的 Action = %q, want flag", dec.Action)
	}
	if dec.View != MaskedNone {
		t.Errorf("logging_only 不应给出改写，实得 %q", dec.View)
	}
	runs := sink.runs()
	if len(runs) != 2 {
		t.Fatalf("运行记录条数 = %d, want 2", len(runs))
	}
	for _, run := range runs {
		if run.Stage != string(EventLoggingOnly) {
			t.Errorf("stage = %q, want logging_only", run.Stage)
		}
		if run.Action != string(ActionFlag) {
			t.Errorf("logging_only 记录的动作 = %q, want flag", run.Action)
		}
	}
}

// TestRunSinkRecordsPerGuardrail：每条护栏每次执行写一行，detail 必带 input_type 与 stream。
func TestRunSinkRecordsPerGuardrail(t *testing.T) {
	store := newEngineTestStore(t)

	a := registerEngineKind(t, &engineTestKind{name: "run_a_probe"}, "")
	b := registerEngineKind(t, &engineTestKind{name: "run_b_probe"}, "")
	aID := seedGuardrail(t, store, model.Guardrail{Name: "run-a", Kind: a.name, Enabled: true})
	bID := seedGuardrail(t, store, model.Guardrail{Name: "run-b", Kind: b.name, Enabled: true})
	bindGuardrail(t, store, aID, model.GuardrailScopeSite, 0)
	bindModel(t, store, bID)

	sink := &captureSink{}
	e := newLoadedEngine(t, store)
	e.setRunSink(sink)

	m := testMeta()
	m.InputType = "request"
	m.Stream = true
	if _, err := e.Before(context.Background(), testSurface("hello"), m); err != nil {
		t.Fatalf("Before: %v", err)
	}

	runs := sink.runs()
	if len(runs) != 2 {
		t.Fatalf("运行记录条数 = %d, want 2（每条护栏一行）", len(runs))
	}
	for _, run := range runs {
		if run.RequestID != "req-1" {
			t.Errorf("RequestID = %q, want req-1", run.RequestID)
		}
		if run.Stage != string(EventPreCall) {
			t.Errorf("Stage = %q, want pre_call", run.Stage)
		}
		var detail map[string]any
		if err := json.Unmarshal([]byte(run.Detail), &detail); err != nil {
			t.Fatalf("detail 不是 JSON: %v（%q）", err, run.Detail)
		}
		if detail["input_type"] != "request" {
			t.Errorf("detail.input_type = %v, want request", detail["input_type"])
		}
		if detail["stream"] != true {
			t.Errorf("detail.stream = %v, want true", detail["stream"])
		}
		if _, ok := detail["binding"]; !ok {
			t.Errorf("detail 应记录绑定层级，实得 %v", detail)
		}
	}
}

// TestTestAPI 钉住管理面测试接口：停用的护栏也能测、不写运行记录、不改写快照。
func TestTestAPI(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{name: "test_api_probe",
		evaluate: func(in *EvalInput) (*Verdict, error) {
			if len(in.Texts) > 0 && in.Texts[0] == "bad" {
				return &Verdict{Action: ActionBlock, Reason: "hit"}, nil
			}
			return &Verdict{Action: ActionAllow}, nil
		}}, "")
	id := seedGuardrail(t, store, model.Guardrail{Name: "testable", Kind: k.name, Enabled: false})

	sink := &captureSink{}
	e := newLoadedEngine(t, store)
	e.setRunSink(sink)

	dec, err := e.Test(context.Background(), id, []string{"bad"}, testMeta())
	if err != nil {
		t.Fatalf("Test: %v", err)
	}
	if dec.Action != ActionBlock {
		t.Errorf("Test().Action = %q, want block", dec.Action)
	}
	if len(dec.Results) != 1 || dec.Results[0].GuardrailID != id {
		t.Errorf("Test().Results = %+v, want 单条含 ID %d", dec.Results, id)
	}
	if got := len(sink.runs()); got != 0 {
		t.Errorf("测试接口不应写运行记录，实得 %d 条", got)
	}

	// 不存在的 ID 返回 ErrGuardrailUnavailable。
	if _, err := e.Test(context.Background(), id+999, []string{"x"}, testMeta()); !errors.Is(err, ErrGuardrailUnavailable) {
		t.Errorf("Test(未知 ID) error = %v, want ErrGuardrailUnavailable", err)
	}
	// 无效配置的护栏测试时也返回 unavailable。
	kBad := registerEngineKind(t, &engineTestKind{
		name: "test_api_bad_probe", validateErr: errors.New("bad config"),
	}, "")
	badID := seedGuardrail(t, store, model.Guardrail{Name: "testable-bad", Kind: kBad.name, Enabled: true})
	if err := e.Reload(context.Background()); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if _, err := e.Test(context.Background(), badID, []string{"x"}, testMeta()); !errors.Is(err, ErrGuardrailUnavailable) {
		t.Errorf("Test(无效配置) error = %v, want ErrGuardrailUnavailable", err)
	}
}

// ---------------------------------------------------------------------------
// 生命周期
// ---------------------------------------------------------------------------

// TestStartReloadsSnapshot：Start 做首次加载；Stop 幂等。
func TestStartReloadsSnapshot(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{name: "start_probe"}, "")
	id := seedGuardrail(t, store, model.Guardrail{Name: "start-g", Kind: k.name, Enabled: true})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	e := NewEngine(store)
	if err := e.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = e.Stop(ctx)
	})

	if state := e.RuntimeState(id); state.Invalid {
		t.Errorf("Start 后快照应已加载，RuntimeState = %+v", state)
	}
	if _, err := e.Before(context.Background(), testSurface("a"), testMeta()); err != nil {
		t.Fatalf("Before: %v", err)
	}
	if got := k.evalN.Load(); got != 1 {
		t.Errorf("Evaluate 调用次数 = %d, want 1", got)
	}

	// Stop 幂等。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := e.Stop(ctx); err != nil {
		t.Errorf("Stop: %v", err)
	}
	if err := e.Stop(ctx); err != nil {
		t.Errorf("Stop 重复调用: %v", err)
	}
}

// TestReloadReplacesSnapshot：Reload 后新增的护栏立即生效。
func TestReloadReplacesSnapshot(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{name: "reload_probe"}, "")
	e := newLoadedEngine(t, store)
	if _, err := e.Before(context.Background(), testSurface("a"), testMeta()); err != nil {
		t.Fatalf("Before(空快照): %v", err)
	}
	if got := k.evalN.Load(); got != 0 {
		t.Fatalf("空快照不应执行护栏，调用次数 = %d", got)
	}

	id := seedGuardrail(t, store, model.Guardrail{Name: "reload-g", Kind: k.name, Enabled: true})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)
	if err := e.Reload(context.Background()); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if _, err := e.Before(context.Background(), testSurface("a"), testMeta()); err != nil {
		t.Fatalf("Before: %v", err)
	}
	if got := k.evalN.Load(); got != 1 {
		t.Errorf("Reload 后护栏应生效，调用次数 = %d", got)
	}
}

// TestNilSurfaceRejected 钉住引擎对 nil Surface 的显式拒绝。
func TestNilSurfaceRejected(t *testing.T) {
	store := newEngineTestStore(t)
	e := newLoadedEngine(t, store)
	if _, err := e.Before(context.Background(), nil, testMeta()); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("nil Surface error = %v, want ErrInvalidConfig", err)
	}
}

// TestInputTypeDefaults 钉住 InputType 归一化：非法值按 request 兜底，response 原样透传。
func TestInputTypeDefaults(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", "request"},
		{"request", "request"},
		{"response", "response"},
		{"bogus", "request"},
	} {
		if got := inputTypeOrDefault(c.in); got != c.want {
			t.Errorf("inputTypeOrDefault(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// ---------------------------------------------------------------------------
// 测试辅助：运行记录捕获与 Warn 日志捕获
// ---------------------------------------------------------------------------

// captureSink 收集引擎提交的运行记录。
type captureSink struct {
	mu  sync.Mutex
	got []model.GuardrailRun
}

func (s *captureSink) Submit(r model.GuardrailRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, r)
}

func (s *captureSink) runs() []model.GuardrailRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.GuardrailRun(nil), s.got...)
}

// captureWarnLogs 把默认 slog 重定向到内存缓冲，返回读取函数（测试结束自动复位）。
func captureWarnLogs(t *testing.T) func() string {
	t.Helper()
	var buf syncBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf.String
}

// syncBuffer 是并发安全的字节缓冲（并发执行的护栏会并发写日志）。
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestTestAPIHonorsStageAndInputType 钉住测试接口的阶段语义：
// post_call 缺省按响应侧（input_type=response），显式值优先。
func TestTestAPIHonorsStageAndInputType(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{name: "test_stage_probe"}, "")
	id := seedGuardrail(t, store, model.Guardrail{Name: "stage-probe", Kind: k.name, Enabled: true})

	e := newLoadedEngine(t, store)

	m := testMeta()
	m.Event = EventPostCall
	m.InputType = ""
	if _, err := e.Test(context.Background(), id, []string{"x"}, m); err != nil {
		t.Fatalf("Test: %v", err)
	}
	seen := k.lastSeen()
	if seen == nil {
		t.Fatal("Test 未执行护栏")
	}
	if seen.Event != EventPostCall {
		t.Errorf("EvalInput.Event = %q, want post_call", seen.Event)
	}
	if seen.InputType != "response" {
		t.Errorf("input_type = %q, want response（post_call 缺省按响应侧）", seen.InputType)
	}

	// 显式 InputType 优先。
	m.InputType = "request"
	if _, err := e.Test(context.Background(), id, []string{"x"}, m); err != nil {
		t.Fatalf("Test: %v", err)
	}
	if got := k.lastSeen().InputType; got != "request" {
		t.Errorf("显式 input_type = %q, want request", got)
	}
}

// TestObserveDowngradesBlockToFlag 钉住流式 observe 的写出层语义（设计 §5.4）：
// 内容已经流向客户端，block 拦不住，因此裁决与运行记录都必须降级为 flag。
func TestObserveDowngradesBlockToFlag(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{name: "observe_block_probe",
		evaluate: func(*EvalInput) (*Verdict, error) {
			return &Verdict{Action: ActionBlock, Reason: "hit"}, nil
		}}, "")
	id := seedGuardrail(t, store, model.Guardrail{Name: "observe-block", Kind: k.name, Enabled: true})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	sink := &captureSink{}
	e := newLoadedEngine(t, store)
	e.setRunSink(sink)

	m := testMeta()
	m.Event = EventPostCall
	m.Stream = true
	dec, err := e.Observe(context.Background(), testSurface("secret"), m)
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if dec.Action != ActionFlag {
		t.Errorf("Observe 的 Action = %q, want flag（已流出的内容拦不住）", dec.Action)
	}
	runs := sink.runs()
	if len(runs) != 1 {
		t.Fatalf("运行记录条数 = %d, want 1", len(runs))
	}
	if runs[0].Action != string(ActionFlag) {
		t.Errorf("运行记录 action = %q, want flag（记录必须与客户端实际收到的一致）", runs[0].Action)
	}
}

// TestInvalidEventHooksGuardrailUnavailable 是 I1 的回归用例：
// event_hooks 非法的**启用**护栏不能被静默跳过（那会 fail-open 放行）。
// 正确定位是「命中请求返回 ErrGuardrailUnavailable」。
func TestInvalidEventHooksGuardrailUnavailable(t *testing.T) {
	store := newEngineTestStore(t)
	ctx := context.Background()

	k := registerEngineKind(t, &engineTestKind{name: "bad_hooks_hit_probe"}, "")
	row := &model.Guardrail{
		Name: "bad-hooks-hit", Kind: k.name, Enabled: true, EventHooks: `["during_call"]`,
		FailureMode: failureModeFailClosed, StreamMode: streamModeObserve, TimeoutMS: 5000, Config: `{}`,
	}
	if err := store.CreateGuardrail(ctx, row); err != nil {
		t.Fatalf("create: %v", err)
	}
	bindGuardrail(t, store, row.ID, model.GuardrailScopeSite, 0)

	e := newLoadedEngine(t, store)
	dec, err := e.Before(ctx, testSurface("hello"), testMeta())
	if !errors.Is(err, ErrGuardrailUnavailable) {
		t.Fatalf("event_hooks 非法的护栏命中时应 503，实得 err=%v dec=%+v", err, dec)
	}
	if got := k.evalN.Load(); got != 0 {
		t.Errorf("无效配置的护栏不应被执行，调用次数 = %d", got)
	}
}

// TestInvalidHooksNotFilteredToOtherStage 钉住 I1 修法的边界：
// 「只在 post_call 配的坏护栏」不该把 pre_call 请求也 503 掉。
func TestInvalidHooksNotFilteredToOtherStage(t *testing.T) {
	store := newEngineTestStore(t)
	ctx := context.Background()

	k := registerEngineKind(t, &engineTestKind{name: "post_only_bad_probe"}, "")
	row := &model.Guardrail{
		Name: "post-only-bad", Kind: k.name, Enabled: true, EventHooks: `["post_call","during_call"]`,
		FailureMode: failureModeFailClosed, StreamMode: streamModeObserve, TimeoutMS: 5000, Config: `{}`,
	}
	if err := store.CreateGuardrail(ctx, row); err != nil {
		t.Fatalf("create: %v", err)
	}
	bindGuardrail(t, store, row.ID, model.GuardrailScopeSite, 0)

	e := newLoadedEngine(t, store)
	// hooks 含非法值 → 整条配置无效，但该护栏配了 post_call 也配了非法值，
	// 无法据此判定它到底该在哪个阶段跑，因此这里断言的是「pre_call 不因它 503」
	// 这一 I1 修法的边界：只有当护栏**不**声称该阶段时才跳过。
	// 注：本条 hooks 含 post_call，故 pre_call 应当照常放行。
	if _, err := e.Before(ctx, testSurface("x"), testMeta()); err != nil {
		t.Fatalf("pre_call 不应被只在 post_call 配的坏护栏阻断，实得 %v", err)
	}
}

// TestResolveBindingsNamedLayerSorted 是 I2 的回归用例：
// 点名层也要按护栏 ID 升序（响应头 X-AIGate-Guardrails 要求 ID 升序，
// 且命名层参与 mask 串行时客户端不能改变串行顺序）。
func TestResolveBindingsNamedLayerSorted(t *testing.T) {
	store := newEngineTestStore(t)

	first := registerEngineKind(t, &engineTestKind{name: "named_sort_small_probe"}, "")
	seedGuardrail(t, store, model.Guardrail{Name: "named-small", Kind: first.name, Enabled: true})
	second := registerEngineKind(t, &engineTestKind{name: "named_sort_big_probe"}, "")
	seedGuardrail(t, store, model.Guardrail{Name: "named-big", Kind: second.name, Enabled: true})

	e := newLoadedEngine(t, store)
	m := testMeta()
	// 故意逆序点名（大 ID 在前）。
	m.Guardrails = []string{"named-big", "named-small"}

	refs, err := e.current().resolve(m)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(refs) != 2 {
		t.Fatalf("resolve 得到 %d 条，want 2", len(refs))
	}
	if refs[0].entry.name != "named-small" || refs[1].entry.name != "named-big" {
		t.Errorf("点名层顺序 = [%q %q], want [named-small named-big]（同层按护栏 ID 升序）",
			refs[0].entry.name, refs[1].entry.name)
	}
}

// TestStartErrorIsSticky 是 I3 的回归用例：
// 首次 Start 失败后，再次 Start 必须返回同一个错误（不能装作启动成功）。
func TestStartErrorIsSticky(t *testing.T) {
	store := newEngineTestStore(t)
	// 关闭底层连接，让首次 Reload 失败。
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	e := NewEngine(store)
	first := e.Start(context.Background())
	if first == nil {
		t.Fatal("首次 Start 应失败")
	}
	second := e.Start(context.Background())
	if second == nil {
		t.Fatal("第二次 Start 必须返回首次的失败，而不是 nil（否则引擎看起来在跑其实没跑）")
	}
	if !strings.Contains(second.Error(), first.Error()) && second.Error() != first.Error() {
		t.Errorf("两次 Start 的错误应一致：first=%v second=%v", first, second)
	}
}

// TestContractViolationNotSoftenedByFailOpen 是 I4 的回归用例：
// 改写长度与输入不一致属契约违约，必须硬失败 503，不能被 fail_open 放行。
func TestContractViolationNotSoftenedByFailOpen(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{
		name: "hard_fail_probe", mask: true,
		evaluate: func(*EvalInput) (*Verdict, error) {
			return &Verdict{Action: ActionMask, MaskedTexts: []string{"too-few"}}, nil
		},
	}, "")
	id := seedGuardrail(t, store, model.Guardrail{
		Name: "hard-fail", Kind: k.name, Enabled: true,
		// fail_open 是宽松策略，但契约违约不适用它。
		FailureMode: failureModeFailOpen,
	})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	e := newLoadedEngine(t, store)
	dec, err := e.Before(context.Background(), testSurface("a", "b"), testMeta())
	if !errors.Is(err, ErrGuardrailUnavailable) {
		t.Fatalf("契约违约应 503（不受 fail_open 影响），实得 err=%v dec=%+v", err, dec)
	}
}

// TestStreamModeOffSkipsStreamingPostCall 是 I6 的第一个用例：
// stream_mode=off + 流式 post_call → 不执行。
func TestStreamModeOffSkipsStreamingPostCall(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{name: "off_stream_probe"}, "")
	id := seedGuardrail(t, store, model.Guardrail{
		Name: "off-stream", Kind: k.name, Enabled: true, StreamMode: streamModeOff,
	})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	e := newLoadedEngine(t, store)
	m := testMeta()
	m.Event = EventPostCall
	m.Stream = true
	if _, err := e.After(context.Background(), testSurface("x"), m); err != nil {
		t.Fatalf("After: %v", err)
	}
	if got := k.evalN.Load(); got != 0 {
		t.Errorf("stream_mode=off 的流式 post_call 不应执行，调用次数 = %d", got)
	}

	// 非流式 post_call 照常执行。
	m.Stream = false
	if _, err := e.After(context.Background(), testSurface("x"), m); err != nil {
		t.Fatalf("After: %v", err)
	}
	if got := k.evalN.Load(); got != 1 {
		t.Errorf("非流式 post_call 应执行，调用次数 = %d", got)
	}
}

// TestStreamModeOffStillRunsPreCall 是 I6 的第二个用例：
// stream_mode=off 只影响响应侧扫描，请求侧预检不受影响（设计 §5.4）。
func TestStreamModeOffStillRunsPreCall(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{name: "off_precall_probe"}, "")
	id := seedGuardrail(t, store, model.Guardrail{
		Name: "off-precall", Kind: k.name, Enabled: true, StreamMode: streamModeOff,
	})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	e := newLoadedEngine(t, store)
	m := testMeta()
	m.Stream = true
	if _, err := e.Before(context.Background(), testSurface("x"), m); err != nil {
		t.Fatalf("Before: %v", err)
	}
	if got := k.evalN.Load(); got != 1 {
		t.Errorf("stream_mode=off 不影响 pre_call，调用次数 = %d", got)
	}
}

// TestRunDetailReasonTruncated 钉住安全要求 3：
// 远程护栏的 blocked_reason 可能回显原文，写入 detail 前必须截断（1 KiB）。
func TestRunDetailReasonTruncated(t *testing.T) {
	store := newEngineTestStore(t)

	longReason := strings.Repeat("泄", 4096)
	k := registerEngineKind(t, &engineTestKind{name: "long_reason_probe",
		evaluate: func(*EvalInput) (*Verdict, error) {
			return &Verdict{Action: ActionFlag, Reason: longReason}, nil
		}}, "")
	id := seedGuardrail(t, store, model.Guardrail{Name: "long-reason", Kind: k.name, Enabled: true})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	sink := &captureSink{}
	e := newLoadedEngine(t, store)
	e.setRunSink(sink)

	if _, err := e.Before(context.Background(), testSurface("x"), testMeta()); err != nil {
		t.Fatalf("Before: %v", err)
	}
	runs := sink.runs()
	if len(runs) != 1 {
		t.Fatalf("运行记录条数 = %d, want 1", len(runs))
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(runs[0].Detail), &detail); err != nil {
		t.Fatalf("detail 不是 JSON: %v", err)
	}
	reason, _ := detail["reason"].(string)
	if reason == "" {
		t.Fatal("detail.reason 缺失")
	}
	if got := len([]rune(reason)); got > guardrailDetailReasonMaxRunes {
		t.Errorf("detail.reason 长度 = %d 字符，want <= %d（必须截断）",
			got, guardrailDetailReasonMaxRunes)
	}
	if len(runs[0].Detail) >= len(longReason) {
		t.Errorf("detail 未截断：长度 %d >= 原 reason 长度 %d", len(runs[0].Detail), len(longReason))
	}
}

// TestContractViolationStillRecorded：硬失败也要留审计记录（含 error_type）。
// 若因为提前 return 把记录丢了，运维就看不到是哪个护栏的实现坏了。
func TestContractViolationStillRecorded(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{
		name: "hard_fail_record_probe", mask: true,
		evaluate: func(*EvalInput) (*Verdict, error) {
			return &Verdict{Action: ActionMask, MaskedTexts: []string{"too-few"}}, nil
		},
	}, "")
	id := seedGuardrail(t, store, model.Guardrail{Name: "hard-fail-record", Kind: k.name, Enabled: true})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	sink := &captureSink{}
	e := newLoadedEngine(t, store)
	e.setRunSink(sink)

	if _, err := e.Before(context.Background(), testSurface("a", "b"), testMeta()); !errors.Is(err, ErrGuardrailUnavailable) {
		t.Fatalf("契约违约应 503，实得 %v", err)
	}
	runs := sink.runs()
	if len(runs) != 1 {
		t.Fatalf("运行记录条数 = %d, want 1（硬失败也必须留痕）", len(runs))
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(runs[0].Detail), &detail); err != nil {
		t.Fatalf("detail 不是 JSON: %v", err)
	}
	if detail["error_type"] != "invalid_verdict" {
		t.Errorf("detail.error_type = %v, want invalid_verdict", detail["error_type"])
	}
}

// TestHardFailExemptInLoggingOnly：logging_only 是审计事件，契约违约只记录不阻断。
func TestHardFailExemptInLoggingOnly(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{
		name: "hard_fail_logging_probe", mask: true,
		evaluate: func(*EvalInput) (*Verdict, error) {
			return &Verdict{Action: ActionMask, MaskedTexts: []string{"too-few"}}, nil
		},
	}, "")
	id := seedGuardrail(t, store, model.Guardrail{Name: "hard-fail-logging", Kind: k.name, Enabled: true})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	e := newLoadedEngine(t, store)
	m := testMeta()
	m.Event = EventLoggingOnly
	dec, err := e.run(context.Background(), testSurface("a", "b"), m, false)
	if err != nil {
		t.Fatalf("logging_only 不应因契约违约阻断，实得 %v", err)
	}
	if dec.Action != ActionFlag {
		t.Errorf("logging_only 的裁决 = %q, want flag", dec.Action)
	}
}

// TestHardFailExemptInStreamingObserve：流式 observe 已流出，契约违约只记录不阻断。
func TestHardFailExemptInStreamingObserve(t *testing.T) {
	store := newEngineTestStore(t)

	k := registerEngineKind(t, &engineTestKind{
		name: "hard_fail_observe_probe", mask: true,
		evaluate: func(*EvalInput) (*Verdict, error) {
			return &Verdict{Action: ActionMask, MaskedTexts: []string{"too-few"}}, nil
		},
	}, "")
	id := seedGuardrail(t, store, model.Guardrail{Name: "hard-fail-observe", Kind: k.name, Enabled: true})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	e := newLoadedEngine(t, store)
	m := testMeta()
	m.Event = EventPostCall
	m.Stream = true
	dec, err := e.Observe(context.Background(), testSurface("a", "b"), m)
	if err != nil {
		t.Fatalf("流式 observe 不应因契约违约阻断，实得 %v", err)
	}
	if dec.View != MaskedNone {
		t.Errorf("Observe 的 View = %q, want MaskedNone", dec.View)
	}
}

// TestSnapshotEntryPropagatesTopLevelAction 覆盖 B 项的契约链：DB 列 → snapshotEntry
// → EvalInput（请求路径与管理面 /test 两条路径都必须传播）。
func TestSnapshotEntryPropagatesTopLevelAction(t *testing.T) {
	store := newEngineTestStore(t)
	k := registerEngineKind(t, &engineTestKind{name: "action_probe"}, "")
	id := seedGuardrail(t, store, model.Guardrail{
		Name: "log-action", Kind: k.name, Enabled: true, Action: "log",
	})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)
	e := newLoadedEngine(t, store)

	if got := e.current().byID[id].action; got != "log" {
		t.Errorf("snapshotEntry.action = %q, want log", got)
	}
	if _, err := e.Before(context.Background(), testSurface("x"), testMeta()); err != nil {
		t.Fatalf("Before: %v", err)
	}
	if seen := k.lastSeen(); seen == nil || seen.Action != "log" {
		t.Errorf("Before 传入的 EvalInput.Action = %+v, want log", seen)
	}
	if _, err := e.Test(context.Background(), id, []string{"x"}, Meta{}); err != nil {
		t.Fatalf("Test: %v", err)
	}
	if seen := k.lastSeen(); seen == nil || seen.Action != "log" {
		t.Errorf("Test 传入的 EvalInput.Action = %+v, want log", seen)
	}
}

// TestEvalInputActionIsPerEntry 保证并发执行的两条护栏各看到自己的顶层 action，
// 不会因共享 EvalInput 而串值（请求路径只读快照，绝不原地写字段）。
func TestEvalInputActionIsPerEntry(t *testing.T) {
	store := newEngineTestStore(t)
	logKind := registerEngineKind(t, &engineTestKind{name: "action_log_probe"}, "")
	blockKind := registerEngineKind(t, &engineTestKind{name: "action_block_probe"}, "")
	logID := seedGuardrail(t, store, model.Guardrail{
		Name: "log-entry", Kind: logKind.name, Enabled: true, Action: "log",
	})
	blockID := seedGuardrail(t, store, model.Guardrail{
		Name: "block-entry", Kind: blockKind.name, Enabled: true, Action: "block",
	})
	bindGuardrail(t, store, logID, model.GuardrailScopeSite, 0)
	if err := store.ReplaceGuardrailBindings(context.Background(), blockID, []model.GuardrailBinding{
		{Scope: model.GuardrailScopeSite, Enabled: true},
	}); err != nil {
		t.Fatalf("bind second guardrail: %v", err)
	}
	e := newLoadedEngine(t, store)
	if _, err := e.Before(context.Background(), testSurface("x"), testMeta()); err != nil {
		t.Fatalf("Before: %v", err)
	}
	if seen := logKind.lastSeen(); seen == nil || seen.Action != "log" {
		t.Errorf("log 护栏看到的 Action = %+v, want log", seen)
	}
	if seen := blockKind.lastSeen(); seen == nil || seen.Action != "block" {
		t.Errorf("block 护栏看到的 Action = %+v, want block", seen)
	}
}

// deadlineProbeKind 记录引擎施加在 Kind.Evaluate 上的父 deadline 剩余时间。
type deadlineProbeKind struct{ remaining chan time.Duration }

func (*deadlineProbeKind) Name() string                   { return "deadline_probe" }
func (*deadlineProbeKind) Validate(json.RawMessage) error { return nil }
func (*deadlineProbeKind) SupportsMask() bool             { return false }
func (p *deadlineProbeKind) Evaluate(ctx context.Context, _ *EvalInput, _ json.RawMessage) (*Verdict, error) {
	var left time.Duration
	if deadline, ok := ctx.Deadline(); ok {
		left = time.Until(deadline)
	}
	p.remaining <- left
	return &Verdict{Action: ActionAllow}, nil
}

// TestEngineUsesStoredTimeoutMS 钉死 C 项链路的下半段：管理面按 kind 配置落库 30000ms
// 后，引擎的父 deadline 必须是 30s，不能被 5s 的 timeout_ms 默认值截断。
func TestEngineUsesStoredTimeoutMS(t *testing.T) {
	store := newEngineTestStore(t)
	p := &deadlineProbeKind{remaining: make(chan time.Duration, 4)}
	Register(p.Name(), func(*Deps) Kind { return p })
	id := seedGuardrail(t, store, model.Guardrail{
		Name: "slow-kind", Kind: p.Name(), Enabled: true, TimeoutMS: 30000,
		Config: `{"timeout":"30s"}`,
	})
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)
	e := newLoadedEngine(t, store)
	if _, err := e.Before(context.Background(), testSurface("x"), testMeta()); err != nil {
		t.Fatalf("Before: %v", err)
	}
	left := <-p.remaining
	if left < 25*time.Second || left > 30*time.Second {
		t.Errorf("Evaluate 父 deadline 剩余 %v, want ~30s（不能有 5s 截断）", left)
	}
}
