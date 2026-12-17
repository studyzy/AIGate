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

// Package keyword 实现 keyword 护栏：本地关键词、自定义正则与预置模式引用，
// 规则级动作支持 block / mask / log（设计 §内置护栏规格 1）。
//
// 边界：
//   - 只做本地匹配，不发起任何远程调用；配置非法属配置错误，运行期一律作为
//     护栏失败上报（keyword 的 failure_mode 只允许 fail_closed，见设计 §失败策略优先级）；
//   - 实现并发安全：Kind 实例被多请求共享，规则集在首次 Evaluate 时编译并按配置
//     指纹缓存（见 compiledCache）。缓存只做「同一份配置不必每次重编译」，
//     编译结果本身之后只读；
//   - categories 引用 preset 的分类数据集：按上游全局档位顺序
//     （conditional → phrase → always_block → keywords）扫描，动作取引用处；
//     分类匹配不返回 Span，故只支持 block / log，绝不伪造 MaskedTexts；
//   - 规则级动作、预置自带动作优先、`{pattern_name}` 占位符、
//     最长匹配优先与去重叠；`log` 是本仓库扩展（预置数据只有 BLOCK/MASK）。
package keyword

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"aigate/internal/guardrail"
	"aigate/internal/guardrail/preset"
	"aigate/internal/piimask"
	"aigate/internal/tokenvault"
)

// 配置约束（设计 §内置护栏规格 1）。
const (
	// maxRules 是 words 与 patterns 的合计条数上限。
	maxRules = 500
	// maxCategories 是分类引用条数上限：嵌入数据集共 60 个分类文件，留少量余量。
	// 分类数无上限时每多一份分类就成倍放大本地扫描成本，配合 ScanCategories 的
	// 周期性 ctx 检查把纯 CPU 扫描的预算钉住。
	maxCategories = 64
	// maxRegexRunes 是单条自定义正则的长度上限（按字符计）。预置库最长 1121 字符，
	// 2048 留出余量；原先的 1024 会误杀 race_ethnicity_national_origin。
	maxRegexRunes = 2048
	// defaultMaskTag 是 mask_tag 缺省值。设计未规定默认值，这里取最直白的中性标记。
	defaultMaskTag = "[REDACTED]"
	// keywordPlaceholder 是 words 命中时 {pattern_name} 的代入值。
	// words 没有模式名，而把关键词原文代入会把要脱敏的内容写回输出（如 "sk-live-"
	// 变成 "[sk-live-_REDACTED]"），因此沿用 KEYWORD 占位符的语义
	// 用固定词 KEYWORD。
	keywordPlaceholder = "KEYWORD"
	// patternNamePlaceholder 是 mask_tag 里唯一支持的占位符。
	patternNamePlaceholder = "{pattern_name}"
)

// 规则级动作取值（设计 §动作优先级：keyword 的动作来自每条规则）。
//
// tokenize 是规则级动作但不是 guardrail.Action 枚举值：它对外仍返回 ActionMask，
// 只在内部标记「该组命中走可逆令牌化」。绝不能新增 guardrail.ActionTokenize——
// normalizeVerdict 会把未知动作判成 invalid_verdict → 硬失败 503。
const (
	ruleActionBlock    = "block"
	ruleActionMask     = "mask"
	ruleActionLog      = "log"
	ruleActionTokenize = "tokenize"
)

// failureModeFailClosed 是 keyword 唯一接受的失败策略。
const failureModeFailClosed = "fail_closed"

// tokenize TTL 默认值与取值范围（护栏配置可覆盖）。
const (
	defaultTokenizeSessionTTL = 30 * time.Minute
	minTokenizeSessionTTL     = time.Minute
	maxTokenizeSessionTTL     = 24 * time.Hour
	defaultTokenizeRequestTTL = 5 * time.Minute
	minTokenizeRequestTTL     = time.Minute
	maxTokenizeRequestTTL     = time.Hour
)

func init() {
	guardrail.Register("keyword", func(deps *guardrail.Deps) guardrail.Kind {
		if deps == nil {
			return &kind{}
		}
		return &kind{vault: deps.TokenVault}
	})
}

// kind 是 keyword 护栏实现。
//
// 唯一的状态是编译缓存：同一份配置在请求路径上会被反复 Evaluate，500 条规则全量
// 重编译约 3.5ms/次，属于可避免的开销。缓存只保留「上一次成功编译的配置 + 规则集」，
// 用 atomic.Pointer 无锁读；未命中（配置变更或首次加载）就重新编译并回填。
type kind struct {
	cache atomic.Pointer[cachedRuleset]
	// cacheMu 串行化缓存写入（读侧无锁）。
	cacheMu sync.Mutex
	// vault 是可逆令牌化的映射存储；nil 表示禁用（tokenize 规则降级为不可逆 mask）。
	vault tokenvault.Store
}

