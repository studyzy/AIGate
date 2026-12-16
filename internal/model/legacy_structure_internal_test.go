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

// 白盒单测：旧结构（表、列、符号）在源码字面量层面已被彻底删除。
//
// 与 Task 11 的 TestNoRawSQLLegacyIdentifiers（禁旧上游表名与其模型维度列名）互补：
// 本文件禁的是 Task 12 删除的**结构性旧件**——两张旧表与只服务旧解析链的符号。
// 为什么同样必须靠文本断言：GORM 的 Joins/Where/Select 参数是字符串，写错不会编译报错，
// 只会在运行期变成 unknown table / unknown column；而「函数已删除」这类断言编译器会兜底，
// 唯独裸 SQL 与字符串常量会静默漏过。

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// legacyStructureIdentifiers 是 Task 12 删除后不得再出现在源码字面量里的旧标识。
//
// 刻意不含 api_key / role / sort_order 这类通用词：它们在中转、MCP 授权等语境里仍然合法。
var legacyStructureIdentifiers = []string{
	"model_routers",
	"api_key_models",
	"user_key_required",
	"ResolveModelForKey",
	"X-AIGate-Router-Id",
}

// legacyStructurePatterns 是需要词边界才能断言的旧标识：AIModelID 是 openAIModelID
// （e2e 的上游模型名常量）的子串，纯子串匹配会误报，故用 \b 限定为完整标识符。
var legacyStructurePatterns = []*regexp.Regexp{
	regexp.MustCompile(`\bAIModelID\b`),
}

// scanSelfFiles 是本族扫描测试自身的文件名：它们必须把旧标识写成字面量才能断言其消失。
var scanSelfFiles = map[string]bool{
	"legacy_identifiers_internal_test.go": true,
	"legacy_structure_internal_test.go":   true,
}

// TestNoLegacyIdentifiers 扫描 internal/ 与 test/e2e/ 的全部 .go 源码，断言不再出现
// legacyStructureIdentifiers 与 legacyStructurePatterns 里的旧标识。
//
// 豁免采用行级标记（absenceMarker，见 legacy_identifiers_internal_test.go）：整文件豁免会
// 把同一文件里真正漏改的裸 SQL 一起放过，行级标记把豁免面压到最小且 review 时一眼可见。
func TestNoLegacyIdentifiers(t *testing.T) {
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
			if scanSelfFiles[filepath.Base(path)] {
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
				for _, legacy := range legacyStructureIdentifiers {
					if strings.Contains(line, legacy) {
						t.Errorf("%s:%d: 仍出现旧标识 %q（Task 12 已删除该结构）: %s",
							rel, i+1, legacy, strings.TrimSpace(line))
					}
				}
				for _, re := range legacyStructurePatterns {
					if re.MatchString(line) {
						t.Errorf("%s:%d: 仍出现旧标识 %q（应为 ProviderModelID）: %s",
							rel, i+1, re.String(), strings.TrimSpace(line))
					}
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

// TestInitSQLDropsLegacyStructures 断言旧表与旧列在 MySQL 建表脚本与 GORM 模型两侧同时消失。
//
// 与 TestInitSQLMatchesModels 的分工：后者是双向精确比对，两侧同时漏改时依旧通过；
// 这里直接把旧名字钉死为不存在——删表/删列不会有编译错误，只能靠这条断言兜底。
func TestInitSQLDropsLegacyStructures(t *testing.T) {
	store, err := Open(DBTypeSQLite, "file:"+filepath.Join(t.TempDir(), "schema.db")+"?_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}

	sides := map[string]map[string]map[string]bool{
		"sql/init.sql": initSQLTables(t),
		"GORM 模型":      modelTables(t, store),
	}
	goneTables := []string{"model_routers", "api_key_models"}
	for side, tables := range sides {
		for _, gone := range goneTables {
			if _, ok := tables[gone]; ok {
				t.Errorf("%s 仍定义旧表 %q（Task 12 已删除）", side, gone)
			}
		}
		// settings 的 8 个 auto_router_* 列同批删除；6 个 DefaultAutoRouter* 常量是
		// 决策策略配置默认值，与列无关，保留。
		settings, ok := tables["settings"]
		if !ok {
			t.Errorf("%s 缺少表 %q", side, "settings")
			continue
		}
		for col := range settings {
			if strings.HasPrefix(col, "auto_router_") {
				t.Errorf("%s 的 settings 仍保留废弃列 %q", side, col)
			}
		}
	}
}
