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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// AutoServiceModelStrategy 是自动创建的路由实例使用的默认策略。
	AutoServiceModelStrategy = "simple-shuffle"
	// AutoServiceModelStrategyArgs 是自动创建的路由实例的默认策略参数（JSON）。
	AutoServiceModelStrategyArgs = "{}"
	serviceModelNameMaxRunes     = 191
)

// AutoServiceModelKey 返回模型组到自动路由实例的归属键：sha256(trim(provider) + "\x00" + trim(model_id)) 的十六进制。
func AutoServiceModelKey(provider, modelID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(provider) + "\x00" + strings.TrimSpace(modelID)))
	return hex.EncodeToString(sum[:])
}

// autoServiceModelName 计算自动路由实例的默认名（provider/model_id）；
// 超长时按 rune 截断并追加 auto_key 前 12 位哈希后缀，保证名称与 name_key 均不超过 191 rune。
func autoServiceModelName(provider, modelID, autoKey string) string {
	base := strings.TrimSpace(provider) + "/" + strings.TrimSpace(modelID)
	if utf8.RuneCountInString(base) <= serviceModelNameMaxRunes &&
		utf8.RuneCountInString(NormalizeServiceModelName(base)) <= serviceModelNameMaxRunes {
		return base
	}
	suffix := "-" + autoKey[:12]
	r := []rune(base)
	limit := serviceModelNameMaxRunes - len(suffix)
	if len(r) > limit {
		r = r[:limit]
	}
	name := string(r) + suffix
	// 截断后仍需按归一化口径校验（个别字符归一化后可能变长）。
	for utf8.RuneCountInString(NormalizeServiceModelName(name)) > serviceModelNameMaxRunes && len(r) > 0 {
		r = r[:len(r)-1]
		name = string(r) + suffix
	}
	return name
}

// AutoServiceModelName 返回模型组默认的自动路由实例名（provider/model_id，超长时截断并带 auto_key 后缀）。
// 供导入 dry-run 在不写库时生成自动路由实例标识。
func AutoServiceModelName(provider, modelID string) string {
	return autoServiceModelName(provider, modelID, AutoServiceModelKey(provider, modelID))
}

// AutoEnsureResult 是一次自动 ensure 的结果（供写路径与导入 details 使用）。
type AutoEnsureResult struct {
	ServiceModel   *ServiceModel
	Created        bool   // 本次新建了 ServiceModel
	Skipped        bool   // 名称冲突，未创建/未修改任何路由实例
	CreatedTargets []uint // 本次新建的自动候选边对应的 provider_model_id
}

// ensureAutoServiceModelsTx 幂等确保模型组对应的自动路由实例与自动候选边存在。
// 归属只认 auto_key；同名手工实例不会被接管或挂边。
func ensureAutoServiceModelsTx(tx *gorm.DB, rows []ProviderModel) (AutoEnsureResult, error) {
	var out AutoEnsureResult
	if len(rows) == 0 {
		return out, nil
	}
	first := rows[0]
	provider, modelID := strings.TrimSpace(first.Provider), strings.TrimSpace(first.ModelID)
	key := AutoServiceModelKey(provider, modelID)

	var svc ServiceModel
	err := tx.Where("auto_key = ?", key).First(&svc).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		name := autoServiceModelName(provider, modelID, key)
		nameKey := NormalizeServiceModelName(name)
		var taken int64
		if err := tx.Model(&ServiceModel{}).Where("name_key = ?", nameKey).Count(&taken).Error; err != nil {
			return out, fmt.Errorf("check auto service model name: %w", err)
		}
		if taken > 0 {
			out.Skipped = true
			return out, nil
		}
		display := strings.TrimSpace(first.ModelName)
		if display == "" {
			display = first.ModelID
		}
		svc = ServiceModel{
			Name: name, NameKey: nameKey, DisplayName: display, Enabled: true,
			RoutingStrategy: AutoServiceModelStrategy, RoutingStrategyArgs: AutoServiceModelStrategyArgs,
			ContextWindow: first.ContextWindow, MaxOutputTokens: first.MaxOutputTokens,
			SupportsImage: first.SupportsImage, EffortLevels: first.EffortLevels,
			AutoKey: &key,
		}
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&svc)
		if res.Error != nil {
			return out, fmt.Errorf("create auto service model: %w", res.Error)
		}
		if svc.ID == 0 || res.RowsAffected == 0 {
			// 并发下可能被别的请求创建；回读 auto_key。
			var reloaded ServiceModel
			if rerr := tx.Where("auto_key = ?", key).First(&reloaded).Error; rerr != nil {
				if errors.Is(rerr, gorm.ErrRecordNotFound) {
					out.Skipped = true // name_key 被并发占用
					return out, nil
				}
				return out, fmt.Errorf("reload auto service model: %w", rerr)
			}
			svc = reloaded
		} else {
			out.Created = true
		}
	} else if err != nil {
		return out, fmt.Errorf("find auto service model: %w", err)
	}

	for _, row := range rows {
		target := ServiceModelTarget{
			ServiceModelID: svc.ID, ProviderModelID: row.ID,
			Scope: RouterScopeGlobal, ScopeID: 0, Priority: 0, Enabled: true, AutoCreated: true,
		}
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&target)
		if res.Error != nil {
			return out, fmt.Errorf("create auto service model target: %w", res.Error)
		}
		if res.RowsAffected > 0 {
			out.CreatedTargets = append(out.CreatedTargets, row.ID)
		}
	}
	out.ServiceModel = &svc
	return out, nil
}

