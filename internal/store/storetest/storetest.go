//go:build integration

// Package storetest gives the integration tests of the adapters, which may
// not import internal/store (ADR-0007, decision 3), the tenants and keys
// that only the admin subcommands create otherwise.
package storetest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"sync"
	"testing"

	"github.com/DrewGGM/mnemo/internal/store"
)

// url returns the URL in env, or the development default of
// docker-compose.yml for role.
func url(env, role string) string {
	if u := os.Getenv(env); u != "" {
		return u
	}
	port := os.Getenv("MNEMO_DB_PORT")
	if port == "" {
		port = "55432"
	}
	return "postgres://" + role + ":" + role + "_dev@127.0.0.1:" + port + "/mnemo?sslmode=disable"
}

// AppURL is the shared development database as mnemo_app.
func AppURL() string { return url("MNEMO_TEST_DATABASE_URL", "mnemo_app") }

func adminURL() string { return url("MNEMO_TEST_ADMIN_DATABASE_URL", "mnemo_admin") }

// migrateOnce brings the shared database to the latest schema, whether or
// not the admin service of Compose ran first.
var migrateOnce = sync.OnceValue(func() error {
	return store.Migrate(context.Background(), adminURL())
})

// Tenant migrates the shared database if needed and creates a tenant of the
// test's own in it.
func Tenant(t testing.TB) [16]byte {
	t.Helper()
	if err := migrateOnce(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	id, err := store.CreateTenant(t.Context(), adminURL(), "test-"+hex.EncodeToString(b))
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	return id
}

// Key creates a key of tenant with scopes, bound to subject unless it is "".
func Key(t testing.TB, tenant [16]byte, subject string, scopes ...string) string {
	t.Helper()
	var bound *string
	if subject != "" {
		bound = &subject
	}
	key, err := store.CreateKey(t.Context(), adminURL(), tenant, scopes, bound)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	return key
}
