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

package preset

// 本文件实现 8 条 Go RE2 无法编译的预置模式（负向先行/后行断言）：
//
//	us_ssn_no_dash、openai_api_key、anthropic_api_key、gemini_api_key、
//	ipv6、fr_phone、uae_phone、sg_phone
//
// 做法是「RE2 粗定位 + Go 边界校验」：把上游正则去掉断言部分作为粗定位（RE2 可编译），
// 再把断言语义用 Go 代码在命中区间两侧重放。每条模式的校验函数独立，便于逐条测试；
// 数据文件 data/patterns.json 保留上游原文不动，便于对照升级。
//
// 等价性证据见 preset_internal_test.go 的 TestPresetMatchesExpectations：
// 期望值由上游正则（Python re，含断言）算出，覆盖这 8 条的全部语料。

import (
	"fmt"
	"regexp"
	"unicode"
	"unicode/utf8"
)

// lookaroundValidator 校验一个粗定位命中，返回最终命中的结束位置。
// 返回 ok=false 表示该粗定位不成立（断言不通过），调用方从 start+1 继续扫描。
//
// end 由校验函数返回而不是固定用粗定位的结束位置，是因为 openai_api_key 这类模式的
// 断言会参与决定匹配长度（尾部长度上限、重复标记的否定先行）。
type lookaroundValidator func(text string, start, end int) (int, bool)

// lookaroundCoarse 是 8 条断言型的粗定位正则（上游正则去掉断言后的等价定位部分）。
// 名字与 patterns.json 的 name 逐字一致。
var lookaroundCoarse = map[string]string{
	// \b(?!000|666|9\d{2})\d{3}(?!00)\d{2}(?!0000)\d{4}\b → 9 位数字 + 号段校验。
	// 粗定位去掉 \b 交给 Unicode 边界重放（见 validateSSNNoDash 的首尾判定）。
	"us_ssn_no_dash": `\d{9}`,
	// sk-(?:...)：断言参与分支选择与长度，粗定位只找必选的 sk- 前缀。
	"openai_api_key": `(?i)sk-`,
	// 断言是起始边界，定位部分是 sk-ant- 加 20 个以上凭据字符。
	"anthropic_api_key": `(?i)sk-ant-[A-Za-z0-9_\-]{20,}`,
	// (?-i:AIza) / (?-i:AQ\.) 是大小写敏感字面量，必须原样保留在粗定位里：
	// 上游整体按 re.IGNORECASE 编译，而这两处的 (?-i:) 局部关掉大小写折叠，
	// 丢掉这对标记会让小写 "aiza" / "aq." 误报。
	"gemini_api_key": `(?-i:AIza)[A-Za-z0-9_\-]{33,36}|(?-i:AQ\.)[A-Za-z0-9_\-]{45,55}`,
	// IPv6 的交替式单独处理（见 ipv6Alternatives）：上游靠尾断言回溯到其它分支，
	// 单一粗定位正则无法表达这种顺序，按上游分支逐条枚举。
	"ipv6": `[0-9a-fA-F:]+`,
	// 三个电话号码：上游是 `(?<!\d) 前缀 ... \b`。
	// 粗定位**去掉尾部 \b**，由 validatePhoneNotPrecededByDigit 用 wordBoundaryAt
	// 按 Unicode 语义重放——Go 的 \b 是 ASCII 语义，保留会让「号码紧跟汉字/重音字母」
	// 误报（"0612345678中文" 在上游不命中）。前缀前的 \d 亦为 Unicode Nd，同样在
	// 校验函数里用 unicode.IsDigit 判定（"９0612345678" 上游不命中）。
	"fr_phone":  `(?:\+33|0033|0)[1-9][0-9]{8}`,
	"uae_phone": `(?:\+971|00971|0)\s?(?:2|3|4|6|7|9|50|52|54|55|56|58)\s?\d{3}\s?\d{4}`,
	"sg_phone":  `(?:\+65|0065|65)\s?[689]\d{3}\s?\d{4}`,
}

// lookaroundValidators 是 8 条断言型各自的边界校验函数。
var lookaroundValidators = map[string]lookaroundValidator{
	"us_ssn_no_dash":    validateSSNNoDash,
	"openai_api_key":    validateOpenAIKey,
	"anthropic_api_key": validateAnthropicKey,
	"gemini_api_key":    validateGeminiKey,
	"ipv6":              validateIPv6,
	"fr_phone":          validatePhoneNotPrecededByDigit,
	"uae_phone":         validatePhoneNotPrecededByDigit,
	"sg_phone":          validatePhoneNotPrecededByDigit,
}

