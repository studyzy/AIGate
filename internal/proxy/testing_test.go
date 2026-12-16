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

// Package proxy_test 以黑盒方式测试数据面转发管道（internal/proxy）。
//
// 夹具说明：
//   - 每个用例使用独立的临时 SQLite 文件（见 newTestStore），t.Cleanup 关闭连接；
//   - 上游一律用 httptest 起在 127.0.0.1 的 mock 服务，因此夹具统一调用
//     provider.SetAllowPrivateUpstreams(true)，并在 t.Cleanup 还原为严格模式
//     （SSRF 防护默认严格，会拦截回环 mock 上游）；
//   - 被测网关用 httptest.NewServer + http.ServeMux 起真实 HTTP 服务，请求经真实
//     网络栈往返，避免绕过 http.ResponseWriter 的 Flusher 能力（流式用例依赖它）。
//
// 由于 SetAllowPrivateUpstreams 是包级全局开关，用例之间必须串行，禁止使用 t.Parallel。
package proxy_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"aigate/internal/billing"
	"aigate/internal/model"
	"aigate/internal/provider"
	"aigate/internal/proxy"
	"aigate/internal/ratelimit"
)

// ctx 返回测试用上下文。
func ctx() context.Context { return context.Background() }

// allowPrivateUpstreams 放行私网 / 回环上游（mock 落在 127.0.0.1），用例结束时还原为
// 默认严格模式，保证用例间隔离。
func allowPrivateUpstreams(t *testing.T) {
	t.Helper()
	provider.SetAllowPrivateUpstreams(true)
	t.Cleanup(func() { provider.SetAllowPrivateUpstreams(false) })
}

// newTestStore 创建隔离的 SQLite Store（已建表），返回 store 与 DSN。
// DSN 供 openReadDB 另开一条连接做表侧断言。
func newTestStore(t *testing.T) (*model.Store, string) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "proxy-test.db")
	store, err := model.Open(model.DBTypeSQLite, dsn)
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, dsn
}

