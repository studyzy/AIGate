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
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// lockProviderModelGroupTx 用无副作用 UPDATE 获取 (provider, model_id) 模型组的写锁：
// MySQL 锁住匹配行（无匹配时锁扫描范围），SQLite 取库级写锁，从而串行化同组的创建/变体/重命名。
//
// 只锁 up 行：provider/model_id 是上游模型的身份字段，down 行虽有同名列但恒为零值，
// 不加 model_type 过滤会把所有 down 行一起锁住。
func lockProviderModelGroupTx(tx *gorm.DB, provider, modelID string) error {
	if err := tx.Exec("UPDATE ai_model SET id = id WHERE provider = ? AND model_id = ? AND model_type = ?",
		provider, modelID, AIModelKindUp).Error; err != nil {
		return fmt.Errorf("lock provider model group: %w", err)
	}
	return nil
}

// currentRead 在支持行锁的方言上把查询变为当前读（SELECT ... FOR UPDATE），
// 避免 MySQL REPEATABLE READ 快照看不到并发事务已提交的行；SQLite 无行锁，保持普通读。
func currentRead(tx *gorm.DB) *gorm.DB {
	if tx.Dialector.Name() == "sqlite" {
		return tx
	}
	return tx.Clauses(clause.Locking{Strength: "UPDATE"})
}

// ErrProviderModelVariantExists 表示同组已存在相同凭据的变体行。
var ErrProviderModelVariantExists = errors.New("a variant with this credential already exists in the model group")

// ErrProviderModelGroupImmutableField 表示尝试修改模型组不可变的身份字段（provider 或 model_id）。
var ErrProviderModelGroupImmutableField = errors.New("provider model group cannot change provider or model_id")

// ErrProviderModelGroupExists 表示 (provider, model_id) 对应的模型组已存在。
var ErrProviderModelGroupExists = errors.New("a provider model group with this provider and model_id already exists")

// ErrProviderModelPriceConflict 表示组内某行在该生效时刻已存在价目。
var ErrProviderModelPriceConflict = errors.New("a price for this model already exists at this effective_at")

// ProviderModelGroupTargetRefsError 表示模型组内存在被 ai_model_targets 引用的变体行。
type ProviderModelGroupTargetRefsError struct{ Count int64 }

func (e *ProviderModelGroupTargetRefsError) Error() string {
	return fmt.Sprintf("provider model group referenced by %d service model target(s)", e.Count)
}

// findProviderModelGroupTx 以代表行 ID 定位 (provider, model_id) 同组全部行（id 升序）。
func findProviderModelGroupTx(tx *gorm.DB, id uint) (AIModel, []AIModel, error) {
	var rep AIModel
	if err := tx.First(&rep, id).Error; err != nil {
		return rep, nil, err
	}
	if !rep.IsUp() {
		return rep, nil, ErrNotUpstreamModel
	}
	var rows []AIModel
	if err := tx.Where("provider = ? AND model_id = ? AND model_type = ?", rep.Provider, rep.ModelID, AIModelKindUp).
		Order("id ASC").Find(&rows).Error; err != nil {
		return rep, nil, fmt.Errorf("list provider model group: %w", err)
	}
	return rep, rows, nil
}

// ListProviderModelGroup 返回代表行所属组的全部行（按 id 升序）。
func (s *Store) ListProviderModelGroup(ctx context.Context, id uint) ([]AIModel, error) {
	var rows []AIModel
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		_, group, err := findProviderModelGroupTx(tx, id)
		if err != nil {
			return err
		}
		rows = group
		return nil
	})
	return rows, err
}

