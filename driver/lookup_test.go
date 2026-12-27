package driver_test

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"

	lightsqldriver "github.com/oxisto/lightsql/driver"
)

// queryArgs runs a query with arguments and renders each row as one string.
func queryArgs(t *testing.T, q interface {
	Query(query string, args ...any) (*sql.Rows, error)
}, query string, args ...any) []string {
	t.Helper()
	rows, err := q.Query(query, args...)
	return collect(t, query, rows, err)
}

// stmtRows is queryArgs for a statement that was prepared earlier.
func stmtRows(t *testing.T, stmt *sql.Stmt, args ...any) []string {
	t.Helper()
	rows, err := stmt.Query(args...)
	return collect(t, "prepared statement", rows, err)
}

// collect drains a result set, rendering each row as one string.
func collect(t *testing.T, query string, rows *sql.Rows, err error) []string {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		cells := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range cells {
			ptrs[i] = &cells[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("%s: Scan: %v", query, err)
		}
		parts := make([]string, len(cells))
		for i, c := range cells {
			parts[i] = "NULL"
			if c.Valid {
				parts[i] = c.String
			}
		}
		out = append(out, strings.Join(parts, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}

// openNamed returns a second, separately named database within one test.
func openNamed(t *testing.T, name string) *sql.DB {
	t.Helper()
	name = t.Name() + "/" + name
	db, err := sql.Open("lightsql", name)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("db.Close: %v", err)
		}
		if !lightsqldriver.Drop(name) {
			t.Errorf("Drop(%q) found no instance", name)
		}
	})
	return db
}

