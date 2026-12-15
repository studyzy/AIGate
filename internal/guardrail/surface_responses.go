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

// 本文件实现 Responses 入口的 Surface（设计 §核心类型 → Surface、§5.3）：
//   - 请求侧扫 instructions、字符串 input、数组 input 里的 message content（字符串或
//     input_text 块）、function_call.arguments、function_call_output.output；
//   - 响应侧扫 output[*].content[*].text；
//   - 两条回写通道都原地改写调用方传入的 body，由数据面决定要不要重新序列化。
//
// 与 chat Surface 的关键差别：Responses 的入口层没有预计算好的转发 body，三条转发路径
// 各自从 reqBody 派生自己的形状，因此 mask 只原地改写 reqBody 就够，入口胶水绝不能
// 再调一次转换器（会双重转换）。本文件也不做任何形状转换。
//
// Messages() 与 Units() 由同一次遍历产出：message 项、字符串 input 与
// function_call_output 还原成 role 结构化行，instructions 与 function_call.arguments
// 没有对应的结构化行，只出现在 Units() 里。

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// routeResponses 是 Responses 入口的路由标识（与设计 §5.3 的入口名一致）。
const routeResponses = "responses"

// Responses 内容块与 input item 的类型取值。
const (
	responsesItemMessage            = "message"
	responsesItemFunctionCall       = "function_call"
	responsesItemFunctionCallOutput = "function_call_output"
	responsesPartInputText          = "input_text"
	responsesPartOutputText         = "output_text"
	responsesPartText               = "text"
)

// responsesUnit 是一个扫描到的文本片段，带上回写所需的定位信息。
//
// 定位不用解析 Path 字符串，而是直接持有 body 里的容器引用：
//   - owner 是顶层 body 或 input/output 的某个 item；
//   - key 是 owner 里承载文本的字段（instructions / input / content / arguments / output）；
//   - blockIndex >= 0 表示 owner[key] 是内容块数组，unit 指向其中第 blockIndex 块的 text。
type responsesUnit struct {
	path       string
	role       string
	text       string
	kind       UnitKind
	owner      map[string]any
	key        string
	blockIndex int
}

// responsesMessageRow 是 Messages() 的一行及其回写定位信息。
// 与 chat Surface 同理：不持有 unit 副本，而记录它在 s.units 里的区间，
// 避免文本通道回写后两条视图分叉。
type responsesMessageRow struct {
	msg       Message
	unitStart int
	unitCount int
	owner     map[string]any
	key       string
}

// responsesSurface 是一次 Responses 请求或响应的可扫描视图。
type responsesSurface struct {
	body map[string]any
	// isRequest 决定 rescan 时按 input 还是 output 重新取数。
	isRequest bool
	// wroteChannel 记录已使用的回写通道（MaskedNone 表示都还没用过）。
	wroteChannel MaskedView
	units        []responsesUnit
	rows         []responsesMessageRow
}

var _ Surface = (*responsesSurface)(nil)

// NewResponsesRequestSurface 构造请求侧 Surface。body 为 nil 时返回空 Surface，
// 调用方无需判空。
func NewResponsesRequestSurface(body map[string]any) Surface {
	s := &responsesSurface{body: body, isRequest: true}
	s.rescan()
	return s
}

// NewResponsesResponseSurface 构造响应侧 Surface。
func NewResponsesResponseSurface(body map[string]any) Surface {
	s := &responsesSurface{body: body}
	s.rescan()
	return s
}

// Route 见 Surface。
func (*responsesSurface) Route() string { return routeResponses }

// Units 见 Surface。返回副本：调用方修改结果不得影响 Surface 内部状态。
func (s *responsesSurface) Units() []TextUnit {
	units := make([]TextUnit, len(s.units))
	for i, u := range s.units {
		units[i] = TextUnit{Path: u.path, Text: u.text, Role: u.role, Kind: u.kind}
	}
	return units
}

// Messages 见 Surface。返回副本。
func (s *responsesSurface) Messages() []Message {
	if len(s.rows) == 0 {
		return nil
	}
	out := make([]Message, len(s.rows))
	for i, row := range s.rows {
		out[i] = row.msg
	}
	return out
}

