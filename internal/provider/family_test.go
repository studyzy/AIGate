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

package provider_test

import (
	"testing"

	"aigate/internal/protocol"
	"aigate/internal/provider"
)

func TestProtocolFamily(t *testing.T) {
	cases := map[string]string{
		protocol.TypeOpenAICompletions:     "chat",
		protocol.TypeAnthropicMessages:     "chat",
		protocol.TypeGeminiGenerateContent: "chat",
		protocol.TypeOpenAIDecisions:       "decision",
		protocol.TypeSystemOne:             "decision",
		protocol.TypeOpenAIEmbeddings:      "embedding",
		"":                                 "chat",
	}
	for mt, want := range cases {
		if got := provider.ProtocolFamily(mt); got != want {
			t.Errorf("ProtocolFamily(%q) = %q, want %q", mt, got, want)
		}
	}
	if !provider.IsEmbeddingModelType(protocol.TypeOpenAIEmbeddings) {
		t.Fatal("IsEmbeddingModelType(openai-embeddings) = false")
	}
	if provider.IsEmbeddingModelType(protocol.TypeOpenAICompletions) {
		t.Fatal("IsEmbeddingModelType(openai-completions) = true")
	}
}
