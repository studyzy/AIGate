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

// 白盒单测：logging_only 日志副本扫描（设计 §5.5、§可观测性与事件）。
// 白盒是因为要断言队列内部不持有 Surface、深拷贝后的 job 内容以及运行记录 detail。
// 复用 engine_internal_test.go 的夹具（engineTestKind / seedGuardrail / captureSink 等）。

import (
	"context"
	"encoding/json"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"aigate/internal/model"
)

// newLoggingFixture 装配一条只在 logging_only 生效的站点级护栏与一个独立投递器。
// Stop 是天然同步屏障：队列关闭后 consumer 排空才返回，断言运行记录无需轮询。
func newLoggingFixture(t *testing.T, k *engineTestKind, streamMode string) (*Engine, *captureSink, *LoggingDispatcher) {
	t.Helper()
	store := newEngineTestStore(t)
	registerEngineKind(t, k, "")
	g := model.Guardrail{
		Name: k.name, Kind: k.name, Enabled: true,
		EventHooks: `["logging_only"]`, StreamMode: streamMode,
	}
	id := seedGuardrail(t, store, g)
	bindGuardrail(t, store, id, model.GuardrailScopeSite, 0)

	sink := &captureSink{}
	e := newLoadedEngine(t, store)
	e.setRunSink(sink)
	d := NewLoggingDispatcher(e)
	return e, sink, d
}

func loggingMeta(stream bool) Meta {
	m := testMeta()
	m.Event = EventLoggingOnly
	m.Stream = stream
	return m
}

