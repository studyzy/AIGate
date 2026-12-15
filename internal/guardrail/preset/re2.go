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

// 本文件实现 56 条纯正则模式的 Matcher，并集中处理与 Python re 的两处语义差异。
// 正则在**首次访问**（首次调用 Lookup / Names 触发的 load，见 preset.go 的 sync.Once）
// 时编译并缓存，之后每个请求只做匹配。编译失败或数据形状不满足下方不变式时直接 panic。
//
// 有意不放到包级 init：init 里的 panic 会让「只想 import 这个包」的测试无法单独覆盖
// 坏数据路径。因此调用方（cmd/aigate 装配阶段、Task 22）必须在启动期显式调用
// Lookup/Names，把坏数据在进程启动时暴露出来，而不是等到第一个请求。
//
// 与 Python re 的差异与处理方式：
//
//  1. 大小写：预置数据按大小写不敏感语义编译全部模式与
//     keyword_pattern，因此模式里的 `[A-Z]` 在 Python 下同时匹配小写。这里统一加
//     `(?i)` 前缀；模式内部的 `(?-i:...)` 局部关小写能力 RE2 同样支持。
//
//  2. 单词边界：Python 的 `\b` / `\w` 是 Unicode 语义（é、ô 都算单词字符），
//     Go 的 `\b` 只认 ASCII。若直接编译，会出现两个方向的错误：
//     - 漏报：`carte santé` 里 é 之后的 `\b` 在 Python 成立、Go 不成立；
//     - 误报：`café123456789` 里 é 与 1 之间 Python 不成立、Go 成立。
//
//     处理办法：编译前把模式里的 `\b` 全部去掉（得到 Python 结果的超集），
//     再在扫描期用 Unicode 语义在每个命中的起止位置重放边界判定；结尾边界不成立时
//     按 Python 的回溯语义枚举更短的结尾（见 boundaryPattern.FindAll）。
//
//     该做法的前提是「模式里所有 `\b` 都只出现在最外层分支的首/尾」——这正是这 85 条
//     数据的形状（credit_card 的 8 个与 nl_bsn_contextual keyword 的 2 个都位于交替分支
//     两端）。newBoundaryPattern 在加载期逐分支校验这个不变式，不满足就 panic，
//     因此上游数据变化时不会静默退化。

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode"
	"unicode/utf8"
)

// regexMatcher 是只依赖正则的模式（56 条纯正则 + 上下文型的定位部分复用同一类型）。
type regexMatcher struct {
	name          string
	category      string
	description   string
	defaultAction string
	re            *boundaryPattern
}

// Name 见 Matcher。
func (m *regexMatcher) Name() string { return m.name }

// Category 见 Matcher。
func (m *regexMatcher) Category() string { return m.category }

// DefaultAction 见 Matcher。
func (m *regexMatcher) DefaultAction() string { return m.defaultAction }

// Description 见 Matcher。三类 Matcher 都内嵌本类型，复用同一份数据。
func (m *regexMatcher) Description() string { return m.description }

// Contextual 见 Matcher。纯正则型（含断言型）没有上下文约束。
func (m *regexMatcher) Contextual() bool { return false }

// FindAll 见 Matcher。纯正则型直接返回全部命中；上下文型与断言型在各自的文件里覆写。
func (m *regexMatcher) FindAll(text string) []Span {
	return m.re.FindAll(text)
}