// TestIndexedQueriesAgreeWithScans runs the same statements against two
// databases holding the same rows, one with indexes and one without, and
// requires the same answers.
//
// An index is purely an access path, so this is the whole of its contract: no
// query may be able to tell whether it is there. Comparing against a scan
// rather than against written-out expectations means a wrong expectation
// cannot hide a wrong index.
func TestIndexedQueriesAgreeWithScans(t *testing.T) {
	plain, indexed := openNamed(t, "plain"), openNamed(t, "indexed")

	setup := []string{
		`CREATE TABLE t (id INT, a INT, b INT, s TEXT, n NUMERIC(10,2), f DOUBLE PRECISION)`,
		`CREATE TABLE u (id INT, t_id INT, note TEXT)`,
	}
	indexes := []string{
		`CREATE INDEX t_id ON t (id)`,
		`CREATE INDEX t_a ON t (a)`,
		`CREATE INDEX t_ab ON t (a, b)`,
		`CREATE INDEX t_s ON t (s)`,
		`CREATE INDEX t_n ON t (n)`,
		`CREATE INDEX t_f ON t (f)`,
		`CREATE INDEX u_t_id ON u (t_id)`,
	}
	mustExecAll(t, plain, setup...)
	mustExecAll(t, indexed, setup...)
	// Half the indexes exist before the rows and half are built over them, so
	// both ways of filling an index are compared against the scan.
	mustExecAll(t, indexed, indexes[:3]...)

	var data []string
	for i := range 200 {
		a, b := i%7, i%3
		data = append(data,
			fmt.Sprintf(`INSERT INTO t VALUES (%d, %d, %d, 's%d', %d.50, %d.25)`, i, a, b, i%11, i%13, i%5),
			fmt.Sprintf(`INSERT INTO u VALUES (%d, %d, 'n%d')`, i, i%50, i))
	}
	data = append(data,
		`INSERT INTO t VALUES (NULL, NULL, NULL, NULL, NULL, NULL)`,
		`INSERT INTO t VALUES (900, NULL, 1, 'only-b', 2, 2)`,
		`INSERT INTO t VALUES (901, 1, NULL, 'only-a', 2.00, 2.0)`,
		// Writes after the fact leave dead versions behind in the heap, and in
		// the index with them.
		`UPDATE t SET a = a + 100 WHERE id < 20`,
		`UPDATE t SET s = 'moved' WHERE a = 3`,
		`DELETE FROM t WHERE a = 5 AND b = 1`,
		`UPDATE t SET id = id + 1000 WHERE id = 42`,
		`DELETE FROM u WHERE t_id = 7`,
		`UPDATE u SET t_id = 3 WHERE t_id = 9`,
	)
	mustExecAll(t, plain, data...)
	mustExecAll(t, indexed, data...)
	mustExecAll(t, indexed, indexes[3:]...)

	queries := []struct {
		sql  string
		args []any
	}{
		{sql: `SELECT * FROM t WHERE id = 3`},
		{sql: `SELECT * FROM t WHERE id = 42`},
		{sql: `SELECT * FROM t WHERE id = 1042`},
		{sql: `SELECT * FROM t WHERE id = 99999`},
		{sql: `SELECT * FROM t WHERE id = NULL`},
		{sql: `SELECT * FROM t WHERE id = $1`, args: []any{7}},
		{sql: `SELECT * FROM t WHERE id = $1`, args: []any{"7"}},
		{sql: `SELECT * FROM t WHERE id = $1`, args: []any{nil}},
		{sql: `SELECT * FROM t WHERE id = 7.0`},
		{sql: `SELECT * FROM t WHERE id = 7.5`},
		{sql: `SELECT id FROM t WHERE a = 3 ORDER BY id`},
		{sql: `SELECT id FROM t WHERE a = 103 ORDER BY id`},
		{sql: `SELECT id FROM t WHERE a = 5 AND b = 1 ORDER BY id`},
		{sql: `SELECT id FROM t WHERE a = 5 AND b = 2 ORDER BY id`},
		{sql: `SELECT id FROM t WHERE b = $1 AND a = $2 ORDER BY id`, args: []any{0, 6}},
		{sql: `SELECT id FROM t WHERE a = 1 AND b IS NULL ORDER BY id`},
		{sql: `SELECT id FROM t WHERE a = 1 AND id > 100 ORDER BY id`},
		{sql: `SELECT id FROM t WHERE a = 1 AND a = 2 ORDER BY id`},
		{sql: `SELECT id FROM t WHERE s = 'moved' ORDER BY id`},
		{sql: `SELECT id FROM t WHERE s = 's4' ORDER BY id`},
		{sql: `SELECT id FROM t WHERE s = $1 ORDER BY id`, args: []any{"only-a"}},
		{sql: `SELECT id FROM t WHERE n = 2 ORDER BY id`},
		{sql: `SELECT id FROM t WHERE n = 2.5 ORDER BY id`},
		{sql: `SELECT id FROM t WHERE n = 2.50 ORDER BY id`},
		{sql: `SELECT id FROM t WHERE n = $1 ORDER BY id`, args: []any{3.5}},
		{sql: `SELECT id FROM t WHERE f = 2 ORDER BY id`},
		{sql: `SELECT id FROM t WHERE f = 2.25 ORDER BY id`},
		{sql: `SELECT id FROM t WHERE f = $1 ORDER BY id`, args: []any{1.25}},
		{sql: `SELECT count(*) FROM t WHERE a = 2`},
		{sql: `SELECT id FROM t WHERE a = 2 ORDER BY id LIMIT 3 OFFSET 1`},
		{sql: `SELECT t.id, u.note FROM t JOIN u ON u.t_id = t.id WHERE t.id = 3 ORDER BY u.id`},
		{sql: `SELECT id FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.t_id = t.id) ORDER BY id`},
		{sql: `SELECT id FROM t WHERE NOT EXISTS (SELECT 1 FROM u WHERE u.t_id = t.id) ORDER BY id`},
		{sql: `SELECT id, (SELECT count(*) FROM u WHERE u.t_id = t.id) FROM t WHERE a = 4 ORDER BY id`},
		{sql: `SELECT id FROM t WHERE id IN (SELECT t_id FROM u WHERE t_id = 3) ORDER BY id`},
		{sql: `SELECT id FROM (SELECT * FROM t WHERE a = 6) AS d WHERE b = 0 ORDER BY id`},
		{sql: `SELECT id FROM t WHERE a = 1 UNION SELECT id FROM t WHERE a = 2 ORDER BY id`},
	}
	for _, q := range queries {
		want := queryArgs(t, plain, q.sql, q.args...)
		got := queryArgs(t, indexed, q.sql, q.args...)
		if !slices.Equal(got, want) {
			t.Errorf("%s %v\n  with index:    %v\n  without index: %v", q.sql, q.args, got, want)
		}
	}

	// Writes through an index have to touch the same rows a scan would.
	writes := []struct {
		sql  string
		args []any
	}{
		{sql: `UPDATE t SET b = 9 WHERE id = $1`, args: []any{3}},
		{sql: `UPDATE t SET a = 77 WHERE a = 4`},
		{sql: `UPDATE t SET a = 78 WHERE a = 77 AND b = 2`},
		{sql: `DELETE FROM t WHERE id = 99999`},
		{sql: `DELETE FROM t WHERE a = 6 AND b = 0`},
		{sql: `DELETE FROM t WHERE id = NULL`},
		{sql: `DELETE FROM u WHERE t_id = $1`, args: []any{"3"}},
	}
	for _, w := range writes {
		var affected [2]int64
		for i, db := range []*sql.DB{plain, indexed} {
			res, err := db.Exec(w.sql, w.args...)
			if err != nil {
				t.Fatalf("%s: %v", w.sql, err)
			}
			if affected[i], err = res.RowsAffected(); err != nil {
				t.Fatal(err)
			}
		}
		if affected[0] != affected[1] {
			t.Errorf("%s affected %d rows without an index and %d with one", w.sql, affected[0], affected[1])
		}
	}
	for _, table := range []string{"t", "u"} {
		q := `SELECT * FROM ` + table + ` ORDER BY id`
		if got, want := queryArgs(t, indexed, q), queryArgs(t, plain, q); !slices.Equal(got, want) {
			t.Errorf("table %s differs after the writes\n  with index:    %v\n  without index: %v", table, got, want)
		}
	}
}

