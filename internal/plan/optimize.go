package plan

import (
	"cmp"
	"slices"

	"github.com/oxisto/lightsql/internal/ast"
	"github.com/oxisto/lightsql/internal/catalog"
)

// Optimize rewrites a bound statement into one that produces the same rows
// with less work, and returns it.
//
// It runs once, on the tree the binder has just built and before anything
// executes it. That is the only moment a plan may be changed in place: from
// then on it is shared by every execution of its prepared statement, and the
// executor treats it as read-only.
//
// Every rewrite here must be safe to be wrong about. The schema can change
// between planning and execution, so a plan never assumes that what it was
// planned around is still there; see IndexScan.
func Optimize(s Stmt) Stmt {
	switch s := s.(type) {
	case *Query:
		s.Root = optimize(s.Root)

	case *Insert:
		if s.Source != nil {
			s.Source = optimize(s.Source)
		}
		for _, row := range s.Rows {
			optimizeExprs(row...)
		}
		for _, e := range s.Defaults {
			optimizeExprs(e)
		}
		if c := s.OnConflict; c != nil {
			optimizeExprs(c.Where)
			optimizeAssignments(c.Assignments)
		}
		optimizeReturning(s.Returning)

	case *Update:
		optimizeExprs(s.Where)
		optimizeAssignments(s.Assignments)
		optimizeReturning(s.Returning)
		s.Lookup = chooseLookup(s.Table, s.Where)

	case *Delete:
		optimizeExprs(s.Where)
		optimizeReturning(s.Returning)
		s.Lookup = chooseLookup(s.Table, s.Where)
	}
	return s
}

func optimizeAssignments(as []Assignment) {
	for i := range as {
		optimizeExprs(as[i].Value)
	}
}

func optimizeReturning(r *Returning) {
	if r != nil {
		optimizeExprs(r.Exprs...)
	}
}

// optimizeExprs optimizes the subqueries inside expressions. An expression is
// not itself rewritten, but a subquery in it is a whole plan of its own -- and
// a correlated one runs once per outer row, which makes it the plan whose
// access path matters most.
func optimizeExprs(exprs ...Expr) {
	for _, e := range exprs {
		subplans(e, func(n *Node) { *n = optimize(*n) })
	}
}

// optimize rewrites one node.
//
// Predicates are moved down before the inputs are visited and access paths
// are chosen on the way back up. The order matters: a condition pushed below a
// join becomes a Filter over one of its inputs, and that Filter has to exist
// by the time its input is asked whether an index can answer it.
func optimize(n Node) Node {
	n = pushDown(n)

	nodes, exprs := inputs(n)
	for _, in := range nodes {
		*in = optimize(*in)
	}
	optimizeExprs(exprs...)

	switch n := n.(type) {
	case *Filter:
		useIndex(n)
	case *Join:
		useHash(n)
	}
	return n
}