// HasTokenize 实现 guardrail.tokenizeCapable：配置里存在 tokenize 规则即真。
// 快照加载期调用一次，结果缓存在 snapshotEntry.producesTokens 上。
func (k *kind) HasTokenize(cfg json.RawMessage) bool {
	rs, err := k.rulesetFor(cfg)
	if err != nil {
		return false
	}
	for _, r := range rs.rules {
		if r.tokenize {
			return true
		}
	}
	return false
}

// cachedRuleset 是一份已编译配置及其指纹（原始配置字节）。
type cachedRuleset struct {
	raw json.RawMessage
	rs  *ruleset
}

// rulesetFor 返回配置对应的规则集：优先取缓存，未命中时编译并回填。
//
// 并发安全：读侧无锁；写侧用 sync.Mutex 串行化，避免同一份配置在冷启动时被多个
// goroutine 各自编译后互相覆盖。编译结果构造完成后只读，因此每次 Evaluate 共享
// 同一 ruleset 是安全的。
func (k *kind) rulesetFor(cfg json.RawMessage) (*ruleset, error) {
	if cached := k.cache.Load(); cached != nil && bytes.Equal(cached.raw, cfg) {
		return cached.rs, nil
	}
	rs, err := parseConfig(cfg)
	if err != nil {
		return nil, err
	}
	k.cacheMu.Lock()
	k.cache.Store(&cachedRuleset{raw: cfg, rs: rs})
	k.cacheMu.Unlock()
	return rs, nil
}

var _ guardrail.Kind = (*kind)(nil)

// Name 见 guardrail.Kind。
func (*kind) Name() string { return "keyword" }

// SupportsMask 恒为 true：mask 规则会让本类型返回 ActionMask。
func (*kind) SupportsMask() bool { return true }

// Validate 校验配置。未知字段必须拒绝（DisallowUnknownFields），因此配置里的
// 每个合法键都要在 config 结构里显式声明。
func (*kind) Validate(cfg json.RawMessage) error {
	_, err := parseConfig(cfg)
	return err
}

