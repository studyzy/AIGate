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

// Package guardrail_test 以黑盒方式测试裁判 / 决策模型的内部直连取数与调用助手。
package guardrail_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"aigate/internal/guardrail"
	"aigate/internal/model"
	"aigate/internal/protocol"
	"aigate/internal/provider"
)

// newInternalCallStore 建一个隔离的临时 SQLite 库（已建表）。
func newInternalCallStore(t *testing.T) *model.Store {
	t.Helper()
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "internalcall.db"))
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// insertInternalCallModel 入库一条模型（同时按明文 api_key 入库一条凭据），返回自增 ID。
// 上游密钥只经 credential_id 实时取凭据首条 header 密钥，模型自身 api_key 已不参与解析。
func insertInternalCallModel(t *testing.T, store *model.Store, mut func(*model.AIModel)) uint {
	t.Helper()
	m := &model.AIModel{
		Provider:    "test-provider",
		ModelID:     "judge-model",
		ModelName:   "judge-model",
		URL:         "http://127.0.0.1:1/v1",
		APIKey:      "sk-internalcall-test",
		ModelType:   protocol.TypeOpenAICompletions,
		BillingMode: model.BillingModePerToken,
		Enabled:     true,
	}
	if mut != nil {
		mut(m)
	}
	cred := &model.Credential{Name: "cred-" + m.ModelID, Enabled: true}
	if err := cred.SetSecrets([]model.SecretItem{
		{Key: "Authorization", Value: m.APIKey, Location: model.SecretLocationHeader},
	}); err != nil {
		t.Fatalf("set credential secrets: %v", err)
	}
	if err := store.CreateCredential(context.Background(), cred); err != nil {
		t.Fatalf("create credential: %v", err)
	}
	m.CredentialID = cred.ID
	// AIModel.Enabled 带 gorm default:true，Create 时 false 会被默认值替换；
	// 停用模型只能建好后再更新（与数据面管理模型的方式一致）。
	wantDisabled := !m.Enabled
	if err := store.CreateAIModel(context.Background(), m); err != nil {
		t.Fatalf("create ai model: %v", err)
	}
	if wantDisabled {
		if _, err := store.UpdateAIModel(context.Background(), m.ID, map[string]any{"enabled": false}); err != nil {
			t.Fatalf("disable ai model: %v", err)
		}
	}
	return m.ID
}

func TestResolveChatModelRejects(t *testing.T) {
	ctx := context.Background()
	store := newInternalCallStore(t)

	cases := []struct {
		name string
		mut  func(*model.AIModel)
	}{
		{"disabled", func(m *model.AIModel) { m.Enabled = false }},
		{"decision protocol", func(m *model.AIModel) { m.ModelType = protocol.TypeOpenAIDecisions }},
		{"systemone protocol", func(m *model.AIModel) { m.ModelType = protocol.TypeSystemOne }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := insertInternalCallModel(t, store, tc.mut)
			got, err := guardrail.ResolveChatModel(ctx, store, id)
			if err == nil {
				t.Fatalf("ResolveChatModel(%d) 应拒绝，实得 %+v", id, got)
			}
			if got != nil {
				t.Errorf("拒绝时必须返回 nil Resolved，实得 %+v", got)
			}
		})
	}

	t.Run("enabled chat model accepted", func(t *testing.T) {
		id := insertInternalCallModel(t, store, func(m *model.AIModel) {
			m.ModelID = "enabled-chat"
			m.APIKey = "sk-resolved-by-store"
		})
		got, err := guardrail.ResolveChatModel(ctx, store, id)
		if err != nil {
			t.Fatalf("ResolveChatModel(%d) 失败: %v", id, err)
		}
		// 第二步取数必须真的拿到已解析的凭据，而非 GetAIModel 的落库密文/空 key。
		if got.AIModelID != id || got.ModelID != "enabled-chat" || got.APIKey != "sk-resolved-by-store" {
			t.Fatalf("Resolved = %+v, 期望已解析的模型与明文 key", got)
		}
	})

	t.Run("missing model", func(t *testing.T) {
		if _, err := guardrail.ResolveChatModel(ctx, store, 99999); err == nil {
			t.Fatal("不存在的模型应返回错误")
		}
	})
	t.Run("zero model id", func(t *testing.T) {
		if _, err := guardrail.ResolveChatModel(ctx, store, 0); err == nil {
			t.Fatal("model_id=0 应返回错误")
		}
	})
	t.Run("nil store", func(t *testing.T) {
		if _, err := guardrail.ResolveChatModel(ctx, nil, 1); err == nil {
			t.Fatal("nil store 应返回错误而不是 panic")
		}
	})
}

// TestResolveChatModelNoUserKeyRequiredCheck 钉住裁决 38：内部直连删掉
// user_key_required 这道校验后，上游即使带该标记也照常解析成功。
//
// 理由：BYOK 退役后凭据只经 credential_id 取首条 header 密钥，
// user_key_required 既不是拒绝条件、也不影响凭据解析。
func TestResolveChatModelNoUserKeyRequiredCheck(t *testing.T) {
	ctx := context.Background()
	store := newInternalCallStore(t)

	id := insertInternalCallModel(t, store, func(m *model.AIModel) {
		m.ModelID = "byok-legacy-chat"
		m.APIKey = "sk-credential-only"
		m.UserKeyRequired = true
	})
	got, err := guardrail.ResolveChatModel(ctx, store, id)
	if err != nil {
		t.Fatalf("带 user_key_required 标记的模型应可解析: %v", err)
	}
	if got.ProviderModelID != id || got.APIKey != "sk-credential-only" {
		t.Fatalf("Resolved = %+v, want provider model %d 与凭据明文", got, id)
	}
	// 内部直连是站点级 model_id 直连，不经过下游名，因此没有下游维度。
	if got.ServiceModelID != 0 {
		t.Errorf("内部直连的 ServiceModelID = %d, want 0（未经下游名）", got.ServiceModelID)
	}
}

