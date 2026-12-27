package plan_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/oxisto/lightsql/internal/binder"
	"github.com/oxisto/lightsql/internal/catalog"
	"github.com/oxisto/lightsql/internal/exec"
	"github.com/oxisto/lightsql/internal/parser"
	"github.com/oxisto/lightsql/internal/plan"
	"github.com/oxisto/lightsql/internal/storage"
)

// planner binds and optimizes statements against a small schema, without an
// engine: the tests here are about which plan is chosen, not what it returns.
type planner struct {
	t   *testing.T
	cat *catalog.Catalog
	bnd *binder.Binder
}

func newPlanner(t *testing.T, schema ...string) *planner {
	t.Helper()
	mgr := storage.NewTxManager()
	cat := catalog.New(mgr)
	p := &planner{t: t, cat: cat, bnd: binder.New(cat)}
	tx := mgr.BeginTx(storage.ReadCommitted, false)
	for _, ddl := range schema {
		switch s := p.bind(ddl).(type) {
		case *plan.CreateTable:
			if err := exec.ExecCreateTable(cat, s); err != nil {
				t.Fatalf("%s: %v", ddl, err)
			}
		case *plan.CreateIndex:
			if err := exec.ExecCreateIndex(cat, tx, s); err != nil {
				t.Fatalf("%s: %v", ddl, err)
			}
		default:
			t.Fatalf("%s: unexpected statement %T in a schema", ddl, s)
		}
	}
	return p
}

func (p *planner) bind(sql string) plan.Stmt {
	p.t.Helper()
	tree, err := parser.ParseOne(sql)
	if err != nil {
		p.t.Fatalf("%s: %v", sql, err)
	}
	bound, err := p.bnd.Bind(tree)
	if err != nil {
		p.t.Fatalf("%s: %v", sql, err)
	}
	return plan.Optimize(bound)
}

// query returns the optimized plan of a SELECT as text.
func (p *planner) query(sql string) string {
	p.t.Helper()
	q, ok := p.bind(sql).(*plan.Query)
	if !ok {
		p.t.Fatalf("%s: not a query", sql)
	}
	return plan.Sprint(q.Root)
}

// tree writes an expected plan the way Sprint prints one, a node per line.
func tree(lines ...string) string { return strings.Join(lines, "\n") + "\n" }

var schema = []string{
	`CREATE TABLE t (id INT PRIMARY KEY, a INT, b INT, c TEXT, n NUMERIC, at TIMESTAMP)`,
	`CREATE INDEX t_a ON t (a)`,
	`CREATE INDEX t_ab ON t (a, b)`,
	`CREATE INDEX t_c_live ON t (c) WHERE b > 0`,
	`CREATE INDEX t_n ON t (n)`,
	`CREATE TABLE u (id INT PRIMARY KEY, t_id INT, x INT, UNIQUE (t_id, x))`,
}