// pythonClassEscapes 把 Python re 的 Unicode 感知类转成 RE2 的等价写法。
//
// Python 的 \d / \w / \s 默认都是 Unicode 语义（\d 匹配任意 Nd，\s 匹配 Unicode
// 空白，\w 匹配字母/数字/下划线），而 Go 的这三者是 ASCII 语义。上游用它们描述
// 真实世界的标识符，直接编译会在非 ASCII 文本上漏报（例如全角数字 ９、
// 不换行空格 \u00a0）——这里在编译期统一替换：
//
//	\d → \p{Nd}
//	\s → \s 的 Unicode 等价类（见 unicodeSpaceClass）
//	\w → [\p{L}\p{Nd}_]
//
// 反义写法（\D / \S / \W）同样处理：RE2 支持对字符类的取反，
// 因此 \D → [^\p{Nd}] 等。
var pythonClassEscapes = map[byte]string{
	'd': `\p{Nd}`,
	'D': `[^\p{Nd}]`,
	's': unicodeSpaceClass,
	'S': `[^` + unicodeSpaceClassInner + `]`,
	'w': unicodeWordClass,
	'W': `[^` + unicodeWordClassInner + `]`,
	'b': `\b`, // 边界在扫描期按 Unicode 语义重放，这里保留占位（随后被剥掉）
}

// unicodeSpaceClassInner 是 Python \s 覆盖的 Unicode 空白字符集合（不含方括号）。
// 取自 Python 的 str.isspace() 语义：Unicode 分类 Zs/Zl/Zp 加上制表、换行、
// 回车、换页、垂直制表与文件分隔符等控制字符。
const unicodeSpaceClassInner = `\t\n\v\f\r \x{1c}-\x{1f}\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`

// unicodeSpaceClass 是带方括号的形式。
const unicodeSpaceClass = `[` + unicodeSpaceClassInner + `]`

// unicodeWordClassInner 是 Python \w 覆盖的字符集合（不含方括号）。
const unicodeWordClassInner = `\p{L}\p{Nd}_`

// unicodeWordClass 是带方括号的形式。
const unicodeWordClass = `[` + unicodeWordClassInner + `]`

// unwrapOuterGroup 剥掉恰好包住整条正则的最外层分组（可重复），例如
// `(?:a|b)` → `a|b`、`((?:a|b))` → `a|b`。只在括号与其配对位置覆盖整串时剥离。
func unwrapOuterGroup(pattern string) string {
	for {
		if len(pattern) < 2 || pattern[0] != '(' {
			return pattern
		}
		end, ok := matchingParen(pattern, 0)
		if !ok || end != len(pattern)-1 {
			return pattern
		}
		// 去掉 "(?:)" 或 "()" 包装；开括号内部若带 (?i) 这类全局标志则不能剥，
		// 这 85 条数据里没有出现，直接保留（保守处理：只有 `(?:` 或 `(` 开头才剥）。
		inner := pattern[1:end]
		switch {
		case strings.HasPrefix(inner, "?:"):
			inner = inner[2:]
		case strings.HasPrefix(inner, "?"):
			// (?i:...) / (?-i:...) 等带标志的分组：把标志提到最外层没有等价写法，
			// 直接不剥（语法树仍由调用方校验）。
			return pattern
		}
		pattern = inner
	}
}

// matchingParen 返回与 pattern[open] 配对的右括号位置（跳过转义与字符类）。
func matchingParen(pattern string, open int) (int, bool) {
	depth := 0
	inClass := false
	for i := open; i < len(pattern); i++ {
		c := pattern[i]
		if c == '\\' && i+1 < len(pattern) {
			i++
			continue
		}
		switch c {
		case '[':
			inClass = true
		case ']':
			inClass = false
		case '(':
			if !inClass {
				depth++
			}
		case ')':
			if !inClass {
				depth--
				if depth == 0 {
					return i, true
				}
			}
		}
	}
	return 0, false
}

// splitTopLevelAlternation 按最外层（不在字符类/转义/分组内）的 `|` 切分正则串。
// 返回的片段仍保留各自的分组结构，用于逐分支编译。
func splitTopLevelAlternation(pattern string) []string {
	var (
		parts   []string
		current strings.Builder
		depth   int
		inClass bool
	)
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		if c == '\\' && i+1 < len(pattern) {
			current.WriteByte(c)
			current.WriteByte(pattern[i+1])
			i++
			continue
		}
		switch c {
		case '[':
			if !inClass {
				inClass = true
			}
		case ']':
			if inClass {
				inClass = false
			}
		case '(':
			if !inClass {
				depth++
			}
		case ')':
			if !inClass && depth > 0 {
				depth--
			}
		case '|':
			if !inClass && depth == 0 {
				parts = append(parts, current.String())
				current.Reset()
				continue
			}
		}
		current.WriteByte(c)
	}
	parts = append(parts, current.String())
	return parts
}

