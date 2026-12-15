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

package proxy

// 回显改写的白盒边界用例：这些是纯函数，直接驱动比经 HTTP 更精确。

import (
	"net/http"
	"strings"
	"testing"
)

// TestRewriteJSONModelFieldLeavesNonStringModel 覆盖 model 值为非字符串（null/数字/对象）时
// 一律不改写：改写成字符串会破坏上游契约。代码与注释必须一致。
func TestRewriteJSONModelFieldLeavesNonStringModel(t *testing.T) {
	for _, body := range []string{
		`{"id":"x","model":null,"choices":[]}`,
		`{"id":"x","model":123,"choices":[]}`,
		`{"id":"x","model":{"name":"a"},"choices":[]}`,
		`{"id":"x","message":{"model":null}}`,
		`{"id":"x","choices":[]}`,
		`[{"model":"a"}]`,
		`not json`,
	} {
		if got := string(rewriteJSONModelField([]byte(body), "Downstream")); got != body {
			t.Errorf("rewriteJSONModelField(%s) = %s, want the input unchanged", body, got)
		}
	}
	// 字符串值仍必须被替换（正面控制组）。
	if got := string(rewriteJSONModelField([]byte(`{"model":"up"}`), "Downstream")); got != `{"model":"Downstream"}` {
		t.Errorf("string model not rewritten: %s", got)
	}
	// 嵌套 message.model 同样处理。
	nested := `{"type":"message_start","message":{"model":"up","id":"m"}}`
	want := `{"type":"message_start","message":{"model":"Downstream","id":"m"}}`
	if got := string(rewriteJSONModelField([]byte(nested), "Downstream")); got != want {
		t.Errorf("nested rewrite = %s, want %s", got, want)
	}
}

// TestSSEModelEchoWriterHoldsPartialLine 覆盖半行不下发：Flush 不得写出未成行的残留字节。
func TestSSEModelEchoWriterHoldsPartialLine(t *testing.T) {
	rec := &recordingWriter{}
	echo := newSSEModelEchoWriter(rec, rec, "Downstream")
	if echo == nil {
		t.Fatal("writer not constructed")
	}

	// 前半段（未到换行）：不得写出任何字节。
	if _, err := echo.Write([]byte(`data: {"model":"up"`)); err != nil {
		t.Fatalf("write first half: %v", err)
	}
	echo.Flush()
	if rec.body.String() != "" {
		t.Fatalf("partial line leaked before the newline: %q", rec.body.String())
	}

	// 后半段补齐：整行改写后一次下发。
	if _, err := echo.Write([]byte(`,"x":1}` + "\n")); err != nil {
		t.Fatalf("write second half: %v", err)
	}
	echo.Finish()
	if got, want := rec.body.String(), `data: {"model":"Downstream","x":1}`+"\n"; got != want {
		t.Fatalf("rewritten line = %q, want %q", got, want)
	}
}

// recordingWriter 是同时实现 http.ResponseWriter 与 http.Flusher 的最小记录器。
type recordingWriter struct {
	body       strings.Builder
	header     http.Header
	flushCount int
}

func (w *recordingWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *recordingWriter) Write(p []byte) (int, error) { return w.body.Write(p) }
func (w *recordingWriter) WriteHeader(int)             {}
func (w *recordingWriter) Flush()                      { w.flushCount++ }