// TestIndexSelection asserts the access path chosen for each predicate shape.
// The ineligible shapes matter as much as the eligible ones: an index used for
// a predicate it cannot answer returns too few rows, and nothing downstream
// can put them back.
func TestIndexSelection(t *testing.T) {
	p := newPlanner(t, schema...)

	tests := []struct {
		name string
		sql  string
		want string
	}{
		{
			name: "equality on the primary key",
			sql:  `SELECT * FROM t WHERE id = 1`,
			want: tree("Project", "  Filter", "    IndexScan t (id)"),
		},
		{
			name: "the column may be on either side",
			sql:  `SELECT * FROM t WHERE 1 = id`,
			want: tree("Project", "  Filter", "    IndexScan t (id)"),
		},
		{
			name: "a parameter is a key",
			sql:  `SELECT * FROM t WHERE id = $1`,
			want: tree("Project", "  Filter", "    IndexScan t (id)"),
		},
		{
			name: "equality on a plainly indexed column",
			sql:  `SELECT * FROM t WHERE a = 1`,
			want: tree("Project", "  Filter", "    IndexScan t (a)"),
		},
		{
			name: "equalities covering a wider index use it",
			sql:  `SELECT * FROM t WHERE b = 2 AND a = 1`,
			want: tree("Project", "  Filter", "    IndexScan t (a, b)"),
		},
		{
			name: "a unique key beats a wider one",
			sql:  `SELECT * FROM t WHERE a = 1 AND b = 2 AND id = 3`,
			want: tree("Project", "  Filter", "    IndexScan t (id)"),
		},
		{
			name: "another conjunct does not get in the way",
			sql:  `SELECT * FROM t WHERE a = 1 AND c LIKE 'x%'`,
			want: tree("Project", "  Filter", "    IndexScan t (a)"),
		},
		{
			name: "a comparison across numeric kinds is still a lookup",
			sql:  `SELECT * FROM t WHERE id = 1.0`,
			want: tree("Project", "  Filter", "    IndexScan t (id)"),
		},
		{
			name: "a cast on the key side is evaluated once",
			sql:  `SELECT * FROM t WHERE n = $1::numeric`,
			want: tree("Project", "  Filter", "    IndexScan t (n)"),
		},
		{
			name: "a partial index answers for its columns",
			sql:  `SELECT * FROM t WHERE c = 'x'`,
			want: tree("Project", "  Filter", "    IndexScan t (c)"),
		},
		{
			name: "half of a composite key is not enough",
			sql:  `SELECT * FROM u WHERE x = 1`,
			want: tree("Project", "  Filter", "    Scan u"),
		},
		{
			name: "equality on a column without an index",
			sql:  `SELECT * FROM t WHERE b = 1`,
			want: tree("Project", "  Filter", "    Scan t"),
		},
		{
			name: "OR pins neither column",
			sql:  `SELECT * FROM t WHERE id = 1 OR a = 2`,
			want: tree("Project", "  Filter", "    Scan t"),
		},
		{
			name: "IS NULL is not an equality",
			sql:  `SELECT * FROM t WHERE a IS NULL`,
			want: tree("Project", "  Filter", "    Scan t"),
		},
		{
			name: "a cast on the column hides it from the index",
			sql:  `SELECT * FROM t WHERE id::text = '1'`,
			want: tree("Project", "  Filter", "    Scan t"),
		},
		{
			name: "a column the binder had to convert is not bare",
			sql:  `SELECT * FROM t WHERE at = now()`,
			want: tree("Project", "  Filter", "    Scan t"),
		},
		{
			name: "an inequality is not a lookup",
			sql:  `SELECT * FROM t WHERE id > 1`,
			want: tree("Project", "  Filter", "    Scan t"),
		},
		{
			name: "two columns of the same row are not a key",
			sql:  `SELECT * FROM t WHERE id = a`,
			want: tree("Project", "  Filter", "    Scan t"),
		},
		{
			name: "a function call is not known to be fixed",
			sql:  `SELECT * FROM t WHERE c = lower('X')`,
			want: tree("Project", "  Filter", "    Scan t"),
		},
		{
			name: "no predicate, no lookup",
			sql:  `SELECT * FROM t`,
			want: tree("Project", "  Scan t"),
		},
		{
			name: "a correlated subquery looks up by the outer row",
			sql:  `SELECT * FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.id = t.a)`,
			want: tree(
				"Project",
				"  Filter",
				"    Scan t",
				"    Subquery",
				"      Project",
				"        Filter",
				"          IndexScan u (id)",
			),
		},
		{
			name: "a derived table is optimized like any other query",
			sql:  `SELECT * FROM (SELECT * FROM t WHERE id = 1) AS d`,
			want: tree("Project", "  Project", "    Filter", "      IndexScan t (id)"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := p.query(tt.sql); got != tt.want {
				t.Errorf("%s\ngot:\n%swant:\n%s", tt.sql, got, tt.want)
			}
		})
	}
}

