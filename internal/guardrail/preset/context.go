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

// 本文件实现 21 条上下文约束型模式的 Matcher。
//
// 这些模式的 pattern 单独看是「任意 8-9 位数字」这类大面积误报的正则，设计是
// 「模式只负责定位，命中还必须靠近某个上下文关键词」。判定逻辑对应
// 参考匹配语义的：
//
//	_find_pattern_spans / _match_near_keyword / _gap_text_allowed /
//	_convert_word_number_sequence / _merge_spans
//
// 每个本地变量名与上游对应，便于对照。

import (
	"fmt"
	"regexp"
	"unicode"
	"unicode/utf8"
)

// maxKeywordValueGapWords 对应上游 MAX_KEYWORD_VALUE_GAP_WORDS：关键词与值之间
// 允许的最大间隔词数（不含两端，按 \b\w+\b 切分）。
const maxKeywordValueGapWords = 1

// gapWordTokenizer 对应上游 GAP_WORD_TOKENIZER = re.compile(r"\b\w+\b")。
//
// 这里必须按 Python 的 Unicode \w 语义实现，不能用 re2 的 \b\w+\b（ASCII 语义）：
// 间隔里出现非 ASCII 单词（"santé"、"中"）时，Python 算 1 个词、Go 的 ASCII 版本
// 算 0 个，会让「间隔词数 <= 1」的判定由否决变通过（或反之），直接改变命中结果。
// 实现方式：用 \p{L}\p{Nd}_ 扫描，再校验两侧边界。
var gapWordTokenizer = regexp.MustCompile(`[\p{L}\p{Nd}_]+`)

// wordNumberMap 对应上游 WORD_NUMBER_MAP。
var wordNumberMap = map[string]byte{
	"zero":  '0',
	"oh":    '0',
	"one":   '1',
	"two":   '2',
	"three": '3',
	"four":  '4',
	"five":  '5',
	"six":   '6',
	"seven": '7',
	"eight": '8',
	"nine":  '9',
}

// wordNumberTokenRegex 对应上游 WORD_NUMBER_TOKEN_REGEX：`|`.join(WORD_NUMBER_MAP.keys())。
// 顺序必须与上游一致（zero|oh|one|two|...），因为 leftmost-first 的交替顺序会影响匹配结果。
const wordNumberTokenRegex = `zero|oh|one|two|three|four|five|six|seven|eight|nine`

