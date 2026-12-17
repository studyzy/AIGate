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

// Package jsonx 提供 JSON 字段的区间级改写工具：只替换某个字段的字符串值，
// 其余字节（字段顺序、空白、数字格式）逐字保留，避免整包重编码导致的精度/顺序变化。
package jsonx

import (
	"bytes"
	"encoding/json"
)

// ReplaceModelField 把 JSON 对象顶层 model 字段的字符串值替换为 name，
// 其余字节原样保留；没有该字段、值不是字符串（含 null）或入参不是 JSON 对象时返回原值。
//
// 顶层没有 model 时向下看一层 "message"：Anthropic 的 message_start 事件把 model
// 放在 message 对象里（事件自身的 type 字段在顶层）。只多看这一层，避免在任意深度
// 误改客户端自定义字段。
func ReplaceModelField(body []byte, name string) []byte {
	if name == "" || len(body) == 0 {
		return body
	}
	if out, ok := rewriteModelKeyAtTopLevel(body, name); ok {
		return out
	}
	return rewriteNestedMessageModel(body, name)
}

// ReplaceTopLevelModel 只替换 JSON 对象顶层 model 字段的字符串值；
// 找不到或值不是字符串时返回 (body, false)。
func ReplaceTopLevelModel(body []byte, name string) ([]byte, bool) {
	return rewriteModelKeyAtTopLevel(body, name)
}

func rewriteModelKeyAtTopLevel(body []byte, name string) ([]byte, bool) {
	start, end, ok := findTopLevelValueRange(body, "model")
	if !ok {
		return body, false
	}
	return replaceJSONStringAt(body, start, end, name)
}

func rewriteNestedMessageModel(body []byte, name string) []byte {
	start, end, ok := findTopLevelValueRange(body, "message")
	if !ok {
		return body
	}
	rewritten, ok := rewriteModelKeyAtTopLevel(body[start:end], name)
	if !ok {
		return body
	}
	out := make([]byte, 0, len(body)-(end-start)+len(rewritten))
	out = append(out, body[:start]...)
	out = append(out, rewritten...)
	out = append(out, body[end:]...)
	return out
}

// findTopLevelValueRange 返回顶层 key 的值在 body 中的字节区间 [start, end)。
func findTopLevelValueRange(body []byte, key string) (int, int, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return 0, 0, false
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return 0, 0, false
		}
		name, ok := tok.(string)
		if !ok {
			return 0, 0, false
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return 0, 0, false
		}
		if name != key {
			continue
		}
		end := int(dec.InputOffset())
		start := end - len(raw)
		if start < 0 || end > len(body) {
			return 0, 0, false
		}
		return start, end, true
	}
	return 0, 0, false
}

func replaceJSONStringAt(body []byte, start, end int, name string) ([]byte, bool) {
	raw := body[start:end]
	if len(raw) == 0 || raw[0] != '"' {
		return body, false
	}
	var current string
	if err := json.Unmarshal(raw, &current); err != nil {
		return body, false
	}
	if current == name {
		return body, true
	}
	quoted, err := json.Marshal(name)
	if err != nil {
		return body, false
	}
	out := make([]byte, 0, len(body)-len(raw)+len(quoted))
	out = append(out, body[:start]...)
	out = append(out, quoted...)
	out = append(out, body[end:]...)
	return out, true
}
