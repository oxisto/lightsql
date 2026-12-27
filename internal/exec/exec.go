package exec

import (
	"context"
	"errors"
	"math"
	"slices"

	"hash/maphash"

	"github.com/oxisto/lightsql/internal/ast"
	"github.com/oxisto/lightsql/internal/builtin"
	"github.com/oxisto/lightsql/internal/catalog"
	"github.com/oxisto/lightsql/internal/pgerr"
	"github.com/oxisto/lightsql/internal/plan"
	"github.com/oxisto/lightsql/internal/storage"
	"github.com/oxisto/lightsql/internal/types"
)

// Operator produces rows one at a time.
//
// The iterator shape is what lets a LIMIT stop the scan beneath it and keeps an
// intermediate result from being materialised in full. The alternative — every
// operator returning a complete slice — makes short-circuiting impossible and
// allocates a fresh copy of the data at each level.
type Operator interface {
	// Next returns the next row, or ok false at end of input. The returned row
	// is only valid until the following call.
	Next(ctx context.Context) (row Row, ok bool, err error)
	// Close releases resources. It is safe to call more than once.
	Close() error
}

// Build compiles a plan node into an operator tree.
//
// The transaction is threaded through rather than read from a global, because a
// scan must read through the snapshot of the statement that asked for it: two
// statements running concurrently on pooled connections legitimately see
// different data.
//
// The context is taken here, and not only in Next, because building is not
// purely structural: LIMIT and OFFSET are evaluated now, and a subquery in
// expression position builds an operator tree of its own.
func build(ctx context.Context, n plan.Node, ev env, args []types.Value) (Operator, error) {
	switch n := n.(type) {
	case *plan.Scan:
		// A statement in a transaction of its own reads the table as it goes.
		// In an explicit transaction the rows are taken now instead, because a
		// later statement could change them while this one is still being
		// read; see storage.Tx.SingleStatement.
		if ev.tx.SingleStatement() {
			return &tableScanOp{table: n.Table, cur: n.Table.Cursor(ev.tx)}, nil
		}
		return &scanOp{rows: n.Table.Rows(ev.tx)}, nil

	case *plan.IndexScan:
		versions, err := candidates(ctx, n.Table, &n.Lookup, ev, args)
		if err != nil {
			return nil, err
		}
		rows := make([][]types.Value, len(versions))
		for i, v := range versions {
			rows[i] = n.Table.Values(v)
		}
		return &scanOp{rows: rows}, nil

	case *plan.SystemScan:
		// The rows are computed now, at the start of the scan, rather than per
		// row. That gives the view the same stability an ordinary scan gets
		// from its snapshot: a statement reading it twice sees one answer,
		// even if a concurrent connection creates a table in between.
		return &scanOp{rows: n.View.Rows(n.Cat)}, nil

	case *plan.Filter:
		input, err := build(ctx, n.Input, ev, args)
		if err != nil {
			return nil, err
		}
		pred, err := compile(n.Pred, ev)
		if err != nil {
			return nil, err
		}
		return &filterOp{input: input, pred: pred, args: args}, nil

	case *plan.Join:
		left, err := build(ctx, n.Left, ev, args)
		if err != nil {
			return nil, err
		}
		right, err := build(ctx, n.Right, ev, args)
		if err != nil {
			return nil, err
		}
		op := &joinOp{
			left: left, right: right, args: args,
			leftWidth:  len(n.Left.Result()),
			rightWidth: len(n.Right.Result()),
			// Which side survives without a partner is the only thing that
			// separates the four outer flavours, so it is decided once here
			// rather than switched on per row.
			keepLeft:  n.Type == ast.LeftJoin || n.Type == ast.FullJoin,
			keepRight: n.Type == ast.RightJoin || n.Type == ast.FullJoin,
		}
		if n.Pred != nil {
			if op.pred, err = compile(n.Pred, ev); err != nil {
				return nil, err
			}
		}
		for i := range n.LeftKeys {
			l, err := compile(n.LeftKeys[i], ev)
			if err != nil {
				return nil, err
			}
			r, err := compile(n.RightKeys[i], ev)
			if err != nil {
				return nil, err
			}
			op.leftKeys, op.rightKeys = append(op.leftKeys, l), append(op.rightKeys, r)
		}
		return op, nil

	case *plan.Aggregate:
		input, err := build(ctx, n.Input, ev, args)
		if err != nil {
			return nil, err
		}
		op := &aggregateOp{input: input, args: args, calls: n.Aggs}
		// Resolved once, here, rather than per group. A name the binder
		// accepted must exist, so a miss is a bug in the plan; reporting it is
		// the only safe answer, because carrying on with some other aggregate
		// would return a confidently wrong number.
		for _, c := range n.Aggs {
			if c.Arg == nil {
				op.funcs = append(op.funcs, nil)
				continue
			}
			agg, ok := builtin.LookupAggregate(c.Func)
			if !ok {
				return nil, pgerr.Newf(pgerr.InternalError,
					"unknown aggregate %q in plan", c.Func)
			}
			op.funcs = append(op.funcs, agg)
		}
		for _, k := range n.Keys {
			eval, err := compile(k, ev)
			if err != nil {
				return nil, err
			}
			op.keys = append(op.keys, eval)
		}
		for _, c := range n.Aggs {
			if c.Arg == nil {
				op.argEvals = append(op.argEvals, nil)
				continue
			}
			eval, err := compile(c.Arg, ev)
			if err != nil {
				return nil, err
			}
			op.argEvals = append(op.argEvals, eval)
		}
		return op, nil

	case *plan.SetOp:
		left, err := build(ctx, n.Left, ev, args)
		if err != nil {
			return nil, err
		}
		right, err := build(ctx, n.Right, ev, args)
		if err != nil {
			_ = left.Close()
			return nil, err
		}
		return newSetOp(left, right, n), nil

	case *plan.Distinct:
		input, err := build(ctx, n.Input, ev, args)
		if err != nil {
			return nil, err
		}
		op := &distinctOp{
			input: input, args: args, width: n.Width,
			seen: builtin.NewKeySet(),
		}
		for _, e := range n.On {
			eval, err := compile(e, ev)
			if err != nil {
				return nil, err
			}
			op.on = append(op.on, eval)
		}
		return op, nil

	case *plan.SingleRow:
		return &singleRowOp{}, nil

	case *plan.Project:
		input, err := build(ctx, n.Input, ev, args)
		if err != nil {
			return nil, err
		}
		evals := make([]Eval, len(n.Exprs))
		for i, e := range n.Exprs {
			if evals[i], err = compile(e, ev); err != nil {
				return nil, err
			}
		}
		return &projectOp{input: input, evals: evals, args: args, out: make(Row, len(evals))}, nil

	case *plan.Sort:
		input, err := build(ctx, n.Input, ev, args)
		if err != nil {
			return nil, err
		}
		keys := make([]sortKey, len(n.Keys))
		for i, k := range n.Keys {
			eval, err := compile(k.Expr, ev)
			if err != nil {
				return nil, err
			}
			keys[i] = sortKey{eval: eval, desc: k.Desc, nullsFirst: k.NullsFirst}
		}
		return &sortOp{input: input, keys: keys, args: args}, nil

	case *plan.Limit:
		input, err := build(ctx, n.Input, ev, args)
		if err != nil {
			return nil, err
		}
		count, err := rowCount(ctx, n.Count, ev, args, math.MaxInt64)
		if err != nil {
			return nil, err
		}
		offset, err := rowCount(ctx, n.Offset, ev, args, 0)
		if err != nil {
			return nil, err
		}
		return &limitOp{input: input, remaining: count, offset: offset}, nil

	default:
		return nil, pgerr.Newf(pgerr.InternalError, "cannot execute plan node %T", n)
	}
}

