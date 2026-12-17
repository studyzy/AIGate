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

package model

import (
	"encoding/json"
	"strings"
	"time"

	"gorm.io/gorm"
)

// AIModelKind 是 ai_model 行的种类：上游模型（up）或下游对外模型服务（down）。
//
// 与协议列 protocol_type 无关系：协议列在 up 行是 openai-completions 等协议值，
// 在 down 行恒为空串（递归解析靠 protocol_type == "" 判定 down 节点）。
type AIModelKind string

const (
	// AIModelKindUp 上游模型：可直接作为转发目标，protocol_type 非空。
	AIModelKindUp AIModelKind = "up"
	// AIModelKindDown 下游模型服务：持有 name_key 与路由策略，protocol_type 为空串。
	AIModelKindDown AIModelKind = "down"
)

// AIModel 单表实体：上游模型与下游模型服务共用一张 ai_model 表，model_type 区分种类。
// 一行要么 up 要么 down（互斥）。
//
// 上游专属列（provider/model_id/model_name/url/credential_id/protocol_type/billing_mode/
// custom_http_headers/quota_day/rpm_limit/tpm_limit/currency/enable_peak_pricing/
// use_upstream_cost/compat_options）在 down 行为零值；下游专属列（name/name_key/
// display_name/description/routing_strategy/routing_strategy_args/auto_key）在 up 行为零值。
type AIModel struct {
	// 公共列。
	ID        uint        `gorm:"primaryKey"`
	ModelType AIModelKind `gorm:"size:8;not null;default:'';index"`
	// Enabled：不带 default 标签，显式 false 必须原样落库（GORM 会跳过带默认值的零值字段）。
	// 上游模型原来的默认值是 true，由写入路径显式赋值。
	Enabled bool `gorm:"not null"`
	// 能力声明（两类都可能有，仅供 /v1/models 展示，不参与任何网关判定）。
	ContextWindow   int    `gorm:"not null;default:0"`
	MaxOutputTokens int    `gorm:"not null;default:0"`
	SupportsImage   bool   `gorm:"not null;default:false"`
	EffortLevels    string `gorm:"size:128;not null;default:''"`

	// 上游专属列。
	Provider  string `gorm:"size:64;not null;default:''"`
	ModelID   string `gorm:"size:191;not null;default:''"` // 透传给上游的原始模型 ID
	ModelName string `gorm:"size:191;not null;default:''"`
	URL       string `gorm:"size:512;not null;default:''"`
	// CredentialID 上游凭据引用；>0 时转发用凭据的首条 header 密钥实时解析。
	// 模型行**不保存**任何密钥：双通道（模型 api_key / 绑定 api_key）已随 BYOK 一并删除。
	CredentialID uint `gorm:"not null;default:0;index"`
	// ProtocolType 是协议列（原 model_type）。
	//
	// 刻意不带 gorm default 标签：GORM 在 INSERT 时会用 default 标签替换零值字段，
	// down 行的空协议值会被写成 openai-completions，递归解析就再也分不出 down 节点。
	// 所以零值必须原样落库；up 行的 openai-completions 默认值由写入路径负责
	// （sql/init.sql 的列默认值仍保留，供裸 SQL 运维写入）。
	// down 行的 protocol_type 恒为空串，up 行非空——这是递归解析的判定依据。
	ProtocolType string `gorm:"column:protocol_type;size:32;not null"`
	BillingMode  string `gorm:"size:32;not null;default:'per_token'"`
	// CustomHTTPHeaders 是 JSON 对象字符串。
	CustomHTTPHeaders string `gorm:"type:text;not null"`
	QuotaDay          int    `gorm:"not null;default:-1"`
	// RPMLimit / TPMLimit 上游模型每分钟请求数 / token 上限；0 = 不限。
	RPMLimit int `gorm:"not null;default:0"`
	TPMLimit int `gorm:"not null;default:0"`
	// Currency 模型计价币种（ISO 4217 三位大写）；空串表示未配置，不参与金额记账。
	Currency string `gorm:"size:3;not null;default:''"`
	// EnablePeakPricing 是否启用峰谷定价；关闭时仅使用基础价与 period='' 的通配费率行。
	EnablePeakPricing bool `gorm:"not null;default:false"`
	// UseUpstreamCost 是否优先采信上游自报的 usage.cost（>0 时直接采信，不再自算）。
	UseUpstreamCost bool `gorm:"not null;default:true"`
	// CompatOptions 模型级兼容选项（JSON 对象字符串，见 compat.go）；空串或 "{}" 表示未配置。
	CompatOptions string `gorm:"type:text;not null"`

	// 下游专属列。
	// Name 只作展示；NameKey 由 Name 归一化生成，是数据面唯一匹配键与唯一性口径。
	//
	// NameKey 刻意**不做**库级唯一索引：合并后 up 行的 name_key 恒为空串，
	// 普通唯一索引会挡住第二条 up 行；MySQL 又没有部分唯一索引（只约束 down 行）。
	// 唯一性由 Store.checkNameKeyUnique 在事务内按 model_type='down' 校验兜底。
	Name        string `gorm:"size:191;not null;default:''"`
	NameKey     string `gorm:"size:191;not null;default:''"`
	DisplayName string `gorm:"size:191;not null;default:''"`
	Description string `gorm:"size:512;not null;default:''"`
	// RoutingStrategy 是策略名，RoutingStrategyArgs 是策略私有配置 JSON。
	RoutingStrategy     string `gorm:"size:32;not null;default:''"`
	RoutingStrategyArgs string `gorm:"type:text;not null"`
	// AutoKey 是自动维护的路由实例归属键（sha256(provider+"\x00"+model_id) 的十六进制）；
	// 手工创建的路由实例为 NULL。唯一索引允许多个 NULL。
	AutoKey *string `gorm:"size:64;uniqueIndex:uk_ai_model_auto_key"`

	CreatedAt time.Time `gorm:"not null"`
	UpdatedAt time.Time `gorm:"not null"`
}

