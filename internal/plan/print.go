package plan

import (
	"strings"

	"github.com/oxisto/lightsql/internal/catalog"
)

// Sprint renders a plan as an indented tree, one node per line.
//
// It is for tests and for reading a plan while debugging: it says which
// operators were chosen and what they read, which is the part of a plan an
// optimizer decides. Expressions are not printed, except that a subquery
// inside one appears as a child, since it is a plan too.
func Sprint(n Node) string {
	var sb strings.Builder
	sprint(&sb, n, 0)
	return sb.String()
}

func sprint(sb *strings.Builder, n Node, depth int) {
	sb.WriteString(strings.Repeat("  ", depth))
	sb.WriteString(describe(n))
	sb.WriteByte('\n')

	nodes, exprs := inputs(n)
	for _, in := range nodes {
		sprint(sb, *in, depth+1)
	}
	for _, e := range exprs {
		subplans(e, func(sub *Node) {
			sb.WriteString(strings.Repeat("  ", depth+1))
			sb.WriteString("Subquery\n")
			sprint(sb, *sub, depth+2)
		})
	}
}

func describe(n Node) string {
	switch n := n.(type) {
	case *SingleRow:
		return "SingleRow"
	case *Scan:
		return "Scan " + n.Table.Name
	case *IndexScan:
		return "IndexScan " + n.Table.Name + " " + columnList(n.Table, n.Lookup.Columns)
	case *SystemScan:
		return "SystemScan " + n.View.Name
	case *Filter:
		return "Filter"
	case *Join:
		if len(n.LeftKeys) > 0 {
			return "HashJoin " + n.Type.String()
		}
		return "Join " + n.Type.String()
	case *SetOp:
		return "SetOp " + n.Op.String()
	case *Aggregate:
		return "Aggregate"
	case *Distinct:
		return "Distinct"
	case *Project:
		return "Project"
	case *Sort:
		return "Sort"
	case *Limit:
		return "Limit"
	default:
		return "Unknown"
	}
}

// columnList names columns by ordinal, for display only.
func columnList(t *catalog.Table, cols []int) string {
	names := make([]string, len(cols))
	for i, ord := range cols {
		names[i] = t.Columns[ord].Name
	}
	return "(" + strings.Join(names, ", ") + ")"
}
