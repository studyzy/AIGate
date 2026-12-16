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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"aigate/internal/crypto"
	"gorm.io/gorm"
)

// SecretLocationHeader 是密钥项的位置：目前仅支持请求头（转发时按 header 名注入上游请求）。
const SecretLocationHeader = "header"

// SecretItem 是凭据中的单条密钥项。
type SecretItem struct {
	Key      string `json:"key"`
	Value    string `json:"value"`
	Location string `json:"location"`
}

// Credential 是上游凭据：一组密钥项，被模型引用后在转发时实时解析（禁止快照）。
// SecretsJSON 为落库列：配置主密钥时为 `enc:v1:` 密文，未配置时为明文 JSON；不参与 JSON 序列化。
type Credential struct {
	ID          uint      `gorm:"primaryKey"`
	Name        string    `gorm:"size:128;not null;default:''"`
	Description string    `gorm:"size:1024;not null;default:''"`
	SecretsJSON string    `gorm:"type:text;not null"            json:"-"`
	Enabled     bool      `gorm:"not null;default:true"`
	CreatedAt   time.Time `gorm:"not null"`
	UpdatedAt   time.Time `gorm:"not null"`
}

// sealIfPresent 加密非空密钥类字段：空串表示「未配置」，原样落空串。
// 与重加密迁移（ReencryptSecrets 跳过空行）口径一致，避免把空值加密成密文。
func sealIfPresent(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	return crypto.Seal(raw)
}

// SealSecrets 把密钥项序列化并按主密钥策略加密，返回可落库的串（未配置主密钥时为明文 JSON）。
// 空列表返回空串（等价于「无密钥」）。
func SealSecrets(items []SecretItem) (string, error) {
	if len(items) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return "", fmt.Errorf("encode credential secrets: %w", err)
	}
	sealed, err := crypto.Seal(string(raw))
	if err != nil {
		return "", fmt.Errorf("seal credential secrets: %w", err)
	}
	return sealed, nil
}

// GetSecrets 解密并解析密钥项；无密钥时返回 nil。
func (c *Credential) GetSecrets() ([]SecretItem, error) {
	plain, err := crypto.Open(c.SecretsJSON)
	if err != nil {
		return nil, fmt.Errorf("decrypt credential %d secrets: %w", c.ID, err)
	}
	if strings.TrimSpace(plain) == "" {
		return nil, nil
	}
	var items []SecretItem
	if err := json.Unmarshal([]byte(plain), &items); err != nil {
		return nil, fmt.Errorf("parse credential %d secrets: %w", c.ID, err)
	}
	return items, nil
}

// SetSecrets 加密并写入密钥项（内存态，需再经 CreateCredential/UpdateCredential 持久化）。
func (c *Credential) SetSecrets(items []SecretItem) error {
	sealed, err := SealSecrets(items)
	if err != nil {
		return err
	}
	c.SecretsJSON = sealed
	return nil
}

// GetMaskedSecrets 返回掩码后的密钥项（首尾各保留 2 字符，长度 ≤4 全掩码），用于管理面展示。
func (c *Credential) GetMaskedSecrets() ([]SecretItem, error) {
	items, err := c.GetSecrets()
	if err != nil {
		return nil, err
	}
	out := make([]SecretItem, 0, len(items))
	for _, it := range items {
		out = append(out, SecretItem{Key: it.Key, Value: MaskSecret(it.Value), Location: it.Location})
	}
	return out, nil
}

// FirstHeaderSecretValue 返回首条 header 位置密钥的明文；无 header 密钥时返回空串。
// location 为空串按 header 处理（唯一受支持的位置）。
func (c *Credential) FirstHeaderSecretValue() (string, error) {
	items, err := c.GetSecrets()
	if err != nil {
		return "", err
	}
	for _, it := range items {
		switch strings.ToLower(strings.TrimSpace(it.Location)) {
		case "", SecretLocationHeader:
			if it.Value != "" {
				return it.Value, nil
			}
		}
	}
	return "", nil
}