// rowCount evaluates a LIMIT or OFFSET operand, which cannot reference a column
// and so is constant for the whole statement.
func rowCount(ctx context.Context, e plan.Expr, ev env, args []types.Value, def int64) (int64, error) {
	if e == nil {
		return def, nil
	}
	eval, err := compile(e, ev)
	if err != nil {
		return 0, err
	}
	v, err := eval(ctx, args, nil)
	if err != nil {
		return 0, err
	}
	if v.IsNull() {
		// PostgreSQL treats a NULL limit as no limit and a NULL offset as zero.
		return def, nil
	}
	if n := v.AsInt(); n >= 0 {
		return n, nil
	}
	return 0, pgerr.New(pgerr.InvalidTextForType, "LIMIT must not be negative")
}

// candidates returns the row versions a statement has to consider: those an
// index finds for the lookup, or every visible one when there is no lookup or
// the index it was planned around is gone.
//
// Either way the caller applies its whole predicate to what comes back. The
// index narrows the candidates and never decides the answer, which is what
// makes falling back to a scan correct rather than merely tolerable.
//
// The keys are evaluated here, once, with no row: the optimizer only builds a
// lookup from expressions that do not read the row being scanned.
func candidates(ctx context.Context, t *catalog.Table, lookup *plan.Lookup, ev env, args []types.Value) ([]*storage.Version, error) {
	if lookup == nil {
		return t.Scan(ev.tx), nil
	}
	key := make([]types.Value, len(lookup.Keys))
	for i, e := range lookup.Keys {
		eval, err := compile(e, ev)
		if err != nil {
			return nil, err
		}
		if key[i], err = eval(ctx, args, nil); err != nil {
			return nil, err
		}
	}
	if versions, ok := t.Lookup(ev.tx, lookup.Columns, key); ok {
		return versions, nil
	}
	return t.Scan(ev.tx), nil
}

// tableScanOp reads a table's rows through a cursor, judging visibility as it
// goes rather than collecting every visible row first.
//
// That is what lets a LIMIT above it stop the scan early in fact and not only
// in name, and it means a filter that keeps few rows never holds the many it
// rejects.
type tableScanOp struct {
	table *catalog.Table
	cur   *storage.Cursor
}

func (o *tableScanOp) Next(ctx context.Context) (Row, bool, error) {
	// Cancellation is checked per row rather than once per statement, so a long
	// scan actually stops when its context is cancelled.
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	v, ok := o.cur.Next()
	if !ok {
		return nil, false, nil
	}
	// Read through Values, so a row stored before an ADD COLUMN is seen at the
	// table's current width rather than short.
	return o.table.Values(v), true, nil
}

func (o *tableScanOp) Close() error { return nil }

// scanOp yields rows that were collected when the operator was built: a
// table's, in a transaction that may yet change them, or the few an index
// found, or a catalog view's.
type scanOp struct {
	rows [][]types.Value
	i    int
}

func (o *scanOp) Next(ctx context.Context) (Row, bool, error) {
	// Cancellation is checked per row rather than once per statement, so a long
	// scan actually stops when its context is cancelled.
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if o.i >= len(o.rows) {
		return nil, false, nil
	}
	row := o.rows[o.i]
	o.i++
	return row, true, nil
}

func (o *scanOp) Close() error { return nil }

// singleRowOp yields exactly one empty row, executing plan.SingleRow.
//
// The receiver must be a pointer: with a value receiver the assignment to done
// would be made on a copy, the operator would yield rows forever, and a query
// such as SELECT 1 would never terminate.
type singleRowOp struct{ done bool }