// translatePythonClasses 把一条正则里的 Python 类转义替换成 RE2 的 Unicode 等价写法。
// 必须按字符扫描而不是简单替换：要区分「转义字符」与「字符类内部」，
// 并且字符类内部的 \d / \s 需要去掉外层方括号（否则会破坏类语法）。
func translatePythonClasses(pattern string) string {
	var out strings.Builder
	out.Grow(len(pattern) + 64)
	inClass := false
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		if c == '\\' && i+1 < len(pattern) {
			esc := pattern[i+1]
			repl, ok := pythonClassEscapes[esc]
			if !ok {
				out.WriteByte(c)
				out.WriteByte(esc)
				i++
				continue
			}
			if inClass {
				// 字符类内部要用不含方括号的形式；反义写在类里没有意义，
				// 这 85 条数据里也没有出现，遇到时保持原样交给 RE2 报错。
				switch esc {
				case 'd':
					out.WriteString(`\p{Nd}`)
				case 's':
					out.WriteString(unicodeSpaceClassInner)
				case 'w':
					out.WriteString(unicodeWordClassInner)
				default:
					out.WriteByte(c)
					out.WriteByte(esc)
				}
			} else {
				out.WriteString(repl)
			}
			i++
			continue
		}
		switch c {
		case '[':
			// 处理 []a] 与 [^]a] 这类把 ] 放在首位的写法。
			inClass = true
		case ']':
			if inClass {
				inClass = false
			}
		}
		out.WriteByte(c)
	}
	return out.String()
}

// boundaryBranch 是一条最外层交替分支：去掉 \b 后的正则 + 该分支自己的边界要求。
type boundaryBranch struct {
	// re 是去掉该分支全部 `\b` 并加 (?i) 的等价正则，结果集是 Python 该分支的超集。
	re *regexp.Regexp
	// anchored 是同一正则的整段匹配版本（`\A(?:...)\z`），用于判定某个候选结尾能否被
	// 该分支完整匹配。必须用整段匹配而不是 re.FindStringIndex 的返回值：交替式的靠前
	// 分支可能先匹配成功但更短（au_medicare 的 10 位 vs 11 位），尾边界失败后 Python
	// 会回溯到后面的分支，整段匹配正是这种回溯的结果。
	anchored *regexp.Regexp
	// requireLead / requireTrail 表示该分支在自己的首 / 尾有 `\b`。
	requireLead  bool
	requireTrail bool
}

// boundaryPattern 是一条「边界已剥离、由扫描期重放」的模式，按最外层交替拆成多个分支，
// 分支顺序与 Python 交替式的 leftmost-first 语义一致。
type boundaryPattern struct {
	branches []boundaryBranch
}