// ErrCredentialUnavailable 表示引用的凭据不可用（禁用/不存在/首条 header 密钥为空/解密失败）。
// 解析链据此用 errors.Is 区分「顺延下一候选」与「数据库故障直接 500」。
var ErrCredentialUnavailable = errors.New("credential unavailable")

// ResolveAPIKeyForModel 按数据面语义实时解析模型使用的上游密钥（不使用凭据快照）：
// 只经 CredentialID 取凭据首条 header 密钥；凭据禁用/不存在/无 header 密钥/解密失败
// 一律直接报错，不再读模型自身 api_key，也不回退任何共享密钥。
// 未引用凭据（CredentialID=0）返回空串：本地上游可以不需要鉴权。
func ResolveAPIKeyForModel(ctx context.Context, store *Store, m *ProviderModel) (string, error) {
	if m.CredentialID == 0 {
		return "", nil
	}
	cred, err := store.GetCredentialByID(ctx, m.CredentialID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", fmt.Errorf("load credential %d for provider model %d: %w: %w",
				m.CredentialID, m.ID, ErrCredentialUnavailable, err)
		}
		return "", fmt.Errorf("load credential %d for provider model %d: %w", m.CredentialID, m.ID, err)
	}
	if !cred.Enabled {
		return "", fmt.Errorf("credential %d for provider model %d is disabled: %w", cred.ID, m.ID, ErrCredentialUnavailable)
	}
	secret, err := cred.FirstHeaderSecretValue()
	if err != nil {
		return "", fmt.Errorf("decrypt credential %d for provider model %d: %w: %w",
			cred.ID, m.ID, ErrCredentialUnavailable, err)
	}
	if secret == "" {
		return "", fmt.Errorf("credential %d for provider model %d has no header secret: %w",
			cred.ID, m.ID, ErrCredentialUnavailable)
	}
	return secret, nil
}

// MaskSecret 掩码密钥值：长度 >4 时保留首尾各 2 字符、中间以 * 填充；长度 ≤4 时全部掩码。
func MaskSecret(v string) string {
	r := []rune(v)
	if len(r) == 0 {
		return ""
	}
	if len(r) <= 4 {
		return strings.Repeat("*", len(r))
	}
	return string(r[:2]) + strings.Repeat("*", len(r)-4) + string(r[len(r)-2:])
}

// CreateCredential 创建凭据。
func (s *Store) CreateCredential(ctx context.Context, c *Credential) error {
	if err := s.db.WithContext(ctx).Create(c).Error; err != nil {
		return fmt.Errorf("create credential: %w", err)
	}
	return nil
}

// GetCredentialByID 按 ID 查询凭据（SecretsJSON 保持落库原样，需解密时用 GetSecrets）。
func (s *Store) GetCredentialByID(ctx context.Context, id uint) (*Credential, error) {
	var c Credential
	if err := s.db.WithContext(ctx).First(&c, id).Error; err != nil {
		return nil, err
	}
	return &c, nil
}

// ListCredentials 列出全部凭据（按 ID 升序）。
func (s *Store) ListCredentials(ctx context.Context) ([]Credential, error) {
	var creds []Credential
	if err := s.db.WithContext(ctx).Order("id ASC").Find(&creds).Error; err != nil {
		return nil, fmt.Errorf("list credentials: %w", err)
	}
	return creds, nil
}

// UpdateCredential 按字段更新凭据并返回更新后的实体。
// fields 中的 secrets_json 必须已是密文（调用方经 SealSecrets 生成）。
func (s *Store) UpdateCredential(ctx context.Context, id uint, fields map[string]any) (*Credential, error) {
	if len(fields) > 0 {
		if err := s.db.WithContext(ctx).Model(&Credential{}).Where("id = ?", id).Updates(fields).Error; err != nil {
			return nil, fmt.Errorf("update credential: %w", err)
		}
	}
	return s.GetCredentialByID(ctx, id)
}