func (o *singleRowOp) Next(ctx context.Context) (Row, bool, error) {
	if o.done {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	o.done = true
	return Row{}, true, nil
}

func (o *singleRowOp) Close() error { return nil }

// SliceOp yields rows that have already been computed, which is how a RETURNING
// clause is served: the statement has to finish modifying the table before its
// output can be read, so those rows are materialised rather than streamed.
type SliceOp struct {
	rows []Row
	i    int
}

// NewSliceOp returns an operator over an existing slice of rows.
func NewSliceOp(rows []Row) *SliceOp { return &SliceOp{rows: rows} }

func (o *SliceOp) Next(ctx context.Context) (Row, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if o.i >= len(o.rows) {
		return nil, false, nil
	}
	row := o.rows[o.i]
	o.i++
	return row, true, nil
}

func (o *SliceOp) Close() error { return nil }

// filterOp drops rows whose predicate is not true. A predicate that evaluates to
// unknown drops the row just as false does; that is SQL's rule and the reason
// comparisons return three-valued results.
type filterOp struct {
	input Operator
	pred  Eval
	args  []types.Value
}

func (o *filterOp) Next(ctx context.Context) (Row, bool, error) {
	for {
		row, ok, err := o.input.Next(ctx)
		if err != nil || !ok {
			return nil, false, err
		}
		v, err := o.pred(ctx, o.args, row)
		if err != nil {
			return nil, false, err
		}
		if v.Truth().IsTrue() {
			return row, true, nil
		}
	}
}

func (o *filterOp) Close() error { return o.input.Close() }

// projectOp evaluates the select list over each input row.
type projectOp struct {
	input Operator
	evals []Eval
	args  []types.Value
	// out is reused across rows; the contract is that a row is only valid until
	// the next call to Next, and the driver copies before returning.
	out Row
}

func (o *projectOp) Next(ctx context.Context) (Row, bool, error) {
	row, ok, err := o.input.Next(ctx)
	if err != nil || !ok {
		return nil, false, err
	}
	for i, eval := range o.evals {
		if o.out[i], err = eval(ctx, o.args, row); err != nil {
			return nil, false, err
		}
	}
	return o.out, true, nil
}

func (o *projectOp) Close() error { return o.input.Close() }

// sortKey is one compiled ORDER BY term.
type sortKey struct {
	eval       Eval
	desc       bool
	nullsFirst bool
}

// sortOp orders its input.
//
// Sorting cannot stream: the last row read may belong first, so the whole input
// is drained before anything is emitted. That makes this the one operator whose
// memory is proportional to the result, which is acceptable at the scale
// lightsql targets and is why the ordering rules live here rather than being
// pushed into the scan.
type sortOp struct {
	input  Operator
	keys   []sortKey
	args   []types.Value
	rows   []Row
	i      int
	sorted bool
}

func (o *sortOp) Next(ctx context.Context) (Row, bool, error) {
	if !o.sorted {
		if err := o.drainAndSort(ctx); err != nil {
			return nil, false, err
		}
	}
	if o.i >= len(o.rows) {
		return nil, false, nil
	}
	row := o.rows[o.i]
	o.i++
	return row, true, nil
}

func (o *sortOp) drainAndSort(ctx context.Context) error {
	// Sort keys are computed once per row here rather than inside the
	// comparison, which would recompute them O(n log n) times.
	type entry struct {
		row  Row
		keys []types.Value
	}
	var entries []entry

	for {
		row, ok, err := o.input.Next(ctx)
		if err != nil {
			return err
		}
		if !ok {
			break
		}

		keys := make([]types.Value, len(o.keys))
		for i, k := range o.keys {
			if keys[i], err = k.eval(ctx, o.args, row); err != nil {
				return err
			}
		}
		// The operator contract says a row is only valid until the next Next,
		// so any operator that accumulates rows must copy them. Sorting is the
		// first place that matters.
		owned := make(Row, len(row))
		copy(owned, row)
		entries = append(entries, entry{row: owned, keys: keys})
	}

	// The comparison cannot fail, because every key was already evaluated above.
	// That is the reason for precomputing them beyond the wasted work: a sort
	// comparator has nowhere to report an error to.
	//
	// A stable sort makes the result deterministic for rows that tie on every
	// key. SQL does not require that, but a test asserting on output should not
	// depend on which of two equal rows came back first.
	slices.SortStableFunc(entries, func(a, b entry) int {
		for i, k := range o.keys {
			if c := compareSortKey(a.keys[i], b.keys[i], k.desc, k.nullsFirst); c != 0 {
				return c
			}
		}
		return 0
	})

	o.rows = make([]Row, len(entries))
	for i, e := range entries {
		o.rows[i] = e.row
	}
	o.sorted = true
	return nil
}

// compareSortKey orders two key values under one ORDER BY term.
//
// NULL placement is deliberately independent of direction: DESC reverses the
// ordering of the values, but where NULLs land is decided by nullsFirst, which
// the binder already resolved from the term's direction and any explicit NULLS
// FIRST/LAST. Folding the two together is how DESC NULLS LAST ends up putting
// NULLs first.
func compareSortKey(a, b types.Value, desc, nullsFirst bool) int {
	aNull, bNull := a.IsNull(), b.IsNull()
	switch {
	case aNull && bNull:
		return 0
	case aNull:
		if nullsFirst {
			return -1
		}
		return 1
	case bNull:
		if nullsFirst {
			return 1
		}
		return -1
	}

	c := types.Compare(a, b)
	if desc {
		return -c
	}
	return c
}

func (o *sortOp) Close() error { return o.input.Close() }

// limitOp applies OFFSET and LIMIT.
type limitOp struct {
	input     Operator
	remaining int64
	offset    int64
}

func (o *limitOp) Next(ctx context.Context) (Row, bool, error) {
	for o.offset > 0 {
		_, ok, err := o.input.Next(ctx)
		if err != nil || !ok {
			return nil, false, err
		}
		o.offset--
	}
	if o.remaining <= 0 {
		return nil, false, nil
	}
	row, ok, err := o.input.Next(ctx)
	if err != nil || !ok {
		return nil, false, err
	}
	o.remaining--
	return row, true, nil
}

func (o *limitOp) Close() error { return o.input.Close() }

// Result is what a data-modifying statement produced: a count, and the rows a
// RETURNING clause asked for.
type Result struct {
	Affected int64
	// Rows is nil unless the statement had a RETURNING clause.
	Rows []Row
}

// compiledCheck is a CHECK constraint ready to evaluate against a row.
type compiledCheck struct {
	name string
	pred Eval
}

func compileChecks(checks []plan.Check, ev env) ([]compiledCheck, error) {
	if len(checks) == 0 {
		return nil, nil
	}
	out := make([]compiledCheck, len(checks))
	for i, c := range checks {
		pred, err := compile(c.Pred, ev)
		if err != nil {
			return nil, err
		}
		out[i] = compiledCheck{name: c.Name, pred: pred}
	}
	return out, nil
}

// runChecks evaluates every CHECK against a row.
//
// A check is satisfied when its predicate is true *or* unknown, and violated
// only by false. That is deliberately the opposite of a WHERE clause, which
// keeps only true — and it is why `CHECK (n >= 0)` does not reject a row whose
// n is NULL. Reusing the filter rule here would silently make every CHECK an
// implicit NOT NULL.
func runChecks(ctx context.Context, checks []compiledCheck, args []types.Value, row Row, table string) error {
	for _, c := range checks {
		v, err := c.pred(ctx, args, row)
		if err != nil {
			return err
		}
		if v.Truth() == types.False {
			return pgerr.Newf(pgerr.CheckViolation,
				"new row for relation %q violates check constraint %q", table, c.name)
		}
	}
	return nil
}

// returningEval compiles a RETURNING list once, ahead of the row loop.
type returningEval struct {
	evals []Eval
}

func compileReturning(r *plan.Returning, ev env) (*returningEval, error) {
	if r == nil {
		return nil, nil
	}
	evals := make([]Eval, len(r.Exprs))
	for i, e := range r.Exprs {
		var err error
		if evals[i], err = compile(e, ev); err != nil {
			return nil, err
		}
	}
	return &returningEval{evals: evals}, nil
}

// row evaluates the RETURNING list against one affected row. A fresh slice is
// allocated per row because, unlike an operator's output, these are accumulated
// rather than consumed immediately.
func (r *returningEval) row(ctx context.Context, args []types.Value, in Row) (Row, error) {
	out := make(Row, len(r.evals))
	for i, eval := range r.evals {
		var err error
		if out[i], err = eval(ctx, args, in); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ExecUpdate applies an UPDATE.
func ExecUpdate(ctx context.Context, tx *storage.Tx, up *plan.Update, args []types.Value) (Result, error) {
	ev := env{tx: tx}
	pred, err := compilePredicate(up.Where, ev)
	if err != nil {
		return Result{}, err
	}
	ret, err := compileReturning(up.Returning, ev)
	if err != nil {
		return Result{}, err
	}
	checks, err := compileChecks(up.Checks, ev)
	if err != nil {
		return Result{}, err
	}
	assign := make([]Eval, len(up.Assignments))
	for i, a := range up.Assignments {
		if assign[i], err = compile(a.Value, ev); err != nil {
			return Result{}, err
		}
	}

	var res Result
	wrote := written{}
	versions, err := candidates(ctx, up.Table, up.Lookup, ev, args)
	if err != nil {
		return Result{}, err
	}
	for _, v := range versions {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		// Read through Values, so a row stored before an ADD COLUMN is seen at
		// the table's current width rather than short.
		cur := up.Table.Values(v)
		match, err := pred(ctx, args, cur)
		if err != nil {
			return Result{}, err
		}
		if !match {
			continue
		}

		// The replacement is a fresh slice, and every assignment evaluates
		// against the original row: that is what makes `SET a = b, b = a` a
		// swap rather than two copies of b.
		next := make([]types.Value, len(cur))
		copy(next, cur)
		for i, a := range up.Assignments {
			val, err := assign[i](ctx, args, cur)
			if err != nil {
				return Result{}, err
			}
			next[a.Ordinal] = val
		}

		if err := runChecks(ctx, checks, args, next, up.Table.Name); err != nil {
			return Result{}, err
		}
		// A key the children point at is changing, so they have to be dealt
		// with before the parent row moves out from under them.
		if err := applyRefActions(ev, up.Table, cur, next, onUpdate, wrote, cascaded{}); err != nil {
			return Result{}, err
		}
		nv, err := up.Table.Update(ev.tx, v, next)
		if err != nil {
			return Result{}, err
		}
		wrote.add(up.Table, nv)

		res.Affected++
		if ret != nil {
			// RETURNING on an UPDATE reports the new values.
			out, err := ret.row(ctx, args, next)
			if err != nil {
				return Result{}, err
			}
			res.Rows = append(res.Rows, out)
		}
	}

	// Uniqueness is checked once the statement has finished writing, so a row
	// keeping its own value does not conflict with itself.
	if err := wrote.check(ev, up.Table); err != nil {
		return Result{}, err
	}
	return res, nil
}

// ExecDelete applies a DELETE.
func ExecDelete(ctx context.Context, tx *storage.Tx, del *plan.Delete, args []types.Value) (Result, error) {
	ev := env{tx: tx}
	pred, err := compilePredicate(del.Where, ev)
	if err != nil {
		return Result{}, err
	}
	ret, err := compileReturning(del.Returning, ev)
	if err != nil {
		return Result{}, err
	}

	var res Result
	wrote := written{}
	versions, err := candidates(ctx, del.Table, del.Lookup, ev, args)
	if err != nil {
		return Result{}, err
	}
	for _, v := range versions {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		cur := del.Table.Values(v)
		match, err := pred(ctx, args, cur)
		if err != nil {
			return Result{}, err
		}
		if !match {
			continue
		}
		if ret != nil {
			// RETURNING on a DELETE reports the row as it was before removal.
			out, err := ret.row(ctx, args, cur)
			if err != nil {
				return Result{}, err
			}
			res.Rows = append(res.Rows, out)
		}
		if err := applyRefActions(ev, del.Table, cur, nil, onDelete, wrote, cascaded{}); err != nil {
			return Result{}, err
		}
		if err := del.Table.Delete(ev.tx, v); err != nil {
			return Result{}, err
		}
		res.Affected++
	}

	// A DELETE had no statement-end check at all, so a cascade could leave a
	// child in a state nothing revalidated.
	if err := wrote.check(ev, del.Table); err != nil {
		return Result{}, err
	}
	return res, nil
}

// written collects the row versions a statement created, per table.
//
// Constraints cannot be checked as each row is written: a set of changes is
// only consistent once all of it has been applied. So every version is noted
// here -- the statement's own and those its referential actions wrote in other
// tables -- and each table is asked to verify its share once the statement has
// finished. Knowing exactly which rows were written is what lets that check
// cost a lookup per row rather than a pass over the table.
type written map[*catalog.Table][]*storage.Version

func (w written) add(t *catalog.Table, v *storage.Version) { w[t] = append(w[t], v) }

// check verifies every table the statement wrote to, its target first so that
// when two tables are in violation the error names the one the statement was
// about.
func (w written) check(ev env, target *catalog.Table) error {
	if err := target.CheckWritten(ev.tx, w[target]); err != nil {
		return err
	}
	for t, versions := range w {
		if t == target {
			continue
		}
		if err := t.CheckWritten(ev.tx, versions); err != nil {
			return err
		}
	}
	return nil
}

// refEvent distinguishes which of a foreign key's two actions applies.
type refEvent int

const (
	onDelete refEvent = iota
	onUpdate
)

// applyRefActions deals with the rows referencing a parent row that is about to
// be deleted or have its key changed.
//
// next is the replacement row for an update, or nil for a delete. An update
// whose key columns are unchanged is not a referential event at all, which is
// why the comparison happens here rather than at the call site: `UPDATE parent
// SET name = ...` must not cascade.
// cascaded records the row versions a statement has already acted on, so that a
// cycle in the foreign key graph -- a table referencing itself, or two tables
// referencing each other -- terminates instead of recurring forever.
type cascaded map[*storage.Version]bool

func applyRefActions(ev env, parent *catalog.Table, old, next []types.Value,
	event refEvent, wrote written, seen cascaded) error {

	if !parent.IsReferenced() {
		return nil
	}

	for _, group := range parent.ChildrenOf(ev.tx, old) {
		fk := group.Ref.FK
		action := fk.OnDelete
		if event == onUpdate {
			action = fk.OnUpdate
			// Only a change to the referenced columns matters.
			if next != nil && matchesParentKey(old, next, fk.ParentCols) {
				continue
			}
		}

		for _, child := range group.Rows {
			if seen[child] {
				continue
			}
			seen[child] = true
			if err := applyRefAction(ev, group.Ref.Child, fk, child, next, action, wrote, seen); err != nil {
				return err
			}
		}
	}
	return nil
}

func matchesParentKey(old, next []types.Value, cols []int) bool {
	for _, ord := range cols {
		if !types.Equal(old[ord], next[ord]) {
			return false
		}
	}
	return true
}

func applyRefAction(ev env, childTable *catalog.Table, fk *catalog.ForeignKey,
	child *storage.Version, next []types.Value, action catalog.RefAction,
	wrote written, seen cascaded) error {

	switch action {
	case catalog.Cascade:
		cur := childTable.Values(child)
		if next == nil {
			// The child is going, so whatever references the child has to be
			// dealt with first. Without this the grandchildren simply stayed,
			// pointing at a row that no longer existed -- referential integrity
			// broken by the machinery that enforces it, and silently, since
			// nothing revisits them.
			if err := applyRefActions(ev, childTable, cur, nil, onDelete, wrote, seen); err != nil {
				return err
			}
			return childTable.Delete(ev.tx, child)
		}
		// The parent's key moved, so the child follows it.
		updated := make([]types.Value, len(cur))
		copy(updated, cur)
		for i, ord := range fk.Columns {
			updated[ord] = next[fk.ParentCols[i]]
		}
		nv, err := childTable.Update(ev.tx, child, updated)
		if err != nil {
			return err
		}
		wrote.add(childTable, nv)
		// The child's own key may have been what moved, so anything referencing
		// the child follows in turn.
		return applyRefActions(ev, childTable, cur, updated, onUpdate, wrote, seen)

	case catalog.SetNull, catalog.SetDefault:
		cur := childTable.Values(child)
		updated := make([]types.Value, len(cur))
		copy(updated, cur)
		for _, ord := range fk.Columns {
			v, err := refReplacement(childTable, ord, action)
			if err != nil {
				return err
			}
			updated[ord] = v
		}
		// The action writes to the child, so the child's own constraints have
		// to be verified once the statement finishes. Without that SET DEFAULT
		// can leave a row pointing at no parent -- the foreign-key machinery
		// breaking a foreign key.
		nv, err := childTable.Update(ev.tx, child, updated)
		if err != nil {
			return err
		}
		wrote.add(childTable, nv)
		return nil

	default: // NoAction, Restrict
		return pgerr.Newf(pgerr.ForeignKeyViolation,
			"update or delete on table %q violates foreign key constraint %q on table %q",
			fk.Parent.Name, fk.Name, childTable.Name).
			WithDetail("Key is still referenced from table %q.", childTable.Name)
	}
}

// refReplacement produces the value SET NULL or SET DEFAULT puts in a
// referencing column.
func refReplacement(t *catalog.Table, ordinal int, action catalog.RefAction) (types.Value, error) {
	if action == catalog.SetNull {
		return types.Null(), nil
	}
	// SET DEFAULT without a DEFAULT on the column means NULL, which then has to
	// satisfy NOT NULL like any other value rather than being waved through.
	col := t.Columns[ordinal]
	if col.Default == nil {
		return types.Null(), nil
	}
	return t.EvalDefault(ordinal)
}

// compilePredicate turns an optional WHERE into a row test. A missing clause
// matches every row, and a clause evaluating to unknown matches none — the same
// rule a Filter operator applies.
func compilePredicate(e plan.Expr, ev env) (func(ctx context.Context, args []types.Value, row Row) (bool, error), error) {
	if e == nil {
		return func(context.Context, []types.Value, Row) (bool, error) { return true, nil }, nil
	}
	eval, err := compile(e, ev)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, args []types.Value, row Row) (bool, error) {
		v, err := eval(ctx, args, row)
		if err != nil {
			return false, err
		}
		return v.Truth().IsTrue(), nil
	}, nil
}

// ExecInsert runs an INSERT.
func ExecInsert(ctx context.Context, tx *storage.Tx, ins *plan.Insert, args []types.Value) (Result, error) {
	ev := env{tx: tx}
	width := len(ins.Table.Columns)
	ret, err := compileReturning(ins.Returning, ev)
	if err != nil {
		return Result{}, err
	}
	checks, err := compileChecks(ins.Checks, ev)
	if err != nil {
		return Result{}, err
	}
	defaults := make(map[int]Eval, len(ins.Defaults))
	for ord, e := range ins.Defaults {
		if defaults[ord], err = compile(e, ev); err != nil {
			return Result{}, err
		}
	}

	conflict, err := compileConflict(ins, ev)
	if err != nil {
		return Result{}, err
	}

	var res Result
	wrote := written{}

	// store completes and writes one row from the values for the target
	// columns. Both spellings of INSERT go through it, so a serial, a default,
	// a CHECK and a RETURNING clause cannot come to mean different things
	// depending on whether the rows came from VALUES or from a SELECT.
	store := func(vals Row) error {
		// Columns the statement did not name start as NULL, then serials are
		// filled from their sequence.
		row := make(Row, width)
		for i := range row {
			row[i] = types.Null()
		}
		for i, v := range vals {
			row[ins.Targets[i]] = v
		}
		for _, ord := range ins.Serials {
			row[ord] = types.Int(ins.Table.NextSerial(ord))
		}
		// A DEFAULT is evaluated once per row rather than hoisted out of the
		// loop. Every default is a constant expression today, so this makes no
		// difference yet — but a sequence-backed default such as nextval must
		// yield a distinct value per row, and hoisting would quietly give a
		// multi-row INSERT the same one throughout.
		for ord, eval := range defaults {
			v, err := eval(ctx, args, nil)
			if err != nil {
				return err
			}
			row[ord] = v
		}

		// ON CONFLICT is resolved before the row is written, not after a
		// violation is raised: the constraint check runs at the end of the
		// statement, by which point the row is written and there is nothing
		// left to do about a collision but fail.
		if conflict != nil {
			if existing := conflict.find(ev, ins.Table, row); existing != nil {
				return conflict.resolve(ctx, ev, ins.Table, existing, row, args, checks, ret, &res, wrote)
			}
		}

		if err := runChecks(ctx, checks, args, row, ins.Table.Name); err != nil {
			return err
		}
		v, err := ins.Table.Insert(ev.tx, row)
		if err != nil {
			return err
		}
		wrote.add(ins.Table, v)
		res.Affected++

		// RETURNING is evaluated after the row is complete, so a generated
		// serial is visible to it.
		if ret != nil {
			out, err := ret.row(ctx, args, row)
			if err != nil {
				return err
			}
			res.Rows = append(res.Rows, out)
		}
		return nil
	}

	if ins.Source != nil {
		updates := ins.OnConflict != nil && !ins.OnConflict.DoNothing
		if err := insertFrom(ctx, ins.Source, ev, args, updates, store); err != nil {
			return res, err
		}
	}

	vals := make(Row, len(ins.Targets))
	for _, exprs := range ins.Rows {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		for i, e := range exprs {
			eval, err := compile(e, ev)
			if err != nil {
				return res, err
			}
			if vals[i], err = eval(ctx, args, nil); err != nil {
				return res, err
			}
		}
		if err := store(vals); err != nil {
			return res, err
		}
	}

	// Checked once the statement has written every row, so a multi-row INSERT
	// is validated against its own rows as well as the existing ones.
	if err := wrote.check(ev, ins.Table); err != nil {
		return res, err
	}
	return res, nil
}

// insertFrom drives an INSERT ... SELECT, handing each source row to store.
//
// The rows are consumed as they are produced rather than collected first, so a
// large SELECT does not have to be materialised. That is safe even when the
// source reads the table being written: a scan does not visit rows linked in
// after it started, so the statement cannot chase the rows it is itself
// appending.
//
// Appending is the only thing a plain INSERT does to the table. ON CONFLICT DO
// UPDATE also replaces rows, and one replaced before the source reached it
// would be missed, so for that the source is read to the end first.
func insertFrom(ctx context.Context, src plan.Node, ev env, args []types.Value, updates bool, store func(Row) error) (err error) {
	op, err := build(ctx, src, ev, args)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, op.Close()) }()

	var held []Row
	for {
		row, ok, err := op.Next(ctx)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if updates {
			// A row is only valid until the next one is asked for.
			held = append(held, slices.Clone(row))
			continue
		}
		if err := store(row); err != nil {
			return err
		}
	}
	for _, row := range held {
		if err := store(row); err != nil {
			return err
		}
	}
	return nil
}

