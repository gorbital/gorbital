package jobs_test

import (
	"context"
	"testing"

	"gorbital.dev/modules/jobs"
)

// TestListenerReconnectsAfterItsConnectionIsKilled kills the running
// manager's LISTEN connection with pg_terminate_backend, as a database
// failover or an idle-connection reaper would, and checks it connects again,
// listens again and still receives changes from another instance. The
// manager resyncs only every DefaultResyncInterval (minutes), and the second
// change is made after the reload a reconnect does, so only a notification
// on the new connection can deliver it within the wait.
func TestListenerReconnectsAfterItsConnectionIsKilled(t *testing.T) {
	ctx := operator()
	pool := newPool(t)
	a := newManager(t, pool)
	b := newManager(t, pool)
	run(t, b.manager)

	// Only this test's database: the cluster is shared with other tests.
	listeners := func() []int32 {
		rows, err := pool.Query(context.Background(), `SELECT pid FROM pg_stat_activity
			WHERE datname = current_database() AND query = 'LISTEN gorbital_jobs' AND pid <> pg_backend_pid()`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var pids []int32
		for rows.Next() {
			var pid int32
			if err := rows.Scan(&pid); err != nil {
				t.Fatal(err)
			}
			pids = append(pids, pid)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return pids
	}
	var first []int32
	waitFor(t, "instance B to listen", func() bool { first = listeners(); return len(first) == 1 })

	var killed bool
	if err := pool.QueryRow(context.Background(), "SELECT pg_terminate_backend($1)", first[0]).Scan(&killed); err != nil || !killed {
		t.Fatalf("pg_terminate_backend(%d) = %v, %v", first[0], killed, err)
	}
	waitFor(t, "instance B to listen on a new connection", func() bool {
		pids := listeners()
		return len(pids) == 1 && pids[0] != first[0]
	})

	if _, err := a.manager.Update(ctx, "cleanup_sessions", jobs.ConfigPatch{Enabled: ptr(false)}, jobs.Change{Reason: "maintenance"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "instance B to see the first change", func() bool {
		v, err := b.manager.Definition(ctx, "cleanup_sessions")
		return err == nil && !v.Config.Enabled && v.Version == 1
	})
	// B has finished the reload it does on connecting, so this one can only
	// arrive as a notification.
	if _, err := a.manager.Update(ctx, "cleanup_sessions", jobs.ConfigPatch{Enabled: ptr(true)}, jobs.Change{Version: 1, Reason: "maintenance over"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "instance B to see the second change", func() bool {
		v, err := b.manager.Definition(ctx, "cleanup_sessions")
		return err == nil && v.Config.Enabled && v.Version == 2
	})
}
