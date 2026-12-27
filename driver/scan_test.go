package driver_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
)

// TestStatementsReadingTheirOwnTable covers a statement that reads the table
// it is writing. A scan produces rows as it goes, so what keeps these correct
// is that it never visits a row linked in after it started -- and, for an
// upsert, that the source is read before anything is replaced.
func TestStatementsReadingTheirOwnTable(t *testing.T) {
	db := open(t)
	mustExecAll(t, db, `CREATE TABLE t (id INT PRIMARY KEY, n INT)`)
	// Enough rows that the scan is still under way when the first are written.
	for i := range 300 {
		mustExec(t, db, `INSERT INTO t VALUES (`+strconv.Itoa(i)+`, 0)`)
	}

	count := func(where string) string {
		t.Helper()
		return queryArgs(t, db, `SELECT count(*) FROM t WHERE `+where)[0]
	}

	// Doubles the table. Chasing its own rows, it would never end.
	mustExec(t, db, `INSERT INTO t SELECT id + 1000, n FROM t`)
	if got := count(`true`); got != "600" {
		t.Fatalf("after INSERT ... SELECT from itself: %s rows, want 600", got)
	}

	// Every row lands on another row that the source has not reached yet. Each
	// must still be read as it was before the statement began.
	mustExec(t, db, `INSERT INTO t SELECT 1299 - (id - 1000), 1 FROM t WHERE id >= 1000
		ON CONFLICT (id) DO UPDATE SET n = t.n + excluded.n`)
	if got := count(`id >= 1000 AND n = 1`); got != "300" {
		t.Errorf("after an upsert from itself: %s rows updated exactly once, want 300", got)
	}
	if got := count(`true`); got != "600" {
		t.Errorf("the upsert changed the row count to %s", got)
	}
}

// TestOpenRowsInATransaction covers a result set that is still being read when
// a later statement of the same transaction changes the rows it has not yet
// produced. They are returned as they were when the query ran, which is what
// PostgreSQL does, and it is why a scan inside an explicit transaction takes
// its rows up front.
func TestOpenRowsInATransaction(t *testing.T) {
	db := open(t)
	mustExecAll(t, db, `CREATE TABLE t (id INT PRIMARY KEY, n INT)`)
	for i := range 200 {
		mustExec(t, db, `INSERT INTO t VALUES (`+strconv.Itoa(i)+`, 0)`)
	}

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(`SELECT id FROM t`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	var seen int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		if seen == 0 {
			if _, err := tx.Exec(`DELETE FROM t WHERE id > 100`); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(`UPDATE t SET n = 1 WHERE id BETWEEN 50 AND 100`); err != nil {
				t.Fatal(err)
			}
		}
		seen++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if seen != 200 {
		t.Errorf("the open result set produced %d rows, want the 200 it started with", seen)
	}
	if got := queryArgs(t, tx, `SELECT count(*) FROM t`); !slices.Equal(got, []string{"101"}) {
		t.Errorf("a new query in the transaction sees %v rows, want 101", got)
	}
}

// TestScanStopsWhenCancelled checks that a scan in progress honours its
// context between rows, not merely when the statement starts.
func TestScanStopsWhenCancelled(t *testing.T) {
	db := open(t)
	mustExecAll(t, db, `CREATE TABLE t (id INT)`)
	for i := range 500 {
		mustExec(t, db, `INSERT INTO t VALUES (`+strconv.Itoa(i)+`)`)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rows, err := db.QueryContext(ctx, `SELECT id FROM t`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	var seen int
	for rows.Next() {
		seen++
		if seen == 10 {
			cancel()
		}
	}
	if seen >= 500 {
		t.Errorf("the scan ran to the end after its context was cancelled")
	}
	if err := rows.Err(); !errors.Is(err, context.Canceled) {
		t.Errorf("rows.Err() = %v, want context.Canceled", err)
	}
}