// ExecAddColumn runs ALTER TABLE ... ADD COLUMN.
func ExecAddColumn(cat *catalog.Catalog, ac *plan.AddColumn) error {
	return cat.AddColumn(ac.Table, &ac.Column, ac.Missing, ac.Check, ac.ForeignKey, ac.IfNotExists)
}

// ExecRenameTable runs ALTER TABLE ... RENAME TO.
func ExecRenameTable(cat *catalog.Catalog, rt *plan.RenameTable) error {
	return cat.RenameTable(rt.Schema, rt.From, rt.To)
}

// ExecSetNotNull runs ALTER TABLE ... ALTER COLUMN ... SET or DROP NOT NULL.
//
// It takes the transaction because adding the constraint is checked against the
// rows already stored, and which rows those are is a question only a snapshot
// can answer.
func ExecSetNotNull(cat *catalog.Catalog, tx *storage.Tx, sn *plan.SetNotNull) error {
	return cat.SetNotNull(tx, sn.Schema, sn.Table, sn.Column, sn.NotNull)
}

// ExecRenameColumn runs ALTER TABLE ... RENAME COLUMN.
func ExecRenameColumn(cat *catalog.Catalog, rc *plan.RenameColumn) error {
	return cat.RenameColumn(rc.Schema, rc.Table, rc.From, rc.To)
}

