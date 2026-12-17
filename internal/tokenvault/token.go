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

package tokenvault

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// 令牌格式：[[AIGATE_PII:<TYPE>:<ID>]]
//
// 前缀足够「非自然语言」，实测模型倾向原样复述；随机 ID 而非顺序编号，避免跨请求
// 可猜与可伪造。
const (
	tokenPrefix = "[[AIGATE_PII:"
	tokenSuffix = "]]"
	// maxTypeLen 是 TYPE 的最大长度；连同前缀后缀与 16 位 hex ID，整串最长 64 字节。
	maxTypeLen = 32
	// idBytes 是随机 ID 的字节数（8 字节 → 16 位小写 hex，64-bit 不可枚举）。
	idBytes = 8
)

// dedupePurpose 是去重索引 HMAC 子密钥的派生用途标签。
const dedupePurpose = "tokenvault:dedupe"

// NormalizeType 把规则类型名规整成令牌里的 TYPE：转大写、只保留 [A-Z0-9_]、截断到
// maxTypeLen。规整后为空时返回空串，调用方据此降级为不可逆 mask。
func NormalizeType(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(s)) {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		}
		if b.Len() >= maxTypeLen {
			break
		}
	}
	return b.String()
}

// newTokenID 生成 16 位小写 hex 的随机 ID。
func newTokenID() (string, error) {
	var b [idBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate token id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// formatToken 拼出完整令牌串。
func formatToken(typ, id string) string {
	return tokenPrefix + typ + ":" + id + tokenSuffix
}

// dedupeField 返回去重索引的 Hash field：d:<HMAC-SHA256(子密钥, typ \x00 text) 的 hex>。
//
// 必须用 HMAC 而不是裸 sha256：手机号、证件号等低熵 PII 可被字典反推。
func dedupeField(key []byte, typ, text string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(typ))
	mac.Write([]byte{0})
	mac.Write([]byte(text))
	return "d:" + hex.EncodeToString(mac.Sum(nil))
}

// entryField 返回存放密文的 Hash field。
func entryField(id string) string { return "t:" + id }