// DeleteCredential 删除凭据（不级联解除模型引用；调用方需先确认无引用）。
func (s *Store) DeleteCredential(ctx context.Context, id uint) error {
	if err := s.db.WithContext(ctx).Delete(&Credential{}, id).Error; err != nil {
		return fmt.Errorf("delete credential: %w", err)
	}
	return nil
}

// CountModelCredentialRefs 统计引用该凭据的模型数量（用于删除前的影响面判断）。
func (s *Store) CountModelCredentialRefs(ctx context.Context, credID uint) (int64, error) {
	var n int64
	if err := s.db.WithContext(ctx).Model(&ProviderModel{}).Where("credential_id = ?", credID).Count(&n).Error; err != nil {
		return 0, fmt.Errorf("count model credential refs: %w", err)
	}
	return n, nil
}

// CountMCPCredentialRefs 统计引用该凭据的 MCP 服务器数量（409 文案据此区分引用来源）。
func (s *Store) CountMCPCredentialRefs(ctx context.Context, credID uint) (int64, error) {
	var n int64
	if err := s.db.WithContext(ctx).Model(&MCPServer{}).Where("credential_id = ?", credID).Count(&n).Error; err != nil {
		return 0, fmt.Errorf("count mcp server credential refs: %w", err)
	}
	return n, nil
}

// CountCredentialRefs 统计引用该凭据的模型与 MCP 服务器总数（删除前的引用保护）。
func (s *Store) CountCredentialRefs(ctx context.Context, credID uint) (int64, error) {
	models, err := s.CountModelCredentialRefs(ctx, credID)
	if err != nil {
		return 0, fmt.Errorf("count credential refs: %w", err)
	}
	servers, err := s.CountMCPCredentialRefs(ctx, credID)
	if err != nil {
		return 0, fmt.Errorf("count credential refs: %w", err)
	}
	return models + servers, nil
}

// CredentialNameExists 判断是否存在同名凭据（trim 后忽略大小写）；excludeID 非 0 时排除自身。
// 不用数据库唯一索引：容忍存量重名数据，只在创建与改名写入口拦截。
func (s *Store) CredentialNameExists(ctx context.Context, name string, excludeID uint) (bool, error) {
	q := s.db.WithContext(ctx).Model(&Credential{}).
		Where("LOWER(TRIM(name)) = LOWER(?)", strings.TrimSpace(name))
	if excludeID > 0 {
		q = q.Where("id <> ?", excludeID)
	}
	var n int64
	if err := q.Count(&n).Error; err != nil {
		return false, fmt.Errorf("check credential name: %w", err)
	}
	return n > 0, nil
}

// CredentialRefCounts 批量返回每个凭据被 provider_models 与 mcp_servers 引用的行数。
func (s *Store) CredentialRefCounts(ctx context.Context) (modelRefs, mcpRefs map[uint]int64, err error) {
	modelRefs = make(map[uint]int64)
	mcpRefs = make(map[uint]int64)
	var rows []struct {
		CredentialID uint
		Count        int64
	}
	if err := s.db.WithContext(ctx).Model(&ProviderModel{}).
		Select("credential_id, COUNT(*) AS count").
		Where("credential_id > 0").
		Group("credential_id").Scan(&rows).Error; err != nil {
		return nil, nil, fmt.Errorf("count model credential refs: %w", err)
	}
	for _, r := range rows {
		modelRefs[r.CredentialID] = r.Count
	}
	rows = nil
	if err := s.db.WithContext(ctx).Model(&MCPServer{}).
		Select("credential_id, COUNT(*) AS count").
		Where("credential_id > 0").
		Group("credential_id").Scan(&rows).Error; err != nil {
		return nil, nil, fmt.Errorf("count mcp credential refs: %w", err)
	}
	for _, r := range rows {
		mcpRefs[r.CredentialID] = r.Count
	}
	return modelRefs, mcpRefs, nil
}
