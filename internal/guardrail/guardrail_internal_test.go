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

package guardrail

// 白盒单测：契约层是后续所有 Task 的公共依赖，这里钉住两件事——
//  1. 常量字符串取值是对外契约（响应头与 JSON），一字不能改；
//  2. ApplyDecision 的四条分支（no-op / ApplyMask / ApplyMessages / 不匹配报错）与 nil 安全。
// 其余类型只做编译期钉住（字段名、接口方法集），改签名会让本文件编译失败。

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

// contractSurface 记录回写通道的调用次数与入参，并可按需注入错误。
type contractSurface struct {
	route    string
	units    []TextUnit
	messages []Message

	maskCalls int
	maskInput []string
	maskErr   error

	messageCalls int
	messageInput []Message
	messageErr   error
}

func (f *contractSurface) Route() string       { return f.route }
func (f *contractSurface) Units() []TextUnit   { return f.units }
func (f *contractSurface) Messages() []Message { return f.messages }

func (f *contractSurface) ApplyMask(masked []string) error {
	f.maskCalls++
	f.maskInput = masked
	return f.maskErr
}

func (f *contractSurface) ApplyMessages(rows []Message) error {
	f.messageCalls++
	f.messageInput = rows
	return f.messageErr
}

func (f *contractSurface) Bytes() ([]byte, error) { return nil, nil }

var _ Surface = (*contractSurface)(nil)

// contractKind 钉住 Kind 的方法集：签名一变就不再满足接口，本文件编译失败。
type contractKind struct{}

func (contractKind) Name() string                   { return "keyword" }
func (contractKind) Validate(json.RawMessage) error { return nil }
func (contractKind) SupportsMask() bool             { return true }

func (contractKind) Evaluate(context.Context, *EvalInput, json.RawMessage) (*Verdict, error) {
	return &Verdict{Action: ActionAllow}, nil
}

var _ Kind = contractKind{}

func TestEventValuesAreContract(t *testing.T) {
	cases := []struct {
		got  Event
		want string
	}{
		{EventPreCall, "pre_call"},
		{EventPostCall, "post_call"},
		{EventLoggingOnly, "logging_only"},
	}
	for _, c := range cases {
		if string(c.got) != c.want {
			t.Errorf("Event = %q, want %q（guardrail_runs.event 落库取值，不得改名）", c.got, c.want)
		}
	}
}

func TestActionValuesAreContract(t *testing.T) {
	cases := []struct {
		got  Action
		want string
	}{
		{ActionAllow, "allow"},
		{ActionFlag, "flag"},
		{ActionMask, "mask"},
		{ActionBlock, "block"},
		{ActionError, "error"},
	}
	for _, c := range cases {
		if string(c.got) != c.want {
			t.Errorf("Action = %q, want %q（对外响应头取值，不得改名）", c.got, c.want)
		}
	}
}

func TestMaskedViewValuesAreContract(t *testing.T) {
	cases := []struct {
		got  MaskedView
		want string
	}{
		{MaskedNone, ""},
		{MaskedUnits, "units"},
		{MaskedMessages, "messages"},
	}
	for _, c := range cases {
		if string(c.got) != c.want {
			t.Errorf("MaskedView = %q, want %q（聚合结果的回写通道标记，不得改名）", c.got, c.want)
		}
	}
}

func TestApplyDecisionRoutesByView(t *testing.T) {
	cases := []struct {
		name      string
		decision  *Decision
		wantMask  int
		wantRows  int
		wantErrIs error
	}{
		{
			name:     "MaskedNone 是 no-op",
			decision: &Decision{Action: ActionAllow, View: MaskedNone},
		},
		{
			name:     "MaskedUnits 走 ApplyMask",
			decision: &Decision{Action: ActionMask, View: MaskedUnits, MaskedTexts: []string{"a", "[redacted]"}},
			wantMask: 1,
		},
		{
			name:     "MaskedMessages 走 ApplyMessages",
			decision: &Decision{Action: ActionMask, View: MaskedMessages, MaskedRows: []Message{{Role: "user", Content: "[redacted]"}}},
			wantRows: 1,
		},
		{
			name:      "MaskedUnits 但 MaskedTexts 为空",
			decision:  &Decision{Action: ActionMask, View: MaskedUnits},
			wantErrIs: ErrInvalidConfig,
		},
		{
			name:      "MaskedMessages 但 MaskedRows 为空",
			decision:  &Decision{Action: ActionMask, View: MaskedMessages},
			wantErrIs: ErrInvalidConfig,
		},
		{
			name:      "未知 View",
			decision:  &Decision{Action: ActionMask, View: MaskedView("rows")},
			wantErrIs: ErrInvalidConfig,
		},
		{
			name:      "Decision 为 nil",
			decision:  nil,
			wantErrIs: ErrInvalidConfig,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &contractSurface{route: "chat.completions", units: []TextUnit{{Path: "messages.0.content", Text: "a"}}}

			err := ApplyDecision(s, c.decision)
			if c.wantErrIs != nil {
				if !errors.Is(err, c.wantErrIs) {
					t.Fatalf("ApplyDecision() error = %v, want errors.Is(..., %v)", err, c.wantErrIs)
				}
			} else if err != nil {
				t.Fatalf("ApplyDecision() unexpected error: %v", err)
			}

			if s.maskCalls != c.wantMask {
				t.Errorf("ApplyMask calls = %d, want %d", s.maskCalls, c.wantMask)
			}
			if s.messageCalls != c.wantRows {
				t.Errorf("ApplyMessages calls = %d, want %d", s.messageCalls, c.wantRows)
			}
			// 成功回写时必须把 Decision 里的对应字段原样传给 Surface，不得改写或重排。
			if c.wantMask == 1 && !reflect.DeepEqual(s.maskInput, c.decision.MaskedTexts) {
				t.Errorf("ApplyMask arg = %v, want %v", s.maskInput, c.decision.MaskedTexts)
			}
			if c.wantRows == 1 && !reflect.DeepEqual(s.messageInput, c.decision.MaskedRows) {
				t.Errorf("ApplyMessages arg = %v, want %v", s.messageInput, c.decision.MaskedRows)
			}
		})
	}
}