// TestGuardrailConfigModelIDRepoint 钉住两类配置的维度分工（裁决 37/38）：
// 护栏 kind 配置的 model_id（裁判 / 决策 / enrichment 模型）仍按**上游**
// provider model（现表名 ai_models）口径解析，与 Meta.ServiceModelID 的**下游**
// 维度互不影响——全新安装后 config.model_id 需要按 provider model ID 重配。
func TestGuardrailConfigModelIDRepoint(t *testing.T) {
	ctx := context.Background()
	store := newInternalCallStore(t)

	// 先建几个下游模型把 service_models 的自增推高，保证它的 ID 在上游表里不存在
	// （两个 ID 空间互相独立，这里要构造出「撞不到」的反证条件）。
	var svc *model.ServiceModel
	for i := 0; i < 3; i++ {
		svc = &model.ServiceModel{Name: "repoint-downstream-" + string(rune('a'+i)), Enabled: true}
		if err := store.CreateServiceModel(ctx, svc); err != nil {
			t.Fatalf("create service model: %v", err)
		}
	}
	id := insertInternalCallModel(t, store, func(m *model.AIModel) {
		m.ModelID = "repoint-upstream"
	})

	// config.model_id 用上游 ID：可解析。
	got, err := guardrail.ResolveChatModel(ctx, store, id)
	if err != nil {
		t.Fatalf("按上游 ID 解析 config.model_id 失败: %v", err)
	}
	if got.ProviderModelID != id {
		t.Errorf("ProviderModelID = %d, want %d", got.ProviderModelID, id)
	}

	// 同一份配置若误填下游 ID，必须解析失败（两个 ID 空间不通用）。
	if _, err := guardrail.ResolveChatModel(ctx, store, svc.ID); err == nil {
		t.Fatalf("下游模型 ID %d 不应能当 config.model_id 解析", svc.ID)
	}
}

func TestResolveDecisionModelRejects(t *testing.T) {
	ctx := context.Background()
	store := newInternalCallStore(t)

	t.Run("chat protocol rejected", func(t *testing.T) {
		id := insertInternalCallModel(t, store, nil)
		if _, err := guardrail.ResolveDecisionModel(ctx, store, id); err == nil {
			t.Fatal("chat 协议模型不能当决策模型")
		}
	})
	t.Run("disabled decision rejected", func(t *testing.T) {
		id := insertInternalCallModel(t, store, func(m *model.AIModel) {
			m.ModelType = protocol.TypeSystemOne
			m.Enabled = false
		})
		if _, err := guardrail.ResolveDecisionModel(ctx, store, id); err == nil {
			t.Fatal("停用的决策模型应拒绝")
		}
	})
	t.Run("user_key_required decision rejected", func(t *testing.T) {
		id := insertInternalCallModel(t, store, func(m *model.AIModel) {
			m.ModelType = protocol.TypeSystemOne
			m.UserKeyRequired = true
		})
		// BYOK 退役后 user_key_required 既非拒绝条件、也不影响凭据解析：
		// 凭据只经 credential_id 取首条 header 密钥（设计裁决 38）。
		if _, err := guardrail.ResolveDecisionModel(ctx, store, id); err != nil {
			t.Fatalf("user_key_required 不再阻断决策模型解析: %v", err)
		}
	})
	t.Run("decision protocol accepted", func(t *testing.T) {
		id := insertInternalCallModel(t, store, func(m *model.AIModel) {
			m.ModelType = protocol.TypeOpenAIDecisions
		})
		got, err := guardrail.ResolveDecisionModel(ctx, store, id)
		if err != nil {
			t.Fatalf("ResolveDecisionModel 失败: %v", err)
		}
		if got.ModelType != protocol.TypeOpenAIDecisions || got.APIKey != "sk-internalcall-test" {
			t.Fatalf("Resolved = %+v", got)
		}
	})
}

func TestCallChatModelChecksStatus(t *testing.T) {
	provider.SetAllowPrivateUpstreams(true)
	t.Cleanup(func() { provider.SetAllowPrivateUpstreams(false) })

	var status int
	var content string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		raw, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": content}}},
		})
		_, _ = w.Write(raw)
	}))
	defer server.Close()

	r := &model.Resolved{
		ModelID:   "judge-model",
		ModelType: protocol.TypeOpenAICompletions,
		URL:       server.URL + "/v1",
		APIKey:    "sk-call",
	}
	status, content = http.StatusOK, `{"overall_score":90}`
	got, err := guardrail.CallChatModel(context.Background(), r, []byte(`{"messages":[]}`))
	if err != nil || got != `{"overall_score":90}` {
		t.Fatalf("CallChatModel() = %q, %v", got, err)
	}

	status = http.StatusInternalServerError
	if _, err := guardrail.CallChatModel(context.Background(), r, []byte(`{"messages":[]}`)); err == nil {
		t.Fatal("非 200 时 provider 返回 err==nil，CallChatModel 必须显式判状态码")
	}
	if _, err := guardrail.CallChatModel(context.Background(), nil, []byte(`{}`)); err == nil {
		t.Fatal("nil Resolved 应返回错误")
	}
}