// ExecCreateIndex runs a CREATE INDEX.
//
// It takes the transaction because a unique index is checked against the rows
// already stored, and which rows those are is a question only a snapshot can
// answer.
func ExecCreateIndex(cat *catalog.Catalog, tx *storage.Tx, ci *plan.CreateIndex) error {
	_, err := cat.CreateIndex(tx, ci.Table.Schema, ci.Table.Name, ci.Index, ci.IfNotExists)
	return err
}

// ExecDropIndex runs a DROP INDEX.
func ExecDropIndex(cat *catalog.Catalog, di *plan.DropIndex) error {
	for _, n := range di.Names {
		if err := cat.DropIndex(di.Schema, n, di.IfExists); err != nil {
			return err
		}
	}
	return nil
}

// ExecDropTable runs a DROP TABLE.
func ExecDropTable(cat *catalog.Catalog, dt *plan.DropTable) error {
	return cat.DropTable(dt.Names, dt.IfExists)
}

// ExecCreateTable runs a CREATE TABLE.
func ExecCreateTable(cat *catalog.Catalog, ct *plan.CreateTable) error {
	_, err := cat.CreateTable(ct.Table, ct.IfNotExists)
	return err
}

// joinOp joins two inputs.
//
// The left side streams; the right side is read once into memory. An operator
// cannot be rewound, so the right side has to be materialised somewhere, and
// doing it here keeps the cost to one copy of one relation rather than one per
// level of the plan.
//
// When the optimizer found equalities relating the two sides, the right rows
// are also filed in a hash table by their key, and each left row is tried
// only against the right rows filed under its own. Otherwise -- a cross join,
// or a condition that is not an equality -- every left row is tried against
// every right row. The two are one loop over a different list of candidates,
// and everything after the choice of candidates is shared: the condition is
// evaluated for each pair either way, so the hash decides how much work is
// done and never which rows join.
//
// It is always the right side that is hashed, rather than the smaller one.
// There are no row counts to choose by, and probing with the left side keeps
// the output in the order the nested loop gives it: left order, then right
// order within one left row.
//
// All five flavours share the loop. An outer join differs only in whether an
// unmatched row is emitted padded with NULLs, which is two booleans decided
// at build time.
type joinOp struct {
	left, right Operator
	pred        Eval
	args        []types.Value

	leftWidth, rightWidth int
	keepLeft, keepRight   bool

	// leftKeys and rightKeys are the hash join keys, pair by pair, or empty
	// for a nested loop. A left key reads a left row and a right key a right
	// row.
	leftKeys, rightKeys []Eval
	// buckets maps a key's hash to the positions in rightRows that carry it.
	// Positions rather than rows, because matched is indexed the same way.
	buckets map[uint64][]int
	seed    maphash.Seed
	// all lists every position in rightRows, which is what a nested loop
	// tries for each left row.
	all []int
	// cand is what the current left row is tried against: all, or one bucket.
	cand []int

	// rightRows is the materialised right side, filled on the first Next.
	rightRows []Row
	built     bool
	// matched marks, per right row, whether it ever found a partner. Only a
	// RIGHT or FULL join needs it, but tracking it unconditionally costs one
	// bool per row and removes a branch from the inner loop.
	matched []bool

	cur      Row  // current left row
	haveCur  bool // whether cur holds a row
	curFound bool // whether cur has matched anything yet
	j        int  // position in cand for the current left row

	// drain is the index into rightRows once the left side is exhausted and
	// unmatched right rows are being emitted.
	drain    int
	draining bool

	out Row
}

