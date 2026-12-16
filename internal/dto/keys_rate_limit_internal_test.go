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

package dto

import (
	"encoding/json"
	"reflect"
	"testing"

	"aigate/internal/model"
)

// TestKeyModelRateLimitMaps 钉住按模型限流回显口径：只输出非零项、名缺失的 ID 跳过、
// 未配置时两张映射恒非 nil（序列化成 {} 而不是 null）。
func TestKeyModelRateLimitMaps(t *testing.T) {
	rows := []model.APIKeyModelRateLimit{
		{APIKeyID: 1, ServiceModelID: 10, RPMLimit: 2, TPMLimit: 50},
		{APIKeyID: 1, ServiceModelID: 11, RPMLimit: 0, TPMLimit: 60},
		{APIKeyID: 1, ServiceModelID: 12, RPMLimit: 0, TPMLimit: 0},
		{APIKeyID: 1, ServiceModelID: 99, RPMLimit: 3, TPMLimit: 70},
	}
	names := map[uint]string{10: "svc-a", 11: "svc-b", 12: "svc-c"}

	rpm, tpm := keyModelRateLimitMaps(rows, names)
	if want := (map[string]int{"svc-a": 2}); !reflect.DeepEqual(rpm, want) {
		t.Errorf("model rpm = %v, want %v", rpm, want)
	}
	if want := (map[string]int{"svc-a": 50, "svc-b": 60}); !reflect.DeepEqual(tpm, want) {
		t.Errorf("model tpm = %v, want %v", tpm, want)
	}

	emptyRPM, emptyTPM := keyModelRateLimitMaps(nil, names)
	for name, got := range map[string]map[string]int{"rpm": emptyRPM, "tpm": emptyTPM} {
		if got == nil {
			t.Errorf("%s map is nil, want non-nil empty map", name)
			continue
		}
		if len(got) != 0 {
			t.Errorf("%s map = %v, want empty", name, got)
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("marshal %s map: %v", name, err)
		}
		if string(raw) != "{}" {
			t.Errorf("%s map JSON = %s, want {}", name, raw)
		}
	}
}