// CreateProviderModelGroup 同一事务内创建组内全部行；zeroPatch 用于回写 GORM default 标签跳过的零值字段。
// 组级写锁 + 事务内存在性检查避免并发请求为同一 (provider, model_id) 建出两个组。
func (s *Store) CreateProviderModelGroup(ctx context.Context, rows []AIModel, zeroPatch map[string]any) error {
	if len(rows) == 0 {
		return nil
	}
	provider, modelID := rows[0].Provider, rows[0].ModelID
	var err error
	// SQLite WAL 下先写后读的并发事务可能返回 SQLITE_BUSY，重试整个事务；
	// 重新开始后能看到获胜事务已提交的组，从而命中 ErrProviderModelGroupExists。
	for attempt := 0; attempt < 10; attempt++ {
		err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// 无副作用 UPDATE 获取组级写锁（MySQL 锁匹配范围 / SQLite 库写锁），
			// 串行化同一 (provider, model_id) 的组创建。
			if err := lockProviderModelGroupTx(tx, provider, modelID); err != nil {
				return err
			}
			var count int64
			if err := tx.Model(&AIModel{}).
				Where("provider = ? AND model_id = ? AND model_type = ?", provider, modelID, AIModelKindUp).
				Count(&count).Error; err != nil {
				return fmt.Errorf("check provider model group exists: %w", err)
			}
			if count > 0 {
				return ErrProviderModelGroupExists
			}
			for i := range rows {
				if rows[i].ModelType == "" {
					rows[i].ModelType = AIModelKindUp
				}
				if rows[i].IsUp() {
					rows[i].ProtocolType = defaultUpstreamProtocol(rows[i].ProtocolType)
				}
				if err := tx.Create(&rows[i]).Error; err != nil {
					return fmt.Errorf("create provider model: %w", err)
				}
			}
			if len(zeroPatch) > 0 {
				ids := make([]uint, 0, len(rows))
				for i := range rows {
					ids = append(ids, rows[i].ID)
				}
				if err := tx.Model(&AIModel{}).Where("id IN ?", ids).Updates(zeroPatch).Error; err != nil {
					return fmt.Errorf("patch provider model group: %w", err)
				}
				for i := range rows {
					if err := tx.First(&rows[i], rows[i].ID).Error; err != nil {
						return fmt.Errorf("reload provider model: %w", err)
					}
				}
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
		})
		if err == nil || !isSQLiteBusyError(err) || ctx.Err() != nil {
			break
		}
		for i := range rows {
			rows[i].ID = 0
		}
		time.Sleep(20 * time.Millisecond)
	}
	return err
}

// UpdateProviderModelGroup 同一事务内把 fields 应用到组内全部行，返回更新后的组内行。
func (s *Store) UpdateProviderModelGroup(ctx context.Context, id uint, fields map[string]any) ([]AIModel, error) {
	for _, field := range []string{"provider", "Provider", "model_id", "ModelID"} {
		if _, ok := fields[field]; ok {
			return nil, ErrProviderModelGroupImmutableField
		}
	}
	var out []AIModel
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		rep, _, err := findProviderModelGroupTx(tx, id)
		if err != nil {
			return err
		}
		if len(fields) > 0 {
			if err := tx.Model(&AIModel{}).
				Where("provider = ? AND model_id = ? AND model_type = ?", rep.Provider, rep.ModelID, AIModelKindUp).
				Updates(fields).Error; err != nil {
				return fmt.Errorf("update provider model group: %w", err)
			}
		}
		if err := tx.Where("provider = ? AND model_id = ? AND model_type = ?", rep.Provider, rep.ModelID, AIModelKindUp).
			Order("id ASC").Find(&out).Error; err != nil {
			return fmt.Errorf("reload provider model group: %w", err)
		}
		return nil
	})
	return out, err
}

// DeletedProviderModelGroup 是 DeleteProviderModelGroup 的删除结果：
// ProviderModelIDs 为被删除的组内上游行；ServiceModelIDs 为同一事务内级联删除的
// 空自动下游模型 ID（归零且无入边才删除）。
type DeletedProviderModelGroup struct {
	ProviderModelIDs []uint
	ServiceModelIDs  []uint
}

