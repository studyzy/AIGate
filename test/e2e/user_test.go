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

//go:build e2e

package e2e

// 用户面用例：/api/user/* 的自助密钥与配额视图。

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestE2E_User_SelfServiceKeys(t *testing.T) {
	bin := requireEnv(t, envBinKey)
	dsn := requireEnv(t, envDSNKey)

	openAIMock := newUpstreamMock(kindOpenAI)
	t.Cleanup(openAIMock.Close)

	gw := startGateway(t, bin, dsn)
	adminAuth := adminToken

	db := openE2EDB(t, dsn)
	waitFor(t, "database reachable", usagePollTimeout, db.Ping)

	// 本组共享的夹具：一个引用凭据的可用下游名，以及一个用户未获批的下游名
	// （用于断言自助创建的绑定范围校验）。
	credID := m3bCreateCredential(t, gw.baseURL, adminAuth, "m3b-self-cred", credSecretE2E)
	_, credServiceModelID, credDownstreamName := newDownstream(
		t, gw.baseURL, "m3b-self-model", openAIMock.URL()+"/v1", "openai-completions",
		map[string]any{"credential_id": credID},
	)
	_, downServiceModelID, downDownstreamName := newDownstream(
		t, gw.baseURL, "m3b-self-down", "http://127.0.0.1:1/v1", "openai-completions", nil,
	)
	t.Run("4. self-service keys: creation / scope narrowing / limit / row-level isolation", func(t *testing.T) {
		// 建用户 U，并由管理员为其建一把带绑定的密钥（下游名 = 凭据模型）。
		u := createUser(t, gw.baseURL, "m3b-self-user", 0)

		seed := createKey(t, gw.baseURL, map[string]any{
			"name": "m3b-self-seed", "user_id": u.ID,
			"bindings": []map[string]any{{"service_model_id": credServiceModelID}},
		})
		if seed.Token == "" {
			t.Fatal("the admin-issued key for U is missing its one-time plaintext token")
		}

		// U 自助创建（绑定同一模型）→ 退出码 0 + 一次性明文。
		status, body, _ := m3bCreateSelfKey(t, gw.baseURL, u.Token, credServiceModelID, "self-1")
		if status != cliExitOK {
			t.Fatalf("self-service creation expected exit 0, got %d, stdout: %s", status, body)
		}
		var created createKeyResponse
		if err := json.Unmarshal(body, &created); err != nil || !strings.HasPrefix(created.Token, "sk-") {
			t.Fatalf("self-service creation should return a one-time sk- plaintext: %v, response: %s", err, body)
		}

		// 绑定未获批模型（不可达模型不属于 U 的任何已有密钥）→ 400：CLI 退出码 4，文案落到 stderr。
		status, body, errOut := m3bCreateSelfKey(t, gw.baseURL, u.Token, downServiceModelID, "self-bad")
		if status != cliExitRemoteFail {
			t.Fatalf("binding an unapproved model expected exit %d, got %d, stdout: %s", cliExitRemoteFail, status, body)
		}
		if !bytes.Contains(errOut, []byte("model not available for this user")) {
			t.Errorf("stderr should carry the server message, got %q", errOut)
		}

		// 列表只含自己的密钥。
		var list selfKeyListResponse
		userCLI(t, requireEnv(t, envCLIBinKey), gw.baseURL, u.Token, &list, "self", "keys", "list")
		if len(list.Keys) != 2 {
			t.Fatalf("the self-service list expected 2 entries (seeded + self-service), got %+v", list.Keys)
		}
		for i := range list.Keys {
			if list.Keys[i].UserID != u.ID {
				t.Errorf("the self-service list entry[%d] contains another user's key: %+v", i, list.Keys[i])
			}
		}

		// 上限：把 user_key_limit 设为 1 后再次创建 → CLI 退出码 4。
		adminCLI(t, requireEnv(t, envCLIBinKey), gw.baseURL, nil,
			"settings", "update", "--data", "@"+cliDataFile(t, "limit.json", map[string]any{"user_key_limit": 1}))
		status, body, errOut = m3bCreateSelfKey(t, gw.baseURL, u.Token, credServiceModelID, "self-limit")
		if status != cliExitRemoteFail {
			t.Fatalf("creation beyond the limit expected exit %d, got %d, stdout: %s", cliExitRemoteFail, status, body)
		}
		if !bytes.Contains(errOut, []byte("key limit reached")) {
			t.Errorf("stderr should carry the server message, got %q", errOut)
		}
	})

	// 原「user-key (BYOK) 模型」用例已随 BYOK 一并退役：密钥绑定不再承载上游密钥
	// （绑定只剩 service_model_id，模型行与绑定行都没有密钥列），鉴权一律经
	// credential_id → credentials 表。原用例断言的两件事按新契约改写为：
	//   1) 上游拿到的密钥只来自凭据（而不是绑定时"用户自带"的 key）；
	//   2) 未绑定到该密钥的下游名在数据面被拒（可见性仍然是绑定唯一表达的东西）。
	t.Run("7. upstream auth comes from the credential only; an unbound downstream name is rejected",
		func(t *testing.T) {
			key := createKey(t, gw.baseURL, map[string]any{
				"name": "m3b-cred-bound-key", "user_id": 1,
				"bindings": []map[string]any{{"service_model_id": credServiceModelID}},
			})
			if key.Token == "" {
				t.Fatal("keys create response is missing the one-time plaintext token")
			}
			// 创建响应只回显下游名，绝不回显任何密钥明文。
			if len(key.Bindings) != 1 || key.Bindings[0].ServiceModelID != credServiceModelID {
				t.Fatalf("the create response should expose the bound downstream name: %+v", key.Bindings)
			}

			// 转发成功，且上游收到的是凭据里的 header 密钥。
			status, respBody := postChatCompletion(t, gw.baseURL, key.Token, map[string]any{
				"model":    credDownstreamName,
				"messages": []map[string]string{{"role": "user", "content": "hi"}},
			})
			if status != http.StatusOK {
				t.Fatalf("forwarding through a credential-backed downstream name expected 200, got %d, response: %s",
					status, respBody)
			}
			if got := openAIMock.lastRequest().Headers.Get("Authorization"); got != "Bearer "+credSecretE2E {
				t.Fatalf("the upstream Authorization = %q, want the credential secret", got)
			}

			// 未绑定到本密钥的下游名：数据面 400，且文案点明「模型对该密钥不可用」。
			status, respBody = postChatCompletion(t, gw.baseURL, key.Token, map[string]any{
				"model":    downDownstreamName,
				"messages": []map[string]string{{"role": "user", "content": "hi"}},
			})
			if status != http.StatusBadRequest {
				t.Fatalf("an unbound downstream name expected 400, got %d, response: %s", status, respBody)
			}
			if !bytes.Contains(respBody, []byte("model not allowed for this key")) {
				t.Errorf("the 400 response should explain the missing binding, response: %s", respBody)
			}
		},
	)
}
