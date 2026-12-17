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

package model

// 白盒单测：源码文本层面的旧标识扫描。
//
// 为什么必须靠文本断言：ai_model 合并把 provider_models / service_models 两张表
// 收敛成一张 ai_model，关联边表改名 ai_model_targets（旧名见下方 legacyIdentifiers），
// 而 GORM 的 Joins/Where/Select 参数是**字符串**——写错不会编译报错，
// 只会在运行期变成 unknown table / unknown column。因此这里直接扫源码字面量，
// 把「漏改一处裸 SQL」挡在单测阶段，而不是等 e2e 或生产环境。
//
// 扫描范围覆盖全部可能写裸 SQL 的包：internal/ 全部子包 + test/e2e。test/e2e 带 e2e
// build tag，默认不参与 go test，但文本扫描与 tag 无关，所以 CI 的 go test ./... 同样能拦住它。
//
// 刻意不列入禁词的三个名字：
//   - ProviderModelID：Candidate / Resolved 上保留的 Go 字段名（对外 JSON 契约不变）；
//   - api_key_service_models：密钥可见性绑定表，表名保持不变；
//   - 对外协议名「provider-models」/「service-models」/ 导入负载字段里的
//     provider_models / service_models：与库表名无关的 HTTP/JSON 契约。
//
// 边界规则（免费表名保留导致的子串冲突）：
// 保留表 api_key_service_models 本身含有「service_models」子串，其索引名
// idx_api_key_service_models_* 同理。若按纯子串匹配，所有引用该表的合法裸 SQL
// 都会被误报。因此命中后还要看边界：只有当该次出现落在 keptTableIdentifiers
// 之一里面时才放行；其它任何位置的「service_models」仍算违规。
// 该规则只豁免「被保留表名包住」的写法，不会放过真正的旧表名裸 SQL。

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// legacyIdentifiers 是 ai_model 合并后不得再出现在源码字面量里的旧标识。
//
// ai_models / ai_model_id 是更早一次改名的遗留禁词，继续保留。
// provider_models / service_models / service_model_targets 是本次合并删除的旧表名。
var legacyIdentifiers = []string{
	"ai_models", "ai_model_id",
	"provider_models", "service_models", "service_model_targets",
}

// keptTableIdentifiers 是合并后仍然保留、但名字里含有 legacyIdentifiers 子串的合法标识：
// 密钥可见性绑定表 api_key_service_models 与其唯一索引 idx_api_key_service_models_model_id。
// 命中旧标识时，若该次出现被这些标识完整包住，则不算违规。
var keptTableIdentifiers = []string{
	"api_key_service_models",
	"api_key_service_model",
	"idx_api_key_service_models_model_id",
}

// legacyOccurrenceIsKept 判断 line 中从 index 开始的 legacy 出现是否只是 keptTableIdentifiers
// 的一部分：取所有覆盖该 index 的 kept 标识，命中即放行。
func legacyOccurrenceIsKept(line string, index int, legacy string) bool {
	end := index + len(legacy)
	for _, kept := range keptTableIdentifiers {
		for from := 0; from+len(kept) <= len(line); from++ {
			if line[from:from+len(kept)] != kept {
				continue
			}
			if from <= index && end <= from+len(kept) {
				return true
			}
		}
	}
	return false
}

// legacyOccurrences 返回 line 中不被 keptTableIdentifiers 包住的旧标识出现（按首次出现去重）。
func legacyOccurrences(line string) []string {
	var hits []string
	for _, legacy := range legacyIdentifiers {
		offset := 0
		for {
			at := strings.Index(line[offset:], legacy)
			if at < 0 {
				break
			}
			index := offset + at
			if !legacyOccurrenceIsKept(line, index, legacy) {
				if !slices.Contains(hits, legacy) {
					hits = append(hits, legacy)
				}
			}
			offset = index + len(legacy)
		}
	}
	return hits
}

// legacyScanFileName 是本测试自身的文件名：扫描时跳过它，否则断言清单里的旧标识字面量会自报。
const legacyScanFileName = "legacy_identifiers_internal_test.go"