// Evaluate 扫描全部文本并按规则动作给出裁决。
//
// 动作优先级与规则语义：
//   - block：任一 block 规则命中即返回 ActionBlock（不参与重叠消解，安全侧优先）；
//   - mask：命中区间按「最长匹配优先」消解重叠后逐个替换为 mask_tag，MaskedTexts
//     与输入 Texts 严格等长（未命中的文本原样保留）；
//   - log：命中返回 ActionFlag；
//   - 未命中返回 ActionAllow。mask 优先于 flag，block 优先于两者。
func (k *kind) Evaluate(ctx context.Context, in *guardrail.EvalInput, cfg json.RawMessage) (*guardrail.Verdict, error) {
	if in == nil {
		return nil, fmt.Errorf("%w: keyword guardrail requires an eval input", guardrail.ErrInvalidConfig)
	}
	rs, err := k.rulesetFor(cfg)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// 全部非 block 命中；block 命中在扫描中即时返回。
	// 分类命中没有 Span，只进 flaggedCategories（block/log），不进 hits（mask/flag 区间）。
	var hits []hit
	var flaggedCategories []categoryFlag
	for i, text := range in.Texts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		categoryHits, err := preset.ScanCategories(ctx, rs.categories, text)
		if err != nil {
			return nil, err
		}
		for _, ch := range categoryHits {
			if ch.Index < 0 || ch.Index >= len(rs.categoryActions) {
				return nil, fmt.Errorf("%w: keyword category hit has an invalid index", guardrail.ErrInvalidConfig)
			}
			if rs.categoryActions[ch.Index] == guardrail.ActionBlock {
				return &guardrail.Verdict{
					Action:     guardrail.ActionBlock,
					Reason:     fmt.Sprintf("keyword guardrail blocked content: category %q matched", ch.Category),
					Categories: []string{ch.Category},
					Detail: map[string]any{
						"categories":  []string{ch.Category},
						"severity":    ch.Severity,
						"match_count": 1,
					},
				}, nil
			}
			flaggedCategories = append(flaggedCategories, categoryFlag{name: ch.Category})
		}
		for _, rule := range rs.rules {
			// 一条规则对 1 MiB 文本的 FindAll 也可能是毫秒级，逐条检查 ctx，
			// 让引擎的 WithTimeout 能打断 500 条规则的整段纯 CPU 扫描。
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			for _, span := range rule.findAll(text) {
				// 零宽命中（如正则 "a*" 在任意位置的空匹配）没有匹配到任何内容：
				// 既不能算命中（否则一条笔误的正则会让所有请求都被 block），
				// 也没有可替换区间。必须在动作判定之前排除。
				if span.End <= span.Start {
					continue
				}
				h := hit{textIndex: i, span: span, action: rule.action, rule: rule}
				// 每个命中一发现就登记日志掩码：block 会提前 return，若只在返回前记当前
				// span，此前的命中与其它规则的命中都不会进 Recorder。
				recordPIISpan(ctx, text, span)
				if h.action == guardrail.ActionBlock {
					return &guardrail.Verdict{
						Action: guardrail.ActionBlock,
						Reason: fmt.Sprintf("keyword guardrail blocked content: rule %q matched", rule.name),
						Detail: map[string]any{
							"rule":        rule.name,
							"match_count": 1,
						},
					}, nil
				}
				hits = append(hits, h)
			}
		}
	}
	if len(hits) == 0 && len(flaggedCategories) == 0 {
		return &guardrail.Verdict{Action: guardrail.ActionAllow}, nil
	}

	maskGroups, flagged := resolveHits(hits)

	// 日志掩码：把全部带 span 的命中原文（mask / log / tokenize）交给边缘中间件的 Recorder。
	recordPIITexts(ctx, in.Texts, maskGroups, flagged)

	if len(maskGroups) > 0 {
		masked, tokenized, degraded := k.maskOrTokenize(ctx, rs, in, maskGroups)
		detail := withCategoryDetail(hitDetail(maskGroups, flagged), flaggedCategories)
		if tokenized > 0 {
			detail["tokenize_count"] = tokenized
		}
		if degraded > 0 {
			detail["tokenize_degraded"] = degraded
		}
		return &guardrail.Verdict{
			Action:         guardrail.ActionMask,
			Reason:         fmt.Sprintf("keyword guardrail masked %d match(es)", len(maskGroups)),
			MaskedTexts:    masked,
			Detail:         detail,
			ProducedTokens: tokenized,
		}, nil
	}
	return &guardrail.Verdict{
		Action: guardrail.ActionFlag,
		Reason: fmt.Sprintf("keyword guardrail flagged %d match(es)", len(flagged)+len(flaggedCategories)),
		Detail: withCategoryDetail(hitDetail(nil, flagged), flaggedCategories),
	}, nil
}

// categoryFlag 是一次分类 log 命中的分类名，不含命中词原文。
type categoryFlag struct{ name string }

// withCategoryDetail 把分类命中并入 detail：只加分类名，绝不加命中词
// （设计 §可观测性与事件：detail 只存规则名、分类、分数、耗时、错误类型）。
func withCategoryDetail(detail map[string]any, flags []categoryFlag) map[string]any {
	if len(flags) == 0 {
		return detail
	}
	names := make([]string, 0, len(flags))
	for _, f := range flags {
		names = append(names, f.name)
	}
	sort.Strings(names)
	unique := names[:0]
	for i, name := range names {
		if i > 0 && names[i-1] == name {
			continue
		}
		unique = append(unique, name)
	}
	detail["categories"] = unique
	if count, ok := detail["match_count"].(int); ok {
		detail["match_count"] = count + len(flags)
	}
	return detail
}

// config 是 keyword 的配置形状（设计 §内置护栏规格 1）。
type config struct {
	CaseSensitive bool            `json:"case_sensitive"`
	MaskTag       string          `json:"mask_tag"`
	Words         []wordConfig    `json:"words"`
	Patterns      []patternConfig `json:"patterns"`
	// Categories 是「模板带来的扩展」：逐项反序列化成 preset.CategoryConfig 后
	// 交给 preset.LoadCategories 编译。用 RawMessage 暂存是为了对每项单独做
	// DisallowUnknownFields，与本类型的严格校验口径一致。
	Categories []json.RawMessage `json:"categories"`
	// FailureMode 只接受 fail_closed：keyword 是本地匹配，没有可失败的外部依赖，
	// 传 fail_open 说明调用方误解了该类型（设计 §失败策略优先级）。
	FailureMode string `json:"failure_mode"`
	// Tokenize 是可逆令牌化的 TTL 配置块（可选）；未声明时用默认 TTL。
	Tokenize *tokenizeConfig `json:"tokenize"`
}

// tokenizeConfig 是 `tokenize` 配置块。
type tokenizeConfig struct {
	SessionTTL string `json:"session_ttl"`
	RequestTTL string `json:"request_ttl"`
}

