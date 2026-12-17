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

// 本文件实现 chat.completions 入口的 Surface（设计 §核心类型 → Surface、§5.1）：
// 请求侧扫 messages[*] 的文本、内容块数组里的 text 块、tool_calls 的 arguments 与
// role=tool 消息；响应侧扫 choices[*].message 的 content 与 tool_calls arguments。
//
// 两条回写通道（ApplyMask / ApplyMessages）都原地改写调用方传入的 body，
// 由数据面负责重新序列化转发。二者互斥：一次裁决只会走其中一条（见 ApplyDecision）。
//
// 两条视图的关系：
//   - Units() 覆盖全部待扫描文本，包括 tool_calls.arguments；
//   - Messages() 只覆盖「消息内容」——role + content 加同一行的 OpenAI 工具字段，
//     对应 structured_messages 视图（裁判的 get_last_user_message 与远程护栏
//     都用这个形状；工具字段让严格按消息类型解析的远端仍能收下完整行）。
//     tool_calls.arguments 没有 role 结构化视图的表达位置，因此只出现在 Units()
//     里，回写它只能走 ApplyMask 通道。
//
// 一致性：两条视图由同一次遍历（chatScan）产出，Messages 行直接由所属 content
// unit 按 "\n" 拼接而成，因此「每条 Message 的 Content 等于它所属 content unit 的
// 拼接」由构造方式保证，而不是靠两套独立代码保持同步。

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// 内容块的类型取值（OpenAI chat 格式）。
const chatBlockTypeText = "text"

// routeChatCompletions 是 chat 入口的路由标识（与设计 §5.1 的入口名一致）。
const routeChatCompletions = "chat.completions"

// chatUnit 是一个扫描到的文本片段，带上回写所需的定位信息。
//
// 定位不用解析 Path 字符串（那样既慢又易错），而是直接持有 body 里的容器引用：
//   - owner 是 messages[i] 或 choices[i].message 这个 map，回写 content 直接改它；
//   - blockIndex >= 0 表示 content 是内容块数组，unit 指向其中的第 blockIndex 块；
//   - toolCall >= 0 表示该 unit 是 tool_calls[toolCall].function.arguments。
type chatUnit struct {
	path       string
	role       string
	text       string
	owner      map[string]any
	blockIndex int
	toolCall   int
}

// chatMessageRow 是 Messages() 的一行及其回写定位信息。
//
// 行不持有 unit 的副本，而是记录它在 s.units 里的区间（unitStart/unitCount）：
// content unit 在扫描时是连续追加的，而文本通道回写后 s.units 的 text 会变。
// 持有副本会让两条视图在回写后分叉（Messages 停在脱敏前的内容），
// 这正是「ApplyMask 之后再 ApplyMessages 会撤销脱敏」的根因。
type chatMessageRow struct {
	msg Message
	// unitStart 是该行第一个 content unit 在 s.units 里的下标。
	unitStart int
	// unitCount 是该行覆盖的 content unit 个数（内容块数组里可能有多个 text 块）。
	unitCount int
	// owner 是 content 所在的容器（messages[i] 或 choices[i].message）。
	owner map[string]any
}

// chatSurface 是一次 chat 请求或响应的可扫描视图。
//
// 写入通道互斥由 wroteChannel 兜住：一次裁决只会走 ApplyMask 或 ApplyMessages
// 其中之一（见 ApplyDecision），先写的那条通道会锁住另一条。
type chatSurface struct {
	body map[string]any
	// wroteChannel 记录已使用的回写通道（MaskedNone 表示都还没用过）。
	wroteChannel MaskedView
	// isRequest 决定 rescan 时按 messages 还是 choices 重新取数。
	isRequest bool
	units     []chatUnit
	rows      []chatMessageRow
}

var _ Surface = (*chatSurface)(nil)

// NewChatRequestSurface 构造请求侧 Surface。body 为 nil 时返回一个空 Surface
// （Units/Messages 为空、回写无操作），调用方无需判空。
func NewChatRequestSurface(body map[string]any) Surface {
	s := &chatSurface{body: body, isRequest: true}
	if body != nil {
		s.scanMessages(body["messages"])
	}
	return s
}