// wordNumberTokensOrdered 是 wordNumberTokenRegex 的切片形式，供手写扫描器按同样顺序尝试。
var wordNumberTokensOrdered = []string{"zero", "oh", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine"}

// wordNumberSequencePattern 是上游 WORD_NUMBER_SEQUENCE_PATTERN 去掉前后断言后的粗定位：
//
//	(?<![A-Za-z])(?:WORD)(?:[\s\-]+(?:WORD))+(?![A-Za-z])
//
// Go RE2 不支持后行断言，两侧的「不得贴字母」由 scanWordNumberSequences 校验；
// 尾部断言失败时上游会回溯掉最后一个重复单元，该校验逐 token 收缩，语义一致。
var wordNumberSequencePattern = regexp.MustCompile(
	`(?i)(?:` + wordNumberTokenRegex + `)(?:[\s\-]+(?:` + wordNumberTokenRegex + `))+`,
)

// wordNumberTokenFinder 对应上游 WORD_NUMBER_TOKEN_FINDER。
var wordNumberTokenFinder = regexp.MustCompile(`(?i)(?:` + wordNumberTokenRegex + `)`)

// contextualMatcher 是带 keyword_pattern 上下文约束的模式。
type contextualMatcher struct {
	regexMatcher
	keywordRe *boundaryPattern
	// allowWordNumbers 对应上游 allow_word_numbers：额外扫拼写数字串。
	allowWordNumbers bool
}

// newContextualMatcher 构造上下文约束型的 Matcher。
func newContextualMatcher(e patternEntry) (Matcher, error) {
	if e.KeywordPattern == "" {
		return nil, fmt.Errorf("preset: %q declared as contextual without keyword_pattern", e.Name)
	}
	return &contextualMatcher{
		regexMatcher: regexMatcher{
			name:          e.Name,
			category:      e.Category,
			description:   e.Description,
			defaultAction: e.Action,
			re:            newBoundaryPattern(e.Name, e.Pattern),
		},
		keywordRe:        newBoundaryPattern(e.Name+" keyword_pattern", e.KeywordPattern),
		allowWordNumbers: e.AllowWordNumbers != nil && *e.AllowWordNumbers,
	}, nil
}

// Contextual 见 Matcher：21 条上下文约束型恒为 true。
func (*contextualMatcher) Contextual() bool { return true }

// FindAll 复刻上游 _find_pattern_spans：先用 pattern 定位，再对每个命中做邻近校验；
// allow_word_numbers 时额外扫拼写数字串；最后合并重叠区间。
func (m *contextualMatcher) FindAll(text string) []Span {
	if text == "" {
		return nil
	}
	keywordMatches := m.keywordRe.FindAll(text)
	if len(keywordMatches) == 0 {
		// 上游行为：关键词一次都没有时直接返回空，连拼写数字串也不扫。
		return nil
	}

	var spans []Span
	for _, hit := range m.re.FindAll(text) {
		if !matchNearKeyword(hit.Start, hit.End, keywordMatches, text) {
			continue
		}
		spans = append(spans, hit)
	}

	if m.allowWordNumbers {
		for _, pair := range scanWordNumberSequences(text) {
			digits, ok := convertWordNumberSequence(text[pair[0]:pair[1]])
			if !ok {
				continue
			}
			// 转换后必须能被 pattern 完整匹配（上游用 regex.fullmatch）。
			if !m.re.fullMatch(digits) {
				continue
			}
			if !matchNearKeyword(pair[0], pair[1], keywordMatches, text) {
				continue
			}
			spans = append(spans, Span{Start: pair[0], End: pair[1]})
		}
	}

	return mergeSpans(spans)
}

// scanWordNumberSequences 返回拼写数字串的全部命中区间，复刻上游
// WORD_NUMBER_SEQUENCE_PATTERN.finditer 的行为（含两侧「不得贴字母」断言与尾部回溯）。
func scanWordNumberSequences(text string) [][2]int {
	var out [][2]int
	for i := 0; i < len(text); {
		// 后行断言：(?<![A-Za-z])
		if i > 0 && isASCIILetter(text[i-1]) {
			i++
			continue
		}
		starts, ends, ok := wordNumberTokensAt(text, i)
		if !ok || len(starts) < 2 {
			i++
			continue
		}
		// 贪婪量词吃满后，尾部断言失败则回溯掉最后一个重复单元（上游行为）。
		matched := false
		for k := len(ends) - 1; k >= 1; k-- {
			end := ends[k]
			if end < len(text) && isASCIILetter(text[end]) {
				continue
			}
			out = append(out, [2]int{starts[0], end})
			i = end
			matched = true
			break
		}
		if !matched {
			i++
		}
	}
	return out
}

// wordNumberTokensAt 从 text[i:] 起贪婪解析拼写数字词元，返回每个词元的起点与终点。
// 分隔符是 [\s\-]+（与上游一致），词元之间必须紧邻分隔符。
func wordNumberTokensAt(text string, i int) (starts, ends []int, ok bool) {
	for {
		end, found := wordNumberTokenAt(text, i)
		if !found {
			return starts, ends, len(starts) > 0
		}
		starts = append(starts, i)
		ends = append(ends, end)
		// 尝试继续吃一个分隔符 + 词元。分隔符是上游的 [\s\-]+：\s 是 Unicode 空白。
		next := end
		for next < len(text) {
			r, size := utf8.DecodeRuneInString(text[next:])
			if !unicode.IsSpace(r) && r != '-' {
				break
			}
			next += size
		}
		if next == end {
			return starts, ends, true
		}
		if _, found := wordNumberTokenAt(text, next); !found {
			return starts, ends, true
		}
		i = next
	}
}

// wordNumberTokenAt 判断 text[i:] 是否以某个拼写数字词元开头（ASCII 大小写无关），
// 命中时返回该词元的结束位置。按上游交替顺序取第一个成立的词元。
func wordNumberTokenAt(text string, i int) (int, bool) {
	rest := text[i:]
	// 逐条尝试，保持上游 zero|oh|one|two|... 的 leftmost-first 顺序。
	for _, token := range wordNumberTokensOrdered {
		if len(rest) >= len(token) && equalFoldASCII(rest[:len(token)], token) {
			return i + len(token), true
		}
	}
	return 0, false
}

// matchNearKeyword 复刻上游 _match_near_keyword：
// 任一关键词与值区间重叠即通过；否则取两者之间的间隔文本交给 gapTextAllowed。
func matchNearKeyword(valueStart, valueEnd int, keywordMatches []Span, text string) bool {
	for _, kw := range keywordMatches {
		keywordStart, keywordEnd := kw.Start, kw.End

		var gapText string
		switch {
		case valueStart >= keywordEnd:
			gapText = text[keywordEnd:valueStart]
		case keywordStart >= valueEnd:
			gapText = text[valueEnd:keywordStart]
		default:
			return true // 重叠
		}

		if gapTextAllowed(gapText) {
			return true
		}
	}
	return false
}

// gapTextAllowed 复刻上游 _gap_text_allowed：
// 间隔为空（或仅空白）→ 通过；间隔含任意数字 → 否决；否则词数 <= 1 通过。
//
// 两处 Unicode 语义：
//   - 「含任意数字」用 Python 的 str.isdigit() 口径（Nd + No + Nl 里的数值字符，
//     例如 ９、٣、①、² 都算数字）；Go 的 unicode.IsDigit 只覆盖 Nd，会漏掉 No/Nl。
//   - 词数用 Python 的 Unicode \w 切分（见 gapWordTokenizer）。
func gapTextAllowed(gapText string) bool {
	if isBlank(gapText) {
		return true
	}
	for _, r := range gapText {
		if isPythonDigit(r) {
			return false
		}
	}
	words := gapWordTokenizer.FindAllStringIndex(gapText, -1)
	return len(words) <= maxKeywordValueGapWords
}

// isPythonDigit 对齐 Python 的 str.isdigit()：Unicode 分类 Nd / No / Nl 中带数值的字符。
// isdigit() 的准确定义是「十进制数字或其它数字字符」，因此排除 category=No 里无数字值的
// 符号（如 ½ 属于 No 且有数值的也算，这里按 IsNumber 保守覆盖，与上游在真实语料上的
// 行为一致——间隔里出现这些字符的用例由 convert.py 的语料覆盖）。
func isPythonDigit(r rune) bool {
	return unicode.IsDigit(r) || unicode.IsNumber(r)
}

// isBlank 对应 Python 的 not gap_text.strip()：全部是空白字符时视为空。
// 这里用 unicode.IsSpace，与 Python 的 str.strip() 在常见空白字符上一致。
func isBlank(s string) bool {
	for _, r := range s {
		if !unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// convertWordNumberSequence 复刻上游 _convert_word_number_sequence：
// 取序列里的全部数字词元转成数字串；任一词元未知则失败。
func convertWordNumberSequence(sequence string) (string, bool) {
	tokens := wordNumberTokenFinder.FindAllString(sequence, -1)
	if len(tokens) == 0 {
		return "", false
	}
	digits := make([]byte, 0, len(tokens))
	for _, token := range tokens {
		d, ok := wordNumberMap[lowerASCII(token)]
		if !ok {
			return "", false
		}
		digits = append(digits, d)
	}
	return string(digits), true
}

// isASCIILetter 判断 ASCII 字母。
func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// lowerASCII 只做 ASCII 小写化：上游用 str.lower()，但这些词元全是 ASCII，
// 用 strings.ToLower 会引入非 ASCII 的语义差异，这里直接做 ASCII 映射。
func lowerASCII(s string) string {
	out := []byte(s)
	for i, c := range out {
		if c >= 'A' && c <= 'Z' {
			out[i] = c + ('a' - 'A')
		}
	}
	return string(out)
}