func (o *joinOp) build(ctx context.Context) error {
	for {
		row, ok, err := o.right.Next(ctx)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		// Next promises its row only until the following call, so a row that
		// outlives that has to be copied.
		cp := make(Row, len(row))
		copy(cp, row)
		o.rightRows = append(o.rightRows, cp)
	}
	o.matched = make([]bool, len(o.rightRows))
	o.built = true

	if len(o.rightKeys) == 0 {
		o.all = make([]int, len(o.rightRows))
		for i := range o.all {
			o.all[i] = i
		}
		return nil
	}

	o.seed = maphash.MakeSeed()
	o.buckets = make(map[uint64][]int, len(o.rightRows))
	for i, row := range o.rightRows {
		sum, ok, err := o.hashKey(ctx, o.rightKeys, row)
		if err != nil {
			return err
		}
		// A row with a NULL key is filed nowhere: NULL equals nothing, so no
		// left row can ever join it. It stays in rightRows, because a RIGHT
		// or FULL join still owes it an unmatched row.
		if ok {
			o.buckets[sum] = append(o.buckets[sum], i)
		}
	}
	return nil
}

// hashKey evaluates a row's join key and hashes it, or reports ok false when
// any part of the key is NULL.
//
// Value.Hash is built so that values Compare finds equal hash alike, across
// the numeric kinds too. That is the property this depends on: an integer
// key on one side has to land in the same bucket as an equal decimal on the
// other.
func (o *joinOp) hashKey(ctx context.Context, keys []Eval, row Row) (sum uint64, ok bool, err error) {
	var h maphash.Hash
	h.SetSeed(o.seed)
	for _, k := range keys {
		v, err := k(ctx, o.args, row)
		if err != nil {
			return 0, false, err
		}
		if v.IsNull() {
			return 0, false, nil
		}
		v.Hash(&h)
	}
	return h.Sum64(), true, nil
}