// NewChatResponseSurface 构造响应侧 Surface。
func NewChatResponseSurface(body map[string]any) Surface {
	s := &chatSurface{body: body}
	if body != nil {
		s.scanChoices(body["choices"])
	}
	return s
}

// Route 见 Surface。
func (*chatSurface) Route() string { return routeChatCompletions }

// Units 见 Surface。返回副本：调用方修改结果不得影响 Surface 内部状态。
func (s *chatSurface) Units() []TextUnit {
	units := make([]TextUnit, len(s.units))
	for i, u := range s.units {
		units[i] = TextUnit{Path: u.path, Text: u.text, Role: u.role, Kind: u.unitKind()}
	}
	return units
}

// unitKind 由定位信息推导种类，避免 Surface 内部另起一套路径字符串判定。
func (u chatUnit) unitKind() UnitKind {
	if u.toolCall >= 0 {
		return UnitKindToolArguments
	}
	return UnitKindText
}

// Messages 见 Surface。返回副本。
func (s *chatSurface) Messages() []Message {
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
// 写入点只有三处：字符串 content、内容块数组里的 text 块、tool_calls.arguments。
// 其余结构（图片部件、function.name、消息顺序、body 里的其它键）保持原样。
// 长度不一致返回错误且不改动任何内容（先全量校验，全部合法后才开始写）。
//
// 写回后同步刷新 Messages() 视图：两条视图描述同一份内容，若 rows 停留在脱敏前
// 的值，后续任何拿 rows 做判断的调用方都会看到与 body 不一致的原文。
func (s *chatSurface) ApplyMask(masked []string) error {
	if s.wroteChannel == MaskedMessages {
		return fmt.Errorf("%w: chat surface already wrote the messages channel", ErrInvalidConfig)
	}
	if len(masked) != len(s.units) {
		return fmt.Errorf("%w: chat surface has %d text units, got %d masked texts",
			ErrInvalidConfig, len(s.units), len(masked))
	}
	// 先校验全部写入点仍然存在，避免写到一半才发现结构变了。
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

// rescan 从 body 重新派生两条视图。
//
// 结构化回写会改变 content 的结构（多个文本块合并成一个），因此旧的 unit 定位
// 可能失效——此时两条视图都必须按 body 的当前形状重建，而不是保留指向已删除
// 块的旧定位。文本回写不改变结构，但同样走这里：让「视图永远是 body 的派生值」
// 成为一条无例外的规则。
func (s *chatSurface) rescan() {
	if s.body == nil {
		return
	}
	s.units, s.rows = nil, nil
	if s.isRequest {
		s.scanMessages(s.body["messages"])
		return
	}
	s.scanChoices(s.body["choices"])
}

// rowUnits 返回某行覆盖的 unit（指向 s.units 的副本，仅用于读取定位信息）。
func (s *chatSurface) rowUnits(row int) []chatUnit {
	r := s.rows[row]
	end := r.unitStart + r.unitCount
	if end > len(s.units) {
		end = len(s.units)
	}
	return s.units[r.unitStart:end]
}

// ApplyMessages 见 Surface：按 Messages 顺序原地写回 role 结构化行。
//
// 语义（远程护栏回写的 echo 检测）：
//   - 内容未变的行是「回显」，直接跳过——保留 body 原结构（内容块数组不合并、
//     原本为 null 的 content 不被填值），因此 ApplyMessages(Messages()) 是幂等的；
//   - 内容变了的行写回该消息 content：字符串直接替换；内容块数组把全部文本块
//     合并成一个（位置取第一个文本块），非文本块（image_url 等）原样保留。
//
// 结构化通道不碰 tool_calls.arguments：它不在 Messages() 里，需要脱敏时走 ApplyMask。
// 长度或角色不一致一律报错且不改写任何内容（属实现缺陷，由调用方按护栏失败处理）。
func (s *chatSurface) ApplyMessages(rows []Message) error {
	// 两条通道互斥：已用文本通道脱敏后，再按结构化行回写会把原文写回 body
	// （脱敏被静默撤销）。这是调用方违约，必须显式拒绝。
	if s.wroteChannel == MaskedUnits {
		return fmt.Errorf("%w: chat surface already wrote the units channel", ErrInvalidConfig)
	}
	if len(rows) != len(s.rows) {
		return fmt.Errorf("%w: chat surface has %d messages, got %d masked rows",
			ErrInvalidConfig, len(s.rows), len(rows))
	}
	for i, row := range rows {
		// 改写 role 会改变对话语义，Surface 只负责脱敏。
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
		// 整行复制：工具字段属于消息元数据，不能因结构化改写丢失。
		s.rows[i].msg = row
	}
	s.wroteChannel = MaskedMessages
	s.rescan()
	return nil
}

// Bytes 见 Surface：把（可能已回写的）body 重新序列化。
// body 为 nil（调用方传了空 body）时序列化成 "null"——与 json.Marshal 的默认
// 行为一致，不做额外兜底：这种请求本来就无法转发。
func (s *chatSurface) Bytes() ([]byte, error) {
	return json.Marshal(s.body)
}

// writeContent 把一行新增的 content 写回该消息。
//
// 单 unit 的消息直接写回原位置；多 unit（内容块数组里多个 text 块）合并成一个
// 文本块、其余文本块从数组里删除，非文本块保持原顺序。
func (s *chatSurface) writeContent(row int, content string) error {
	r := s.rows[row]
	units := s.rowUnits(row)
	owner := r.owner
	if len(units) == 1 {
		return units[0].writeText(content)
	}
	blocks, ok := owner["content"].([]any)
	if !ok {
		// 数组在扫描后被替换：按单文本块处理，绝不静默丢弃新内容。
		owner["content"] = content
		return nil
	}
	if len(units) == 0 {
		return fmt.Errorf("%w: chat surface lost content units before write-back", ErrInvalidConfig)
	}
	first := units[0].blockIndex
	if first < 0 || first >= len(blocks) {
		return fmt.Errorf("%w: chat surface lost content block %d before write-back", ErrInvalidConfig, first)
	}
	out := make([]any, 0, len(blocks))
	inserted := false
	for i, raw := range blocks {
		block, ok := raw.(map[string]any)
		if !ok || !isChatTextBlock(block) {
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
		merged["type"] = chatBlockTypeText
		merged["text"] = content
		out = append(out, merged)
		inserted = true
	}
	if !inserted {
		return fmt.Errorf("%w: chat surface lost the first content block before write-back", ErrInvalidConfig)
	}
	owner["content"] = out
	return nil
}

// checkWritable 确认该 unit 的写入点仍然存在（body 在扫描后被并发改动属缺陷）。
func (u chatUnit) checkWritable() error {
	switch {
	case u.toolCall >= 0:
		call, err := u.toolCallObject()
		if err != nil {
			return err
		}
		if _, ok := call["function"].(map[string]any); !ok {
			return fmt.Errorf("%w: chat surface tool_calls[%d].function is not an object", ErrInvalidConfig, u.toolCall)
		}
		return nil
	case u.blockIndex >= 0:
		blocks, ok := u.owner["content"].([]any)
		if !ok || u.blockIndex >= len(blocks) {
			return fmt.Errorf("%w: chat surface lost content block %d before write-back", ErrInvalidConfig, u.blockIndex)
		}
		if _, ok := blocks[u.blockIndex].(map[string]any); !ok {
			return fmt.Errorf("%w: chat surface content block %d is not an object", ErrInvalidConfig, u.blockIndex)
		}
		return nil
	default:
		return nil
	}
}

// toolCallObject 取 tool_calls[toolCall] 这个 map。
func (u chatUnit) toolCallObject() (map[string]any, error) {
	calls, ok := u.owner["tool_calls"].([]any)
	if !ok || u.toolCall >= len(calls) {
		return nil, fmt.Errorf("%w: chat surface lost tool_calls[%d] before write-back", ErrInvalidConfig, u.toolCall)
	}
	call, ok := calls[u.toolCall].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: chat surface tool_calls[%d] is not an object", ErrInvalidConfig, u.toolCall)
	}
	return call, nil
}

// writeText 把一段脱敏文本写回它所属的位置。
func (u chatUnit) writeText(text string) error {
	switch {
	case u.toolCall >= 0:
		call, err := u.toolCallObject()
		if err != nil {
			return err
		}
		fn, ok := call["function"].(map[string]any)
		if !ok {
			return fmt.Errorf("%w: chat surface tool_calls[%d].function is not an object", ErrInvalidConfig, u.toolCall)
		}
		fn["arguments"] = text
		return nil
	case u.blockIndex >= 0:
		blocks, ok := u.owner["content"].([]any)
		if !ok || u.blockIndex >= len(blocks) {
			return fmt.Errorf("%w: chat surface lost content block %d before write-back", ErrInvalidConfig, u.blockIndex)
		}
		block, ok := blocks[u.blockIndex].(map[string]any)
		if !ok {
			return fmt.Errorf("%w: chat surface content block %d is not an object", ErrInvalidConfig, u.blockIndex)
		}
		block["text"] = text
		return nil
	default:
		u.owner["content"] = text
		return nil
	}
}

// scanMessages 扫描请求侧 messages 数组。
func (s *chatSurface) scanMessages(raw any) {
	messages, ok := raw.([]any)
	if !ok {
		return
	}
	for i, item := range messages {
		msg, ok := item.(map[string]any)
		if !ok {
			continue
		}
		s.scanMessage(msg, fmt.Sprintf("messages.%d", i))
	}
}

// scanChoices 扫描响应侧 choices 数组。
func (s *chatSurface) scanChoices(raw any) {
	choices, ok := raw.([]any)
	if !ok {
		return
	}
	for i, item := range choices {
		choice, ok := item.(map[string]any)
		if !ok {
			continue
		}
		msg, ok := choice["message"].(map[string]any)
		if !ok {
			continue
		}
		s.scanMessage(msg, fmt.Sprintf("choices.%d.message", i))
	}
}

// scanMessage 扫描一条消息：先 content（字符串 / 内容块数组），再 tool_calls。
// 顺序固定，保证 Units() 与 Messages() 的顺序可预期。
func (s *chatSurface) scanMessage(msg map[string]any, path string) {
	role, _ := msg["role"].(string)

	unitStart := len(s.units)
	contentUnits := s.scanContent(msg, role, path)
	s.units = append(s.units, contentUnits...)
	if len(contentUnits) > 0 {
		texts := make([]string, len(contentUnits))
		for i, u := range contentUnits {
			texts[i] = u.text
		}
		name, callID, calls := messageMetadata(msg)
		s.rows = append(s.rows, chatMessageRow{
			msg: Message{
				Role: role, Content: joinTexts(texts),
				Name: name, ToolCallID: callID, ToolCalls: calls,
			},
			unitStart: unitStart,
			unitCount: len(contentUnits),
			owner:     msg,
		})
	}
	s.units = append(s.units, scanToolCalls(msg, role, path)...)
}

// messageMetadata 取一行消息的 OpenAI 可选工具字段。tool_calls 是 body 里的
// []any（JSON 解码产物），转成只读的原始 JSON 交给契约层，不复制其结构。
func messageMetadata(msg map[string]any) (name, callID string, calls json.RawMessage) {
	name, _ = msg["name"].(string)
	callID, _ = msg["tool_call_id"].(string)
	switch v := msg["tool_calls"].(type) {
	case []any:
		if raw, err := json.Marshal(v); err == nil {
			calls = raw
		}
	case json.RawMessage:
		calls = append(json.RawMessage(nil), v...)
	}
	return name, callID, calls
}

// scanContent 扫描一条消息的 content 并返回其中的文本 unit。
func (s *chatSurface) scanContent(msg map[string]any, role, path string) []chatUnit {
	content, ok := msg["content"]
	if !ok {
		return nil
	}
	if text, ok := content.(string); ok {
		return []chatUnit{{
			path: path + ".content", role: role, text: text, owner: msg, blockIndex: -1, toolCall: -1,
		}}
	}
	blocks, ok := content.([]any)
	if !ok {
		// null / 数字等形状不是待扫描文本（tool_calls 消息常见 content:null）。
		return nil
	}
	var units []chatUnit
	for i, raw := range blocks {
		block, ok := raw.(map[string]any)
		if !ok || !isChatTextBlock(block) {
			// image_url / input_audio 等非文本部件跳过（设计 §5.1）。
			continue
		}
		text, ok := block["text"].(string)
		if !ok {
			continue
		}
		units = append(units, chatUnit{
			path:       path + ".content." + strconv.Itoa(i) + ".text",
			role:       role,
			text:       text,
			owner:      msg,
			blockIndex: i,
			toolCall:   -1,
		})
	}
	return units
}

// scanToolCalls 扫描 assistant 消息的 tool_calls[*].function.arguments。
func scanToolCalls(msg map[string]any, role, path string) []chatUnit {
	calls, ok := msg["tool_calls"].([]any)
	if !ok {
		return nil
	}
	var units []chatUnit
	for i, raw := range calls {
		call, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		fn, ok := call["function"].(map[string]any)
		if !ok {
			continue
		}
		args, ok := fn["arguments"].(string)
		if !ok {
			continue
		}
		units = append(units, chatUnit{
			path:       path + ".tool_calls." + strconv.Itoa(i) + ".function.arguments",
			role:       role,
			text:       args,
			owner:      msg,
			blockIndex: -1,
			toolCall:   i,
		})
	}
	return units
}

// joinTexts 用 "\n" 拼接（与设计 §内置护栏规格 2 的「末尾连续 user 块用 \n 拼接」同口径）。
func joinTexts(texts []string) string {
	if len(texts) == 1 {
		return texts[0]
	}
	return strings.Join(texts, "\n")
}

// isChatTextBlock 报告一个内容块是否是文本块。type 缺失或非字符串的块一律不当作
// 文本（严格按 OpenAI 契约的 type 字段判定，不做「有 text 就是文本」的猜测）。
func isChatTextBlock(block map[string]any) bool {
	t, ok := block["type"].(string)
	return ok && t == chatBlockTypeText
}

// guardrailControlKeys 是必须从转发 body 主动剥离的护栏控制键（设计 §安全要求 17）。
// 剥离请求方可伪造的护栏控制键、
// 旧单数别名与 guardrail_config 的 pop；metadata.guardrails 是 AIGate 自己的
// 内部迁就字段（§5.1），也在其中。网关不读这些键，但兼容上游会读，
// 不剥离就会出现「网关不认、上游真把护栏关掉」的两套真相。
var guardrailControlKeys = []string{
	"guardrails",
	"disable_global_guardrails",
	"disable_global_guardrail",
	"guardrails_opt_out",
	"opted_out_global_guardrails",
	"guardrail_config",
	"applied_guardrails",
	"applied_policies",
	"policy_sources",
	"guardrail_scan_ids",
	"guardrail_scan_metadata",
	"_guardrail_pipelines",
	"_pipeline_managed_guardrails",
}

// StripSessionIDMetadata 只删除 metadata 内的 session_id（不动 body 顶层），
// metadata 因此变空时整个键一并删除，返回是否删了。
//
// 注意不能把 session_id 并进 guardrailControlKeys：那个列表会被同时用于 body 顶层
// 与 metadata 两处循环，会让上游协议认的顶层 session_id 也被删掉。
func StripSessionIDMetadata(body map[string]any) bool {
	if body == nil {
		return false
	}
	metadata, ok := body["metadata"].(map[string]any)
	if !ok {
		return false
	}
	if _, exists := metadata["session_id"]; !exists {
		return false
	}
	delete(metadata, "session_id")
	if len(metadata) == 0 {
		delete(body, "metadata")
	}
	return true
}

// StripGuardrailMetadata 删除 body 顶层与 metadata 内的护栏控制键，返回是否删了。
// metadata 因此变空时整个 metadata 键一并删除，避免把空对象发给上游。
// 返回值为数据面判断「是否需要重新序列化转发 body」的依据。
func StripGuardrailMetadata(body map[string]any) bool {
	if body == nil {
		return false
	}
	stripped := false
	for _, key := range guardrailControlKeys {
		if _, exists := body[key]; exists {
			delete(body, key)
			stripped = true
		}
	}
	metadata, ok := body["metadata"].(map[string]any)
	if !ok {
		return stripped
	}
	for _, key := range guardrailControlKeys {
		if _, exists := metadata[key]; exists {
			delete(metadata, key)
			stripped = true
		}
	}
	if len(metadata) == 0 {
		delete(body, "metadata")
	}
	return stripped
}
