package driver_test

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
)

// TestConcurrentDuplicateKeys covers two transactions inserting the same key.
//
// Neither can see the other's row, so a uniqueness check that consulted only
// the snapshot would pass both and leave the key in the table twice. The
// check therefore looks past the snapshot, and what it reports depends on
// whether the other transaction's fate is known yet.
func TestConcurrentDuplicateKeys(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	mustExecAll(t, db,
		`CREATE TABLE t (id INT PRIMARY KEY, s TEXT)`,
		`CREATE UNIQUE INDEX t_live ON t (s) WHERE id > 100`,
	)

	first, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Taken before the first transaction commits, so its snapshot never sees
	// the row however the first one ends.
	old, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Rollback() }()
	if got := queryArgs(t, old, `SELECT count(*) FROM t`); !slices.Equal(got, []string{"0"}) {
		t.Fatalf("got %v", got)
	}

	if _, err := first.Exec(`INSERT INTO t VALUES (1, 'a')`); err != nil {
		t.Fatal(err)
	}

	// While the first is still open the key is contended, not taken: it may
	// yet roll back. The second is told to retry, as for a concurrent update.
	_, err = db.Exec(`INSERT INTO t VALUES (1, 'b')`)
	if got := sqlstate(err); got != "40001" {
		t.Errorf("a key held by an open transaction: SQLSTATE %q (%v), want 40001", got, err)
	}
	// A different key is nobody's business.
	mustExecAll(t, db, `INSERT INTO t VALUES (2, 'b')`)

	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}

	// Committed, the key is simply taken -- for a transaction that can see the
	// row and for one whose snapshot is too old to.
	_, err = db.Exec(`INSERT INTO t VALUES (1, 'c')`)
	if got := sqlstate(err); got != "23505" {
		t.Errorf("a committed key: SQLSTATE %q (%v), want 23505", got, err)
	}
	_, err = old.Exec(`INSERT INTO t VALUES (1, 'd')`)
	if got := sqlstate(err); got != "23505" {
		t.Errorf("a key committed after the snapshot: SQLSTATE %q (%v), want 23505", got, err)
	}

	// A rolled back insert leaves the key free.
	gone, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gone.Exec(`INSERT INTO t VALUES (3, 'e')`); err != nil {
		t.Fatal(err)
	}
	if err := gone.Rollback(); err != nil {
		t.Fatal(err)
	}
	mustExecAll(t, db, `INSERT INTO t VALUES (3, 'f')`)

	// The partial index is only contended among the rows it covers.
	open1, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = open1.Rollback() }()
	if _, err := open1.Exec(`INSERT INTO t VALUES (200, 'x'), (50, 'y')`); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO t VALUES (201, 'x')`)
	if got := sqlstate(err); got != "40001" {
		t.Errorf("a covered key held by an open transaction: SQLSTATE %q (%v), want 40001", got, err)
	}
	mustExecAll(t, db, `INSERT INTO t VALUES (51, 'y')`, `INSERT INTO t VALUES (202, 'y')`)

	want := []string{"1|a", "2|b", "3|f", "51|y", "202|y"}
	if got := queryArgs(t, db, `SELECT id, s FROM t ORDER BY id`); !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestStatementEndChecksSeeOnlyTheFinalRows covers statements whose rows pass
// through a state that violates a constraint before the statement ends. Only
// where they end up counts.
func TestStatementEndChecksSeeOnlyTheFinalRows(t *testing.T) {
	db := open(t)
	mustExecAll(t, db,
		`CREATE TABLE t (id INT PRIMARY KEY, n INT UNIQUE)`,
		`INSERT INTO t VALUES (1, 1), (2, 2), (3, 3)`,
		// Every row collides with its neighbour on the way through.
		`UPDATE t SET n = n + 1`,
		`UPDATE t SET id = id + 1, n = n - 1`,
		// A row keeping its key does not collide with its own old version.
		`UPDATE t SET n = n WHERE id = 2`,
	)
	want := []string{"2|1", "3|2", "4|3"}
	if got := queryArgs(t, db, `SELECT id, n FROM t ORDER BY id`); !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	for _, stmt := range []string{
		`INSERT INTO t VALUES (20, 20), (21, 20)`,
		`INSERT INTO t VALUES (22, 1)`,
		`UPDATE t SET n = 1 WHERE id = 3`,
		`UPDATE t SET n = 7`,
		`INSERT INTO t VALUES (2, 30) ON CONFLICT (n) DO NOTHING`,
	} {
		_, err := db.Exec(stmt)
		if got := sqlstate(err); got != "23505" {
			t.Errorf("%s: SQLSTATE %q (%v), want 23505", stmt, got, err)
		}
	}
	// A failed statement changes nothing.
	if got := queryArgs(t, db, `SELECT id, n FROM t ORDER BY id`); !slices.Equal(got, want) {
		t.Errorf("after the rejected statements: got %v, want %v", got, want)
	}
}

// TestUniqueIndexOverExistingDuplicates covers creating a unique index on a
// table that already breaks it. Uniqueness is verified for rows as they are
// written, so this is the only moment the rows already there are looked at.
func TestUniqueIndexOverExistingDuplicates(t *testing.T) {
	db := open(t)
	mustExecAll(t, db,
		`CREATE TABLE t (a INT, b INT)`,
		`INSERT INTO t VALUES (1, 1), (1, 2), (NULL, 3), (NULL, 4), (2, 0)`,
	)

	_, err := db.Exec(`CREATE UNIQUE INDEX u_a ON t (a)`)
	if got := sqlstate(err); got != "23505" {
		t.Fatalf("SQLSTATE %q (%v), want 23505", got, err)
	}
	if !strings.Contains(err.Error(), `could not create unique index "u_a"`) {
		t.Errorf("got %v", err)
	}
	// The rejected index is not left behind: its name is free, and nothing
	// enforces it.
	mustExecAll(t, db,
		`INSERT INTO t VALUES (1, 5)`,
		// A partial index that leaves the duplicates out is fine, and so is
		// one over rows that differ.
		`CREATE UNIQUE INDEX u_a ON t (a) WHERE b = 0`,
		`CREATE UNIQUE INDEX u_ab ON t (a, b)`,
	)
	_, err = db.Exec(`INSERT INTO t VALUES (2, 0)`)
	if got := sqlstate(err); got != "23505" {
		t.Errorf("the accepted index is not enforced: SQLSTATE %q (%v)", got, err)
	}
}

// TestForeignKeyColumnOrder covers a reference that lists the parent's
// columns in a different order from its key. The check finds the parent row
// through the key's index, and has to line the values up to do it.
func TestForeignKeyColumnOrder(t *testing.T) {
	db := open(t)
	mustExecAll(t, db,
		`CREATE TABLE p (a INT, b INT, PRIMARY KEY (a, b))`,
		`CREATE TABLE c (id INT PRIMARY KEY, y INT, x INT,
			FOREIGN KEY (y, x) REFERENCES p (b, a) ON DELETE CASCADE)`,
		`INSERT INTO p VALUES (1, 2), (3, 4)`,
		`INSERT INTO c VALUES (1, 2, 1), (2, 4, 3), (3, NULL, 1)`,
	)
	_, err := db.Exec(`INSERT INTO c VALUES (4, 1, 2)`)
	if got := sqlstate(err); got != "23503" {
		t.Errorf("a reference with its columns swapped: SQLSTATE %q (%v), want 23503", got, err)
	}

	mustExecAll(t, db, `DELETE FROM p WHERE a = 1`)
	want := []string{"2", "3"}
	if got := queryArgs(t, db, `SELECT id FROM c ORDER BY id`); !slices.Equal(got, want) {
		t.Errorf("after the cascade: got %v, want %v", got, want)
	}
}
