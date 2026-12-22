package dbdictionary

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	mysqlDriver "github.com/go-sql-driver/mysql"
	pg "github.com/pganalyze/pg_query_go/v6"
	myparser "github.com/pingcap/tidb/pkg/parser"
	my "github.com/pingcap/tidb/pkg/parser/ast"
	mymodel "github.com/pingcap/tidb/pkg/parser/model"
	myop "github.com/pingcap/tidb/pkg/parser/opcode"
	myvalue "github.com/pingcap/tidb/pkg/parser/test_driver"
)

const (
	maxQuerySQL    = 8192
	maxQueryRows   = 100
	maxQueryCols   = 32
	maxQueryTables = 4
	maxQueryCell   = 4096
	maxQueryBytes  = 64 << 10
)

// QueryError exposes only stable codes; server errors can contain credentials, SQL or values.
type QueryError struct{ Code string }

func (e *QueryError) Error() string { return e.Code }
func queryError(code string) error  { return &QueryError{Code: code} }

type queryBinding struct {
	table table
	alias string
}

type queryRef struct {
	binding *queryBinding
	name    string
	virtual *VirtualField // non-nil when name is a JSON virtual field, not a physical column
}

func (r queryRef) ref() columnRef {
	return columnRef{Schema: r.binding.table.Schema, Table: r.binding.table.Name, Column: r.name}
}

func (r queryRef) jsonKeys() []string { return r.binding.table.JSONKeys[r.name] }

type querySpec struct {
	mysql       bool
	endpoint    endpoint
	bindings    []*queryBinding
	refs        map[columnRef]bool
	labels      []string
	budget      int
	limit       int
	capped      bool
	text        string
	jsonColumns map[string][]string
}

func (s *querySpec) ident(name string) string {
	if s.mysql {
		return "`" + name + "`"
	}
	return `"` + name + `"`
}

func (s *querySpec) relation(t table) string {
	return s.ident(t.Schema) + "." + s.ident(t.Name)
}

func (s *querySpec) bind(schema, name, alias string) (*queryBinding, string, error) {
	if !identifier.MatchString(name) || (schema != "" && !identifier.MatchString(schema)) ||
		(alias != "" && !identifier.MatchString(alias)) || len(s.bindings) == maxQueryTables {
		return nil, "", queryError("unsupported_query")
	}
	var selected *table
	for _, t := range s.endpoint.Tables {
		if t.Name == name && (schema == "" || t.Schema == schema) {
			if selected != nil {
				return nil, "", queryError("table_not_allowed")
			}
			selected = &t
		}
	}
	if selected == nil || (!s.mysql && (strings.HasPrefix(strings.ToLower(selected.Schema), "pg_") ||
		strings.EqualFold(selected.Schema, "information_schema"))) {
		return nil, "", queryError("table_not_allowed")
	}
	if alias == "" {
		alias = selected.Name
	}
	for _, b := range s.bindings {
		if s.sameName(b.alias, alias) {
			return nil, "", queryError("unsupported_query")
		}
	}
	b := &queryBinding{table: *selected, alias: alias}
	s.bindings = append(s.bindings, b)
	relation := s.relation(b.table)
	if !s.mysql {
		relation = "ONLY " + relation
	}
	return b, relation + " AS " + s.ident(alias), nil
}

func (s *querySpec) sameName(a, b string) bool {
	if s.mysql {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func (s *querySpec) resolve(parts []string) (queryRef, error) {
	if len(parts) < 1 || len(parts) > 3 {
		return queryRef{}, queryError("unsupported_query")
	}
	name := parts[len(parts)-1]
	if !identifier.MatchString(name) || sensitiveColumn.MatchString(name) {
		return queryRef{}, queryError("column_not_allowed")
	}
	var result queryRef
	for _, b := range s.bindings {
		if len(parts) == 2 && b.alias != parts[0] {
			continue
		}
		if len(parts) == 3 && (b.alias != b.table.Name || b.table.Schema != parts[0] || b.table.Name != parts[1]) {
			continue
		}
		if slices.Contains(b.table.Columns, name) {
			if result.binding != nil {
				return queryRef{}, queryError("column_not_allowed")
			}
			result = queryRef{binding: b, name: name}
			continue
		}
		if vf := findVirtualField(b.table, name); vf != nil {
			if result.binding != nil {
				return queryRef{}, queryError("column_not_allowed")
			}
			result = queryRef{binding: b, name: name, virtual: vf}
		}
	}
	if result.binding == nil {
		return queryRef{}, queryError("column_not_allowed")
	}
	if result.virtual == nil {
		// Only physical refs are checked against the live catalog in
		// verifyColumnTypes; virtual refs are validated by construction (the
		// field exists in the projection) and their source column is not a
		// whitelisted scalar, so they must not enter s.refs.
		s.refs[result.ref()] = true
	}
	return result, nil
}

func (s *querySpec) col(r queryRef) string {
	if r.virtual != nil {
		return s.virtualExpr(r.binding.alias, *r.virtual)
	}
	return s.ident(r.binding.alias) + "." + s.ident(r.name)
}

func (s *querySpec) join(left, right queryRef, added *queryBinding) (string, error) {
	if left.binding == right.binding || (left.binding != added && right.binding != added) ||
		len(left.jsonKeys()) > 0 || len(right.jsonKeys()) > 0 {
		return "", queryError("join_not_allowed")
	}
	a, b := left.ref(), right.ref()
	for _, r := range s.endpoint.Relationships {
		if (r.From == a && r.To == b) || (r.From == b && r.To == a) {
			return s.col(left) + " = " + s.col(right), nil
		}
	}
	return "", queryError("join_not_allowed")
}

func (s *querySpec) label(expr, label string) (string, error) {
	if len(s.labels) >= maxQueryCols || !identifier.MatchString(label) {
		return "", queryError("unsupported_query")
	}
	for _, existing := range s.labels {
		if s.sameName(existing, label) {
			return "", queryError("unsupported_query")
		}
	}
	s.labels = append(s.labels, label)
	return expr + " AS " + s.ident(label), nil
}

func (s *querySpec) target(expr, name, defaultName string) (string, error) {
	if name == "" {
		name = defaultName
		if name == "" {
			name = "expr_" + strconv.Itoa(len(s.labels)+1)
		}
	}
	return s.label(expr, name)
}

func (s *querySpec) projection(r queryRef, name string) (string, error) {
	text, err := s.target(s.col(r), name, r.name)
	if err == nil && len(r.jsonKeys()) > 0 {
		if s.jsonColumns == nil {
			s.jsonColumns = map[string][]string{}
		}
		s.jsonColumns[s.labels[len(s.labels)-1]] = r.jsonKeys()
	}
	return text, err
}

func (s *querySpec) star(qualifier []string) ([]string, error) {
	if len(qualifier) > 2 {
		return nil, queryError("unsupported_query")
	}
	var out []string
	for _, b := range s.bindings {
		if (len(qualifier) == 1 && b.alias != qualifier[0]) ||
			(len(qualifier) == 2 && (b.alias != b.table.Name || b.table.Schema != qualifier[0] || b.table.Name != qualifier[1])) {
			continue
		}
		for _, name := range b.table.Columns {
			if sensitiveColumn.MatchString(name) {
				continue
			}
			r := queryRef{binding: b, name: name}
			s.refs[r.ref()] = true
			label := name
			for _, existing := range s.labels {
				if s.sameName(existing, label) {
					label = "column_" + strconv.Itoa(len(s.labels)+1)
					break
				}
			}
			expr, err := s.projection(r, label)
			if err != nil {
				return nil, err
			}
			out = append(out, expr)
		}
	}
	if len(out) == 0 {
		return nil, queryError("column_not_allowed")
	}
	return out, nil
}

func (s *querySpec) setLimit(limit uint64) {
	s.capped = limit > maxQueryRows
	s.limit = int(min(limit, maxQueryRows))
}

func (s *querySpec) bound() string { return " LIMIT " + strconv.Itoa(s.limit) }

func (s *querySpec) descend(depth int) error {
	s.budget--
	if s.budget < 0 || depth > 24 {
		return queryError("unsupported_query")
	}
	return nil
}

func queryNames(nodes []*pg.Node) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if n.GetString_() == nil {
			return nil
		}
		out = append(out, n.GetString_().GetSval())
	}
	return out
}

