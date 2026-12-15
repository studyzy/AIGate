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

// 本文件实现 anthropic.messages 入口的 Surface（设计 §核心类型 → Surface、§5.2）：
// 请求侧扫 system（字符串 / [{type:text,text}]）、messages[*].content（字符串或
// 内容块数组里的 text 块）、tool_use.input（序列化成 JSON 字符串后扫描）与
// tool_result（字符串内容或内容块中的 text）；响应侧扫 content[*].text 与
// content[*].input。
//
// 与 chat Surface 一样，两条回写通道（ApplyMask / ApplyMessages）原地改写调用方
// 传入的 body，由数据面负责重新序列化转发，二者互斥（见 ApplyDecision）。
// tool_use.input 的结构化视图没有表达位置，因此只出现在 Units() 里；回写它时
// 必须把脱敏后的 JSON 文本解析回对象，否则 Anthropic 上游会收到字符串形态的 input。
//
// 一致性：两条视图由同一次遍历产出，Messages 行直接记录它覆盖的 unit 下标，
// 因此「每行 Content 等于所属 unit 文本按 "\n" 拼接」由构造方式保证。

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// Anthropic 内容块的类型取值。
const (
	anthBlockTypeText       = "text"
	anthBlockTypeToolUse    = "tool_use"
	anthBlockTypeToolResult = "tool_result"
)

// routeAnthropicMessages 是 anthropic.messages 入口的路由标识（与设计 §5.2 一致）。
const routeAnthropicMessages = "anthropic.messages"

// anthUnitKind 区分一个文本 unit 的回写位置。
type anthUnitKind int

const (
	// anthUnitStringField：owner[key] 是字符串（system / content / tool_result.content）。
	anthUnitStringField anthUnitKind = iota
	// anthUnitBlockText：owner["text"] 是字符串，owner 是内容块数组里的一个块。
	anthUnitBlockText
	// anthUnitToolUseInput：owner["input"] 是对象，unit.text 是它的 JSON 文本。
	anthUnitToolUseInput
)

// anthropicUnit 是一个扫描到的文本片段，带上回写所需的容器引用。
//
// 定位不用解析 Path 字符串，而是直接持有 body 里的 map 引用；结构化回写需要
// 知道它所在的数组（arrayOwner[arrayKey]）与下标，因此块形态额外记这两项。
type anthropicUnit struct {
	path string
	role string
	text string
	kind anthUnitKind

	owner map[string]any // 持有待改写值的 map
	key   string         // 待改写的字段名

	arrayOwner map[string]any // 内容块所在容器（body / message / tool_result 块）
	arrayKey   string         // 内容块数组在该容器里的字段名
	blockIndex int            // 内容块在数组里的下标（非块形态为 -1）
}

// anthropicMessageRow 是 Messages() 的一行及其回写定位信息。
//
// 行不持有 unit 副本，而是记录它在 s.units 里的下标；回写后 s.units 被重建，
// 两条视图不会分叉。tool_use.input 的 unit 不属于任何行（见文件头）。
type anthropicMessageRow struct {
	msg         Message
	unitIndices []int
}

// anthropicSurface 是一次 Anthropic 请求或响应的可扫描视图。
type anthropicSurface struct {
	body map[string]any
	// wroteChannel 记录已使用的回写通道（MaskedNone 表示都还没用过）。
	wroteChannel MaskedView
	// isRequest 决定 rescan 时按请求侧还是响应侧形状重新取数。
	isRequest bool
	units     []anthropicUnit
	rows      []anthropicMessageRow
}

var _ Surface = (*anthropicSurface)(nil)

// NewAnthropicRequestSurface 构造请求侧 Surface。body 为 nil 时返回空 Surface，
// 调用方无需判空。
func NewAnthropicRequestSurface(body map[string]any) Surface {
	s := &anthropicSurface{body: body, isRequest: true}
	s.rescan()
	return s
}

// NewAnthropicResponseSurface 构造响应侧 Surface。
func NewAnthropicResponseSurface(body map[string]any) Surface {
	s := &anthropicSurface{body: body}
	s.rescan()
	return s
}

