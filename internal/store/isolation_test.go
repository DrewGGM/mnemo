//go:build integration

package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// nonSystem keeps the schemas that migrations may create objects in.
const nonSystem = `n.nspname NOT IN ('pg_catalog', 'information_schema')
	AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp_%'`

// approvedDefiners is the list of SECURITY DEFINER functions of ADR-0007,
// decision 2. Changing it is changing that ADR.
var approvedDefiners = []string{
	"mnemo_claim_job()",
	"mnemo_cleanup()",
	"mnemo_lookup_api_key(p_key_hash bytea)",
	"mnemo_queue_stats()",
}

// fixtures insert one row of tenant $1 into each table with tenant_id, in an
// order that satisfies their foreign keys.
var fixtures = []struct{ table, sql string }{
	{"subjects", "INSERT INTO subjects (tenant_id, id) VALUES ($1, 's')"},
	{"episodes", `INSERT INTO episodes (tenant_id, subject_id, session_id, seq, role, content, occurred_at, trust)
		VALUES ($1, 's', 's-1', 1, 'user', 'x', now(), 'user')`},
	{"entities", "INSERT INTO entities (tenant_id, subject_id, name, name_norm) VALUES ($1, 's', 'X', 'x')"},
	{"facts", `INSERT INTO facts (tenant_id, subject_id, chain_id, subject_entity_id, predicate, statement, status, trust, confidence)
		SELECT $1, 's', gen_random_uuid(), id, 'p', 'x', 'active', 'user', 0.9 FROM entities WHERE tenant_id = $1`},
	{"fact_sources", `INSERT INTO fact_sources (tenant_id, fact_id, session_id, seq, occurred_at, role)
		SELECT $1, id, 's-1', 1, now(), 'user' FROM facts WHERE tenant_id = $1`},
	{"api_keys", `INSERT INTO api_keys (tenant_id, key_hash, prefix, scopes)
		VALUES ($1, sha256(gen_random_uuid()::text::bytea), 'abcdef01', '{read}')`},
	{"idempotency_keys", `INSERT INTO idempotency_keys (tenant_id, subject_id, key, request_hash, episode_ids)
		VALUES ($1, 's', 'k', sha256('x'), '{}')`},
	{"jobs", `INSERT INTO jobs (tenant_id, subject_id, kind, dedupe_key, payload)
		VALUES ($1, 's', 'extract', 's-1:1-1', '{}')`},
	{"usage_events", `INSERT INTO usage_events (tenant_id, subject_id, operation, provider, model, input_tokens, output_tokens, duration_ms)
		VALUES ($1, 's', 'recall', 'fake', 'fake', 1, 0, 0)`},
}

// migratedDB is a freshly migrated database of the test's own, with a
// connection of mnemo_admin and a pool of mnemo_app.
func migratedDB(t *testing.T) (*pgx.Conn, *pgxpool.Pool) {
	t.Helper()
	db := newTestDB(t)
	db.migrate(t)
	pool, err := OpenPool(t.Context(), db.appURL)
	if err != nil {
		t.Fatalf("OpenPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return connect(t, db.adminURL), pool
}

func newTenant(t *testing.T, admin *pgx.Conn) [16]byte {
	t.Helper()
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	var id [16]byte
	if err := admin.QueryRow(t.Context(), "INSERT INTO tenants (name) VALUES ($1) RETURNING id",
		"test-"+hex.EncodeToString(b)).Scan(&id); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	return id
}

// tenantTables are the tables with a tenant_id column, found anew on every
// run so that a table added later is covered without editing this file.
func tenantTables(t *testing.T, admin *pgx.Conn) []string {
	t.Helper()
	return queryStrings(t, admin, `SELECT c.relname FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped
		WHERE c.relkind IN ('r', 'p') AND `+nonSystem+` ORDER BY 1`)
}

// rowsAs runs SELECT * on table, without WHERE, as mnemo_app scoped to
// tenant, and counts the rows it sees.
func rowsAs(t *testing.T, pool *pgxpool.Pool, tenant [16]byte, table string) (int, error) {
	t.Helper()
	n := 0
	err := WithScope(t.Context(), pool, Scope{TenantID: tenant}, func(tx pgx.Tx) error {
		rows, err := tx.Query(t.Context(), "SELECT * FROM "+pgx.Identifier{table}.Sanitize())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			n++
		}
		return rows.Err()
	})
	return n, err
}

func TestIsolation_AllTables(t *testing.T) {
	admin, pool := migratedDB(t)
	a, b := newTenant(t, admin), newTenant(t, admin)
	tables := tenantTables(t, admin)
	for _, f := range fixtures {
		if slices.Contains(tables, f.table) {
			if _, err := admin.Exec(t.Context(), f.sql, a); err != nil {
				t.Fatalf("insert into %s as tenant A: %v", f.table, err)
			}
		}
	}
	for _, table := range tables {
		if !slices.ContainsFunc(fixtures, func(f struct{ table, sql string }) bool { return f.table == table }) {
			t.Errorf("table %s has tenant_id but no fixture in this test: add one", table)
			continue
		}
		seenByB, err := rowsAs(t, pool, b, table)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42501" {
			continue // mnemo_app cannot read the table at all
		}
		if err != nil || seenByB != 0 {
			t.Errorf("SELECT * FROM %s as tenant B = %d rows, %v; want 0 rows", table, seenByB, err)
		}
		if seenByA, err := rowsAs(t, pool, a, table); err != nil || seenByA == 0 {
			t.Errorf("SELECT * FROM %s as tenant A = %d rows, %v; want its own row", table, seenByA, err)
		}
	}
}

