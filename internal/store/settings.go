package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrSettingMismatch reports a setting of the instance that holds another
// value than the one the process was started with.
var ErrSettingMismatch = errors.New("instance setting mismatch")

// EnsureSetting records value under key if the key has none, and returns
// ErrSettingMismatch, naming both values, if it holds another one. Two
// processes starting at once both succeed with the same value.
func EnsureSetting(ctx context.Context, pool *pgxpool.Pool, key, value string) error {
	var stored string
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO instance_settings (key, value) VALUES ($1, $2) ON CONFLICT (key) DO NOTHING", key, value); err != nil {
			return err
		}
		return tx.QueryRow(ctx, "SELECT value FROM instance_settings WHERE key = $1", key).Scan(&stored)
	})
	if err != nil {
		return wrapUnavailable(fmt.Errorf("ensure setting %s: %w", key, err))
	}
	if stored != value {
		return fmt.Errorf("%w: %s is %q in the database, %q in this process", ErrSettingMismatch, key, stored, value)
	}
	return nil
}

// EnsureEmbedModel records the embedding model of the stored vectors, or
// fails if they come from another one: vectors of two models are not
// comparable (ADR-0006, decision 4).
func EnsureEmbedModel(ctx context.Context, pool *pgxpool.Pool, model string) error {
	return EnsureSetting(ctx, pool, "embed_model", model)
}