// waitStop 排空投递器；用例断言前调用，保证异步任务已跑完。
func waitStop(t *testing.T, d *LoggingDispatcher) {
	t.Helper()
	if err := d.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func detailOf(t *testing.T, r model.GuardrailRun) map[string]any {
	t.Helper()
	var detail map[string]any
	if err := json.Unmarshal([]byte(r.Detail), &detail); err != nil {
		t.Fatalf("detail 不是 JSON: %v（%q）", err, r.Detail)
	}
	return detail
}

// TestLoggingContracts 钉住 brief 的逐字接口：两个快照结构与队列容量。
func TestLoggingContracts(t *testing.T) {
	if LoggingOnlyQueueSize != 256 {
		t.Errorf("LoggingOnlyQueueSize = %d, want 256", LoggingOnlyQueueSize)
	}
	req := reflect.TypeOf(RequestSnapshot{})
	for _, f := range []struct {
		name string
		typ  reflect.Type
	}{
		{"Messages", reflect.TypeOf([]Message{})},
		{"Texts", reflect.TypeOf([]string{})},
		{"Tools", reflect.TypeOf([]string{})},
	} {
		got, ok := req.FieldByName(f.name)
		if !ok || got.Type != f.typ {
			t.Errorf("RequestSnapshot.%s = %v, want %v", f.name, got.Type, f.typ)
		}
	}
	rsp := reflect.TypeOf(ResponseSnapshot{})
	for _, f := range []struct {
		name string
		typ  reflect.Type
	}{
		{"Texts", reflect.TypeOf([]string{})},
		{"Messages", reflect.TypeOf([]Message{})},
	} {
		got, ok := rsp.FieldByName(f.name)
		if !ok || got.Type != f.typ {
			t.Errorf("ResponseSnapshot.%s = %v, want %v", f.name, got.Type, f.typ)
		}
	}
}

// TestLoggingJobHoldsNoSurface：队列里的 job 绝不能持有 Surface（§5.5 副本语义）。
func TestLoggingJobHoldsNoSurface(t *testing.T) {
	surfaceType := reflect.TypeOf((*Surface)(nil)).Elem()
	jobType := reflect.TypeOf(loggingJob{})
	for i := 0; i < jobType.NumField(); i++ {
		f := jobType.Field(i)
		if f.Type.Implements(surfaceType) {
			t.Errorf("loggingJob.%s 实现了 Surface，异步任务会持有 Surface 引用", f.Name)
		}
		if f.Type.Kind() == reflect.Interface || f.Type.Kind() == reflect.Map {
			t.Errorf("loggingJob.%s 是 %v，日志副本不得含可藏 Surface 的 interface/map", f.Name, f.Type)
		}
	}
}

// TestRequestSnapshotIsDeepCopy：Submit 之后立刻改写原始切片与 Meta.Guardrails，
// 异步任务看到的必须仍是提交时的内容（对齐 copy.deepcopy）。
func TestRequestSnapshotIsDeepCopy(t *testing.T) {
	k := &engineTestKind{name: "logging_deep_copy_probe"}
	_, sink, d := newLoggingFixture(t, k, streamModeObserve)

	messages := []Message{{Role: "user", Content: "original request"}}
	texts := []string{"original request"}
	tools := []string{"original tool"}
	named := []string{k.name}
	m := loggingMeta(false)
	m.Guardrails = named
	d.SubmitRequest(RequestSnapshot{Messages: messages, Texts: texts, Tools: tools}, m)

	// 提交后立刻改写全部入参容器：job 必须拥有独立副本。
	messages[0].Content = "mutated request"
	texts[0] = "mutated request"
	tools[0] = "mutated tool"
	named[0] = "mutated named"

	waitStop(t, d)
	seen := k.lastSeen()
	if seen == nil {
		t.Fatal("异步任务没有执行")
	}
	if len(seen.Texts) != 2 || seen.Texts[0] != "original request" || seen.Texts[1] != "original tool" {
		t.Errorf("Texts = %v, want [original request original tool]", seen.Texts)
	}
	if len(seen.Messages) != 1 || seen.Messages[0].Content != "original request" {
		t.Errorf("Messages = %v, want 原始请求内容", seen.Messages)
	}
	if seen.Event != EventLoggingOnly || seen.InputType != "request" {
		t.Errorf("Event/InputType = %q/%q, want logging_only/request", seen.Event, seen.InputType)
	}
	runs := sink.runs()
	if len(runs) != 1 {
		t.Fatalf("运行记录 = %d, want 1", len(runs))
	}
	detail := detailOf(t, runs[0])
	if detail["input_type"] != "request" || detail["stream"] != false {
		t.Errorf("detail 缺 input_type/stream: %v", detail)
	}
	if strings.Contains(runs[0].Detail, "original request") || strings.Contains(runs[0].Detail, "mutated") {
		t.Errorf("detail 不得含原文: %q", runs[0].Detail)
	}
}

// TestSubmitAfterSurfaceRelease：Surface 被丢弃后异步任务仍能跑完（不 panic、不读 nil）。
func TestSubmitAfterSurfaceRelease(t *testing.T) {
	k := &engineTestKind{name: "logging_surface_release_probe"}
	_, sink, d := newLoggingFixture(t, k, streamModeObserve)

	// 模拟响应写完、pre_call 的 Surface 生命周期结束：只从它取出值类型副本后彻底释放。
	surface := testSurface("text from released surface")
	snap := RequestSnapshot{
		Messages: append([]Message(nil), surface.Messages()...),
		Texts:    []string{"text from released surface"},
	}
	d.SubmitRequest(snap, loggingMeta(false))
	surface = nil
	runtime.GC()

	waitStop(t, d)
	seen := k.lastSeen()
	if seen == nil || len(seen.Texts) != 1 || seen.Texts[0] != "text from released surface" {
		t.Errorf("Surface 释放后异步任务读到的文本 = %v", seen)
	}
	if len(sink.runs()) != 1 {
		t.Errorf("运行记录 = %d, want 1", len(sink.runs()))
	}
	_ = surface
}

// judgeLikeEvaluate 复刻裁判护栏对两侧的取文方式（llmjudge.textUnderReview）：
// request 取末尾连续 user 块，response 拼全部 Texts。
func judgeLikeEvaluate(in *EvalInput) (*Verdict, error) {
	var text string
	if in.InputType == "response" {
		text = strings.Join(in.Texts, "\n")
	} else {
		var block []string
		for i := len(in.Messages) - 1; i >= 0; i-- {
			if in.Messages[i].Role != "user" {
				break
			}
			if in.Messages[i].Content != "" {
				block = append(block, in.Messages[i].Content)
			}
		}
		if len(block) == 0 {
			text = strings.Join(in.Texts, "\n")
		} else {
			for i, j := 0, len(block)-1; i < j; i, j = i+1, j-1 {
				block[i], block[j] = block[j], block[i]
			}
			text = strings.Join(block, "\n")
		}
	}
	if strings.Contains(text, "forbidden") {
		return &Verdict{Action: ActionBlock, Reason: "hit"}, nil
	}
	return &Verdict{Action: ActionAllow}, nil
}

// TestRequestAndResponseScanSeparately：一次日志回调里扫描两侧，但两侧必须分开。
// 请求温和、响应命中，两行记录结论不同；合成一次会得到错误结论。
func TestRequestAndResponseScanSeparately(t *testing.T) {
	k := &engineTestKind{name: "logging_two_sides_probe", evaluate: judgeLikeEvaluate}
	_, sink, d := newLoggingFixture(t, k, streamModeObserve)

	m := loggingMeta(false)
	// 请求侧 Texts 含 forbidden，但裁判按「末尾连续 user 块」取文只看到温和文本。
	d.SubmitRequest(RequestSnapshot{
		Messages: []Message{
			{Role: "user", Content: "forbidden historical line"},
			{Role: "assistant", Content: "ack"},
			{Role: "user", Content: "please summarize"},
		},
		Texts: []string{"forbidden historical line", "ack", "please summarize"},
	}, m)
	d.SubmitResponse(ResponseSnapshot{
		Texts:    []string{"forbidden answer"},
		Messages: []Message{{Role: "assistant", Content: "forbidden answer"}},
	}, m)
	waitStop(t, d)

	runs := sink.runs()
	if len(runs) != 2 {
		t.Fatalf("运行记录 = %d, want 2（两侧各一行）", len(runs))
	}
	actions := map[string]string{}
	for _, r := range runs {
		if r.Stage != string(EventLoggingOnly) {
			t.Errorf("stage = %q, want logging_only", r.Stage)
		}
		detail := detailOf(t, r)
		inputType, _ := detail["input_type"].(string)
		actions[inputType] = r.Action
		if inputType != "request" && inputType != "response" {
			t.Errorf("detail.input_type = %v", detail["input_type"])
		}
		if _, ok := detail["stream"]; !ok {
			t.Errorf("detail 缺 stream: %v", detail)
		}
	}
	if actions["request"] != string(ActionAllow) {
		t.Errorf("请求侧 = %q, want allow（末尾 user 块温和）", actions["request"])
	}
	if actions["response"] != string(ActionFlag) {
		t.Errorf("响应侧 = %q, want flag（响应命中，logging_only 降级）", actions["response"])
	}
	// 两侧各调用一次护栏，且取文口径不同。
	if got := k.evalN.Load(); got != 2 {
		t.Errorf("护栏调用次数 = %d, want 2", got)
	}
}

// TestLoggingOnlyCopiesNeverBlockOrMask：护栏返回 block / mask 时运行记录只有 flag/allow。
func TestLoggingOnlyCopiesNeverBlockOrMask(t *testing.T) {
	k := &engineTestKind{name: "logging_downgrade_probe", mask: true,
		evaluate: func(in *EvalInput) (*Verdict, error) {
			masked := make([]string, len(in.Texts))
			for i := range masked {
				masked[i] = "[redacted]"
			}
			return &Verdict{Action: ActionMask, MaskedTexts: masked, Reason: "matched rule"}, nil
		}}
	_, sink, d := newLoggingFixture(t, k, streamModeObserve)

	d.SubmitResponse(ResponseSnapshot{Texts: []string{"TOP_SECRET payload"}}, loggingMeta(false))
	waitStop(t, d)

	runs := sink.runs()
	if len(runs) != 1 {
		t.Fatalf("运行记录 = %d, want 1", len(runs))
	}
	r := runs[0]
	if r.Action != string(ActionFlag) {
		t.Errorf("logging_only 动作 = %q, want flag（block/mask 降级）", r.Action)
	}
	if r.Stage != string(EventLoggingOnly) {
		t.Errorf("stage = %q, want logging_only", r.Stage)
	}
	if strings.Contains(r.Detail, "TOP_SECRET payload") {
		t.Errorf("detail 含原文: %q", r.Detail)
	}
}

// TestQueueFullDropsWithWarn：队列满时丢弃 + Warn，Submit 绝不阻塞。
func TestQueueFullDropsWithWarn(t *testing.T) {
	entered := make(chan struct{})
	gate := make(chan struct{})
	var once sync.Once
	k := &engineTestKind{name: "logging_queue_full_probe",
		evaluate: func(*EvalInput) (*Verdict, error) {
			once.Do(func() { close(entered) })
			<-gate
			return &Verdict{Action: ActionAllow}, nil
		}}
	_, _, d := newLoggingFixture(t, k, streamModeObserve)
	logs := captureWarnLogs(t)

	// 第一条被 consumer 取走并阻塞在 Evaluate，此后 channel 容量恰好等于队列大小。
	d.SubmitRequest(RequestSnapshot{Texts: []string{"first"}}, loggingMeta(false))
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("consumer 未启动")
	}
	for i := 0; i < LoggingOnlyQueueSize; i++ {
		d.SubmitRequest(RequestSnapshot{Texts: []string{"fill"}}, loggingMeta(false))
	}

	// 队列已满：再投递必须立刻返回，且计数与 Warn 可见。
	done := make(chan struct{})
	go func() {
		d.SubmitRequest(RequestSnapshot{Texts: []string{"dropped"}}, loggingMeta(false))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SubmitRequest 在队列满时阻塞了调用方")
	}
	if d.Dropped() == 0 {
		t.Error("队列满应计数 Dropped")
	}
	if !strings.Contains(logs(), "guardrail logging queue full") {
		t.Errorf("队列满应打 Warn，实得日志: %q", logs())
	}

	close(gate)
	waitStop(t, d)
	// Stop 之后投递不 panic，只丢弃。
	d.SubmitResponse(ResponseSnapshot{Texts: []string{"after stop"}}, loggingMeta(false))
}