// absenceMarker 标记「这一行是有意断言旧标识已消失」的豁免。
//
// 为什么不整文件豁免：源码里正常代码与断言代码混在同一文件（如 schema_parity 测试），
// 文件级白名单会把该文件里真正漏改的裸 SQL 一起放过。行级标记把豁免面压到最小，
// 且必须显式写出，review 时一眼可见。
//
// 也用于保留下来的管理面 JSON 契约键（导入负载的 provider_models / service_models 段与
// GET /admin/service-models 的 service_models 列表字段）：Task 3 刻意保留这两个资源视图与
// 导入段，键名与库表名无关，不能按旧表名处理，故逐行标记豁免而不是改名。
const absenceMarker = "renamed:asserts-absence"

// TestNoRawSQLLegacyIdentifiers 扫描 internal/ 与 test/e2e/ 的全部 .go 源码，
// 断言不再出现 legacyIdentifiers 里的旧字面量（有意断言旧名消失的行除外）。
func TestNoRawSQLLegacyIdentifiers(t *testing.T) {
	root := repoRootDir(t)

	roots := []string{
		filepath.Join(root, "internal"),
		filepath.Join(root, "test", "e2e"),
	}

	var scanned int
	for _, dir := range roots {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("扫描根目录不可读 %s: %v", dir, err)
		}
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") {
				return nil
			}
			// 跳过本文件：它必须把旧标识写成字面量才能断言它们不存在。
			if filepath.Base(path) == legacyScanFileName {
				return nil
			}
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			scanned++
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				rel = path
			}
			for i, line := range strings.Split(string(raw), "\n") {
				if strings.Contains(line, absenceMarker) {
					continue
				}
				seen := map[string]bool{}
				for _, legacy := range legacyOccurrences(line) {
					if seen[legacy] {
						continue
					}
					seen[legacy] = true
					t.Errorf("%s:%d: 仍出现旧标识 %q（应改为 ai_model / ai_model_targets）: %s",
						rel, i+1, legacy, strings.TrimSpace(line))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("遍历 %s: %v", dir, err)
		}
	}

	// 防空转：扫描面塌成 0 个文件时断言会「因为没看任何东西」而通过。
	if scanned < 100 {
		t.Fatalf("只扫描到 %d 个 .go 文件，扫描范围疑似失效", scanned)
	}
}

// TestLegacyOccurrenceBoundary 钉住边界规则本身：保留表名 api_key_service_models 里的
// 「service_models」不算违规，其余位置（含前缀/后缀拼接）仍然算命中。
// 防止未来有人把豁免从「包在保留表名里」放宽成「包含即放行」，从而漏掉真正的旧表名裸 SQL。
func TestLegacyOccurrenceBoundary(t *testing.T) {
	cases := []struct {
		line string
		want []string
	}{
		{"JOIN api_key_service_models ON api_key_service_models.model_id = ai_model.id", nil},
		{"index:idx_api_key_service_models_model_id", nil},
		{`db.QueryRow("SELECT model_id FROM provider_models WHERE id = ?")`, []string{"provider_models"}},
		{"JOIN service_models ON service_models.id = ai_model.id", []string{"service_models"}},
		{"FROM service_model_targets WHERE id = ?", []string{"service_model_targets"}},
		// 前缀拼接不改变判定：保留表名仍完整出现，故仍豁免。
		{"xapi_key_service_models", nil},
		// 同一行里既用了保留表名又写了旧表名：旧表名那次出现仍要报。
		{"JOIN api_key_service_models ON service_models.id = ai_model.id", []string{"service_models"}},
	}
	for _, tc := range cases {
		got := legacyOccurrences(tc.line)
		if len(got) != len(tc.want) {
			t.Errorf("legacyOccurrences(%q) = %v, want %v", tc.line, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("legacyOccurrences(%q) = %v, want %v", tc.line, got, tc.want)
				break
			}
		}
	}
}

// repoRootDir 返回仓库根目录（internal/model 的上两级）。
func repoRootDir(t *testing.T) string {
	t.Helper()

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("解析仓库根目录: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("仓库根目录缺少 go.mod（%s）: %v", root, err)
	}
	return root
}