// candidates returns the positions of the right rows a left row could join.
func (o *joinOp) candidates(ctx context.Context, left Row) ([]int, error) {
	if len(o.leftKeys) == 0 {
		return o.all, nil
	}
	sum, ok, err := o.hashKey(ctx, o.leftKeys, left)
	if err != nil || !ok {
		return nil, err
	}
	return o.buckets[sum], nil
}

func (o *joinOp) Next(ctx context.Context) (Row, bool, error) {
	if !o.built {
		if err := o.build(ctx); err != nil {
			return nil, false, err
		}
	}
	if o.out == nil {
		o.out = make(Row, o.leftWidth+o.rightWidth)
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}

		if o.draining {
			for o.drain < len(o.rightRows) {
				i := o.drain
				o.drain++
				if !o.matched[i] {
					return o.emit(nil, o.rightRows[i]), true, nil
				}
			}
			return nil, false, nil
		}

		if !o.haveCur {
			row, ok, err := o.left.Next(ctx)
			if err != nil {
				return nil, false, err
			}
			if !ok {
				// The left side is done. A RIGHT or FULL join still owes the
				// right rows that never matched.
				o.draining = o.keepRight
				if !o.draining {
					return nil, false, nil
				}
				continue
			}
			o.cur = row
			o.haveCur, o.curFound, o.j = true, false, 0
			if o.cand, err = o.candidates(ctx, row); err != nil {
				return nil, false, err
			}
		}

		if o.j < len(o.cand) {
			i := o.cand[o.j]
			o.j++
			ok, err := o.match(ctx, o.cur, o.rightRows[i])
			if err != nil {
				return nil, false, err
			}
			if ok {
				o.curFound = true
				o.matched[i] = true
				// match already built the joined row to evaluate the
				// predicate against, and a matched pair fills it completely,
				// so there is nothing left for emit to do.
				return o.out, true, nil
			}
			continue
		}

		// The current left row is exhausted against the right side.
		o.haveCur = false
		if o.keepLeft && !o.curFound {
			return o.emit(o.cur, nil), true, nil
		}
	}
}

// match builds the joined row and evaluates the join condition over it.
//
// The row is built whether or not there is a condition, so that a caller which
// gets true can return o.out as it stands. A CROSS JOIN has no condition, so
// every pair matches. Only true joins the rows: false and unknown are both
// rejected, which is the same rule a WHERE clause follows.
func (o *joinOp) match(ctx context.Context, l, r Row) (bool, error) {
	copy(o.out, l)
	copy(o.out[o.leftWidth:], r)
	if o.pred == nil {
		return true, nil
	}
	v, err := o.pred(ctx, o.args, o.out)
	if err != nil {
		return false, err
	}
	return v.Truth() == types.True, nil
}