// TestStreamingResponseScannedAfterStreamEnds：流结束之后异步扫描累积文本，不阻塞流。
func TestStreamingResponseScannedAfterStreamEnds(t *testing.T) {
	entered := make(chan struct{})
	gate := make(chan struct{})
	var once sync.Once
	k := &engineTestKind{name: "logging_stream_probe",
		evaluate: func(*EvalInput) (*Verdict, error) {
			once.Do(func() { close(entered) })
			<-gate
			return &Verdict{Action: ActionAllow}, nil
		}}
	_, sink, d := newLoggingFixture(t, k, streamModeObserve)

	// 流结束后才投递：result 为空，必须取累积文本（对齐 complete_streaming_response 优先）。
	texts := ResponseTextsFromLogEvent([]string{"chunk-a", "chunk-b"}, nil)
	m := loggingMeta(true)
	done := make(chan struct{})
	go func() {
		d.SubmitResponse(ResponseSnapshot{Texts: texts}, m)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("响应侧投递阻塞了流收尾")
	}
	// 「流结束」发生在这里；此前扫描尚未得出结论，调用方已经可以继续收尾。
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("consumer 未启动")
	}
	close(gate)
	waitStop(t, d)

	seen := k.lastSeen()
	if seen == nil || strings.Join(seen.Texts, "|") != "chunk-a|chunk-b" {
		t.Errorf("异步任务看到的响应文本 = %v, want 累积文本", seen)
	}
	if seen != nil && !seen.Stream {
		t.Error("EvalInput.Stream 应为 true")
	}
	runs := sink.runs()
	if len(runs) != 1 {
		t.Fatalf("运行记录 = %d, want 1", len(runs))
	}
	detail := detailOf(t, runs[0])
	if detail["input_type"] != "response" || detail["stream"] != true {
		t.Errorf("detail = %v, want input_type=response stream=true", detail)
	}
}