// wordConfig 是一条关键词规则。
type wordConfig struct {
	Value       string `json:"value"`
	Action      string `json:"action"`
	Description string `json:"description"`
}

// patternConfig 是一条模式规则：regex 与 preset 二选一。
type patternConfig struct {
	Name   string `json:"name"`
	Regex  string `json:"regex"`
	Preset string `json:"preset"`
	Action string `json:"action"`
}

// rule 是一条编译好的规则。re 与 matcher 恰好一个非空。
type rule struct {
	action guardrail.Action
	// name 用于审计细节（detail），不含原文。
	name string
	// placeholder 是 {pattern_name} 的代入值：模式规则用模式名，关键词规则用 KEYWORD。
	// 代入前统一转大写（对 span.pattern_name 调 .upper() 的等价处理），
	// 因此 "[{pattern_name}_REDACTED]" 对 us_ssn 产出 "[US_SSN_REDACTED]"。
	placeholder string
	re          *regexp.Regexp
	matcher     preset.Matcher
	// tokenize 标记该规则命中走可逆令牌化（对外动作仍是 ActionMask）。
	tokenize bool
}

// findAll 返回该规则在一段文本里的全部命中区间（UTF-8 字节偏移）。
func (r rule) findAll(text string) []preset.Span {
	if r.matcher != nil {
		return r.matcher.FindAll(text)
	}
	indexes := r.re.FindAllStringIndex(text, -1)
	spans := make([]preset.Span, len(indexes))
	for i, idx := range indexes {
		spans[i] = preset.Span{Start: idx[0], End: idx[1]}
	}
	return spans
}

// ruleset 是一份编译后的配置；由 rulesetFor 的单槽缓存按原始配置字节复用，
// 分类数据集的正则与 exceptions 只在缓存未命中时编译一次。
type ruleset struct {
	maskTag         string
	rules           []rule
	categories      []preset.Category
	categoryActions []guardrail.Action
	// sessionTTL / requestTTL 是 tokenize 的滑动窗口 TTL（护栏级配置可覆盖）。
	sessionTTL time.Duration
	requestTTL time.Duration
}