// openReadDB 打开指向同一 SQLite 文件的第二条连接，用于直读表数据断言。
func openReadDB(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open read db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("read db handle: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// countRows 统计 dest 对应表的行数。
func countRows(t *testing.T, db *gorm.DB, dest any) int64 {
	t.Helper()
	var n int64
	if err := db.Model(dest).Count(&n).Error; err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return n
}

// ---------------------------------------------------------------------------
// 实体构造
// ---------------------------------------------------------------------------

// mustCreateUser 入库一个默认角色（user）的用户。
func mustCreateUser(t *testing.T, store *model.Store, name string) *model.User {
	t.Helper()
	_, hash, prefix, err := model.GenerateToken(model.TokenPrefixAccess)
	if err != nil {
		t.Fatalf("generate user token: %v", err)
	}
	u := &model.User{Username: name, APITokenHash: hash, APITokenPrefix: prefix}
	if err := store.CreateUser(ctx(), u); err != nil {
		t.Fatalf("create user %q: %v", name, err)
	}
	return u
}

// testUpstreamSecret 是夹具默认写入凭据的上游密钥明文。
// 模型行已不保存密钥，因此该值只存在于凭据里；若干用例靠它断言转发头。
const testUpstreamSecret = "upstream-secret"

// newProviderModel 构造一个字段齐全、默认启用的 OpenAI 兼容模型配置（未入库）。
//
// modelSecrets 是并行 map（按模型指针）记录该模型应写入凭据的明文密钥：
// ProviderModel 已无密钥字段，夹具不能再用实体的字段承载它。
func newProviderModel(modelID, upstreamURL string) *model.ProviderModel {
	return &model.ProviderModel{
		Provider:          "mock-provider",
		ModelID:           modelID,
		ModelName:         "name-" + modelID,
		URL:               upstreamURL,
		ModelType:         model.ModelTypeOpenAI,
		CustomHTTPHeaders: "",
		QuotaDay:          -1,
		Enabled:           true,
	}
}

// mustCreateProviderModel 入库模型并返回实体。
// 上游密钥只经 credential_id 取凭据首条 header 密钥，因此这里按 testUpstreamSecret
// 同时入库一条凭据；显式指定了 CredentialID 的模型沿用调用方的凭据。
func mustCreateProviderModel(t *testing.T, store *model.Store, m *model.ProviderModel) *model.ProviderModel {
	t.Helper()
	if m.CredentialID == 0 {
		cred := &model.Credential{Name: "cred-" + m.ModelID, Enabled: true}
		if err := cred.SetSecrets([]model.SecretItem{
			{Key: "Authorization", Value: testUpstreamSecret, Location: model.SecretLocationHeader},
		}); err != nil {
			t.Fatalf("set credential secrets for %q: %v", m.ModelID, err)
		}
		if err := store.CreateCredential(ctx(), cred); err != nil {
			t.Fatalf("create credential for %q: %v", m.ModelID, err)
		}
		m.CredentialID = cred.ID
	}
	if err := store.CreateProviderModel(ctx(), m); err != nil {
		t.Fatalf("create provider model %q: %v", m.ModelID, err)
	}
	return m
}

// mustCreateProviderModelNoCredential 入库模型但**不**创建凭据：
// 模拟「本地上游无需鉴权」的配置（CredentialID=0），转发时不带鉴权值。
func mustCreateProviderModelNoCredential(t *testing.T, store *model.Store, m *model.ProviderModel) *model.ProviderModel {
	t.Helper()
	m.CredentialID = 0
	if err := store.CreateProviderModel(ctx(), m); err != nil {
		t.Fatalf("create provider model %q: %v", m.ModelID, err)
	}
	return m
}

// mustCreateKey 入库一个数据面密钥（含下游模型绑定），返回实体与 token 明文。
//
// 入参是上游模型 ID：新解析链的下游名由上游 model_id 归一化生成，夹具据此补齐
// 下游名、一条 global 关联边与密钥绑定（见 seedServiceRoute）。
func mustCreateKey(
	t *testing.T,
	store *model.Store,
	ownerID uint,
	maxTokens int,
	providerModelIDs ...uint,
) (*model.APIKey, string) {
	t.Helper()
	plain, hash, prefix, err := model.GenerateToken(model.TokenPrefixKey)
	if err != nil {
		t.Fatalf("generate api key token: %v", err)
	}
	k := &model.APIKey{
		Name:             "test-key",
		UserID:           ownerID,
		ProxyTokenHash:   hash,
		ProxyTokenPrefix: prefix,
		MaxTokens:        maxTokens,
		Enabled:          true,
	}
	if err := store.CreateAPIKeyWithServiceModels(ctx(), k, nil); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	seedServiceRoute(t, store, k.ID, providerModelIDs)
	return k, plain
}

// seedServiceRoute 为给定上游模型补齐新解析链所需的三件实体：
// 下游名（name_key 由上游 model_id 归一化）、一条 global 关联边、一条密钥绑定。
func seedServiceRoute(t *testing.T, store *model.Store, keyID uint, providerModelIDs []uint) {
	t.Helper()
	seen := make(map[uint]struct{}, len(providerModelIDs))
	ids := make([]uint, 0, len(providerModelIDs))
	for _, providerModelID := range providerModelIDs {
		m, err := store.GetProviderModel(ctx(), providerModelID)
		if err != nil {
			t.Fatalf("get provider model %d for service route: %v", providerModelID, err)
		}
		svc, err := store.GetServiceModelByNameKey(ctx(), model.NormalizeServiceModelName(m.ModelID))
		if err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				t.Fatalf("get service model for %q: %v", m.ModelID, err)
			}
			svc = &model.ServiceModel{
				Name:                m.ModelID,
				Enabled:             true,
				RoutingStrategy:     "decision",
				RoutingStrategyArgs: "{}",
				ContextWindow:       m.ContextWindow,
				MaxOutputTokens:     m.MaxOutputTokens,
				SupportsImage:       m.SupportsImage,
				EffortLevels:        m.EffortLevels,
			}
			if err := store.CreateServiceModel(ctx(), svc); err != nil {
				t.Fatalf("create service model for %q: %v", m.ModelID, err)
			}
		}
		targets, err := store.ListServiceModelTargets(ctx(), svc.ID)
		if err != nil {
			t.Fatalf("list targets for %q: %v", m.ModelID, err)
		}
		exists := false
		for _, tgt := range targets {
			if tgt.ProviderModelID == m.ID && tgt.Scope == model.RouterScopeGlobal && tgt.ScopeID == 0 {
				exists = true
				break
			}
		}
		if !exists {
			tgt := &model.ServiceModelTarget{
				ServiceModelID:  svc.ID,
				ProviderModelID: m.ID,
				Scope:           model.RouterScopeGlobal,
				Enabled:         true,
			}
			if err := store.CreateServiceModelTarget(ctx(), tgt); err != nil {
				t.Fatalf("create target for %q: %v", m.ModelID, err)
			}
		}
		if _, dup := seen[svc.ID]; !dup {
			seen[svc.ID] = struct{}{}
			ids = append(ids, svc.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	if err := store.ReplaceKeyServiceModels(ctx(), keyID, ids); err != nil {
		t.Fatalf("bind key service models: %v", err)
	}
}

// primary 返回一个上游模型 ID，作为 mustCreateKey 的绑定入参。
//
// 第二个参数已无语义（候选顺序由 service_model_targets 的 (priority, provider_model_id)
// 决定，不再来自密钥绑定的 sort_order）；保留签名只为让既有调用点保持逐字可读。
func primary(providerModelID uint, _ int) uint { return providerModelID }

// mustAddCandidateService 入库一个下游名，并把给定上游按顺序加成 global 关联边
// （priority = 下标，越小越先）。不绑定密钥：绑定由调用方经 mustBindServiceModels 完成，
// 因为一个密钥可以同时绑定多个下游名。
func mustAddCandidateService(t *testing.T, store *model.Store, name string, models ...*model.ProviderModel) *model.ServiceModel {
	t.Helper()
	svc := mustCreateServiceModel(t, store, name)
	for i, m := range models {
		mustAddTarget(t, store, svc.ID, m.ID, i)
	}
	return svc
}

// seedCandidateChain 为下游名 name 建一条「按给定顺序」的候选链并绑定到密钥，
// 是候选集内 fallback 用例的夹具：候选集只来自关联边。
func seedCandidateChain(t *testing.T, store *model.Store, key *model.APIKey, name string, models ...*model.ProviderModel) {
	t.Helper()
	svc := mustAddCandidateService(t, store, name, models...)
	mustBindServiceModels(t, store, key.ID, svc.ID)
}

// mustBindServiceModelNames 只把指定下游名（名字由上游 model_id 派生）绑定到密钥，
// 用于构造「旧绑定池比本次候选集更宽」的场景。
func mustBindServiceModelNames(t *testing.T, store *model.Store, keyID uint, names ...string) {
	t.Helper()
	ids := make([]uint, 0, len(names))
	for _, name := range names {
		svc, err := store.GetServiceModelByNameKey(ctx(), model.NormalizeServiceModelName(name))
		if err != nil {
			t.Fatalf("get service model for %q: %v", name, err)
		}
		ids = append(ids, svc.ID)
	}
	mustBindServiceModels(t, store, keyID, ids...)
}

// withJSONModel 返回把 body 顶层 model 字段的值替换为 name 后的字节串。
// 只用于测试断言：让「除 model 外逐字一致」可以用整串相等来钉住，而不是逐字段抽查。
func withJSONModel(t *testing.T, body, name string) string {
	t.Helper()
	re := regexp.MustCompile(`("model"\s*:\s*)"(?:[^"\\]|\\.)*"`)
	loc := re.FindStringSubmatchIndex(body)
	if loc == nil {
		t.Fatalf("response body has no model field: %s", body)
	}
	quoted, err := json.Marshal(name)
	if err != nil {
		t.Fatalf("marshal model name: %v", err)
	}
	return body[:loc[3]] + string(quoted) + body[loc[1]:]
}

// ---------------------------------------------------------------------------
// mock 上游
// ---------------------------------------------------------------------------

// upstreamRequest 记录 mock 上游收到的请求（body 已解析为 map）。
type upstreamRequest struct {
	mu      sync.Mutex
	calls   int
	method  string
	path    string
	headers http.Header
	rawBody []byte
	body    map[string]any
}

func (u *upstreamRequest) record(r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls++
	u.method = r.Method
	u.path = r.URL.Path
	u.headers = r.Header.Clone()
	u.rawBody = raw
	u.body = nil
	if len(raw) > 0 {
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			u.body = m
		}
	}
}

// Body 返回上游最近一次收到的请求体（JSON 解析结果）。
func (u *upstreamRequest) Body() map[string]any {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.body
}

// Header 返回上游最近一次收到的指定请求头。
func (u *upstreamRequest) Header(key string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.headers.Get(key)
}

// Calls 返回上游累计收到的请求数。
func (u *upstreamRequest) Calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls
}

// startUpstream 启动一个记录请求并执行 respond 的 mock 上游（127.0.0.1）。
func startUpstream(
	t *testing.T,
	respond func(w http.ResponseWriter, r *http.Request),
) (*httptest.Server, *upstreamRequest) {
	t.Helper()
	rec := &upstreamRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		respond(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

// respondConstantJSON 返回一个固定状态码与响应体的 mock 上游处理器。
func respondConstantJSON(status int, body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// ---------------------------------------------------------------------------
// 被测环境
// ---------------------------------------------------------------------------

// env 是数据面用例的公共夹具：隔离 store + mock 上游 + 经真实 HTTP 暴露的被测网关。
type env struct {
	store *model.Store
	dsn   string
	usage *proxy.UsageWriter
	user  *model.User
	// handler 由 newEnvWithLimiter 填充，供用例追加装配（护栏引擎等）；newEnv 不需要它。
	handler *proxy.Handler

	upstream *httptest.Server
	rec      *upstreamRequest

	server *httptest.Server
	client *http.Client

	stopOnce sync.Once
}

// newEnv 组装一套完整夹具（含用量写入器并在用例结束排空）。
// middleware 可选：按传入顺序由外向内包裹数据面 mux（请求 ID 关联断言用）。
func newEnv(
	t *testing.T,
	respond func(w http.ResponseWriter, r *http.Request),
	middleware ...func(http.Handler) http.Handler,
) *env {
	t.Helper()
	allowPrivateUpstreams(t)

	store, dsn := newTestStore(t)
	upstream, rec := startUpstream(t, respond)

	usage := proxy.NewUsageWriter(store, 0, nil)
	usage.Start()

	mux := http.NewServeMux()
	// 与生产装配一致：auto 路由与记账共用同一个价目来源。
	handler := proxy.NewHandler(store, usage, 429)
	handler.SetAutoPriceSource(billing.NewStoreSource(store))
	handler.Register(mux)
	var gateway http.Handler = mux
	for i := len(middleware) - 1; i >= 0; i-- {
		gateway = middleware[i](gateway)
	}
	server := httptest.NewServer(gateway)
	t.Cleanup(server.Close)

	e := &env{
		store:    store,
		dsn:      dsn,
		usage:    usage,
		user:     mustCreateUser(t, store, "tester"),
		upstream: upstream,
		rec:      rec,
		server:   server,
		client:   server.Client(),
	}
	t.Cleanup(e.stopUsage)
	return e
}

// newEnvWithLimiter 与 newEnv 完全一致，仅额外装配限流引擎（黑盒经导出的 SetRateLimiter）。
func newEnvWithLimiter(
	t *testing.T,
	respond func(w http.ResponseWriter, r *http.Request),
	lim ratelimit.Limiter,
	middleware ...func(http.Handler) http.Handler,
) *env {
	t.Helper()
	allowPrivateUpstreams(t)

	store, dsn := newTestStore(t)
	upstream, rec := startUpstream(t, respond)

	usage := proxy.NewUsageWriter(store, 0, nil)
	usage.Start()

	mux := http.NewServeMux()
	// 与生产装配一致：auto 路由与记账共用同一个价目来源。
	handler := proxy.NewHandler(store, usage, 429)
	handler.SetAutoPriceSource(billing.NewStoreSource(store))
	handler.SetRateLimiter(lim)
	handler.Register(mux)
	var gateway http.Handler = mux
	for i := len(middleware) - 1; i >= 0; i-- {
		gateway = middleware[i](gateway)
	}
	server := httptest.NewServer(gateway)
	t.Cleanup(server.Close)

	e := &env{
		store:    store,
		dsn:      dsn,
		usage:    usage,
		user:     mustCreateUser(t, store, "tester"),
		handler:  handler,
		upstream: upstream,
		rec:      rec,
		server:   server,
		client:   server.Client(),
	}
	t.Cleanup(e.stopUsage)
	return e
}

// stopUsage 停止用量写入器并把队列排空（幂等）。断言落库前必须先调用。
func (e *env) stopUsage() {
	e.stopOnce.Do(func() { e.usage.Stop(context.Background()) })
}

// postChat 向被测网关发出一次 chat/completions 请求。
func (e *env) postChat(t *testing.T, token, body string, headers map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.server.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build chat request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("do chat request: %v", err)
	}
	return resp
}

// getModels 向被测网关发出一次 /v1/models 请求。
func (e *env) getModels(t *testing.T, token string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.server.URL+"/v1/models", nil)
	if err != nil {
		t.Fatalf("build models request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("do models request: %v", err)
	}
	return resp
}

// ---------------------------------------------------------------------------
// 断言与解析辅助
// ---------------------------------------------------------------------------

// readBody 读取并关闭响应体，返回字符串。
func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return string(b)
}

// assertStatus 断言状态码；不匹配时把响应体一并打印出来便于定位。
func assertStatus(t *testing.T, resp *http.Response, want int) {
	t.Helper()
	if resp.StatusCode != want {
		t.Fatalf("status = %d, want %d (body=%s)", resp.StatusCode, want, readBody(t, resp))
	}
}

// bodyNumber 从上游请求体里取数字字段（JSON 解析后为 float64）。
func bodyNumber(t *testing.T, body map[string]any, key string) (float64, bool) {
	t.Helper()
	v, ok := body[key]
	if !ok {
		return 0, false
	}
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("upstream body[%q] = %#v, want number", key, v)
	}
	return f, true
}

// reqWithModel 构造一个最小 chat 请求体（显式指定 model）。
func reqWithModel(modelID string) string {
	return `{"model":"` + modelID + `","messages":[{"role":"user","content":"hi"}]}`
}

// RawBody 返回上游最近一次收到的原始请求体字节。
func (u *upstreamRequest) RawBody() []byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]byte(nil), u.rawBody...)
}

// Path 返回上游最近一次收到的请求路径。
func (u *upstreamRequest) Path() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.path
}
