package driver_test

import (
	"slices"
	"strings"
	"testing"
)

// TestHashJoinAgreesWithNestedLoop runs each join twice: as written, which
// the optimizer hashes, and with its equality spelled as a pair of
// inequalities, which it cannot hash and runs as a nested loop.
//
// The two spellings mean the same thing for every value including NULL --
// `a <= b AND a >= b` is unknown exactly when `a = b` is -- so any difference
// is the hash join's doing. The rows are chosen for the ways it could differ:
// NULL keys on both sides, keys that repeat, keys with no partner, and keys
// that are equal across numeric kinds.
func TestHashJoinAgreesWithNestedLoop(t *testing.T) {
	db := open(t)
	mustExecAll(t, db,
		`CREATE TABLE a (id INT, k INT, s TEXT)`,
		`CREATE TABLE b (id INT, k NUMERIC(6,1), s TEXT)`,
		`INSERT INTO a VALUES (1, 1, 'x'), (2, 1, 'y'), (3, 2, 'x'), (4, NULL, 'x'), (5, 9, 'z'), (6, 3, NULL)`,
		`INSERT INTO b VALUES (1, 1.0, 'x'), (2, 1, 'q'), (3, 2.5, 'x'), (4, NULL, 'x'), (5, 7, 'z'), (6, 3.0, NULL), (7, 2, 'x')`,
	)

	const order = ` ORDER BY a.id NULLS LAST, b.id NULLS LAST`
	conditions := []struct {
		hashed, looped string
	}{
		{hashed: `a.k = b.k`, looped: `a.k <= b.k AND a.k >= b.k`},
		{hashed: `b.k = a.k`, looped: `b.k <= a.k AND b.k >= a.k`},
		{hashed: `a.k = b.k AND a.s = b.s`, looped: `a.k <= b.k AND a.k >= b.k AND a.s <= b.s AND a.s >= b.s`},
		{hashed: `a.k = b.k AND a.id < b.id`, looped: `a.k <= b.k AND a.k >= b.k AND a.id < b.id`},
		{hashed: `a.k = b.k AND a.s = 'x'`, looped: `a.k <= b.k AND a.k >= b.k AND a.s = 'x'`},
		{hashed: `a.k = b.k AND b.s = 'x'`, looped: `a.k <= b.k AND a.k >= b.k AND b.s = 'x'`},
		{hashed: `a.k + 1 = b.k * 2`, looped: `a.k + 1 <= b.k * 2 AND a.k + 1 >= b.k * 2`},
		{hashed: `a.s = b.s`, looped: `a.s <= b.s AND a.s >= b.s`},
	}
	for _, kind := range []string{"JOIN", "LEFT JOIN", "RIGHT JOIN", "FULL JOIN"} {
		for _, c := range conditions {
			hashed := `SELECT a.id, b.id FROM a ` + kind + ` b ON ` + c.hashed + order
			looped := `SELECT a.id, b.id FROM a ` + kind + ` b ON ` + c.looped + order
			got, want := queryArgs(t, db, hashed), queryArgs(t, db, looped)
			if !slices.Equal(got, want) {
				t.Errorf("%s ON %s\n  hashed: %v\n  looped: %v", kind, c.hashed, got, want)
			}
			if kind == "JOIN" && len(want) == 0 {
				t.Errorf("ON %s joins nothing, so it compares nothing", c.hashed)
			}
		}
	}
}

