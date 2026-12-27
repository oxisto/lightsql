package plan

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