// lookaroundMatcher 是 8 条断言型的 Matcher。
type lookaroundMatcher struct {
	regexMatcher
	coarse   *regexp.Regexp
	validate lookaroundValidator
}

// newLookaroundMatcher 构造断言型的 Matcher。
func newLookaroundMatcher(e patternEntry) (Matcher, error) {
	coarse, ok := lookaroundCoarse[e.Name]
	if !ok {
		return nil, fmt.Errorf("preset: no coarse regex for lookaround pattern %q", e.Name)
	}
	validate, ok := lookaroundValidators[e.Name]
	if !ok {
		return nil, fmt.Errorf("preset: no boundary validator for lookaround pattern %q", e.Name)
	}
	return &lookaroundMatcher{
		regexMatcher: regexMatcher{
			name:          e.Name,
			category:      e.Category,
			description:   e.Description,
			defaultAction: e.Action,
		},
		coarse:   compileCoarseRegex(e.Name+" coarse", coarse),
		validate: validate,
	}, nil
}

// isLookaroundPattern 判断某个预置名是否属于 8 条断言型。
func isLookaroundPattern(name string) bool {
	_, ok := lookaroundCoarse[name]
	return ok
}

// FindAll 用粗定位扫描，再用校验函数重放断言语义。
//
// 扫描推进方式对齐 Python re.finditer：命中且校验通过时从命中结束处继续；
// 校验不通过时从本次命中的起点后一个字节继续（断言只依赖起点的模式因此仍能
// 在更靠后的位置找到合法命中）。
func (m *lookaroundMatcher) FindAll(text string) []Span {
	if text == "" {
		return nil
	}
	if m.name == "ipv6" {
		// ipv6 的交替式需要按上游分支顺序枚举，不能靠单一粗定位正则。
		return findAllIPv6(text)
	}
	var spans []Span
	pos := 0
	for pos <= len(text) {
		loc := m.coarse.FindStringIndex(text[pos:])
		if loc == nil {
			break
		}
		start, end := pos+loc[0], pos+loc[1]
		finalEnd, ok := m.validate(text, start, end)
		if !ok || finalEnd <= start || finalEnd > len(text) {
			pos = start + 1
			continue
		}
		spans = append(spans, Span{Start: start, End: finalEnd})
		pos = finalEnd
	}
	return spans
}

// ipv6Alternatives 是上游 ipv6 正则的 9 个交替分支，顺序与上游逐字一致。
// 每个分支编译成「锚定在候选起点」的正则，FindAll 按上游的
// 「分支顺序优先、分支内贪婪优先」次序枚举，以复现 Python 回溯取首个成立的匹配。
var ipv6Alternatives = []*regexp.Regexp{
	compileCoarseRegex("ipv6 alt1", `\A(?:(?:[0-9a-fA-F]{1,4}:){7}[0-9a-fA-F]{1,4})`),
	compileCoarseRegex("ipv6 alt2", `\A(?:(?:[0-9a-fA-F]{1,4}:){1,7}:)`),
	compileCoarseRegex("ipv6 alt3", `\A(?::(?::[0-9a-fA-F]{1,4}){1,7})`),
	compileCoarseRegex("ipv6 alt4", `\A(?:\:\:)`),
	compileCoarseRegex("ipv6 alt5", `\A(?:(?:[0-9a-fA-F]{1,4}:){1,6}:[0-9a-fA-F]{1,4})`),
	compileCoarseRegex("ipv6 alt6", `\A(?:(?:[0-9a-fA-F]{1,4}:){1,5}(?::[0-9a-fA-F]{1,4}){1,2})`),
	compileCoarseRegex("ipv6 alt7", `\A(?:(?:[0-9a-fA-F]{1,4}:){1,4}(?::[0-9a-fA-F]{1,4}){1,3})`),
	compileCoarseRegex("ipv6 alt8", `\A(?:(?:[0-9a-fA-F]{1,4}:){1,3}(?::[0-9a-fA-F]{1,4}){1,4})`),
	compileCoarseRegex("ipv6 alt9", `\A(?:(?:[0-9a-fA-F]{1,4}:){1,2}(?::[0-9a-fA-F]{1,4}){1,5})`),
	compileCoarseRegex("ipv6 alt10", `\A(?:[0-9a-fA-F]{1,4}:(?::[0-9a-fA-F]{1,4}){1,6})`),
}