// EnsureAutoServiceModelForGroup 供导入等调用方按模型组 ensure（回查组内全部行后执行）。
func (s *Store) EnsureAutoServiceModelForGroup(ctx context.Context, provider, modelID string) (AutoEnsureResult, error) {
	var out AutoEnsureResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []ProviderModel
		if err := tx.Where("provider = ? AND model_id = ?", provider, modelID).
			Order("id ASC").Find(&rows).Error; err != nil {
			return fmt.Errorf("load provider model group: %w", err)
		}
		if len(rows) == 0 {
			return gorm.ErrRecordNotFound
		}
		var err error
		out, err = ensureAutoServiceModelsTx(tx, rows)
		return err
	})
	return out, err
}

// PreviewAutoEnsure 只读计算 ensure 会做什么（供导入 dry-run 使用），不写库。
func (s *Store) PreviewAutoEnsure(ctx context.Context, provider, modelID string) (AutoEnsureResult, error) {
	var out AutoEnsureResult
	var rows []ProviderModel
	if err := s.db.WithContext(ctx).Where("provider = ? AND model_id = ?", provider, modelID).
		Order("id ASC").Find(&rows).Error; err != nil {
		return out, err
	}
	if len(rows) == 0 {
		return out, gorm.ErrRecordNotFound
	}
	key := AutoServiceModelKey(provider, modelID)
	var svc ServiceModel
	err := s.db.WithContext(ctx).Where("auto_key = ?", key).First(&svc).Error
	if err == nil {
		out.ServiceModel = &svc
		for _, row := range rows {
			var n int64
			if err := s.db.WithContext(ctx).Model(&ServiceModelTarget{}).
				Where("service_model_id = ? AND provider_model_id = ? AND scope = ? AND scope_id = 0",
					svc.ID, row.ID, RouterScopeGlobal).Count(&n).Error; err != nil {
				return out, err
			}
			if n == 0 {
				out.CreatedTargets = append(out.CreatedTargets, row.ID)
			}
		}
		return out, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return out, err
	}
	nameKey := NormalizeServiceModelName(autoServiceModelName(provider, modelID, key))
	var taken int64
	if err := s.db.WithContext(ctx).Model(&ServiceModel{}).Where("name_key = ?", nameKey).Count(&taken).Error; err != nil {
		return out, err
	}
	if taken > 0 {
		out.Skipped = true
		return out, nil
	}
	out.Created = true
	for _, row := range rows {
		out.CreatedTargets = append(out.CreatedTargets, row.ID)
	}
	return out, nil
}

