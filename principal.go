package mnemo

import (
	"context"
	"errors"

	"github.com/DrewGGM/mnemo/internal/store"
)

// ErrUnauthenticated reports an API key that is malformed, unknown or
// revoked.
var ErrUnauthenticated = errors.New("unauthenticated")

// ErrNotFound reports an identifier that does not exist or that the
// principal cannot reach; the two are indistinguishable (FR-19).
var ErrNotFound = errors.New("not found")

// Principal is who an API key authenticates.
type Principal struct {
	TenantID [16]byte
	KeyID    [16]byte
	// Scopes holds read, write or admin.
	Scopes []string
	// SubjectID, if not nil, is the only subject the key reaches.
	SubjectID *string
}

// Authenticate returns the principal of an API key, ErrUnauthenticated if
// the key is not valid, or ErrUnavailable if the database cannot answer.
func (m *Memory) Authenticate(ctx context.Context, plaintext string) (Principal, error) {
	p, err := store.LookupKey(ctx, m.pool, plaintext)
	if errors.Is(err, store.ErrKeyNotFound) {
		return Principal{}, ErrUnauthenticated
	}
	if err != nil {
		return Principal{}, err
	}
	return Principal(p), nil
}

// Fact returns the fact id with its sources, whatever its status, if it
// belongs to the tenant of p and, when p is bound to a subject, to that
// subject; otherwise ErrNotFound.
func (m *Memory) Fact(ctx context.Context, p Principal, id [16]byte) (Fact, error) {
	f, found, err := store.FactByID(ctx, m.pool, p.TenantID, p.SubjectID, id)
	switch {
	case err != nil:
		return Fact{}, err
	case !found:
		return Fact{}, ErrNotFound
	}
	return toFact(f), nil
}
