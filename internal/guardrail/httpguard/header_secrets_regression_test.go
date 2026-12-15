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

package httpguard_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"aigate/internal/model"
)

// TestHTTPGuardrailHeaderSecrets 是删模型侧密钥后的合入功能回归：
// header_secrets 仍按「头名 → SecretItem.Key」映射从多密钥项凭据里逐项注入，
// 非 header 位置的密钥项不可用。
func TestHTTPGuardrailHeaderSecrets(t *testing.T) {
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "creds.db"))
	if err != nil {
		t.Fatalf("打开测试库: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("建表: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	cred := &model.Credential{Name: "multi-secret", Enabled: true}
	if err := cred.SetSecrets([]model.SecretItem{
		{Key: "api_key", Value: "sk-api", Location: model.SecretLocationHeader},
		{Key: "tenant", Value: "sk-tenant", Location: model.SecretLocationHeader},
		{Key: "query_only", Value: "sk-query", Location: "query"},
	}); err != nil {
		t.Fatalf("加密凭据: %v", err)
	}
	if err := store.CreateCredential(context.Background(), cred); err != nil {
		t.Fatalf("创建凭据: %v", err)
	}

	endpoint, cap := remote(t, `{"action":"NONE"}`)
	cfg := json.RawMessage(fmt.Sprintf(
		`{"url":%q,"credential_id":%d,"header_secrets":{"Authorization":"api_key","X-Tenant":"tenant"}}`,
		endpoint, cred.ID))
	evaluate(t, mustKind(t, store), cfg, input("x"))
	_, header := cap.snapshot()
	for key, want := range map[string]string{
		"Authorization": "sk-api",
		"X-Tenant":      "sk-tenant",
	} {
		if got := header.Get(key); got != want {
			t.Errorf("header %s = %q, want %q", key, got, want)
		}
	}

	// 非 header 位置的密钥项不可注入：映射到它时应按护栏失败处理。
	bad := json.RawMessage(fmt.Sprintf(
		`{"url":%q,"credential_id":%d,"header_secrets":{"X-Query":"query_only"}}`, endpoint, cred.ID))
	if _, err := mustKind(t, store).Evaluate(context.Background(), input("x"), bad); err == nil {
		t.Fatal("非 header 位置的密钥项不应被注入")
	}
}