// ApplyMask 见 Surface：按 Units 顺序原地写回文本。
// 长度不一致、或写入点在扫描后被改动，一律报错且不改写任何内容。
func (s *responsesSurface) ApplyMask(masked []string) error {
	if s.wroteChannel == MaskedMessages {
		return fmt.Errorf("%w: responses surface already wrote the messages channel", ErrInvalidConfig)
	}
	if len(masked) != len(s.units) {
		return fmt.Errorf("%w: responses surface has %d text units, got %d masked texts",
			ErrInvalidConfig, len(s.units), len(masked))
	}
	for _, u := range s.units {
		if err := u.checkWritable(); err != nil {
			return err
		}
	}
	for i, u := range s.units {
		if err := u.writeText(masked[i]); err != nil {
			return err
		}
		s.units[i].text = masked[i]
	}
	s.wroteChannel = MaskedUnits
	s.rescan()
	return nil
}

// ApplyMessages 见 Surface：按 Messages 顺序原地写回 role 结构化行。
// 语义与 chat Surface 一致：内容未变的行是回显，直接跳过；内容变了的行写回该消息的
// content（字符串直接替换，内容块数组把全部文本块合并成第一个）。
func (s *responsesSurface) ApplyMessages(rows []Message) error {
	if s.wroteChannel == MaskedUnits {
		return fmt.Errorf("%w: responses surface already wrote the units channel", ErrInvalidConfig)
	}
	if len(rows) != len(s.rows) {
		return fmt.Errorf("%w: responses surface has %d messages, got %d masked rows",
			ErrInvalidConfig, len(s.rows), len(rows))
	}
	for i, row := range rows {
		if row.Role != s.rows[i].msg.Role {
			return fmt.Errorf("%w: masked row %d has role %q, want %q",
				ErrInvalidConfig, i, row.Role, s.rows[i].msg.Role)
		}
	}
	for i, row := range rows {
		if row.Content != s.rows[i].msg.Content {
			if err := s.writeContent(i, row.Content); err != nil {
				return err
			}
		}
		s.rows[i].msg = Message{Role: row.Role, Content: row.Content}
	}
	s.wroteChannel = MaskedMessages
	s.rescan()
	return nil
}

// Bytes 见 Surface：把（可能已回写的）body 重新序列化；不做任何形状转换。
func (s *responsesSurface) Bytes() ([]byte, error) {
	return json.Marshal(s.body)
}

// rescan 从 body 重新派生两条视图，保证「视图永远是 body 的派生值」。
func (s *responsesSurface) rescan() {
	s.units, s.rows = nil, nil
	if s.body == nil {
		return
	}
	if s.isRequest {
		s.scanRequest()
		return
	}
	s.scanResponse()
}

// scanRequest 扫描请求侧：instructions 在最前，随后是 input（字符串或 item 数组）。
func (s *responsesSurface) scanRequest() {
	if text, ok := s.body["instructions"].(string); ok {
		s.units = append(s.units, responsesUnit{
			path: "instructions", text: text, owner: s.body, key: "instructions", blockIndex: -1,
		})
	}
	switch input := s.body["input"].(type) {
	case string:
		// 字符串 input 在转换器里等价于一条 user 消息。
		s.scanContent(s.body, "input", "user", "input")
	case []any:
		for i, raw := range input {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			prefix := "input." + strconv.Itoa(i)
			typ, _ := item["type"].(string)
			switch typ {
			case "", responsesItemMessage:
				role, _ := item["role"].(string)
				s.scanContent(item, "content", role, prefix+".content")
			case responsesItemFunctionCall, "custom_tool_call":
				if args, ok := item["arguments"].(string); ok {
					s.units = append(s.units, responsesUnit{
						path: prefix + ".arguments", role: "assistant", text: args,
						kind: UnitKindToolArguments, owner: item, key: "arguments", blockIndex: -1,
					})
				}
			case responsesItemFunctionCallOutput, "custom_tool_call_output":
				// 工具结果在转换器里等价于一条 tool 消息。
				s.scanContent(item, "output", "tool", prefix+".output")
			}
		}
	}
}

// scanResponse 扫描响应侧 output[*].content[*].text。
func (s *responsesSurface) scanResponse() {
	output, ok := s.body["output"].([]any)
	if !ok {
		return
	}
	for i, raw := range output {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := item["role"].(string)
		if role == "" {
			role = "assistant"
		}
		s.scanContent(item, "content", role, "output."+strconv.Itoa(i)+".content")
	}
}

