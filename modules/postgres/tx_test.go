package postgres_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gorbital.dev/modules/postgres"
	"gorbital.dev/modules/postgres/pgtest"
)

// fakeTx records how InTxWithOptions ends a transaction. Methods fn would
// call aren't implemented: the embedded nil pgx.Tx panics if one is.
type fakeTx struct {
	pgx.Tx
	commitErr error

	commits, rollbacks int
	rollbackCtxErr     error // ctx.Err() of the last Rollback's context
}

func (f *fakeTx) Commit(context.Context) error {
	f.commits++
	return f.commitErr
}

func (f *fakeTx) Rollback(ctx context.Context) error {
	f.rollbacks++
	f.rollbackCtxErr = ctx.Err()
	return nil
}

// fakeBeginner starts tx, or fails with err.
type fakeBeginner struct {
	tx  *fakeTx
	err error
}

func (b fakeBeginner) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	if b.err != nil {
		return nil, b.err
	}
	return b.tx, nil
}

// TestInTxFailures attacks what InTxWithOptions promises when a
// transaction can't finish normally: a failed Begin returns its error
// without running fn; a failed Commit returns its error; when fn fails
// after its context was cancelled, the transaction is still rolled back,
// with a context that isn't cancelled, and fn's error comes back unchanged;
// and a panic in fn rolls back, again with a live context, and continues
// with the same value. TestInTx covers the plain error and panic paths
// against PostgreSQL.
func TestInTxFailures(t *testing.T) {
	errBegin := errors.New("begin refused")
	errCommit := errors.New("commit refused")
	errFn := errors.New("fn failed")
	tests := []struct {
		name          string
		beginErr      error
		commitErr     error
		cancel        bool // cancel the context inside fn
		fnErr         error
		panic         any
		wantErr       error // matched with errors.Is
		wantSame      bool  // the error is wantErr itself, nothing joined
		wantFn        bool
		wantCommits   int
		wantRollbacks int
	}{
		{name: "begin fails", beginErr: errBegin, wantErr: errBegin},
		{name: "commit fails", commitErr: errCommit, wantErr: errCommit, wantFn: true, wantCommits: 1},
		{name: "fn fails after its context is cancelled", cancel: true, fnErr: errFn, wantErr: errFn, wantSame: true, wantFn: true, wantRollbacks: 1},
		{name: "fn panics", panic: "kaboom", wantFn: true, wantRollbacks: 1},
		{name: "fn panics after its context is cancelled", cancel: true, panic: "kaboom", wantFn: true, wantRollbacks: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tx := &fakeTx{commitErr: tt.commitErr}
			ran := false
			var (
				err       error
				recovered any
			)
			func() {
				defer func() { recovered = recover() }()
				err = postgres.InTx(ctx, fakeBeginner{tx: tx, err: tt.beginErr}, func(pgx.Tx) error {
					ran = true
					if tt.cancel {
						cancel()
					}
					if tt.panic != nil {
						panic(tt.panic)
					}
					return tt.fnErr
				})
			}()

			if recovered != tt.panic {
				t.Fatalf("recovered %v, want %v", recovered, tt.panic)
			}
			switch {
			case tt.wantErr == nil && tt.panic == nil && err != nil:
				t.Errorf("InTx() error = %v, want nil", err)
			case tt.wantErr != nil && !errors.Is(err, tt.wantErr):
				t.Errorf("InTx() error = %v, want %v", err, tt.wantErr)
			case tt.wantSame && err != tt.wantErr: //nolint:errorlint // fn's error must come back unchanged
				t.Errorf("InTx() error = %v, want fn's error unchanged", err)
			}
			if ran != tt.wantFn {
				t.Errorf("fn ran = %t, want %t", ran, tt.wantFn)
			}
			if tx.commits != tt.wantCommits || tx.rollbacks != tt.wantRollbacks {
				t.Errorf("commits, rollbacks = %d, %d; want %d, %d", tx.commits, tx.rollbacks, tt.wantCommits, tt.wantRollbacks)
			}
			if tx.rollbacks > 0 && tx.rollbackCtxErr != nil {
				t.Errorf("rolled back with a context that is done (%v), want one that isn't cancelled", tx.rollbackCtxErr)
			}
		})
	}
}

// TestInTxCommitFailsOnServer attacks InTx with failures PostgreSQL reports
// only at commit: a deferred unique constraint violated by fn's insert, and
// a context cancelled after fn's work but before the commit. InTx must
// return the error, nothing fn wrote may persist, and the connection must
// go back to the pool.
func TestInTxCommitFailsOnServer(t *testing.T) {
	pool := pgtest.New(t)
	mustExec(t, pool, `CREATE TABLE items (name text, CONSTRAINT items_name_key UNIQUE (name) DEFERRABLE INITIALLY DEFERRED)`)
	mustExec(t, pool, `INSERT INTO items VALUES ('taken')`)

	t.Run("deferred constraint", func(t *testing.T) {
		err := postgres.InTx(context.Background(), pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(context.Background(), `INSERT INTO items VALUES ('fresh'), ('taken')`)
			return err // nil: the constraint is checked at commit
		})
		if constraint, ok := postgres.UniqueViolation(err); !ok || constraint != "items_name_key" || !strings.Contains(err.Error(), "postgres: commit") {
			t.Fatalf("InTx() error = %v, want the commit's unique violation of items_name_key", err)
		}
		assertItems(t, pool, "taken")
	})

	t.Run("context cancelled before commit", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		err := postgres.InTx(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO items VALUES ('cancelled')`); err != nil {
				return err
			}
			cancel()
			return nil
		})
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "postgres: commit") {
			t.Fatalf("InTx() error = %v, want the commit's context.Canceled", err)
		}
		assertItems(t, pool, "taken")
	})
}

// assertItems fails unless items holds exactly want and no connection is
// still checked out of pool.
func assertItems(t *testing.T, pool *pgxpool.Pool, want ...string) {
	t.Helper()
	rows, err := pool.Query(context.Background(), "SELECT name FROM items ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("rows = %v, want %v", names, want)
	}
	if n := pool.Stat().AcquiredConns(); n != 0 {
		t.Errorf("%d connections still acquired, want 0", n)
	}
}