// pushDown moves each condition to the lowest place it can be evaluated.
//
// A condition that reads one table of a join does not need the join to have
// happened: applied first, it shrinks what the join has to consider, and it
// lands directly over the table, where an index can answer it. A condition in
// WHERE that relates the two sides of an inner join is the join's own
// condition written elsewhere -- which is what `FROM a, b WHERE a.x = b.y` is
// -- and moving it into the join is what lets that be a hash join rather than
// every pair of rows followed by a filter.
//
// Outer joins restrict this. A row that fails a condition is dropped when the
// condition is a filter, and kept with NULLs when it is the ON clause of the
// side being preserved, so a condition may only move where both readings
// agree: see joinRules.
func pushDown(n Node) Node {
	switch n := n.(type) {
	case *Filter:
		j, ok := n.Input.(*Join)
		if !ok {
			return n
		}
		rules := whereRules[j.Type]
		leftWidth := len(j.Left.Result())

		var keep, left, right, on []Expr
		for _, c := range conjuncts(n.Pred) {
			switch s := sideOf(c, leftWidth); {
			case s == leftSide && rules.left:
				left = append(left, c)
			case s == rightSide && rules.right:
				right = append(right, shift(c, leftWidth))
			case s == bothSides && rules.merge && movable(c):
				on = append(on, c)
			default:
				keep = append(keep, c)
			}
		}
		j.Left = filtered(j.Left, left)
		j.Right = filtered(j.Right, right)
		if len(on) > 0 {
			j.Pred = conjoin(append(conjuncts(j.Pred), on...))
			// A cross join with a condition is an inner join, and saying so
			// keeps the plan honest about what it does.
			j.Type = ast.InnerJoin
		}
		// The join is given its turn here as well as when the inputs are
		// visited, because with nothing kept there is no Filter left above it
		// and it is the join itself that is returned.
		return filtered(pushDown(j), keep)

	case *Join:
		rules := onRules[n.Type]
		leftWidth := len(n.Left.Result())

		var keep, left, right []Expr
		for _, c := range conjuncts(n.Pred) {
			switch s := sideOf(c, leftWidth); {
			case s == leftSide && rules.left:
				left = append(left, c)
			case s == rightSide && rules.right:
				right = append(right, shift(c, leftWidth))
			default:
				keep = append(keep, c)
			}
		}
		if len(left) == 0 && len(right) == 0 {
			return n
		}
		n.Left = filtered(n.Left, left)
		n.Right = filtered(n.Right, right)
		n.Pred = conjoin(keep)
		if n.Pred == nil && n.Type == ast.InnerJoin {
			// Nothing relates the two sides any more, so every pair joins.
			n.Type = ast.CrossJoin
		}
		return n
	}
	return n
}

// joinRules says where a condition may move for one kind of join.
type joinRules struct {
	// left and right allow a condition reading only that side to become a
	// filter on that input.
	left, right bool
	// merge allows a WHERE condition reading both sides to become part of the
	// join's own condition.
	merge bool
}

// whereRules are for a condition in a WHERE above the join. It discards every
// row it rejects, so it may move below the join on a side whose rows the join
// would not have invented: the side an outer join pads with NULLs is the one
// it must stay above, since a padded row can pass or fail it in a way no
// input row does.
var whereRules = map[ast.JoinType]joinRules{
	ast.InnerJoin: {left: true, right: true, merge: true},
	ast.CrossJoin: {left: true, right: true, merge: true},
	ast.LeftJoin:  {left: true},
	ast.RightJoin: {right: true},
	ast.FullJoin:  {},
}

// onRules are for a condition in the join's own ON clause. On the preserved
// side of an outer join it does not remove a row, it only stops the row
// finding a partner, so it cannot become a filter there. On the other side
// the two are the same thing: a row that can never match is as good as
// absent.
var onRules = map[ast.JoinType]joinRules{
	ast.InnerJoin: {left: true, right: true},
	ast.LeftJoin:  {right: true},
	ast.RightJoin: {left: true},
	ast.FullJoin:  {},
}

// movable reports whether a condition can be relocated at all, which rules
// out one holding a subquery; see mapColumns.
func movable(e Expr) bool {
	_, ok := mapColumns(e, func(c *Column) Expr { return c })
	return ok
}

// filtered wraps a node in a Filter for the given conditions, or returns it
// unchanged when there are none.
func filtered(n Node, preds []Expr) Node {
	if len(preds) == 0 {
		return n
	}
	return &Filter{Input: n, Pred: conjoin(preds)}
}

// useHash finds the equalities in a join's condition that relate one side to
// the other, and records them as the keys of a hash join.
//
// Each key pair is an expression over the left row and one over the right
// that the condition requires to be equal. With at least one, the executor
// can hash one side and look the other up, which makes the join linear in its
// inputs where trying every pair is their product.
//
// The condition itself is left whole. The keys are evaluated and hashed, and
// two different keys can share a hash; the condition is what decides whether
// a proposed pair really joins, exactly as it did before.
func useHash(j *Join) {
	leftWidth := len(j.Left.Result())
	for _, c := range conjuncts(j.Pred) {
		eq, ok := c.(*Binary)
		if !ok || eq.Op != ast.OpEq {
			continue
		}
		l, r := eq.L, eq.R
		if sideOf(l, leftWidth) == rightSide {
			l, r = r, l
		}
		if sideOf(l, leftWidth) != leftSide || sideOf(r, leftWidth) != rightSide {
			continue
		}
		j.LeftKeys = append(j.LeftKeys, l)
		j.RightKeys = append(j.RightKeys, shift(r, leftWidth))
	}
}