// newBoundaryPattern 编译一条 patterns.json 里的正则。
// name 只用于 panic 文案；pattern 必须是原始（未加 (?i)）写法。
func newBoundaryPattern(name, pattern string) *boundaryPattern {
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		// 语法错误交给 regexp.Compile 报（含预置名），这里只做形状校验的跳过。
		stripped := strings.ReplaceAll(translatePythonClasses(pattern), `\b`, "")
		compiled, cerr := regexp.Compile("(?i)" + stripped)
		if cerr != nil {
			panic(fmt.Sprintf("preset: pattern %q: %v", name, cerr))
		}
		anchored, aerr := regexp.Compile(`(?i)\A(?:` + stripped + `)\z`)
		if aerr != nil {
			panic(fmt.Sprintf("preset: pattern %q: %v", name, aerr))
		}
		return &boundaryPattern{branches: []boundaryBranch{{re: compiled, anchored: anchored}}}
	}
	root := parsed.Simplify()
	branchNodes := root.Sub
	if root.Op != syntax.OpAlternate {
		branchNodes = []*syntax.Regexp{root}
	}

	// 按最外层交替切分原始正则串：语法树可以给出结构，但 source 文本必须自己切，
	// 因为 syntax.String() 会把 \p{Nd} 展开成巨大的字面量字符类，丢失可读性与等价性。
	// 先剥掉恰好包住整条正则的那层分组（credit_card 就是 `(?:a|b|c|d)` 的形状）。
	sources := splitTopLevelAlternation(unwrapOuterGroup(pattern))
	if len(sources) != len(branchNodes) {
		panic(fmt.Sprintf("preset: pattern %q 的交替分支数与语法树不一致", name))
	}

	branches := make([]boundaryBranch, 0, len(branchNodes))
	for idx, node := range branchNodes {
		branchSource := sources[idx]
		lead, trail, ok := branchBoundaries(node)
		if !ok {
			panic(fmt.Sprintf("preset: pattern %q 的 \\b 不在分支首/尾，无法用扫描期边界重放等价实现", name))
		}
		source := strings.ReplaceAll(translatePythonClasses(branchSource), `\b`, "")
		compiled, cerr := regexp.Compile("(?i)" + source)
		if cerr != nil {
			panic(fmt.Sprintf("preset: pattern %q: %v", name, cerr))
		}
		anchored, aerr := regexp.Compile(`(?i)\A(?:` + source + `)\z`)
		if aerr != nil {
			panic(fmt.Sprintf("preset: pattern %q: %v", name, aerr))
		}
		branches = append(branches, boundaryBranch{
			re:           compiled,
			anchored:     anchored,
			requireLead:  lead,
			requireTrail: trail,
		})
	}
	return &boundaryPattern{branches: branches}
}

// branchBoundaries 返回一个分支首 / 尾是否有 \b；ok=false 表示存在「不在首 / 尾」的 \b。
// 分支内允许同时出现首 \b 与尾 \b（如 `(?i)\\b\\d{8}\\b`），但 \b 总数不得超过 2。
func branchBoundaries(branch *syntax.Regexp) (lead, trail bool, ok bool) {
	elements := flattenConcat(branch)
	total := 0
	for i, el := range elements {
		count := countWordBoundary(el)
		if count == 0 {
			continue
		}
		atFirst := i == 0 && leadingBoundaryOnly(el)
		atLast := i == len(elements)-1 && trailingBoundaryOnly(el)
		if !atFirst && !atLast {
			return false, false, false
		}
		lead = lead || atFirst
		trail = trail || atLast
		total += count
	}
	if total > 2 {
		return false, false, false
	}
	return lead, trail, true
}

// flattenConcat 把嵌套的 Concat 摊平成一个元素序列（分组不改变拼接语义）。
func flattenConcat(re *syntax.Regexp) []*syntax.Regexp {
	if re.Op == syntax.OpConcat {
		var out []*syntax.Regexp
		for _, sub := range re.Sub {
			out = append(out, flattenConcat(sub)...)
		}
		return out
	}
	return []*syntax.Regexp{re}
}

// countWordBoundary 统计一个语法子树里的 \b 数量。
func countWordBoundary(re *syntax.Regexp) int {
	n := 0
	if re.Op == syntax.OpWordBoundary || re.Op == syntax.OpNoWordBoundary {
		n++
	}
	for _, sub := range re.Sub {
		n += countWordBoundary(sub)
	}
	return n
}

// leadingBoundaryOnly 判断子树是否「以 \b 开头且只有一个 \b」。
func leadingBoundaryOnly(re *syntax.Regexp) bool {
	return countWordBoundary(re) == 1 && startsWithBoundary(re)
}