// parseConfig 反序列化并编译配置；Validate 与 Evaluate 共用同一条路径，
// 保证「能保存的配置」与「运行时会执行的配置」一致。
func parseConfig(raw json.RawMessage) (*ruleset, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("%w: keyword config is empty", guardrail.ErrInvalidConfig)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var cfg config
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("%w: invalid keyword config: %v", guardrail.ErrInvalidConfig, err)
	}
	// 尾部多余的值同样是配置错误，不能被静默忽略。
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: invalid keyword config: unexpected trailing data", guardrail.ErrInvalidConfig)
	}

	if cfg.FailureMode != "" && cfg.FailureMode != failureModeFailClosed {
		return nil, fmt.Errorf("%w: keyword only supports failure_mode %q, got %q",
			guardrail.ErrInvalidConfig, failureModeFailClosed, cfg.FailureMode)
	}

	total := len(cfg.Words) + len(cfg.Patterns)
	if total > maxRules {
		return nil, fmt.Errorf("%w: keyword config has %d rules, limit is %d",
			guardrail.ErrInvalidConfig, total, maxRules)
	}
	categories, categoryActions, err := compileCategories(cfg.Categories)
	if err != nil {
		return nil, err
	}
	if total == 0 && len(categories) == 0 {
		return nil, fmt.Errorf("%w: keyword config needs at least one of words, patterns or enabled categories",
			guardrail.ErrInvalidConfig)
	}

	rs := &ruleset{
		maskTag:    cfg.MaskTag,
		sessionTTL: defaultTokenizeSessionTTL,
		requestTTL: defaultTokenizeRequestTTL,
	}
	if rs.maskTag == "" {
		rs.maskTag = defaultMaskTag
	}
	if cfg.Tokenize != nil {
		if v := strings.TrimSpace(cfg.Tokenize.SessionTTL); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil || d < minTokenizeSessionTTL || d > maxTokenizeSessionTTL {
				return nil, fmt.Errorf("%w: tokenize.session_ttl %q is invalid (range %s..%s)",
					guardrail.ErrInvalidConfig, v, minTokenizeSessionTTL, maxTokenizeSessionTTL)
			}
			rs.sessionTTL = d
		}
		if v := strings.TrimSpace(cfg.Tokenize.RequestTTL); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil || d < minTokenizeRequestTTL || d > maxTokenizeRequestTTL {
				return nil, fmt.Errorf("%w: tokenize.request_ttl %q is invalid (range %s..%s)",
					guardrail.ErrInvalidConfig, v, minTokenizeRequestTTL, maxTokenizeRequestTTL)
			}
			rs.requestTTL = d
		}
	}
	rs.categories, rs.categoryActions = categories, categoryActions
	rs.rules = make([]rule, 0, total)

	for i := range cfg.Words {
		w := cfg.Words[i]
		// 空白串同样是「空值」：一个纯空格的关键词会命中几乎所有多词文本。
		if strings.TrimSpace(w.Value) == "" {
			return nil, fmt.Errorf("%w: words[%d].value is empty", guardrail.ErrInvalidConfig, i)
		}
		// 模板的 12 处 blocked_words 占位符由实例化期替换；未替换的 {{...}}
		// 不能编译成字面关键词（与分类词表共用 preset 的判定）。
		if preset.IsPlaceholderWord(w.Value) {
			continue
		}
		action, tokenize, err := parseRuleAction(w.Action)
		if err != nil {
			return nil, fmt.Errorf("%w: words[%d]: %v", guardrail.ErrInvalidConfig, i, err)
		}
		// 关键词按字面子串匹配：
		// 转义元字符后编译；不区分大小写时用 (?i) 而不是先 ToLower 文本，
		// 因为 ToLower 会改变部分 Unicode 字符的字节长度，导致偏移错位。
		expr := regexp.QuoteMeta(w.Value)
		if !cfg.CaseSensitive {
			expr = "(?i)" + expr
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, fmt.Errorf("%w: words[%d]: invalid value: %v", guardrail.ErrInvalidConfig, i, err)
		}
		rs.rules = append(rs.rules, rule{
			action:   action,
			tokenize: tokenize,
			// 规则名用下标而不是关键词原文：Detail 会写进 guardrail_runs 与 webhook，
			// 把关键词原文当规则名等于把要脱敏的内容写进审计链路（设计 §安全要求 3）。
			name:        fmt.Sprintf("words[%d]", i),
			placeholder: keywordPlaceholder,
			re:          re,
		})
	}

	for i := range cfg.Patterns {
		p := cfg.Patterns[i]
		action, tokenize, err := parseRuleAction(p.Action)
		if err != nil {
			return nil, fmt.Errorf("%w: patterns[%d]: %v", guardrail.ErrInvalidConfig, i, err)
		}
		hasRegex, hasPreset := p.Regex != "", p.Preset != ""
		switch {
		case hasRegex && hasPreset:
			return nil, fmt.Errorf("%w: patterns[%d]: regex and preset are mutually exclusive",
				guardrail.ErrInvalidConfig, i)
		case !hasRegex && !hasPreset:
			return nil, fmt.Errorf("%w: patterns[%d]: one of regex or preset is required",
				guardrail.ErrInvalidConfig, i)
		case hasRegex:
			// name 是脱敏标记与审计里的规则名，空白串无法定位也无法阅读。
			if strings.TrimSpace(p.Name) == "" {
				return nil, fmt.Errorf("%w: patterns[%d].name is empty", guardrail.ErrInvalidConfig, i)
			}
			if n := utf8.RuneCountInString(p.Regex); n > maxRegexRunes {
				return nil, fmt.Errorf("%w: patterns[%d]: regex is %d characters, limit is %d",
					guardrail.ErrInvalidConfig, i, n, maxRegexRunes)
			}
			// 自定义正则按原样编译，不隐式加 (?i)：case_sensitive 只影响 words。
			re, err := regexp.Compile(p.Regex)
			if err != nil {
				return nil, fmt.Errorf("%w: patterns[%d]: invalid regex: %v", guardrail.ErrInvalidConfig, i, err)
			}
			rs.rules = append(rs.rules, rule{
				action:      action,
				tokenize:    tokenize,
				name:        p.Name,
				placeholder: p.Name,
				re:          re,
			})
		default:
			// preset 引用没有独立模式名：脱敏标记与审计都用预置名，与设计
			// §内置护栏规格 0 的「按名字引用预置库」一致。
			if p.Name != "" {
				return nil, fmt.Errorf("%w: patterns[%d]: name is not allowed together with preset",
					guardrail.ErrInvalidConfig, i)
			}
			matcher, ok := preset.Lookup(p.Preset)
			if !ok {
				return nil, fmt.Errorf("%w: patterns[%d]: unknown preset %q",
					guardrail.ErrInvalidConfig, i, p.Preset)
			}
			// 预置自带动作优先于引用处写的动作（设计 §内置护栏规格 0：
			// 模式级动作在加载期定死，避免「配了 mask 实际按 block 执行」）。
			if builtin := matcher.DefaultAction(); builtin != "" {
				action, _, err = parseRuleAction(strings.ToLower(builtin))
				if err != nil {
					return nil, fmt.Errorf("%w: patterns[%d]: preset %q has an unsupported built-in action %q",
						guardrail.ErrInvalidConfig, i, p.Preset, builtin)
				}
				// 预置自带动作优先于引用处配置：自带动作不是 tokenize，标记位同步清掉。
				tokenize = false
			}
			rs.rules = append(rs.rules, rule{
				action:      action,
				tokenize:    tokenize,
				name:        p.Preset,
				placeholder: p.Preset,
				matcher:     matcher,
			})
		}
	}
	return rs, nil
}

