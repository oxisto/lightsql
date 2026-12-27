package plan

import (
	"github.com/oxisto/lightsql/internal/ast"
	"github.com/oxisto/lightsql/internal/types"
)

// inputs returns pointers to a node's child nodes, and the expressions it
// evaluates.
//
// The pointers are what let the optimizer replace a child where it stands. One
// function that knows the shape of every node serves both the optimizer and
// the printer, so a node added later is a compile-time-visible case here rather
// than a subtree one of them silently never visits.
func inputs(n Node) (nodes []*Node, exprs []Expr) {
	switch n := n.(type) {
	case *SingleRow, *Scan, *SystemScan:
	case *IndexScan:
		exprs = n.Lookup.Keys
	case *Filter:
		nodes, exprs = []*Node{&n.Input}, []Expr{n.Pred}
	case *Join:
		nodes, exprs = []*Node{&n.Left, &n.Right}, []Expr{n.Pred}
	case *SetOp:
		nodes = []*Node{&n.Left, &n.Right}
	case *Aggregate:
		nodes = []*Node{&n.Input}
		exprs = append(exprs, n.Keys...)
		for i := range n.Aggs {
			exprs = append(exprs, n.Aggs[i].Arg)
		}
	case *Distinct:
		nodes, exprs = []*Node{&n.Input}, n.On
	case *Project:
		nodes, exprs = []*Node{&n.Input}, n.Exprs
	case *Sort:
		nodes = []*Node{&n.Input}
		for i := range n.Keys {
			exprs = append(exprs, n.Keys[i].Expr)
		}
	case *Limit:
		nodes, exprs = []*Node{&n.Input}, []Expr{n.Count, n.Offset}
	}
	return nodes, exprs
}

// subplans calls fn with a pointer to every subquery plan inside an
// expression, however deeply it is nested. A nil expression has none.
func subplans(e Expr, fn func(*Node)) {
	switch e := e.(type) {
	case *Binary:
		subplans(e.L, fn)
		subplans(e.R, fn)
	case *Unary:
		subplans(e.X, fn)
	case *IsNull:
		subplans(e.X, fn)
	case *Cast:
		subplans(e.X, fn)
	case *ScalarSubquery:
		fn(&e.Input)
	case *ExistsSubquery:
		fn(&e.Input)
	case *InSubquery:
		subplans(e.X, fn)
		fn(&e.Input)
	case *InList:
		subplans(e.X, fn)
		for _, x := range e.List {
			subplans(x, fn)
		}
	case *FuncCall:
		for _, x := range e.Args {
			subplans(x, fn)
		}
	case *Coalesce:
		for _, x := range e.Args {
			subplans(x, fn)
		}
	case *Case:
		for _, w := range e.Whens {
			subplans(w.Cond, fn)
			subplans(w.Value, fn)
		}
		subplans(e.Else, fn)
	}
}

// mapColumns returns a copy of an expression with every column reference
// replaced by what fn returns for it.
//
// ok is false when the expression contains a subquery. A subquery reads the
// row around it through references of its own, buried in a plan of its own,
// and rewriting those is more than moving a predicate is worth; the caller
// leaves such an expression where it is.
//
// The copy is what keeps this safe: the original may be reachable from
// elsewhere in the plan, and it is never modified.
func mapColumns(e Expr, fn func(*Column) Expr) (out Expr, ok bool) {
	all := func(in []Expr) ([]Expr, bool) {
		cp := make([]Expr, len(in))
		for i, x := range in {
			if cp[i], ok = mapColumns(x, fn); !ok {
				return nil, false
			}
		}
		return cp, true
	}

	switch e := e.(type) {
	case nil:
		return nil, true
	case *Column:
		return fn(e), true
	case *Const, *Param, *OuterRef, *Now:
		return e, true
	case *Binary:
		l, lok := mapColumns(e.L, fn)
		r, rok := mapColumns(e.R, fn)
		return &Binary{Op: e.Op, L: l, R: r, Kind: e.Kind}, lok && rok
	case *Unary:
		x, ok := mapColumns(e.X, fn)
		return &Unary{Op: e.Op, X: x, Kind: e.Kind}, ok
	case *IsNull:
		x, ok := mapColumns(e.X, fn)
		return &IsNull{X: x, Negate: e.Negate}, ok
	case *Cast:
		x, ok := mapColumns(e.X, fn)
		return &Cast{X: x, Kind: e.Kind}, ok
	case *InList:
		x, xok := mapColumns(e.X, fn)
		list, lok := all(e.List)
		return &InList{X: x, List: list, Negate: e.Negate}, xok && lok
	case *FuncCall:
		args, ok := all(e.Args)
		return &FuncCall{Func: e.Func, Args: args, Kind: e.Kind}, ok
	case *Coalesce:
		args, ok := all(e.Args)
		return &Coalesce{Args: args, Kind: e.Kind}, ok
	case *Case:
		whens := make([]CaseWhen, len(e.Whens))
		for i, w := range e.Whens {
			cond, cok := mapColumns(w.Cond, fn)
			val, vok := mapColumns(w.Value, fn)
			if !cok || !vok {
				return nil, false
			}
			whens[i] = CaseWhen{Cond: cond, Value: val}
		}
		els, ok := mapColumns(e.Else, fn)
		return &Case{Whens: whens, Else: els, Kind: e.Kind}, ok
	default:
		return nil, false
	}
}

// side says which input of a join an expression reads.
type side uint8

const (
	// noSide is an expression that reads no column of the joined row.
	noSide side = iota
	leftSide
	rightSide
	// bothSides also stands for an expression that cannot be analysed, which
	// is treated the same way: it stays where it is.
	bothSides
)

// sideOf reports which side of a join an expression's columns come from,
// given the width of the left input.
func sideOf(e Expr, leftWidth int) side {
	var left, right bool
	_, ok := mapColumns(e, func(c *Column) Expr {
		if c.Ordinal < leftWidth {
			left = true
		} else {
			right = true
		}
		return c
	})
	switch {
	case !ok || left && right:
		return bothSides
	case left:
		return leftSide
	case right:
		return rightSide
	default:
		return noSide
	}
}

// shift returns a copy of an expression with every column ordinal moved down
// by n, which rebases an expression over a joined row onto the right input
// alone. The caller has established that it reads only that side.
func shift(e Expr, n int) Expr {
	out, _ := mapColumns(e, func(c *Column) Expr {
		return &Column{Ordinal: c.Ordinal - n, Kind: c.Kind, Name: c.Name}
	})
	return out
}

// conjuncts splits a predicate at its top-level ANDs. A nil predicate has
// none.
func conjuncts(e Expr) []Expr {
	if e == nil {
		return nil
	}
	if b, ok := e.(*Binary); ok && b.Op == ast.OpAnd {
		return append(conjuncts(b.L), conjuncts(b.R)...)
	}
	return []Expr{e}
}

// conjoin is the inverse of conjuncts: it ANDs predicates back together, and
// returns nil for none.
func conjoin(preds []Expr) Expr {
	var out Expr
	for _, p := range preds {
		if out == nil {
			out = p
			continue
		}
		out = &Binary{Op: ast.OpAnd, L: out, R: p, Kind: types.KindBool}
	}
	return out
}
