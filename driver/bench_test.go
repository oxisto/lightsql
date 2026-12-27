package driver_test

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	lightsqldriver "github.com/oxisto/lightsql/driver"
)

// benchRows is the table size the benchmarks run against. It is the size of
// the application table that made a point lookup's cost worth measuring: large
// enough that reading every row shows, small enough to load in a moment.
const benchRows = 50_000

// benchDB returns a database holding the given schema and benchRows rows in
// each of the named tables, produced by row.
func benchDB(b *testing.B, schema []string, tables map[string]func(i int) string) *sql.DB {
	b.Helper()

	db, err := sql.Open("lightsql", b.Name())
	if err != nil {
		b.Fatalf("sql.Open: %v", err)
	}
	b.Cleanup(func() {
		_ = db.Close()
		lightsqldriver.Drop(b.Name())
	})
	for _, ddl := range schema {
		if _, err := db.Exec(ddl); err != nil {
			b.Fatalf("%s: %v", ddl, err)
		}
	}

	// Loaded a thousand rows to a statement: constraints are checked once per
	// statement, so row-at-a-time loading would spend the setup re-checking.
	const batch = 1000
	for table, row := range tables {
		for start := 0; start < benchRows; start += batch {
			rows := make([]string, batch)
			for i := range rows {
				rows[i] = row(start + i)
			}
			stmt := "INSERT INTO " + table + " VALUES " + strings.Join(rows, ", ")
			if _, err := db.Exec(stmt); err != nil {
				b.Fatalf("loading %s: %v", table, err)
			}
		}
	}
	return db
}

// BenchmarkPointLookup measures finding one row by key, with and without an
// index over the key. Without one the cost is the table; with one it should
// not depend on the table at all.
func BenchmarkPointLookup(b *testing.B) {
	row := func(i int) string { return fmt.Sprintf("(%d, %d, 'row %d')", i, i%100, i) }

	for _, bb := range []struct {
		name   string
		schema []string
	}{
		{name: "scan", schema: []string{`CREATE TABLE t (id INT, a INT, s TEXT)`}},
		{name: "index", schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT, s TEXT)`}},
	} {
		b.Run(bb.name, func(b *testing.B) {
			db := benchDB(b, bb.schema, map[string]func(int) string{"t": row})
			stmt, err := db.Prepare(`SELECT s FROM t WHERE id = $1`)
			if err != nil {
				b.Fatal(err)
			}
			defer stmt.Close()

			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				var s string
				if err := stmt.QueryRow(i % benchRows).Scan(&s); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkUpdateByKey measures changing one row found by key. The statement
// still verifies the table's constraints when it finishes, so this is the cost
// of a write as an application pays it, not of the lookup alone.
func BenchmarkUpdateByKey(b *testing.B) {
	row := func(i int) string { return fmt.Sprintf("(%d, %d, 'row %d')", i, i%100, i) }
	db := benchDB(b,
		[]string{`CREATE TABLE t (id INT PRIMARY KEY, a INT, s TEXT)`},
		map[string]func(int) string{"t": row})
	stmt, err := db.Prepare(`UPDATE t SET a = $1 WHERE id = $2`)
	if err != nil {
		b.Fatal(err)
	}
	defer stmt.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if _, err := stmt.Exec(i, i%benchRows); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkInsertRow measures adding one row to a table that already holds
// benchRows, with a primary key to verify and a foreign key to follow. Both
// checks are per statement, so this is what they cost a single-row write.
func BenchmarkInsertRow(b *testing.B) {
	db := benchDB(b,
		[]string{
			`CREATE TABLE p (id INT PRIMARY KEY, s TEXT)`,
			`CREATE TABLE c (id INT PRIMARY KEY, p_id INT REFERENCES p (id), s TEXT)`,
		},
		map[string]func(int) string{
			"p": func(i int) string { return fmt.Sprintf("(%d, 'parent %d')", i, i) },
		})
	if _, err := db.Exec(`INSERT INTO c SELECT id, id, s FROM p`); err != nil {
		b.Fatal(err)
	}
	stmt, err := db.Prepare(`INSERT INTO c VALUES ($1, $2, 'new')`)
	if err != nil {
		b.Fatal(err)
	}
	defer stmt.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if _, err := stmt.Exec(benchRows+i, i%benchRows); err != nil {
			b.Fatal(err)
		}
	}
}
