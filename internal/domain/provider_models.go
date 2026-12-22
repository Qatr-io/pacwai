package domain

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

const (
	providerModelCatalogLimit = 512
	providerModelIDByteLimit  = 256
)

// normalizeProviderModels validates and deterministically normalizes a manually
// administered model catalog. IDs are trimmed and compared case-sensitively;
// disabled entries never retain the default flag.
func normalizeProviderModels(entries []models.ProviderModel) ([]models.ProviderModel, error) {
	if len(entries) > providerModelCatalogLimit {
		return nil, org.ErrInvalidf("catalog size limit: at most %d model entries", providerModelCatalogLimit)
	}

	out := make([]models.ProviderModel, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	explicitDefaults := 0
	for _, entry := range entries {
		model := entry
		model.ID = strings.TrimSpace(model.ID)
		if model.ID == "" {
			return nil, org.ErrInvalidf("model ID %q must not be empty", entry.ID)
		}
		if strings.ContainsRune(model.ID, '#') {
			return nil, org.ErrInvalidf("model ID %q must not contain #", model.ID)
		}
		if strings.IndexFunc(model.ID, unicode.IsControl) >= 0 {
			return nil, org.ErrInvalidf("model ID %q must not contain control characters", model.ID)
		}
		if !utf8.ValidString(model.ID) {
			return nil, org.ErrInvalidf("model ID must be valid UTF-8")
		}
		if len(model.ID) > providerModelIDByteLimit {
			return nil, org.ErrInvalidf("catalog size limit: model ID %q exceeds %d UTF-8 bytes", model.ID, providerModelIDByteLimit)
		}
		if _, duplicate := seen[model.ID]; duplicate {
			return nil, org.ErrInvalidf("duplicate model IDs: %q", model.ID)
		}
		seen[model.ID] = struct{}{}

		if model.Enabled {
			if model.IsDefault {
				explicitDefaults++
				if explicitDefaults > 1 {
					return nil, org.ErrInvalidf("multiple enabled explicit defaults are not allowed")
				}
			}
		} else {
			model.IsDefault = false
		}
		out = append(out, model)
	}

	if explicitDefaults == 0 {
		for i := range out {
			if out[i].Enabled {
				out[i].IsDefault = true
				break
			}
		}
	}
	return out, nil
}

// SetModelProviderModels replaces the manually administered catalog for one
// local provider definition. Validation happens under the provider mutation
// lock, so a rejected catalog cannot change stored data.
func (s *Service) SetModelProviderModels(ctx context.Context, id string, entries []models.ProviderModel) (*models.ModelProvider, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockProviderMutation(ctx, tx, id); err != nil {
		return nil, err
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT true FROM model_provider WHERE id=$1`, id).Scan(&exists); err != nil {
		if err == pgx.ErrNoRows {
			return nil, org.ErrNotFoundf("model provider not found")
		}
		return nil, err
	}

	normalized, err := normalizeProviderModels(entries)
	if err != nil {
		return nil, err
	}
	modelsJSON, err := json.Marshal(normalized)
	if err != nil {
		return nil, fmt.Errorf("encode model provider models: %w", err)
	}
	tag, err := tx.Exec(ctx, `UPDATE model_provider SET models=$2::jsonb WHERE id=$1`, id, json.RawMessage(modelsJSON))
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, org.ErrNotFoundf("model provider not found")
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetModelProvider(ctx, id)
}
