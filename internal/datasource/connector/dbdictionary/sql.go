package dbdictionary

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/stdlib"
)

func (c *Connector) isMySQL() bool {
	return c.kind == types.ConnectorTypeMySQLDictionary || c.kind == types.ConnectorTypeMySQLDatabase
}

func mysqlConfig(e endpoint, password string) *mysql.Config {
	cfg := mysql.NewConfig()
	cfg.Net, cfg.Addr, cfg.DBName = "tcp", e.Address, e.Database
	cfg.User, cfg.Passwd = e.Username, password
	if e.TLS {
		cfg.TLSConfig = mysqlTLSConfigName
	}
	cfg.DialFunc = pinnedDial(e.Address)
	cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout = 5*time.Second, 5*time.Second, 5*time.Second
	cfg.ParseTime = true
	return cfg
}

// openReadOnly is the write-protection boundary for business-row access and
// ad-hoc queries. Account-level grant checks are intentionally absent: the
// application enforces read-only by (1) a driver read-only transaction plus
// PostgreSQL's default_transaction_read_only session parameter, and (2) the
// SELECT-only SQL parser that can never produce a write statement.
func (c *Connector) openReadOnly(ctx context.Context, e endpoint, password string) (*sql.DB, *sql.Tx, error) {
	var db *sql.DB
	if c.isMySQL() {
		driver, err := mysql.NewConnector(mysqlConfig(e, password))
		if err != nil {
			return nil, nil, errors.New("cannot configure database connection")
		}
		db = sql.OpenDB(driver)
	} else {
		cfg, err := postgresConfig(e, password)
		if err != nil {
			return nil, nil, err
		}
		db = sql.OpenDB(stdlib.GetConnector(*cfg))
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		_ = db.Close()
		return nil, nil, errors.New("database read-only connection failed; check host, TLS setting and credentials")
	}
	return db, tx, nil
}