func TestIsolation_AlternatingTenantsOnOneConnection(t *testing.T) {
	db := newTestDB(t)
	db.migrate(t)
	admin := connect(t, db.adminURL)
	tenants := [2][16]byte{newTenant(t, admin), newTenant(t, admin)}
	for _, tenant := range tenants {
		for _, f := range fixtures[:2] {
			if _, err := admin.Exec(t.Context(), f.sql, tenant); err != nil {
				t.Fatalf("insert into %s: %v", f.table, err)
			}
		}
	}
	cfg, err := pgxpool.ParseConfig(db.appURL)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("NewWithConfig: %v", err)
	}
	t.Cleanup(pool.Close)

	pids := map[uint32]bool{}
	for i := range 6 {
		tenant := tenants[i%2]
		var seen [][16]byte
		err := WithScope(t.Context(), pool, Scope{TenantID: tenant}, func(tx pgx.Tx) error {
			pids[tx.Conn().PgConn().PID()] = true
			rows, err := tx.Query(t.Context(), "SELECT tenant_id FROM episodes")
			if err != nil {
				return err
			}
			seen, err = pgx.CollectRows(rows, pgx.RowTo[[16]byte])
			return err
		})
		if err != nil || len(seen) == 0 || slices.ContainsFunc(seen, func(id [16]byte) bool { return id != tenant }) {
			t.Errorf("round %d as %x: saw tenants %x, %v; want only its own rows", i, tenant, seen, err)
		}
	}
	if len(pids) != 1 {
		t.Errorf("the rounds used %d connections, want 1", len(pids))
	}
}

var keyFormat = regexp.MustCompile(`^mnemo_[0-9a-f]{8}_[A-Za-z0-9_-]{43}$`)

func TestIsolation_KeyStoredOnlyAsSHA256(t *testing.T) {
	db := newTestDB(t)
	db.migrate(t)
	admin := connect(t, db.adminURL)
	tenant, err := CreateTenant(t.Context(), db.adminURL, "keys")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	subject := "s"
	key, err := CreateKey(t.Context(), db.adminURL, tenant, []string{"read", "write"}, &subject)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	if !keyFormat.MatchString(key) {
		t.Fatalf("key %q does not match mnemo_<8>_<secret>", key)
	}
	sum := sha256.Sum256([]byte(key))
	var stored []byte
	if err := admin.QueryRow(t.Context(), "SELECT key_hash FROM api_keys WHERE tenant_id = $1", tenant).Scan(&stored); err != nil {
		t.Fatalf("read key_hash: %v", err)
	}
	if !slices.Equal(stored, sum[:]) {
		t.Errorf("key_hash = %x, want the SHA-256 of the key", stored)
	}
	secret := key[len("mnemo_12345678_"):]
	for _, table := range queryStrings(t, admin, `SELECT format('%I.%I', n.nspname, c.relname) FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r', 'p') AND `+nonSystem) {
		var hits int
		// A row cast to text holds every column of the row.
		if err := admin.QueryRow(t.Context(), "SELECT count(*) FROM "+table+" AS r WHERE strpos(r::text, $1) > 0",
			secret).Scan(&hits); err != nil {
			t.Fatalf("search %s: %v", table, err)
		}
		if hits != 0 {
			t.Errorf("%s has %d rows that contain the secret of the key", table, hits)
		}
	}
}

func TestRLS_LookupKeyFindsTheKeyWithoutTenant(t *testing.T) {
	db := newTestDB(t)
	db.migrate(t)
	pool := appPool(t, db)
	tenant, err := CreateTenant(t.Context(), db.adminURL, "lookup")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	subject := "s"
	key, err := CreateKey(t.Context(), db.adminURL, tenant, []string{"read"}, &subject)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	p, err := LookupKey(t.Context(), pool, key)
	if err != nil {
		t.Fatalf("LookupKey: %v", err)
	}
	if p.TenantID != tenant || !slices.Equal(p.Scopes, []string{"read"}) || p.SubjectID == nil || *p.SubjectID != "s" || p.KeyID == [16]byte{} {
		t.Errorf("LookupKey = %+v, want tenant %x, scopes [read], subject s and a key id", p, tenant)
	}
}