func (s *querySpec) pgRef(n *pg.Node) (queryRef, error) {
	return s.resolve(queryNames(n.GetColumnRef().GetFields()))
}

func (s *querySpec) pgRange(n *pg.Node) (*queryBinding, string, error) {
	r := n.GetRangeVar()
	if r == nil || r.Catalogname != "" || len(r.Alias.GetColnames()) != 0 {
		return nil, "", queryError("unsupported_query")
	}
	return s.bind(r.Schemaname, r.Relname, r.Alias.GetAliasname())
}

func (s *querySpec) pgFrom(n *pg.Node, depth int) (string, error) {
	if err := s.descend(depth); err != nil {
		return "", err
	}
	j := n.GetJoinExpr()
	if j == nil {
		_, text, err := s.pgRange(n)
		return text, err
	}
	if j.IsNatural || len(j.UsingClause) != 0 || j.JoinUsingAlias != nil || j.Alias != nil {
		return "", queryError("join_not_allowed")
	}
	var op string
	switch j.Jointype {
	case pg.JoinType_JOIN_INNER:
		op = " JOIN "
	case pg.JoinType_JOIN_LEFT:
		op = " LEFT JOIN "
	default:
		return "", queryError("join_not_allowed")
	}
	left, err := s.pgFrom(j.Larg, depth+1)
	if err != nil {
		return "", err
	}
	b, right, err := s.pgRange(j.Rarg)
	if err != nil {
		return "", err
	}
	eq := j.Quals.GetAExpr()
	if eq == nil || eq.Kind != pg.A_Expr_Kind_AEXPR_OP || !slices.Equal(queryNames(eq.Name), []string{"="}) {
		return "", queryError("join_not_allowed")
	}
	a, err := s.pgRef(eq.Lexpr)
	if err != nil {
		return "", err
	}
	z, err := s.pgRef(eq.Rexpr)
	if err != nil {
		return "", err
	}
	on, err := s.join(a, z, b)
	return left + op + right + " ON " + on, err
}