// DeleteProviderModelGroup 事务内删除组内全部变体及其价目快照与费率行；先清理自动候选边，
// 任一行仍被手工 targets 引用则拒绝（不删任何行）。
//
// 级联删除是明确契约：即使历史 llm_usage_logs.price_id 引用了组内价目，也会连同快照与
// 费率行一起删除；用量明细行与 append-only 的 ai_model_price_corrections 审计行保留。
// 仅直接删除单份价目的 DeleteProviderModelPriceGroup 在存在引用时返回 ErrPriceInUse。
// 组删除后，若组内变体的自动下游模型候选边归零且没有其他路由以其为候选目标，则在同一
// 事务内级联删除该自动下游模型（ServiceModelIDs 返回其 ID）。
func (s *Store) DeleteProviderModelGroup(ctx context.Context, id uint) (DeletedProviderModelGroup, error) {
	var out DeletedProviderModelGroup
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		_, rows, err := findProviderModelGroupTx(tx, id)
		if err != nil {
			return err
		}
		ids := make([]uint, 0, len(rows))
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		var affected []uint
		if err := tx.Model(&AIModelTarget{}).
			Where("upstream_id IN ? AND auto_created = ?", ids, true).
			Distinct("router_id").Pluck("router_id", &affected).Error; err != nil {
			return fmt.Errorf("collect auto group targets: %w", err)
		}
		if err := tx.Where("upstream_id IN ? AND auto_created = ?", ids, true).
			Delete(&AIModelTarget{}).Error; err != nil {
			return fmt.Errorf("delete auto group targets: %w", err)
		}
		var refs int64
		if err := tx.Model(&AIModelTarget{}).
			Where("upstream_id IN ?", ids).Count(&refs).Error; err != nil {
			return fmt.Errorf("count group targets: %w", err)
		}
		if refs > 0 {
			return &ProviderModelGroupTargetRefsError{Count: refs}
		}
		var priceIDs []uint
		if err := tx.Model(&AIModelPrice{}).Where("provider_model_id IN ?", ids).Pluck("id", &priceIDs).Error; err != nil {
			return fmt.Errorf("load group model price ids: %w", err)
		}
		if len(priceIDs) > 0 {
			if err := tx.Where("price_id IN ?", priceIDs).Delete(&AIModelPriceRate{}).Error; err != nil {
				return fmt.Errorf("delete group model price rates: %w", err)
			}
		}
		if err := tx.Where("provider_model_id IN ?", ids).Delete(&AIModelPrice{}).Error; err != nil {
			return fmt.Errorf("delete group model prices: %w", err)
		}
		if err := tx.Where("id IN ? AND model_type = ?", ids, AIModelKindUp).Delete(&AIModel{}).Error; err != nil {
			return fmt.Errorf("delete group provider models: %w", err)
		}
		serviceIDs, err := deleteEmptyAutoServiceModelTx(tx, affected)
		if err != nil {
			return err
		}
		out.ProviderModelIDs = ids
		out.ServiceModelIDs = serviceIDs
		return nil
	})
	return out, err
}

// CreateProviderModelPriceGroup 事务内为组内每行追加同一条价目快照与扩展费率行（ProviderModelID 各自对应）。
func (s *Store) CreateProviderModelPriceGroup(ctx context.Context, id uint, price AIModelPrice, rates []AIModelPriceRate) ([]AIModel, error) {
	if err := validatePriceBase(&price); err != nil {
		return nil, err
	}
	if err := ValidatePriceRates(rates); err != nil {
		return nil, err
	}
	var out []AIModel
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		_, rows, err := findProviderModelGroupTx(tx, id)
		if err != nil {
			return err
		}
		ids := make([]uint, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		// SQLite 以带偏移的字符串存储时间，唯一索引无法可靠拦截同一时刻的不同偏移写法，
		// 因此在 Go 里按 time.Time.Equal 预检；唯一索引仍保留作为并发兜底。
		var existing []AIModelPrice
		if err := tx.Where("provider_model_id IN ?", ids).Find(&existing).Error; err != nil {
			return fmt.Errorf("load group prices: %w", err)
		}
		for _, p := range existing {
			if p.EffectiveAt.Equal(price.EffectiveAt) {
				return ErrProviderModelPriceConflict
			}
		}
		for _, row := range rows {
			p := price
			p.ID = 0
			p.ProviderModelID = row.ID
			if p.CreatedAt.IsZero() {
				p.CreatedAt = time.Now().UTC()
			}
			if err := tx.Create(&p).Error; err != nil {
				return fmt.Errorf("create group price: %w", err)
			}
			if len(rates) > 0 {
				rowRates := make([]AIModelPriceRate, len(rates))
				for i := range rates {
					rowRates[i] = rates[i]
					rowRates[i].ID = 0
					rowRates[i].PriceID = p.ID
				}
				if err := tx.Create(&rowRates).Error; err != nil {
					return fmt.Errorf("create group price rates: %w", err)
				}
			}
		}
		if err := tx.Where("provider = ? AND model_id = ? AND model_type = ?",
			rows[0].Provider, rows[0].ModelID, AIModelKindUp).
			Order("id ASC").Find(&out).Error; err != nil {
			return fmt.Errorf("reload provider model group: %w", err)
		}
		return nil
	})
	return out, err
}

