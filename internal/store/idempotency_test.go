//go:build integration

package store

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// The key row and the episodes share one transaction: a key that the CHECK
// of idempotency_keys rejects leaves no episode behind.
func TestFR2_KeyRowSharesTheEpisodesTransaction(t *testing.T) {
	pool := devPool(t)
	s := devScope(t)
	vec := make([]float32, 1024)
	vec[0] = 1
	_, err := WriteEpisodes(t.Context(), pool, s, Write{SessionID: "s-1", Key: strings.Repeat("k", 300),
		Episodes: []NewEpisode{{Role: "user", Content: "x", Trust: "user", Embedding: vec}}})
	if err == nil {
		t.Fatal("a 300-byte key was stored")
	}
	var n int
	if err := WithScope(t.Context(), pool, s, func(tx pgx.Tx) error {
		return tx.QueryRow(t.Context(), "SELECT count(*) FROM episodes WHERE subject_id = $1", s.SubjectID).Scan(&n)
	}); err != nil || n != 0 {
		t.Errorf("episodes after the rejected key = %d, %v; want 0", n, err)
	}
}