// useIndex turns a filtered table scan into an index scan when the predicate
// pins an index's columns to values.
//
// The Filter stays, with its predicate intact. Dropping the conjuncts the
// index answers would save a comparison per row found, and would make the plan
// wrong the moment the index is not there to answer them.
func useIndex(f *Filter) {
	scan, ok := f.Input.(*Scan)
	if !ok {
		return
	}
	if lookup := chooseLookup(scan.Table, f.Pred); lookup != nil {
		f.Input = &IndexScan{Table: scan.Table, Lookup: *lookup, Cols: scan.Cols}
	}
}

// chooseLookup picks the index that best answers a predicate over a table's
// row, or returns nil when none can.
//
// An index is usable when the predicate requires every one of its columns to
// equal something that is fixed for the whole scan. A unique key is preferred,
// since it finds at most one row, and then the key with the most columns,
// since each one narrows the result further. There are no statistics to
// consult, and at this scale the choice between two usable indexes matters far
// less than using one at all.
func chooseLookup(t *catalog.Table, pred Expr) *Lookup {
	if pred == nil {
		return nil
	}
	pinned := pinnedColumns(pred)
	if len(pinned) == 0 {
		return nil
	}

	usable := slices.DeleteFunc(t.Keys(), func(k catalog.Key) bool {
		return slices.ContainsFunc(k.Columns, func(ord int) bool {
			return pinned[ord] == nil
		})
	})
	if len(usable) == 0 {
		return nil
	}
	best := slices.MaxFunc(usable, func(a, b catalog.Key) int {
		if a.Unique != b.Unique {
			if a.Unique {
				return 1
			}
			return -1
		}
		return cmp.Compare(len(a.Columns), len(b.Columns))
	})

	lookup := &Lookup{Columns: best.Columns, Keys: make([]Expr, len(best.Columns))}
	for i, ord := range best.Columns {
		lookup.Keys[i] = pinned[ord]
	}
	return lookup
}

// pinnedColumns finds the columns a predicate requires to equal a fixed value,
// keyed by ordinal.
//
// Only the top-level conjunction is searched. `a = 1 AND b = 2` pins both
// columns, because a row must satisfy each side; `a = 1 OR b = 2` pins neither,
// because a row satisfying one side says nothing about the other.
func pinnedColumns(pred Expr) map[int]Expr {
	pinned := make(map[int]Expr)
	for _, e := range conjuncts(pred) {
		b, ok := e.(*Binary)
		if !ok || b.Op != ast.OpEq {
			continue
		}
		// The column must be bare. `a::text = '1'` compares what the cast
		// produces, and the index files what the column holds.
		col, key := b.L, b.R
		if _, ok := col.(*Column); !ok {
			col, key = b.R, b.L
		}
		c, ok := col.(*Column)
		if !ok || !fixedForScan(key) {
			continue
		}
		// The first equality on a column wins. A second one is still checked,
		// by the Filter that stays above the scan.
		if pinned[c.Ordinal] == nil {
			pinned[c.Ordinal] = key
		}
	}
	return pinned
}

// fixedForScan reports whether an expression has one value for the whole of a
// scan, so that it can be evaluated once and used as an index key.
//
// The list is deliberately short. A reference to an enclosing query's column
// qualifies, because a correlated subquery is run afresh for each outer row
// and the reference is fixed for each run. A function call does not, even one
// over constants: nothing here knows whether it gives the same answer twice.
func fixedForScan(e Expr) bool {
	switch e := e.(type) {
	case *Const, *Param, *OuterRef, *Now:
		return true
	case *Cast:
		return fixedForScan(e.X)
	default:
		return false
	}
}