// DeleteProviderModelPriceGroup 事务内删除组内所有行在 priceID 对应生效时刻的价目快照。
// priceID 必须属于组内某行，否则返回 gorm.ErrRecordNotFound。
// 若任一份被删快照仍被历史 llm_usage_logs.price_id 引用则返回 ErrPriceInUse（不删任何行）；
// 这是直接删除单份价目的保护，删除上游模型/模型组时的级联删除不受此限制。
func (s *Store) DeleteProviderModelPriceGroup(ctx context.Context, id, priceID uint) ([]uint, error) {
	var groupIDs []uint
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		_, rows, err := findProviderModelGroupTx(tx, id)
		if err != nil {
			return err
		}
		ids := make([]uint, 0, len(rows))
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		var price AIModelPrice
		if err := tx.First(&price, priceID).Error; err != nil {
			return err
		}
		inGroup := false
		for _, gid := range ids {
			if gid == price.ProviderModelID {
				inGroup = true
				break
			}
		}
		if !inGroup {
			return gorm.ErrRecordNotFound
		}
		// SQLite 下历史行的 effective_at 可能带不同时区偏移字符串，不能用 SQL 等值比较，
		// 改为加载后在 Go 里按 time.Time.Equal 选出同一生效时刻的行再按 ID 删除。
		var prices []AIModelPrice
		if err := tx.Where("provider_model_id IN ?", ids).Find(&prices).Error; err != nil {
			return fmt.Errorf("list group prices: %w", err)
		}
		deleteIDs := make([]uint, 0, len(ids))
		for _, p := range prices {
			if p.EffectiveAt.Equal(price.EffectiveAt) {
				deleteIDs = append(deleteIDs, p.ID)
			}
		}
		if len(deleteIDs) > 0 {
			var used int64
			if err := tx.Model(&LLMUsageLog{}).Where("price_id IN ?", deleteIDs).Count(&used).Error; err != nil {
				return fmt.Errorf("count group price usage logs: %w", err)
			}
			if used > 0 {
				return ErrPriceInUse
			}
			if err := tx.Where("price_id IN ?", deleteIDs).Delete(&AIModelPriceRate{}).Error; err != nil {
				return fmt.Errorf("delete group price rates: %w", err)
			}
			if err := tx.Where("id IN ?", deleteIDs).Delete(&AIModelPrice{}).Error; err != nil {
				return fmt.Errorf("delete group prices: %w", err)
			}
		}
		groupIDs = ids
		return nil
	})
	return groupIDs, err
}