func TestRLS_LookupKeyRejectsUnknownAndRevokedKeys(t *testing.T) {
	db := newTestDB(t)
	db.migrate(t)
	admin, pool := connect(t, db.adminURL), appPool(t, db)
	tenant, err := CreateTenant(t.Context(), db.adminURL, "revoked")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	key, err := CreateKey(t.Context(), db.adminURL, tenant, []string{"read"}, nil)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	if _, err := admin.Exec(t.Context(), "UPDATE api_keys SET revoked_at = now() WHERE tenant_id = $1", tenant); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	unknown := key[:len(key)-1] + "A"
	if strings.HasSuffix(key, "A") {
		unknown = key[:len(key)-1] + "B"
	}
	for name, k := range map[string]string{"revoked": key, "unknown": unknown, "malformed": "mnemo_x", "empty": ""} {
		if _, err := LookupKey(t.Context(), pool, k); !errors.Is(err, ErrKeyNotFound) {
			t.Errorf("LookupKey(%s key) = %v, want ErrKeyNotFound", name, err)
		}
	}
}

// tablesWithoutForcedRLS lists the tables with tenant_id, and tenants, that
// lack ENABLE or FORCE ROW LEVEL SECURITY or a policy on app.tenant_id.
func tablesWithoutForcedRLS(t *testing.T, admin *pgx.Conn) []string {
	t.Helper()
	return queryStrings(t, admin, `SELECT c.relname FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p') AND `+nonSystem+`
		  AND (c.relname = 'tenants' OR EXISTS (SELECT 1 FROM pg_attribute a
		       WHERE a.attrelid = c.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped))
		  AND NOT (c.relrowsecurity AND c.relforcerowsecurity AND EXISTS (SELECT 1 FROM pg_policy p
		       WHERE p.polrelid = c.oid AND pg_get_expr(p.polqual, p.polrelid) LIKE '%app.tenant_id%'))
		ORDER BY 1`)
}

func TestRLS_ForcedOnAllTenantTables(t *testing.T) {
	admin, _ := migratedDB(t)
	if got := tablesWithoutForcedRLS(t, admin); len(got) != 0 {
		t.Errorf("tables without forced row level security on app.tenant_id: %v", got)
	}
	// The check itself must see a table added without a policy.
	if _, err := admin.Exec(t.Context(), "CREATE TABLE probe_without_rls (tenant_id uuid)"); err != nil {
		t.Fatalf("create probe table: %v", err)
	}
	if got := tablesWithoutForcedRLS(t, admin); !slices.Equal(got, []string{"probe_without_rls"}) {
		t.Errorf("with a probe table without policy, the check reports %v, want [probe_without_rls]", got)
	}
}

func TestRLS_DefinerFunctionsApproved(t *testing.T) {
	admin, _ := migratedDB(t)
	rows, err := admin.Query(t.Context(), `SELECT format('%s(%s)', p.proname, pg_get_function_identity_arguments(p.oid)),
			pg_get_userbyid(p.proowner), coalesce(p.proconfig::text, ''),
			(SELECT string_agg(g, ',' ORDER BY g)
			 FROM (SELECT CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE pg_get_userbyid(a.grantee)::text END AS g
			       FROM aclexplode(coalesce(p.proacl, acldefault('f', p.proowner))) a
			       WHERE a.privilege_type = 'EXECUTE') s)
		FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE p.prosecdef AND `+nonSystem+` ORDER BY 1`)
	if err != nil {
		t.Fatalf("list definer functions: %v", err)
	}
	type definer struct{ Signature, Owner, Config, Execute string }
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[definer])
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	var signatures []string
	for _, d := range got {
		signatures = append(signatures, d.Signature)
		if d.Owner != "mnemo_admin" || d.Config != `{"search_path=pg_catalog, public, pg_temp"}` || d.Execute != "mnemo_admin,mnemo_app" {
			t.Errorf("%s: owner %s, proconfig %s, EXECUTE for %s; want mnemo_admin, the fixed search_path and mnemo_admin,mnemo_app",
				d.Signature, d.Owner, d.Config, d.Execute)
		}
	}
	if !slices.Equal(signatures, approvedDefiners) {
		t.Errorf("SECURITY DEFINER functions = %v, want the approved list %v (ADR-0007)", signatures, approvedDefiners)
	}
}

