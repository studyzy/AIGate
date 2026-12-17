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

// 本文件钉住 GET /v1/models 的 data[].mode：由下游服务模型候选上游的协议族推导，
// 嵌入族 → "embedding"、决策族（openai-decisions / systemone）→ "decisions"，
// 其余（含没有候选边）→ "chat"。

import (
	"net/http"
	"testing"

	"aigate/internal/model"
)

// seedModeServiceModel 建一个下游服务模型并挂指定协议的上游候选，返回下游服务模型。
func seedModeServiceModel(t *testing.T, e *env, name, upstreamModelID, protocolType string) *model.AIModel {
	t.Helper()
	m := newProviderModel(upstreamModelID, e.upstream.URL+"/v1")
	m.ProtocolType = protocolType
	mustCreateProviderModel(t, e.store, m)
	svc := mustCreateServiceModel(t, e.store, name)
	mustAddTarget(t, e.store, svc.ID, m.ID, 0)
	return svc
}

// TestListModels_Mode 覆盖下游 mode 随候选上游协议族变化：
// 决策（含 systemone）→ decisions，嵌入 → embedding，chat 与无候选 → chat；
// 同一密钥列多个下游名时各自取值、互不串值。
func TestListModels_Mode(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	seedModeServiceModel(t, e, "svc-chat", "up-chat", model.ModelTypeOpenAI)
	seedModeServiceModel(t, e, "svc-decisions", "up-decisions", model.ModelTypeDecisions)
	seedModeServiceModel(t, e, "svc-systemone", "up-systemone", model.ModelTypeSystemOne)
	seedModeServiceModel(t, e, "svc-embedding", "up-embedding", model.ModelTypeEmbeddings)
	// 没有任何候选边的下游名：mode 回退 chat，不得为空串或缺省。
	mustCreateServiceModel(t, e.store, "svc-empty")
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, 0)

	entries := listModelEntries(t, e, token)
	want := map[string]string{
		"svc-chat":      "chat",
		"svc-decisions": "decisions",
		"svc-systemone": "decisions",
		"svc-embedding": "embedding",
		"svc-empty":     "chat",
	}
	if len(entries) != len(want) {
		t.Fatalf("data len = %d, want %d: %+v", len(entries), len(want), entries)
	}
	for _, entry := range entries {
		id, _ := entry["id"].(string)
		got, ok := entry["mode"].(string)
		if !ok {
			t.Fatalf("entry %s mode = %v, want string", id, entry["mode"])
		}
		if got != want[id] {
			t.Fatalf("entry %s mode = %q, want %q", id, got, want[id])
		}
	}
}

// TestListModels_ModeExplicitBinding 覆盖非通配密钥：只列绑定的下游名，mode 同口径。
func TestListModels_ModeExplicitBinding(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	chatSvc := seedModeServiceModel(t, e, "svc-chat", "up-chat", model.ModelTypeOpenAI)
	decSvc := seedModeServiceModel(t, e, "svc-decisions", "up-decisions", model.ModelTypeDecisions)
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, chatSvc.ID, decSvc.ID)

	entries := listModelEntries(t, e, token)
	got := map[string]any{}
	for _, entry := range entries {
		id, _ := entry["id"].(string)
		got[id] = entry["mode"]
	}
	if got["svc-chat"] != "chat" || got["svc-decisions"] != "decisions" {
		t.Fatalf("modes = %+v, want svc-chat=chat svc-decisions=decisions", got)
	}
}