// AddProviderModelVariant 事务内为模型组添加一个凭据变体：复制代表行的模型级字段与全部价目快照
// （含未来生效的快照及其费率行，保证组级纠错/删除仍能覆盖所有变体）。
// enabled=false / quota_day=0 / use_upstream_cost=false 会在事务内补写（绕过 GORM default 跳过零值）。
func (s *Store) AddProviderModelVariant(ctx context.Context, representativeID, credentialID uint, url string, enabled bool) (*AIModel, error) {
	var created AIModel
	var err error
	// SQLite WAL 下先读后写的并发事务可能立即返回 SQLITE_BUSY（快照冲突），重试整个事务；
	// 重新开始后能看到获胜事务已提交的变体，从而命中重复凭据检查。
	for attempt := 0; attempt < 10; attempt++ {
		err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// 先读取传入行定位所属组 (provider, model_id)，行不存在时返回 gorm.ErrRecordNotFound。
			var rep AIModel
			if err := tx.First(&rep, representativeID).Error; err != nil {
				return err
			}
			if !rep.IsUp() {
				return ErrNotUpstreamModel
			}
			// 对组内全部行做无副作用 UPDATE 获取组级写锁（MySQL 锁全部匹配行 / SQLite 库写锁），
			// 串行化同组变体创建，避免不同行 ID 并发请求绕过重复凭据检查。
			if err := lockProviderModelGroupTx(tx, rep.Provider, rep.ModelID); err != nil {
				return err
			}
			// 加锁后重新读取组内行（MySQL 用锁定读确保 current read，看到并发已提交的变体）。
			var rows []AIModel
			if err := currentRead(tx.Where("provider = ? AND model_id = ? AND model_type = ?",
				rep.Provider, rep.ModelID, AIModelKindUp).Order("id ASC")).Find(&rows).Error; err != nil {
				return fmt.Errorf("list provider model group: %w", err)
			}
			foundRep := false
			for _, r := range rows {
				if r.ID == representativeID {
					rep = r
					foundRep = true
				}
			}
			if !foundRep {
				return gorm.ErrRecordNotFound
			}
			for _, r := range rows {
				if r.CredentialID == credentialID {
					return ErrProviderModelVariantExists
				}
			}
			if strings.TrimSpace(url) == "" {
				url = rep.URL
			}
			created = rep
			created.ID = 0
			created.CredentialID = credentialID
			created.URL = url
			created.Enabled = enabled
			created.CreatedAt = time.Time{}
			created.UpdatedAt = time.Time{}
			created.ModelType = AIModelKindUp
			// 协议列在 up 行必须非空：代表行为空时按默认协议补齐（down 行不走此路径）。
			created.ProtocolType = defaultUpstreamProtocol(created.ProtocolType)
			if err := tx.Create(&created).Error; err != nil {
				return fmt.Errorf("create provider model variant: %w", err)
			}
			patch := map[string]any{}
			if !enabled {
				patch["enabled"] = false
			}
			if rep.QuotaDay == 0 {
				patch["quota_day"] = 0
			}
			if !rep.UseUpstreamCost {
				patch["use_upstream_cost"] = false
			}
			if len(patch) > 0 {
				if err := tx.Model(&AIModel{}).Where("id = ?", created.ID).Updates(patch).Error; err != nil {
					return fmt.Errorf("patch provider model variant: %w", err)
				}
			}
			var repPrices []AIModelPrice
			if err := tx.Where("provider_model_id = ?", rep.ID).
				Order("effective_at DESC").Find(&repPrices).Error; err != nil {
				return fmt.Errorf("load representative prices: %w", err)
			}
			for _, price := range repPrices {
				copied := price
				copied.ID = 0
				copied.ProviderModelID = created.ID
				copied.CreatedAt = time.Time{}
				if err := tx.Create(&copied).Error; err != nil {
					return fmt.Errorf("copy price to variant: %w", err)
				}
				var priceRates []AIModelPriceRate
				if err := tx.Where("price_id = ?", price.ID).
					Order("component ASC, period ASC, context_min_tokens ASC").
					Find(&priceRates).Error; err != nil {
					return fmt.Errorf("load representative price rates: %w", err)
				}
				if len(priceRates) > 0 {
					for i := range priceRates {
						priceRates[i].ID = 0
						priceRates[i].PriceID = copied.ID
					}
					if err := tx.Create(&priceRates).Error; err != nil {
						return fmt.Errorf("copy price rates to variant: %w", err)
					}
				}
			}
			if err := tx.First(&created, created.ID).Error; err != nil {
				return fmt.Errorf("reload provider model variant: %w", err)
			}
			var groupRows []AIModel
			if err := currentRead(tx.Where("provider = ? AND model_id = ? AND model_type = ?",
				rep.Provider, rep.ModelID, AIModelKindUp).Order("id ASC")).Find(&groupRows).Error; err != nil {
				return fmt.Errorf("reload provider model group for auto service model: %w", err)
			}
			if res, err := ensureAutoServiceModelsTx(tx, groupRows); err != nil {
				return err
			} else if res.Skipped {
				slog.Warn("auto service model skipped: name key already taken",
					"provider", rep.Provider, "model_id", rep.ModelID)
			}
			return nil
		})
		if err == nil || !isSQLiteBusyError(err) || ctx.Err() != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		return nil, err
	}
	return &created, nil
}

