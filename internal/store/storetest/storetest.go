//go:build integration

// Package storetest gives the integration tests of the adapters, which may
// not import internal/store (ADR-0007, decision 3), the tenants and keys
// that only the admin subcommands create otherwise, and the databases of
// their own that the tests of the job queue need (ADR-0007, decision 2).
package storetest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/DrewGGM/mnemo/internal/store"
)

// envURL returns the URL in env, or the development default of
// docker-compose.yml for role.
func envURL(env, role string) string {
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
func AppURL() string { return envURL("MNEMO_TEST_DATABASE_URL", "mnemo_app") }

func adminURL() string { return envURL("MNEMO_TEST_ADMIN_DATABASE_URL", "mnemo_admin") }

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
	return TenantIn(t, adminURL())
}

// TenantIn creates a tenant in the database of adminURL, a URL of
// mnemo_admin.
func TenantIn(t testing.TB, adminURL string) [16]byte {
	t.Helper()
	id, err := store.CreateTenant(t.Context(), adminURL, "test-"+randomHex(8))
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	return id
}

// Key creates a key of tenant with scopes in the shared database, bound to
// subject unless it is "".
func Key(t testing.TB, tenant [16]byte, subject string, scopes ...string) string {
	t.Helper()
	return KeyIn(t, adminURL(), tenant, subject, scopes...)
}

// KeyIn is Key in the database of adminURL, a URL of mnemo_admin.
func KeyIn(t testing.TB, adminURL string, tenant [16]byte, subject string, scopes ...string) string {
	t.Helper()
	var bound *string
	if subject != "" {
		bound = &subject
	}
	key, err := store.CreateKey(t.Context(), adminURL, tenant, scopes, bound)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	return key
}

// IsolatedDB creates a migrated database of the test's own, mnemo_t_<random
// suffix>, and returns its URLs for mnemo_app and mnemo_admin. It is dropped
// when the test ends. The job queue and its cleanup act on every tenant of a
// database, so a test that claims jobs, directly or by running the worker,
// runs here and not in the shared database, whose service also claims
// (ADR-0007, decision 2).
func IsolatedDB(t testing.TB) (appURL, adminDBURL string) {
	t.Helper()
	name := "mnemo_t_" + randomHex(8)
	conn, err := pgx.Connect(t.Context(), adminURL())
	if err != nil {
		t.Fatalf("connect as mnemo_admin (is `docker compose up -d --wait db` running?): %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(t.Context(), "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatalf("create test database: %v", err)
	}
	t.Cleanup(func() {
		c, err := pgx.Connect(context.Background(), adminURL())
		if err != nil {
			t.Errorf("drop test database: %v", err)
			return
		}
		defer func() { _ = c.Close(context.Background()) }()
		// Without FORCE: mnemo_admin may not terminate the sessions of
		// mnemo_app, and a backend whose pool the test already closed can
		// still be exiting. A plain DROP waits up to 5 s for it to go.
		if _, err := c.Exec(context.Background(), "DROP DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
			t.Errorf("drop test database: %v", err)
		}
	})
	appURL, adminDBURL = withDatabase(t, AppURL(), name), withDatabase(t, adminURL(), name)
	if err := store.Migrate(t.Context(), adminDBURL); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return appURL, adminDBURL
}

func withDatabase(t testing.TB, raw, name string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse test database URL: %v", err)
	}
	u.Path = "/" + name
	return u.String()
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// AsAdmin runs sql on the shared database as mnemo_admin, which row level
// security does not restrict, for a test that changes what the service
// cannot, such as the age of a row.
func AsAdmin(t testing.TB, sql string, args ...any) {
	t.Helper()
	AsAdminIn(t, adminURL(), sql, args...)
}

// AsAdminIn is AsAdmin in the database of adminURL, a URL of mnemo_admin.
func AsAdminIn(t testing.TB, adminURL, sql string, args ...any) {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), adminURL)
	if err != nil {
		t.Fatalf("connect as mnemo_admin: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("as mnemo_admin: %v", err)
	}
}