// TestConditionsAroundOuterJoins pins down the answers for conditions the
// optimizer moves, and for those it must leave alone. An outer join is where
// the two differ: a condition on the side that is padded with NULLs means one
// thing in ON and another in WHERE.
func TestConditionsAroundOuterJoins(t *testing.T) {
	db := open(t)
	mustExecAll(t, db,
		`CREATE TABLE p (id INT PRIMARY KEY, s TEXT)`,
		`CREATE TABLE c (id INT PRIMARY KEY, p_id INT, n INT)`,
		`INSERT INTO p VALUES (1, 'one'), (2, 'two'), (3, 'three')`,
		`INSERT INTO c VALUES (10, 1, 5), (11, 1, 7), (12, 2, 5), (13, NULL, 5)`,
	)

	tests := []struct {
		name string
		sql  string
		want string
	}{
		{
			name: "ON over the padded side keeps every left row",
			sql:  `SELECT p.id, c.id FROM p LEFT JOIN c ON c.p_id = p.id AND c.n = 7 ORDER BY p.id, c.id`,
			want: "1|11 2|NULL 3|NULL",
		},
		{
			name: "the same condition in WHERE drops the padded rows",
			sql:  `SELECT p.id, c.id FROM p LEFT JOIN c ON c.p_id = p.id WHERE c.n = 7 ORDER BY p.id, c.id`,
			want: "1|11",
		},
		{
			name: "ON over the preserved side only stops it matching",
			sql:  `SELECT p.id, c.id FROM p LEFT JOIN c ON c.p_id = p.id AND p.id = 1 ORDER BY p.id, c.id`,
			want: "1|10 1|11 2|NULL 3|NULL",
		},
		{
			name: "WHERE over the preserved side removes rows",
			sql:  `SELECT p.id, c.id FROM p LEFT JOIN c ON c.p_id = p.id WHERE p.id = 1 ORDER BY p.id, c.id`,
			want: "1|10 1|11",
		},
		{
			name: "an anti-join by IS NULL on the padded side",
			sql:  `SELECT p.id FROM p LEFT JOIN c ON c.p_id = p.id WHERE c.id IS NULL ORDER BY p.id`,
			want: "3",
		},
		{
			name: "RIGHT JOIN: ON over the padded side",
			sql:  `SELECT p.id, c.id FROM p RIGHT JOIN c ON c.p_id = p.id AND p.id = 1 ORDER BY c.id`,
			want: "1|10 1|11 NULL|12 NULL|13",
		},
		{
			name: "RIGHT JOIN: WHERE over the preserved side",
			sql:  `SELECT p.id, c.id FROM p RIGHT JOIN c ON c.p_id = p.id WHERE c.n = 5 ORDER BY c.id`,
			want: "1|10 2|12 NULL|13",
		},
		{
			name: "FULL JOIN: ON over either side keeps both",
			sql: `SELECT p.id, c.id FROM p FULL JOIN c ON c.p_id = p.id AND p.id = 1 AND c.n = 5
				ORDER BY p.id NULLS LAST, c.id NULLS LAST`,
			want: "1|10 2|NULL 3|NULL NULL|11 NULL|12 NULL|13",
		},
		{
			name: "a comma join with everything in WHERE",
			sql:  `SELECT p.id, c.id FROM p, c WHERE c.p_id = p.id AND p.s = 'one' AND c.n > 5`,
			want: "1|11",
		},
		{
			name: "an inner join whose ON relates nothing is a product",
			sql:  `SELECT p.id, c.id FROM p JOIN c ON p.id = 3 AND c.n = 7`,
			want: "3|11",
		},
		{
			name: "three tables, filtered at each end",
			sql: `SELECT p.id, c.id, d.id FROM p JOIN c ON c.p_id = p.id JOIN c AS d ON d.p_id = c.p_id
				WHERE p.s = 'one' AND d.n = 7 ORDER BY c.id`,
			want: "1|10|11 1|11|11",
		},
		{
			name: "a parameter in a pushed condition",
			sql:  `SELECT c.id FROM p JOIN c ON c.p_id = p.id WHERE p.id = $1 ORDER BY c.id`,
			want: "10 11",
		},
		{
			name: "a correlated subquery over a join",
			sql: `SELECT p.id FROM p WHERE EXISTS (
				SELECT 1 FROM c JOIN c AS d ON d.p_id = c.p_id WHERE c.p_id = p.id AND d.n = 7) ORDER BY p.id`,
			want: "1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var args []any
			if strings.Contains(tt.sql, "$1") {
				args = []any{1}
			}
			if got := strings.Join(queryArgs(t, db, tt.sql, args...), " "); got != tt.want {
				t.Errorf("%s\n got: %s\nwant: %s", tt.sql, got, tt.want)
			}
		})
	}
}
