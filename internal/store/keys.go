package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A key is "mnemo_", 8 hex characters that name it in logs, "_" and 32
// random bytes in unpadded base64url (ADR-0003).
const (
	keyScheme   = "mnemo_"
	prefixBytes = 4
	secretBytes = 32
)

var keyLen = len(keyScheme) + hex.EncodedLen(prefixBytes) + 1 + base64.RawURLEncoding.EncodedLen(secretBytes)

// ErrKeyNotFound reports a key that is malformed, unknown or revoked.
var ErrKeyNotFound = errors.New("api key not found")

// Principal is who a key authenticates: its tenant, its scopes and, if the
// key is bound to one, its only subject.
type Principal struct {
	TenantID  [16]byte
	KeyID     [16]byte
	Scopes    []string
	SubjectID *string
}

// CreateTenant creates the tenant name as mnemo_admin and returns its
// identifier.
func CreateTenant(ctx context.Context, adminURL, name string) ([16]byte, error) {
	var id [16]byte
	if strings.TrimSpace(name) == "" {
		return id, errors.New("create tenant: the name is empty")
	}
	conn, err := connectAdmin(ctx, adminURL)
	if err != nil {
		return id, fmt.Errorf("create tenant: %w", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	if err := conn.QueryRow(ctx, "INSERT INTO tenants (name) VALUES ($1) RETURNING id", name).Scan(&id); err != nil {
		return id, fmt.Errorf("create tenant: %w", err)
	}
	return id, nil
}

// CreateKey creates a key of tenantID with scopes, each of read, write and
// admin, bound to subjectID unless it is nil, as mnemo_admin. It returns
// the key, which is not stored and cannot be shown again: only its SHA-256
// is kept.
func CreateKey(ctx context.Context, adminURL string, tenantID [16]byte, scopes []string, subjectID *string) (string, error) {
	if err := validateKey(scopes, subjectID); err != nil {
		return "", fmt.Errorf("create key: %w", err)
	}
	key := newKey()
	sum := sha256.Sum256([]byte(key))
	conn, err := connectAdmin(ctx, adminURL)
	if err != nil {
		return "", fmt.Errorf("create key: %w", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	_, err = conn.Exec(ctx,
		"INSERT INTO api_keys (tenant_id, key_hash, prefix, scopes, subject_id) VALUES ($1, $2, $3, $4, $5)",
		tenantID, sum[:], key[len(keyScheme):len(keyScheme)+hex.EncodedLen(prefixBytes)], scopes, subjectID)
	if err != nil {
		return "", fmt.Errorf("create key: %w", err)
	}
	return key, nil
}

func validateKey(scopes []string, subjectID *string) error {
	if len(scopes) == 0 {
		return errors.New("no scopes")
	}
	for i, s := range scopes {
		if s != "read" && s != "write" && s != "admin" {
			return fmt.Errorf("scope %q is not read, write or admin", s)
		}
		if slices.Contains(scopes[:i], s) {
			return fmt.Errorf("scope %q is repeated", s)
		}
	}
	if subjectID != nil && *subjectID == "" {
		return errors.New("the subject is empty")
	}
	return nil
}

func newKey() string {
	prefix := make([]byte, prefixBytes)
	secret := make([]byte, secretBytes)
	_, _ = rand.Read(prefix) // crypto/rand.Read never returns an error
	_, _ = rand.Read(secret)
	return keyScheme + hex.EncodeToString(prefix) + "_" + base64.RawURLEncoding.EncodeToString(secret)
}

// LookupKey returns the principal of key if it exists and is not revoked,
// and ErrKeyNotFound otherwise. The tenant is unknown until the key is
// found, so it reads through mnemo_lookup_api_key, the SECURITY DEFINER
// function of ADR-0007, and not under WithScope.
func LookupKey(ctx context.Context, pool *pgxpool.Pool, key string) (Principal, error) {
	var p Principal
	if len(key) != keyLen || !strings.HasPrefix(key, keyScheme) {
		return p, ErrKeyNotFound
	}
	sum := sha256.Sum256([]byte(key))
	conn, err := acquire(ctx, pool)
	if err == nil {
		defer conn.Release()
		err = conn.QueryRow(ctx, "SELECT tenant_id, key_id, scopes, subject_id FROM mnemo_lookup_api_key($1)",
			sum[:]).Scan(&p.TenantID, &p.KeyID, &p.Scopes, &p.SubjectID)
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Principal{}, ErrKeyNotFound
	case err != nil && unavailable(err):
		return Principal{}, fmt.Errorf("%w: lookup key: %w", ErrUnavailable, err)
	case err != nil:
		return Principal{}, fmt.Errorf("lookup key: %w", err)
	}
	return p, nil
}

// connectAdmin connects as mnemo_admin. pgx quotes the connection string in
// parse errors and masks the password only on a best-effort basis, so that
// error is replaced, never wrapped.
func connectAdmin(ctx context.Context, adminURL string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(adminURL)
	if err != nil {
		return nil, errors.New("MNEMO_ADMIN_DATABASE_URL is not a valid connection string")
	}
	return pgx.ConnectConfig(ctx, cfg)
}
