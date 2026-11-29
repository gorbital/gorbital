package gorbital

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"

	"gorbital.dev/config"
	"gorbital.dev/modules/postgres"
	"gorbital.dev/modules/postgres/pgtest"
)

// merchantScope is a named scope whose tenant tables hold merchant_id.
var merchantScope = Scope{Name: "merchant", PathParam: "merchantId", NotFoundCode: "merchant_not_found", Column: "merchant_id"}

// rlsSchema creates a database where row-level security is on for one
// organisation table, and shops, a merchant table, has none.
func rlsSchema(t *testing.T) string {
	t.Helper()
	url := pgtest.NewDatabase(t)
	pool := openPool(t, url)
	if _, err := pool.Exec(context.Background(), `
		CREATE TABLE projects (id text PRIMARY KEY, org_id text NOT NULL);
		ALTER TABLE projects ENABLE ROW LEVEL SECURITY;
		ALTER TABLE projects FORCE ROW LEVEL SECURITY;
		CREATE TABLE org_members (org_id text NOT NULL, user_id text NOT NULL);
		CREATE TABLE shops (id text PRIMARY KEY, merchant_id text NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	return url
}

// TestRowLevelSecurityWarningsSeeTheScopeColumn: in an app whose scope keeps
// its ID in merchant_id, a merchant table without row-level security is
// warned about at start-up and in migrate --status, as an organisation
// table is, whether the column comes from the scope the app said or the one
// a module set.
func TestRowLevelSecurityWarningsSeeTheScopeColumn(t *testing.T) {
	ctx := context.Background()
	url := rlsSchema(t)
	pool := openPool(t, url)
	const want = "merchant tables without row-level security: shops;"

	for name, scopes := range map[string][]Scope{
		"said":             {merchantScope},
		"said, module set": {merchantScope, {Name: "merchant"}},
		"module set":       {{}, merchantScope},
	} {
		warnings, _, err := rowLevelSecurity(ctx, pool, scopes...)
		if err != nil || !containsLine(warnings, want) {
			t.Errorf("%s: warnings = %q, %v; want one with %q", name, warnings, err, want)
		}
	}
	if warnings, _, err := rowLevelSecurity(ctx, pool); err != nil || containsLine(warnings, "shops") {
		t.Errorf("an organisation app's warnings = %q, %v; want none about shops, which has no org_id", warnings, err)
	}

	o := newOptions([]Option{WithScopeWords(merchantScope), WithMigrations(fstest.MapFS{})})
	s := readMigrationStatus(ctx, Config{Env: "development", DatabaseURL: config.NewSecret(url)}, nil, o)
	if !containsLine(s.RowLevelSecurity, want) {
		t.Errorf("migrate --status = %+v; want a warning with %q", s, want)
	}

	var logs bytes.Buffer
	a := &App{o: o, logger: slog.New(slog.NewTextHandler(&logs, nil))}
	a.warnDatabase(ctx, pool)
	if !strings.Contains(logs.String(), want) {
		t.Errorf("start-up logged %q; want a warning with %q", logs.String(), want)
	}
}

// TestMigrateStatusListsUnprotectedTablesWithRowLevelSecurityOff: with no
// table under row-level security there is nothing to warn about at
// start-up, since it is optional, but migrate --status still lists the
// merchant tables without it, so orb doctor can tell an app whose
// gorbital.yaml turned it on that the policies never reached them.
func TestMigrateStatusListsUnprotectedTablesWithRowLevelSecurityOff(t *testing.T) {
	ctx := context.Background()
	url := pgtest.NewDatabase(t)
	if _, err := openPool(t, url).Exec(ctx, `
		CREATE TABLE org_members (org_id text NOT NULL, user_id text NOT NULL);
		CREATE TABLE shops (id text PRIMARY KEY, merchant_id text NOT NULL);
		CREATE TABLE notes (id text PRIMARY KEY, merchant_id text)`); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Env: "development", DatabaseURL: config.NewSecret(url)}
	s := readMigrationStatus(ctx, cfg, nil, newOptions([]Option{WithScopeWords(merchantScope), WithMigrations(fstest.MapFS{})}))
	if len(s.RowLevelSecurity) != 0 || !slices.Equal(s.UnprotectedTables, []string{"shops"}) {
		t.Errorf("migrate --status = %+v; want no warning and shops unprotected", s)
	}
	org := readMigrationStatus(ctx, cfg, nil, newOptions([]Option{WithMigrations(fstest.MapFS{})}))
	if len(org.UnprotectedTables) != 0 {
		t.Errorf("an organisation app's migrate --status = %+v; want no unprotected tables", org)
	}
}

func TestScopeColumnIsValidated(t *testing.T) {
	for _, column := range []string{"Merchant_id", "merchant-id", "merchant_id; DROP TABLE x", "1st"} {
		s := merchantScope
		s.Column = column
		if err := s.validate(); err == nil {
			t.Errorf("Scope{Column: %q}.validate() = nil, want an error", column)
		}
	}
	if err := merchantScope.validate(); err != nil {
		t.Errorf("merchantScope.validate() = %v", err)
	}
}

func openPool(t *testing.T, url string) *pgxpool.Pool {
	t.Helper()
	pool, err := postgres.Open(context.Background(), config.NewSecret(url))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func containsLine(lines []string, s string) bool {
	for _, l := range lines {
		if strings.Contains(l, s) {
			return true
		}
	}
	return false
}

// TestScopeWordsColumnIsValidated: a column given through WithScopeWords,
// which carries no authorizer and so never reaches setScope, still has to
// be a column name.
func TestScopeWordsColumnIsValidated(t *testing.T) {
	var o options
	WithScopeWords(Scope{Name: "merchant", Column: "Merchant-ID"}).apply(&o)
	_, err := newBase(context.Background(), Config{}, o)
	if err == nil || !strings.Contains(err.Error(), "WithScopeWords") || !strings.Contains(err.Error(), "Merchant-ID") {
		t.Fatalf("newBase with a bad column = %v, want an error naming WithScopeWords and the column", err)
	}
}