// emit builds an output row for an unmatched left or right row. The absent
// side is padded with NULLs, which is what makes an outer join's missing half
// readable as SQL NULL rather than as a zero value. A matched pair does not
// come through here, since match has already built that row.
func (o *joinOp) emit(l, r Row) Row {
	for i := range o.out {
		o.out[i] = types.Null()
	}
	if l != nil {
		copy(o.out, l)
	}
	if r != nil {
		copy(o.out[o.leftWidth:], r)
	}
	return o.out
}

func (o *joinOp) Close() error {
	err := o.left.Close()
	if rerr := o.right.Close(); err == nil {
		err = rerr
	}
	return err
}

// aggregateOp groups its input and folds each group to one row.
//
// Groups are found by hashing the key values, and a bucket keeps its rows in
// arrival order so the output does not depend on Go's map iteration. SQL does
// not promise an order for GROUP BY, but a result that reshuffles between runs
// makes a test suite flaky for no reason, and input order is the one order that
// costs nothing to preserve.
type aggregateOp struct {
	input    Operator
	args     []types.Value
	keys     []Eval
	calls    []plan.AggCall
	argEvals []Eval

	// funcs mirrors calls, resolved at build time. A nil entry is count(*),
	// which has no argument to fold.
	funcs  []*builtin.Aggregate
	groups []*aggGroup
	// index maps a key hash to the groups carrying it. Collisions are resolved
	// by comparing the key values, so two different keys that happen to hash
	// alike stay separate.
	index map[uint64][]*aggGroup
	seed  maphash.Seed

	built bool
	i     int
	out   Row
}

type aggGroup struct {
	key  []types.Value
	accs []builtin.Accumulator
}

func (o *aggregateOp) newGroup(key []types.Value) *aggGroup {
	g := &aggGroup{key: key, accs: make([]builtin.Accumulator, len(o.calls))}
	for i, c := range o.calls {
		if o.funcs[i] == nil {
			g.accs[i] = builtin.CountStar()
			continue
		}
		acc := o.funcs[i].New()
		if c.Distinct {
			acc = builtin.Distinct(acc)
		}
		g.accs[i] = acc
	}
	return g
}

func (o *aggregateOp) hash(key []types.Value) uint64 {
	var h maphash.Hash
	h.SetSeed(o.seed)
	for _, v := range key {
		v.Hash(&h)
	}
	return h.Sum64()
}

// find returns the group for a key, creating it on first sight.
func (o *aggregateOp) find(key []types.Value) *aggGroup {
	sum := o.hash(key)
	for _, g := range o.index[sum] {
		if sameKey(g.key, key) {
			return g
		}
	}
	g := o.newGroup(key)
	o.index[sum] = append(o.index[sum], g)
	o.groups = append(o.groups, g)
	return g
}

// sameKey compares two group keys.
//
// It uses Compare, the total order, rather than Eq: grouping must put NULLs
// together, and Eq would answer unknown for a pair of them, so every NULL key
// would become its own group. PostgreSQL groups NULLs into one group, and this
// is where that difference lives.
func sameKey(a, b []types.Value) bool {
	for i := range a {
		if types.Compare(a[i], b[i]) != 0 {
			return false
		}
	}
	return true
}

func (o *aggregateOp) build(ctx context.Context) error {
	o.index = make(map[uint64][]*aggGroup)
	o.seed = maphash.MakeSeed()

	for {
		row, ok, err := o.input.Next(ctx)
		if err != nil {
			return err
		}
		if !ok {
			break
		}

		key := make([]types.Value, len(o.keys))
		for i, k := range o.keys {
			if key[i], err = k(ctx, o.args, row); err != nil {
				return err
			}
		}
		g := o.find(key)

		for i, eval := range o.argEvals {
			if eval == nil {
				// count(*) counts the row, so there is nothing to evaluate.
				g.accs[i].Add(types.Null())
				continue
			}
			v, err := eval(ctx, o.args, row)
			if err != nil {
				return err
			}
			g.accs[i].Add(v)
		}
	}

	// An aggregate with no GROUP BY reports one row even over no input:
	// SELECT count(*) FROM empty is 0, not no rows at all. With a GROUP BY
	// there are no groups, so there are no rows, which is the other half of
	// the same rule.
	if len(o.groups) == 0 && len(o.keys) == 0 {
		o.groups = append(o.groups, o.newGroup(nil))
	}

	o.built = true
	return nil
}

func (o *aggregateOp) Next(ctx context.Context) (Row, bool, error) {
	if !o.built {
		if err := o.build(ctx); err != nil {
			return nil, false, err
		}
		o.out = make(Row, len(o.keys)+len(o.calls))
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if o.i >= len(o.groups) {
		return nil, false, nil
	}

	g := o.groups[o.i]
	o.i++
	copy(o.out, g.key)
	for i, acc := range g.accs {
		o.out[len(o.keys)+i] = acc.Result()
	}
	return o.out, true, nil
}

func (o *aggregateOp) Close() error { return o.input.Close() }

// distinctOp drops rows whose key has been seen before.
//
// It streams: a row is emitted as soon as it is known to be new, rather than
// the whole input being collected and deduplicated at the end, so a LIMIT above
// it can stop early. An ORDER BY below still has to materialise, since sorting
// cannot answer before it has seen everything; the streaming matters for the
// unordered case and for keeping one copy of the keys rather than two of the
// rows.
//
// The first row of each key wins, so the input order decides which one that is
// and the output preserves it. Both are what DISTINCT ON relies on.
type distinctOp struct {
	input Operator
	args  []types.Value
	// on is empty for a plain DISTINCT, which keys on the whole output row.
	on    []Eval
	width int
	seen  *builtin.KeySet
	key   []types.Value
}

func (o *distinctOp) Next(ctx context.Context) (Row, bool, error) {
	for {
		row, ok, err := o.input.Next(ctx)
		if err != nil || !ok {
			return nil, false, err
		}
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}

		if len(o.on) == 0 {
			// A plain DISTINCT compares the row the query actually returns,
			// not anything the projection appended.
			if !o.seen.Add(row[:o.width]) {
				continue
			}
			return row[:o.width], true, nil
		}

		if o.key == nil {
			o.key = make([]types.Value, len(o.on))
		}
		for i, eval := range o.on {
			if o.key[i], err = eval(ctx, o.args, row); err != nil {
				return nil, false, err
			}
		}
		if !o.seen.Add(o.key) {
			continue
		}
		return row[:o.width], true, nil
	}
}

func (o *distinctOp) Close() error { return o.input.Close() }
