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

package admin

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"aigate/internal/billing"
	"aigate/internal/httpx"
	"aigate/internal/model"
)

type modelGroupCreateRequest struct {
	Provider          string           `json:"provider"`
	ModelID           string           `json:"model_id"`
	ModelName         string           `json:"model_name"`
	URL               string           `json:"url"`
	ModelType         string           `json:"model_type"`
	BillingMode       string           `json:"billing_mode"`
	CustomHTTPHeaders *json.RawMessage `json:"custom_http_headers"`
	QuotaDay          *int             `json:"quota_day"`
	RPMLimit          *int             `json:"rpm_limit"`
	TPMLimit          *int             `json:"tpm_limit"`
	Enabled           *bool            `json:"enabled"`
	Currency          string           `json:"currency"`
	EnablePeakPricing *bool            `json:"enable_peak_pricing"`
	UseUpstreamCost   *bool            `json:"use_upstream_cost"`
	ContextWindow     *int             `json:"context_window"`
	MaxOutputTokens   *int             `json:"max_output_tokens"`
	SupportsImage     *bool            `json:"supports_image"`
	EffortLevels      *[]string        `json:"effort_levels"`
	CompatOptions     *json.RawMessage `json:"compat_options"`
	CredentialIDs     []uint           `json:"credential_ids"`
}

type modelGroupUpdateRequest struct {
	ModelName         *string          `json:"model_name"`
	ModelType         *string          `json:"model_type"`
	BillingMode       *string          `json:"billing_mode"`
	CustomHTTPHeaders *json.RawMessage `json:"custom_http_headers"`
	QuotaDay          *int             `json:"quota_day"`
	RPMLimit          *int             `json:"rpm_limit"`
	TPMLimit          *int             `json:"tpm_limit"`
	Currency          *string          `json:"currency"`
	EnablePeakPricing *bool            `json:"enable_peak_pricing"`
	UseUpstreamCost   *bool            `json:"use_upstream_cost"`
	ContextWindow     *int             `json:"context_window"`
	MaxOutputTokens   *int             `json:"max_output_tokens"`
	SupportsImage     *bool            `json:"supports_image"`
	EffortLevels      *[]string        `json:"effort_levels"`
	CompatOptions     *json.RawMessage `json:"compat_options"`
}

type modelGroupVariantRequest struct {
	CredentialID *uint  `json:"credential_id"`
	URL          string `json:"url"`
	Enabled      *bool  `json:"enabled"`
}