// isSQLiteBusyError 判断是否为 SQLite 写锁/快照冲突导致的可重试暂时性错误。
func isSQLiteBusyError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "database is locked")
}

// ListProviderModelCurrentPrices 返回 ids 中每个模型在 now 时刻生效的价目快照（含费率行；无生效价目的 ID 不在 map 中）。
func (s *Store) ListProviderModelCurrentPrices(ctx context.Context, ids []uint, now time.Time) (map[uint]PriceSnapshot, error) {
	out := make(map[uint]PriceSnapshot)
	if len(ids) == 0 {
		return out, nil
	}
	var rows []AIModelPrice
	if err := s.db.WithContext(ctx).
		Where("provider_model_id IN ?", ids).
		Order("provider_model_id ASC, effective_at DESC").
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list current provider model prices: %w", err)
	}
	latest := make(map[uint]AIModelPrice, len(ids))
	for _, row := range rows {
		if row.EffectiveAt.After(now) {
			continue
		}
		if prev, ok := latest[row.ProviderModelID]; !ok || row.EffectiveAt.After(prev.EffectiveAt) {
			latest[row.ProviderModelID] = row
		}
	}
	if len(latest) == 0 {
		return out, nil
	}
	priceIDs := make([]uint, 0, len(latest))
	for _, p := range latest {
		priceIDs = append(priceIDs, p.ID)
	}
	var rates []AIModelPriceRate
	if err := s.db.WithContext(ctx).
		Where("price_id IN ?", priceIDs).
		Order("component ASC, period ASC, context_min_tokens ASC").
		Find(&rates).Error; err != nil {
		return nil, fmt.Errorf("list current provider model price rates: %w", err)
	}
	grouped := make(map[uint][]AIModelPriceRate, len(latest))
	for _, r := range rates {
		grouped[r.PriceID] = append(grouped[r.PriceID], r)
	}
	for id, p := range latest {
		snapRates := grouped[p.ID]
		if snapRates == nil {
			snapRates = []AIModelPriceRate{}
		}
		sortPriceRates(snapRates)
		out[id] = PriceSnapshot{Price: p, Rates: snapRates}
	}
	return out, nil
}

// ListProviderModelPriceGroupAt 返回组内与 priceID 同一生效时刻的全部价目行（按 id 升序）。
// priceID 不属于该组或组不存在时返回 gorm.ErrRecordNotFound。
func (s *Store) ListProviderModelPriceGroupAt(ctx context.Context, groupID, priceID uint) ([]AIModelPrice, error) {
	db := s.db.WithContext(ctx)
	_, rows, err := findProviderModelGroupTx(db, groupID)
	if err != nil {
		return nil, err
	}
	ids := make([]uint, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	var price AIModelPrice
	if err := db.First(&price, priceID).Error; err != nil {
		return nil, err
	}
	inGroup := false
	for _, gid := range ids {
		if gid == price.ProviderModelID {
			inGroup = true
			break
		}
	}
	if !inGroup {
		return nil, gorm.ErrRecordNotFound
	}
	var prices []AIModelPrice
	if err := db.Where("provider_model_id IN ?", ids).Order("id ASC").Find(&prices).Error; err != nil {
		return nil, fmt.Errorf("list provider model group prices: %w", err)
	}
	out := make([]AIModelPrice, 0, len(ids))
	for _, p := range prices {
		if p.EffectiveAt.Equal(price.EffectiveAt) {
			out = append(out, p)
		}
	}
	return out, nil
}