// trailingBoundaryOnly 判断子树是否「以 \b 结尾且只有一个 \b」。
func trailingBoundaryOnly(re *syntax.Regexp) bool {
	return countWordBoundary(re) == 1 && endsWithBoundary(re)
}

// startsWithBoundary 判断子树的首个可消费操作是否是 \b。
func startsWithBoundary(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpWordBoundary:
		return true
	case syntax.OpConcat:
		return len(re.Sub) > 0 && startsWithBoundary(re.Sub[0])
	case syntax.OpCapture:
		return len(re.Sub) > 0 && startsWithBoundary(re.Sub[0])
	}
	return false
}

// endsWithBoundary 判断子树的最后可消费操作是否是 \b。
func endsWithBoundary(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpWordBoundary:
		return true
	case syntax.OpConcat:
		return len(re.Sub) > 0 && endsWithBoundary(re.Sub[len(re.Sub)-1])
	case syntax.OpCapture:
		return len(re.Sub) > 0 && endsWithBoundary(re.Sub[0])
	}
	return false
}

// FindAll 返回全部命中区间，语义对齐 Python re 的 finditer（Unicode 边界、分支顺序）。
func (b *boundaryPattern) FindAll(text string) []Span {
	if text == "" {
		return nil
	}
	var spans []Span
	pos := 0
	for pos < len(text) {
		start, end, ok := b.findFrom(text, pos)
		if !ok {
			break
		}
		spans = append(spans, Span{Start: start, End: end})
		pos = end
	}
	return spans
}

// findFrom 从 text[pos:] 起找第一个命中。
//
// 顺序严格对齐 Python 的 finditer：先在所有分支里取最左候选起点，再在该起点按分支
// 顺序尝试（交替式 leftmost-first）。对每个分支：
//
//  1. 先取 Go 正则的首个命中结尾 e0——那就是 Python 在该分支里的首个结构选择；
//  2. 若 e0 处的尾边界不成立，Python 会回溯尝试该分支的其它结构选择。这里用
//     「按结尾从长到短枚举 + 完整匹配 + 边界成立」来覆盖这些选择（含比 e0 更长的，
//     例如 au_medicare 的 `\d{4}\s?\d{5}\s?\d{1}|\d{11}` 失败后落到 11 位分支）。
//
// 前缀边界不成立时该起点对整条分支都不成立（\b 是零宽断言），换下一分支。
func (b *boundaryPattern) findFrom(text string, pos int) (start, end int, ok bool) {
	start = -1
	for _, br := range b.branches {
		loc := br.re.FindStringIndex(text[pos:])
		if loc == nil {
			continue
		}
		if candidate := pos + loc[0]; start < 0 || candidate < start {
			start = candidate
		}
	}
	if start < 0 {
		return 0, 0, false
	}

	for _, br := range b.branches {
		loc := br.re.FindStringIndex(text[start:])
		if loc == nil || loc[0] != 0 {
			continue
		}
		if br.requireLead && !wordBoundaryAt(text, start) {
			continue
		}
		firstEnd := start + loc[1]
		if !br.requireTrail || wordBoundaryAt(text, firstEnd) {
			return start, firstEnd, true
		}
		if other, found := b.backtrackEnd(br, text, start); found {
			return start, other, true
		}
	}

	// 该起点无分支成立：后移一个字节继续。
	return b.findFrom(text, start+1)
}

// backtrackEnd 在 [start, runEnd] 内按结尾从长到短找第一个「能完整匹配该分支且
// 尾边界成立」的结尾，模拟 Python 在尾 \b 失败后的后续结构选择。
func (b *boundaryPattern) backtrackEnd(br boundaryBranch, text string, start int) (int, bool) {
	// 回溯窗口：命中值都很短，取 start 之后最多 backtrackWindow 字节，
	// 且不跨过换行（这些模式里的值不会跨行）。
	const backtrackWindow = 256
	runEnd := start
	for runEnd < len(text) && runEnd-start < backtrackWindow && text[runEnd] != '\n' {
		runEnd++
	}
	for candidate := runEnd; candidate > start; candidate-- {
		if !wordBoundaryAt(text, candidate) {
			continue
		}
		if br.anchored.MatchString(text[start:candidate]) {
			return candidate, true
		}
	}
	return 0, false
}