func dedupeUint(in []uint) []uint {
	seen := make(map[uint]bool, len(in))
	out := make([]uint, 0, len(in))
	for _, v := range in {
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// validateGroupCredentialIDs 校验凭据变体列表：非空、不能混用 0 与正数、正数凭据必须存在。
func validateGroupCredentialIDs(r *http.Request, store *model.Store, raw []uint) ([]uint, string, error) {
	ids := dedupeUint(raw)
	if len(ids) == 0 {
		return nil, "credential_ids is required", nil
	}
	hasZero, hasPositive := false, false
	for _, id := range ids {
		if id == 0 {
			hasZero = true
		} else {
			hasPositive = true
		}
	}
	if hasZero && hasPositive {
		return nil, "credential_ids must not mix 0 with real credentials", nil
	}
	for _, id := range ids {
		if id == 0 {
			continue
		}
		ok, err := credentialExists(r.Context(), store, id)
		if err != nil {
			return nil, "", err
		}
		if !ok {
			return nil, fmt.Sprintf("credential %d not found", id), nil
		}
	}
	return ids, "", nil
}

// handleCreateModelGroup 实现 POST /admin/provider-model-groups。
func handleCreateModelGroup(store *model.Store, src *billing.StoreSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req modelGroupCreateRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		baseReq := modelCreateRequest{
			Provider: req.Provider, ModelID: req.ModelID, ModelName: req.ModelName, URL: req.URL,
			ModelType: req.ModelType, BillingMode: req.BillingMode,
			CustomHTTPHeaders: req.CustomHTTPHeaders, QuotaDay: req.QuotaDay,
			RPMLimit: req.RPMLimit, TPMLimit: req.TPMLimit, Enabled: req.Enabled,
			Currency: req.Currency, EnablePeakPricing: req.EnablePeakPricing, UseUpstreamCost: req.UseUpstreamCost,
			ContextWindow: req.ContextWindow, MaxOutputTokens: req.MaxOutputTokens,
			SupportsImage: req.SupportsImage, EffortLevels: req.EffortLevels, CompatOptions: req.CompatOptions,
		}
		base, zeroPatch, msg := buildModelFromCreateRequest(&baseReq)
		if msg != "" {
			httpx.WriteError(w, http.StatusBadRequest, msg)
			return
		}
		credIDs, msg, err := validateGroupCredentialIDs(r, store, req.CredentialIDs)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		if msg != "" {
			httpx.WriteError(w, http.StatusBadRequest, msg)
			return
		}
		rows := make([]model.ProviderModel, 0, len(credIDs))
		for _, cid := range credIDs {
			row := *base
			row.ID = 0
			row.CredentialID = cid
			rows = append(rows, row)
		}
		if err := store.CreateProviderModelGroup(r.Context(), rows, zeroPatch); err != nil {
			if errors.Is(err, model.ErrProviderModelGroupExists) {
				httpx.WriteError(w, http.StatusConflict, "a provider model group with this provider and model_id already exists")
				return
			}
			writeInternalError(w, err)
			return
		}
		for i := range rows {
			invalidateModel(src, rows[i].ID)
		}
		out := make([]modelResponse, 0, len(rows))
		for i := range rows {
			out = append(out, toModelResponse(&rows[i]))
		}
		httpx.WriteJSON(w, http.StatusCreated, map[string]any{"models": out})
	}
}

// handleUpdateModelGroup 实现 PUT /admin/provider-model-groups/{id}：模型级字段事务同步全组。
func handleUpdateModelGroup(store *model.Store, src *billing.StoreSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid model id")
			return
		}
		var req modelGroupUpdateRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		if _, err := store.GetProviderModel(r.Context(), id); err != nil {
			writeLookupError(w, err, "model")
			return
		}
		ur := modelUpdateRequest{
			ModelName: req.ModelName, ModelType: req.ModelType, BillingMode: req.BillingMode,
			CustomHTTPHeaders: req.CustomHTTPHeaders, QuotaDay: req.QuotaDay,
			RPMLimit: req.RPMLimit, TPMLimit: req.TPMLimit, Currency: req.Currency,
			EnablePeakPricing: req.EnablePeakPricing, UseUpstreamCost: req.UseUpstreamCost,
			ContextWindow: req.ContextWindow, MaxOutputTokens: req.MaxOutputTokens,
			SupportsImage: req.SupportsImage, EffortLevels: req.EffortLevels, CompatOptions: req.CompatOptions,
		}
		if msg := validateModelUpdate(&ur); msg != "" {
			httpx.WriteError(w, http.StatusBadRequest, msg)
			return
		}
		fields, msg := modelUpdateFields(&ur)
		if msg != "" {
			httpx.WriteError(w, http.StatusBadRequest, msg)
			return
		}
		if req.ModelType != nil {
			newIsDecision := IsDecisionModelType(*req.ModelType)
			rows, err := store.ListProviderModelGroup(r.Context(), id)
			if err != nil {
				writeLookupError(w, err, "model")
				return
			}
			for _, row := range rows {
				if IsDecisionModelType(row.ModelType) == newIsDecision {
					continue
				}
				targets, err := store.CountProviderModelTargets(r.Context(), row.ID)
				if err != nil {
					writeInternalError(w, err)
					return
				}
				if targets > 0 {
					httpx.WriteError(w, http.StatusBadRequest,
						fmt.Sprintf("model is a target of %d service model(s); detach it before changing model_type family", targets))
					return
				}
			}
		}
		headers, present, err := resolveCustomHeaders(ur.CustomHTTPHeaders)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		if present {
			fields["custom_http_headers"] = headers
		}
		compat, present, err := resolveCompatOptions(ur.CompatOptions)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		if present {
			fields["compat_options"] = compat
		}
		rows, err := store.UpdateProviderModelGroup(r.Context(), id, fields)
		if err != nil {
			if errors.Is(err, model.ErrProviderModelGroupImmutableField) {
				httpx.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeLookupError(w, err, "model")
			return
		}
		for _, row := range rows {
			invalidateModel(src, row.ID)
		}
		out, err := toModelResponsesWithPrice(r, store, rows)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"models": out})
	}
}

