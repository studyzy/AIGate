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

package provider

// 本文件定义协议族（chat / decision / embedding）判定：入口守卫、候选过滤与
// 跨族变更校验共用同一口径，避免散落的布尔判断出现分歧。

import (
	"aigate/internal/protocol"
)

// 协议族取值。
const (
	// FamilyChat 是对话类协议族（含未知/空串，按既有兜底行为归入）。
	FamilyChat = "chat"
	// FamilyDecision 是决策协议族（openai-decisions / systemone）。
	FamilyDecision = "decision"
	// FamilyEmbedding 是嵌入协议族（openai-embeddings）。
	FamilyEmbedding = "embedding"
)

// ProtocolFamily 返回协议所属的族。空串与未知协议按 chat 处理（与 GetProvider 的兜底一致）。
func ProtocolFamily(modelType string) string {
	switch modelType {
	case protocol.TypeOpenAIDecisions, protocol.TypeSystemOne:
		return FamilyDecision
	case protocol.TypeOpenAIEmbeddings:
		return FamilyEmbedding
	default:
		return FamilyChat
	}
}

// IsEmbeddingModelType 报告 model_type 是否属于嵌入协议族。
func IsEmbeddingModelType(modelType string) bool {
	return ProtocolFamily(modelType) == FamilyEmbedding
}