// fullMatch 对应 Python 的 regex.fullmatch：整个字符串必须被一次匹配完整覆盖
// （任一分支、且该分支的边界要求在 digits 上成立——digits 全是 ASCII 数字，边界天然成立）。
func (b *boundaryPattern) fullMatch(s string) bool {
	for _, br := range b.branches {
		if br.anchored.MatchString(s) {
			return true
		}
	}
	return false
}

// wordBoundaryAt 实现 Python re 的 \b（Unicode 语义）：pos 前后「是否为单词字符」必须不同。
func wordBoundaryAt(text string, pos int) bool {
	return isWordRuneBefore(text, pos) != isWordRuneAfter(text, pos)
}

// isWordRuneBefore 判断 text[:pos] 的最后一个 rune 是否属于 \w。
func isWordRuneBefore(text string, pos int) bool {
	if pos <= 0 {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(text[:pos])
	return isWordRune(r)
}

// isWordRuneAfter 判断 text[pos:] 的第一个 rune 是否属于 \w。
func isWordRuneAfter(text string, pos int) bool {
	if pos >= len(text) {
		return false
	}
	r, _ := utf8.DecodeRuneInString(text[pos:])
	return isWordRune(r)
}

// isWordRune 对应 Python 的 \w：Unicode 字母、数字、下划线。
func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// mergeSpans 按起点排序并合并重叠或相接的区间，返回新切片。
// 区间合并按起点排序，`start <= lastEnd` 即合并。
func mergeSpans(spans []Span) []Span {
	if len(spans) == 0 {
		return nil
	}
	sortSpans(spans)
	merged := make([]Span, 0, len(spans))
	merged = append(merged, spans[0])
	for _, sp := range spans[1:] {
		last := &merged[len(merged)-1]
		if sp.Start <= last.End {
			if sp.End > last.End {
				last.End = sp.End
			}
			continue
		}
		merged = append(merged, sp)
	}
	return merged
}

// sortSpans 按 Start 升序排序（插入排序即可：命中数通常很小，且要保持稳定）。
func sortSpans(spans []Span) {
	for i := 1; i < len(spans); i++ {
		for j := i; j > 0 && spans[j].Start < spans[j-1].Start; j-- {
			spans[j], spans[j-1] = spans[j-1], spans[j]
		}
	}
}

// compileRegex 编译一条正则，失败时 panic 并带上预置名，便于定位坏数据。
func compileRegex(name, pattern string) *regexp.Regexp {
	re, err := regexp.Compile(pattern)
	if err != nil {
		panic(fmt.Sprintf("preset: pattern %q: %v", name, err))
	}
	return re
}

// compileCoarseRegex 编译断言型模式的粗定位正则：先做 Python 类转义替换
// （\d / \s / \w 的 Unicode 语义），再按 (?i) 编译——上游对这些正则同样用
// re.IGNORECASE，粗定位必须保留同样的字符类语义才能与上游同源。
func compileCoarseRegex(name, pattern string) *regexp.Regexp {
	return compileRegex(name, "(?i)"+translatePythonClasses(pattern))
}

// newMatcher 按模式定义构造对应的 Matcher：断言型 → 上下文型 → 纯正则型。
func newMatcher(e patternEntry) (Matcher, error) {
	switch {
	case isLookaroundPattern(e.Name):
		return newLookaroundMatcher(e)
	case e.KeywordPattern != "":
		return newContextualMatcher(e)
	default:
		return &regexMatcher{
			name:          e.Name,
			category:      e.Category,
			description:   e.Description,
			defaultAction: e.Action,
			re:            newBoundaryPattern(e.Name, e.Pattern),
		}, nil
	}
}
