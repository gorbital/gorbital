package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gorbital.dev/cli/internal/recipes"
)

// TestAddRLSCoversTheTenantColumn runs the migration orb add rls writes on
// a real database, in an app whose tenant column is org_id and in one whose
// named scope calls it merchant_id: the table orb new generated for the
// app's tenant gets row-level security, enabled and forced, and its policy
// compares the tenant column with the connection's gorbital.org_id; a table
// with a NOT NULL org_id gets it as well; organisation memberships and
// invitations don't. Set GORBITAL_TEST_DATABASE_URL to run it.
func TestAddRLSCoversTheTenantColumn(t *testing.T) {
	dbURL := os.Getenv("GORBITAL_TEST_DATABASE_URL")
	if dbURL == "" {
		if os.Getenv("GORBITAL_REQUIRE_DB") != "" {
			t.Fatal("GORBITAL_TEST_DATABASE_URL is unset")
		}
		t.Skip("set GORBITAL_TEST_DATABASE_URL to run database tests (docker compose up -d --wait)")
	}
	for _, tt := range []struct{ scope, column string }{
		{recipes.DefaultScopeName, "org_id"},
		{"merchant", "merchant_id"},
	} {
		t.Run(tt.scope, func(t *testing.T) {
			newGitApp(t, "--auth", "basic", "--scope", tt.scope)
			addRLS(t, 0)
			migrations, _ := filepath.Glob("db/migrations/*_row_level_security.sql")
			if len(migrations) != 1 {
				t.Fatalf("row-level security migrations = %v, want one", migrations)
			}
			projects := readFile(t, "db/migrations/"+recipes.Profile{}.DemoMigration())
			if !regexp.MustCompile(`\n\s+` + tt.column + `\s+text\s+NOT NULL`).MatchString(projects) {
				t.Fatalf("the generated projects table has no %s column:\n%s", tt.column, projects)
			}

			ctx := context.Background()
			// Registered before the schema, so it runs after the schema is
			// dropped: the role then owns no privileges.
			t.Cleanup(func() { dropTestRole(t, dbURL, "orb_rls_policy_test") })
			db := rlsTestSchema(t, dbURL)
			// Stand-ins for the organisations module's tables: the two the
			// policies leave out, and one more of its own with org_id.
			rlsExec(t, db, `
				CREATE TABLE org_members (org_id text NOT NULL, user_id text NOT NULL);
				CREATE TABLE org_invitations (org_id text NOT NULL, email text NOT NULL);
				CREATE TABLE org_domains (org_id text NOT NULL, domain text NOT NULL);`)
			if tt.column != "org_id" {
				// A table holding both the scope's column and org_id: its
				// policy needs both to match the connection's tenant.
				rlsExec(t, db, fmt.Sprintf(`CREATE TABLE both_cols (%s text NOT NULL, org_id text NOT NULL, note text)`, tt.column))
			}
			rlsExec(t, db, gooseUp(projects))
			rlsExec(t, db, gooseUp(readFile(t, migrations[0])))

			for table, want := range map[string]string{
				"projects":        "on, forced",
				"org_domains":     "on, forced",
				"org_members":     "off",
				"org_invitations": "off",
			} {
				var enabled, forced bool
				if err := db.QueryRow(ctx, `SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE oid = $1::regclass`, table).Scan(&enabled, &forced); err != nil {
					t.Fatal(err)
				}
				got := "off"
				switch {
				case enabled && forced:
					got = "on, forced"
				case enabled:
					got = "on, not forced"
				}
				if got != want {
					t.Errorf("row-level security on %s = %s, want %s", table, got, want)
				}
			}

			// The policy reads the tenant column: a role without bypass,
			// carrying tenant a, sees and writes only a's projects.
			rlsExec(t, db, fmt.Sprintf(`
				INSERT INTO projects (id, %[1]s, created_by, name, created_at, updated_at) VALUES
					('prj_1', 't_a', 'usr_a', 'Apollo', now(), now()),
					('prj_2', 't_a', 'usr_a', 'Gemini', now(), now()),
					('prj_3', 't_b', 'usr_b', 'Apollo', now(), now());
				DO $$ BEGIN
					IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'orb_rls_policy_test') THEN
						CREATE ROLE orb_rls_policy_test NOLOGIN NOSUPERUSER NOBYPASSRLS;
					END IF;
				END $$;
				GRANT USAGE ON SCHEMA %[2]s TO orb_rls_policy_test;
				GRANT SELECT, INSERT ON projects TO orb_rls_policy_test;`, tt.column, pgx.Identifier{db.schema}.Sanitize()))
			for tenant, want := range map[string]int{"t_a": 2, "t_b": 1, "": 0} {
				if got := countAsTenant(t, db, tenant); got != want {
					t.Errorf("projects visible to a connection in %q = %d, want %d", tenant, got, want)
				}
			}
			if tt.column != "org_id" {
				rlsExec(t, db, fmt.Sprintf(`
					INSERT INTO both_cols (%s, org_id, note) VALUES ('t_a', 't_a', 'same'), ('t_a', 't_b', 'mixed');
					GRANT SELECT ON both_cols TO orb_rls_policy_test;`, tt.column))
				var n int
				if err := asTenant(t, db, "t_a", "SELECT count(*) FROM both_cols", &n); err != nil {
					t.Fatal(err)
				}
				if n != 1 {
					t.Errorf("rows of both_cols visible in t_a = %d, want 1: a row must match the tenant in every column", n)
				}
			}
			insert := fmt.Sprintf(`INSERT INTO projects (id, %s, created_by, name, created_at, updated_at) VALUES ('prj_4', 't_b', 'usr_a', 'Mercury', now(), now())`, tt.column)
			if err := asTenant(t, db, "t_a", insert); err == nil {
				t.Error("a connection in t_a inserted a project of t_b")
			}
		})
	}
}

// rlsDB is a connection whose search_path is a schema of the test's own,
// dropped when the test ends: the policy migration works in the current
// schema.
type rlsDB struct {
	*pgxpool.Conn
	schema string
}

func rlsTestSchema(t *testing.T, dbURL string) rlsDB {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	schema := fmt.Sprintf("orb_rls_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Release)
	db := rlsDB{Conn: conn, schema: schema}
	rlsExec(t, db, "SET search_path TO "+quoted)
	return db
}

// dropTestRole drops a role a test created, from a connection of its own.
func dropTestRole(t *testing.T, dbURL, role string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Error(err)
		return
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "DROP ROLE IF EXISTS "+pgx.Identifier{role}.Sanitize()); err != nil {
		t.Errorf("drop role %s: %v", role, err)
	}
}

func rlsExec(t *testing.T, db rlsDB, sql string) {
	t.Helper()
	if _, err := db.Exec(context.Background(), sql); err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
}

// asTenant runs sql as a role without bypass, in a transaction whose
// connection carries tenant in gorbital.org_id, and rolls it back.
func asTenant(t *testing.T, db rlsDB, tenant, sql string, dest ...any) error {
	t.Helper()
	ctx := context.Background()
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE orb_rls_policy_test"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('gorbital.org_id', $1, true)", tenant); err != nil {
		t.Fatal(err)
	}
	if len(dest) > 0 {
		return tx.QueryRow(ctx, sql).Scan(dest...)
	}
	_, err = tx.Exec(ctx, sql)
	return err
}

func countAsTenant(t *testing.T, db rlsDB, tenant string) int {
	t.Helper()
	var n int
	if err := asTenant(t, db, tenant, "SELECT count(*) FROM projects", &n); err != nil {
		t.Fatal(err)
	}
	return n
}
