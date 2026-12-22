package dbdictionary

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
)

func postgresConfig(e endpoint, password string) (*pgx.ConnConfig, error) {
	sslMode := "disable"
	if e.TLS {
		// Equivalent to libpq sslmode=require: traffic is encrypted with a
		// modern TLS floor, but internal deployments commonly use self-signed
		// certificates, so the chain/name is not pinned.
		sslMode = "require"
	}
	cfg, err := pgx.ParseConfig("host=localhost port=5432 user=dictionary dbname=dictionary sslmode=" + sslMode + " target_session_attrs=any")
	if err != nil {
		return nil, errors.New("could not initialize PostgreSQL client")
	}
	address, _ := netip.ParseAddrPort(e.Address)
	cfg.Host, cfg.Port = address.Addr().String(), address.Port()
	cfg.Database, cfg.User, cfg.Password = e.Database, e.Username, password
	cfg.ConnectTimeout = 5 * time.Second
	cfg.SSLNegotiation = "postgres"
	if e.TLS {
		cfg.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true} //nolint:gosec // internal self-signed database certificates, see sslmode=require above
	} else {
		cfg.TLSConfig = nil
	}
	cfg.Fallbacks = nil
	cfg.RuntimeParams = map[string]string{
		"application_name": "weknora_dictionary", "search_path": "pg_catalog",
		"default_transaction_read_only": "on", "statement_timeout": "3000",
	}
	cfg.DialFunc = pinnedDial(address.String())
	return cfg, nil
}

// postgresDiscoverTables lists every non-system relation the account can
// SELECT, with columns ordered by their catalog position. System schemas and
// ungranted columns are filtered inside the database, so introspection only
// ever reveals what the account could already read.
const postgresDiscoverTables = `SELECT n.nspname, c.relname, a.attname,
	CASE WHEN nt.nspname = 'pg_catalog' THEN ty.typname::text ELSE 'custom' END
	FROM pg_catalog.pg_namespace n
	JOIN pg_catalog.pg_class c ON c.relnamespace = n.oid
	JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid
	JOIN pg_catalog.pg_type ty ON ty.oid = a.atttypid
	JOIN pg_catalog.pg_namespace nt ON nt.oid = ty.typnamespace
	WHERE c.relkind IN ('r','p','v','m')
	  AND a.attnum > 0 AND NOT a.attisdropped
	  AND n.nspname NOT LIKE 'pg\_%' AND n.nspname <> 'information_schema'
	  AND has_schema_privilege(n.oid, 'USAGE')
	  AND has_column_privilege(c.oid, a.attnum, 'SELECT')
	ORDER BY n.nspname, c.relname, a.attnum`

func scanTables(rows queryColumnRows) ([]table, error) {
	var tables []table
	index := map[string]int{}
	columnCount := map[string]int{}
	for rows.Next() {
		var schema, name, column, kind string
		if err := rows.Scan(&schema, &name, &column, &kind); err != nil {
			return nil, errors.New("database catalog scan failed")
		}
		key := schema + "." + name
		pos, ok := index[key]
		if !ok {
			if len(tables) >= maxDiscoveredTables {
				return nil, errors.New("database schema exceeds the supported table limit")
			}
			tables = append(tables, table{Schema: schema, Name: name, ColumnTypes: map[string]string{}})
			pos = len(tables) - 1
			index[key] = pos
		}
		if columnCount[key] >= maxDiscoveredColumns {
			continue
		}
		columnCount[key]++
		tables[pos].Columns = append(tables[pos].Columns, column)
		tables[pos].ColumnTypes[column] = kind
	}
	if err := rows.Err(); err != nil {
		return nil, errors.New("database catalog read did not complete")
	}
	return tables, nil
}

func openPostgres(ctx context.Context, e endpoint, password string) (catalog, error) {
	cfg, err := postgresConfig(e, password)
	if err != nil {
		return catalog{}, err
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return catalog{}, errors.New("PostgreSQL connection failed; check host, SSRF allowlist, TLS setting and credentials")
	}
	return catalog{
		tables: func(ctx context.Context) ([]table, error) {
			rows, err := conn.Query(ctx, postgresDiscoverTables)
			if err != nil {
				return nil, errors.New("PostgreSQL catalog query failed")
			}
			return scanTables(rows)
		},
		columns: func(ctx context.Context, t table) ([]column, error) { return loadPostgresColumns(ctx, conn, t) },
		foreignKeys: func(ctx context.Context) ([]relationship, error) {
			rows, err := conn.Query(ctx, postgresForeignKeys)
			if err != nil {
				return nil, fmt.Errorf("PostgreSQL foreign key inspection failed: %w", err)
			}
			defer rows.Close()
			return readForeignKeys(rows)
		},
		queryColumns: func(ctx context.Context, t table) ([]column, error) {
			rows, err := conn.Query(ctx, postgresQueryColumns, t.Schema, t.Name)
			if err != nil {
				return nil, fmt.Errorf("PostgreSQL query catalog inspection failed: %w", err)
			}
			defer rows.Close()
			return readQueryColumns(rows, false)
		},
		columnTypes: func(ctx context.Context, t table) ([]column, error) {
			rows, err := conn.Query(ctx, postgresQueryColumns, t.Schema, t.Name)
			if err != nil {
				return nil, fmt.Errorf("PostgreSQL query catalog inspection failed: %w", err)
			}
			defer rows.Close()
			return readAllQueryColumns(rows, false)
		},
		close: func() { closeConnection(conn) },
	}, nil
}

func closeConnection(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = conn.Close(ctx)
}

const postgresColumns = `SELECT a.attname::text, CASE WHEN nt.nspname = 'pg_catalog' THEN ty.typname::text ELSE 'custom' END
	FROM pg_namespace n JOIN pg_class c ON c.relnamespace = n.oid
	JOIN pg_attribute a ON a.attrelid = c.oid
	JOIN pg_type ty ON ty.oid = a.atttypid JOIN pg_namespace nt ON nt.oid = ty.typnamespace
	WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('r','p','v','m')
	AND a.attnum > 0 AND NOT a.attisdropped AND a.attname::text = ANY($3::text[])
	AND has_schema_privilege(n.oid, 'USAGE') AND has_column_privilege(c.oid, a.attnum, 'SELECT')
	ORDER BY a.attnum`

func loadPostgresColumns(ctx context.Context, conn *pgx.Conn, t table) ([]column, error) {
	rows, err := conn.Query(ctx, postgresColumns, t.Schema, t.Name, t.Columns)
	if err != nil {
		return nil, errors.New("PostgreSQL catalog query failed")
	}
	cols, err := pgx.CollectRows(rows, pgx.RowToStructByPos[column])
	if err != nil {
		return nil, errors.New("PostgreSQL could not read catalog metadata")
	}
	return cols, nil
}