// TestIndexLookupSeesItsSnapshot covers the rule that an index finds versions
// and the snapshot decides which of them exist. Each step is a way an index
// tracking only the latest state of a row would answer differently from a
// scan.
func TestIndexLookupSeesItsSnapshot(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	mustExecAll(t, db,
		`CREATE TABLE t (id INT PRIMARY KEY, s TEXT)`,
		`INSERT INTO t VALUES (1, 'one'), (2, 'two')`,
	)
	const byID = `SELECT s FROM t WHERE id = $1`

	// An uncommitted insert is found by its own transaction and by nobody else.
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(`INSERT INTO t VALUES (3, 'three')`); err != nil {
		t.Fatal(err)
	}
	if got := queryArgs(t, writer, byID, 3); !slices.Equal(got, []string{"three"}) {
		t.Errorf("the writer does not find its own row: %v", got)
	}
	if got := queryArgs(t, db, byID, 3); got != nil {
		t.Errorf("an uncommitted row is visible to another connection: %v", got)
	}

	// Rolled back, it never shows -- there is no index entry to undo, so this
	// is the visibility rule alone.
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got := queryArgs(t, db, byID, 3); got != nil {
		t.Errorf("a rolled back row is found through the index: %v", got)
	}

	// A reader holding a snapshot keeps finding what it could see, after the
	// row is updated and after it is deleted.
	reader, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback() }()
	if got := queryArgs(t, reader, byID, 1); !slices.Equal(got, []string{"one"}) {
		t.Fatalf("got %v", got)
	}

	mustExecAll(t, db,
		`UPDATE t SET s = 'uno' WHERE id = 1`,
		`DELETE FROM t WHERE id = 2`,
		`INSERT INTO t VALUES (4, 'four')`,
	)
	for id, want := range map[int][]string{1: {"one"}, 2: {"two"}, 4: nil} {
		if got := queryArgs(t, reader, byID, id); !slices.Equal(got, want) {
			t.Errorf("the old snapshot finds %v for id %d, want %v", got, id, want)
		}
	}
	for id, want := range map[int][]string{1: {"uno"}, 2: nil, 4: {"four"}} {
		if got := queryArgs(t, db, byID, id); !slices.Equal(got, want) {
			t.Errorf("a new snapshot finds %v for id %d, want %v", got, id, want)
		}
	}

	// A key that moves is found under its new value only.
	mustExecAll(t, db, `UPDATE t SET id = 10 WHERE id = 1`)
	if got := queryArgs(t, db, byID, 1); got != nil {
		t.Errorf("the row is still found under its old key: %v", got)
	}
	if got := queryArgs(t, db, byID, 10); !slices.Equal(got, []string{"uno"}) {
		t.Errorf("the row is not found under its new key: %v", got)
	}
}