// findAllIPv6 是 ipv6 的专用扫描：在候选串 [0-9a-fA-F:]+ 上按上游分支顺序
// 枚举所有可能的结束位置（分支内从长到短），加上两侧断言后取第一个成立的。
func findAllIPv6(text string) []Span {
	var spans []Span
	pos := 0
	for pos < len(text) {
		// 左断言 (?<![0-9a-fA-F:])。
		if pos > 0 && isHexOrColon(text[pos-1]) {
			pos++
			continue
		}
		// 候选串：当前起点开始的连续 [0-9a-fA-F:]+。
		runEnd := pos
		for runEnd < len(text) && isHexOrColon(text[runEnd]) {
			runEnd++
		}
		end, ok := matchIPv6At(text, pos, runEnd)
		if !ok {
			pos++
			continue
		}
		spans = append(spans, Span{Start: pos, End: end})
		pos = end
	}
	return spans
}

// matchIPv6At 在 text[start:runEnd] 上按上游分支顺序找第一个「分支成立且右断言通过」的结束位置。
func matchIPv6At(text string, start, runEnd int) (int, bool) {
	if runEnd == start {
		return 0, false
	}
	for _, alt := range ipv6Alternatives {
		// 分支内贪婪优先：从最长候选往短枚举。每个候选都要过右断言
		// (?![0-9a-fA-F:])——中间候选的右侧字符仍可能落在同一段十六进制/冒号串里，
		// 只有吃到 runEnd 的候选才必然通过。
		for end := runEnd; end > start; end-- {
			loc := alt.FindStringIndex(text[start:end])
			if loc == nil || loc[0] != 0 || loc[1] != end-start {
				continue
			}
			if end < len(text) && isHexOrColon(text[end]) {
				continue
			}
			return end, true
		}
	}
	return 0, false
}

// validateSSNNoDash 重放 `\b(?!000|666|9\d{2})\d{3}(?!00)\d{2}(?!0000)\d{4}\b` 的三处断言：
// 区号不得为 000 / 666 / 9xx，组号不得为 00，序列号不得为 0000。
func validateSSNNoDash(text string, start, end int) (int, bool) {
	// 上游 \d 是 Unicode Nd，所以「9 位」是 9 个**字符**而不是 9 个字节：
	// 全角 "１２３４５６７８９" 有 27 字节，按字节长度判断会把它错误拒绝。
	runes := []rune(text[start:end])
	if len(runes) != 9 {
		return 0, false
	}
	// 上游 \b 两侧：Unicode 语义（与 wordBoundaryAt 一致）。
	if !wordBoundaryAt(text, start) || !wordBoundaryAt(text, end) {
		return 0, false
	}
	// 号段断言必须按 **ASCII 字面量** 比较，不能做数字规范化。
	// 上游的 (?!000|666|9\d{2}) / (?!00) / (?!0000) 里的 0/6/9 都是 ASCII 字面量，
	// 因此全角 "０００１２３４５６" 在上游**是命中的**（只有 \d 是 Unicode Nd）。
	// 用 rune 直接与 ASCII 字面量比较，天然复现这一点；若改成 unicode.IsDigit 再比数值，
	// 就会把上游本该命中的全角号段错误拒绝。
	if runes[0] == '0' && runes[1] == '0' && runes[2] == '0' {
		return 0, false
	}
	if runes[0] == '6' && runes[1] == '6' && runes[2] == '6' {
		return 0, false
	}
	if runes[0] == '9' {
		return 0, false
	}
	if runes[3] == '0' && runes[4] == '0' {
		return 0, false
	}
	if runes[5] == '0' && runes[6] == '0' && runes[7] == '0' && runes[8] == '0' {
		return 0, false
	}
	return end, true
}

// openAIKeyMinTail / openAIKeyMaxTail 对应上游分支 A 的两段 {20,200}。
const (
	openAIKeyMinHead = 20
	openAIKeyMaxHead = 200
	openAIKeyMinTail = 20
	openAIKeyMaxTail = 200
	openAIKeyMarker  = "T3BlbkFJ"
)

// openAIKeyPrefixes 对应上游分支 A 的 `(?:proj|svcacct|admin|None)-`，按上游顺序（leftmost-first）。
var openAIKeyPrefixes = []string{"proj", "svcacct", "admin", "None"}

