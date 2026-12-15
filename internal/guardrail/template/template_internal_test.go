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

// Package template 的同包白盒测试：直接驱动字段映射、占位符替换、词表构造、
// 两次 LLM 调用与单事务回滚；不经过管理面 HTTP 层。
package template

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"aigate/internal/guardrail"
	"aigate/internal/guardrail/preset"
	"aigate/internal/model"
	"aigate/internal/protocol"
	"aigate/internal/provider"
)

const testBrand = "Acme Airlines"

// ---------------------------------------------------------------------------
// 夹具
// ---------------------------------------------------------------------------

func newTemplateStore(t *testing.T) *model.Store {
	t.Helper()
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "template.db"))
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// enrichmentUpstream 记录两次调用的请求体，按 call 返回 message.content。
type enrichmentUpstream struct {
	mu            sync.Mutex
	bodies        []map[string]any
	reply         func(call int) (int, string)
	rejectUnknown bool
	server        *httptest.Server
}

func (u *enrichmentUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	u.mu.Lock()
	u.bodies = append(u.bodies, body)
	call, reply, rejectUnknown := len(u.bodies), u.reply, u.rejectUnknown
	u.mu.Unlock()

	// 严格上游：只接受 OpenAI 兼容的标准字段，未知参数一律 400。
	if rejectUnknown {
		for key := range body {
			switch key {
			case "model", "messages", "temperature":
			default:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"unsupported parameter ` + key + `"}}`))
				return
			}
		}
	}
	status, content := http.StatusOK, ""
	if reply != nil {
		status, content = reply(call)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	raw, _ := json.Marshal(map[string]any{
		"id": "chatcmpl-enrich", "object": "chat.completion", "model": "enrich-model",
		"choices": []any{map[string]any{
			"index": 0, "message": map[string]any{"role": "assistant", "content": content},
			"finish_reason": "stop",
		}},
	})
	_, _ = w.Write(raw)
}

func (u *enrichmentUpstream) setReply(reply func(int) (int, string)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.reply = reply
}

func (u *enrichmentUpstream) setStrict(strict bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.rejectUnknown = strict
}

func (u *enrichmentUpstream) callBodies() []map[string]any {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]map[string]any(nil), u.bodies...)
}

// successfulEnrichmentReply 是两次调用的标准回复：2 个竞品 + 每个 2 个变体。
func successfulEnrichmentReply(call int) (int, string) {
	if call == 1 {
		return http.StatusOK, "Alpha Airways\nBetaAir\n- Gamma Airlines\n"
	}
	return http.StatusOK, "Alpha Airways: Alpha Air, Alfa Airways\n" +
		"BetaAir: Beta Air, B-Air\n" +
		"Gamma Airlines: G Airlines, Gamma Air"
}

func newEnrichmentFixture(t *testing.T) (*model.Store, uint, *enrichmentUpstream) {
	t.Helper()
	provider.SetAllowPrivateUpstreams(true)
	t.Cleanup(func() { provider.SetAllowPrivateUpstreams(false) })

	u := &enrichmentUpstream{reply: successfulEnrichmentReply}
	u.server = httptest.NewServer(u)
	t.Cleanup(u.server.Close)

	store := newTemplateStore(t)
	m := &model.AIModel{
		Provider: "test-provider", ModelID: "enrich-model", ModelName: "enrich-model",
		URL: u.server.URL + "/v1", APIKey: "sk-enrich-test",
		ModelType: protocol.TypeOpenAICompletions, BillingMode: model.BillingModePerToken, Enabled: true,
	}
	if err := store.CreateAIModel(context.Background(), m); err != nil {
		t.Fatalf("create enrichment model: %v", err)
	}
	return store, m.ID, u
}

func mustTemplate(t *testing.T, id string) policyTemplate {
	t.Helper()
	templates, err := load()
	if err != nil {
		t.Fatalf("load templates: %v", err)
	}
	for _, tmpl := range templates {
		if tmpl.ID == id {
			return tmpl
		}
	}
	t.Fatalf("template %q not found", id)
	return policyTemplate{}
}

// stubLists 提供一份不经 LLM 的三套词表，用于纯字段映射用例。
func stubLists() *wordLists {
	return buildWordLists([]string{"Alpha Airways", "BetaAir"}, map[string][]string{
		"Alpha Airways": {"Alpha Air"}, "BetaAir": {"Beta Air"},
	}, testBrand)
}

func mustKeywordKind(t *testing.T, store *model.Store) guardrail.Kind {
	t.Helper()
	impl, err := guardrail.Open(keywordKind, &guardrail.Deps{Store: store})
	if err != nil {
		t.Fatalf("Open(keyword): %v", err)
	}
	return impl
}

func configOf(t *testing.T, raw json.RawMessage) keywordConfig {
	t.Helper()
	var cfg keywordConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("decode mapped config: %v", err)
	}
	return cfg
}

func guardrailCount(t *testing.T, store *model.Store) int {
	t.Helper()
	rows, err := store.ListGuardrails(context.Background())
	if err != nil {
		t.Fatalf("list guardrails: %v", err)
	}
	return len(rows)
}

// ---------------------------------------------------------------------------
// Step 1: 16 个模板的字段映射
// ---------------------------------------------------------------------------

// TestTemplateFieldMapping 遍历全部 16 个模板、90 条定义，逐键钉死映射口径。
func TestTemplateFieldMapping(t *testing.T) {
	templates, err := load()
	if err != nil {
		t.Fatalf("load templates: %v", err)
	}
	if len(templates) != 16 {
		t.Fatalf("templates = %d, want 16", len(templates))
	}
	store := newTemplateStore(t)
	impl := mustKeywordKind(t, store)
	values := map[string]string{"brand_name": testBrand}

	var (
		definitions, contentFilters, mcpSecurity       int
		preCall, postCall                              int
		patternKeys, prebuiltRefs, regexRefs           int
		redactionFormats, withPatternNamePlaceholder   int
		blockedWordsKeys, placeholderWords, arrayWords int
		categoryKeys, categoryRefs, categoryFiles      int
		defaultOnKeys, onViolationKeys                 int
		wordsRules, patternsRules, categoriesRules     int
	)
	prebuiltNames := make(map[string]bool)

	for _, tmpl := range templates {
		var lists *wordLists
		if tmpl.LLMEnrichment != nil {
			lists = stubLists()
		}
		for i := range tmpl.GuardrailDefinitions {
			d := &tmpl.GuardrailDefinitions[i]
			lp := d.GuardrailParams
			definitions++
			if lp.Mode == "pre_call" {
				preCall++
			} else if lp.Mode == "post_call" {
				postCall++
			}
			if lp.Guardrail == mcpSecurityKind {
				mcpSecurity++
				if lp.DefaultOn != nil {
					defaultOnKeys++
				}
				if lp.OnViolation != "" {
					onViolationKeys++
				}
				continue
			}
			if lp.Guardrail != contentFilterKind {
				t.Fatalf("%s/%s: unexpected guardrail %q", tmpl.ID, d.GuardrailName, lp.Guardrail)
			}
			contentFilters++
			if len(lp.Patterns) > 0 {
				patternKeys++
			}
			for _, p := range lp.Patterns {
				if p.PatternType == prebuiltType {
					prebuiltRefs++
					prebuiltNames[p.PatternName] = true
					if _, ok := preset.Lookup(p.PatternName); !ok {
						t.Errorf("%s/%s: preset %q missing", tmpl.ID, d.GuardrailName, p.PatternName)
					}
				} else if p.PatternType == regexType {
					regexRefs++
				}
			}
			if lp.PatternRedactionFormat != "" {
				redactionFormats++
				if strings.Contains(lp.PatternRedactionFormat, "{pattern_name}") {
					withPatternNamePlaceholder++
				}
			}
			if len(lp.BlockedWords) > 0 {
				blockedWordsKeys++
				var placeholder string
				if json.Unmarshal(lp.BlockedWords, &placeholder) == nil {
					placeholderWords++
				} else {
					arrayWords++
				}
			}
			if len(lp.Categories) > 0 {
				categoryKeys++
			}
			for _, c := range lp.Categories {
				categoryRefs++
				if c.CategoryFile != "" {
					categoryFiles++
				}
			}

			cfgRaw, hooks, err := buildConfig(d, values, lists)
			if err != nil {
				t.Fatalf("%s/%s: buildConfig: %v", tmpl.ID, d.GuardrailName, err)
			}
			if cfg := configOf(t, cfgRaw); len(cfg.Words)+len(cfg.Patterns) > 0 {
				if err := impl.Validate(cfgRaw); err != nil {
					t.Fatalf("%s/%s: keyword.Validate: %v\n%s", tmpl.ID, d.GuardrailName, err, cfgRaw)
				}
			}
			if strings.Contains(string(cfgRaw), "{{") {
				t.Errorf("%s/%s: unresolved placeholder in config: %s", tmpl.ID, d.GuardrailName, cfgRaw)
			}
			if len(hooks) != 1 || hooks[0] != lp.Mode {
				t.Errorf("%s/%s: hooks = %v, want [%s]", tmpl.ID, d.GuardrailName, hooks, lp.Mode)
			}
			cfg := configOf(t, cfgRaw)
			if cfg.MaskTag != lp.PatternRedactionFormat {
				t.Errorf("%s/%s: mask_tag = %q, want %q", tmpl.ID, d.GuardrailName, cfg.MaskTag, lp.PatternRedactionFormat)
			}
			if len(cfg.Patterns) != len(lp.Patterns) {
				t.Errorf("%s/%s: patterns = %d, want %d", tmpl.ID, d.GuardrailName, len(cfg.Patterns), len(lp.Patterns))
			}
			if len(cfg.Categories) != len(lp.Categories) {
				t.Errorf("%s/%s: categories = %d, want %d", tmpl.ID, d.GuardrailName, len(cfg.Categories), len(lp.Categories))
			}
			for j, p := range cfg.Patterns {
				if p.Action != strings.ToLower(lp.Patterns[j].Action) {
					t.Errorf("%s/%s: pattern[%d].action = %q", tmpl.ID, d.GuardrailName, j, p.Action)
				}
				if lp.Patterns[j].PatternType == prebuiltType && p.Preset != lp.Patterns[j].PatternName {
					t.Errorf("%s/%s: preset = %q, want %q", tmpl.ID, d.GuardrailName, p.Preset, lp.Patterns[j].PatternName)
				}
				if lp.Patterns[j].PatternType == regexType && (p.Regex != lp.Patterns[j].Pattern || p.Name != lp.Patterns[j].Name) {
					t.Errorf("%s/%s: regex mapping wrong: %+v", tmpl.ID, d.GuardrailName, p)
				}
			}
			for j, c := range cfg.Categories {
				var got categoryRef
				if err := json.Unmarshal(c, &got); err != nil {
					t.Fatalf("%s/%s: decode category: %v", tmpl.ID, d.GuardrailName, err)
				}
				want := lp.Categories[j]
				if got.Category != want.Category || got.Enabled != want.Enabled ||
					got.Action != strings.ToLower(want.Action) || got.SeverityThreshold != want.SeverityThreshold ||
					got.CategoryFile != want.CategoryFile {
					t.Errorf("%s/%s: category mapping = %+v, want %+v", tmpl.ID, d.GuardrailName, got, want)
				}
			}
			wordsRules += len(cfg.Words)
			patternsRules += len(cfg.Patterns)
			categoriesRules += len(cfg.Categories)
		}
	}

	checks := []struct {
		name string
		got  int
		want int
	}{
		{"definitions", definitions, 90}, {"content filters", contentFilters, 89},
		{"mcp_security", mcpSecurity, 1}, {"pre_call modes", preCall, 83},
		{"post_call modes", postCall, 7}, {"patterns keys", patternKeys, 31},
		{"prebuilt refs", prebuiltRefs, 121}, {"regex refs", regexRefs, 2},
		{"distinct prebuilt names", len(prebuiltNames), 73},
		{"pattern_redaction_format", redactionFormats, 31},
		{"{pattern_name} formats", withPatternNamePlaceholder, 25},
		{"blocked_words keys", blockedWordsKeys, 14}, {"blocked_words placeholders", placeholderWords, 12},
		{"blocked_words arrays", arrayWords, 2}, {"categories keys", categoryKeys, 46},
		{"category refs", categoryRefs, 46}, {"category_file refs", categoryFiles, 29},
		{"default_on", defaultOnKeys, 1}, {"on_violation", onViolationKeys, 1},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
	if wordsRules == 0 || patternsRules == 0 || categoriesRules == 0 {
		t.Errorf("mapped rules are empty: words=%d patterns=%d categories=%d", wordsRules, patternsRules, categoriesRules)
	}
}

// TestTemplateFieldMappingKeys 对每种 guardrail_params 键给出至少一条具体用例。
func TestTemplateFieldMappingKeys(t *testing.T) {
	store := newTemplateStore(t)
	values := map[string]string{"brand_name": testBrand}
	cases := []struct {
		key, templateID, definition string
		check                       func(*testing.T, *definition, keywordConfig, []string)
	}{
		{"guardrail", "baseline-pii-protection", "au-pii-tax-identifiers",
			func(t *testing.T, d *definition, _ keywordConfig, _ []string) {
				if d.GuardrailParams.Guardrail != contentFilterKind {
					t.Errorf("guardrail = %q", d.GuardrailParams.Guardrail)
				}
			}},
		{"mode", "baseline-pii-protection", "credentials-api-keys",
			func(t *testing.T, _ *definition, _ keywordConfig, hooks []string) {
				if len(hooks) != 1 || hooks[0] != "pre_call" {
					t.Errorf("hooks = %v", hooks)
				}
			}},
		{"patterns/prebuilt", "baseline-pii-protection", "au-pii-tax-identifiers",
			func(t *testing.T, _ *definition, cfg keywordConfig, _ []string) {
				if len(cfg.Patterns) != 3 || cfg.Patterns[0].Preset != "au_tfn" || cfg.Patterns[0].Action != "mask" {
					t.Errorf("patterns = %+v", cfg.Patterns)
				}
			}},
		{"patterns/regex", "uae-regulatory-compliance", "uae-data-protection-pii",
			func(t *testing.T, _ *definition, cfg keywordConfig, _ []string) {
				found := false
				for _, p := range cfg.Patterns {
					if p.Regex != "" && p.Name != "" {
						found = true
					}
				}
				if !found {
					t.Errorf("no regex pattern in %+v", cfg.Patterns)
				}
			}},
		{"blocked_words array", "aviation-operations-security", "aviation-ops-data-protection",
			func(t *testing.T, _ *definition, cfg keywordConfig, _ []string) {
				if len(cfg.Words) == 0 || cfg.Words[0].Value != "crew roster" || cfg.Words[0].Action != "block" {
					t.Errorf("words = %+v", cfg.Words)
				}
			}},
		{"blocked_words placeholder", "competitor-mention-detection", "competitor-input-blocker",
			func(t *testing.T, _ *definition, cfg keywordConfig, _ []string) {
				if len(cfg.Words) == 0 || strings.Contains(cfg.Words[0].Value, "{{") {
					t.Errorf("words = %+v", cfg.Words)
				}
			}},
		{"pattern_redaction_format", "baseline-pii-protection", "au-pii-tax-identifiers",
			func(t *testing.T, _ *definition, cfg keywordConfig, _ []string) {
				if cfg.MaskTag != "[{pattern_name}_REDACTED]" {
					t.Errorf("mask_tag = %q", cfg.MaskTag)
				}
			}},
		{"categories", "nsfw-content-filter-basic", "nsfw-content-filter-english-only",
			func(t *testing.T, _ *definition, cfg keywordConfig, _ []string) {
				if len(cfg.Categories) == 0 {
					t.Errorf("categories empty")
				}
			}},
		{"category_file", "pdpa-singapore", "sg-pdpa-do-not-call",
			func(t *testing.T, _ *definition, cfg keywordConfig, _ []string) {
				found := false
				for _, raw := range cfg.Categories {
					var c categoryRef
					_ = json.Unmarshal(raw, &c)
					if c.CategoryFile != "" {
						found = true
					}
				}
				if !found {
					t.Errorf("category_file not preserved: %s", cfg.Categories)
				}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			tmpl := mustTemplate(t, tc.templateID)
			var lists *wordLists
			if tmpl.LLMEnrichment != nil {
				lists = stubLists()
			}
			var d *definition
			for i := range tmpl.GuardrailDefinitions {
				if tmpl.GuardrailDefinitions[i].GuardrailName == tc.definition {
					d = &tmpl.GuardrailDefinitions[i]
					break
				}
			}
			if d == nil {
				t.Fatalf("definition %q not found in %q", tc.definition, tc.templateID)
			}
			cfgRaw, hooks, err := buildConfig(d, values, lists)
			if err != nil {
				t.Fatalf("buildConfig: %v", err)
			}
			if cfg := configOf(t, cfgRaw); len(cfg.Words)+len(cfg.Patterns) > 0 {
				if err := mustKeywordKind(t, store).Validate(cfgRaw); err != nil {
					t.Fatalf("Validate: %v", err)
				}
			}
			tc.check(t, d, configOf(t, cfgRaw), hooks)
		})
	}

	// default_on / on_violation 只出现在被跳过的 mcp_security 定义里。
	t.Run("default_on and on_violation", func(t *testing.T) {
		tmpl := mustTemplate(t, "mcp-security-unregistered-server-block")
		d := &tmpl.GuardrailDefinitions[0]
		if d.GuardrailParams.DefaultOn == nil || !*d.GuardrailParams.DefaultOn || d.GuardrailParams.OnViolation != "block" {
			t.Fatalf("mcp_security keys lost: %+v", d.GuardrailParams)
		}
		result, err := Instantiate(context.Background(), newTemplateStore(t), tmpl.ID, nil, 0, "")
		if err != nil {
			t.Fatalf("Instantiate: %v", err)
		}
		if len(result.Created) != 0 || len(result.Skipped) != 1 {
			t.Fatalf("result = %+v", result)
		}
	})
}

func TestListSummaries(t *testing.T) {
	items := List()
	if len(items) != 16 {
		t.Fatalf("List() = %d, want 16", len(items))
	}
	var unavailable, parameterized int
	for _, it := range items {
		if !it.Available {
			unavailable++
			if it.ID != "mcp-security-unregistered-server-block" {
				t.Errorf("unavailable template = %q", it.ID)
			}
		}
		if it.RequiresParameters {
			parameterized++
			if len(it.Parameters) != 1 || it.Parameters[0].Name != "brand_name" || !it.Parameters[0].Required {
				t.Errorf("%s parameters = %+v", it.ID, it.Parameters)
			}
		}
		if it.DefinitionCount == 0 || it.Title == "" {
			t.Errorf("summary incomplete: %+v", it)
		}
	}
	if unavailable != 1 || parameterized != 2 {
		t.Errorf("unavailable = %d, parameterized = %d", unavailable, parameterized)
	}
}

// TestMCPSecuritySkipped 钉死「整条定义跳过，模板标为不可用」。
func TestMCPSecuritySkipped(t *testing.T) {
	store := newTemplateStore(t)
	result, err := Instantiate(context.Background(), store, "mcp-security-unregistered-server-block", nil, 0, "")
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	if len(result.Created) != 0 || len(result.Skipped) != 1 ||
		result.Skipped[0].Name != "mcp-security-block" ||
		!strings.Contains(result.Skipped[0].Reason, "mcp_security") {
		t.Fatalf("result = %+v", result)
	}
	if n := guardrailCount(t, store); n != 0 {
		t.Errorf("guardrails = %d, want 0", n)
	}
}

// TestNameConflictSkipped 钉死「撞名跳过并报告，不覆盖不改名」。
func TestNameConflictSkipped(t *testing.T) {
	store := newTemplateStore(t)
	tmpl := mustTemplate(t, "baseline-pii-protection")
	conflict := tmpl.GuardrailDefinitions[0].GuardrailName
	original := &model.Guardrail{
		Name: conflict, Kind: "keyword", Enabled: true, EventHooks: `["pre_call"]`,
		Action: "block", FailureMode: "fail_closed", StreamMode: "observe", TimeoutMS: 5000,
		Config: `{"words":[{"value":"existing","action":"block"}]}`,
	}
	if err := store.CreateGuardrail(context.Background(), original); err != nil {
		t.Fatalf("seed conflict: %v", err)
	}
	result, err := Instantiate(context.Background(), store, tmpl.ID, nil, 0, "")
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	if len(result.Created) != 2 || len(result.Skipped) != 1 || result.Skipped[0].Name != conflict ||
		!strings.Contains(result.Skipped[0].Reason, "already exists") {
		t.Fatalf("result = %+v", result)
	}
	got, err := store.GetGuardrailByName(context.Background(), conflict)
	if err != nil {
		t.Fatalf("GetGuardrailByName: %v", err)
	}
	if got.Config != original.Config || !got.Enabled {
		t.Errorf("existing guardrail was overwritten: %+v", got)
	}
	if n := guardrailCount(t, store); n != 3 {
		t.Errorf("guardrails = %d, want 3", n)
	}
}

func TestInstantiatedDisabledAndUnbound(t *testing.T) {
	store := newTemplateStore(t)
	result, err := Instantiate(context.Background(), store, "baseline-pii-protection", nil, 0, "x-")
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	if len(result.Created) != 3 || len(result.Skipped) != 0 {
		t.Fatalf("result = %+v", result)
	}
	rows, err := store.ListGuardrails(context.Background())
	if err != nil {
		t.Fatalf("ListGuardrails: %v", err)
	}
	for _, row := range rows {
		if row.Enabled {
			t.Errorf("%s enabled = true", row.Name)
		}
		if !strings.HasPrefix(row.Name, "x-") {
			t.Errorf("name_prefix lost: %q", row.Name)
		}
		if row.Kind != "keyword" || row.FailureMode != "fail_closed" {
			t.Errorf("%s kind/failure_mode = %q/%q", row.Name, row.Kind, row.FailureMode)
		}
		bindings, err := store.ListGuardrailBindings(context.Background(), row.ID)
		if err != nil {
			t.Fatalf("ListGuardrailBindings: %v", err)
		}
		if len(bindings) != 0 {
			t.Errorf("%s has %d bindings", row.Name, len(bindings))
		}
	}
	all, err := store.ListAllGuardrailBindings(context.Background())
	if err != nil || len(all) != 0 {
		t.Errorf("all bindings = %d, err = %v", len(all), err)
	}
}

// TestTransactionRollback 在事务中制造唯一键冲突，断言此前插入的行也未落库。
func TestTransactionRollback(t *testing.T) {
	store := newTemplateStore(t)
	tmpl := mustTemplate(t, "advanced-au-pii-protection")
	create := func(ctx context.Context, rows []model.Guardrail) error {
		// 追加一条与批次首行撞名的记录：前 8 条已插入后才会触发冲突。
		dup := rows[0]
		dup.ID = 0
		return store.CreateGuardrails(ctx, append(rows, dup))
	}
	_, err := instantiate(context.Background(), store, &tmpl, nil, 0, "", create)
	if err == nil || !errors.Is(err, ErrInstantiate) {
		t.Fatalf("err = %v, want ErrInstantiate", err)
	}
	if n := guardrailCount(t, store); n != 0 {
		t.Errorf("guardrails after rollback = %d, want 0", n)
	}
}

// ---------------------------------------------------------------------------
// Step 2: llm_enrichment
// ---------------------------------------------------------------------------

// TestEnrichmentTwoCalls 钉死两次调用、temperature=0.3、drop_params=True 与 prompt 替换。
func TestEnrichmentTwoCalls(t *testing.T) {
	store, modelID, upstream := newEnrichmentFixture(t)
	result, err := Instantiate(context.Background(), store, "competitor-mention-detection",
		map[string]string{"brand_name": testBrand}, modelID, "")
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	if len(result.Created) != 6 {
		t.Fatalf("created = %v", result.Created)
	}
	bodies := upstream.callBodies()
	if len(bodies) != 2 {
		t.Fatalf("upstream calls = %d, want 2", len(bodies))
	}
	for i, body := range bodies {
		if fmt.Sprint(body["temperature"]) != "0.3" {
			t.Errorf("call %d: temperature=%v, want 0.3", i+1, body["temperature"])
		}
		// drop_params 是客户端侧 kwarg，不是上游请求体字段。
		if _, exists := body["drop_params"]; exists {
			t.Errorf("call %d: drop_params must not be sent upstream", i+1)
		}
	}
	first := promptOf(t, bodies[0])
	if !strings.Contains(first, testBrand) || strings.Contains(first, "{{brand_name}}") {
		t.Errorf("discovery prompt did not substitute brand: %q", first)
	}
	if !strings.Contains(first, "Return ONLY company/brand names") {
		t.Errorf("discovery prompt is not llm_enrichment.prompt: %q", first)
	}
	second := promptOf(t, bodies[1])
	for _, want := range []string{"3-5 common misspellings", "Alpha Airways", "BetaAir", "Gamma Airlines", "EXACT original name"} {
		if !strings.Contains(second, want) {
			t.Errorf("variations prompt missing %q: %q", want, second)
		}
	}
}

func promptOf(t *testing.T, body map[string]any) string {
	t.Helper()
	rows, ok := body["messages"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("messages = %v", body["messages"])
	}
	row, ok := rows[0].(map[string]any)
	if !ok {
		t.Fatalf("message = %v", rows[0])
	}
	content, _ := row["content"].(string)
	return content
}

// TestEnrichmentProducesThreeWordLists 逐条断言三套词表落到正确的定义上。
func TestEnrichmentProducesThreeWordLists(t *testing.T) {
	store, modelID, _ := newEnrichmentFixture(t)
	_, err := Instantiate(context.Background(), store, "competitor-mention-detection",
		map[string]string{"brand_name": testBrand}, modelID, "")
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	rows, err := store.ListGuardrails(context.Background())
	if err != nil {
		t.Fatalf("ListGuardrails: %v", err)
	}
	byName := make(map[string]keywordConfig)
	for _, row := range rows {
		byName[row.Name] = configOf(t, json.RawMessage(row.Config))
	}
	wantLists := buildWordLists([]string{"Alpha Airways", "BetaAir", "Gamma Airlines"}, map[string][]string{
		"Alpha Airways":  {"Alpha Air", "Alfa Airways"},
		"BetaAir":        {"Beta Air", "B-Air"},
		"Gamma Airlines": {"G Airlines", "Gamma Air"},
	}, testBrand)
	cases := []struct {
		name string
		list []wordRule
	}{
		{"competitor-input-blocker", wantLists.competitors},
		{"competitor-output-blocker", wantLists.competitors},
		{"competitor-recommendation-input-filter", wantLists.recommendation},
		{"competitor-recommendation-output-filter", wantLists.recommendation},
		{"competitor-comparison-input-filter", wantLists.comparison},
		{"competitor-comparison-output-filter", wantLists.comparison},
	}
	for _, tc := range cases {
		cfg, ok := byName[tc.name]
		if !ok {
			t.Fatalf("%s not created", tc.name)
		}
		if len(cfg.Words) != len(tc.list) {
			t.Errorf("%s words = %d, want %d", tc.name, len(cfg.Words), len(tc.list))
			continue
		}
		for i, w := range cfg.Words {
			if w != tc.list[i] {
				t.Errorf("%s words[%d] = %+v, want %+v", tc.name, i, w, tc.list[i])
				break
			}
		}
	}
	// 品牌级两条比较词表只在 comparison 里出现，且恰好两条。
	comparison := byName["competitor-comparison-input-filter"].Words
	brandWords := 0
	for _, w := range comparison {
		if w.Value == "better than "+testBrand || w.Value == testBrand+" is worse" {
			brandWords++
		}
	}
	if brandWords != 2 {
		t.Errorf("brand-level comparison words = %d, want 2", brandWords)
	}
	if containsWord(byName["competitor-input-blocker"].Words, "better than "+testBrand) {
		t.Error("brand-level comparison leaked into competitors list")
	}
}

func containsWord(words []wordRule, value string) bool {
	for _, w := range words {
		if w.Value == value {
			return true
		}
	}
	return false
}

// TestEnrichmentFailureRollsBack 覆盖两次调用各自的失败路径：ErrEnrichment + 0 行。
func TestEnrichmentFailureRollsBack(t *testing.T) {
	for _, failCall := range []int{1, 2} {
		t.Run(fmt.Sprintf("call-%d", failCall), func(t *testing.T) {
			store, modelID, upstream := newEnrichmentFixture(t)
			upstream.setReply(func(call int) (int, string) {
				if call == failCall {
					return http.StatusInternalServerError, "upstream unavailable"
				}
				return successfulEnrichmentReply(call)
			})
			_, err := Instantiate(context.Background(), store, "aviation-operations-security",
				map[string]string{"brand_name": testBrand}, modelID, "")
			if !errors.Is(err, ErrEnrichment) {
				t.Fatalf("err = %v, want ErrEnrichment", err)
			}
			if n := guardrailCount(t, store); n != 0 {
				t.Errorf("guardrails after failed enrichment = %d, want 0", n)
			}
			if got := len(upstream.callBodies()); got != failCall {
				t.Errorf("upstream calls = %d, want %d", got, failCall)
			}
		})
	}
}

func TestEnrichmentRequiresChatModel(t *testing.T) {
	store, _, _ := newEnrichmentFixture(t)
	cases := []struct {
		name    string
		params  map[string]string
		modelID uint
		wantErr error
	}{
		{"missing brand", nil, 1, ErrInvalidParameter},
		{"missing model", map[string]string{"brand_name": testBrand}, 0, ErrInvalidParameter},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Instantiate(context.Background(), store, "competitor-mention-detection", tc.params, tc.modelID, "")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if n := guardrailCount(t, store); n != 0 {
				t.Errorf("guardrails = %d, want 0", n)
			}
		})
	}
}

// TestBrandNamePlaceholderReplaced 钉死 airline-brand-protection-filter 的品牌名替换。
func TestBrandNamePlaceholderReplaced(t *testing.T) {
	store, modelID, _ := newEnrichmentFixture(t)
	_, err := Instantiate(context.Background(), store, "aviation-operations-security",
		map[string]string{"brand_name": testBrand}, modelID, "")
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	row, err := store.GetGuardrailByName(context.Background(), "airline-brand-protection-filter")
	if err != nil {
		t.Fatalf("GetGuardrailByName: %v", err)
	}
	cfg := configOf(t, json.RawMessage(row.Config))
	if !containsWord(cfg.Words, testBrand+" plane crash") ||
		!containsWord(cfg.Words, testBrand+" flight crashed") ||
		!containsWord(cfg.Words, testBrand+" crash landing") {
		t.Errorf("brand placeholder not replaced: %+v", cfg.Words)
	}
	for _, w := range cfg.Words {
		if strings.Contains(w.Value, "{{") {
			t.Errorf("unreplaced placeholder %q", w.Value)
		}
	}
	// 9 条定义全部落库，12 处字符串占位符在两套模板里都不能残留。
	if n := guardrailCount(t, store); n != 9 {
		t.Errorf("guardrails = %d, want 9", n)
	}
	rows, err := store.ListGuardrails(context.Background())
	if err != nil {
		t.Fatalf("ListGuardrails: %v", err)
	}
	for _, r := range rows {
		if strings.Contains(r.Config, "{{") {
			t.Errorf("%s still has a placeholder", r.Name)
		}
	}
}

// TestAllBlockedWordsPlaceholdersReplaced 用真 LLM 夹具实例化两个参数模板，
// 断言 12 处字符串占位符全部被三套词表替换且配置都通过 keyword.Validate。
func TestAllBlockedWordsPlaceholdersReplaced(t *testing.T) {
	for _, id := range []string{"aviation-operations-security", "competitor-mention-detection"} {
		t.Run(id, func(t *testing.T) {
			store, modelID, _ := newEnrichmentFixture(t)
			impl := mustKeywordKind(t, store)
			result, err := Instantiate(context.Background(), store, id,
				map[string]string{"brand_name": testBrand}, modelID, "")
			if err != nil {
				t.Fatalf("Instantiate: %v", err)
			}
			if len(result.Created) == 0 || len(result.Skipped) != 0 {
				t.Fatalf("result = %+v", result)
			}
			rows, err := store.ListGuardrails(context.Background())
			if err != nil {
				t.Fatalf("ListGuardrails: %v", err)
			}
			for _, row := range rows {
				if strings.Contains(row.Config, "{{") {
					t.Errorf("%s contains an unresolved placeholder", row.Name)
				}
				cfg := configOf(t, json.RawMessage(row.Config))
				if len(cfg.Words)+len(cfg.Patterns) > 0 {
					if err := impl.Validate(json.RawMessage(row.Config)); err != nil {
						t.Errorf("%s invalid config: %v", row.Name, err)
					}
				}
				if strings.Contains(row.Name, "competitor") && len(cfg.Words) == 0 {
					t.Errorf("%s has empty words", row.Name)
				}
			}
		})
	}
}

// TestUnknownTemplate 钉死未知 id 的错误分类。
func TestUnknownTemplate(t *testing.T) {
	store := newTemplateStore(t)
	if _, err := Instantiate(context.Background(), store, "no-such-template", nil, 0, ""); !errors.Is(err, ErrUnknownTemplate) {
		t.Errorf("err = %v, want ErrUnknownTemplate", err)
	}
}

// TestCompetitorNameCap 钉死 MAX_COMPETITOR_NAMES=100（不是 prompt 文案里的 30）。
func TestCompetitorNameCap(t *testing.T) {
	lines := make([]string, 0, 130)
	for i := 0; i < 130; i++ {
		lines = append(lines, fmt.Sprintf("%d. Competitor %d", i+1, i))
	}
	got := parseDiscovery(strings.Join(lines, "\n"))
	if len(got) != maxCompetitorNames || maxCompetitorNames != 100 {
		t.Errorf("discovered %d names, want 100", len(got))
	}
}

// TestCategoryReferencesResolve 钉死 37 个不同分类、29 处 category_file 都能解析。
func TestCategoryReferencesResolve(t *testing.T) {
	templates, err := load()
	if err != nil {
		t.Fatalf("load templates: %v", err)
	}
	seen := make(map[string]bool)
	for _, tmpl := range templates {
		for _, d := range tmpl.GuardrailDefinitions {
			for _, c := range d.GuardrailParams.Categories {
				key := c.Category
				if c.CategoryFile != "" {
					key = c.CategoryFile
				}
				if seen[key] {
					continue
				}
				seen[key] = true
				words, err := preset.CategoryWords(key)
				if err != nil || len(words) == 0 {
					t.Errorf("category %q: %d words, err = %v", key, len(words), err)
				}
			}
		}
	}
	if len(seen) != 37 {
		t.Errorf("distinct categories = %d, want 37", len(seen))
	}
}

// TestAllTemplatesInstantiate 逐个实例化 16 个模板，钉死「每条定义都有映射用例」。
func TestAllTemplatesInstantiate(t *testing.T) {
	templates, err := load()
	if err != nil {
		t.Fatalf("load templates: %v", err)
	}
	for _, tmpl := range templates {
		t.Run(tmpl.ID, func(t *testing.T) {
			var store *model.Store
			var modelID uint
			if tmpl.LLMEnrichment != nil {
				store, modelID, _ = newEnrichmentFixture(t)
			} else {
				store = newTemplateStore(t)
			}
			params := map[string]string{}
			if tmpl.LLMEnrichment != nil {
				params["brand_name"] = testBrand
			}
			result, err := Instantiate(context.Background(), store, tmpl.ID, params, modelID, tmpl.ID+"-")
			if err != nil {
				t.Fatalf("Instantiate: %v", err)
			}
			wantCreated, wantSkipped := 0, 0
			for _, d := range tmpl.GuardrailDefinitions {
				if d.GuardrailParams.Guardrail == contentFilterKind {
					wantCreated++
				} else {
					wantSkipped++
				}
			}
			if len(result.Created) != wantCreated || len(result.Skipped) != wantSkipped {
				t.Fatalf("created=%d skipped=%d, want %d/%d", len(result.Created), len(result.Skipped), wantCreated, wantSkipped)
			}
			rows, err := store.ListGuardrails(context.Background())
			if err != nil {
				t.Fatalf("ListGuardrails: %v", err)
			}
			for _, row := range rows {
				if row.Enabled || row.Kind != keywordKind || row.FailureMode != "fail_closed" {
					t.Errorf("%s: enabled=%v kind=%q failure_mode=%q", row.Name, row.Enabled, row.Kind, row.FailureMode)
				}
				if strings.Contains(row.Config, "{{") {
					t.Errorf("%s: unresolved placeholder", row.Name)
				}
				var hooks []string
				if err := json.Unmarshal([]byte(row.EventHooks), &hooks); err != nil || len(hooks) == 0 {
					t.Errorf("%s: event_hooks=%q err=%v", row.Name, row.EventHooks, err)
				}
			}
			all, err := store.ListAllGuardrailBindings(context.Background())
			if err != nil || len(all) != 0 {
				t.Errorf("all bindings=%d err=%v", len(all), err)
			}
		})
	}
}

// TestEnrichmentStrictUpstream 用「未知参数即 400」的严格上游跑两个参数模板，
// 钉死 drop_params 不出现在出站请求体（客户端侧 kwarg 语义）。
func TestEnrichmentStrictUpstream(t *testing.T) {
	for _, id := range []string{"aviation-operations-security", "competitor-mention-detection"} {
		t.Run(id, func(t *testing.T) {
			store, modelID, upstream := newEnrichmentFixture(t)
			upstream.setStrict(true)
			result, err := Instantiate(context.Background(), store, id,
				map[string]string{"brand_name": testBrand}, modelID, "")
			if err != nil {
				t.Fatalf("strict upstream rejected the enrichment request: %v", err)
			}
			if len(result.Created) == 0 {
				t.Fatalf("result = %+v", result)
			}
			bodies := upstream.callBodies()
			if len(bodies) != 2 {
				t.Fatalf("upstream calls = %d, want 2", len(bodies))
			}
			for i, body := range bodies {
				for key := range body {
					switch key {
					case "model", "messages", "temperature":
					default:
						t.Errorf("call %d: unsupported upstream parameter %q", i+1, key)
					}
				}
			}
		})
	}
}