var queryNumber = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]{1,3})?$`)

func queryNumeric(text string) (string, error) {
	f, err := strconv.ParseFloat(text, 64)
	if len(text) > 64 || !queryNumber.MatchString(text) || err != nil || math.IsInf(f, 0) {
		return "", queryError("unsupported_query")
	}
	return text, nil
}

func (s *querySpec) literal(text string) (string, error) {
	if len(text) > 1024 || !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return "", queryError("unsupported_query")
	}
	if s.mysql {
		// Encode independently of the server's backslash and quoting modes.
		return fmt.Sprintf("CONVERT(X'%x' USING utf8mb4)", text), nil
	}
	return "E'" + strings.NewReplacer(`\`, `\\`, "'", "''").Replace(text) + "'", nil
}

func queryOperator(op string) bool {
	switch op {
	case "=", "<>", "!=", "<", ">", "<=", ">=", "+", "-", "*", "/":
		return true
	}
	return false
}

func queryAggregate(name string) bool {
	switch name {
	case "count", "min", "max", "sum", "avg":
		return true
	}
	return false
}

func (s *querySpec) pgExpr(n *pg.Node, depth int) (string, error) {
	if err := s.descend(depth); err != nil {
		return "", err
	}
	child := func(n *pg.Node) (string, error) { return s.pgExpr(n, depth+1) }
	switch {
	case n.GetColumnRef() != nil:
		r, err := s.pgRef(n)
		if err != nil {
			return "", err
		}
		if len(r.jsonKeys()) > 0 {
			return "", queryError("unsupported_query")
		}
		return s.col(r), nil
	case n.GetAConst() != nil:
		c := n.GetAConst()
		switch {
		case c.Isnull:
			return "NULL", nil
		case c.GetIval() != nil:
			return strconv.FormatInt(int64(c.GetIval().Ival), 10), nil
		case c.GetFval() != nil:
			text := c.GetFval().Fval
			num, err := queryNumeric(strings.TrimPrefix(text, "-"))
			if strings.HasPrefix(text, "-") {
				num = "-" + num
			}
			return num, err
		case c.GetBoolval() != nil:
			return strconv.FormatBool(c.GetBoolval().Boolval), nil
		case c.GetSval() != nil:
			return s.literal(c.GetSval().Sval)
		}
	case n.GetAExpr() != nil:
		e := n.GetAExpr()
		names := queryNames(e.Name)
		if len(names) != 1 || e.Lexpr == nil || e.Rexpr == nil {
			break
		}
		left, err := child(e.Lexpr)
		if err != nil {
			return "", err
		}
		switch {
		case e.Kind == pg.A_Expr_Kind_AEXPR_OP && queryOperator(names[0]):
			right, err := child(e.Rexpr)
			return "(" + left + " " + names[0] + " " + right + ")", err
		case e.Kind == pg.A_Expr_Kind_AEXPR_IN && (names[0] == "=" || names[0] == "<>"):
			items := e.Rexpr.GetList().GetItems()
			if len(items) == 0 || len(items) > 32 {
				break
			}
			values := make([]string, 0, len(items))
			for _, item := range items {
				if item.GetAConst() == nil {
					return "", queryError("unsupported_query")
				}
				part, err := child(item)
				if err != nil {
					return "", err
				}
				values = append(values, part)
			}
			op := " IN "
			if names[0] == "<>" {
				op = " NOT IN "
			}
			return "(" + left + op + "(" + strings.Join(values, ", ") + "))", nil
		case e.Kind == pg.A_Expr_Kind_AEXPR_LIKE && (names[0] == "~~" || names[0] == "!~~"):
			right, err := child(e.Rexpr)
			op := " LIKE "
			if names[0] == "!~~" {
				op = " NOT LIKE "
			}
			return "(" + left + op + right + ")", err
		}
	case n.GetBoolExpr() != nil:
		b := n.GetBoolExpr()
		args := b.Args
		var op string
		switch b.Boolop {
		case pg.BoolExprType_AND_EXPR:
			op = " AND "
		case pg.BoolExprType_OR_EXPR:
			op = " OR "
		case pg.BoolExprType_NOT_EXPR:
			if len(args) == 1 {
				expr, err := child(args[0])
				return "(NOT " + expr + ")", err
			}
		}
		if op != "" && len(args) >= 2 && len(args) <= 32 {
			values := make([]string, 0, len(args))
			for _, a := range args {
				expr, err := child(a)
				if err != nil {
					return "", err
				}
				values = append(values, expr)
			}
			return "(" + strings.Join(values, op) + ")", nil
		}
	case n.GetNullTest() != nil:
		t := n.GetNullTest()
		if !t.Argisrow && (t.Nulltesttype == pg.NullTestType_IS_NULL || t.Nulltesttype == pg.NullTestType_IS_NOT_NULL) {
			expr, err := child(t.Arg)
			op := " IS NULL"
			if t.Nulltesttype == pg.NullTestType_IS_NOT_NULL {
				op = " IS NOT NULL"
			}
			return "(" + expr + op + ")", err
		}
	case n.GetFuncCall() != nil:
		f := n.GetFuncCall()
		name := queryNames(f.Funcname)
		if len(name) != 1 || !queryAggregate(name[0]) || len(f.AggOrder) != 0 || f.AggFilter != nil ||
			f.Over != nil || f.AggWithinGroup || f.FuncVariadic {
			break
		}
		if f.AggStar && name[0] == "count" && len(f.Args) == 0 && !f.AggDistinct {
			return "pg_catalog.count(*)", nil
		}
		if !f.AggStar && len(f.Args) == 1 {
			expr, err := child(f.Args[0])
			if f.AggDistinct {
				expr = "DISTINCT " + expr
			}
			return "pg_catalog." + name[0] + "(" + expr + ")", err
		}
	}
	return "", queryError("unsupported_query")
}

func (s *querySpec) pgSelect(text string) error {
	parsed, err := pg.Parse(text)
	if err != nil || len(parsed.GetStmts()) != 1 {
		return queryError("invalid_sql")
	}
	q := parsed.Stmts[0].GetStmt().GetSelectStmt()
	if q == nil || q.Op != pg.SetOperation_SETOP_NONE || q.Larg != nil || q.Rarg != nil ||
		q.WithClause != nil || q.IntoClause != nil || len(q.LockingClause) != 0 || len(q.WindowClause) != 0 ||
		len(q.ValuesLists) != 0 || q.GroupDistinct || q.LimitOffset != nil || q.LimitOption == pg.LimitOption_LIMIT_OPTION_WITH_TIES ||
		len(q.FromClause) != 1 || len(q.TargetList) == 0 || len(q.TargetList) > maxQueryCols {
		return queryError("unsupported_query")
	}
	prefix := "SELECT "
	if len(q.DistinctClause) != 0 {
		if len(q.DistinctClause) != 1 || q.DistinctClause[0].GetNode() != nil {
			return queryError("unsupported_query")
		}
		prefix += "DISTINCT "
	}
	if q.LimitCount != nil {
		i := q.LimitCount.GetAConst().GetIval()
		if i == nil || i.Ival < 0 {
			return queryError("unsupported_query")
		}
		s.setLimit(uint64(i.Ival))
	}
	from, err := s.pgFrom(q.FromClause[0], 0)
	if err != nil {
		return err
	}
	var targets []string
	for _, node := range q.TargetList {
		t := node.GetResTarget()
		if t == nil || len(t.Indirection) != 0 {
			return queryError("unsupported_query")
		}
		fields := t.Val.GetColumnRef().GetFields()
		if len(fields) > 0 && fields[len(fields)-1].GetAStar() != nil {
			if t.Name != "" {
				return queryError("unsupported_query")
			}
			qualifier := queryNames(fields[:len(fields)-1])
			if len(qualifier) != len(fields)-1 {
				return queryError("unsupported_query")
			}
			items, err := s.star(qualifier)
			if err != nil {
				return err
			}
			targets = append(targets, items...)
			continue
		}
		if t.Val.GetColumnRef() != nil {
			r, err := s.pgRef(t.Val)
			if err != nil {
				return err
			}
			target, err := s.projection(r, t.Name)
			if err != nil {
				return err
			}
			targets = append(targets, target)
			continue
		}
		expr, err := s.pgExpr(t.Val, 0)
		if err != nil {
			return err
		}
		target, err := s.target(expr, t.Name, "")
		if err != nil {
			return err
		}
		targets = append(targets, target)
	}
	if len(q.DistinctClause) > 0 && len(s.jsonColumns) > 0 {
		return queryError("unsupported_query")
	}
	sqlText := prefix + strings.Join(targets, ", ") + " FROM " + from
	if q.WhereClause != nil {
		expr, err := s.pgExpr(q.WhereClause, 0)
		if err != nil {
			return err
		}
		sqlText += " WHERE " + expr
	}
	if len(q.GroupClause) != 0 {
		group := make([]string, 0, len(q.GroupClause))
		for _, node := range q.GroupClause {
			// No aliases or ordinals in GROUP BY; the resolved source column is explicit.
			r, err := s.pgRef(node)
			if err != nil {
				return err
			}
			if len(r.jsonKeys()) > 0 {
				return queryError("unsupported_query")
			}
			group = append(group, s.col(r))
		}
		sqlText += " GROUP BY " + strings.Join(group, ", ")
	}
	if q.HavingClause != nil {
		expr, err := s.pgExpr(q.HavingClause, 0)
		if err != nil {
			return err
		}
		sqlText += " HAVING " + expr
	}
	if len(q.SortClause) != 0 {
		var order []string
		for _, node := range q.SortClause {
			sort := node.GetSortBy()
			if sort == nil || len(sort.UseOp) != 0 || sort.SortbyNulls != pg.SortByNulls_SORTBY_NULLS_DEFAULT {
				return queryError("unsupported_query")
			}
			var suffix string
			switch sort.SortbyDir {
			case pg.SortByDir_SORTBY_DEFAULT, pg.SortByDir_SORTBY_ASC:
				suffix = " ASC"
			case pg.SortByDir_SORTBY_DESC:
				suffix = " DESC"
			default:
				return queryError("unsupported_query")
			}
			fields := queryNames(sort.Node.GetColumnRef().GetFields())
			if len(fields) == 1 && slices.Contains(s.labels, fields[0]) {
				if len(s.jsonColumns[fields[0]]) > 0 {
					return queryError("unsupported_query")
				}
				order = append(order, s.ident(fields[0])+suffix)
				continue
			}
			if sort.Node.GetAConst() != nil {
				return queryError("unsupported_query")
			}
			expr, err := s.pgExpr(sort.Node, 0)
			if err != nil {
				return err
			}
			order = append(order, expr+suffix)
		}
		sqlText += " ORDER BY " + strings.Join(order, ", ")
	}
	s.text = sqlText + s.bound()
	return nil
}

func mysqlParts(names ...mymodel.CIStr) []string {
	var parts []string
	for _, name := range names {
		if name.O != "" {
			parts = append(parts, name.O)
		}
	}
	return parts
}

func (s *querySpec) mysqlRef(n my.ExprNode) (queryRef, error) {
	c, ok := n.(*my.ColumnNameExpr)
	if !ok || c.Name == nil {
		return queryRef{}, queryError("column_not_allowed")
	}
	return s.resolve(mysqlParts(c.Name.Schema, c.Name.Table, c.Name.Name))
}

func (s *querySpec) mysqlRange(n my.ResultSetNode) (*queryBinding, string, error) {
	t, ok := n.(*my.TableSource)
	if !ok {
		return nil, "", queryError("unsupported_query")
	}
	name, ok := t.Source.(*my.TableName)
	if !ok || len(name.IndexHints) != 0 || len(name.PartitionNames) != 0 || name.TableSample != nil || name.AsOf != nil {
		return nil, "", queryError("unsupported_query")
	}
	return s.bind(name.Schema.O, name.Name.O, t.AsName.O)
}

func (s *querySpec) mysqlFrom(n my.ResultSetNode, depth int) (string, error) {
	if err := s.descend(depth); err != nil {
		return "", err
	}
	j, ok := n.(*my.Join)
	if !ok {
		_, text, err := s.mysqlRange(n)
		return text, err
	}
	var op string
	if j.Right == nil {
		return s.mysqlFrom(j.Left, depth+1)
	}
	switch j.Tp {
	case my.CrossJoin:
		op = " JOIN "
	case my.LeftJoin:
		op = " LEFT JOIN "
	default:
		return "", queryError("join_not_allowed")
	}
	if j.On == nil || len(j.Using) != 0 || j.NaturalJoin || j.StraightJoin {
		return "", queryError("join_not_allowed")
	}
	eq, ok := j.On.Expr.(*my.BinaryOperationExpr)
	if !ok || eq.Op != myop.EQ {
		return "", queryError("join_not_allowed")
	}
	left, err := s.mysqlFrom(j.Left, depth+1)
	if err != nil {
		return "", err
	}
	b, right, err := s.mysqlRange(j.Right)
	if err != nil {
		return "", err
	}
	a, err := s.mysqlRef(eq.L)
	if err != nil {
		return "", err
	}
	z, err := s.mysqlRef(eq.R)
	if err != nil {
		return "", err
	}
	on, err := s.join(a, z, b)
	return left + op + right + " ON " + on, err
}

func (s *querySpec) mysqlExpr(n my.ExprNode, depth int) (string, error) {
	if err := s.descend(depth); err != nil {
		return "", err
	}
	child := func(n my.ExprNode) (string, error) { return s.mysqlExpr(n, depth+1) }
	pair := func(left my.ExprNode, op string, right my.ExprNode) (string, error) {
		a, err := child(left)
		if err != nil {
			return "", err
		}
		b, err := child(right)
		return "(" + a + " " + op + " " + b + ")", err
	}
	switch x := n.(type) {
	case *my.ColumnNameExpr:
		r, err := s.mysqlRef(x)
		if err != nil {
			return "", err
		}
		if len(r.jsonKeys()) > 0 {
			return "", queryError("unsupported_query")
		}
		return s.col(r), nil
	case *myvalue.ValueExpr:
		switch v := x.GetValue().(type) {
		case nil:
			return "NULL", nil
		case string:
			return s.literal(v)
		case int64:
			return strconv.FormatInt(v, 10), nil
		case uint64:
			return strconv.FormatUint(v, 10), nil
		case float64:
			return queryNumeric(strconv.FormatFloat(v, 'e', -1, 64))
		case *myvalue.MyDecimal:
			return queryNumeric(v.String())
		}
	case *my.ParenthesesExpr:
		return child(x.Expr)
	case *my.UnaryOperationExpr:
		switch x.Op {
		case myop.Plus, myop.Minus, myop.Not, myop.Not2:
			expr, err := child(x.V)
			op := "NOT"
			if x.Op == myop.Plus {
				op = "+"
			} else if x.Op == myop.Minus {
				op = "-"
			}
			return "(" + op + " " + expr + ")", err
		}
	case *my.BinaryOperationExpr:
		op := map[myop.Op]string{
			myop.EQ: "=", myop.NE: "<>", myop.LT: "<", myop.LE: "<=", myop.GT: ">", myop.GE: ">=",
			myop.Plus: "+", myop.Minus: "-", myop.Mul: "*", myop.Div: "/",
			myop.LogicAnd: "AND", myop.LogicOr: "OR",
		}[x.Op]
		if op != "" {
			return pair(x.L, op, x.R)
		}
	case *my.PatternInExpr:
		if x.Sel == nil && len(x.List) > 0 && len(x.List) <= 32 {
			left, err := child(x.Expr)
			if err != nil {
				return "", err
			}
			values := make([]string, 0, len(x.List))
			for _, item := range x.List {
				if _, ok := item.(*myvalue.ValueExpr); !ok {
					return "", queryError("unsupported_query")
				}
				part, err := child(item)
				if err != nil {
					return "", err
				}
				values = append(values, part)
			}
			op := " IN "
			if x.Not {
				op = " NOT IN "
			}
			return "(" + left + op + "(" + strings.Join(values, ", ") + "))", nil
		}
	case *my.PatternLikeOrIlikeExpr:
		if x.IsLike && x.Escape == '\\' {
			op := "LIKE"
			if x.Not {
				op = "NOT LIKE"
			}
			return pair(x.Expr, op, x.Pattern)
		}
	case *my.IsNullExpr:
		expr, err := child(x.Expr)
		op := " IS NULL"
		if x.Not {
			op = " IS NOT NULL"
		}
		return "(" + expr + op + ")", err
	case *my.AggregateFuncExpr:
		name := strings.ToLower(x.F)
		if queryAggregate(name) && len(x.Args) == 1 && x.Order == nil {
			// TiDB's parser represents COUNT(*) as the equivalent COUNT(1).
			expr, err := child(x.Args[0])
			if x.Distinct {
				expr = "DISTINCT " + expr
			}
			return strings.ToUpper(name) + "(" + expr + ")", err
		}
	}
	return "", queryError("unsupported_query")
}

func (s *querySpec) mysqlSelect(text string) error {
	// MySQL executable comments may be interpreted differently by servers of different versions.
	// Never accept them (including optimizer hints), even though original SQL is never forwarded.
	if strings.Contains(text, "/*!") || strings.Contains(text, "/*M!") || strings.Contains(text, "/*+") {
		return queryError("unsupported_query")
	}
	stmts, warnings, err := myparser.New().ParseSQL(text)
	if err != nil || len(warnings) != 0 || len(stmts) != 1 {
		return queryError("invalid_sql")
	}
	q, ok := stmts[0].(*my.SelectStmt)
	if !ok || q.Kind != my.SelectStmtKindSelect || q.SelectStmtOpts == nil || q.Fields == nil || q.From == nil ||
		q.With != nil || q.SelectIntoOpt != nil || q.LockInfo != nil || q.Priority != 0 || q.StraightJoin ||
		q.SQLSmallResult || q.SQLBigResult || q.SQLBufferResult || q.CalcFoundRows || len(q.WindowSpecs) != 0 ||
		len(q.TableHints) != 0 || len(q.SelectStmtOpts.TableHints) != 0 ||
		len(q.Fields.Fields) == 0 || len(q.Fields.Fields) > maxQueryCols {
		return queryError("unsupported_query")
	}
	if q.Limit != nil {
		i, ok := q.Limit.Count.(*myvalue.ValueExpr)
		if !ok || q.Limit.Offset != nil {
			return queryError("unsupported_query")
		}
		switch count := i.GetValue().(type) {
		case uint64:
			s.setLimit(count)
		case int64:
			if count < 0 {
				return queryError("unsupported_query")
			}
			s.setLimit(uint64(count))
		default:
			return queryError("unsupported_query")
		}
	}
	from, err := s.mysqlFrom(q.From.TableRefs, 0)
	if err != nil {
		return err
	}
	var targets []string
	for _, t := range q.Fields.Fields {
		if t.WildCard != nil {
			items, err := s.star(mysqlParts(t.WildCard.Schema, t.WildCard.Table))
			if err != nil {
				return err
			}
			targets = append(targets, items...)
		} else {
			if _, ok := t.Expr.(*my.ColumnNameExpr); ok {
				r, err := s.mysqlRef(t.Expr)
				if err != nil {
					return err
				}
				part, err := s.projection(r, t.AsName.O)
				if err != nil {
					return err
				}
				targets = append(targets, part)
				continue
			}
			expr, err := s.mysqlExpr(t.Expr, 0)
			if err != nil {
				return err
			}
			part, err := s.target(expr, t.AsName.O, "")
			if err != nil {
				return err
			}
			targets = append(targets, part)
		}
	}
	sqlText := "SELECT "
	if q.Distinct {
		if len(s.jsonColumns) > 0 {
			return queryError("unsupported_query")
		}
		sqlText += "DISTINCT "
	}
	sqlText += strings.Join(targets, ", ") + " FROM " + from
	if q.Where != nil {
		expr, err := s.mysqlExpr(q.Where, 0)
		if err != nil {
			return err
		}
		sqlText += " WHERE " + expr
	}
	if q.GroupBy != nil {
		if q.GroupBy.Rollup || len(q.GroupBy.Items) == 0 {
			return queryError("unsupported_query")
		}
		group := make([]string, 0, len(q.GroupBy.Items))
		for _, item := range q.GroupBy.Items {
			if item.Desc {
				return queryError("unsupported_query")
			}
			r, err := s.mysqlRef(item.Expr)
			if err != nil {
				return err
			}
			if len(r.jsonKeys()) > 0 {
				return queryError("unsupported_query")
			}
			group = append(group, s.col(r))
		}
		sqlText += " GROUP BY " + strings.Join(group, ", ")
	}
	if q.Having != nil {
		expr, err := s.mysqlExpr(q.Having.Expr, 0)
		if err != nil {
			return err
		}
		sqlText += " HAVING " + expr
	}
	if q.OrderBy != nil {
		var order []string
		for _, o := range q.OrderBy.Items {
			suffix := " ASC"
			if o.Desc {
				suffix = " DESC"
			}
			if c, ok := o.Expr.(*my.ColumnNameExpr); ok && c.Name != nil && c.Name.Schema.O == "" &&
				c.Name.Table.O == "" && slices.Contains(s.labels, c.Name.Name.O) {
				if len(s.jsonColumns[c.Name.Name.O]) > 0 {
					return queryError("unsupported_query")
				}
				order = append(order, s.ident(c.Name.Name.O)+suffix)
				continue
			}
			unwrapped := o.Expr
			for {
				parenthesized, ok := unwrapped.(*my.ParenthesesExpr)
				if !ok {
					break
				}
				unwrapped = parenthesized.Expr
			}
			if _, ordinal := unwrapped.(*myvalue.ValueExpr); ordinal {
				return queryError("unsupported_query")
			}
			expr, err := s.mysqlExpr(o.Expr, 0)
			if err != nil {
				return err
			}
			order = append(order, expr+suffix)
		}
		sqlText += " ORDER BY " + strings.Join(order, ", ")
	}
	s.text = sqlText + s.bound()
	return nil
}

func prepareDictionaryQuery(mysql bool, e endpoint, text string) (*querySpec, error) {
	if len(text) == 0 || len(text) > maxQuerySQL || !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return nil, queryError("invalid_sql")
	}
	s := &querySpec{mysql: mysql, endpoint: e, refs: make(map[columnRef]bool), budget: 256}
	s.setLimit(maxQueryRows + 1)
	var err error
	if mysql {
		err = s.mysqlSelect(text)
	} else {
		err = s.pgSelect(text)
	}
	if err != nil {
		return nil, err
	}
	if len(s.text) > 2*maxQuerySQL {
		return nil, queryError("unsupported_query")
	}
	return s, nil
}

// Query requires the service to have already checked workspace membership,
// datasource access and the audit gate. The only connector-side boundaries
// are: the host must pass the SSRF allowlist gate, the selected tables are
// those discovered live from the catalog, the statement must parse as the
// supported SELECT subset, and execution runs inside a read-only transaction.
func (c *Connector) Query(ctx context.Context, cfg *types.DataSourceConfig, sqlText string) (*datasource.QueryResult, error) {
	spec, e, password, err := c.prepareQuery(ctx, cfg, sqlText)
	if err != nil {
		return nil, err
	}
	total, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	db, tx, err := c.openReadOnly(total, e, password)
	if err != nil {
		return nil, queryFailure(total, err, "query_connection_failed")
	}
	defer db.Close()
	defer tx.Rollback()
	return spec.run(total, tx)
}

// ValidateQueryDraft checks SQL and live table scope without reading business rows.
func (c *Connector) ValidateQueryDraft(ctx context.Context, cfg *types.DataSourceConfig, sqlText string) error {
	_, _, _, err := c.prepareQuery(ctx, cfg, sqlText)
	return err
}

func (c *Connector) prepareQuery(ctx context.Context, cfg *types.DataSourceConfig, sqlText string) (*querySpec, endpoint, string, error) {
	ids, err := DatabaseScope(cfg, true)
	if err != nil {
		return nil, endpoint{}, "", queryError("query_not_allowed")
	}
	e, password, err := c.allowedEndpoint(ctx, cfg)
	if err != nil {
		return nil, endpoint{}, "", queryError("query_not_allowed")
	}
	queryMappings := map[string]QueryMapping{}
	var relationships []relationship
	if !types.IsDatabaseDictionary(c.kind) {
		if settings, sErr := parseRowSettings(cfg); sErr == nil {
			for _, mapping := range settings.QueryMappings {
				queryMappings[mapping.ResourceID] = mapping
			}
			relationships = settings.Relationships
		}
	}
	introspectCtx, cancelIntrospect := context.WithTimeout(ctx, 15*time.Second)
	e, err = c.selectedQueryTables(introspectCtx, e, password, ids, queryMappings)
	cancelIntrospect()
	if err != nil {
		return nil, endpoint{}, "", queryError("query_not_allowed")
	}
	e = c.attachRelationships(e, relationships)
	spec, err := prepareDictionaryQuery(c.isMySQL(), e, sqlText)
	if err != nil {
		return nil, endpoint{}, "", err
	}
	return spec, e, password, nil
}

func queryFailure(ctx context.Context, err error, code string) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return queryError("query_timeout")
	}
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return queryError("query_canceled")
	}
	return queryError(code)
}

var queryPostgresTypes = []string{
	"bool", "int2", "int4", "int8", "float4", "float8", "numeric",
	"text", "varchar", "bpchar", "uuid", "date", "time", "timestamp", "timestamptz", "interval",
}

var queryMySQLTypes = []string{
	"tinyint", "smallint", "mediumint", "int", "bigint", "decimal", "float", "double",
	"char", "varchar", "tinytext", "text", "mediumtext", "longtext", "date", "datetime", "timestamp", "time", "year",
}

func (c *Connector) selectedQueryTables(ctx context.Context, e endpoint, password string, ids []string, queryMappings map[string]QueryMapping) (endpoint, error) {
	conn, err := c.open(ctx, e, password)
	if err != nil {
		return e, err
	}
	defer conn.close()
	if conn.queryColumns == nil {
		return e, errors.New("database query column metadata is unavailable")
	}
	tables, err := conn.tables(ctx)
	if err != nil {
		return e, err
	}
	e, err = c.selectTableResources(e, tables, ids)
	if err != nil {
		return e, err
	}
	for i := range e.Tables {
		t := &e.Tables[i]
		columns, err := conn.queryColumns(ctx, *t)
		if err != nil {
			return e, err
		}
		kinds := make(map[string]string, len(columns))
		for _, col := range columns {
			if identifier.MatchString(col.Name) && !sensitiveColumn.MatchString(col.Name) {
				kinds[col.Name] = col.Type
			}
		}
		if mapping, ok := queryMappings[c.resourcePrefix+t.label()]; ok && (len(mapping.Fields) > 0 || len(mapping.JSONKeys) > 0) {
			if conn.columnTypes == nil {
				return e, errors.New("database JSON column metadata is unavailable")
			}
			// JSON sources must be readable, non-generated catalog columns.
			all, err := conn.columnTypes(ctx, *t)
			if err != nil {
				return e, err
			}
			types := make(map[string]string, len(all))
			for _, col := range all {
				types[col.Name] = col.Type
			}
			physical := make(map[string]bool, len(t.Columns))
			for _, name := range t.Columns {
				physical[name] = true
			}
			for name, keys := range mapping.JSONKeys {
				if !physical[name] || !rowJsonType(types[name]) {
					return e, fmt.Errorf("JSON result column %q must be a readable JSON/JSONB column", name)
				}
				kinds[name] = types[name]
				if t.JSONKeys == nil {
					t.JSONKeys = map[string][]string{}
				}
				t.JSONKeys[name] = keys
			}
			fields := make([]VirtualField, 0, len(mapping.Fields))
			for _, vf := range mapping.Fields {
				if validateVirtualField(vf, nil) != nil || physical[vf.Name] {
					continue
				}
				kind, exists := types[vf.Column]
				if !exists {
					return e, fmt.Errorf("virtual field %q references unknown source column %q", vf.Name, vf.Column)
				}
				if !rowJsonType(kind) {
					return e, fmt.Errorf("virtual field %q source column %q is not JSON/JSONB (type %q)", vf.Name, vf.Column, kind)
				}
				fields = append(fields, vf)
			}
			if len(fields) > 0 {
				t.VirtualFields = fields
			}
		}
		readable := make([]string, 0, len(t.Columns))
		t.ColumnTypes = make(map[string]string)
		for _, name := range t.Columns {
			if kind, ok := kinds[name]; ok {
				readable = append(readable, name)
				t.ColumnTypes[name] = kind
			}
		}
		t.Columns = readable
	}
	return e, nil
}

const mysqlQueryColumns = `SELECT c.COLUMN_NAME, c.DATA_TYPE, c.EXTRA
FROM information_schema.TABLES t
JOIN information_schema.COLUMNS c ON BINARY t.TABLE_SCHEMA = BINARY c.TABLE_SCHEMA
 AND BINARY t.TABLE_NAME = BINARY c.TABLE_NAME
