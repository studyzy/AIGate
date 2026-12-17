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

package proxy_test

// 本文件钉住「下游名 → 权限 → 分档候选 → 策略 → 凭据顺延 → 配额」解析链的行为，
// 以及预览与 /v1/models 的新契约。用例经真实 HTTP 或 Store 公开方法驱动，不碰内部实现。

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"aigate/internal/dto"
	"aigate/internal/model"
	"aigate/internal/proxy"
)

// mustCreateServiceModel 入库一个启用下游名（默认 decision 策略、空配置）。
// 空配置使 decision 策略在需要问决策模型时报错，正好用来钉住策略不变量的兜底口径。
func mustCreateServiceModel(t *testing.T, store *model.Store, name string) *model.AIModel {
	t.Helper()
	svc := &model.AIModel{
		Name:                name,
		Enabled:             true,
		RoutingStrategy:     "decision",
		RoutingStrategyArgs: "{}",
	}
	if err := store.CreateServiceModel(ctx(), svc); err != nil {
		t.Fatalf("create service model %q: %v", name, err)
	}
	return svc
}

// mustAddTarget 给下游名追加一条 global 关联边。
func mustAddTarget(t *testing.T, store *model.Store, serviceModelID, providerModelID uint, priority int) {
	t.Helper()
	tgt := &model.AIModelTarget{
		RouterID:   serviceModelID,
		UpstreamID: providerModelID,
		Scope:      model.RouterScopeGlobal,
		Priority:   priority,
		Enabled:    true,
	}
	if err := store.CreateAIModelTarget(ctx(), tgt); err != nil {
		t.Fatalf("create target: %v", err)
	}
}

// mustBindServiceModels 整体替换密钥绑定的下游名。
func mustBindServiceModels(t *testing.T, store *model.Store, keyID uint, ids ...uint) {
	t.Helper()
	if err := store.ReplaceKeyServiceModels(ctx(), keyID, ids); err != nil {
		t.Fatalf("bind service models: %v", err)
	}
}

// 归一化后的 name_key 是数据面唯一匹配键：大小写与 '/'、':' 的差异在归一化阶段消除。
func TestLookupServiceModelNameKeyExact(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	pm := mustCreateProviderModel(t, e.store, newProviderModel("upstream-a", e.upstream.URL))
	svc := mustCreateServiceModel(t, e.store, "A/B")
	mustAddTarget(t, e.store, svc.ID, pm.ID, 0)
	key, _ := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, svc.ID)

	if svc.NameKey != "a-b" {
		t.Fatalf("name_key = %q, want a-b", svc.NameKey)
	}
	for _, requested := range []string{"A/B", "a-b", "  A/B  "} {
		got, candidates, err := e.store.LookupServiceModel(ctx(), key, requested)
		if err != nil {
			t.Fatalf("LookupServiceModel(%q): %v", requested, err)
		}
		if got.ID != svc.ID || got.NameKey != "a-b" {
			t.Fatalf("LookupServiceModel(%q) = %+v, want service model %d", requested, got, svc.ID)
		}
		if len(candidates) != 1 || candidates[0].ProviderModelID != pm.ID {
			t.Fatalf("candidates = %+v, want exactly the target %d", candidates, pm.ID)
		}
	}
	if _, _, err := e.store.LookupServiceModel(ctx(), key, "does-not-exist"); !errors.Is(err, model.ErrUnknownModel) {
		t.Fatalf("unknown name error = %v, want ErrUnknownModel", err)
	}
}

// 名字存在但密钥未绑定：权限错误，不能继续取候选。
func TestLookupServiceModelPermission(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	pm := mustCreateProviderModel(t, e.store, newProviderModel("upstream-a", e.upstream.URL))
	svc := mustCreateServiceModel(t, e.store, "svc-a")
	mustAddTarget(t, e.store, svc.ID, pm.ID, 0)
	key, _ := mustCreateKey(t, e.store, e.user.ID, 0)

	if _, _, err := e.store.LookupServiceModel(ctx(), key, "svc-a"); !errors.Is(err, model.ErrModelNotAllowed) {
		t.Fatalf("unbound error = %v, want ErrModelNotAllowed", err)
	}
}