// validateOpenAIKey 重放
//
//	sk-(?:(?:proj|svcacct|admin|None)-[cls]{20,200}T3BlbkFJ(?:(?!sk-(?:proj|svcacct|admin|None)-)[cls]){20,200}
//	     |[A-Za-z0-9]{20}T3BlbkFJ[A-Za-z0-9]{20}(?![A-Za-z0-9_]))
//
// 的语义（cls = [A-Za-z0-9_\-]，整体 re.IGNORECASE）。粗定位只锚定 sk-。
func validateOpenAIKey(text string, start, _ int) (int, bool) {
	if start+3 > len(text) || !equalFoldASCII(text[start:start+3], "sk-") {
		return 0, false
	}
	if end, ok := openAIKeyBranchA(text, start); ok {
		return end, true
	}
	return openAIKeyBranchB(text, start)
}

// openAIKeyBranchA 重放带项目前缀的长格式分支。
func openAIKeyBranchA(text string, start int) (int, bool) {
	afterSk := start + 3
	prefixEnd := 0
	for _, prefix := range openAIKeyPrefixes {
		// 逐个尝试上游交替式的顺序：proj → svcacct → admin → None。
		if afterSk+len(prefix)+1 <= len(text) &&
			equalFoldASCII(text[afterSk:afterSk+len(prefix)], prefix) &&
			text[afterSk+len(prefix)] == '-' {
			prefixEnd = afterSk + len(prefix) + 1
			break
		}
	}
	if prefixEnd == 0 {
		return 0, false
	}

	// 头部 {20,200} 是贪婪量词：Python 先吃满再回退找 T3BlbkFJ，这里按同样顺序枚举。
	headStart := prefixEnd
	maxHead := 0
	for headStart+maxHead < len(text) && maxHead < openAIKeyMaxHead && isCredentialChar(text[headStart+maxHead]) {
		maxHead++
	}
	for head := maxHead; head >= openAIKeyMinHead; head-- {
		markerAt := headStart + head
		if markerAt+len(openAIKeyMarker) > len(text) ||
			!equalFoldASCII(text[markerAt:markerAt+len(openAIKeyMarker)], openAIKeyMarker) {
			continue
		}
		tailStart := markerAt + len(openAIKeyMarker)
		// 尾部每个位置先做否定先行（不得是另一个 sk-<前缀>- 的开头），再吃一个字符。
		tail := 0
		for tail < openAIKeyMaxTail && tailStart+tail < len(text) && isCredentialChar(text[tailStart+tail]) {
			if openAIKeyForbiddenAt(text, tailStart+tail) {
				break
			}
			tail++
		}
		if tail >= openAIKeyMinTail {
			return tailStart + tail, true
		}
	}
	return 0, false
}

// openAIKeyBranchB 重放 `[A-Za-z0-9]{20}T3BlbkFJ[A-Za-z0-9]{20}(?![A-Za-z0-9_])` 分支。
func openAIKeyBranchB(text string, start int) (int, bool) {
	headStart := start + 3
	const headLen = 20
	if headStart+headLen > len(text) || !allAlnum(text[headStart:headStart+headLen]) {
		return 0, false
	}
	markerAt := headStart + headLen
	if markerAt+len(openAIKeyMarker) > len(text) ||
		!equalFoldASCII(text[markerAt:markerAt+len(openAIKeyMarker)], openAIKeyMarker) {
		return 0, false
	}
	tailStart := markerAt + len(openAIKeyMarker)
	if tailStart+headLen > len(text) || !allAlnum(text[tailStart:tailStart+headLen]) {
		return 0, false
	}
	finalEnd := tailStart + headLen
	// (?![A-Za-z0-9_])
	if finalEnd < len(text) && isCredentialWordChar(text[finalEnd]) {
		return 0, false
	}
	return finalEnd, true
}

// openAIKeyForbiddenAt 判断 text[i:] 是否以上游否定先行里的 `sk-(?:proj|svcacct|admin|None)-` 开头。
func openAIKeyForbiddenAt(text string, i int) bool {
	if i+3 > len(text) || !equalFoldASCII(text[i:i+3], "sk-") {
		return false
	}
	afterSk := i + 3
	for _, prefix := range openAIKeyPrefixes {
		if afterSk+len(prefix)+1 <= len(text) &&
			equalFoldASCII(text[afterSk:afterSk+len(prefix)], prefix) &&
			text[afterSk+len(prefix)] == '-' {
			return true
		}
	}
	return false
}

// validateAnthropicKey 重放起始断言组：
//
//	(?:(?<![A-Za-z0-9])|(?<=\\[nrt])|(?<=\\u[0-9A-F]{4})|(?<=%[0-9A-F]{2})|(?<=%25[0-9A-F]{2}))
func validateAnthropicKey(text string, start, end int) (int, bool) {
	if !startBoundaryOK(text, start) {
		return 0, false
	}
	return end, true
}