// TestLookupForWrites checks that UPDATE and DELETE get an access path too.
// They do not run over a Scan node, so they are a separate code path through
// the optimizer and would otherwise go on reading the whole table.
func TestLookupForWrites(t *testing.T) {
	p := newPlanner(t, schema...)

	tests := []struct {
		name string
		sql  string
		// want is the ordinals the lookup probes, or nil for none.
		want []int
	}{
		{name: "update by primary key", sql: `UPDATE t SET a = 1 WHERE id = $1`, want: []int{0}},
		{name: "update by indexed column", sql: `UPDATE t SET b = 1 WHERE a = 2 AND b = 3`, want: []int{1, 2}},
		{name: "update without an index", sql: `UPDATE t SET a = 1 WHERE b = 2`},
		{name: "update of every row", sql: `UPDATE t SET a = 1`},
		{name: "delete by primary key", sql: `DELETE FROM t WHERE id = 7`, want: []int{0}},
		{name: "delete by a range", sql: `DELETE FROM t WHERE id < 7`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var lookup *plan.Lookup
			switch s := p.bind(tt.sql).(type) {
			case *plan.Update:
				lookup = s.Lookup
			case *plan.Delete:
				lookup = s.Lookup
			}

			var got []int
			if lookup != nil {
				got = lookup.Columns
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("%s: lookup over %v, want %v", tt.sql, got, tt.want)
			}
		})
	}
}

