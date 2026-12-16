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

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aigate/internal/billing"
	"aigate/internal/model"
	"aigate/internal/proxy"
	"aigate/internal/routemetrics"
)

// ---------------------------------------------------------------------------
// 路由策略夹具
// ---------------------------------------------------------------------------

// autoEnv 在标准 env 之上提供策略用例所需的专属构造：
// 一个决策协议上游、一个 chat 上游、以及价格来源装配。
type autoEnv struct {
	*env
	// decision 是决策模型上游（记录请求并按 resp 应答）。
	decision *httptest.Server
	decRec   *upstreamRequest
}

// newAutoEnv 组装策略用例夹具。decisionRespond 为 nil 时决策上游返回一个
// 固定指向 "chosen" 的合法应答。
func newAutoEnv(t *testing.T, decisionRespond func(http.ResponseWriter, *http.Request)) *autoEnv {
	t.Helper()
	if decisionRespond == nil {
		decisionRespond = respondConstantJSON(http.StatusOK,
			`{"model":"decider","answers":[{"type":"choice","name":"auto","choice":"chosen-model"}]}`)
	}
	e := newEnv(t, respondConstantJSON(http.StatusOK,
		`{"id":"chatcmpl","object":"chat.completion","model":"upstream","choices":[`+
			`{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],`+
			`"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))

	decSrv, decRec := startUpstream(t, decisionRespond)

	return &autoEnv{env: e, decision: decSrv, decRec: decRec}
}

// serviceConfig 是一份 decision 策略配置（阈值与旧 auto 路由默认值一致）。
func serviceConfig(decisionModelID uint) map[string]any {
	return map[string]any{
		"decision_model_id":     decisionModelID,
		"max_candidates":        8,
		"max_short_tokens":      200,
		"max_context_tokens":    8000,
		"max_chars":             8000,
		"timeout_ms":            2000,
		"cooldown_seconds":      30,
		"short_circuit_enabled": true,
	}
}

// mustCreateRoutedService 入库一个启用下游名并写入策略配置。
func (a *autoEnv) mustCreateRoutedService(t *testing.T, name string, cfg map[string]any) *model.ServiceModel {
	t.Helper()
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal service config: %v", err)
	}
	svc := &model.ServiceModel{
		Name:                name,
		Enabled:             true,
		RoutingStrategy:     "decision",
		RoutingStrategyArgs: string(b),
	}
	if err := a.store.CreateServiceModel(ctx(), svc); err != nil {
		t.Fatalf("create service model: %v", err)
	}
	return svc
}

// mustCreateService 按默认配置建下游名（决策模型 ID 由调用方给出）。
func (a *autoEnv) mustCreateService(t *testing.T, name string, decisionModelID uint) *model.ServiceModel {
	t.Helper()
	return a.mustCreateRoutedService(t, name, serviceConfig(decisionModelID))
}

// updateServiceConfig 改一份下游策略配置（合并到现有 JSON）。
func (a *autoEnv) updateServiceConfig(t *testing.T, svc *model.ServiceModel, patch map[string]any) {
	t.Helper()
	var cfg map[string]any
	if err := json.Unmarshal([]byte(svc.RoutingStrategyArgs), &cfg); err != nil {
		t.Fatalf("parse service config: %v", err)
	}
	for k, v := range patch {
		cfg[k] = v
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal service config: %v", err)
	}
	if _, err := a.store.UpdateServiceModel(ctx(), svc.ID,
		map[string]any{"routing_strategy_args": string(b)}); err != nil {
		t.Fatalf("update service config: %v", err)
	}
	svc.RoutingStrategyArgs = string(b)
}

// addTarget 给下游名追加一条 global 边。
func (a *autoEnv) addTarget(t *testing.T, svc *model.ServiceModel, providerModelID uint, priority int) {
	t.Helper()
	mustAddTarget(t, a.store, svc.ID, providerModelID, priority)
}

// bindKey 建一个只绑定给定下游名的密钥。
func (a *autoEnv) bindKey(t *testing.T, ids ...uint) (*model.APIKey, string) {
	t.Helper()
	key, token := mustCreateKey(t, a.store, a.user.ID, 0)
	mustBindServiceModels(t, a.store, key.ID, ids...)
	return key, token
}

// mustCreateDecisionModel 入库一个决策协议模型（指向决策上游）。
func (a *autoEnv) mustCreateDecisionModel(t *testing.T, modelID string) *model.ProviderModel {
	t.Helper()
	m := &model.ProviderModel{
		Provider:          "mock-decider",
		ModelID:           modelID,
		ModelName:         "name-" + modelID,
		URL:               a.decision.URL + "/v1",
		ModelType:         model.ModelTypeDecisions,
		CustomHTTPHeaders: "",
		QuotaDay:          -1,
		Enabled:           true,
	}
	return mustCreateProviderModel(t, a.store, m)
}

// mustCreateChatModel 入库一个 chat 模型（指向同一个 mock 上游）。
func (a *autoEnv) mustCreateChatModel(t *testing.T, modelID string) *model.ProviderModel {
	t.Helper()
	return mustCreateProviderModel(t, a.store, newProviderModel(modelID, a.upstream.URL+"/v1"))
}

// autoPriceTime 是价目快照的生效时刻：取一个过去的固定时间，确保"当前"必然取到它。
func autoPriceTime() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }

// addPrice 给模型追加一份价目快照（输入与输出同价，便于比较；单价为每百万 token 的纳元数）。
func (a *autoEnv) addPrice(t *testing.T, aiModelID uint, priceNanos int64) {
	t.Helper()
	p := &model.AIModelPrice{
		ProviderModelID: aiModelID,
		Currency:        "CNY",
		EffectiveAt:     autoPriceTime(),
		PeakHours:       "{}",
		BaseInputNanos:  priceNanos,
		BaseOutputNanos: priceNanos,
	}
	if err := a.store.CreateProviderModelPrice(ctx(), p, nil); err != nil {
		t.Fatalf("create model price: %v", err)
	}
}

// multiTurnBody 是不含简单信号、多轮对话的请求体（必须询问决策模型）。
const multiTurnBody = `{"model":"%s","messages":[` +
	`{"role":"user","content":"analyze this distributed system"},` +
	`{"role":"assistant","content":"sure"},` +
	`{"role":"user","content":"why did that fail?"}]}`

// ---------------------------------------------------------------------------
// 用例
// ---------------------------------------------------------------------------

// 单候选：不调决策模型，直接用该候选（省一次决策费用）。
func TestChain_SingleCandidateSkipsDecision(t *testing.T) {
	a := newAutoEnv(t, nil)
	decider := a.mustCreateDecisionModel(t, "decider")
	only := a.mustCreateChatModel(t, "only-model")
	svc := a.mustCreateService(t, "svc", decider.ID)
	a.addTarget(t, svc, only.ID, 0)
	_, token := a.bindKey(t, svc.ID)

	resp := a.postChat(t, token, reqWithModel("svc"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	if got := a.decRec.Calls(); got != 0 {
		t.Fatalf("decision model calls = %d, want 0 for a single candidate", got)
	}
	if got := a.rec.Body()["model"]; got != "only-model" {
		t.Fatalf("upstream model = %v, want only-model", got)
	}
	if routed := resp.Header.Get("X-AIGate-Routed-Model"); routed != "only-model" {
		t.Fatalf("routed header = %q, want only-model", routed)
	}
}

// 决策路径：不短路（无简单信号），问决策模型并按其选择转发。
func TestChain_DecisionPicksModel(t *testing.T) {
	a := newAutoEnv(t, nil)
	decider := a.mustCreateDecisionModel(t, "decider")
	cheap := a.mustCreateChatModel(t, "cheap-model")
	strong := a.mustCreateChatModel(t, "chosen-model")
	a.addPrice(t, cheap.ID, 100)
	a.addPrice(t, strong.ID, 10_000)
	svc := a.mustCreateService(t, "svc", decider.ID)
	a.addTarget(t, svc, cheap.ID, 0)
	a.addTarget(t, svc, strong.ID, 1)
	_, token := a.bindKey(t, svc.ID)

	resp := a.postChat(t, token, strings.Replace(multiTurnBody, "%s", "svc", 1), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)

	if a.decRec.Calls() != 1 {
		t.Fatalf("decision calls = %d, want 1", a.decRec.Calls())
	}
	if got := a.rec.Body()["model"]; got != "chosen-model" {
		t.Fatalf("upstream model = %v, want chosen-model", got)
	}
	if routed := resp.Header.Get("X-AIGate-Routed-Model"); routed != "chosen-model" {
		t.Fatalf("routed header = %q, want chosen-model", routed)
	}
	// 题面只写相对档位，不写绝对价格数字（决策模型对绝对单价没有校准能力）。
	raw := string(a.decRec.RawBody())
	if strings.Contains(raw, "10000") {
		t.Fatalf("decision prompt must not carry absolute prices: %s", raw)
	}
	choices := decisionChoices(t, a.decRec.RawBody())
	if got := choices["cheap-model"]; !strings.Contains(got, "cheapest") {
		t.Fatalf("cheap-model description = %q, want it described as cheapest", got)
	}
	if got := choices["chosen-model"]; !strings.Contains(got, "most expensive") {
		t.Fatalf("chosen-model description = %q, want it described as most expensive", got)
	}
}

// decisionChoices 从决策上游收到的题面里取出 choice 选项（键 = 候选键，值 = 描述）。
func decisionChoices(t *testing.T, raw []byte) map[string]string {
	t.Helper()
	var body struct {
		Questions []struct {
			Choices []struct {
				Value       string `json:"value"`
				Description string `json:"description"`
			} `json:"choices"`
		} `json:"questions"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode decision request: %v (raw=%s)", err, raw)
	}
	if len(body.Questions) == 0 || len(body.Questions[0].Choices) == 0 {
		t.Fatalf("decision request carries no choices: %s", raw)
	}
	out := make(map[string]string, len(body.Questions[0].Choices))
	for _, c := range body.Questions[0].Choices {
		out[c.Value] = c.Description
	}
	return out
}

// 短路路径：命中简单信号且是单轮短消息 → 不问决策模型，直接选最便宜的。
func TestChain_ShortCircuitPicksCheapest(t *testing.T) {
	a := newAutoEnv(t, nil)
	decider := a.mustCreateDecisionModel(t, "decider")
	cheap := a.mustCreateChatModel(t, "cheap-model")
	pricey := a.mustCreateChatModel(t, "pricey-model")
	a.addPrice(t, cheap.ID, 100)
	a.addPrice(t, pricey.ID, 10_000)
	svc := a.mustCreateService(t, "svc", decider.ID)
	// priority 故意让贵的在前，验证短路按价格而不是候选顺序。
	a.addTarget(t, svc, pricey.ID, 0)
	a.addTarget(t, svc, cheap.ID, 1)
	_, token := a.bindKey(t, svc.ID)

	body := `{"model":"svc","messages":[{"role":"user","content":"把这句话翻译成英文"}]}`
	resp := a.postChat(t, token, body, nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)

	if got := a.decRec.Calls(); got != 0 {
		t.Fatalf("decision calls = %d, want 0 when short-circuiting", got)
	}
	if got := a.rec.Body()["model"]; got != "cheap-model" {
		t.Fatalf("upstream model = %v, want cheap-model (cheapest)", got)
	}
}

// 策略无法给出结论（决策模型不可用）→ 取 (priority, provider_model_id) 首个，请求照常成功。
func TestChain_StrategyErrorFallsBackToFirstCandidate(t *testing.T) {
	a := newAutoEnv(t, nil)
	early := a.mustCreateChatModel(t, "early-id")
	first := a.mustCreateChatModel(t, "later-id-first-priority")
	svc := a.mustCreateService(t, "svc", 999999) // 不存在的决策模型 → Select 报错
	a.addTarget(t, svc, early.ID, 1)
	a.addTarget(t, svc, first.ID, 0)
	_, token := a.bindKey(t, svc.ID)

	resp := a.postChat(t, token, strings.Replace(multiTurnBody, "%s", "svc", 1), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	if got := a.rec.Body()["model"]; got != "later-id-first-priority" {
		t.Fatalf("upstream model = %v, want first by (priority, provider_model_id)", got)
	}
	if routed := resp.Header.Get("X-AIGate-Routed-Model"); routed != "later-id-first-priority" {
		t.Fatalf("routed header = %q, want first candidate", routed)
	}
}

// 决策模型返回候选集之外的 choice → 兜底到首个候选，不能把请求打成错误。
func TestChain_FallbackOnUnknownChoice(t *testing.T) {
	a := newAutoEnv(t, respondConstantJSON(http.StatusOK,
		`{"model":"decider","answers":[{"type":"choice","name":"auto","choice":"does-not-exist"}]}`))
	decider := a.mustCreateDecisionModel(t, "decider")
	first := a.mustCreateChatModel(t, "first-model")
	other := a.mustCreateChatModel(t, "other-model")
	svc := a.mustCreateService(t, "svc", decider.ID)
	a.addTarget(t, svc, first.ID, 0)
	a.addTarget(t, svc, other.ID, 1)
	_, token := a.bindKey(t, svc.ID)

	resp := a.postChat(t, token, strings.Replace(multiTurnBody, "%s", "svc", 1), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	if got := a.rec.Body()["model"]; got != "first-model" {
		t.Fatalf("upstream model = %v, want first-model", got)
	}
}

// 决策调用必须记账（成本可查），但不能计入用户配额。
func TestChain_DecisionCallBilledButNotCountedTowardQuota(t *testing.T) {
	a := newAutoEnv(t, nil)
	decider := a.mustCreateDecisionModel(t, "decider")
	cheap := a.mustCreateChatModel(t, "cheap-model")
	strong := a.mustCreateChatModel(t, "chosen-model")
	svc := a.mustCreateService(t, "svc", decider.ID)
	a.addTarget(t, svc, cheap.ID, 0)
	a.addTarget(t, svc, strong.ID, 1)
	_, token := a.bindKey(t, svc.ID)

	resp := a.postChat(t, token, strings.Replace(multiTurnBody, "%s", "svc", 1), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	a.stopUsage()

	db := openReadDB(t, a.dsn)
	var rows []model.LLMUsageLog
	if err := db.Order("id ASC").Find(&rows).Error; err != nil {
		t.Fatalf("list usage logs: %v", err)
	}
	var counted, uncounted int
	for _, r := range rows {
		if r.CountsTowardQuota() {
			counted++
		} else {
			uncounted++
		}
	}
	// 决策调用一行（不计配额），最终请求一行（计配额）。
	if uncounted < 1 {
		t.Fatalf("expected at least one non-counted usage row, got %d (rows=%d)", uncounted, len(rows))
	}
	if counted < 1 {
		t.Fatalf("expected the forwarded request to be counted, got %d", counted)
	}
}

// 决策协议上游即使挂在同一个下游名下，也不能进 chat 入口的候选集。
func TestChain_ExcludesDecisionModelFromCandidates(t *testing.T) {
	a := newAutoEnv(t, nil)
	decider := a.mustCreateDecisionModel(t, "decider")
	only := a.mustCreateChatModel(t, "only-model")
	svc := a.mustCreateService(t, "svc", decider.ID)
	a.addTarget(t, svc, only.ID, 0)
	a.addTarget(t, svc, decider.ID, 1)
	_, token := a.bindKey(t, svc.ID)

	resp := a.postChat(t, token, reqWithModel("svc"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	if got := a.rec.Body()["model"]; got != "only-model" {
		t.Fatalf("upstream model = %v, want only-model", got)
	}
	if a.decRec.Calls() != 0 {
		t.Fatalf("decision model should not be called for a single remaining candidate")
	}
}

// 价格装配存在时，候选按价格排序参与短路选择。
func TestChain_PriceSourceWired(t *testing.T) {
	a := newAutoEnv(t, nil)
	decider := a.mustCreateDecisionModel(t, "decider")
	cheap := a.mustCreateChatModel(t, "cheap-model")
	pricey := a.mustCreateChatModel(t, "pricey-model")
	a.addPrice(t, cheap.ID, 100)
	a.addPrice(t, pricey.ID, 10_000)

	// 装配价目来源（与记账共用同一个 StoreSource）。
	src := billing.NewStoreSource(a.store)
	h := proxy.NewHandler(a.store, a.usage, 429)
	h.SetAutoPriceSource(src)

	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	a.server = srv
	a.client = srv.Client()

	svc := a.mustCreateService(t, "svc", decider.ID)
	a.addTarget(t, svc, pricey.ID, 0)
	a.addTarget(t, svc, cheap.ID, 1)
	_, token := a.bindKey(t, svc.ID)

	body := `{"model":"svc","messages":[{"role":"user","content":"请翻译这段话"}]}`
	resp := a.postChat(t, token, body, nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	if got := a.rec.Body()["model"]; got != "cheap-model" {
		t.Fatalf("upstream model = %v, want cheap-model by price", got)
	}
}

// max_candidates 必须真的生效：候选过多时按价格升序截断。
func TestChain_MaxCandidatesTruncates(t *testing.T) {
	a := newAutoEnv(t, nil)
	decider := a.mustCreateDecisionModel(t, "decider")
	svc := a.mustCreateService(t, "svc", decider.ID)
	a.updateServiceConfig(t, svc, map[string]any{"max_candidates": 2})

	// 5 个候选，价格递增：越靠后越贵，截断后只剩最便宜的两个。
	for i, id := range []string{"m1", "m2", "m3", "m4", "m5"} {
		m := a.mustCreateChatModel(t, id)
		a.addPrice(t, m.ID, int64(100*(i+1)))
		a.addTarget(t, svc, m.ID, i)
	}
	_, token := a.bindKey(t, svc.ID)

	resp := a.postChat(t, token, strings.Replace(multiTurnBody, "%s", "svc", 1), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)

	choices := decisionChoices(t, a.decRec.RawBody())
	if len(choices) != 2 {
		t.Fatalf("decision choices = %d, want 2 (truncated by max_candidates)", len(choices))
	}
	if _, ok := choices["m1"]; !ok {
		t.Fatalf("cheapest candidate m1 should survive truncation: %v", choices)
	}
	if _, ok := choices["m5"]; ok {
		t.Fatalf("most expensive m5 should be truncated away: %v", choices)
	}
}

// 非 chat 入口的系统提示必须进入决策题面：只看 messages 会让决策模型看不见角色设定。
func TestChain_AnthropicSystemPromptIncluded(t *testing.T) {
	a := newAutoEnv(t, nil)
	decider := a.mustCreateDecisionModel(t, "decider")
	cheap := a.mustCreateChatModel(t, "cheap-model")
	strong := a.mustCreateChatModel(t, "chosen-model")
	svc := a.mustCreateService(t, "svc", decider.ID)
	a.addTarget(t, svc, cheap.ID, 0)
	a.addTarget(t, svc, strong.ID, 1)
	_, token := a.bindKey(t, svc.ID)

	body := `{"model":"svc","system":"You are a strict reviewer.","max_tokens":64,` +
		`"messages":[{"role":"user","content":"thanks"}]}`
	resp := a.postMessagesBearer(t, token, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, readBody(t, resp))
	}
	_ = readBody(t, resp)

	raw := string(a.decRec.RawBody())
	if !strings.Contains(raw, "strict reviewer") {
		t.Fatalf("system prompt should reach the decision model: %s", raw)
	}
}

// 策略配置的默认值必须真正生效：未提供 short_circuit_enabled 时落库应为 true。
// bool 字段无法用零值判断缺省，从零值反序列化会把它静默改成 false。
func TestDecisionStrategyConfigDefaults(t *testing.T) {
	s, err := proxy.StrategyByName("decision")
	if err != nil {
		t.Fatalf("strategy missing: %v", err)
	}
	got, err := s.ValidateConfig(ctx(), `{"decision_model_id":3}`)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(got, &cfg); err != nil {
		t.Fatalf("decode normalized config: %v", err)
	}
	if v, ok := cfg["short_circuit_enabled"].(bool); !ok || !v {
		t.Fatalf("short_circuit_enabled = %v, want true by default", cfg["short_circuit_enabled"])
	}
	if v, _ := cfg["max_candidates"].(float64); v != 8 {
		t.Fatalf("max_candidates = %v, want 8", cfg["max_candidates"])
	}
	// 显式 false 必须保留（不能被默认值覆盖）。
	got, err = s.ValidateConfig(ctx(), `{"decision_model_id":3,"short_circuit_enabled":false}`)
	if err != nil {
		t.Fatalf("validate explicit false: %v", err)
	}
	if err := json.Unmarshal(got, &cfg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if v, ok := cfg["short_circuit_enabled"].(bool); !ok || v {
		t.Fatalf("explicit false should be preserved, got %v", cfg["short_circuit_enabled"])
	}
}

// 策略描述把 decision_model_id 指向 provider_models；ValidateConfig 仍不做表引用检查。
func TestDecisionStrategyDescribeReferencesProviderModels(t *testing.T) {
	s, err := proxy.StrategyByName("decision")
	if err != nil {
		t.Fatalf("strategy missing: %v", err)
	}
	found := false
	for _, f := range s.Describe().Fields {
		if f.Key != "decision_model_id" {
			continue
		}
		found = true
		if !strings.Contains(f.Description, "provider_models") || strings.Contains(f.Description, "ai_models") { // renamed:asserts-absence
			t.Fatalf("decision_model_id description = %q, want provider_models and no ai_models", f.Description) // renamed:asserts-absence
		}
	}
	if !found {
		t.Fatal("decision_model_id field is missing from the descriptor")
	}
	// 站点级配置：ID 不存在的模型也应通过语义校验（无表引用检查）。
	if _, err := s.ValidateConfig(ctx(), `{"decision_model_id":999999}`); err != nil {
		t.Fatalf("ValidateConfig must not check table references: %v", err)
	}
}

// previewSnapshotMetrics 只记录 Snapshot 是否被调用，用来钉住「非 RuntimeAware 策略不取快照」。
type previewSnapshotMetrics struct {
	calls int
}

func (m *previewSnapshotMetrics) Snapshot(context.Context, []uint) map[uint]routemetrics.State {
	m.calls++
	return nil
}
func (m *previewSnapshotMetrics) Begin(context.Context, uint) routemetrics.Attempt {
	return previewNoopAttempt{}
}
func (m *previewSnapshotMetrics) ObserveLatency(context.Context, uint, routemetrics.LatencyKind, time.Duration) {
}
func (m *previewSnapshotMetrics) Close() error { return nil }

type previewNoopAttempt struct{}

func (previewNoopAttempt) Finish(routemetrics.Outcome) {}

// Preview 只为 RuntimeAware 策略取运行态快照；decision 行为保持不变，不拉快照。
func TestPreviewDoesNotFetchRuntimeForDecision(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	pm := mustCreateProviderModel(t, e.store, newProviderModel("up-a", e.upstream.URL))
	svc := mustCreateServiceModel(t, e.store, "svc-a")
	mustAddTarget(t, e.store, svc.ID, pm.ID, 0)
	key, _ := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, svc.ID)

	metrics := &previewSnapshotMetrics{}
	h := proxy.NewHandler(e.store, e.usage, 429)
	h.SetRouterMetrics(metrics)
	if _, err := h.Preview(ctx(), svc.ID, key.ID, map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}); err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if metrics.calls != 0 {
		t.Fatalf("Snapshot calls = %d, want 0 for the non-runtime-aware decision strategy", metrics.calls)
	}
}
