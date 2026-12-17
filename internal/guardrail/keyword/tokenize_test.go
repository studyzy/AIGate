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

package keyword_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"aigate/internal/crypto"
	"aigate/internal/guardrail"
	_ "aigate/internal/guardrail/keyword"
	"aigate/internal/piimask"
	"aigate/internal/tokenvault"
)

const testMasterKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func openKind(t *testing.T, store tokenvault.Store) guardrail.Kind {
	t.Helper()
	k, err := guardrail.Open("keyword", &guardrail.Deps{TokenVault: store})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return k
}

func newVault(t *testing.T) tokenvault.Store {
	t.Helper()
	if err := crypto.Configure(testMasterKey); err != nil {
		t.Fatalf("crypto.Configure: %v", err)
	}
	t.Cleanup(func() { _ = crypto.Configure("") })
	s := tokenvault.NewWithClient(nil)
	if s == nil {
		t.Fatal("tokenvault 为 nil")
	}
	return s
}

const tokenizeCfg = "{\"patterns\":[{\"preset\":\"email\",\"action\":\"tokenize\"}],\"mask_tag\":\"[{pattern_name}_REDACTED]\"}"

func evalInput(event guardrail.Event, text string) *guardrail.EvalInput {
	return &guardrail.EvalInput{
		Texts:     []string{text},
		Units:     []guardrail.TextUnit{{Path: "texts.0", Text: text}},
		Event:     event,
		Route:     "chat.completions",
		RequestID: "req-1",
		SessionID: "sess-1",
		OwnerID:   "7",
		APIKeyID:  7,
	}
}

func TestTokenizePreCallProducesToken(t *testing.T) {
	store := newVault(t)
	k := openKind(t, store)
	in := evalInput(guardrail.EventPreCall, "contact a@b.com now")
	v, err := k.Evaluate(context.Background(), in, json.RawMessage(tokenizeCfg))
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if v.Action != guardrail.ActionMask {
		t.Fatalf("Action = %v, want mask", v.Action)
	}
	if v.ProducedTokens != 1 {
		t.Fatalf("ProducedTokens = %d, want 1", v.ProducedTokens)
	}
	if len(v.MaskedTexts) != 1 || !strings.Contains(v.MaskedTexts[0], "[[AIGATE_PII:") {
		t.Fatalf("MaskedTexts 未含令牌: %v", v.MaskedTexts)
	}
	if strings.Contains(v.MaskedTexts[0], "a@b.com") {
		t.Fatal("MaskedTexts 仍含原文")
	}
	if v.Detail["tokenize_count"] != 1 {
		t.Fatalf("Detail.tokenize_count = %v, want 1", v.Detail["tokenize_count"])
	}
	// 令牌能被 vault 还原。
	snap, err := store.Snapshot(context.Background(), tokenvault.Scope{Kind: tokenvault.ScopeSession, OwnerID: "7", ID: "sess-1"}, time.Minute)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	restored := false
	for _, orig := range snap {
		if orig == "a@b.com" {
			restored = true
		}
	}
	if !restored {
		t.Fatalf("快照里没有原文: %+v", snap)
	}
}

func TestTokenizeNilVaultDegrades(t *testing.T) {
	k := openKind(t, nil)
	in := evalInput(guardrail.EventPreCall, "contact a@b.com now")
	v, err := k.Evaluate(context.Background(), in, json.RawMessage(tokenizeCfg))
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if v.ProducedTokens != 0 {
		t.Fatalf("降级时 ProducedTokens 应为 0, got %d", v.ProducedTokens)
	}
	if strings.Contains(v.MaskedTexts[0], "[[AIGATE_PII:") {
		t.Fatalf("降级时不应出现令牌: %q", v.MaskedTexts[0])
	}
	if !strings.Contains(v.MaskedTexts[0], "EMAIL_REDACTED") {
		t.Fatalf("降级应使用 mask_tag: %q", v.MaskedTexts[0])
	}
	if v.Detail["tokenize_degraded"] != 1 {
		t.Fatalf("Detail.tokenize_degraded = %v", v.Detail["tokenize_degraded"])
	}
}