func TestApplyDecisionRejectsNilSurface(t *testing.T) {
	// nil Surface 是编程缺陷，任何 View（含 MaskedNone）都必须报错而不是静默通过。
	for _, view := range []MaskedView{MaskedNone, MaskedUnits, MaskedMessages} {
		d := &Decision{Action: ActionMask, View: view, MaskedTexts: []string{"a"}, MaskedRows: []Message{{Role: "user", Content: "a"}}}
		if err := ApplyDecision(nil, d); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("ApplyDecision(nil, view=%q) error = %v, want ErrInvalidConfig", view, err)
		}
	}
}

func TestApplyDecisionPropagatesSurfaceError(t *testing.T) {
	errBoom := errors.New("boom")

	t.Run("ApplyMask 失败", func(t *testing.T) {
		s := &contractSurface{maskErr: errBoom}
		err := ApplyDecision(s, &Decision{Action: ActionMask, View: MaskedUnits, MaskedTexts: []string{"a"}})
		if !errors.Is(err, errBoom) {
			t.Fatalf("ApplyDecision() error = %v, want wrapped errBoom", err)
		}
		if errors.Is(err, ErrInvalidConfig) {
			t.Errorf("Surface 的写回错误不应被误判为 ErrInvalidConfig")
		}
	})

	t.Run("ApplyMessages 失败", func(t *testing.T) {
		s := &contractSurface{messageErr: errBoom}
		err := ApplyDecision(s, &Decision{Action: ActionMask, View: MaskedMessages, MaskedRows: []Message{{Role: "user", Content: "a"}}})
		if !errors.Is(err, errBoom) {
			t.Fatalf("ApplyDecision() error = %v, want wrapped errBoom", err)
		}
		if errors.Is(err, ErrInvalidConfig) {
			t.Errorf("Surface 的写回错误不应被误判为 ErrInvalidConfig")
		}
	})
}

func TestErrorSentinelsAreDistinct(t *testing.T) {
	sentinels := []error{ErrUnknownGuardrail, ErrInvalidConfig, ErrGuardrailUnavailable}
	for i, a := range sentinels {
		if a == nil {
			t.Fatalf("哨兵错误 %d 为 nil", i)
		}
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				t.Errorf("哨兵错误 %d 与 %d 不应相等：%v", i, j, a)
			}
		}
	}
}

// TestCoreStructFieldsAreContract 编译期钉住设计 §核心类型 的字段名与类型：
// 后续 Task 全部依赖这些名字，改名或改类型会让本用例编译失败。
func TestCoreStructFieldsAreContract(t *testing.T) {
	score := 0.5
	meta := Meta{
		RequestID:      "req-1",
		Route:          "chat.completions",
		Event:          EventPreCall,
		InputType:      "request",
		Stream:         true,
		APIKeyID:       1,
		UserID:         2,
		GroupID:        3,
		ServiceModelID: 4,
		Model:          "gpt-4o",
		Guardrails: []string{
			"kw",
		},
	}
	in := EvalInput{
		Texts:     []string{"hi"},
		Units:     []TextUnit{{Path: "messages.0.content", Text: "hi", Role: "user"}},
		Messages:  []Message{{Role: "user", Content: "hi"}},
		Event:     meta.Event,
		Route:     meta.Route,
		RequestID: meta.RequestID,
		APIKeyID:  meta.APIKeyID,
		UserID:    meta.UserID,
		GroupID:   meta.GroupID,
		Model:     meta.Model,
		Stream:    meta.Stream,
		InputType: meta.InputType,
	}
	v := Verdict{
		Action:         ActionMask,
		Reason:         "pii",
		Categories:     []string{"pii"},
		Score:          &score,
		MaskedTexts:    []string{"[redacted]"},
		MaskedMessages: []Message{{Role: "user", Content: "[redacted]"}},
		Detail:         map[string]any{"hits": 1},
	}
	res := Result{
		GuardrailID:   7,
		GuardrailName: "kw",
		Kind:          "keyword",
		Event:         meta.Event,
		Action:        v.Action,
		Reason:        v.Reason,
		Categories:    v.Categories,
		Score:         v.Score,
		LatencyMS:     3,
	}
	d := Decision{
		Action:      ActionMask,
		Results:     []Result{res},
		View:        MaskedUnits,
		MaskedTexts: v.MaskedTexts,
		MaskedRows:  v.MaskedMessages,
	}

	if len(in.Units) != 1 || in.Units[0].Role != "user" {
		t.Fatalf("EvalInput.Units = %+v, want 单元含 role", in.Units)
	}
	if len(d.Results) != 1 || d.Results[0].GuardrailID != 7 {
		t.Fatalf("Decision.Results = %+v, want 保留 Result.GuardrailID", d.Results)
	}
	if d.View != MaskedUnits || !reflect.DeepEqual(d.MaskedRows, v.MaskedMessages) {
		t.Fatalf("Decision 的两条回写通道字段未按设计落值：%+v", d)
	}
}