// TableName 显式指定表名（与 sql/init.sql 一致）。
//
// 不能依赖 GORM 默认复数化：显式声明把这条契约钉在类型上（改类型名不会静默改表名）。
func (AIModel) TableName() string { return "ai_model" }

// defaultUpstreamProtocol 补齐 up 行的协议默认值：空串按 openai-completions 落库，
// 与 sql/init.sql 的 protocol_type 默认值一致（协议列在 up 行必须非空）。
func defaultUpstreamProtocol(protocolType string) string {
	if protocolType == "" {
		return ModelTypeOpenAI
	}
	return protocolType
}

// BeforeCreate 是 GORM 入库前的兜底：up 行的 protocol_type 为空串时补默认协议。
//
// down 行不动——protocol_type 在 down 行恒为空串，是递归解析判定 down 节点的依据。
// 协议列刻意不带 gorm default 标签（见 ProtocolType 注释），所以补齐只能在写入路径做；
// 这里再兜一层，覆盖直接 tx.Create(&AIModel{ModelType: up}) 的写入路径（如组创建/变体）。
func (m *AIModel) BeforeCreate(*gorm.DB) error {
	if m.ModelType == AIModelKindUp {
		m.ProtocolType = defaultUpstreamProtocol(m.ProtocolType)
	}
	return nil
}

// IsUp 报告该行是否为上游模型。
func (m AIModel) IsUp() bool { return m.ModelType == AIModelKindUp }

// IsDown 报告该行是否为下游模型服务。
func (m AIModel) IsDown() bool { return m.ModelType == AIModelKindDown }

// ValidAIModelKind 报告 model_type 是否为合法种类（up / down）。
func ValidAIModelKind(k AIModelKind) bool {
	return k == AIModelKindUp || k == AIModelKindDown
}

// GetCustomHTTPHeaders 解析自定义请求头配置。
func (m AIModel) GetCustomHTTPHeaders() map[string]string {
	s := strings.TrimSpace(m.CustomHTTPHeaders)
	if s == "" {
		return nil
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(s), &out); err != nil || len(out) == 0 {
		return nil
	}
	return out
}