// handleDeleteModelGroup 实现 DELETE /admin/provider-model-groups/{id}。
func handleDeleteModelGroup(store *model.Store, src *billing.StoreSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid model id")
			return
		}
		if _, err := store.GetProviderModel(r.Context(), id); err != nil {
			writeLookupError(w, err, "model")
			return
		}
		deleted, err := store.DeleteProviderModelGroup(r.Context(), id)
		if err != nil {
			var refErr *model.ProviderModelGroupTargetRefsError
			if errors.As(err, &refErr) {
				httpx.WriteError(w, http.StatusConflict,
					fmt.Sprintf("provider model is referenced by %d service model target(s); detach them before deleting", refErr.Count))
				return
			}
			writeLookupError(w, err, "model")
			return
		}
		for _, rowID := range deleted {
			invalidateModel(src, rowID)
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// handleCreateModelGroupPrice 实现 POST /admin/provider-model-groups/{id}/prices：事务写全组价目。
func handleCreateModelGroupPrice(store *model.Store, src *billing.StoreSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid model id")
			return
		}
		var req priceCreateRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		rep, err := store.GetProviderModel(r.Context(), id)
		if err != nil {
			writeLookupError(w, err, "model")
			return
		}
		price, msg := parsePriceCreate(req, rep.Currency)
		if msg != "" {
			httpx.WriteError(w, http.StatusBadRequest, msg)
			return
		}
		rows, err := store.CreateProviderModelPriceGroup(r.Context(), id, *price)
		if err != nil {
			if errors.Is(err, model.ErrProviderModelPriceConflict) || isDuplicateWriteError(err) {
				httpx.WriteError(w, http.StatusConflict,
					fmt.Sprintf("a price for model %d already exists at %s", id, price.EffectiveAt.UTC().Format(time.RFC3339)))
				return
			}
			writeLookupError(w, err, "model")
			return
		}
		for _, row := range rows {
			invalidateModel(src, row.ID)
		}
		out, err := toModelResponsesWithPrice(r, store, rows)
		if err != nil {
			writeInternalError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusCreated, map[string]any{"models": out})
	}
}

// handleDeleteModelGroupPrice 实现 DELETE /admin/provider-model-groups/{id}/prices/{price_id}。
func handleDeleteModelGroupPrice(store *model.Store, src *billing.StoreSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid model id")
			return
		}
		priceID, ok := httpx.ParseUintID(r, "price_id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid price id")
			return
		}
		if _, err := store.GetProviderModel(r.Context(), id); err != nil {
			writeLookupError(w, err, "model")
			return
		}
		ids, err := store.DeleteProviderModelPriceGroup(r.Context(), id, priceID)
		if err != nil {
			if model.IsNotFound(err) {
				httpx.WriteError(w, http.StatusNotFound, "price not found")
				return
			}
			writeInternalError(w, err)
			return
		}
		for _, rowID := range ids {
			invalidateModel(src, rowID)
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// handleCreateModelGroupVariant 实现 POST /admin/provider-model-groups/{id}/variants。
func handleCreateModelGroupVariant(store *model.Store, src *billing.StoreSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpx.ParseUintID(r, "id")
		if !ok {
			httpx.WriteError(w, http.StatusBadRequest, "invalid model id")
			return
		}
		if _, err := store.GetProviderModel(r.Context(), id); err != nil {
			writeLookupError(w, err, "model")
			return
		}
		var req modelGroupVariantRequest
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		if req.CredentialID == nil {
			httpx.WriteError(w, http.StatusBadRequest, "credential_id is required")
			return
		}
		credID := *req.CredentialID
		if credID > 0 {
			ok, err := credentialExists(r.Context(), store, credID)
			if err != nil {
				writeInternalError(w, err)
				return
			}
			if !ok {
				httpx.WriteError(w, http.StatusBadRequest, fmt.Sprintf("credential %d not found", credID))
				return
			}
		}
		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		}
		created, err := store.AddProviderModelVariant(r.Context(), id, credID, req.URL, enabled)
		if err != nil {
			switch {
			case errors.Is(err, model.ErrProviderModelVariantExists):
				httpx.WriteError(w, http.StatusConflict, "a variant with this credential already exists in the model group")
			case model.IsNotFound(err):
				writeLookupError(w, err, "model")
			default:
				writeInternalError(w, err)
			}
			return
		}
		invalidateModel(src, created.ID)
		out, err := toModelResponsesWithPrice(r, store, []model.ProviderModel{*created})
		if err != nil {
			writeInternalError(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusCreated, map[string]any{"model": out[0]})
	}
}
