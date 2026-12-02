package dbdictionary

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func testQueryEndpoint() endpoint {
	return endpoint{
		Database: "app",
		Tables: []table{
			{Schema: "app", Name: "orders", Columns: []string{"id", "customer_id", "amount", "status", "api_token"}},
			{Schema: "app", Name: "customers", Columns: []string{"id", "name"}},
		},
		Relationships: []relationship{{From: columnRef{"app", "orders", "customer_id"}, To: columnRef{"app", "customers", "id"}}},
	}
}

func TestReadQueryColumnsExcludesUnsupportedAndGeneratedFields(t *testing.T) {
	for _, mysql := range []bool{false, true} {
		t.Run(map[bool]string{false: "postgres", true: "mysql"}[mysql], func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			types := []string{"int8", "bytea", "_text", "timestamp", "bool", "int4", "custom"}
			generated := "s"
			if mysql {
				types = []string{"bigint", "blob", "json", "datetime", "tinyint", "int", "geometry"}
				generated = "STORED GENERATED"
			}
			mock.ExpectQuery("catalog").WillReturnRows(sqlmock.NewRows([]string{"name", "type", "extra"}).
				AddRow("id", types[0], "").
				AddRow("address", types[1], "").
				AddRow("items", types[2], "").
				AddRow("lastupdate", types[3], "").
				AddRow("isonline", types[4], "").
				AddRow("computed", types[5], generated).
				AddRow("custom_value", types[6], ""))
			rows, err := db.Query("catalog")
			require.NoError(t, err)
			defer rows.Close()
			columns, err := readQueryColumns(rows, mysql)
			require.NoError(t, err)
			require.Equal(t, []column{
				{Name: "id", Type: types[0]}, {Name: "lastupdate", Type: types[3]}, {Name: "isonline", Type: types[4]},
			}, columns)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestReadQueryColumnsRejectsIncompleteCatalog(t *testing.T) {
	for _, malformed := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty", true: "scan error"}[malformed], func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			fixture := sqlmock.NewRows([]string{"name", "type", "extra"})
			if malformed {
				fixture.AddRow("id", nil, "")
			}
			mock.ExpectQuery("catalog").WillReturnRows(fixture)
			rows, err := db.Query("catalog")
			require.NoError(t, err)
			defer rows.Close()
			columns, err := readQueryColumns(rows, false)
			require.EqualError(t, err, "query_schema_not_allowed")
			require.Nil(t, columns)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestGuardedQueryCompilesBothDialects(t *testing.T) {
	for _, mysql := range []bool{false, true} {
		t.Run(map[bool]string{false: "postgres", true: "mysql"}[mysql], func(t *testing.T) {
			e := testQueryEndpoint()
			spec, err := prepareDictionaryQuery(mysql, e, `
				SELECT c.name, SUM(o.amount) AS total, COUNT(*) AS n
				FROM app.orders o LEFT JOIN app.customers c ON o.customer_id = c.id
				WHERE o.status IN ('closed', 'shipped') AND o.amount > 0
				GROUP BY c.name HAVING SUM(o.amount) > 10 ORDER BY total DESC LIMIT 1000;
			`)
			require.NoError(t, err)
			require.Equal(t, []string{"name", "total", "n"}, spec.labels)
			require.True(t, spec.capped)
			require.True(t, strings.HasSuffix(spec.text, " LIMIT 100"))
			require.Len(t, spec.refs, 5)

			star, err := prepareDictionaryQuery(mysql, e, "SELECT o.* FROM orders o LIMIT 3")
			require.NoError(t, err)
			require.Equal(t, []string{"id", "customer_id", "amount", "status"}, star.labels)
			require.NotContains(t, star.text, "*")
			require.NotContains(t, star.text, "api_token")
			require.False(t, star.capped)

			qualified, err := prepareDictionaryQuery(mysql, e, "SELECT DISTINCT app.orders.id FROM app.orders ORDER BY id")
			require.NoError(t, err)
			require.Contains(t, qualified.text, "SELECT DISTINCT ")
		})
	}
}

func TestGuardedQueryRejectsUnapprovedExpressionsAndStatements(t *testing.T) {
	both := []string{
		"SELECT api_token AS id FROM orders",
		"SELECT unknown_col FROM orders",
		"SELECT id FROM orders WHERE unknown_col IS NULL",
		"SELECT id FROM orders WHERE api_token IS NOT NULL",
		"SELECT count(*) FROM orders GROUP BY api_token",
		"SELECT count(*) FROM orders HAVING MAX(api_token) IS NOT NULL",
		"SELECT id FROM orders ORDER BY api_token",
		"SELECT id FROM orders ORDER BY 1",
		"SELECT id FROM other.orders",
		"SELECT o.id FROM orders x",
		"SELECT o.id FROM orders o WHERE app.orders.id = 1",
		"SELECT orderz.* FROM orders",
		"SELECT o.id FROM orders o JOIN customers c ON o.id = c.id",
		"SELECT o.id FROM orders o JOIN customers c ON o.customer_id = c.id OR o.id = c.id",
		"SELECT o.id FROM orders o JOIN customers c ON o.customer_id = c.api_token",
		"SELECT id FROM orders JOIN customers USING (id)",
		"SELECT o.id FROM orders o, customers c",
		"SELECT id FROM orders LIMIT 10 OFFSET 1",
		"SELECT id FROM orders UNION SELECT id FROM customers",
		"SELECT id FROM orders; SELECT id FROM customers",
		"SELECT id FROM orders FOR UPDATE",
		"WITH a AS (SELECT id FROM orders) SELECT id FROM a",
		"SELECT id FROM (SELECT id FROM orders) as d",
		"SELECT id FROM orders WHERE id IN (SELECT id FROM customers)",
		"SELECT id FROM orders WHERE id = (SELECT id FROM customers)",
		"SELECT COUNT(*) OVER () FROM orders",
		"SELECT VERSION() FROM orders",
		"SELECT id FROM orders LIMIT unknown_col",
	}
	pgOnly := []string{
		"SELECT id INTO result FROM orders",
		"SELECT count(*) FILTER (WHERE api_token IS NOT NULL) FROM orders",
		"SELECT id FROM orders FETCH FIRST 5 ROWS WITH TIES",
		"SELECT id FROM orders ORDER BY id USING >",
		"SELECT id FROM orders ORDER BY id NULLS FIRST",
		"SELECT id::text FROM orders",
		"SELECT DISTINCT ON (api_token) id FROM orders",
	}
	mysqlOnly := []string{
		"SELECT id FROM orders LOCK IN SHARE MODE",
		"SELECT id INTO @variable FROM orders",
		"SELECT id FROM orders INTO OUTFILE 'disallowed-output'",
		"SELECT @@version FROM orders",
		"SELECT @counter FROM orders",
		"SELECT SQL_CALC_FOUND_ROWS id FROM orders",
		"SELECT id FROM orders USE INDEX (idx)",
		"SELECT /*+ NO_RANGE_OPTIMIZATION(orders) */ id FROM orders",
		"SELECT id FROM orders /*! LIMIT 3 */",
		"SELECT id FROM orders GROUP BY id WITH ROLLUP",
	}
	for _, mysql := range []bool{false, true} {
		dialect := map[bool]string{false: "postgres", true: "mysql"}[mysql]
		queries := append(append([]string(nil), both...), map[bool][]string{false: pgOnly, true: mysqlOnly}[mysql]...)
		for _, query := range queries {
			t.Run(dialect+"/"+query, func(t *testing.T) {
				spec, err := prepareDictionaryQuery(mysql, testQueryEndpoint(), query)
				require.Nil(t, spec)
				var safe *QueryError
				require.ErrorAs(t, err, &safe)
				require.NotContains(t, safe.Error(), query)
			})
		}
	}
}

func TestGuardedQueryRestrictsSelectedResources(t *testing.T) {
	// Only the orders table is part of the selected endpoint; references to
	// anything else must fail parsing before a connection is opened.
	e := testQueryEndpoint()
	e.Tables = []table{{Schema: "app", Name: "orders", Columns: []string{"id", "customer_id", "amount", "status", "api_token"}}}
	for _, sqlText := range []string{
		"SELECT id FROM app.customers",
		"SELECT o.id FROM orders o JOIN customers c ON o.customer_id=c.id",
	} {
		spec, err := prepareDictionaryQuery(false, e, sqlText)
		require.Nil(t, spec)
		require.EqualError(t, err, "table_not_allowed")
	}
}

func TestGuardedQueryAppliesSyncSensitiveColumnRules(t *testing.T) {
	for _, mysql := range []bool{false, true} {
		e := endpoint{Tables: []table{{
			Schema: "app", Name: "orders",
			Columns: []string{"id", "authorization", "access_key", "card_number", "socialsecurity"},
		}}}
		for _, name := range e.Tables[0].Columns[1:] {
			_, err := prepareDictionaryQuery(mysql, e, "SELECT "+name+" FROM app.orders")
			require.Error(t, err, name)
		}
		spec, err := prepareDictionaryQuery(mysql, e, "SELECT * FROM app.orders")
		require.NoError(t, err)
		require.Equal(t, []string{"id"}, spec.labels)
	}
}

func TestGuardedQueryCostChecksEntirePlan(t *testing.T) {
	const pgCheap = `[{"Plan":{"Total Cost":19,"Plans":[{"Total Cost":165}]}}]`
	const pgHiddenCost = `[{"Plan":{"Total Cost":19,"Plans":[{"Total Cost":900000}]}}]`
	const mysqlCheap = `{"query_block":{"cost_info":{"query_cost":"10.00"},"table":{"rows_examined_per_scan":10,"rows_produced_per_join":4}}}`
	const mysqlJoin = `{"query_block":{"nested_loop":[{"table":{"rows_examined_per_scan":2000}},{"table":{"rows_examined_per_scan":2000,"rows_produced_per_join":4000000}}]}}`
	require.True(t, queryPlanAllowed(false, pgCheap))
	require.True(t, queryPlanAllowed(true, mysqlCheap))
	require.False(t, queryPlanAllowed(false, pgHiddenCost))
	require.False(t, queryPlanAllowed(true, mysqlJoin))
	require.False(t, queryPlanAllowed(true, `{"query_block":{"table":{"rows_examined_per_scan":"NaN"}}}`))
	require.False(t, queryPlanAllowed(false, `[{"Plan":{"Total Cost":1,"Plans":[{}]}}]`))
	require.False(t, queryPlanAllowed(true, `{"query_block":{"table":{}}}`))
}

func TestGuardedQueryExpensivePlanPreventsExecution(t *testing.T) {
	spec, err := prepareDictionaryQuery(false, testQueryEndpoint(), "SELECT id FROM orders")
	require.NoError(t, err)
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectBegin()
	tx, err := db.Begin()
	require.NoError(t, err)
	mock.ExpectExec("SET LOCAL statement_timeout").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("SET LOCAL search_path").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT a.attname").WithArgs("app", "orders").
		WillReturnRows(sqlmock.NewRows([]string{"name", "type", "extra"}).AddRow("id", "int8", ""))
	mock.ExpectQuery(regexp.QuoteMeta("EXPLAIN (FORMAT JSON) " + spec.text)).
		WillReturnRows(sqlmock.NewRows([]string{"QUERY PLAN"}).AddRow(`[{"Plan":{"Total Cost":100000}}]`))
	mock.ExpectRollback()
	result, err := spec.run(context.Background(), tx)
	require.Nil(t, result)
	require.EqualError(t, err, "query_plan_too_expensive")
	require.NoError(t, tx.Rollback())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGuardedQueryResultsBoundedAndRedactedErrors(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	spec, err := prepareDictionaryQuery(false, testQueryEndpoint(), "SELECT status FROM orders LIMIT 100")
	require.NoError(t, err)
	fixture := sqlmock.NewRows([]string{"status"}).
		AddRow(nil).
		AddRow("").
		AddRow(strings.Repeat("界", maxQueryCell)).
		AddRow(strings.Repeat("<", maxQueryCell)).
		AddRow(strings.Repeat("<", maxQueryCell)).
		AddRow(strings.Repeat("<", maxQueryCell))
	mock.ExpectQuery("result").WillReturnRows(fixture)
	rows, err := db.Query("result")
	require.NoError(t, err)
	defer rows.Close()
	res, err := spec.collect(context.Background(), rows)
	require.NoError(t, err)
	require.True(t, res.Truncated)
	require.Equal(t, []string{"app.orders"}, res.Scope)
	require.Nil(t, res.Rows[0][0])
	require.Equal(t, "", res.Rows[1][0])
	require.Len(t, res.Rows[2][0].(string), maxQueryCell-1)
	data, err := json.Marshal(res)
	require.NoError(t, err)
	require.LessOrEqual(t, len(data), maxQueryBytes)
	require.Len(t, res.Rows, 5)
	require.EqualError(t, queryFailure(context.Background(), errors.New("private upstream error"), "query_plan_failed"), "query_plan_failed")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGuardedMySQLExecutesOnlyCanonicalSQLAfterPlan(t *testing.T) {
	spec, err := prepareDictionaryQuery(true, testQueryEndpoint(), "SELECT id FROM orders /* ignored comment */ LIMIT 1")
	require.NoError(t, err)
	require.NotContains(t, spec.text, "comment")
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectBegin()
	tx, err := db.Begin()
	require.NoError(t, err)
	mock.ExpectExec("SET SESSION max_execution_time").WillReturnResult(sqlmock.NewResult(0, 0))
	expectCatalog := func() {
		mock.ExpectQuery("SELECT c.COLUMN_NAME").WithArgs("app", "orders", "app", "orders").
			WillReturnRows(sqlmock.NewRows([]string{"name", "type", "extra"}).
				AddRow("id", "bigint", "auto_increment"))
	}

	expectCatalog()
	mock.ExpectQuery(regexp.QuoteMeta("EXPLAIN FORMAT=JSON " + spec.text)).
		WillReturnRows(sqlmock.NewRows([]string{"EXPLAIN"}).
			AddRow(`{"query_block":{"table":{"rows_examined_per_scan":1,"rows_produced_per_join":1}}}`))
	expectCatalog()
	mock.ExpectQuery(regexp.QuoteMeta(spec.text)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(12))
	mock.ExpectRollback()
	result, err := spec.run(context.Background(), tx)
	require.NoError(t, err)
	require.Equal(t, spec.text, result.SQL)
	require.Equal(t, [][]any{{"12"}}, result.Rows)
	require.False(t, result.Truncated)
	require.NoError(t, tx.Rollback())
	require.NoError(t, mock.ExpectationsWereMet())
}
