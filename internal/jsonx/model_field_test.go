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

package jsonx_test

import (
	"testing"

	"aigate/internal/jsonx"
)

func TestReplaceModelField(t *testing.T) {
	in := []byte(`{"model":"up-1","other":12345678901234567890,"nested":{"model":"keep"}}`)
	out := jsonx.ReplaceModelField(in, "down-name")
	want := `{"model":"down-name","other":12345678901234567890,"nested":{"model":"keep"}}`
	if string(out) != want {
		t.Fatalf("out = %s, want %s", out, want)
	}
	// non-string model value: leave untouched.
	nonString := []byte(`{"model":null,"x":1}`)
	if got := jsonx.ReplaceModelField(nonString, "down-name"); string(got) != string(nonString) {
		t.Fatalf("non-string model rewritten: %s", got)
	}
}

func TestReplaceTopLevelModel(t *testing.T) {
	in := []byte(`{"input":"hi","model":"up-1"}`)
	out, ok := jsonx.ReplaceTopLevelModel(in, "up-2")
	if !ok || string(out) != `{"input":"hi","model":"up-2"}` {
		t.Fatalf("out = %s ok=%v", out, ok)
	}
	if _, ok := jsonx.ReplaceTopLevelModel([]byte(`{"input":"hi"}`), "x"); ok {
		t.Fatal("missing model must return ok=false")
	}
}