// Route 见 Surface。
func (*anthropicSurface) Route() string { return routeAnthropicMessages }

// Units 见 Surface。返回副本：调用方修改结果不得影响 Surface 内部状态。
func (s *anthropicSurface) Units() []TextUnit {
	units := make([]TextUnit, len(s.units))
	for i, u := range s.units {
		units[i] = TextUnit{Path: u.path, Text: u.text, Role: u.role, Kind: u.unitKind()}
	}
	return units
}

// unitKind 由定位信息推导种类；tool_use.input 没有结构化表达位置。
func (u anthropicUnit) unitKind() UnitKind {
	if u.kind == anthUnitToolUseInput {
		return UnitKindToolArguments
	}
	return UnitKindText
}

// Messages 见 Surface。返回副本。
func (s *anthropicSurface) Messages() []Message {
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
//
// 长度不一致、写入点已不存在、或 tool_use.input 的脱敏文本不再是 JSON 对象时
// 返回错误且不改动任何内容（先全量校验，全部合法后才开始写）。
func (s *anthropicSurface) ApplyMask(masked []string) error {
	if s.wroteChannel == MaskedMessages {
		return fmt.Errorf("%w: anthropic surface already wrote the messages channel", ErrInvalidConfig)
	}
	if len(masked) != len(s.units) {
		return fmt.Errorf("%w: anthropic surface has %d text units, got %d masked texts",
			ErrInvalidConfig, len(s.units), len(masked))
	}
	for _, u := range s.units {
		if err := u.checkWritable(); err != nil {
			return err
		}
	}
	// tool_use.input 的解析错误也必须先校验完，避免写到一半才发现结构非法。
	for i, u := range s.units {
		if err := u.checkRewrite(masked[i]); err != nil {
			return err
		}
	}
	for i, u := range s.units {
		if err := u.writeText(masked[i]); err != nil {
			return err
		}
	}
	s.wroteChannel = MaskedUnits
	s.rescan()
	return nil
}

// ApplyMessages 见 Surface：按 Messages 顺序原地写回 role 结构化行。
//
// 语义与 chat Surface 一致（远程护栏回写的 echo 检测）：内容未变的行
// 直接跳过；内容变了的行把该行全部文本 unit 合并进第一个，其余置空。Anthropic
// 内容块可能带 cache_control 等标注，删除块会破坏字段语义，因此不删块。
func (s *anthropicSurface) ApplyMessages(rows []Message) error {
	if s.wroteChannel == MaskedUnits {
		return fmt.Errorf("%w: anthropic surface already wrote the units channel", ErrInvalidConfig)
	}
	if len(rows) != len(s.rows) {
		return fmt.Errorf("%w: anthropic surface has %d messages, got %d masked rows",
			ErrInvalidConfig, len(s.rows), len(rows))
	}
	for i, row := range rows {
		if row.Role != s.rows[i].msg.Role {
			return fmt.Errorf("%w: masked row %d has role %q, want %q",
				ErrInvalidConfig, i, row.Role, s.rows[i].msg.Role)
		}
	}
	for i, row := range rows {
		if row.Content == s.rows[i].msg.Content {
			continue
		}
		if err := s.writeContent(i, row.Content); err != nil {
			return err
		}
	}
	s.wroteChannel = MaskedMessages
	s.rescan()
	return nil
}

// Bytes 见 Surface：把（可能已回写的）body 重新序列化。
func (s *anthropicSurface) Bytes() ([]byte, error) {
	return json.Marshal(s.body)
}

// rescan 从 body 重新派生两条视图：视图永远是 body 的派生值，回写后不会分叉。
func (s *anthropicSurface) rescan() {
	s.units, s.rows = nil, nil
	if s.body == nil {
		return
	}
	if s.isRequest {
		s.scanSystem()
		s.scanMessages()
		return
	}
	role, _ := s.body["role"].(string)
	if role == "" {
		role = "assistant"
	}
	blocks, ok := s.body["content"].([]any)
	if !ok {
		return
	}
	indices := s.scanBlocks(blocks, s.body, "content", "content", role, false)
	s.addRow(role, indices)
}

// scanSystem 扫描 system：字符串或内容块数组（只取 text 块）。
func (s *anthropicSurface) scanSystem() {
	raw, exists := s.body["system"]
	if !exists {
		return
	}
	if text, ok := raw.(string); ok {
		idx := s.addUnit(anthropicUnit{
			path: "system", role: "system", text: text, kind: anthUnitStringField,
			owner: s.body, key: "system", blockIndex: -1,
		})
		s.addRow("system", []int{idx})
		return
	}
	blocks, ok := raw.([]any)
	if !ok {
		return
	}
	indices := s.scanBlocks(blocks, s.body, "system", "system", "system", true)
	s.addRow("system", indices)
}

// scanMessages 扫描请求侧 messages 数组。
func (s *anthropicSurface) scanMessages() {
	messages, ok := s.body["messages"].([]any)
	if !ok {
		return
	}
	for i, item := range messages {
		msg, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)
		s.scanMessageContent(msg, role, "messages."+strconv.Itoa(i))
	}
}