// scanContent 扫描 owner[key]：字符串整段，或数组里的文本块（非文本部件跳过），
// 并把这些 unit 汇总成一行 Messages() 视图。
func (s *responsesSurface) scanContent(owner map[string]any, key, role, path string) {
	start := len(s.units)
	switch v := owner[key].(type) {
	case string:
		s.units = append(s.units, responsesUnit{
			path: path, role: role, text: v, owner: owner, key: key, blockIndex: -1,
		})
	case []any:
		for i, raw := range v {
			part, ok := raw.(map[string]any)
			if !ok || !isResponsesTextPart(part) {
				continue
			}
			text, _ := part["text"].(string)
			s.units = append(s.units, responsesUnit{
				path: path + "." + strconv.Itoa(i) + ".text", role: role, text: text,
				owner: owner, key: key, blockIndex: i,
			})
		}
	}
	count := len(s.units) - start
	if count == 0 {
		return
	}
	texts := make([]string, count)
	for i, u := range s.units[start:] {
		texts[i] = u.text
	}
	s.rows = append(s.rows, responsesMessageRow{
		msg:       Message{Role: role, Content: joinTexts(texts)},
		unitStart: start,
		unitCount: count,
		owner:     owner,
		key:       key,
	})
}

// rowUnits 返回某行覆盖的 unit（指向 s.units 的副本，仅用于读取定位信息）。
func (s *responsesSurface) rowUnits(row int) []responsesUnit {
	r := s.rows[row]
	end := r.unitStart + r.unitCount
	if end > len(s.units) {
		end = len(s.units)
	}
	return s.units[r.unitStart:end]
}

// writeContent 把一行新增的 content 写回该消息：单 unit 直接写原位置，
// 多 unit（内容块数组里多个文本块）合并成第一个文本块，非文本块原样保留。
func (s *responsesSurface) writeContent(row int, content string) error {
	r := s.rows[row]
	units := s.rowUnits(row)
	if len(units) == 1 {
		return units[0].writeText(content)
	}
	blocks, ok := r.owner[r.key].([]any)
	if !ok {
		return fmt.Errorf("%w: responses surface lost %q array before write-back", ErrInvalidConfig, r.key)
	}
	if len(units) == 0 {
		return fmt.Errorf("%w: responses surface lost content units before write-back", ErrInvalidConfig)
	}
	first := units[0].blockIndex
	if first < 0 || first >= len(blocks) {
		return fmt.Errorf("%w: responses surface lost content block %d before write-back", ErrInvalidConfig, first)
	}
	out := make([]any, 0, len(blocks))
	inserted := false
	for i, raw := range blocks {
		block, ok := raw.(map[string]any)
		if !ok || !isResponsesTextPart(block) {
			out = append(out, raw)
			continue
		}
		if inserted || i != first {
			continue // 其余文本块已合并进第一个
		}
		merged := make(map[string]any, len(block))
		for k, v := range block {
			merged[k] = v
		}
		merged["text"] = content
		out = append(out, merged)
		inserted = true
	}
	if !inserted {
		return fmt.Errorf("%w: responses surface lost the first content block before write-back", ErrInvalidConfig)
	}
	r.owner[r.key] = out
	return nil
}

// checkWritable 确认该 unit 的写入点仍然存在（body 在扫描后被并发改动属缺陷）。
func (u responsesUnit) checkWritable() error {
	if u.blockIndex < 0 {
		return nil
	}
	_, err := u.block()
	return err
}

// block 取出内容块数组里本 unit 指向的那个 map。
func (u responsesUnit) block() (map[string]any, error) {
	blocks, ok := u.owner[u.key].([]any)
	if !ok || u.blockIndex >= len(blocks) {
		return nil, fmt.Errorf("%w: responses surface lost content block %d before write-back",
			ErrInvalidConfig, u.blockIndex)
	}
	block, ok := blocks[u.blockIndex].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: responses surface content block %d is not an object",
			ErrInvalidConfig, u.blockIndex)
	}
	return block, nil
}

// writeText 把一段脱敏文本写回它所属的位置。
func (u responsesUnit) writeText(text string) error {
	if u.blockIndex >= 0 {
		block, err := u.block()
		if err != nil {
			return err
		}
		block["text"] = text
		return nil
	}
	u.owner[u.key] = text
	return nil
}

// isResponsesTextPart 报告一个内容块是否携带可扫描、可回写的 text。
// type 缺失时按文本处理；input_image / input_file / refusal 等一律跳过。
func isResponsesTextPart(part map[string]any) bool {
	typ, _ := part["type"].(string)
	switch typ {
	case "", responsesPartInputText, responsesPartOutputText, responsesPartText:
	default:
		return false
	}
	_, ok := part["text"].(string)
	return ok
}