// compileCategories 反序列化并编译 categories 引用，返回与分类切片一一对应的动作。
// 分类匹配不返回 Span，因此 mask 不可表达：显式拒绝，绝不降级成 block 或伪造改写。
func compileCategories(raw []json.RawMessage) ([]preset.Category, []guardrail.Action, error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	if len(raw) > maxCategories {
		return nil, nil, fmt.Errorf("%w: keyword config has %d categories, limit is %d",
			guardrail.ErrInvalidConfig, len(raw), maxCategories)
	}
	configs := make([]preset.CategoryConfig, 0, len(raw))
	for i, item := range raw {
		dec := json.NewDecoder(bytes.NewReader(item))
		dec.DisallowUnknownFields()
		var c preset.CategoryConfig
		if err := dec.Decode(&c); err != nil {
			return nil, nil, fmt.Errorf("%w: categories[%d]: %v", guardrail.ErrInvalidConfig, i, err)
		}
		configs = append(configs, c)
	}
	cats, err := preset.LoadCategories(configs)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: categories: %v", guardrail.ErrInvalidConfig, err)
	}
	actions := make([]guardrail.Action, len(cats))
	for i, cat := range cats {
		switch cat.DefaultAction {
		case ruleActionBlock:
			actions[i] = guardrail.ActionBlock
		case ruleActionLog:
			actions[i] = guardrail.ActionFlag
		default:
			return nil, nil, fmt.Errorf(
				"%w: categories[%d]: action %q cannot be applied to category matches (no span, use block or log)",
				guardrail.ErrInvalidConfig, i, cat.DefaultAction)
		}
	}
	return cats, actions, nil
}

// parseRuleAction 把配置里的规则级动作折成契约层的 Action 与 tokenize 标记。
//
// 只接受 block / mask / log / tokenize：allow 不是规则动作（未命中即 allow），
// error 只能由引擎按失败策略产生。tokenize 对外仍是 ActionMask，只有第二个返回值
// 标记它走可逆令牌化——绝不能新增 guardrail.ActionTokenize（会判成 invalid_verdict）。
func parseRuleAction(s string) (guardrail.Action, bool, error) {
	switch s {
	case ruleActionBlock:
		return guardrail.ActionBlock, false, nil
	case ruleActionMask:
		return guardrail.ActionMask, false, nil
	case ruleActionLog:
		return guardrail.ActionFlag, false, nil
	case ruleActionTokenize:
		return guardrail.ActionMask, true, nil
	default:
		return "", false, fmt.Errorf("action %q is not one of block, mask, log, tokenize", s)
	}
}

// hit 是一次规则命中。
type hit struct {
	textIndex int
	span      preset.Span
	action    guardrail.Action
	rule      rule
}