// TestRejectedRequestScansRequestSideOnly：pre_call 被拒绝的请求没有响应文本。
func TestRejectedRequestScansRequestSideOnly(t *testing.T) {
	k := &engineTestKind{name: "logging_rejected_probe"}
	_, sink, d := newLoggingFixture(t, k, streamModeObserve)

	d.SubmitRequest(RequestSnapshot{
		Messages: []Message{{Role: "user", Content: "rejected content"}},
		Texts:    []string{"rejected content"},
	}, loggingMeta(false))
	waitStop(t, d)

	runs := sink.runs()
	if len(runs) != 1 {
		t.Fatalf("运行记录 = %d, want 只跑请求侧 1 行", len(runs))
	}
	detail := detailOf(t, runs[0])
	if detail["input_type"] != "request" || runs[0].Stage != string(EventLoggingOnly) {
		t.Errorf("记录 = %s / %v, want logging_only / request", runs[0].Stage, detail)
	}
}

// TestLoggingOnlyIgnoresStreamModeOff：stream_mode=off 只过滤 post_call + 流式。
func TestLoggingOnlyIgnoresStreamModeOff(t *testing.T) {
	k := &engineTestKind{name: "logging_off_probe"}
	_, sink, d := newLoggingFixture(t, k, streamModeOff)

	d.SubmitResponse(ResponseSnapshot{Texts: []string{"streaming text"}}, loggingMeta(true))
	waitStop(t, d)

	if len(sink.runs()) != 1 {
		t.Errorf("运行记录 = %d, want 1（logging_only 不受 stream_mode=off 管）", len(sink.runs()))
	}
}