// scanMessageContent 扫描一条消息的 content（字符串或内容块数组）。
func (s *anthropicSurface) scanMessageContent(msg map[string]any, role, prefix string) {
	content, exists := msg["content"]
	if !exists {
		return
	}
	if text, ok := content.(string); ok {
		idx := s.addUnit(anthropicUnit{
			path: prefix + ".content", role: role, text: text, kind: anthUnitStringField,
			owner: msg, key: "content", blockIndex: -1,
		})
		s.addRow(role, []int{idx})
		return
	}
	blocks, ok := content.([]any)
	if !ok {
		return
	}
	indices := s.scanBlocks(blocks, msg, "content", prefix+".content", role, false)
	s.addRow(role, indices)
}

// scanBlocks 扫描一个内容块数组，返回属于结构化视图的 unit 下标。
//
// textOnly 为真时只取 text 块（system 与 tool_result 的内嵌内容）；为假时还处理
// tool_use.input 与 tool_result。tool_use.input 的 unit 不进入返回值，因为它没有
// role 结构化表达位置（与 chat 的 tool_calls.arguments 同口径）。
func (s *anthropicSurface) scanBlocks(
	blocks []any,
	arrayOwner map[string]any,
	arrayKey, prefix, role string,
	textOnly bool,
) []int {
	var indices []int
	for i, raw := range blocks {
		block, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		path := prefix + "." + strconv.Itoa(i)
		typ := anthropicBlockType(block)
		switch typ {
		case anthBlockTypeText:
			text, ok := block["text"].(string)
			if !ok {
				continue
			}
			indices = append(indices, s.addUnit(anthropicUnit{
				path: path + ".text", role: role, text: text, kind: anthUnitBlockText,
				owner: block, key: "text",
				arrayOwner: arrayOwner, arrayKey: arrayKey, blockIndex: i,
			}))
		case anthBlockTypeToolUse:
			if textOnly {
				continue
			}
			input, exists := block["input"]
			obj, ok := input.(map[string]any)
			if !exists || !ok {
				continue
			}
			encoded, err := json.Marshal(obj)
			if err != nil {
				continue
			}
			s.addUnit(anthropicUnit{
				path: path + ".input", role: role, text: string(encoded), kind: anthUnitToolUseInput,
				owner: block, key: "input",
				arrayOwner: arrayOwner, arrayKey: arrayKey, blockIndex: i,
			})
		case anthBlockTypeToolResult:
			if textOnly {
				continue
			}
			switch v := block["content"].(type) {
			case string:
				indices = append(indices, s.addUnit(anthropicUnit{
					path: path + ".content", role: role, text: v, kind: anthUnitStringField,
					owner: block, key: "content",
					arrayOwner: arrayOwner, arrayKey: arrayKey, blockIndex: i,
				}))
			case []any:
				nested := s.scanBlocks(v, block, "content", path+".content", role, true)
				indices = append(indices, nested...)
			}
		}
	}
	return indices
}