// resolveHits 把原始命中折成两组：mask 组按「重叠即合并」得到互不重叠的替换区间，
// flag 组只保留未被 mask 区间覆盖的部分。
//
// 设计 §内置护栏规格 1 同时要求两件事，这里一次满足：
//   - 最长匹配优先：合并组内的区间有重叠时，代表规则取组内最长的命中，
//     mask_tag 里的 {pattern_name} 用它代入，短词不会覆盖长词；
//   - 合并去重叠：重叠的 mask 区间先取并集再替换，保证每个合并组只产生一个
//     脱敏标记，替换后的文本长度与结构可预期（也避免两个标记互相嵌套）。
//
// log 命中不参与改写：它与 mask 区间重叠时直接丢弃（该区域已被脱敏），
// 绝不反过来压制 mask——否则更长的 log 命中会让本该脱敏的内容原样外发。
func resolveHits(hits []hit) (maskGroups []maskGroup, flagged []hit) {
	var maskHits []hit
	for _, h := range hits {
		if h.action == guardrail.ActionMask {
			maskHits = append(maskHits, h)
			continue
		}
		flagged = append(flagged, h)
	}

	// 按文本、起点排序，便于线性扫描合并（起点相同则长的在前，保证代表规则正确）。
	sort.SliceStable(maskHits, func(i, j int) bool {
		if maskHits[i].textIndex != maskHits[j].textIndex {
			return maskHits[i].textIndex < maskHits[j].textIndex
		}
		if maskHits[i].span.Start != maskHits[j].span.Start {
			return maskHits[i].span.Start < maskHits[j].span.Start
		}
		return maskHits[i].span.End > maskHits[j].span.End
	})

	for _, h := range maskHits {
		if n := len(maskGroups); n > 0 {
			last := &maskGroups[n-1]
			// 相邻（last.End == h.Start）也算需要分开：两个独立命中贴在一起时
			// 分别标记更贴近原文结构，且不会把中间的空隙吞并。
			if last.textIndex == h.textIndex && h.span.Start < last.span.End {
				if h.span.End > last.span.End {
					last.span.End = h.span.End
				}
				// 代表规则取组内最长命中；长度相同保留先到的（起点更早）。
				if l := h.span.End - h.span.Start; l > last.repLength {
					last.rule = h.rule
					last.repLength = l
				}
				continue
			}
		}
		maskGroups = append(maskGroups, maskGroup{
			textIndex: h.textIndex,
			span:      h.span,
			rule:      h.rule,
			repLength: h.span.End - h.span.Start,
		})
	}

	// flag 命中与任一 mask 组重叠时丢弃：那块内容即将被脱敏，flag 已无对象。
	keptFlags := flagged[:0]
	for _, f := range flagged {
		covered := false
		for _, g := range maskGroups {
			if g.textIndex == f.textIndex && f.span.Start < g.span.End && g.span.Start < f.span.End {
				covered = true
				break
			}
		}
		if !covered {
			keptFlags = append(keptFlags, f)
		}
	}
	sort.SliceStable(keptFlags, func(i, j int) bool {
		if keptFlags[i].textIndex != keptFlags[j].textIndex {
			return keptFlags[i].textIndex < keptFlags[j].textIndex
		}
		return keptFlags[i].span.Start < keptFlags[j].span.Start
	})
	return maskGroups, keptFlags
}

// maskGroup 是一组重叠 mask 命中合并后的替换区间。
type maskGroup struct {
	textIndex int
	span      preset.Span
	// rule 是组内最长命中的规则，决定 {pattern_name} 的代入值。
	rule      rule
	repLength int
}

// maskTexts 生成与 texts 严格等长的脱敏结果。
//
// 去重叠已在 resolveHits 完成，这里按文本逐段重建：区间按 UTF-8 字节偏移切片，
// 不能按 rune 计数，否则非 ASCII 文本会错位。mask_tag 里的 {pattern_name}
// 按命中规则代入，其余部分按字面量保留。
func (rs *ruleset) maskTexts(texts []string, groups []maskGroup) []string {
	masked := make([]string, len(texts))
	copy(masked, texts)

	byText := make(map[int][]maskGroup, len(groups))
	for _, g := range groups {
		byText[g.textIndex] = append(byText[g.textIndex], g)
	}
	for idx, textHits := range byText {
		if idx < 0 || idx >= len(texts) {
			continue
		}
		masked[idx] = applyMask(texts[idx], textHits, rs.maskTag)
	}
	return masked
}

// applyMask 按已排序、互不重叠的合并区间替换一段文本。
func applyMask(text string, hits []maskGroup, maskTag string) string {
	var b strings.Builder
	b.Grow(len(text))
	prev := 0
	for _, h := range hits {
		// 越界或倒序区间属实现缺陷：跳过该区间而不是切出乱码（Evaluate 前已保证
		// 区间来自 RE2/preset，二者都给出合法字节偏移）。
		if h.span.Start < prev || h.span.End > len(text) || h.span.Start >= h.span.End {
			continue
		}
		b.WriteString(text[prev:h.span.Start])
		// 大小写口径：脱敏文本按大写代入
		// redaction_format.format(pattern_name=span.pattern_name.upper())，
		// 即占位符一律代入大写模式名（words 的 KEYWORD 本身已是大写，不受影响）。
		b.WriteString(strings.ReplaceAll(maskTag, patternNamePlaceholder, strings.ToUpper(h.rule.placeholder)))
		prev = h.span.End
	}
	b.WriteString(text[prev:])
	return b.String()
}