// validateGeminiKey 重放起始断言组，外加尾部 `(?![A-Za-z0-9_])`。
func validateGeminiKey(text string, start, end int) (int, bool) {
	if !startBoundaryOK(text, start) {
		return 0, false
	}
	if end < len(text) && isCredentialWordChar(text[end]) {
		return 0, false
	}
	return end, true
}

// validateIPv6 重放 `(?<![0-9a-fA-F:])...(?![0-9a-fA-F:])`：两侧不得贴十六进制字符或冒号。
func validateIPv6(text string, start, end int) (int, bool) {
	if start > 0 && isHexOrColon(text[start-1]) {
		return 0, false
	}
	if end < len(text) && isHexOrColon(text[end]) {
		return 0, false
	}
	return end, true
}

// validatePhoneNotPrecededByDigit 重放 `(?<!\d)...\b` 两侧的断言语义：
//
//   - `(?<!\d)` 的 \d 是 Unicode Nd（Python 语义）：前缀前一个 rune 不得是 Nd。
//     这里用 unicode.IsDigit（正是 Nd），而不是 isPythonDigit——后者是 str.isdigit()
//     的超集（还含 Nl），会让 「Ⅳ123…」 这类上游接受的输入被误拒。
//   - 尾部 `\b` 是 Unicode 词边界：后接汉字/重音字母时不成立，后接标点/空白/行尾成立。
func validatePhoneNotPrecededByDigit(text string, start, end int) (int, bool) {
	if start > 0 {
		prev, _ := utf8.DecodeLastRuneInString(text[:start])
		if unicode.IsDigit(prev) {
			return 0, false
		}
	}
	if !wordBoundaryAt(text, end) {
		return 0, false
	}
	return end, true
}

// startBoundaryOK 判定起始断言组是否成立：文字开头、或前一个字符不是字母数字、
// 或前文是转义前缀（\n / \r / \t）、\uXXXX、%XX、%25XX。
func startBoundaryOK(text string, start int) bool {
	if start == 0 {
		return true
	}
	if !isASCIIAlnum(text[start-1]) {
		return true // (?<![A-Za-z0-9])
	}
	// (?<=\\[nrt])：字面反斜杠 + n/r/t。
	if start >= 2 && text[start-2] == '\\' {
		switch text[start-1] {
		case 'n', 'r', 't':
			return true
		}
	}
	// (?<=\\u[0-9A-F]{4})：字面反斜杠 + u + 4 位十六进制。
	if start >= 6 && text[start-6] == '\\' && text[start-5] == 'u' && allHex(text[start-4:start]) {
		return true
	}
	// (?<=%[0-9A-F]{2})。
	if start >= 3 && text[start-3] == '%' && allHex(text[start-2:start]) {
		return true
	}
	// (?<=%25[0-9A-F]{2})。
	if start >= 5 && text[start-5] == '%' && text[start-4] == '2' && text[start-3] == '5' && allHex(text[start-2:start]) {
		return true
	}
	return false
}

// isCredentialChar 判断是否属于上游的 [A-Za-z0-9_\-]。
func isCredentialChar(c byte) bool {
	return isCredentialWordChar(c) || c == '-'
}

// isCredentialWordChar 判断是否属于 [A-Za-z0-9_]。
func isCredentialWordChar(c byte) bool {
	return isASCIIAlnum(c) || c == '_'
}

// isASCIIAlnum 判断 ASCII 字母或数字。
func isASCIIAlnum(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// isASCIIDigit 判断 ASCII 数字。
func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }

// isHexOrColon 判断是否属于 IPv6 边界断言里的 [0-9a-fA-F:]。
func isHexOrColon(c byte) bool { return isHex(c) || c == ':' }

// isHex 判断 ASCII 十六进制字符（大小写均可）。
func isHex(c byte) bool {
	return isASCIIDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// allHex 判断 s 是否全部为十六进制字符。
func allHex(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isHex(s[i]) {
			return false
		}
	}
	return true
}

// allAlnum 判断 s 是否全部为 ASCII 字母或数字。
func allAlnum(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isASCIIAlnum(s[i]) {
			return false
		}
	}
	return true
}

// equalFoldASCII 做 ASCII 大小写无关比较：上游正则整体按 re.IGNORECASE 编译。
func equalFoldASCII(s, want string) bool {
	if len(s) != len(want) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if lowerASCIICase(s[i]) != lowerASCIICase(want[i]) {
			return false
		}
	}
	return true
}

// lowerASCIICase 把 ASCII 大写字母转成小写，其余字节原样返回。
func lowerASCIICase(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}