// TestResponseTextsFromLogEvent：响应文本的固定取数顺序。
func TestResponseTextsFromLogEvent(t *testing.T) {
	cases := []struct {
		name      string
		streaming []string
		result    []string
		want      []string
	}{
		{"streaming prefers accumulated", []string{"a", "b"}, nil, []string{"a", "b"}},
		{"accumulated wins over result", []string{"a"}, []string{"r"}, []string{"a"}},
		{"non-streaming falls back to result", nil, []string{"r"}, []string{"r"}},
		{"both empty", nil, nil, nil},
	}
	for _, c := range cases {
		got := ResponseTextsFromLogEvent(c.streaming, c.result)
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	// 返回的是副本：改写入参不得影响已选出的文本。
	result := []string{"r"}
	got := ResponseTextsFromLogEvent(nil, result)
	result[0] = "mutated"
	if got[0] != "r" {
		t.Errorf("返回切片不是副本: %v", got)
	}
}

// TestLoggingDispatcherStopDrains 与超时语义：排空后才返回，超时返回错误。
func TestLoggingDispatcherStopDrains(t *testing.T) {
	gate := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	k := &engineTestKind{name: "logging_stop_probe",
		evaluate: func(*EvalInput) (*Verdict, error) {
			once.Do(func() { close(entered) })
			<-gate
			return &Verdict{Action: ActionAllow}, nil
		}}
	_, sink, d := newLoggingFixture(t, k, streamModeObserve)

	d.SubmitRequest(RequestSnapshot{Texts: []string{"a"}}, loggingMeta(false))
	d.SubmitResponse(ResponseSnapshot{Texts: []string{"b"}}, loggingMeta(false))
	<-entered

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := d.Stop(ctx); err == nil {
		t.Error("consumer 阻塞时 Stop 应超时返回错误")
	}
	close(gate)
	select {
	case <-d.done:
	case <-time.After(2 * time.Second):
		t.Fatal("consumer 未在 gate 释放后排空")
	}
	if err := d.Stop(context.Background()); err != nil {
		t.Fatalf("重复 Stop: %v", err)
	}
	if len(sink.runs()) != 2 {
		t.Errorf("Stop 排空后运行记录 = %d, want 2", len(sink.runs()))
	}
}