// privilegedViews lists the views and materialized views that mnemo_app has
// any privilege on and that run with their owner's rights.
func privilegedViews(t *testing.T, admin *pgx.Conn) []string {
	t.Helper()
	return queryStrings(t, admin, `SELECT c.relname FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE `+nonSystem+`
		  AND (c.relkind = 'm' OR c.relkind = 'v'
		       AND NOT coalesce('security_invoker=true' = ANY (c.reloptions), false))
		  AND (has_table_privilege('mnemo_app', c.oid, 'SELECT') OR has_table_privilege('mnemo_app', c.oid, 'INSERT')
		       OR has_table_privilege('mnemo_app', c.oid, 'UPDATE') OR has_table_privilege('mnemo_app', c.oid, 'DELETE')
		       OR has_table_privilege('mnemo_app', c.oid, 'TRUNCATE') OR has_table_privilege('mnemo_app', c.oid, 'REFERENCES')
		       OR has_table_privilege('mnemo_app', c.oid, 'TRIGGER') OR has_table_privilege('mnemo_app', c.oid, 'MAINTAIN'))
		ORDER BY 1`)
}

func TestRLS_NoOwnerPrivilegedViews(t *testing.T) {
	admin, _ := migratedDB(t)
	if got := privilegedViews(t, admin); len(got) != 0 {
		t.Errorf("mnemo_app has privileges on views that run as their owner: %v", got)
	}
	// The check itself must see such a view, and pass over one with security_invoker.
	for _, sql := range []string{
		"CREATE VIEW probe_owner_view AS SELECT id FROM tenants",
		"CREATE VIEW probe_invoker_view WITH (security_invoker = true) AS SELECT id FROM tenants",
		"GRANT SELECT ON probe_owner_view, probe_invoker_view TO mnemo_app",
	} {
		if _, err := admin.Exec(t.Context(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	if got := privilegedViews(t, admin); !slices.Equal(got, []string{"probe_owner_view"}) {
		t.Errorf("with probe views, the check reports %v, want [probe_owner_view]", got)
	}
}

func TestAppRole_NotOwnerNoBypass(t *testing.T) {
	admin, _ := migratedDB(t)
	var owned int
	var bypass, super, createOnPublic bool
	err := admin.QueryRow(t.Context(), `SELECT
		(SELECT count(*) FROM pg_class WHERE relowner = r.oid) + (SELECT count(*) FROM pg_proc WHERE proowner = r.oid)
		  + (SELECT count(*) FROM pg_namespace WHERE nspowner = r.oid) + (SELECT count(*) FROM pg_type WHERE typowner = r.oid),
		r.rolbypassrls, r.rolsuper, has_schema_privilege(r.oid, 'public', 'CREATE')
		FROM pg_roles r WHERE r.rolname = 'mnemo_app'`).Scan(&owned, &bypass, &super, &createOnPublic)
	if err != nil {
		t.Fatalf("read mnemo_app: %v", err)
	}
	if owned != 0 || bypass || super || createOnPublic {
		t.Errorf("mnemo_app owns %d objects, BYPASSRLS %v, superuser %v, CREATE on public %v; want none",
			owned, bypass, super, createOnPublic)
	}
	// Beyond SELECT, INSERT, UPDATE and DELETE: TRUNCATE skips row level
	// security and TRIGGER attaches code (ADR-0007, decision 2).
	extra := queryStrings(t, admin, `SELECT c.relname || ' ' || p.priv FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		CROSS JOIN unnest(array['TRUNCATE', 'TRIGGER', 'REFERENCES', 'MAINTAIN']) AS p(priv)
		WHERE c.relkind IN ('r', 'p') AND `+nonSystem+` AND has_table_privilege('mnemo_app', c.oid, p.priv)
		ORDER BY 1`)
	if len(extra) != 0 {
		t.Errorf("mnemo_app holds table privileges beyond SELECT, INSERT, UPDATE, DELETE: %v", extra)
	}
	// Episodes are immutable; consolidation deletes those it summarizes
	// (T-026).
	if got := queryStrings(t, admin, `SELECT p FROM unnest(array['UPDATE', 'DELETE']) AS p
		WHERE has_table_privilege('mnemo_app', 'episodes', p)`); !slices.Equal(got, []string{"DELETE"}) {
		t.Errorf("mnemo_app holds %v on episodes, want DELETE alone", got)
	}
	// An embed job fills in a missing embedding, and nothing else of an
	// episode changes (T-015).
	if got := queryStrings(t, admin, `SELECT attname FROM pg_attribute
		WHERE attrelid = 'episodes'::regclass AND attnum > 0 AND NOT attisdropped
		AND has_column_privilege('mnemo_app', 'episodes', attname, 'UPDATE') ORDER BY 1`); !slices.Equal(got, []string{"embedding"}) {
		t.Errorf("mnemo_app may update the episode columns %v, want only embedding", got)
	}
}
