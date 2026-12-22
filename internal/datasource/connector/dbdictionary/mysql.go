package dbdictionary

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/go-sql-driver/mysql"
)

// mysqlTLSConfigName is a skip-verify TLS profile registered once with the
// driver. Internal deployments commonly use self-signed certificates, so the
// checkbox guarantees encryption without requiring a managed trust store.
const mysqlTLSConfigName = "weknora-skip-verify"

func init() {
	_ = mysql.RegisterTLSConfig(mysqlTLSConfigName, &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, //nolint:gosec // internal self-signed database certificates; connection still encrypted
	})
}

// mysqlSystemSchemas are never exposed as knowledge sources.
var mysqlSystemSchemas = map[string]bool{
	"mysql": true, "sys": true, "information_schema": true, "performance_schema": true,
}

func openMySQL(ctx context.Context, e endpoint, password string) (catalog, error) {
	cfg := mysqlConfig(e, password)
	driver, err := mysql.NewConnector(cfg)
	if err != nil {
		return catalog{}, errors.New("could not initialize MySQL client")
	}
	db := sql.OpenDB(driver)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		_ = db.Close()
		return catalog{}, errors.New("MySQL read-only connection failed; check host, SSRF allowlist, TLS setting and credentials")
	}
	return catalog{
		tables: func(ctx context.Context) ([]table, error) {
			return discoverMySQLTables(ctx, tx, e.Database)
		},
		columns: func(ctx context.Context, t table) ([]column, error) { return loadMySQLColumns(ctx, tx, t) },
		foreignKeys: func(ctx context.Context) ([]relationship, error) {
			rows, err := tx.QueryContext(ctx, mysqlForeignKeys)
			if err != nil {
				return nil, fmt.Errorf("MySQL foreign key inspection failed: %w", err)
			}
			defer rows.Close()
			return readForeignKeys(rows)
		},
		queryColumns: func(ctx context.Context, t table) ([]column, error) {
			rows, err := tx.QueryContext(ctx, mysqlQueryColumns, t.Schema, t.Name, t.Schema, t.Name)
			if err != nil {
				return nil, fmt.Errorf("MySQL query catalog inspection failed: %w", err)
			}
			defer rows.Close()
			return readQueryColumns(rows, true)
		},
		columnTypes: func(ctx context.Context, t table) ([]column, error) {
			rows, err := tx.QueryContext(ctx, mysqlQueryColumns, t.Schema, t.Name, t.Schema, t.Name)
			if err != nil {
				return nil, fmt.Errorf("MySQL query catalog inspection failed: %w", err)
			}
			defer rows.Close()
			return readAllQueryColumns(rows, true)
		},
		close: func() { _ = tx.Rollback(); _ = db.Close() },
	}, nil
}

// discoverMySQLTables lists every table in the selected database whose
// columns the account holds SELECT privileges on, in catalog order.
func discoverMySQLTables(ctx context.Context, tx *sql.Tx, database string) ([]table, error) {
	if mysqlSystemSchemas[strings.ToLower(database)] {
		return nil, errors.New("MySQL system databases cannot be knowledge sources")
	}
	rows, err := tx.QueryContext(ctx, `SELECT TABLE_NAME, COLUMN_NAME, DATA_TYPE
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND FIND_IN_SET('select', PRIVILEGES) > 0
		ORDER BY TABLE_NAME, ORDINAL_POSITION`)
	if err != nil {
		return nil, errors.New("MySQL catalog query failed")
	}
	defer rows.Close()
	var tables []table
	index := map[string]int{}
	for rows.Next() {
		var name, column, kind string
		if err := rows.Scan(&name, &column, &kind); err != nil {
			return nil, errors.New("MySQL catalog scan failed")
		}
		pos, ok := index[name]
		if !ok {
			if len(tables) >= maxDiscoveredTables {
				return nil, errors.New("database schema exceeds the supported table limit")
			}
			tables = append(tables, table{Schema: database, Name: name, ColumnTypes: map[string]string{}})
			pos = len(tables) - 1
			index[name] = pos
		}
		if len(tables[pos].Columns) >= maxDiscoveredColumns {
			continue
		}
		tables[pos].Columns = append(tables[pos].Columns, column)
		tables[pos].ColumnTypes[column] = kind
	}
	if err := rows.Err(); err != nil {
		return nil, errors.New("MySQL catalog read did not complete")
	}
	return tables, nil
}

// Case-insensitive catalog collations must not expand an exact match.
// DATA_TYPE omits column defaults and values embedded in ENUM/SET declarations.
const mysqlColumns = `SELECT COLUMN_NAME, DATA_TYPE
	FROM information_schema.COLUMNS
	WHERE TABLE_SCHEMA = ? AND BINARY TABLE_SCHEMA = BINARY ?
	AND TABLE_NAME = ? AND BINARY TABLE_NAME = BINARY ?
	AND FIND_IN_SET('select', PRIVILEGES) > 0
	AND BINARY COLUMN_NAME IN (`

var mysqlType = regexp.MustCompile(`^[a-z][a-z0-9_ ]{0,63}$`)

func loadMySQLColumns(ctx context.Context, tx *sql.Tx, t table) ([]column, error) {
	params := make([]any, 0, 4+len(t.Columns))
	params = append(params, t.Schema, t.Schema, t.Name, t.Name)
	for _, name := range t.Columns {
		params = append(params, name)
	}
	query := mysqlColumns + strings.Repeat("BINARY ?, ", len(t.Columns)-1) + "BINARY ?) ORDER BY ORDINAL_POSITION"
	rows, err := tx.QueryContext(ctx, query, params...)
	if err != nil {
		return nil, errors.New("MySQL catalog query failed")
	}
	defer rows.Close()
	var columns []column
	for rows.Next() {
		var c column
		if err := rows.Scan(&c.Name, &c.Type); err != nil {
			return nil, errors.New("MySQL catalog could not read metadata")
		}
		if !mysqlType.MatchString(c.Type) {
			c.Type = "custom"
		}
		columns = append(columns, c)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.New("MySQL catalog read did not complete")
	}
	return columns, nil
}
