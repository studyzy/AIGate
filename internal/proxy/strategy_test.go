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

// 本文件用同包白盒测试钉住策略层的两个纯函数不变量：策略结论越界/报错时的兜底，
// 以及入口 kind 决定的候选互补。两者都不访问数据库与网络。

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"aigate/internal/model"
)

// stubSelect 是一个只返回预设结论的策略，用来穷举调用方的兜底分支。
type stubSelect struct {
	result RouteResult
	err    error
}

func (stubSelect) Name() string                 { return "stub" }
func (stubSelect) Describe() StrategyDescriptor { return StrategyDescriptor{Name: "stub"} }
func (stubSelect) ValidateConfig(context.Context, string) (json.RawMessage, error) {
	return nil, nil
}
func (s stubSelect) Select(context.Context, json.RawMessage, RouteInput, StrategyDeps) (RouteResult, error) {
	return s.result, s.err
}

func stubCandidates() []model.Candidate {
	return []model.Candidate{
		{ProviderModelID: 9, Priority: 2, ModelID: "late"},
		{ProviderModelID: 3, Priority: 1, ModelID: "third"},
		{ProviderModelID: 2, Priority: 1, ModelID: "first"},
	}
}

func stubRouteInput() RouteInput {
	return RouteInput{
		ServiceModel: &model.AIModel{ID: 7, RoutingStrategy: "decision"},
		Candidates:   stubCandidates(),
		Now:          autoNow(),
	}
}

// 策略报错或给出候选集外 ID：一律取 (priority, provider_model_id) 首个，不能把请求变成错误。
func TestStrategyInvariantFallsBackToFirstCandidate(t *testing.T) {
	cases := []struct {
		name string
		stub stubSelect
		want uint
	}{
		{"strategy errors", stubSelect{err: errors.New("decision failed")}, 2},
		{"strategy returns an id outside the candidate set", stubSelect{result: RouteResult{ProviderModelID: 99}}, 2},
		{"strategy returns zero", stubSelect{result: RouteResult{}}, 2},
		{"strategy returns a valid candidate", stubSelect{result: RouteResult{ProviderModelID: 9, Cause: "ok"}}, 9},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chosen, result := selectCandidate(context.Background(), tc.stub, json.RawMessage("{}"),
				stubRouteInput(), StrategyDeps{})
			if chosen.ProviderModelID != tc.want || result.ProviderModelID != tc.want {
				t.Fatalf("chosen = %+v result = %+v, want provider_model_id=%d", chosen, result, tc.want)
			}
			// 兜底原因的对外契约值：primary/fallback 语义已删除，取值随之改为 first_candidate
			// （预览与日志都读它，改口径必须在这里钉住，否则会悄悄换掉对外字符串）。
			wantCause := "first_candidate"
			if tc.name == "strategy returns a valid candidate" {
				wantCause = "ok"
			}
			if result.Cause != wantCause {
				t.Fatalf("cause = %q, want %q", result.Cause, wantCause)
			}
		})
	}
}

// chat 与决策入口的候选集互为补集：决策协议模型只在决策入口出现。
func TestCandidatesForKindComplement(t *testing.T) {
	pool := []model.Candidate{
		{ProviderModelID: 1, ModelID: "chat-up", ModelType: model.ModelTypeOpenAI},
		{ProviderModelID: 2, ModelID: "decider", ModelType: model.ModelTypeDecisions},
		{ProviderModelID: 3, ModelID: "anthropic-up", ModelType: model.ModelTypeAnthropic},
		// down 候选（ModelID 空、ModelType 空）不是决策协议，按 chat 候选保留。
		{ProviderModelID: 4, DownstreamID: 4, IsDownstream: true},
	}
	chat := candidatesForKind(pool, KindChat)
	if len(chat) != 3 {
		t.Fatalf("chat candidates = %+v, want the two non-decision models plus the down candidate", chat)
	}
	for _, c := range chat {
		if c.ProviderModelID == 2 {
			t.Fatalf("decision model leaked into chat candidates: %+v", chat)
		}
	}
	decision := candidatesForKind(pool, KindDecision)
	if len(decision) != 1 || decision[0].ProviderModelID != 2 {
		t.Fatalf("decision candidates = %+v, want only the decision model", decision)
	}
	// down 候选在决策入口被丢弃（递归后内层候选集再按 kind 过滤）。
	for _, c := range decision {
		if c.IsDownstream {
			t.Fatalf("down candidate leaked into decision candidates: %+v", decision)
		}
	}
}

// 预览没有入口 kind 参数：从候选集推断（全决策 → 决策入口，其余 → chat 入口）。
func TestCandidatesKind(t *testing.T) {
	cases := []struct {
		name string
		pool []model.Candidate
		want IngressKind
	}{
		{"all decision candidates", []model.Candidate{
			{ProviderModelID: 1, ModelType: model.ModelTypeDecisions},
			{ProviderModelID: 2, ModelType: model.ModelTypeSystemOne},
		}, KindDecision},
		{"mixed candidates", []model.Candidate{
			{ProviderModelID: 1, ModelType: model.ModelTypeDecisions},
			{ProviderModelID: 2, ModelType: model.ModelTypeOpenAI},
		}, KindChat},
		{"chat only", []model.Candidate{
			{ProviderModelID: 1, ModelType: model.ModelTypeOpenAI},
		}, KindChat},
		{"empty", nil, KindChat},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := candidatesKind(tc.pool); got != tc.want {
				t.Fatalf("candidatesKind = %v, want %v", got, tc.want)
			}
		})
	}
}