// BackfillAutoServiceModels 一次性回填存量上游模型组；返回新建的 ServiceModel 数。
// 由 settings.auto_service_model_backfill_v1 标记保证只运行一次。
func (s *Store) BackfillAutoServiceModels(ctx context.Context) (int, error) {
	st, err := s.GetSettings(ctx)
	if err != nil {
		return 0, err
	}
	if st.AutoServiceModelBackfillV1 {
		return 0, nil
	}
	var models []ProviderModel
	if err := s.db.WithContext(ctx).Order("provider ASC, model_id ASC, id ASC").Find(&models).Error; err != nil {
		return 0, fmt.Errorf("list provider models for backfill: %w", err)
	}
	type groupKey struct{ provider, modelID string }
	groups := make(map[groupKey][]ProviderModel)
	order := make([]groupKey, 0)
	for _, m := range models {
		k := groupKey{m.Provider, m.ModelID}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], m)
	}
	created := 0
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, k := range order {
			res, err := ensureAutoServiceModelsTx(tx, groups[k])
			if err != nil {
				return err
			}
			if res.Created {
				created++
			}
			if res.Skipped {
				slog.Warn("auto service model backfill skipped: name key already taken",
					"provider", k.provider, "model_id", k.modelID)
			}
		}
		return tx.Model(&Setting{}).Where("id = ?", 1).
			Update("auto_service_model_backfill_v1", true).Error
	})
	if err != nil {
		return 0, err
	}
	return created, nil
}

// ProviderModelTargetRefsError 表示上游模型仍被手工候选边引用，拒绝删除。
type ProviderModelTargetRefsError struct{ Count int64 }

func (e *ProviderModelTargetRefsError) Error() string {
	return fmt.Sprintf("provider model is referenced by %d service model target(s)", e.Count)
}

// CreateProviderModelWithAutoServiceModel 单事务内创建上游行、补零值并 ensure 自动路由实例。
func (s *Store) CreateProviderModelWithAutoServiceModel(
	ctx context.Context, m *ProviderModel, zeroPatch map[string]any,
) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(m).Error; err != nil {
			return fmt.Errorf("create provider model: %w", err)
		}
		if len(zeroPatch) > 0 {
			if err := tx.Model(&ProviderModel{}).Where("id = ?", m.ID).Updates(zeroPatch).Error; err != nil {
				return fmt.Errorf("patch provider model: %w", err)
			}
			if err := tx.First(m, m.ID).Error; err != nil {
				return fmt.Errorf("reload provider model: %w", err)
			}
		}
		res, err := ensureAutoServiceModelsTx(tx, []ProviderModel{*m})
		if err != nil {
			return err
		}
		if res.Skipped {
			slog.Warn("auto service model skipped: name key already taken",
				"provider", m.Provider, "model_id", m.ModelID)
		}
		return nil
	})
}

// syncAutoServiceModelKeyTx 在上游 provider/model_id 重命名时把自动路由实例的归属键迁到新组合。
// 不改路由实例名、不迁移候选边；新 key 已被占用只告警。
func syncAutoServiceModelKeyTx(tx *gorm.DB, oldProvider, oldModelID, newProvider, newModelID string) error {
	oldKey := AutoServiceModelKey(oldProvider, oldModelID)
	newKey := AutoServiceModelKey(newProvider, newModelID)
	if oldKey == newKey {
		return nil
	}
	var svc ServiceModel
	if err := tx.Where("auto_key = ?", oldKey).First(&svc).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return fmt.Errorf("find auto service model for rename: %w", err)
	}
	var clash int64
	if err := tx.Model(&ServiceModel{}).Where("auto_key = ? AND id <> ?", newKey, svc.ID).Count(&clash).Error; err != nil {
		return fmt.Errorf("check auto service model key clash: %w", err)
	}
	if clash > 0 {
		slog.Warn("auto service model key not migrated: new key already taken",
			"service_model_id", svc.ID, "provider", newProvider, "model_id", newModelID)
		return nil
	}
	if err := tx.Model(&ServiceModel{}).Where("id = ?", svc.ID).Update("auto_key", newKey).Error; err != nil {
		return fmt.Errorf("sync auto service model key: %w", err)
	}
	return nil
}
