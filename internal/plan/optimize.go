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

// optimize rewrites one node, after its inputs.
func optimize(n Node) Node {
	nodes, exprs := inputs(n)
	for _, in := range nodes {
		*in = optimize(*in)
	}
	optimizeExprs(exprs...)

	if f, ok := n.(*Filter); ok {
		useIndex(f)
	}
	return n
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
	var visit func(e Expr)
	visit = func(e Expr) {
		b, ok := e.(*Binary)
		if !ok {
			return
		}
		switch b.Op {
		case ast.OpAnd:
			visit(b.L)
			visit(b.R)
		case ast.OpEq:
			// The column must be bare. `a::text = '1'` compares what the cast
			// produces, and the index files what the column holds.
			col, key := b.L, b.R
			if _, ok := col.(*Column); !ok {
				col, key = b.R, b.L
			}
			c, ok := col.(*Column)
			if !ok || !fixedForScan(key) {
				return
			}
			// The first equality on a column wins. A second one is still
			// checked, by the Filter that stays above the scan.
			if pinned[c.Ordinal] == nil {
				pinned[c.Ordinal] = key
			}
		}
	}
	visit(pred)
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
