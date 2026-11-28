package cli

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// TestPortalResetEmptiesOnlyTheDatabaseItChecked: the portal's pages keep
// a connection open, so after .env moves DATABASE_URL from a database the
// reset refuses to one it allows, a reset over that connection would empty
// the first. The reset opens its own connection to the URL it checked, and
// the pages reopen theirs. 0.0.0.0 stands in for a remote host: the check
// refuses it, and it still connects here. Set GORBITAL_TEST_DATABASE_URL to
// run it.
func TestPortalResetEmptiesOnlyTheDatabaseItChecked(t *testing.T) {
	adminURL := os.Getenv("GORBITAL_TEST_DATABASE_URL")
	if adminURL == "" {
		if os.Getenv("GORBITAL_REQUIRE_DB") != "" {
			t.Fatal("GORBITAL_TEST_DATABASE_URL is unset")
		}
		t.Skip("set GORBITAL_TEST_DATABASE_URL to run database tests (docker compose up -d --wait)")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close(ctx) })
	suffix := time.Now().UnixNano()
	urlFor := func(name, host string) string {
		u, err := url.Parse(adminURL)
		if err != nil {
			t.Fatal(err)
		}
		u.Path = "/" + name
		u.Host = host + ":" + u.Port()
		return u.String()
	}
	newDatabase := func(name string) {
		t.Helper()
		quoted := pgx.Identifier{name}.Sanitize()
		if _, err := admin.Exec(ctx, "CREATE DATABASE "+quoted); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+quoted+" WITH (FORCE)"); err != nil {
				t.Error(err)
			}
		})
		conn, err := pgx.Connect(ctx, urlFor(name, "127.0.0.1"))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, "CREATE TABLE kept (id int)"); err != nil {
			t.Fatal(err)
		}
	}
	tables := func(name string) int {
		t.Helper()
		conn, err := pgx.Connect(ctx, urlFor(name, "127.0.0.1"))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		var n int
		if err := conn.QueryRow(ctx, "SELECT count(*) FROM pg_tables WHERE schemaname = 'public'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	elsewhere := fmt.Sprintf("orb_reset_elsewhere_%d", suffix)
	local := fmt.Sprintf("orb_reset_local_%d", suffix)
	newDatabase(elsewhere)
	newDatabase(local)

	newDevApp(t, fullManifest, newDevPorts(t).env())
	writeFile(t, ".env", "DATABASE_URL="+urlFor(elsewhere, "0.0.0.0")+"\n")
	d := newDevRunner(&bytes.Buffer{})
	d.database = true
	t.Cleanup(d.closeDatabase)

	if err := d.emptyDatabase(ctx); err == nil {
		t.Fatal("the reset accepted 0.0.0.0")
	}
	// The Table Editor opens its connection.
	if _, err := d.databaseConfig().Open(ctx); err != nil {
		t.Fatal(err)
	}

	writeFile(t, ".env", "DATABASE_URL="+urlFor(local, "127.0.0.1")+"\n")
	if err := d.emptyDatabase(ctx); err != nil {
		t.Fatalf("reset of the local database: %v", err)
	}
	if n := tables(elsewhere); n != 1 {
		t.Errorf("the database the reset refused has %d tables, want 1: it was emptied through the pages' connection", n)
	}
	if n := tables(local); n != 0 {
		t.Errorf("the database the reset checked has %d tables, want 0", n)
	}

	// The pages follow .env too.
	db, err := d.databaseConfig().Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if d.dbURL != urlFor(local, "127.0.0.1") || db == nil {
		t.Errorf("the pages' connection is to %q, want the database .env names now", d.dbURL)
	}
}