// hitDetail 组装写入 guardrail_runs.detail 的结构化细节：只含规则名与计数，
// 绝不含原文或脱敏前的值（设计 §可观测性与事件）。
func hitDetail(groups []maskGroup, flagged []hit) map[string]any {
	names := make([]string, 0, len(groups)+len(flagged))
	for _, g := range groups {
		names = append(names, g.rule.name)
	}
	for _, f := range flagged {
		names = append(names, f.rule.name)
	}
	sort.Strings(names)
	// 去重：同一规则多次命中只记一次名字，计数另给。
	unique := names[:0]
	for i, name := range names {
		if i > 0 && names[i-1] == name {
			continue
		}
		unique = append(unique, name)
	}
	return map[string]any{
		"rules":       unique,
		"match_count": len(groups) + len(flagged),
	}
}

// scopeFor 按请求输入选可逆令牌化的作用域：有 session_id 走会话级，否则单请求级。
func scopeFor(in *guardrail.EvalInput) tokenvault.Scope {
	if strings.TrimSpace(in.SessionID) != "" {
		return tokenvault.Scope{Kind: tokenvault.ScopeSession, OwnerID: in.OwnerID, ID: in.SessionID}
	}
	return tokenvault.Scope{Kind: tokenvault.ScopeRequest, OwnerID: in.OwnerID, ID: in.RequestID}
}

// recordPIISpan 把一段命中原文记进日志掩码收集器（ctx 里没有 Recorder 时是 no-op）。
func recordPIISpan(ctx context.Context, text string, span preset.Span) {
	rec := piimask.RecorderFrom(ctx)
	if rec == nil || span.Start < 0 || span.End > len(text) || span.Start >= span.End {
		return
	}
	rec.Record(text[span.Start:span.End])
}

// recordPIITexts 把全部 mask 组与 flag 命中的原文记进日志掩码收集器。
func recordPIITexts(ctx context.Context, texts []string, groups []maskGroup, flagged []hit) {
	rec := piimask.RecorderFrom(ctx)
	if rec == nil {
		return
	}
	for _, g := range groups {
		if g.textIndex >= 0 && g.textIndex < len(texts) {
			recordPIISpan(ctx, texts[g.textIndex], g.span)
		}
	}
	for _, f := range flagged {
		if f.textIndex >= 0 && f.textIndex < len(texts) {
			recordPIISpan(ctx, texts[f.textIndex], f.span)
		}
	}
}

// maskOrTokenize 按合并组重写文本：tokenize 组优先调 vault.Put 换成令牌，
// 其余（以及 Put 失败 / vault 缺失 / 非 pre_call）落回 mask_tag。
//
// 返回重写后的文本、成功令牌化的组数与降级为 mask 的组数。
func (k *kind) maskOrTokenize(
	ctx context.Context,
	rs *ruleset,
	in *guardrail.EvalInput,
	groups []maskGroup,
) (masked []string, tokenized, degraded int) {
	masked = make([]string, len(in.Texts))
	copy(masked, in.Texts)

	byText := make(map[int][]maskGroup, len(groups))
	for _, g := range groups {
		byText[g.textIndex] = append(byText[g.textIndex], g)
	}

	// 同一次 Evaluate 内按 (type, text) 缓存令牌，避免同一文本重复 Put。
	tokenCache := make(map[string]string, len(groups))
	scope := scopeFor(in)
	ttl := rs.requestTTL
	if scope.Kind == tokenvault.ScopeSession {
		ttl = rs.sessionTTL
	}

	for idx, textHits := range byText {
		if idx < 0 || idx >= len(in.Texts) {
			continue
		}
		text := in.Texts[idx]
		var b strings.Builder
		b.Grow(len(text))
		prev := 0
		for _, g := range textHits {
			if g.span.Start < prev || g.span.End > len(text) || g.span.Start >= g.span.End {
				continue
			}
			b.WriteString(text[prev:g.span.Start])
			orig := text[g.span.Start:g.span.End]
			repl := ""
			if g.rule.tokenize && in.Event == guardrail.EventPreCall && k.vault != nil {
				typ := tokenvault.NormalizeType(g.rule.placeholder)
				key := typ + ":" + orig
				if tok, ok := tokenCache[key]; ok {
					repl = tok
				} else if tok, err := k.vault.Put(ctx, scope, typ, orig, ttl); err == nil {
					tokenCache[key] = tok
					repl = tok
				}
			}
			if repl != "" {
				tokenized++
				b.WriteString(repl)
			} else {
				if g.rule.tokenize && in.Event == guardrail.EventPreCall {
					degraded++
				}
				b.WriteString(strings.ReplaceAll(rs.maskTag, patternNamePlaceholder, strings.ToUpper(g.rule.placeholder)))
			}
			prev = g.span.End
		}
		b.WriteString(text[prev:])
		masked[idx] = b.String()
	}
	return masked, tokenized, degraded
}