WHERE t.TABLE_SCHEMA = ? AND t.TABLE_NAME = ? AND BINARY t.TABLE_SCHEMA = BINARY ?
 AND BINARY t.TABLE_NAME = BINARY ? AND FIND_IN_SET('select', c.PRIVILEGES) > 0
 AND ((t.TABLE_TYPE = 'BASE TABLE' AND t.ENGINE = 'InnoDB') OR t.TABLE_TYPE = 'VIEW')`

// attgenerated was introduced in PostgreSQL 12. Whole-row JSON lookup also
// works on older catalogs, where generated columns do not exist.
const postgresQueryColumns = `SELECT a.attname::text, ty.typname::text, COALESCE(pg_catalog.to_jsonb(a)->>'attgenerated', '')
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid
JOIN pg_catalog.pg_type ty ON ty.oid = a.atttypid
WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('r','v')
 AND a.attnum > 0 AND NOT a.attisdropped AND ty.typnamespace = 'pg_catalog'::pg_catalog.regnamespace
 AND pg_catalog.has_column_privilege(c.oid, a.attnum, 'SELECT')`

func (s *querySpec) verifyTables(ctx context.Context, tx *sql.Tx) error {
	for _, b := range s.bindings {
		t := b.table
		var rows *sql.Rows
		var err error
		if s.mysql {
			rows, err = tx.QueryContext(ctx, mysqlQueryColumns,
				t.Schema, t.Name, t.Schema, t.Name)
		} else {
			rows, err = tx.QueryContext(ctx, postgresQueryColumns, t.Schema, t.Name)
		}
		if err != nil {
			return queryFailure(ctx, err, "query_schema_not_allowed")
		}
		err = s.verifyColumnTypes(rows, t)
		rows.Close()
		if err != nil {
			return queryFailure(ctx, err, "query_schema_not_allowed")
		}
	}
	return nil
}

type queryColumnRows interface {
	Next() bool
	Scan(...any) error
	Err() error
}

func readQueryColumns(rows queryColumnRows, mysql bool) ([]column, error) {
	return readQueryColumnsWithJSON(rows, mysql, nil)
}

func readQueryColumnsWithJSON(rows queryColumnRows, mysql bool, jsonKeys map[string][]string) ([]column, error) {
	allowed := queryPostgresTypes
	if mysql {
		allowed = queryMySQLTypes
	}
	n := 0
	columns := make([]column, 0)
	for rows.Next() {
		n++
		var name, typ, extra string
		if n > 2000 || rows.Scan(&name, &typ, &extra) != nil {
			return nil, queryError("query_schema_not_allowed")
		}
		if (slices.Contains(allowed, typ) || rowJsonType(typ) && len(jsonKeys[name]) > 0) && ((!mysql && extra == "") ||
			(mysql && !strings.Contains(strings.ToUpper(extra), "GENERATED"))) {
			columns = append(columns, column{Name: name, Type: typ})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, queryError("query_schema_not_allowed")
	}
	return columns, nil
}

// readAllQueryColumns reads every catalog row returned by the query-columns
// SQL without the scalar whitelist, but still excluding generated columns.
// It validates configured JSON projections and virtual-field sources.
func readAllQueryColumns(rows queryColumnRows, mysql bool) ([]column, error) {
	n := 0
	columns := make([]column, 0)
	for rows.Next() {
		n++
		var name, typ, extra string
		if n > 2000 || rows.Scan(&name, &typ, &extra) != nil {
			return nil, queryError("query_schema_not_allowed")
		}
		if (!mysql && extra == "") || (mysql && !strings.Contains(strings.ToUpper(extra), "GENERATED")) {
			columns = append(columns, column{Name: name, Type: typ})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, queryError("query_schema_not_allowed")
	}
	return columns, nil
}

func (s *querySpec) verifyColumnTypes(rows *sql.Rows, t table) error {
	columns, err := readQueryColumnsWithJSON(rows, s.mysql, t.JSONKeys)
	if err != nil {
		return err
	}
	seen := make(map[columnRef]bool, len(columns))
	for _, col := range columns {
		if len(t.JSONKeys[col.Name]) > 0 && !rowJsonType(col.Type) {
			return queryError("query_schema_not_allowed")
		}
		seen[columnRef{t.Schema, t.Name, col.Name}] = true
	}
	for ref := range s.refs {
		if ref.Schema == t.Schema && ref.Table == t.Name && !seen[ref] {
			return queryError("query_schema_not_allowed")
		}
	}
	return nil
}

func (s *querySpec) run(ctx context.Context, tx *sql.Tx) (*datasource.QueryResult, error) {
	stmt, explain := "SET LOCAL statement_timeout = '2500ms'", "EXPLAIN (FORMAT JSON) "
	if s.mysql {
		stmt, explain = "SET SESSION max_execution_time = 2500", "EXPLAIN FORMAT=JSON "
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		var serverErr *mysqlDriver.MySQLError
		if !s.mysql || !errors.As(err, &serverErr) || serverErr.Number != 1193 {
			return nil, queryFailure(ctx, err, "query_connection_failed")
		}
		// MariaDB uses seconds and a different session variable. Do not
		// continue on servers where a statement timeout cannot be installed.
		var version string
		if err := tx.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version); err != nil || !strings.Contains(version, "MariaDB") {
			return nil, queryFailure(ctx, err, "query_connection_failed")
		}
		if _, err := tx.ExecContext(ctx, "SET SESSION max_statement_time = 2.5"); err != nil {
			return nil, queryFailure(ctx, err, "query_connection_failed")
		}
	}
	if !s.mysql {
		if _, err := tx.ExecContext(ctx, "SET LOCAL search_path = pg_catalog"); err != nil {
			return nil, queryFailure(ctx, err, "query_connection_failed")
		}
	}
	if err := s.verifyTables(ctx, tx); err != nil {
		return nil, err
	}
	planCtx, cancelPlan := context.WithTimeout(ctx, 2500*time.Millisecond)
	var plan string
	err := tx.QueryRowContext(planCtx, explain+s.text).Scan(&plan)
	if err != nil {
		err = queryFailure(planCtx, err, "query_plan_failed")
	}
	cancelPlan()
	if err != nil {
		return nil, err
	}
	if !queryPlanAllowed(s.mysql, plan) {
		return nil, queryError("query_plan_too_expensive")
	}
	// EXPLAIN opens the relations without requiring table-wide SELECT privileges.
	// Recheck their catalog definitions in the same transaction after planning.
	// Explicitly selected views are DBA-trusted objects, including their definer,
	// row filters, functions, and underlying relations. Never discover/authorize
	// underlying tables implicitly or rely on the view type alone for isolation.
	if err := s.verifyTables(ctx, tx); err != nil {
		return nil, err
	}
	runCtx, cancelRun := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancelRun()
	rows, err := tx.QueryContext(runCtx, s.text)
	if err != nil {
		return nil, queryFailure(runCtx, err, "query_execution_failed")
	}
	defer rows.Close()
	return s.collect(runCtx, rows)
}

func queryPlanAllowed(mysql bool, text string) bool {
	if len(text) > 128<<10 {
		return false
	}
	var root any
	if err := json.Unmarshal([]byte(text), &root); err != nil {
		return false
	}
	if mysql {
		doc, ok := root.(map[string]any)
		if !ok {
			return false
		}
		block, ok := doc["query_block"].(map[string]any)
		if !ok {
			return false
		}
		work := 0.0
		nodes := 0
		var walk func(any, int) bool
		walk = func(value any, depth int) bool {
			nodes++
			if nodes > 512 || depth > 24 {
				return false
			}
			switch x := value.(type) {
			case map[string]any:
				for key, child := range x {
					switch key {
					case "rows_examined_per_scan", "rows_produced_per_join", "rows", "query_cost":
						var n float64
						switch v := child.(type) {
						case float64:
							n = v
						case string:
							var err error
							if n, err = strconv.ParseFloat(v, 64); err != nil {
								return false
							}
						default:
							return false
						}
						if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n > 100_000 {
							return false
						}
						if key != "query_cost" {
							work += n
						}
					}
					if !walk(child, depth+1) {
						return false
					}
				}
			case []any:
				for _, item := range x {
					if !walk(item, depth+1) {
						return false
					}
				}
			}
			return true
		}
		return walk(block, 0) && work > 0 && work <= 200_000
	}
	docs, ok := root.([]any)
	if !ok || len(docs) != 1 {
		return false
	}
	doc, ok := docs[0].(map[string]any)
	if !ok {
		return false
	}
	nodes := 0
	var visit func(any, int) bool
	visit = func(value any, depth int) bool {
		obj, ok := value.(map[string]any)
		if !ok || depth > 16 || nodes > 64 {
			return false
		}
		nodes++
		cost, ok := obj["Total Cost"].(float64)
		if !ok || cost < 0 || cost > 25_000 {
			return false
		}
		if raw, hasChildren := obj["Plans"]; hasChildren {
			children, ok := raw.([]any)
			if !ok {
				return false
			}
			for _, child := range children {
				if !visit(child, depth+1) {
					return false
				}
			}
		}
		return true
	}
	return visit(doc["Plan"], 0)
}

type queryCell struct {
	value     any
	truncated bool
	jsonKeys  []string
}

func boundedQueryCell[T ~string | ~[]byte](cell *queryCell, v T) error {
	if len(v) > maxQueryCell {
		end := maxQueryCell
		for end > 0 && !utf8.RuneStart(v[end]) {
			end--
		}
		v = v[:end]
		cell.truncated = true
	}
	value := string(v)
	if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return queryError("query_result_not_allowed")
	}
	cell.value = value
	return nil
}

func (c *queryCell) Scan(src any) error {
	*c = queryCell{jsonKeys: c.jsonKeys}
	if len(c.jsonKeys) > 0 && src != nil {
		text, err := selectedJSONText(src, c.jsonKeys)
		if err != nil || len(text) > maxQueryCell {
			return queryError("query_result_not_allowed")
		}
		c.value = json.RawMessage(text)
		return nil
	}
	switch v := src.(type) {
	case nil:
		return nil
	case string:
		return boundedQueryCell(c, v)
	case []byte:
		return boundedQueryCell(c, v)
	case int64:
		c.value = strconv.FormatInt(v, 10)
	case uint64:
		c.value = strconv.FormatUint(v, 10)
	case float64:
		c.value = strconv.FormatFloat(v, 'g', -1, 64)
	case bool:
		c.value = strconv.FormatBool(v)
	case time.Time:
		c.value = v.Format(time.RFC3339Nano)
	default:
		return queryError("query_result_not_allowed")
	}
	return nil
}

func (s *querySpec) collect(ctx context.Context, rows *sql.Rows) (*datasource.QueryResult, error) {
	names, err := rows.Columns()
	if err != nil || !slices.Equal(names, s.labels) {
		return nil, queryFailure(ctx, err, "query_result_not_allowed")
	}
	result := &datasource.QueryResult{SQL: s.text, Columns: names, Rows: make([][]any, 0), Scope: make([]string, 0)}
	for _, b := range s.bindings {
		if label := b.table.label(); !slices.Contains(result.Scope, label) {
			result.Scope = append(result.Scope, label)
		}
	}
	metadata, err := json.Marshal(result)
	if err != nil {
		return nil, queryError("query_result_not_allowed")
	}
	used := len(metadata)
	cells := make([]queryCell, len(names))
	dst := make([]any, len(names))
	for i := range dst {
		cells[i].jsonKeys = s.jsonColumns[names[i]]
		dst[i] = &cells[i]
	}
	for rows.Next() {
		if len(result.Rows) >= s.limit {
			result.Truncated = true
			break
		}
		if err := rows.Scan(dst...); err != nil {
			return nil, queryFailure(ctx, err, "query_result_not_allowed")
		}
		row := make([]any, len(names))
		for i, cell := range cells {
			result.Truncated = result.Truncated || cell.truncated
			row[i] = cell.value
		}
		encoded, err := json.Marshal(row)
		if err != nil || used+len(encoded)+1 > maxQueryBytes {
			result.Truncated = true
			break
		}
		used += len(encoded) + 1
		result.Rows = append(result.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, queryFailure(ctx, err, "query_execution_failed")
	}
	result.Truncated = result.Truncated || (s.capped && len(result.Rows) == s.limit)
	return result, nil
}
