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
	"time"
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
	ServiceModel   *AIModel
	Created        bool   // 本次新建了 ServiceModel
	Skipped        bool   // 名称冲突，未创建/未修改任何路由实例
	CreatedTargets []uint // 本次新建的自动候选边对应的 upstream_id（ai_model 的 up 行 id）
}

// ensureAutoServiceModelsTx 幂等确保模型组对应的自动路由实例与自动候选边存在。
// 归属只认 auto_key；同名手工实例不会被接管或挂边。
// rows 是模型组内的 up 行（调用方按 provider/model_id 过滤 model_type='up'）。
func ensureAutoServiceModelsTx(tx *gorm.DB, rows []AIModel) (AutoEnsureResult, error) {
	var out AutoEnsureResult
	if len(rows) == 0 {
		return out, nil
	}
	first := rows[0]
	provider, modelID := strings.TrimSpace(first.Provider), strings.TrimSpace(first.ModelID)
	key := AutoServiceModelKey(provider, modelID)

	var svc AIModel
	err := tx.Where("auto_key = ?", key).First(&svc).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		name := autoServiceModelName(provider, modelID, key)
		nameKey := NormalizeServiceModelName(name)
		// name_key 的唯一性只由 Store 层兜底（无库级唯一索引，见 AIModel.NameKey 注释）：
		// 自动实例的写入路径同样必须经过 checkNameKeyUniqueTx，否则并发 ensure 或
		// 手工 CreateServiceModel 与 ensure 竞争时双方都能通过检查并写进同名 down 行。
		if err := checkNameKeyUniqueTx(tx, 0, nameKey); err != nil {
			if errors.Is(err, ErrNameKeyTaken) {
				out.Skipped = true
				return out, nil
			}
			return out, err
		}
		display := strings.TrimSpace(first.ModelName)
		if display == "" {
			display = first.ModelID
		}
		svc = AIModel{
			ModelType: AIModelKindDown,
			Name:      name, NameKey: nameKey, DisplayName: display, Enabled: true,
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
			// 并发下可能被别的请求创建；回读 auto_key。MySQL REPEATABLE READ 下普通 First
			// 可能仍使用事务快照而看不到已提交的竞争行，因此非 SQLite 用锁定当前读回读。
			// 唯一的最终仲裁是 auto_key 唯一索引（name_key 已无库级唯一约束，见
			// AIModel.NameKey 注释）：ON CONFLICT DO NOTHING 只会在同一 auto_key 已被
			// 并发插入时跳过本次插入，此时回读必能读到竞争行；回读不到说明竞争行已回滚，
			// 异常按跳过处理。
			var reloaded AIModel
			if rerr := currentRead(tx.Where("auto_key = ?", key)).First(&reloaded).Error; rerr != nil {
				if errors.Is(rerr, gorm.ErrRecordNotFound) {
					out.Skipped = true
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
		target := AIModelTarget{
			RouterID: svc.ID, UpstreamID: row.ID,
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
	var err error
	// 与组创建/变体写路径使用同一把组级写锁；SQLite WAL 下并发写冲突重试整个事务。
	for attempt := 0; attempt < 10; attempt++ {
		out = AutoEnsureResult{}
		err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := lockProviderModelGroupTx(tx, provider, modelID); err != nil {
				return err
			}
			var rows []AIModel
			if err := currentRead(tx.Where("provider = ? AND model_id = ? AND model_type = ?",
				provider, modelID, AIModelKindUp)).
				Order("id ASC").Find(&rows).Error; err != nil {
				return fmt.Errorf("load provider model group: %w", err)
			}
			if len(rows) == 0 {
				return gorm.ErrRecordNotFound
			}
			var e error
			out, e = ensureAutoServiceModelsTx(tx, rows)
			return e
		})
		if err == nil || !isSQLiteBusyError(err) || ctx.Err() != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return out, err
}

// PreviewAutoEnsure 只读计算 ensure 会做什么（供导入 dry-run 使用），不写库。
func (s *Store) PreviewAutoEnsure(ctx context.Context, provider, modelID string) (AutoEnsureResult, error) {
	var out AutoEnsureResult
	var rows []AIModel
	if err := s.db.WithContext(ctx).
		Where("provider = ? AND model_id = ? AND model_type = ?", provider, modelID, AIModelKindUp).
		Order("id ASC").Find(&rows).Error; err != nil {
		return out, err
	}
	if len(rows) == 0 {
		return out, gorm.ErrRecordNotFound
	}
	key := AutoServiceModelKey(provider, modelID)
	var svc AIModel
	err := s.db.WithContext(ctx).Where("auto_key = ?", key).First(&svc).Error
	if err == nil {
		out.ServiceModel = &svc
		for _, row := range rows {
			var n int64
			if err := s.db.WithContext(ctx).Model(&AIModelTarget{}).
				Where("router_id = ? AND upstream_id = ? AND scope = ? AND scope_id = 0",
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
	if err := s.checkNameKeyUnique(ctx, 0, nameKey); err != nil {
		if errors.Is(err, ErrNameKeyTaken) {
			out.Skipped = true
			return out, nil
		}
		return out, err
	}
	out.Created = true
	for _, row := range rows {
		out.CreatedTargets = append(out.CreatedTargets, row.ID)
	}
	return out, nil
}

// BackfillAutoServiceModels 一次性回填存量上游模型组；返回新建的下游模型数。
// 由 settings.auto_service_model_backfill_v1 标记保证只运行一次。
func (s *Store) BackfillAutoServiceModels(ctx context.Context) (int, error) {
	st, err := s.GetSettings(ctx)
	if err != nil {
		return 0, err
	}
	if st.AutoServiceModelBackfillV1 {
		return 0, nil
	}
	var models []AIModel
	if err := s.db.WithContext(ctx).Where("model_type = ?", AIModelKindUp).
		Order("provider ASC, model_id ASC, id ASC").Find(&models).Error; err != nil {
		return 0, fmt.Errorf("list provider models for backfill: %w", err)
	}
	type groupKey struct{ provider, modelID string }
	groups := make(map[groupKey][]AIModel)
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

// ServiceModelTargetRefsError 表示下游模型仍被其他路由作为候选目标（incoming 边）引用，拒绝删除。
type ServiceModelTargetRefsError struct{ Count int64 }

func (e *ServiceModelTargetRefsError) Error() string {
	return fmt.Sprintf("service model is a target of %d service model(s)", e.Count)
}

// CreateProviderModelWithAutoServiceModel 单事务内创建上游行、补零值并 ensure 自动路由实例。
func (s *Store) CreateProviderModelWithAutoServiceModel(
	ctx context.Context, m *AIModel, zeroPatch map[string]any,
) error {
	var err error
	// 与模型组/变体写路径使用同一把组级写锁，串行化同一 (provider, model_id) 的创建；
	// SQLite WAL 下写冲突重试整个事务，重试后能看到获胜事务已提交的行与自动实例。
	for attempt := 0; attempt < 10; attempt++ {
		err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := lockProviderModelGroupTx(tx, m.Provider, m.ModelID); err != nil {
				return err
			}
			// 显式写 up 种类与协议默认值：协议列在 up 行必须非空（BeforeCreate 只是兜底）。
			m.ModelType = AIModelKindUp
			m.ProtocolType = defaultUpstreamProtocol(m.ProtocolType)
			if err := tx.Create(m).Error; err != nil {
				return fmt.Errorf("create provider model: %w", err)
			}
			if len(zeroPatch) > 0 {
				if err := tx.Model(&AIModel{}).Where("id = ?", m.ID).Updates(zeroPatch).Error; err != nil {
					return fmt.Errorf("patch provider model: %w", err)
				}
				if err := currentRead(tx).First(m, m.ID).Error; err != nil {
					return fmt.Errorf("reload provider model: %w", err)
				}
			}
			res, err := ensureAutoServiceModelsTx(tx, []AIModel{*m})
			if err != nil {
				return err
			}
			if res.Skipped {
				slog.Warn("auto service model skipped: name key already taken",
					"provider", m.Provider, "model_id", m.ModelID)
			}
			return nil
		})
		if err == nil || !isSQLiteBusyError(err) || ctx.Err() != nil {
			break
		}
		m.ID = 0
		time.Sleep(20 * time.Millisecond)
	}
	return err
}

// deleteAutoTargetsForProviderModelTx 删除该上游行的全部 auto_created 候选边（手工边不动）。
func deleteAutoTargetsForProviderModelTx(tx *gorm.DB, providerModelID uint) error {
	if err := tx.Where("upstream_id = ? AND auto_created = ?", providerModelID, true).
		Delete(&AIModelTarget{}).Error; err != nil {
		return fmt.Errorf("delete auto service model targets: %w", err)
	}
	return nil
}

// ensureAutoServiceModelGroupByKeyTx 读取指定模型组的全部行并 ensure 其自动路由实例与候选边。
// 组内行用当前读加载，确保 MySQL 下能看到并发已提交的新行；ensure 自身处理名称冲突跳过。
func ensureAutoServiceModelGroupByKeyTx(tx *gorm.DB, provider, modelID string) error {
	var rows []AIModel
	if err := currentRead(tx.Where("provider = ? AND model_id = ? AND model_type = ?",
		provider, modelID, AIModelKindUp)).
		Order("id ASC").Find(&rows).Error; err != nil {
		return fmt.Errorf("load provider model group for auto service model: %w", err)
	}
	if len(rows) == 0 {
		return nil
	}
	res, err := ensureAutoServiceModelsTx(tx, rows)
	if err != nil {
		return err
	}
	if res.Skipped {
		slog.Warn("auto service model skipped: name key already taken",
			"provider", provider, "model_id", modelID)
	}
	return nil
}

// syncAutoServiceModelAfterRenameTx 处理单行上游身份（provider/model_id）变更后的自动实例归属与候选边。
//
// 语义（与 docs/API.md / 设计 §3.3 一致）：
//   - 旧身份仍有其他上游行：不迁移旧实例 auto_key；删除该行的自动边，再 ensure 新身份模型组，
//     使该行挂到目的地自动实例（不存在则创建，名称冲突按既有规则跳过）；旧组保留原自动实例。
//   - 该行是旧身份最后一行：旧实例存在且新 auto_key 未被占用时把 auto_key 迁到新组合（保留实例名与
//     已有边），再 ensure 新身份模型组以给既有目的地行补挂自动边；新 key 已被其他自动实例占用时
//     不覆盖、删除该行自动边、ensure 目的地组并告警保留旧实例；没有旧实例时只 ensure 目的地组。
//
// 手工边、路由实例名、策略、策略参数与能力声明一律不修改；除上述删除该行自动边外不搬运候选边。
func syncAutoServiceModelAfterRenameTx(
	tx *gorm.DB,
	rowID uint,
	oldProvider, oldModelID, newProvider, newModelID string,
) error {
	if oldProvider == newProvider && oldModelID == newModelID {
		return nil
	}
	oldKey := AutoServiceModelKey(oldProvider, oldModelID)
	newKey := AutoServiceModelKey(newProvider, newModelID)

	// 旧身份是否仍有其他上游行：当前读避免 MySQL 可重复读快照看不到并发提交/删除。
	var remaining int64
	if err := currentRead(tx.Model(&AIModel{}).
		Where("provider = ? AND model_id = ? AND id <> ? AND model_type = ?",
			oldProvider, oldModelID, rowID, AIModelKindUp)).
		Count(&remaining).Error; err != nil {
		return fmt.Errorf("count remaining provider model group rows: %w", err)
	}

	var oldSvc AIModel
	oldErr := currentRead(tx.Where("auto_key = ?", oldKey)).First(&oldSvc).Error
	if oldErr != nil && !errors.Is(oldErr, gorm.ErrRecordNotFound) {
		return fmt.Errorf("find auto service model for rename: %w", oldErr)
	}
	hasOldSvc := oldErr == nil

	if remaining > 0 {
		// 旧组还有其他行：旧实例归旧组；本行从旧实例（及任何自动边）摘下后挂到目的地。
		if err := deleteAutoTargetsForProviderModelTx(tx, rowID); err != nil {
			return err
		}
		return ensureAutoServiceModelGroupByKeyTx(tx, newProvider, newModelID)
	}

	// 本行是旧身份最后一行。
	if !hasOldSvc {
		return ensureAutoServiceModelGroupByKeyTx(tx, newProvider, newModelID)
	}

	var destinationSvc AIModel
	clashErr := currentRead(tx.Where("auto_key = ? AND id <> ?", newKey, oldSvc.ID)).
		First(&destinationSvc).Error
	switch {
	case clashErr == nil:
		// 新 key 已被其他自动实例占用：不覆盖，旧实例保留；本行改挂目的地实例。
		slog.Warn("auto service model key not migrated: new key already taken",
			"router_id", oldSvc.ID, "provider", newProvider, "model_id", newModelID)
		if err := deleteAutoTargetsForProviderModelTx(tx, rowID); err != nil {
			return err
		}
		return ensureAutoServiceModelGroupByKeyTx(tx, newProvider, newModelID)
	case !errors.Is(clashErr, gorm.ErrRecordNotFound):
		return fmt.Errorf("check auto service model key clash: %w", clashErr)
	}

	// 迁移旧实例 auto_key 到新组合（沿用同一实例 ID、名称与已有边），再 ensure 目的地组补齐自动边。
	if err := tx.Model(&AIModel{}).Where("id = ?", oldSvc.ID).Update("auto_key", newKey).Error; err != nil {
		return fmt.Errorf("sync auto service model key: %w", err)
	}
	return ensureAutoServiceModelGroupByKeyTx(tx, newProvider, newModelID)
}

// deleteEmptyAutoServiceModelTx 在调用方事务内级联删除 routerIDs 中「候选边已归零」的自动下游模型。
//
// 只处理 ai_model 中 model_type='down' 且 auto_key IS NOT NULL 的行；手工创建的下游模型
// （auto_key IS NULL）永远保留。级联清理顺序与 DeleteServiceModel 一致（候选边、密钥绑定、
// 密钥级模型限流、scope=model 护栏绑定、down 行本身）。若该下游仍被其他路由作为候选目标
// （incoming 边），则跳过并告警，不破坏其他路由。返回被删除的自动下游 ID（已去重）。
func deleteEmptyAutoServiceModelTx(tx *gorm.DB, routerIDs []uint) ([]uint, error) {
	if len(routerIDs) == 0 {
		return nil, nil
	}
	seen := make(map[uint]bool, len(routerIDs))
	deleted := make([]uint, 0, len(routerIDs))
	for _, routerID := range routerIDs {
		if routerID == 0 || seen[routerID] {
			continue
		}
		seen[routerID] = true
		var svc AIModel
		err := currentRead(tx.Where("id = ? AND model_type = ?", routerID, AIModelKindDown)).First(&svc).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("load auto service model %d: %w", routerID, err)
		}
		if svc.AutoKey == nil {
			continue
		}
		var edges int64
		if err := tx.Model(&AIModelTarget{}).Where("router_id = ?", routerID).Count(&edges).Error; err != nil {
			return nil, fmt.Errorf("count auto service model targets %d: %w", routerID, err)
		}
		if edges > 0 {
			continue
		}
		var incoming int64
		if err := tx.Model(&AIModelTarget{}).Where("upstream_id = ?", routerID).Count(&incoming).Error; err != nil {
			return nil, fmt.Errorf("count incoming targets for auto service model %d: %w", routerID, err)
		}
		if incoming > 0 {
			slog.Warn("auto service model kept: still targeted by other routers",
				"router_id", routerID, "incoming", incoming)
			continue
		}
		if err := tx.Where("router_id = ?", routerID).Delete(&AIModelTarget{}).Error; err != nil {
			return nil, fmt.Errorf("delete auto service model targets %d: %w", routerID, err)
		}
		if err := tx.Where("model_id = ?", routerID).Delete(&APIKeyServiceModel{}).Error; err != nil {
			return nil, fmt.Errorf("delete auto service model key bindings %d: %w", routerID, err)
		}
		if err := tx.Where("model_id = ?", routerID).Delete(&APIKeyModelRateLimit{}).Error; err != nil {
			return nil, fmt.Errorf("delete auto service model rate limits %d: %w", routerID, err)
		}
		if err := tx.Where("scope = ? AND target_id = ?", GuardrailScopeModel, routerID).
			Delete(&GuardrailBinding{}).Error; err != nil {
			return nil, fmt.Errorf("delete auto service model guardrail bindings %d: %w", routerID, err)
		}
		res := tx.Where("id = ? AND model_type = ?", routerID, AIModelKindDown).Delete(&AIModel{})
		if res.Error != nil {
			return nil, fmt.Errorf("delete auto service model %d: %w", routerID, res.Error)
		}
		if res.RowsAffected > 0 {
			deleted = append(deleted, routerID)
		}
	}
	return deleted, nil
}