func TestTokenizeInvalidOwnerDegrades(t *testing.T) {
	store := newVault(t)
	k := openKind(t, store)
	in := evalInput(guardrail.EventPreCall, "contact a@b.com now")
	in.OwnerID = "0" // 无可用密钥（管理面测试/内部调用）
	in.APIKeyID = 0
	v, err := k.Evaluate(context.Background(), in, json.RawMessage(tokenizeCfg))
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if v.ProducedTokens != 0 || strings.Contains(v.MaskedTexts[0], "[[AIGATE_PII:") {
		t.Fatalf("OwnerID=0 应降级: %d %q", v.ProducedTokens, v.MaskedTexts[0])
	}
}

func TestTokenizePostCallDegrades(t *testing.T) {
	store := newVault(t)
	k := openKind(t, store)
	in := evalInput(guardrail.EventPostCall, "contact a@b.com now")
	v, err := k.Evaluate(context.Background(), in, json.RawMessage(tokenizeCfg))
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if v.ProducedTokens != 0 || strings.Contains(v.MaskedTexts[0], "[[AIGATE_PII:") {
		t.Fatalf("post_call tokenize 应按 mask 处理: %d %q", v.ProducedTokens, v.MaskedTexts[0])
	}
}

func TestTokenizeTTLValidation(t *testing.T) {
	k := openKind(t, nil)
	bad := []string{
		"{\"patterns\":[{\"preset\":\"email\",\"action\":\"tokenize\"}],\"tokenize\":{\"session_ttl\":\"10s\"}}",
		"{\"patterns\":[{\"preset\":\"email\",\"action\":\"tokenize\"}],\"tokenize\":{\"session_ttl\":\"48h\"}}",
		"{\"patterns\":[{\"preset\":\"email\",\"action\":\"tokenize\"}],\"tokenize\":{\"request_ttl\":\"2h\"}}",
		"{\"patterns\":[{\"preset\":\"email\",\"action\":\"tokenize\"}],\"tokenize\":{\"unknown\":1}}",
	}
	for _, cfg := range bad {
		if err := k.Validate(json.RawMessage(cfg)); err == nil {
			t.Fatalf("非法配置应被拒绝: %s", cfg)
		}
	}
	ok := "{\"patterns\":[{\"preset\":\"email\",\"action\":\"tokenize\"}],\"tokenize\":{\"session_ttl\":\"1h\",\"request_ttl\":\"2m\"}}"
	if err := k.Validate(json.RawMessage(ok)); err != nil {
		t.Fatalf("合法 TTL 应被接受: %v", err)
	}
}

func TestHasTokenize(t *testing.T) {
	k := openKind(t, nil)
	if !k.(interface{ HasTokenize(json.RawMessage) bool }).HasTokenize(json.RawMessage(tokenizeCfg)) {
		t.Fatal("含 tokenize 规则的配置应返回 true")
	}
	plain := json.RawMessage("{\"patterns\":[{\"preset\":\"email\",\"action\":\"mask\"}]}")
	if k.(interface{ HasTokenize(json.RawMessage) bool }).HasTokenize(plain) {
		t.Fatal("无 tokenize 规则应返回 false")
	}
}

func TestTokenizeRecordsLogMask(t *testing.T) {
	store := newVault(t)
	k := openKind(t, store)
	rec := piimask.NewRecorder()
	ctx := piimask.WithRecorder(context.Background(), rec)
	in := evalInput(guardrail.EventPreCall, "contact a@b.com now")
	if _, err := k.Evaluate(ctx, in, json.RawMessage(tokenizeCfg)); err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if got := rec.Apply("contact a@b.com now"); got != "contact a@****om now" {
		t.Fatalf("日志掩码结果 = %q", got)
	}
}
