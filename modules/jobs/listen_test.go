package jobs_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gorbital.dev/modules/jobs"
)

// TestListenerReconnectsAfterItsConnectionIsKilled kills the running
// manager's LISTEN connection with pg_terminate_backend, as a database
// failover or an idle-connection reaper would, and checks it connects again,
// listens again, picks up a change made while it was disconnected (whose
// notification nobody received, so only the reload on reconnecting can
// deliver it) and still receives notifications afterwards. The manager
// resyncs only every DefaultResyncInterval (minutes), so the periodic
// reload can't deliver either change within the wait.
//
// The listener is found by its query text: it copies the pool's connection
// settings, so its application_name is the pool's.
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
	var current []int32
	waitFor(t, "instance B to listen", func() bool { current = listeners(); return len(current) == 1 })

	// Kill the listener and change the definition before it is back. It
	// waits a second before reconnecting; if a slow machine lets it back in
	// before the change commits, kill it again and make another change.
	var killed []int32
	version, attempts := int64(0), 0
	for range 5 {
		var ok bool
		if err := pool.QueryRow(context.Background(), "SELECT pg_terminate_backend($1)", current[0]).Scan(&ok); err != nil || !ok {
			t.Fatalf("pg_terminate_backend(%d) = %v, %v", current[0], ok, err)
		}
		killed = append(killed, current[0])
		waitFor(t, "the killed listener to go", func() bool { return len(listeners()) == 0 })
		attempts = 10 + int(version)
		if _, err := a.manager.Update(ctx, "cleanup_sessions", jobs.ConfigPatch{MaxAttempts: ptr(attempts)}, jobs.Change{Version: version, Reason: "outage"}); err != nil {
			t.Fatal(err)
		}
		version++
		if current = listeners(); len(current) == 0 {
			break // the change committed while nobody listened
		}
	}
	if len(current) != 0 {
		t.Fatal("instance B reconnected before every change during the outage; the machine is too slow for this test")
	}
	waitFor(t, "instance B to listen on a new connection", func() bool {
		current = listeners()
		return len(current) == 1 && !slices.Contains(killed, current[0])
	})
	waitFor(t, "instance B to see the change made while it was disconnected", func() bool {
		v, err := b.manager.Definition(ctx, "cleanup_sessions")
		return err == nil && v.Config.MaxAttempts == attempts && v.Version == version
	})

	// B has finished the reload it does on connecting, so this change can
	// only arrive as a notification.
	if _, err := a.manager.Update(ctx, "cleanup_sessions", jobs.ConfigPatch{Enabled: ptr(false)}, jobs.Change{Version: version, Reason: "maintenance"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "instance B to see the change made after it reconnected", func() bool {
		v, err := b.manager.Definition(ctx, "cleanup_sessions")
		return err == nil && !v.Config.Enabled && v.Version == version+1
	})
}

// TestListenerListensBeforeItReloads checks the order the listener follows
// on reconnecting: LISTEN, then the full reload. In the other order, a
// change committed after the reload has read the definitions and before
// LISTEN takes effect notifies nobody and isn't in what the reload read,
// so the instance misses it until the periodic resync, minutes later.
//
// Instance B's pool traces its queries. Once B's listener is killed, the
// next full reload B makes, the one on reconnecting, commits a change
// through instance A the moment it has read the definitions, before it
// returns. Listening first, B is already listening and gets the
// notification; reloading first, B never sees the change within the wait.
func TestListenerListensBeforeItReloads(t *testing.T) {
	ctx := operator()
	pool := newPool(t)
	a := newManager(t, pool)

	hook := &reloadHook{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = hook
	traced, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	b := newManager(t, traced)
	run(t, b.manager)

	listener := func() (int32, bool) {
		var pid int32
		err := pool.QueryRow(context.Background(), `SELECT pid FROM pg_stat_activity
			WHERE datname = current_database() AND query = 'LISTEN gorbital_jobs' AND pid <> pg_backend_pid()`).Scan(&pid)
		return pid, err == nil
	}
	var pid int32
	waitFor(t, "instance B to listen", func() bool { var ok bool; pid, ok = listener(); return ok })

	// Arm the hook after the kill: B waits a second before reconnecting,
	// so the reload it fires on is the one on reconnecting. (A B that
	// reloads first has finished its first reload before it listens.)
	var ok bool
	if err := pool.QueryRow(context.Background(), "SELECT pg_terminate_backend($1)", pid).Scan(&ok); err != nil || !ok {
		t.Fatalf("pg_terminate_backend(%d) = %v, %v", pid, ok, err)
	}
	changed := make(chan error, 1)
	hook.arm(func() {
		_, err := a.manager.Update(ctx, "cleanup_sessions", jobs.ConfigPatch{MaxAttempts: ptr(42)}, jobs.Change{Version: 0, Reason: "during the reload"})
		changed <- err
	})
	if err := receive(t, changed, "instance B to reload on reconnecting"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "instance B to see the change committed while it reloaded", func() bool {
		v, err := b.manager.Definition(ctx, "cleanup_sessions")
		return err == nil && v.Config.MaxAttempts == 42 && v.Version == 1
	})
}

// reloadHook is a query tracer that runs a function, once it is armed, when
// the next full reload of the job definitions has read them: the query
// Manager.Reload makes, SELECT ... FROM jobs_definitions WHERE org_id IS
// NULL with no name.
type reloadHook struct {
	mu sync.Mutex
	fn func()
}

type tracedSQL struct{}

func (h *reloadHook) arm(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fn = fn
}

func (h *reloadHook) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, tracedSQL{}, data.SQL)
}

func (h *reloadHook) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	sql, _ := ctx.Value(tracedSQL{}).(string)
	sql = strings.TrimSpace(sql)
	if data.Err != nil || !strings.Contains(sql, "FROM jobs_definitions") || !strings.HasSuffix(sql, "WHERE org_id IS NULL") {
		return
	}
	h.mu.Lock()
	fn := h.fn
	h.fn = nil
	h.mu.Unlock()
	if fn != nil {
		fn()
	}
}