// addUnit 追加一个 unit 并返回它的下标。
func (s *anthropicSurface) addUnit(u anthropicUnit) int {
	s.units = append(s.units, u)
	return len(s.units) - 1
}

// addRow 按给定 unit 下标追加一条结构化行；没有文本 unit 时不生成空行。
func (s *anthropicSurface) addRow(role string, indices []int) {
	if len(indices) == 0 {
		return
	}
	texts := make([]string, len(indices))
	for i, idx := range indices {
		texts[i] = s.units[idx].text
	}
	s.rows = append(s.rows, anthropicMessageRow{
		msg:         Message{Role: role, Content: joinTexts(texts)},
		unitIndices: append([]int(nil), indices...),
	})
}

// writeContent 把一行新增的 content 写回它覆盖的 unit：第一个 unit 承载合并内容，
// 其余置空，非文本块与数组结构原样保留。
func (s *anthropicSurface) writeContent(row int, content string) error {
	indices := s.rows[row].unitIndices
	if len(indices) == 0 {
		return fmt.Errorf("%w: anthropic surface lost content units before write-back", ErrInvalidConfig)
	}
	for i, idx := range indices {
		if idx >= len(s.units) {
			return fmt.Errorf("%w: anthropic surface lost content unit %d before write-back", ErrInvalidConfig, idx)
		}
		text := ""
		if i == 0 {
			text = content
		}
		if err := s.units[idx].writeText(text); err != nil {
			return err
		}
	}
	return nil
}

// checkWritable 确认该 unit 的写入点仍然存在（body 在扫描后被并发改动属缺陷）。
func (u anthropicUnit) checkWritable() error {
	if u.owner == nil {
		return fmt.Errorf("%w: anthropic surface lost owner of %q before write-back", ErrInvalidConfig, u.path)
	}
	if _, exists := u.owner[u.key]; !exists {
		return fmt.Errorf("%w: anthropic surface lost %q before write-back", ErrInvalidConfig, u.path)
	}
	if u.kind == anthUnitToolUseInput {
		if _, ok := u.owner[u.key].(map[string]any); !ok {
			return fmt.Errorf("%w: anthropic surface tool_use.input is not an object", ErrInvalidConfig)
		}
	} else if _, ok := u.owner[u.key].(string); !ok {
		return fmt.Errorf("%w: anthropic surface %q is no longer a string", ErrInvalidConfig, u.path)
	}
	return nil
}

// checkRewrite 预检一段脱敏文本能否写回（目前只有 tool_use.input 需要解析）。
func (u anthropicUnit) checkRewrite(text string) error {
	if u.kind != anthUnitToolUseInput {
		return nil
	}
	_, err := u.decodeInput(text)
	return err
}

// decodeInput 把 tool_use.input 的 JSON 文本解析回对象。
func (u anthropicUnit) decodeInput(text string) (map[string]any, error) {
	var decoded any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		return nil, fmt.Errorf("%w: anthropic surface tool_use.input is not valid JSON after rewrite", ErrInvalidConfig)
	}
	obj, ok := decoded.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: anthropic surface tool_use.input is not an object after rewrite", ErrInvalidConfig)
	}
	return obj, nil
}

// writeText 把一段脱敏文本写回它所属的位置。
func (u anthropicUnit) writeText(text string) error {
	if u.kind != anthUnitToolUseInput {
		u.owner[u.key] = text
		return nil
	}
	// input 在协议里是对象：脱敏文本必须能解析回对象，否则按实现缺陷处理，
	// 绝不把字符串形态的 input 或原文发给上游。
	obj, err := u.decodeInput(text)
	if err != nil {
		return err
	}
	u.owner[u.key] = obj
	return nil
}

// anthropicBlockType 取内容块的 type 字段；缺失或非字符串一律返回空串。
func anthropicBlockType(block map[string]any) string {
	t, ok := block["type"].(string)
	if !ok {
		return ""
	}
	return t
}