// 请求未指定 model：不再有 primary 兜底。
func TestLookupServiceModelRequiresModel(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	key, _ := mustCreateKey(t, e.store, e.user.ID, 0)
	for _, requested := range []string{"", "   "} {
		if _, _, err := e.store.LookupServiceModel(ctx(), key, requested); !errors.Is(err, model.ErrModelRequired) {
			t.Fatalf("LookupServiceModel(%q) error = %v, want ErrModelRequired", requested, err)
		}
	}
}

// 停用的下游名表现为「未知模型」，而不是「候选为空」。
func TestDisabledServiceModelIsUnknown(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	pm := mustCreateProviderModel(t, e.store, newProviderModel("upstream-a", e.upstream.URL))
	svc := mustCreateServiceModel(t, e.store, "svc-a")
	mustAddTarget(t, e.store, svc.ID, pm.ID, 0)
	key, _ := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, svc.ID)

	if _, err := e.store.UpdateServiceModel(ctx(), svc.ID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable service model: %v", err)
	}
	if _, _, err := e.store.LookupServiceModel(ctx(), key, "svc-a"); !errors.Is(err, model.ErrUnknownModel) {
		t.Fatalf("disabled service model error = %v, want ErrUnknownModel", err)
	}
}

// 通配绑定（service_model_id = 0）跳过逐条绑定计数，但仍受下游名启用状态约束。
func TestLookupServiceModelAllModelsBinding(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	pm := mustCreateProviderModel(t, e.store, newProviderModel("upstream-a", e.upstream.URL))
	svcA := mustCreateServiceModel(t, e.store, "svc-a")
	mustAddTarget(t, e.store, svcA.ID, pm.ID, 0)
	svcB := mustCreateServiceModel(t, e.store, "svc-b")
	mustAddTarget(t, e.store, svcB.ID, pm.ID, 0)
	key, _ := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, 0)

	got, candidates, err := e.store.LookupServiceModel(ctx(), key, "svc-b")
	if err != nil {
		t.Fatalf("LookupServiceModel(svc-b): %v", err)
	}
	if got.ID != svcB.ID || len(candidates) != 1 || candidates[0].ProviderModelID != pm.ID {
		t.Fatalf("LookupServiceModel(svc-b) = %+v / %+v, want svc %d with target %d",
			got, candidates, svcB.ID, pm.ID)
	}

	if _, err := e.store.UpdateServiceModel(ctx(), svcB.ID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable service model: %v", err)
	}
	if _, _, err := e.store.LookupServiceModel(ctx(), key, "svc-b"); !errors.Is(err, model.ErrUnknownModel) {
		t.Fatalf("disabled service model error = %v, want ErrUnknownModel", err)
	}
}

// 五条错误文案（Spec §7 旧→新映射）逐条钉住。
func TestErrorMessages(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	pm := mustCreateProviderModel(t, e.store, newProviderModel("up-a", e.upstream.URL))
	svc := mustCreateServiceModel(t, e.store, "svc-a")
	var targetID uint
	tgt := &model.AIModelTarget{
		RouterID: svc.ID, UpstreamID: pm.ID,
		Scope: model.RouterScopeGlobal, Enabled: true,
	}
	if err := e.store.CreateAIModelTarget(ctx(), tgt); err != nil {
		t.Fatalf("create target: %v", err)
	}
	targetID = tgt.ID
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)

	t.Run("model is required", func(t *testing.T) {
		resp := e.postChat(t, token, userOnlyBody, nil)
		assertErrorResponse(t, resp, http.StatusBadRequest, "model is required")
	})
	t.Run("unknown model", func(t *testing.T) {
		resp := e.postChat(t, token, reqWithModel("nope"), nil)
		assertErrorResponse(t, resp, http.StatusBadRequest, "unknown model")
	})
	mustBindServiceModels(t, e.store, key.ID, svc.ID)

	other := mustCreateServiceModel(t, e.store, "svc-b")
	mustAddTarget(t, e.store, other.ID, pm.ID, 0)
	t.Run("model not allowed for this key", func(t *testing.T) {
		resp := e.postChat(t, token, reqWithModel("svc-b"), nil)
		assertErrorResponse(t, resp, http.StatusBadRequest, "model not allowed for this key")
	})

	if _, err := e.store.UpdateAIModelTarget(ctx(), targetID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable target: %v", err)
	}
	t.Run("no available upstream model for this model", func(t *testing.T) {
		resp := e.postChat(t, token, reqWithModel("svc-a"), nil)
		assertErrorResponse(t, resp, http.StatusBadRequest, "no available upstream model for this model")
	})
	if _, err := e.store.UpdateAIModelTarget(ctx(), targetID, map[string]any{"enabled": true}); err != nil {
		t.Fatalf("enable target: %v", err)
	}

	if _, err := e.store.UpdateCredential(ctx(), pm.CredentialID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable credential: %v", err)
	}
	t.Run("internal server error", func(t *testing.T) {
		resp := e.postChat(t, token, reqWithModel("svc-a"), nil)
		assertErrorResponse(t, resp, http.StatusInternalServerError, "internal server error")
	})
	if got := e.rec.Calls(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0 on all five error paths", got)
	}
}

