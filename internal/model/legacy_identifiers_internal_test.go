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
// 为什么必须靠文本断言：本重构把表名与模型维度列名一起改了（旧名见下方 legacyIdentifiers），
// 而 GORM 的 Joins/Where/Select 参数是**字符串**——写错不会编译报错，
// 只会在运行期变成 unknown table / unknown column。因此这里直接扫源码字面量，
// 把「漏改一处裸 SQL」挡在单测阶段，而不是等 e2e 或生产环境。
//
// 扫描范围覆盖全部可能写裸 SQL 的包（与 Task 11 brief 的 Files 段一致）：internal/ 全部
// 子包 + test/e2e。test/e2e 带 e2e build tag，默认不参与 go test，但文本扫描与 tag 无关，
// 所以 CI 的 go test ./... 同样能拦住它。

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// legacyIdentifiers 是本次改名后不得再出现在源码字面量里的旧标识。
//
// 刻意不含两张已删除的旧表名：它们由 TestNoLegacyIdentifiers（legacy_structure_internal_test.go）
// 与 TestInitSQLDropsLegacyStructures 承担。
var legacyIdentifiers = []string{"ai_models", "ai_model_id"}

// legacyScanFileName 是本测试自身的文件名：扫描时跳过它，否则断言清单里的旧标识字面量会自报。
const legacyScanFileName = "legacy_identifiers_internal_test.go"

// absenceMarker 标记「这一行是有意断言旧标识已消失」的豁免。
//
// 为什么不整文件豁免：源码里正常代码与断言代码混在同一文件（如 schema_parity 测试），
// 文件级白名单会把该文件里真正漏改的裸 SQL 一起放过。行级标记把豁免面压到最小，
// 且必须显式写出，review 时一眼可见。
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
				for _, legacy := range legacyIdentifiers {
					if strings.Contains(line, legacy) {
						t.Errorf("%s:%d: 仍出现旧标识 %q（应改为 provider_models / provider_model_id）: %s",
							rel, i+1, legacy, strings.TrimSpace(line))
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
