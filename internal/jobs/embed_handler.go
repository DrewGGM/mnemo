package jobs

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/DrewGGM/mnemo/internal/store"
)

// EmbedEpisodes returns the handler of embed jobs, which a write queues
// when it stores its episodes without embeddings because the embedder
// failed: it embeds the episodes of the job that still have none, and its
// Commit stores their vectors.
func EmbedEpisodes(pool *pgxpool.Pool, embed Embed) Handler {
	return func(ctx context.Context, job store.Job) (Commit, error) {
		batch, err := readBatch(job)
		if err != nil {
			return nil, err
		}
		s := job.Scope()
		eps, err := store.EpisodesToEmbed(ctx, pool, s, batchIDs(batch))
		if err != nil {
			return nil, stageFailed("reading the episodes failed", err)
		}
		ids, texts := make([][16]byte, len(eps)), make([]string, len(eps))
		for i, e := range eps {
			ids[i], texts[i] = e.ID, e.Content
		}
		var vecs [][]float32
		if len(eps) > 0 {
			if vecs, err = embed(ctx, texts); err != nil {
				return nil, stageFailed("embedding the episodes failed", err)
			}
		}
		return func(ctx context.Context, tx pgx.Tx) (any, error) {
			if err := store.SetEmbeddings(ctx, tx, s, ids, vecs); err != nil {
				return nil, err
			}
			return map[string]int{"episodes": len(ids)}, nil
		}, nil
	}
}