// 首选目标的凭据不可用 → 顺延下一个候选；全部候选都不可用才 500。
func TestCredentialFailureAdvancesToNextCandidate(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	first := mustCreateProviderModel(t, e.store, newProviderModel("up-first", e.upstream.URL))
	second := mustCreateProviderModel(t, e.store, newProviderModel("up-second", e.upstream.URL))
	svc := mustCreateServiceModel(t, e.store, "svc")
	mustAddTarget(t, e.store, svc.ID, first.ID, 0)
	mustAddTarget(t, e.store, svc.ID, second.ID, 1)
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, svc.ID)

	if _, err := e.store.UpdateCredential(ctx(), first.CredentialID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable first credential: %v", err)
	}
	resp := e.postChat(t, token, reqWithModel("svc"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	if got := e.rec.Body()["model"]; got != "up-second" {
		t.Fatalf("upstream model = %v, want up-second (credential failure must advance)", got)
	}
	if got := resp.Header.Get("X-AIGate-Routed-Model"); got != "up-second" {
		t.Fatalf("routed header = %q, want up-second", got)
	}

	if _, err := e.store.UpdateCredential(ctx(), second.CredentialID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable second credential: %v", err)
	}
	resp = e.postChat(t, token, reqWithModel("svc"), nil)
	assertErrorResponse(t, resp, http.StatusInternalServerError, "internal server error")
}

// chat 入口与决策入口的候选集互为补集。
func TestCandidateKindComplement(t *testing.T) {
	a := newAutoEnv(t, respondConstantJSON(http.StatusOK,
		`{"model":"decider","answers":[],"usage":{"input_tokens":5,"output_tokens":0}}`))
	chat := a.mustCreateChatModel(t, "chat-up")
	decider := a.mustCreateDecisionModel(t, "decider")
	svc := mustCreateServiceModel(t, a.store, "combo")
	mustAddTarget(t, a.store, svc.ID, chat.ID, 0)
	mustAddTarget(t, a.store, svc.ID, decider.ID, 1)
	key, token := mustCreateKey(t, a.store, a.user.ID, 0)
	mustBindServiceModels(t, a.store, key.ID, svc.ID)

	resp := a.postChat(t, token, reqWithModel("combo"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	if got := a.rec.Body()["model"]; got != "chat-up" {
		t.Fatalf("chat upstream model = %v, want chat-up", got)
	}
	if got := resp.Header.Get("X-AIGate-Routed-Model"); got != "chat-up" {
		t.Fatalf("routed header = %q, want chat-up", got)
	}
	if got := a.decRec.Calls(); got != 0 {
		t.Fatalf("decision upstream calls = %d, want 0 for chat ingress", got)
	}

	body := `{"model":"combo","input":"hello",` +
		`"questions":[{"type":"predicate","name":"reachable","instructions":"Is it reachable?"}]}`
	resp = a.postDecision(t, "/v1/decisions", token, body)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	if got := a.decRec.Calls(); got != 1 {
		t.Fatalf("decision upstream calls = %d, want 1 for decision ingress", got)
	}
	if got := a.rec.Calls(); got != 1 {
		t.Fatalf("chat upstream calls = %d, want 1 (unchanged by decision request)", got)
	}
}

// /v1/models 只列该密钥绑定的下游名，不再注入 auto 伪模型。
func TestV1ModelsNoAuto(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	pm := mustCreateProviderModel(t, e.store, newProviderModel("up-a", e.upstream.URL))
	svc := mustCreateServiceModel(t, e.store, "Public-A")
	mustAddTarget(t, e.store, svc.ID, pm.ID, 0)
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, svc.ID)

	resp := e.getModels(t, token)
	assertStatus(t, resp, http.StatusOK)
	var payload struct {
		Data []map[string]any `json:"data"`
	}
	body := readBody(t, resp)
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("decode models payload: %v", err)
	}
	if len(payload.Data) != 1 || payload.Data[0]["id"] != "Public-A" {
		t.Fatalf("/v1/models = %s, want exactly the bound service model name", body)
	}
	if strings.Contains(body, `"auto"`) {
		t.Fatalf("/v1/models must not list auto: %s", body)
	}
	resp = e.postChat(t, token, reqWithModel("Public-A"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	if got := resp.Header.Get("X-AIGate-Router-Id"); got != "" { // renamed:asserts-absence
		t.Fatalf("the retired router-id header must be gone, got %q", got) // renamed:asserts-absence
	}
	if got := resp.Header.Get("X-AIGate-Routed-Model"); got != "up-a" {
		t.Fatalf("X-AIGate-Routed-Model = %q, want selected upstream model_id up-a", got)
	}
}

// 预览结果的新契约：service_model_id / provider_model_id，无 router_id / ai_model_id / fallback。 // renamed:asserts-absence
func TestPreviewResultContract(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	pm := mustCreateProviderModel(t, e.store, newProviderModel("up-a", e.upstream.URL))
	svc := mustCreateServiceModel(t, e.store, "svc-a")
	mustAddTarget(t, e.store, svc.ID, pm.ID, 0)
	key, _ := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, svc.ID)

	h := proxy.NewHandler(e.store, e.usage, 429)
	out, err := h.Preview(ctx(), svc.ID, key.ID, map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if out.ServiceModelID != svc.ID || out.ProviderModelID != pm.ID || out.Strategy != "decision" {
		t.Fatalf("Preview = %+v, want service_model_id=%d provider_model_id=%d strategy=decision",
			out, svc.ID, pm.ID)
	}
	if out.ModelID != "up-a" || out.Cause != "single_candidate" {
		t.Fatalf("Preview = %+v, want upstream model up-a / single_candidate", out)
	}
	var _ dto.RouterPreviewResult = out
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal preview: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(b, &fields); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	for _, k := range []string{"service_model_id", "provider_model_id"} {
		if _, ok := fields[k]; !ok {
			t.Fatalf("preview json lacks %q: %s", k, b)
		}
	}
	for _, k := range []string{"router_id", "ai_model_id", "fallback"} { // renamed:asserts-absence
		if _, ok := fields[k]; ok {
			t.Fatalf("preview json must not carry %q: %s", k, b)
		}
	}
}

// 决策协议候选的下游名（/v1/decisions 的正常形态）也必须能预览：
// 预览契约里没有入口 kind，不能因硬编码 chat 过滤而误报「没有可路由候选」。
func TestPreviewDecisionOnlyServiceModel(t *testing.T) {
	a := newAutoEnv(t, respondConstantJSON(http.StatusOK,
		`{"model":"decider","answers":[],"usage":{"input_tokens":5,"output_tokens":0}}`))
	first := a.mustCreateDecisionModel(t, "decider-one")
	second := a.mustCreateDecisionModel(t, "decider-two")
	svc := a.mustCreateService(t, "decision-svc", 999999)
	a.addTarget(t, svc, first.ID, 0)
	a.addTarget(t, svc, second.ID, 1)
	key, _ := a.bindKey(t, svc.ID)

	h := proxy.NewHandler(a.store, a.usage, 429)
	out, err := h.Preview(ctx(), svc.ID, key.ID, map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if err != nil {
		t.Fatalf("Preview on a decision-only service model must succeed: %v", err)
	}
	if out.ServiceModelID != svc.ID || out.ProviderModelID != first.ID || out.ModelID != "decider-one" {
		t.Fatalf("Preview = %+v, want the first decision-protocol candidate", out)
	}
}

// TestPreviewResolvesDownCandidate 覆盖预览与数据面一致的递归解析：
// svc 的候选是 down 行（downB → upP）时，预览报告最终 up 的 provider_model_id / model_id，
// 而不是 down 行的空 model_id；Cause 是外层策略的判定原因，内层原因记在 Detail["down_cause"]。
func TestPreviewResolvesDownCandidate(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	up := mustCreateProviderModel(t, e.store, newProviderModel("final-up-model", e.upstream.URL))

	downB := mustCreateDown(t, e.store, "down-b")
	mustAddTarget(t, e.store, downB.ID, up.ID, 0)
	svc := mustCreateDown(t, e.store, "svc-a")
	mustAddTarget(t, e.store, svc.ID, downB.ID, 0)
	key, _ := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, svc.ID)

	h := proxy.NewHandler(e.store, e.usage, 429)
	out, err := h.Preview(ctx(), svc.ID, key.ID, map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if out.ServiceModelID != svc.ID || out.Strategy != "simple-shuffle" {
		t.Fatalf("Preview = %+v, want service_model_id=%d simple-shuffle", out, svc.ID)
	}
	if out.ProviderModelID != up.ID || out.ModelID != "final-up-model" || out.ModelName != "name-final-up-model" {
		t.Fatalf("Preview = %+v, want final up row %d / final-up-model", out, up.ID)
	}
	if out.Cause != "single_candidate" {
		t.Fatalf("Cause = %q, want outer single_candidate", out.Cause)
	}
	if out.Detail["down_cause"] != "single_candidate" {
		t.Fatalf("Detail = %+v, want down_cause=single_candidate", out.Detail)
	}
}

// ---------------------------------------------------------------------------
// 递归解析（down 候选 → 二次路由）
// ---------------------------------------------------------------------------

// mustCreateDown 入库一个启用下游模型（simple-shuffle：单候选即选中，不调决策模型）。
func mustCreateDown(t *testing.T, store *model.Store, name string) *model.AIModel {
	t.Helper()
	svc := &model.AIModel{
		Name:                name,
		Enabled:             true,
		RoutingStrategy:     "simple-shuffle",
		RoutingStrategyArgs: "{}",
	}
	if err := store.CreateServiceModel(ctx(), svc); err != nil {
		t.Fatalf("create downstream model %q: %v", name, err)
	}
	return svc
}

// TestResolveRecursiveDownCandidate：downA → downB → upP，请求 downA 必须打到 upP 的上游。
// 响应体 model 回显最外层下游名 downA，X-AIGate-Routed-Model 回告最终 up 的 model_id。
func TestResolveRecursiveDownCandidate(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	up := mustCreateProviderModel(t, e.store, newProviderModel("final-up-model", e.upstream.URL))

	downB := mustCreateDown(t, e.store, "down-b")
	mustAddTarget(t, e.store, downB.ID, up.ID, 0)
	downA := mustCreateDown(t, e.store, "down-a")
	mustAddTarget(t, e.store, downA.ID, downB.ID, 0)

	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, downA.ID)

	resp := e.postChat(t, token, reqWithModel("down-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	body := readBody(t, resp)
	if got := e.rec.Calls(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1 (downA→downB→upP)", got)
	}
	if got := e.rec.Body()["model"]; got != "final-up-model" {
		t.Fatalf("upstream model = %v, want final-up-model", got)
	}
	if got := resp.Header.Get("X-AIGate-Routed-Model"); got != "final-up-model" {
		t.Fatalf("X-AIGate-Routed-Model = %q, want final-up-model", got)
	}
	if !strings.Contains(body, `"model":"down-a"`) {
		t.Fatalf("response body must echo the outermost downstream name down-a: %s", body)
	}
}

// TestResolveDownCandidateKeepsOuterCause：down 候选递归解析命中后，
// 路由器层报告的 cause 仍是外层 hop 的判定原因（single_candidate），不被内层覆盖；
// 内层原因单独保留在 Detail["down_cause"]。多跳 downA → downB → upP 时，
// Preview 暴露外层 cause 与 Detail["down_cause"]。
func TestResolveDownCandidateKeepsOuterCause(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	up := mustCreateProviderModel(t, e.store, newProviderModel("final-up-model", e.upstream.URL))

	downB := mustCreateDown(t, e.store, "down-b")
	mustAddTarget(t, e.store, downB.ID, up.ID, 0)
	downA := mustCreateDown(t, e.store, "down-a")
	mustAddTarget(t, e.store, downA.ID, downB.ID, 0)
	key, _ := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, downA.ID)

	h := proxy.NewHandler(e.store, e.usage, 429)
	out, err := h.Preview(ctx(), downA.ID, key.ID, map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if out.ProviderModelID != up.ID || out.ModelID != "final-up-model" {
		t.Fatalf("Preview = %+v, want final up %d / final-up-model", out, up.ID)
	}
	if out.Cause != "single_candidate" {
		t.Fatalf("router cause = %q, want outer single_candidate", out.Cause)
	}
	if out.Detail["down_cause"] != "single_candidate" {
		t.Fatalf("Detail = %+v, want inner cause recorded in down_cause", out.Detail)
	}
}

// TestResolveRoutingLoopFails：downA → downB → downA 成环必须 400 且报 routing loop detected。
func TestResolveRoutingLoopFails(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	downA := mustCreateDown(t, e.store, "down-a")
	downB := mustCreateDown(t, e.store, "down-b")
	mustAddTarget(t, e.store, downA.ID, downB.ID, 0)
	mustAddTarget(t, e.store, downB.ID, downA.ID, 0)

	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, downA.ID)

	resp := e.postChat(t, token, reqWithModel("down-a"), nil)
	assertErrorResponse(t, resp, http.StatusBadRequest, "routing loop detected")
	if got := e.rec.Calls(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0 on a routing loop", got)
	}
}

// TestResolveSelfLoopFails：downA → downA（router_id == upstream_id 的自环）同样必须 400。
func TestResolveSelfLoopFails(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	downA := mustCreateDown(t, e.store, "down-self")
	mustAddTarget(t, e.store, downA.ID, downA.ID, 0)

	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, downA.ID)

	resp := e.postChat(t, token, reqWithModel("down-self"), nil)
	assertErrorResponse(t, resp, http.StatusBadRequest, "routing loop detected")
	if got := e.rec.Calls(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0 on a self loop", got)
	}
}

// TestResolveDepthLimitFails：超过 4 层的链（depth 上限 4）必须 400 且报 routing depth limit exceeded。
func TestResolveDepthLimitFails(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	up := mustCreateProviderModel(t, e.store, newProviderModel("deep-up", e.upstream.URL))

	// down 链：d1 → d2 → d3 → d4 → d5 → d6 → up。
	// 根请求 depth=0；递归到 d5 时 depth=4，再往下取 d6 需要 depth+1=5 > 4 → 超限。
	prev := up.ID
	names := []string{"d6", "d5", "d4", "d3", "d2", "d1"}
	var rootID uint
	for _, name := range names {
		d := mustCreateDown(t, e.store, name)
		mustAddTarget(t, e.store, d.ID, prev, 0)
		prev = d.ID
		rootID = d.ID
	}

	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, rootID)

	resp := e.postChat(t, token, reqWithModel("d1"), nil)
	assertErrorResponse(t, resp, http.StatusBadRequest, "routing depth limit exceeded")
	if got := e.rec.Calls(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0 on a depth overflow", got)
	}
}

// TestResolveFallbackReachesDownCandidate：外层候选 [upA(启用 fallback 且失败), downB]，
// upA 失败后兜底链必须能把 downB 递归解析成它自己的 up 目标并实际打到它。
func TestResolveFallbackReachesDownCandidate(t *testing.T) {
	e, upA, upB := newResilienceEnv(t, failAll(http.StatusServiceUnavailable, "primary down"), failThenSucceed(0, 0))
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("primary-up", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	backup := mustCreateProviderModel(t, e.store, newProviderModel("backup-up", upB.URL()))

	downB := mustCreateDown(t, e.store, "down-b")
	mustAddTarget(t, e.store, downB.ID, backup.ID, 0)
	outer := mustAddCandidateService(t, e.store, "outer-svc")
	mustAddTarget(t, e.store, outer.ID, pm.ID, 0)
	mustAddTarget(t, e.store, outer.ID, downB.ID, 1)
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, outer.ID)

	resp := e.postChat(t, token, reqWithModel("outer-svc"), nil)
	assertStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("X-AIGate-Fallback-Model"); got != "backup-up" {
		t.Fatalf("X-AIGate-Fallback-Model = %q, want backup-up (down fallback must resolve to its up target)", got)
	}
	_ = readBody(t, resp)
	if upB.CallsFor("backup-up") != 1 {
		t.Fatalf("downB's up calls = %d, want 1", upB.CallsFor("backup-up"))
	}
}

// TestResolveRecursiveHopIgnoresKeyScopedEdge：递归到 downB 时不按请求密钥匹配 key 级边，
// 只看 global 档；否则未绑定 downB 的密钥也能通过 downB 的 key 级边转发。
func TestResolveRecursiveHopIgnoresKeyScopedEdge(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	keyScopedUp := mustCreateProviderModel(t, e.store, newProviderModel("key-scoped-up", e.upstream.URL))
	globalUp := mustCreateProviderModel(t, e.store, newProviderModel("global-up", e.upstream.URL))

	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	downB := mustCreateDown(t, e.store, "down-b")
	// key 级边优先级更高，但递归跳转必须忽略它。
	kt := &model.AIModelTarget{
		RouterID: downB.ID, UpstreamID: keyScopedUp.ID,
		Scope: model.RouterScopeKey, ScopeID: key.ID, Priority: 0, Enabled: true,
	}
	if err := e.store.CreateAIModelTarget(ctx(), kt); err != nil {
		t.Fatalf("create key-scoped target: %v", err)
	}
	mustAddTarget(t, e.store, downB.ID, globalUp.ID, 1)

	downA := mustCreateDown(t, e.store, "down-a")
	mustAddTarget(t, e.store, downA.ID, downB.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, downA.ID)

	resp := e.postChat(t, token, reqWithModel("down-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	if got := e.rec.Body()["model"]; got != "global-up" {
		t.Fatalf("upstream model = %v, want global-up (key-scoped edge must be ignored on recursive hop)", got)
	}
}

// TestResolveEmptyDownCandidateFallsThrough：外层 [downB(无可用候选), upP] 应跳过空的 down 候选，
// 用 upP 成功，而不是整单 400。
func TestResolveEmptyDownCandidateFallsThrough(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	upP := mustCreateProviderModel(t, e.store, newProviderModel("fallthrough-up", e.upstream.URL))
	downB := mustCreateDown(t, e.store, "down-empty")

	outer := mustAddCandidateService(t, e.store, "outer-empty")
	mustAddTarget(t, e.store, outer.ID, downB.ID, 0)
	mustAddTarget(t, e.store, outer.ID, upP.ID, 1)
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, outer.ID)

	resp := e.postChat(t, token, reqWithModel("outer-empty"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	if got := e.rec.Body()["model"]; got != "fallthrough-up" {
		t.Fatalf("upstream model = %v, want fallthrough-up (empty down candidate must fall through)", got)
	}
}

// TestResolveFallbackDownOnAnthropicIngress：/v1/messages 入口的主候选（Anthropic 直通模型）失败后，
// 兜底到 down 候选时按 Anthropic 入口的进入形态（kind + 转换后的 OpenAI 请求体）解析并成功返回。
func TestResolveFallbackDownOnAnthropicIngress(t *testing.T) {
	e, upA, upB := newResilienceEnv(t, failAll(http.StatusServiceUnavailable, "primary down"), failThenSucceed(0, 0))
	primary := mustCreateProviderModel(t, e.store, withCompat(
		newAnthropicProviderModel("mock-primary", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	backup := mustCreateProviderModel(t, e.store, newProviderModel("anthropic-down-up", upB.URL()))

	downB := mustCreateDown(t, e.store, "down-b")
	mustAddTarget(t, e.store, downB.ID, backup.ID, 0)
	outer := mustAddCandidateService(t, e.store, "outer-svc")
	mustAddTarget(t, e.store, outer.ID, primary.ID, 0)
	mustAddTarget(t, e.store, outer.ID, downB.ID, 1)
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, outer.ID)

	resp := e.postMessagesAPIKey(t, token, anthropicReq("outer-svc", 64))
	assertStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("X-AIGate-Fallback-Model"); got != "anthropic-down-up" {
		t.Fatalf("X-AIGate-Fallback-Model = %q, want anthropic-down-up (down fallback must resolve on anthropic ingress)", got)
	}
	_ = readBody(t, resp)
	if upB.CallsFor("anthropic-down-up") != 1 {
		t.Fatalf("downB's up calls = %d, want 1", upB.CallsFor("anthropic-down-up"))
	}
}
