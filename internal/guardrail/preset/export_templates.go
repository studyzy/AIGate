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

package preset

import "fmt"

// PolicyTemplates 返回嵌入的 policy_templates.json 原始字节，供 template 包解析。
//
// 本包只负责把内嵌数据交出去，不解释模板结构：字段映射、占位符替换与
// guardrail_params 语义全部由 internal/guardrail/template 负责（单一职责）。
// 返回的是 embed.FS 读取出的副本，调用方可以就地反序列化。
func PolicyTemplates() ([]byte, error) {
	raw, err := presetData.ReadFile(dataDir + "/policy_templates.json")
	if err != nil {
		return nil, fmt.Errorf("read policy_templates.json: %w", err)
	}
	return raw, nil
}

// policyTemplateLocales 是模板展示字段覆盖文件的语言代码映射；加语种时加一项并嵌入对应文件。
var policyTemplateLocales = map[string]string{
	"zh-CN": "data/policy_templates_zh.json",
}

// PolicyTemplatesLocalized 返回 lang 对应的模板展示字段覆盖数据。
// 没有该语言的覆盖文件时 ok 为 false，由调用方回退英文。
func PolicyTemplatesLocalized(lang string) (raw []byte, ok bool, err error) {
	p, found := policyTemplateLocales[lang]
	if !found {
		return nil, false, nil
	}
	raw, err = presetData.ReadFile(p)
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", p, err)
	}
	return raw, true, nil
}