// TestJoinPlans asserts where conditions end up around a join, and whether the
// join is hashed. Moving a condition across an outer join in the wrong
// direction changes the answer rather than the speed, so the cases that must
// stay put are spelled out beside the ones that move.
func TestJoinPlans(t *testing.T) {
	p := newPlanner(t, schema...)

	tests := []struct {
		name string
		sql  string
		want string
	}{
		{
			name: "an equality between the sides is hashed",
			sql:  `SELECT * FROM t JOIN u ON u.t_id = t.id`,
			want: tree("Project", "  HashJoin INNER", "    Scan t", "    Scan u"),
		},
		{
			name: "an inequality is not",
			sql:  `SELECT * FROM t JOIN u ON u.t_id < t.id`,
			want: tree("Project", "  Join INNER", "    Scan t", "    Scan u"),
		},
		{
			name: "an equality within one side is a filter, not a key",
			sql:  `SELECT * FROM t JOIN u ON u.t_id = u.x`,
			want: tree("Project", "  Join CROSS", "    Scan t", "    Filter", "      Scan u"),
		},
		{
			name: "USING is hashed",
			sql:  `SELECT * FROM t JOIN u USING (id)`,
			want: tree("Project", "  HashJoin INNER", "    Scan t", "    Scan u"),
		},
		{
			name: "expressions over each side are keys",
			sql:  `SELECT * FROM t JOIN u ON t.id + 1 = u.t_id * 2`,
			want: tree("Project", "  HashJoin INNER", "    Scan t", "    Scan u"),
		},
		{
			name: "an expression mixing the sides is not a key",
			sql:  `SELECT * FROM t JOIN u ON t.id + u.x = 3`,
			want: tree("Project", "  Join INNER", "    Scan t", "    Scan u"),
		},
		{
			name: "a comma join with its condition in WHERE is an inner hash join",
			sql:  `SELECT * FROM t, u WHERE u.t_id = t.id`,
			want: tree("Project", "  HashJoin INNER", "    Scan t", "    Scan u"),
		},
		{
			name: "a cross join stays one",
			sql:  `SELECT * FROM t CROSS JOIN u`,
			want: tree("Project", "  Join CROSS", "    Scan t", "    Scan u"),
		},
		{
			name: "WHERE on one table moves below the join and reaches its index",
			sql:  `SELECT * FROM t JOIN u ON u.t_id = t.id WHERE t.id = 1 AND u.x > 2`,
			want: tree(
				"Project",
				"  HashJoin INNER",
				"    Filter",
				"      IndexScan t (id)",
				"    Filter",
				"      Scan u",
			),
		},
		{
			name: "ON conditions of an inner join move the same way",
			sql:  `SELECT * FROM t JOIN u ON u.t_id = t.id AND t.a = 1 AND u.id = 2`,
			want: tree(
				"Project",
				"  HashJoin INNER",
				"    Filter",
				"      IndexScan t (a)",
				"    Filter",
				"      IndexScan u (id)",
			),
		},
		{
			name: "a condition reaches the innermost table of a chain",
			sql: `SELECT * FROM t JOIN u ON u.t_id = t.id JOIN u AS v ON v.id = u.x
				WHERE t.a = 1 AND v.x = 2`,
			want: tree(
				"Project",
				"  HashJoin INNER",
				"    HashJoin INNER",
				"      Filter",
				"        IndexScan t (a)",
				"      Scan u",
				"    Filter",
				"      Scan u",
			),
		},
		{
			name: "a condition with no column stays above the join",
			sql:  `SELECT * FROM t JOIN u ON u.t_id = t.id WHERE $1 = 1`,
			want: tree("Project", "  Filter", "    HashJoin INNER", "      Scan t", "      Scan u"),
		},
		{
			name: "a condition holding a subquery stays above the join",
			sql:  `SELECT * FROM t JOIN u ON u.t_id = t.id WHERE t.a = (SELECT 1)`,
			want: tree(
				"Project",
				"  Filter",
				"    HashJoin INNER",
				"      Scan t",
				"      Scan u",
				"    Subquery",
				"      Project",
				"        SingleRow",
			),
		},
		{
			name: "LEFT JOIN: WHERE on the preserved side moves down",
			sql:  `SELECT * FROM t LEFT JOIN u ON u.t_id = t.id WHERE t.id = 1`,
			want: tree(
				"Project",
				"  HashJoin LEFT",
				"    Filter",
				"      IndexScan t (id)",
				"    Scan u",
			),
		},
		{
			name: "LEFT JOIN: WHERE on the padded side stays above",
			sql:  `SELECT * FROM t LEFT JOIN u ON u.t_id = t.id WHERE u.id IS NULL`,
			want: tree("Project", "  Filter", "    HashJoin LEFT", "      Scan t", "      Scan u"),
		},
		{
			name: "LEFT JOIN: WHERE relating the sides stays above",
			sql:  `SELECT * FROM t LEFT JOIN u ON u.t_id = t.id WHERE u.x = t.a`,
			want: tree("Project", "  Filter", "    HashJoin LEFT", "      Scan t", "      Scan u"),
		},
		{
			name: "LEFT JOIN: ON over the padded side filters it",
			sql:  `SELECT * FROM t LEFT JOIN u ON u.t_id = t.id AND u.id = 1`,
			want: tree(
				"Project",
				"  HashJoin LEFT",
				"    Scan t",
				"    Filter",
				"      IndexScan u (id)",
			),
		},
		{
			name: "LEFT JOIN: ON over the preserved side stays in the join",
			sql:  `SELECT * FROM t LEFT JOIN u ON u.t_id = t.id AND t.id = 1`,
			want: tree("Project", "  HashJoin LEFT", "    Scan t", "    Scan u"),
		},
		{
			name: "RIGHT JOIN mirrors LEFT",
			sql:  `SELECT * FROM t RIGHT JOIN u ON u.t_id = t.id AND t.id = 1 WHERE u.id = 2 AND t.a = 3`,
			want: tree(
				"Project",
				"  Filter",
				"    HashJoin RIGHT",
				"      Filter",
				"        IndexScan t (id)",
				"      Filter",
				"        IndexScan u (id)",
			),
		},
		{
			name: "FULL JOIN: nothing moves",
			sql:  `SELECT * FROM t FULL JOIN u ON u.t_id = t.id AND t.id = 1 WHERE u.id = 2`,
			want: tree("Project", "  Filter", "    HashJoin FULL", "      Scan t", "      Scan u"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := p.query(tt.sql); got != tt.want {
				t.Errorf("%s\ngot:\n%swant:\n%s", tt.sql, got, tt.want)
			}
		})
	}
}