// TestPreparedStatementOutlivesItsIndex covers a plan that was made while an
// index existed and is run after it was dropped. A prepared statement is
// planned once, so the plan cannot be allowed to depend on the index still
// being there.
func TestPreparedStatementOutlivesItsIndex(t *testing.T) {
	db := open(t)
	mustExecAll(t, db,
		`CREATE TABLE t (id INT, a INT)`,
		`CREATE INDEX t_a ON t (a)`,
		`CREATE INDEX t_a_again ON t (a)`,
		`INSERT INTO t VALUES (1, 10), (2, 20), (3, 10)`,
	)

	sel, err := db.Prepare(`SELECT id FROM t WHERE a = $1 ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer sel.Close()
	upd, err := db.Prepare(`UPDATE t SET id = id + 100 WHERE a = $1`)
	if err != nil {
		t.Fatal(err)
	}
	defer upd.Close()

	want := []string{"1", "3"}
	if got := stmtRows(t, sel, 10); !slices.Equal(got, want) {
		t.Fatalf("with the index: got %v, want %v", got, want)
	}

	// Two indexes cover the column. Dropping one must leave the other working.
	mustExecAll(t, db, `DROP INDEX t_a`)
	if got := stmtRows(t, sel, 10); !slices.Equal(got, want) {
		t.Errorf("with one of two indexes dropped: got %v, want %v", got, want)
	}
	mustExecAll(t, db, `DROP INDEX t_a_again`)
	if got := stmtRows(t, sel, 10); !slices.Equal(got, want) {
		t.Errorf("with the index dropped: got %v, want %v", got, want)
	}

	res, err := upd.Exec(10)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 2 {
		t.Errorf("the update affected %d rows without its index, want 2", n)
	}

	// And back again: an index built over existing rows serves the old plan.
	mustExecAll(t, db, `CREATE INDEX t_a ON t (a)`)
	if got, want := stmtRows(t, sel, 10), []string{"101", "103"}; !slices.Equal(got, want) {
		t.Errorf("with the index rebuilt: got %v, want %v", got, want)
	}
}

// TestIndexSurvivesRestart covers the index after recovery. It is not stored:
// replaying the log rebuilds it, by the same path that built it the first
// time, and what matters is that it then answers as it did before.
func TestIndexSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	db, shut := onDisk(t, dir)
	mustExecAll(t, db,
		`CREATE TABLE t (id INT PRIMARY KEY, a INT)`,
		`CREATE INDEX t_a ON t (a)`,
		`INSERT INTO t VALUES (1, 10), (2, 20), (3, 10), (4, 40)`,
		`UPDATE t SET a = 30 WHERE id = 2`,
		`DELETE FROM t WHERE id = 4`,
		// A column added after the rows were written: they are stored short,
		// and an index over it has to file them under the column's default.
		`ALTER TABLE t ADD COLUMN tag TEXT DEFAULT 'old'`,
		`CREATE INDEX t_tag ON t (tag)`,
		`INSERT INTO t VALUES (5, 10, 'new')`,
	)

	check := func(when string, db *sql.DB) {
		t.Helper()
		tests := []struct {
			sql  string
			want []string
		}{
			{sql: `SELECT a FROM t WHERE id = 2`, want: []string{"30"}},
			{sql: `SELECT a FROM t WHERE id = 4`},
			{sql: `SELECT id FROM t WHERE a = 10 ORDER BY id`, want: []string{"1", "3", "5"}},
			{sql: `SELECT id FROM t WHERE a = 20`},
			{sql: `SELECT id FROM t WHERE tag = 'old' ORDER BY id`, want: []string{"1", "2", "3"}},
			{sql: `SELECT id FROM t WHERE tag = 'new'`, want: []string{"5"}},
		}
		for _, tt := range tests {
			if got := queryArgs(t, db, tt.sql); !slices.Equal(got, tt.want) {
				t.Errorf("%s: %s = %v, want %v", when, tt.sql, got, tt.want)
			}
		}
	}

	check("before the restart", db)
	shut()

	// Closing checkpoints, so this reads the compacted log.
	db, shut = onDisk(t, dir)
	check("after a checkpoint", db)
	mustExecAll(t, db, `INSERT INTO t VALUES (6, 60, 'new')`, `DELETE FROM t WHERE id = 6`)
	shut()

	db, _ = onDisk(t, dir)
	check("after a second restart", db)
}
