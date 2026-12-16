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

package ratelimit_test

import (
	"testing"
	"time"

	"aigate/internal/ratelimit"
)

func TestTpmScopes(t *testing.T) {
	scopes := []ratelimit.Scope{
		{Kind: ratelimit.RPM, Key: "key:1:rpm", Limit: 5, Class: "key"},
		{Kind: ratelimit.TPM, Key: "key:1:tpm", Limit: 100, Class: "key"},
		{Kind: ratelimit.TPM, Key: "key:1:model:2:tpm", Limit: 50, Class: "key-model"},
	}

	got := ratelimit.TpmScopes(scopes)
	if len(got) != 2 {
		t.Fatalf("TpmScopes returned %d scopes, want 2", len(got))
	}
	if got[0].Key != "key:1:tpm" || got[0].Class != "key" || got[0].Limit != 100 {
		t.Errorf("TpmScopes[0] = %+v, want key:1:tpm / key / 100", got[0])
	}
	if got[1].Key != "key:1:model:2:tpm" || got[1].Class != "key-model" || got[1].Limit != 50 {
		t.Errorf("TpmScopes[1] = %+v, want key:1:model:2:tpm / key-model / 50", got[1])
	}
	if scopes[0].Key != "key:1:rpm" {
		t.Errorf("TpmScopes modified its input: %+v", scopes)
	}
	if got := ratelimit.TpmScopes(nil); len(got) != 0 {
		t.Errorf("TpmScopes(nil) = %+v, want empty", got)
	}
}

func TestRetryAfter(t *testing.T) {
	cases := []struct {
		name      string
		remaining time.Duration
		want      time.Duration
	}{
		{name: "zero", remaining: 0, want: time.Second},
		{name: "negative", remaining: -time.Second, want: time.Second},
		{name: "sub-second", remaining: 500 * time.Millisecond, want: time.Second},
		{name: "round-up", remaining: 1500 * time.Millisecond, want: 2 * time.Second},
		{name: "whole-second", remaining: time.Second, want: time.Second},
		{name: "full-window", remaining: 60 * time.Second, want: 60 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ratelimit.RetryAfter(tc.remaining); got != tc.want {
				t.Errorf("RetryAfter(%v) = %v, want %v", tc.remaining, got, tc.want)
			}
		})
	}
}
